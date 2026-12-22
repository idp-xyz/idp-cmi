package integration

import (
	"bytes"
	"context"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"idp-cmi/adapters/blob"
	"idp-cmi/internal/convert/convtest"
	"idp-cmi/internal/embedding"
)

// ADR-0001 D60, D97: the three run forms. These tests build the service's own binary and run it, with stand-ins for what is outside it:
// the object store, the two embedding endpoints, the consolidation model, the token endpoint, and the gateway with the ingest sandbox.

var buildOnce struct {
	sync.Once
	bin []byte
	err error
}

// cmiBinary is the service, built once for all tests of the package and written into the test's own directory.
func cmiBinary(t *testing.T) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "idp-cmi")
	buildOnce.Do(func() {
		out, err := exec.Command("go", "build", "-race", "-o", p, "../../cmd/idp-cmi").CombinedOutput()
		if err != nil {
			buildOnce.err = fmt.Errorf("%w: %s", err, out)
			return
		}
		buildOnce.bin, buildOnce.err = os.ReadFile(p)
	})
	if buildOnce.err != nil {
		t.Fatal(buildOnce.err)
	}
	if err := os.WriteFile(p, buildOnce.bin, 0o700); err != nil {
		t.Fatal(err)
	}
	return p
}

var givenPorts = map[int]bool{} // the tests of this package do not run in parallel

// freeAddr is an address for a process of the service to listen on. A process is told its address before it binds it, and some bind it
// seconds later, so the port must not be one that :0 or an outgoing connection is given meanwhile: it is taken at random from below the
// range the kernel gives those (32768 and up by default on Linux), it is free now, and no other call has had it.
func freeAddr(t *testing.T) string {
	t.Helper()
	for range 1000 {
		port := 20000 + rand.IntN(10000)
		if givenPorts[port] {
			continue
		}
		ln, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", port))
		if err != nil {
			continue
		}
		ln.Close()
		givenPorts[port] = true
		return ln.Addr().String()
	}
	t.Fatal("no free port")
	return ""
}

// fakeS3 answers the calls blob.S3 makes, out of a blob.Mem; down makes it answer 503.
type fakeS3 struct {
	mem  blob.Mem
	down atomic.Bool
}

func (f *fakeS3) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if f.down.Load() {
		w.WriteHeader(http.StatusServiceUnavailable)
		return
	}
	_, key, _ := strings.Cut(strings.TrimPrefix(r.URL.Path, "/"), "/")
	switch {
	case key == "" && r.Method == http.MethodGet:
		type content struct {
			Key          string
			Size         int64
			LastModified string
		}
		var out struct {
			XMLName  xml.Name `xml:"ListBucketResult"`
			Contents []content
		}
		objs, _ := f.mem.ListObjects(r.Context(), r.URL.Query().Get("prefix"))
		for _, o := range objs {
			out.Contents = append(out.Contents, content{o.Key, o.Size, o.LastModified.UTC().Format(time.RFC3339Nano)})
		}
		_ = xml.NewEncoder(w).Encode(out)
	case r.Method == http.MethodPut:
		b, _ := io.ReadAll(r.Body)
		_ = f.mem.Put(r.Context(), key, b)
	case r.Method == http.MethodGet:
		b, err := f.mem.Get(r.Context(), key, 1<<30)
		if err != nil {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		_, _ = w.Write(b)
	case r.Method == http.MethodDelete:
		_ = f.mem.Delete(r.Context(), key)
		w.WriteHeader(http.StatusNoContent)
	default:
		w.WriteHeader(http.StatusMethodNotAllowed)
	}
}

// fakeModels answers for the documents' and the queries' embedding endpoint, the consolidation model and the token endpoint.
func fakeModels(w http.ResponseWriter, r *http.Request) {
	switch r.URL.Path {
	case "/documents/v1/embeddings", "/queries/v1/embeddings":
		var in struct{ Input []string }
		_ = json.NewDecoder(r.Body).Decode(&in)
		vs, _ := (&embedding.Fake{Dims: 64}).Embed(r.Context(), in.Input)
		var data []map[string]any
		for i, v := range vs {
			data = append(data, map[string]any{"index": i, "embedding": v})
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"data": data})
	case "/chat/v1/chat/completions":
		_ = json.NewEncoder(w).Encode(map[string]any{"choices": []any{map[string]any{"message": map[string]any{"content": `{"statements": ["Carol prefers a morning pickup."]}`}}}})
	case "/token":
		_ = json.NewEncoder(w).Encode(map[string]any{"access_token": "workload-token", "token_type": "Bearer", "expires_in": 300})
	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

// rig is one deployment: a database, the stand-ins, and the environment every process of it is given.
type rig struct {
	t       *testing.T
	e       *env // the test's own database access and tokens; its calls go to the process under test
	bin     string
	vars    map[string]string
	api     string // the address of the API
	files   string // the address of the ingest sandbox's file endpoint
	s3      *fakeS3
	sandbox *convtest.Sandbox
	docs    string // the directory of the filesystem connector
	procs   []*proc
}

func newRig(t *testing.T) *rig {
	t.Helper()
	ownerURL, serviceURL := scratchDB(t)
	inProcess := newEnvOn(t, ownerURL, serviceURL)
	if on, _ := inProcess.store.Vectors(context.Background()); on {
		t.Skip("which process does what does not depend on the vector column: make test-integration, on a PostgreSQL without pgvector, runs this")
	}
	r := &rig{t: t, bin: cmiBinary(t), api: freeAddr(t), files: freeAddr(t), s3: &fakeS3{}, docs: t.TempDir()}
	e := *inProcess
	e.api = &httptest.Server{URL: "http://" + r.api}
	r.e = &e
	s3 := httptest.NewServer(r.s3)
	t.Cleanup(s3.Close)
	models := httptest.NewServer(http.HandlerFunc(fakeModels))
	t.Cleanup(models.Close)
	r.sandbox = convtest.New("workload-token", "system", "svc-cmi-ingest")
	t.Cleanup(r.sandbox.Close)
	r.sandbox.FilesURL = "http://" + r.files
	r.sandbox.Convert = func(string, string, []byte) convtest.Output {
		return convtest.Output{Markdown: "<!-- page: 1 -->\nThe ZqxConverted rate is 41.50 per kilo.\n"}
	}
	dir := t.TempDir()
	file := func(name, content string) string {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	config := file("cmi.yaml", fmt.Sprintf(`
embedding:
  baseUrl: %[1]s/documents/v1
  model: m
  floor: 0.3
  lexicalBlend: 0.5
  backfill: 100ms
  query: {baseUrl: %[1]s/queries/v1}
consolidation: {baseUrl: %[1]s/chat/v1, model: distill, source: distiller, interval: 100ms}
knowledge:
  conversion:
    enabled: true
    gatewayUrl: %[2]s
    tokenUrl: %[1]s/token
    clientId: cmi
    clientSecretFile: %[3]s
    workloadTenant: system
    workloadSubject: svc-cmi-ingest
    endpointUrl: http://%[4]s
    interval: 100ms
`, models.URL, r.sandbox.URL(), file("client.secret", "s"), r.files))
	r.vars = map[string]string{
		"IDP_DATABASE_URL": serviceURL, "IDP_CMI_CONFIG": config, "IDP_CMI_LISTEN": r.api,
		"IDP_DEV_MODE": "true", "IDP_DEV_SECRET": devSecret, "IDP_CMI_ISSUER": profile.Issuer, "IDP_CMI_AUDIENCE": profile.Audience,
		"IDP_CMI_ORIGINALS_ENDPOINT": s3.URL, "IDP_CMI_ORIGINALS_BUCKET": "originals", "IDP_CMI_ORIGINALS_ACCESS_KEY_FILE": file("access", "a"), "IDP_CMI_ORIGINALS_SECRET_KEY_FILE": file("secret", "s"),
		"IDP_CMI_INGEST_LISTEN": r.files, "IDP_CMI_INGEST_TICKET_KEY_FILE": file("ticket.key", "3f9a1c7e5b2d8046a1f3c9e7b5d20486c1e3a5f79b2d4086"),
		"IDP_CMI_TEMP_DIR": t.TempDir(), "IDP_CMI_FILESYSTEM_ROOT": r.docs, "IDP_CMI_SWEEP": "100ms", "IDP_CMI_INGEST": "100ms",
	}
	return r
}

// proc is one running process of the service.
type proc struct {
	t       *testing.T
	cmd     *exec.Cmd
	form    string
	metrics string
	exited  chan struct{}
	err     error // how it ended; read it after exited
	ending  bool  // the test wants it to end
	mu      sync.Mutex
	out     bytes.Buffer
}

func (p *proc) Write(b []byte) (int, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.out.Write(b)
}

func (p *proc) output() string { p.mu.Lock(); defer p.mu.Unlock(); return p.out.String() }

// start runs the service in a form; vars go over the rig's.
func (r *rig) start(form string, vars map[string]string) *proc {
	r.t.Helper()
	p := &proc{t: r.t, form: form, metrics: freeAddr(r.t), exited: make(chan struct{})}
	all := map[string]string{"IDP_METRICS_LISTEN": p.metrics}
	for _, m := range []map[string]string{r.vars, vars} {
		for k, v := range m {
			all[k] = v
		}
	}
	p.cmd = exec.Command(r.bin, form)
	for k, v := range all {
		p.cmd.Env = append(p.cmd.Env, k+"="+v)
	}
	p.cmd.Stdout, p.cmd.Stderr = p, p
	if err := p.cmd.Start(); err != nil {
		r.t.Fatal(err)
	}
	r.procs = append(r.procs, p)
	go func() { p.err = p.cmd.Wait(); close(p.exited) }()
	r.t.Cleanup(func() {
		_ = p.cmd.Process.Kill()
		<-p.exited
		if strings.Contains(p.output(), "DATA RACE") {
			r.t.Errorf("%s: a data race", form)
		}
		if r.t.Failed() {
			r.t.Logf("---- %s ----\n%s", form, p.output())
		}
	})
	return p
}

// stop ends the process as an orchestrator does, and wants it to end well.
func (p *proc) stop() {
	p.t.Helper()
	p.ending = true
	_ = p.cmd.Process.Signal(syscall.SIGTERM)
	select {
	case <-p.exited:
		if p.err != nil {
			p.t.Errorf("stopped with %v", p.err)
		}
	case <-time.After(30 * time.Second):
		p.t.Error("still running 30 s after SIGTERM")
	}
}

// refuses waits for a process that has to end by itself, and says whether it did.
func (p *proc) refuses() bool {
	p.ending = true
	select {
	case <-p.exited:
		return true
	case <-time.After(20 * time.Second):
		_ = p.cmd.Process.Kill()
		<-p.exited
		return false
	}
}

// eventually polls until ok. A process that has ended though the test did not want it to fails the test at once; the output of every
// process is logged when a test fails (start).
func (r *rig) eventually(what string, ok func() bool) {
	r.t.Helper()
	for end := time.Now().Add(30 * time.Second); time.Now().Before(end); time.Sleep(50 * time.Millisecond) {
		if ok() {
			return
		}
		for _, p := range r.procs {
			select {
			case <-p.exited:
				if !p.ending {
					lines := strings.Split(strings.TrimSpace(p.output()), "\n")
					r.t.Fatalf("%s ended (%v) before: %s\n%s", p.form, p.err, what, lines[len(lines)-1])
				}
			default:
			}
		}
	}
	r.t.Fatalf("not in 30 s: %s", what)
}

func httpStatus(url string) int {
	resp, err := http.Get(url)
	if err != nil {
		return 0
	}
	defer resp.Body.Close()
	return resp.StatusCode
}

// line is the start-up line that says what the form started.
func (r *rig) line(p *proc) map[string]any {
	r.t.Helper()
	var found map[string]any
	r.eventually("the start-up line of the run form", func() bool {
		for _, l := range strings.Split(p.output(), "\n") {
			var m map[string]any
			if json.Unmarshal([]byte(l), &m) == nil && m["msg"] == "run form" {
				found = m
				return true
			}
		}
		return false
	})
	return found
}

// metric is the value of one series ("name" or "name{labels}") of the process; ok is false when it is not exported.
func (p *proc) metric(series string) (v float64, ok bool) {
	resp, err := http.Get("http://" + p.metrics + "/metrics")
	if err != nil {
		return 0, false
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	m := regexp.MustCompile(`(?m)^` + regexp.QuoteMeta(series) + ` (\S+)$`).FindStringSubmatch(string(raw))
	if m == nil {
		return 0, false
	}
	v, err = strconv.ParseFloat(m[1], 64)
	return v, err == nil
}

func (r *rig) count(sql string, args ...any) int {
	r.t.Helper()
	var n int
	if err := ownerQuery(r.t, r.e.ownerURL, sql, &n, args...); err != nil {
		r.t.Fatal(err)
	}
	return n
}

// work is what the requests of a test left for the background.
type work struct{ pdf, importID, erasure, noted string }

// requests makes, against front (the process with the API), one request for every piece of background work, and checks what the request itself has to do.
func (r *rig) requests(front *proc) work {
	e, t := r.e, r.t
	t.Helper()
	r.eventually("the API answers", func() bool { return httpStatus("http://"+r.api+"/readyz") == 200 })
	kbSources(e)
	for _, s := range []string{"assistant", "distiller"} {
		e.must(201, "POST", "/api/v1/sources", "alice", map[string]any{"name": s, "displayName": s, "kind": "agent", "trust": "informational"})
	}
	var w work
	// a PDF for a version that waits for its text: the job is queued with the upload (the object store is reached in the background: 503 until then)
	stub := kbDoc("member-notes", "kb://me/rates", "", "placeholder")
	stub["awaitsOriginal"] = true
	w.pdf = e.must(201, "POST", "/v1/knowledge/documents", "bob", stub)["documentId"].(string)
	var doc map[string]any
	r.eventually("the PDF is stored", func() bool {
		st, _, raw := e.callBytes(http.MethodPut, "/v1/knowledge/documents/"+w.pdf+"/original", "bob", mediaPDF, []byte("%PDF-1.4 rates"))
		if strings.Contains(string(raw), "not converted on this service") {
			t.Fatalf("the upload was refused: %s", raw)
		}
		if st == 200 {
			doc = decodeBody(t, raw)
		}
		return st == 200
	})
	if ingestOf(doc) == nil {
		t.Fatalf("no conversion was queued: %v", doc)
	}
	// a memory write has its vector when it is answered
	mem := e.must(201, "POST", "/v1/memory/records", "bob", memory("assistant", "run:1", "tenant", "", "Morning pickup slots run from 07:00 to 11:00", "internal", e.now))
	if r.count(`SELECT count(*) FROM memory_records WHERE id = $1 AND embedding IS NOT NULL`, mem["recordId"]) != 1 {
		t.Error("the memory was written without its vector")
	}
	// queries go to their own endpoint once the probe has passed: this process's probe
	r.eventually("a query is embedded at the query endpoint", func() bool {
		resolveText(e, "pickup slots")
		n, ok := front.metric(`idp_cmi_embedding_requests_total{role="query",outcome="ok"}`)
		return ok && n >= 1
	})
	// a manual sync queues the documents of a connector
	if err := os.WriteFile(filepath.Join(r.docs, "lockers.md"), []byte("# Lockers\n\nLockers open at 06:00 sharp.\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	e.must(201, "POST", "/api/v1/connectors", "alice", map[string]any{"source": "handbook", "name": "local", "kind": "filesystem", "config": map[string]any{"path": r.docs, "sensitivity": "internal", "acl": map[string]any{}}})
	if st, out := e.call("POST", "/api/v1/connectors/local/sync", "alice", nil); st != 200 {
		t.Fatalf("manual sync: %d %v", st, out)
	}
	// an archive
	st, id, out := startImport(e, "bob", "knowledgeBase=me", zipOf(t, zmember{name: "note.md", data: []byte("# Note\nZqxImported text\n")}))
	if st != 202 {
		t.Fatalf("import: %d %v", st, out)
	}
	w.importID = id
	// an erasure, asked for and approved
	gone := e.must(201, "POST", "/v1/memory/records", "bob", memory("assistant", "run:2", "tenant", "", "ZqxErased sentence", "internal", e.now))["recordId"].(string)
	w.erasure = e.erased(map[string]any{"recordIds": []string{gone}, "reason": "probe"})["erasureId"].(string)
	// a memory that has run out
	short := memory("assistant", "run:3", "tenant", "", "ZqxExpiring sentence", "internal", time.Now().Add(-time.Minute))
	w.noted = e.must(201, "POST", "/v1/memory/records", "bob", short)["recordId"].(string)
	if _, err := pgxQuery(t, e.ownerURL, `UPDATE memory_records SET valid_until = now() - interval '1 second' WHERE id = '`+w.noted+`' RETURNING id::text`); err != nil {
		t.Fatal(err)
	}
	return w
}

// done lists, for each piece of background work, whether it has been done.
func (r *rig) done(w work) map[string]bool {
	r.t.Helper()
	return map[string]bool{
		"conversion": r.count(`SELECT count(*) FROM knowledge_conversions WHERE document_id = $1 AND state = 'succeeded'`, w.pdf) == 1,
		"import":     r.count(`SELECT count(*) FROM knowledge_imports WHERE id = $1 AND state NOT IN ('queued', 'running', 'uploading')`, w.importID) == 1,
		"connector":  r.count(`SELECT count(*) FROM ingest_jobs WHERE status = 'done'`) == 1,
		"erasure":    r.count(`SELECT count(*) FROM erasures WHERE id = $1 AND status = 'verified'`, w.erasure) == 1,
		"sweep":      r.count(`SELECT count(*) FROM memory_records WHERE id = $1 AND status = 'expired'`, w.noted) == 1,
		"vectors":    r.count(`SELECT count(*) FROM knowledge_documents d JOIN knowledge_chunks c ON c.document_id = d.id WHERE d.status = 'active' AND c.embedding IS NOT NULL`) > 0,
	}
}

func (r *rig) allDone(w work) {
	r.t.Helper()
	var d map[string]bool
	defer func() {
		if r.t.Failed() {
			r.t.Logf("done: %v", d)
		}
	}()
	r.eventually("all background work", func() bool {
		d = r.done(w)
		for _, ok := range d {
			if !ok {
				return false
			}
		}
		return true
	})
}

func (r *rig) episodic(thread string) {
	r.t.Helper()
	for i := range 5 {
		m := memory("assistant", fmt.Sprintf("%s:%d", thread, i), "thread", thread, fmt.Sprintf("Carol asked for a morning pickup, time %d.", i), "internal", r.e.now)
		m["kind"] = "episodic"
		m["acl"] = map[string]any{"subjects": []string{"carol"}}
		r.e.must(201, "POST", "/v1/memory/records", "bob", m)
	}
}

// waits takes the object store away, erases a document that has an original, and brings the store back: while it is away every one of
// the processes says that one erasure waits, and afterwards every one says none.
func (r *rig) waits(doc string, procs ...*proc) {
	r.t.Helper()
	all := func(want float64) func() bool {
		return func() bool {
			for _, p := range procs {
				if n, ok := p.metric("idp_cmi_erasures_waiting_for_store"); !ok || n != want {
					return false
				}
				if age, ok := p.metric("idp_cmi_erasures_waiting_oldest_seconds"); !ok || (age > 0) != (want > 0) {
					return false
				}
			}
			return true
		}
	}
	r.s3.down.Store(true)
	er := r.e.erased(map[string]any{"documentIds": []string{doc}, "reason": "probe"})["erasureId"].(string)
	r.eventually("every process says one erasure waits", all(1))
	r.s3.down.Store(false)
	r.eventually("every process says none waits", all(0))
	if got := r.e.must(200, "GET", "/api/v1/erasures/"+er, "alice", nil); got["status"] != "verified" {
		r.t.Errorf("the erasure: %v", got)
	}
}

const (
	backgroundParts = "archive-import,connectors-and-erasure-purge,consolidation-timer,conversion-and-file-endpoint,expiry-sweep,originals-gate,projection-and-backfill"
	wiredParts      = "consolidator,conversion-settings,document-embedder,ingester,query-embedder,token-verifier"
)

func TestTheAPIAndTheWorkerShareTheWork(t *testing.T) {
	r := newRig(t)
	api := r.start("api", nil)
	if l := r.line(api); l["form"] != "api" || l["started"] != "api,originals-gate,query-endpoint-probe" || l["wired"] != wiredParts || l["notConfigured"] != "" {
		t.Errorf("the api form: %v", l)
	}
	w := r.requests(api)
	// a manual consolidation, with no timer that could have done it
	r.episodic("thr-manual")
	if s := r.e.must(200, "POST", "/api/v1/memory/consolidate", "alice", nil); s["created"] != 1.0 {
		t.Errorf("manual consolidation: %v", s)
	}
	r.episodic("thr-timer")
	timer := func() int {
		return r.count(`SELECT count(*) FROM memory_records WHERE scope_id = 'thr-timer' AND kind = 'semantic'`)
	}
	// ten intervals of every loop: nothing is done, and nothing listens for the sandbox
	time.Sleep(time.Second)
	for what, ok := range r.done(w) {
		if ok {
			t.Errorf("%s was done with only the api running", what)
		}
	}
	if timer() != 0 {
		t.Error("the consolidation timer ran in the api")
	}
	if n := len(r.sandbox.Calls()); n != 0 {
		t.Errorf("the api called the sandbox %d times", n)
	}
	if st := httpStatus("http://" + r.files + "/content"); st != 0 {
		t.Errorf("the api serves the file endpoint: %d", st)
	}
	if n, ok := api.metric("idp_cmi_projection_pending"); !ok || n < 1 {
		t.Errorf("the api's own metrics show no backlog: %v %v", n, ok)
	}

	worker := r.start("worker", nil) // the same environment: IDP_CMI_LISTEN is the api's, which is bound
	if l := r.line(worker); l["form"] != "worker" || l["started"] != backgroundParts || l["wired"] != "consolidator,conversion-settings,document-embedder,ingester" || l["notConfigured"] != "" {
		t.Errorf("the worker form: %v", l)
	}
	r.allDone(w)
	r.eventually("the timer consolidates", func() bool { return timer() == 1 })
	r.eventually("the backlog is empty in both", func() bool {
		a, ok1 := api.metric("idp_cmi_projection_pending")
		b, ok2 := worker.metric("idp_cmi_projection_pending")
		return ok1 && ok2 && a == 0 && b == 0
	})
	if d := r.e.must(200, "GET", "/v1/knowledge/documents/"+w.pdf, "bob", nil); d["status"] != "active" {
		t.Errorf("the converted version: %v", d)
	}
	if st := httpStatus("http://" + r.files + "/content"); st != 401 { // no ticket
		t.Errorf("the worker's file endpoint: %d", st)
	}
	for _, p := range []string{"/healthz", "/readyz"} {
		if a, b := httpStatus("http://"+api.metrics+p), httpStatus("http://"+worker.metrics+p); a != 200 || b != 200 {
			t.Errorf("%s on the metrics listener: api %d, worker %d", p, a, b)
		}
	}
	r.waits(w.pdf, api, worker)

	// which metric is whose
	for series, want := range map[string][2]bool{ // api, worker
		`idp_cmi_run_form{form="api"}`:                                       {true, false},
		`idp_cmi_run_form{form="worker"}`:                                    {false, true},
		`idp_cmi_query_endpoint_state{state="ok"}`:                           {true, false},
		`idp_cmi_embedding_last_success_timestamp_seconds{role="query"}`:     {true, false},
		`idp_cmi_embedding_last_success_timestamp_seconds{role="documents"}`: {true, true},
		`idp_cmi_conversions_total{outcome="succeeded",code=""}`:             {false, true},
		`idp_cmi_memory_writes_total{outcome="stored"}`:                      {true, false},
		`idp_cmi_http_requests_total{route="GET /readyz",status="200"}`:      {true, false},
		`idp_cmi_db_up`:                         {true, true},
		`idp_cmi_projection_oldest_age_seconds`: {true, true},
	} {
		_, a := api.metric(series)
		_, b := worker.metric(series)
		if a != want[0] || b != want[1] {
			t.Errorf("%s: api %v, worker %v; want %v", series, a, b, want)
		}
	}
	worker.stop()
	api.stop()
}

// serve is the two in one process, as before there were forms.
func TestServeStillDoesEverything(t *testing.T) {
	r := newRig(t)
	serve := r.start("serve", nil)
	w := r.requests(serve)
	r.allDone(w)
	r.episodic("thr-timer")
	r.eventually("the timer consolidates", func() bool {
		return r.count(`SELECT count(*) FROM memory_records WHERE scope_id = 'thr-timer' AND kind = 'semantic'`) == 1
	})
	if st := httpStatus("http://" + r.files + "/content"); st != 401 {
		t.Errorf("the file endpoint: %d", st)
	}
	r.waits(w.pdf, serve)
	if _, ok := serve.metric(`idp_cmi_query_endpoint_state{state="ok"}`); !ok {
		t.Error("no state of the query endpoint")
	}
	if l := r.line(serve); l["form"] != "serve" || l["started"] != "api,"+backgroundParts+",query-endpoint-probe" || l["wired"] != wiredParts || l["notConfigured"] != "" {
		t.Errorf("the serve form: %v", l)
	}
	serve.stop()
}

// The worker's probes are on the metrics listener: without it the worker does not start. The other forms do.
func TestTheWorkerNeedsItsMetricsListener(t *testing.T) {
	r := newRig(t)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	for what, addr := range map[string]string{"no address": "", "an address in use": ln.Addr().String()} {
		p := r.start("worker", map[string]string{"IDP_METRICS_LISTEN": addr})
		var ee *exec.ExitError
		if !p.refuses() {
			t.Errorf("%s: the worker runs", what)
		} else if !errors.As(p.err, &ee) || !strings.Contains(p.output(), "IDP_METRICS_LISTEN") {
			t.Errorf("%s: %v\n%s", what, p.err, p.output())
		}
		api := r.start("api", map[string]string{"IDP_METRICS_LISTEN": addr})
		r.eventually("the api runs with "+what, func() bool { return httpStatus("http://"+r.api+"/readyz") == 200 })
		api.stop()
	}
	// a worker needs no key to check tokens with; a form that is misspelt is refused
	p := r.start("worker", map[string]string{"IDP_DEV_SECRET": "", "IDP_DEV_MODE": ""})
	r.eventually("the worker is ready", func() bool { return httpStatus("http://"+p.metrics+"/readyz") == 200 })
	r.line(p)
	p.stop()
	typo := r.start("workr", nil)
	if !typo.refuses() || typo.err == nil || !strings.Contains(typo.output(), "unknown command") {
		t.Errorf("a misspelt form: %v %s", typo.err, typo.output())
	}
}

// Without the object store there is nothing to convert: the api refuses to start as serve does.
func TestTheAPIRefusesConversionWithoutOriginals(t *testing.T) {
	r := newRig(t)
	for _, form := range []string{"api", "worker", "serve"} {
		p := r.start(form, map[string]string{"IDP_CMI_ORIGINALS_ENDPOINT": ""})
		if !p.refuses() {
			t.Errorf("%s runs without originals", form)
		} else if p.err == nil || !strings.Contains(p.output(), "originals must be configured") {
			t.Errorf("%s: %v\n%s", form, p.err, p.output())
		}
	}
}
