// Package api is the CMI's HTTP surface (ADR-0001 D5–D7): administration of sources, documents and
// the tenant policy; memory writes and revocations; context resolution and package read-back.
// Every request carries a bearer token; tenant isolation is the database's (RLS).
package api

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/jackc/pgx/v5"
	"io"
	"log/slog"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	"idp-cmi/adapters/identity"
	"idp-cmi/adapters/store/postgres"
	"idp-cmi/internal/approvals"
	"idp-cmi/internal/authorization"
	"idp-cmi/internal/cmi"
	"idp-cmi/internal/config"
	"idp-cmi/internal/consolidate"
	cmictx "idp-cmi/internal/context"
	"idp-cmi/internal/evaluation"
	"idp-cmi/internal/ingest"
	"idp-cmi/internal/observability"
	"idp-cmi/internal/pdp"
	"idp-cmi/internal/storemetrics"
	"idp-cmi/internal/transport"
)

// MaxBody bounds request bodies (documents may be large).
const MaxBody = 8 << 20

// releasing gives a download's place back when its body is closed.
type releasing struct {
	io.ReadCloser
	release func()
}

func (r releasing) Close() error {
	defer r.release()
	return r.ReadCloser.Close()
}

// originalBody is a stored file returned as itself, not as JSON. It is always a download, never a page: the
// bytes were written by a member and may be HTML (D54).
type originalBody struct {
	media string
	name  string
	size  int64
	body  io.ReadCloser
}

// Verifier authenticates bearer tokens.
type Verifier interface {
	Verify(ctx context.Context, token string) (authorization.Principal, error)
}

// API serves the CMI.
type API struct {
	Store    *postgres.Store
	Auth     Verifier
	Resolver *cmictx.Resolver
	// M3 (ADR-0001 D15–D17); nil disables the corresponding administrative endpoints (503).
	Consolidator *consolidate.Consolidator
	Ingester     *ingest.Ingester
	Evaluator    *evaluation.Suite
	// PDP is the external policy decision point (D23); nil = the CMI\'s own roles, ACLs and ceilings decide alone.
	PDP        *pdp.Client
	PDPOnError string // deny (default) | skip
	// Approvals verifies approval references of transitions (D30); nil = recorded unverified.
	Approvals *approvals.Client
	Log       *slog.Logger
	Metrics   *observability.Metrics
	Version   string

	// Limits bounds one writer's use of the store (zero values = unlimited).
	Limits config.Limits

	resolves      *observability.CounterVec
	writes        *observability.CounterVec
	limiter       rateLimiter
	uploads       uploadGate
	upBytes       byteGate
	importUploads uploadGate
	importBytes   tenantByteGate

	// MaxConcurrentDownloads bounds the downloads of originals at once (0 = DefaultConcurrentDownloads).
	MaxConcurrentDownloads int
	// MaxDownloadsPerCaller bounds one caller's downloads within that (0 = DefaultDownloadsPerCaller).
	MaxDownloadsPerCaller int
	downloads             uploadGate
	callerDownloads       uploadGate
	// TransferTimeout is the deadline of the upload and download routes of originals, in place of the server's read and write
	// timeouts (0 = DefaultTransferTimeout).
	TransferTimeout time.Duration

	// MaxUploadBytesInFlight bounds the bytes of originals being received at once (0 = DefaultUploadBytesInFlight).
	ImportTransferTimeout  time.Duration // how long an import upload may take (default DefaultImportTransferTimeout)
	MaxImportBytesInFlight int64         // the budget of the archives being received (separate from the originals')
	MaxUploadBytesInFlight int64
}

type ctxKey int

const principalKey ctxKey = 1

func principalOf(r *http.Request) authorization.Principal {
	p, _ := r.Context().Value(principalKey).(authorization.Principal)
	return p
}

var open = map[string]bool{"/healthz": true, "/readyz": true, "/version": true}

func (a *API) authenticate(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if open[r.URL.Path] {
			next.ServeHTTP(w, r)
			return
		}
		tok, err := identity.Bearer(r)
		if err != nil {
			w.Header().Set("WWW-Authenticate", "Bearer")
			transport.WriteProblem(w, transport.Fail(http.StatusUnauthorized, "UNAUTHENTICATED", "bearer token required"))
			return
		}
		p, err := a.Auth.Verify(r.Context(), tok)
		if err != nil {
			w.Header().Set("WWW-Authenticate", `Bearer error="invalid_token"`)
			transport.WriteProblem(w, transport.Fail(http.StatusUnauthorized, "UNAUTHENTICATED", "invalid token"))
			return
		}
		in := r.WithContext(context.WithValue(r.Context(), principalKey, p))
		defer func() { r.Pattern = in.Pattern }() // the mux notes the route it matched on the copy; the metrics and the span outside read it on theirs (D98), after a panic too (D99)
		next.ServeHTTP(w, in)
	})
}

type handler func(r *http.Request, p authorization.Principal) (int, any, error)

// mayNameScope (ADR-0001 D42): a subject scope other than the caller's own is another person's memory. Naming it - in a
// listing, in a resolve request or by reading a record - needs the writer role (the service that records it, such as
// idp-host) or administration; a reader sees only their own. Tenant, thread, agent and unit scopes are governed by their
// own rules (units by membership) and by each record's ACL.
func mayNameScope(p authorization.Principal, s cmi.Scope) bool {
	return s.Kind != cmi.ScopeSubject || s.ID == p.Subject || p.Has(authorization.RoleAdmin) || p.Has(authorization.RoleWriter)
}

// auditOtherMember records that p read somebody else's personal memory (ADR-0001 D42): who, whose, and how. Only the writing
// service and administrators can, so the trail is short and worth reading.
func (a *API) auditOtherMember(r *http.Request, p authorization.Principal, s cmi.Scope, via string) error {
	if s.Kind != cmi.ScopeSubject || s.ID == p.Subject {
		return nil
	}
	return a.Store.AuditEvent(r.Context(), p.Tenant, p.Subject, "memory.read_other", s.ID, map[string]any{"via": via, "client": p.Client, "actor": p.Actor})
}

var errOtherMember = transport.Fail(http.StatusForbidden, "FORBIDDEN", "another member's memory: only the writing service or an administrator may read it")

// withHeaders is a body with response headers (idempotent replays say so).
type withHeaders struct {
	body     any
	headers  map[string]string
	replayed bool // the answer of an earlier request, repeated
}

// ifMatch reads the expected version from If-Match (D19); 0 when absent.
func ifMatch(r *http.Request) (int, error) {
	v := strings.Trim(strings.TrimSpace(r.Header.Get("If-Match")), `"`)
	if v == "" {
		return 0, nil
	}
	n, err := strconv.Atoi(v)
	if err != nil || n < 1 {
		return 0, transport.Fail(http.StatusUnprocessableEntity, "INVALID", "If-Match must be a positive version number")
	}
	return n, nil
}

// requestKey is the request's Idempotency-Key ("": none) and the hash of the request (D19). The hash covers the path and the raw body, so a
// replay with another body is a conflict.
func requestKey(r *http.Request, raw []byte) (key, hash string) {
	key = strings.TrimSpace(r.Header.Get("Idempotency-Key"))
	if key == "" {
		return "", ""
	}
	sum := sha256.Sum256(append([]byte(r.Method+" "+r.URL.Path+"\n"), raw...))
	return key, hex.EncodeToString(sum[:])
}

// writeMemory runs write in one transaction, with the request's Idempotency-Key when there is one (D100). write may run twice.
func (a *API) writeMemory(r *http.Request, p authorization.Principal, raw []byte, write func(postgres.MemoryTx) (int, any, error)) (status int, body any, err error) {
	key, hash := requestKey(r, raw)
	if key == "" {
		err = a.Store.WriteMemory(r.Context(), p.Tenant, func(tx postgres.MemoryTx) (err error) {
			status, body, err = write(tx)
			return err
		})
		return status, body, err
	}
	return keyed(a.Store.WriteMemoryOnce(r.Context(), p.Tenant, p.Subject, key, hash, write))
}

// idempotent runs the write of a document under the request's Idempotency-Key when there is one (D19). The write and the key are not one
// transaction (Store.Idempotent).
func (a *API) idempotent(r *http.Request, p authorization.Principal, raw []byte, write func() (int, any, error)) (int, any, error) {
	key, hash := requestKey(r, raw)
	if key == "" {
		return write()
	}
	return keyed(a.Store.Idempotent(r.Context(), p.Tenant, p.Subject, key, hash, write))
}

// keyed is the answer to a request with an Idempotency-Key: a replay is a 200 that says so.
func keyed(status int, body any, replayed bool, err error) (int, any, error) {
	if err != nil {
		return 0, nil, err
	}
	if replayed {
		return http.StatusOK, &withHeaders{body: body, headers: map[string]string{"Idempotent-Replayed": "true"}, replayed: true}, nil
	}
	return status, body, nil
}

// readBody reads a bounded JSON body once (so it can be hashed and decoded). A caller who breaks off while sending it left (callerLeft): net/http
// cancels the request on any failed read of the connection, so its own read timeout, a caller who is there but too slow, is told apart.
func readBody(r *http.Request) ([]byte, error) {
	raw, err := io.ReadAll(http.MaxBytesReader(nil, r.Body, MaxBody))
	if gone := r.Context().Err(); err != nil && errors.Is(gone, context.Canceled) && !errors.Is(err, os.ErrDeadlineExceeded) {
		return nil, fmt.Errorf("the body broke off: %w", gone)
	}
	if err != nil {
		return nil, transport.Fail(http.StatusBadRequest, "BAD_REQUEST", "body unreadable: "+err.Error())
	}
	return raw, nil
}

func decodeRaw(raw []byte, v any) error {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		return transport.Fail(http.StatusBadRequest, "BAD_REQUEST", "invalid JSON body: "+err.Error())
	}
	return nil
}

// permit requires one of the roles; an administrator may do everything.
func permit(p authorization.Principal, roles ...string) error {
	if p.Has(authorization.RoleAdmin) {
		return nil
	}
	for _, role := range roles {
		if p.Has(role) {
			return nil
		}
	}
	return transport.Fail(http.StatusForbidden, "FORBIDDEN", "role "+roles[0]+" required")
}

// role is respond for a handler that requires one of the roles (permit).
func (a *API) role(h handler, roles ...string) http.HandlerFunc {
	return a.respond(func(r *http.Request, p authorization.Principal) (int, any, error) {
		if err := permit(p, roles...); err != nil {
			return 0, nil, err
		}
		return h(r, p)
	})
}

// respond writes what a handler returns.
func (a *API) respond(h handler) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		status, body, err := h(r, principalOf(r))
		if err != nil {
			a.writeError(w, r, err)
			return
		}
		if wh, ok := body.(*withHeaders); ok {
			for k, v := range wh.headers {
				w.Header().Set(k, v)
			}
			body = wh.body
		}
		if raw, ok := body.(originalBody); ok {
			w.Header().Set("Content-Type", raw.media)
			w.Header().Set("Content-Disposition", `attachment; filename="`+raw.name+`"`)
			w.Header().Set("X-Content-Type-Options", "nosniff")
			w.Header().Set("Content-Security-Policy", "sandbox")
			w.Header().Set("Cache-Control", "private, no-store")
			w.Header().Set("Content-Length", strconv.FormatInt(raw.size, 10))
			w.WriteHeader(status)
			_, _ = io.Copy(w, raw.body)
			_ = raw.body.Close()
			return
		}
		if body == nil {
			w.WriteHeader(status)
			return
		}
		transport.WriteJSON(w, status, body)
	}
}

// strictRole requires one of the roles and nothing else: the administrator's "may do everything" does not apply (the eraser and the
// HOST-only routes, H6 D82, are for those roles alone).
func (a *API) strictRole(h handler, roles ...string) http.HandlerFunc {
	return a.role(func(r *http.Request, p authorization.Principal) (int, any, error) {
		for _, role := range roles {
			if p.Has(role) {
				return h(r, p)
			}
		}
		return 0, nil, transport.Fail(http.StatusForbidden, "FORBIDDEN", "role "+roles[0]+" required")
	}, roles...)
}

// requestError is the answer to an error of the resolver: a request that is wrong as written is a 422; everything else (a
// database that failed, a timeout) is the service's own and goes through writeError, logged, without its text.
func requestError(err error) error {
	var ie *cmictx.InvalidError
	if errors.As(err, &ie) {
		return transport.Fail(http.StatusUnprocessableEntity, "INVALID", ie.Msg)
	}
	return err
}

// StatusCallerLeft is the status of a request whose caller went away before the answer (nginx's 499): nobody reads it, and the metrics do not
// count it as a failure of the service.
const StatusCallerLeft = 499

// callerLeft says that err is the request's own cancellation: the caller closed the connection. A deadline of the service's own is not.
func callerLeft(r *http.Request, err error) bool {
	return errors.Is(r.Context().Err(), context.Canceled) && errors.Is(err, context.Canceled)
}

// errInternal is the answer to a failure of the service itself: it says nothing of what failed.
var errInternal = transport.Fail(http.StatusInternalServerError, "INTERNAL", "internal error")

// problemOf is the answer to an error of a handler: its status, code and message (errInternal for one that is neither the API's nor the store's).
func problemOf(err error) *transport.Problem {
	var se *postgres.Error
	var pb *transport.Problem
	switch {
	case errors.As(err, &pb):
		return pb
	case errors.As(err, &se):
		status := map[string]int{"NOT_FOUND": 404, "CONFLICT": 409, "FORBIDDEN": 403, "INVALID": 422, "GONE": 410, "APPROVAL_REQUIRED": 409, "QUOTA_EXCEEDED": 429, "RATE_LIMITED": 429, "TEXT_MISMATCH": 422, "IMPORT_LIMIT": 429, "NOT_CONFIGURED": 503, "SUBJECT_ERASING": 409}[se.Code]
		if status == 0 {
			status = 500
		}
		return transport.Fail(status, se.Code, se.Message)
	}
	return errInternal
}

func (a *API) writeError(w http.ResponseWriter, r *http.Request, err error) {
	if callerLeft(r, err) {
		transport.WriteProblem(w, transport.Fail(StatusCallerLeft, "CALLER_LEFT", "the caller closed the connection"))
		return
	}
	pb := problemOf(err)
	if pb == errInternal {
		a.Log.Error("request failed", "method", r.Method, "path", r.URL.Path, "error", err, "trace", observability.TraceID(r.Context()))
	}
	transport.WriteProblem(w, pb)
}

func decode(r *http.Request, v any) error {
	dec := json.NewDecoder(http.MaxBytesReader(nil, r.Body, MaxBody))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		return transport.Fail(http.StatusBadRequest, "BAD_REQUEST", "invalid JSON body: "+err.Error())
	}
	return nil
}

// authorize asks the PDP (D23) when there is one. Denied = 403 PDP_DENIED (audited); unreachable =
// 503 PDP_UNAVAILABLE unless the configuration says skip. The obligations returned narrow a read.
func (a *API) authorize(r *http.Request, p authorization.Principal, action string, res pdp.Resource, purpose string) (pdp.Obligations, error) {
	if a.PDP == nil {
		return pdp.Obligations{}, nil
	}
	d, err := a.PDP.Decide(r.Context(), pdp.Input{Tenant: p.Tenant, Principal: pdp.Principal{Subject: p.Subject, Roles: p.Roles, Client: p.Client, Actor: p.Actor}, Action: action, Resource: res, Purpose: purpose})
	if callerLeft(r, err) { // not the PDP's failure
		return pdp.Obligations{}, err
	}
	if err != nil {
		if a.PDPOnError == "skip" {
			a.Log.Warn("PDP unavailable; proceeding on the CMI's own authorization", "action", action, "error", err)
			return pdp.Obligations{}, nil
		}
		a.Log.Warn("PDP unavailable; denying", "action", action, "error", err)
		return pdp.Obligations{}, transport.Fail(http.StatusServiceUnavailable, "PDP_UNAVAILABLE", "the policy decision point is unavailable")
	}
	if !d.Allow {
		_ = a.Store.InTenant(r.Context(), p.Tenant, func(tx pgx.Tx) error {
			return postgres.Audit(r.Context(), tx, p.Tenant, p.Subject, "pdp.deny", res.ID, map[string]any{"action": action, "resource": res, "purpose": purpose, "reason": d.Reason})
		})
		return pdp.Obligations{}, transport.Fail(http.StatusForbidden, "PDP_DENIED", "the policy decision point denied "+action)
	}
	return d.Obligations, nil
}

// narrow applies a PDP's obligations to a view.
func narrow(v postgres.Visibility, o pdp.Obligations) postgres.Visibility {
	if o.MaxSensitivity != "" && cmi.Within(o.MaxSensitivity, v.Ceiling) {
		v.Ceiling = o.MaxSensitivity
	}
	if len(o.ExcludeSources) > 0 {
		v.ExcludeSources = append(append([]string{}, v.ExcludeSources...), o.ExcludeSources...)
	}
	return v
}

// visibility derives the principal's view from its roles and the tenant policy (D7).
func (a *API) visibility(ctx context.Context, p authorization.Principal) (postgres.Visibility, error) {
	policy, err := a.Store.GetPolicy(ctx, p.Tenant)
	if err != nil {
		return postgres.Visibility{}, err
	}
	ceiling := cmi.SensitivityPublic
	switch {
	case p.Has(authorization.RoleAdmin):
		ceiling = cmi.SensitivityRestricted
	case p.Has(authorization.RoleWriter):
		ceiling = policy.WriterCeiling
	case p.Has(authorization.RoleReader):
		ceiling = policy.ReaderCeiling
	}
	return postgres.Visibility{Subject: p.Subject, Roles: p.Roles, Ceiling: ceiling, Client: p.Client, Actor: p.Actor,
		MayNameMembers: p.Has(authorization.RoleAdmin) || p.Has(authorization.RoleWriter)}, nil
}

// importDeadline is transferDeadline with the shorter deadline of an import upload.
func (a *API) importDeadline(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		d := a.ImportTransferTimeout
		if d <= 0 {
			d = DefaultImportTransferTimeout
		}
		rc := http.NewResponseController(w)
		_ = rc.SetReadDeadline(time.Now().Add(d))
		_ = rc.SetWriteDeadline(time.Now().Add(d))
		next.ServeHTTP(w, r)
	})
}

// transferDeadline gives the routes that move an original their own deadline (TransferTimeout), in place of the server's
// read and write timeouts, which would cap a 50 MiB transfer at about 7 Mbit/s.
func (a *API) transferDeadline(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		d := a.TransferTimeout
		if d <= 0 {
			d = DefaultTransferTimeout
		}
		rc := http.NewResponseController(w)
		_ = rc.SetReadDeadline(time.Now().Add(d)) // an error means this server has no deadlines to extend
		_ = rc.SetWriteDeadline(time.Now().Add(d))
		next.ServeHTTP(w, r)
	})
}

// memberView is the view of a member route on knowledge (D23): the caller's own visibility, narrowed by the
// PDP's obligations - the highest sensitivity and the sources it excludes apply to lists, reads, downloads and
// withdrawals alike. The action is knowledge.read unless given.
func (a *API) memberView(r *http.Request, p authorization.Principal, res pdp.Resource, action ...string) (postgres.Visibility, error) {
	v, err := a.visibility(r.Context(), p)
	if err != nil {
		return v, err
	}
	act := "knowledge.read"
	if len(action) > 0 {
		act = action[0]
	}
	o, err := a.authorize(r, p, act, res, "")
	if err != nil {
		return v, err
	}
	return narrow(v, o), nil
}

// Handler builds the router.
func (a *API) Handler() http.Handler {
	if a.Log == nil {
		a.Log = slog.Default()
	}
	if a.Metrics != nil {
		a.resolves = a.Metrics.Counter("idp_cmi_resolves_total", "Context resolutions by outcome.", "outcome")
		a.writes = a.Metrics.Counter("idp_cmi_memory_writes_total", "Requests to write memory (POST /v1/memory/records and /v1/memory/facts), each counted once by how it was answered: stored; flagged (stored, quarantined by the injection scan); quota and rate_limited (refused with 429); rejected (any other 4xx: an invalid record, an unregistered source, not allowed); failed (5xx). Not counted: replays of an Idempotency-Key, callers who left, requests without a valid token.", "outcome")
		a.exportWriteOutcomes()
		if a.Store != nil { // the service has registered them already, whatever its form (cmd/idp-cmi); the same again changes nothing
			storemetrics.Register(a.Metrics, a.Store)
		}
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("ok\n")) })
	mux.HandleFunc("GET /readyz", func(w http.ResponseWriter, r *http.Request) {
		ctx, cancel := context.WithTimeout(r.Context(), 3*time.Second)
		defer cancel()
		if err := a.Store.Pool.Ping(ctx); err != nil {
			transport.WriteProblem(w, transport.Fail(http.StatusServiceUnavailable, "NOT_READY", "database unreachable"))
			return
		}
		_, _ = w.Write([]byte("ok\n"))
	})
	mux.HandleFunc("GET /version", func(w http.ResponseWriter, _ *http.Request) {
		transport.WriteJSON(w, 200, map[string]any{"service": "idp-cmi", "version": a.Version})
	})

	admin, writer, reader := authorization.RoleAdmin, authorization.RoleWriter, authorization.RoleReader
	// ---- administration ----
	mux.Handle("POST /api/v1/sources", a.role(func(r *http.Request, p authorization.Principal) (int, any, error) {
		var in cmi.Source
		if err := decode(r, &in); err != nil {
			return 0, nil, err
		}
		out, err := a.Store.CreateSource(r.Context(), p.Tenant, in, p.Subject)
		return http.StatusCreated, out, err
	}, admin))
	mux.Handle("GET /api/v1/sources", a.role(func(r *http.Request, p authorization.Principal) (int, any, error) {
		out, err := a.Store.ListSources(r.Context(), p.Tenant)
		return 200, map[string]any{"sources": out}, err
	}, admin, writer, reader))
	mux.Handle("GET /api/v1/sources/{ref}", a.role(func(r *http.Request, p authorization.Principal) (int, any, error) {
		out, err := a.Store.GetSource(r.Context(), p.Tenant, r.PathValue("ref"))
		return 200, out, err
	}, admin, writer, reader))
	mux.Handle("POST /api/v1/knowledge/bases", a.role(func(r *http.Request, p authorization.Principal) (int, any, error) {
		var in cmi.KnowledgeBase
		if err := decode(r, &in); err != nil {
			return 0, nil, err
		}
		out, err := a.Store.CreateKnowledgeBase(r.Context(), p.Tenant, in, p.Subject)
		return http.StatusCreated, out, err
	}, admin))
	mux.Handle("GET /api/v1/knowledge/bases", a.role(func(r *http.Request, p authorization.Principal) (int, any, error) {
		v, err := a.visibility(r.Context(), p)
		if err != nil {
			return 0, nil, err
		}
		out, err := a.Store.ListKnowledgeBases(r.Context(), p.Tenant, v)
		return 200, map[string]any{"knowledgeBases": out}, err
	}, admin, writer, reader))
	mux.Handle("GET /api/v1/knowledge/bases/{name}", a.role(func(r *http.Request, p authorization.Principal) (int, any, error) {
		v, err := a.visibility(r.Context(), p)
		if err != nil {
			return 0, nil, err
		}
		out, err := a.Store.GetKnowledgeBase(r.Context(), p.Tenant, r.PathValue("name"), v)
		return 200, out, err
	}, admin, writer, reader))
	mux.Handle("POST /api/v1/knowledge/bases/{name}/archive", a.role(func(r *http.Request, p authorization.Principal) (int, any, error) {
		out, err := a.Store.ArchiveKnowledgeBase(r.Context(), p.Tenant, r.PathValue("name"), p.Subject)
		return 200, out, err
	}, admin))
	mux.Handle("POST /api/v1/knowledge/documents", a.role(func(r *http.Request, p authorization.Principal) (int, any, error) {
		raw, err := readBody(r)
		if err != nil {
			return 0, nil, err
		}
		var in struct {
			cmi.Document
			Text string `json:"text"`
		}
		if err := decodeRaw(raw, &in); err != nil {
			return 0, nil, err
		}
		if _, err := a.authorize(r, p, "knowledge.write", pdp.Resource{Kind: "knowledge", Source: in.Source, Sensitivity: in.Sensitivity, Entities: in.Entities}, ""); err != nil {
			return 0, nil, err
		}
		return a.idempotent(r, p, raw, func() (int, any, error) {
			out, err := a.Store.CreateDocument(r.Context(), p.Tenant, in.Document, in.Text, p.Subject)
			return http.StatusCreated, out, err
		})
	}, admin))
	mux.Handle("GET /api/v1/knowledge/documents", a.role(func(r *http.Request, p authorization.Principal) (int, any, error) {
		v, err := a.visibility(r.Context(), p)
		if err != nil {
			return 0, nil, err
		}
		limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
		f, err := docFilter(r)
		if err != nil {
			return 0, nil, err
		}
		out, err := a.Store.ListDocuments(r.Context(), p.Tenant, v, r.URL.Query().Get("knowledgeBase"), limit, f)
		return 200, map[string]any{"documents": out}, err
	}, admin))
	mux.Handle("GET /api/v1/knowledge/documents/{id}", a.role(func(r *http.Request, p authorization.Principal) (int, any, error) {
		v, err := a.visibility(r.Context(), p)
		if err != nil {
			return 0, nil, err
		}
		v.NamedOwner = r.URL.Query().Get("subject") // another member's personal base is read only by naming the member (D78)
		out, err := a.Store.GetDocument(r.Context(), p.Tenant, r.PathValue("id"), v)
		return 200, out, err
	}, admin))
	mux.Handle("DELETE /api/v1/knowledge/documents/{id}", a.role(func(r *http.Request, p authorization.Principal) (int, any, error) {
		expected, err := ifMatch(r)
		if err != nil {
			return 0, nil, err
		}
		if _, err := a.authorize(r, p, "knowledge.revoke", pdp.Resource{Kind: "knowledge", ID: r.PathValue("id")}, ""); err != nil {
			return 0, nil, err
		}
		out, err := a.Store.RevokeDocument(r.Context(), p.Tenant, r.PathValue("id"), p.Subject, r.URL.Query().Get("reason"), expected)
		return 200, out, err
	}, admin))
	mux.Handle("POST /api/v1/knowledge/embed-errors/clear", a.role(func(r *http.Request, p authorization.Principal) (int, any, error) {
		n, err := a.Store.ClearEmbedErrors(r.Context(), p.Tenant, p.Subject)
		return 200, map[string]any{"cleared": n}, err
	}, admin))
	mux.Handle("POST /api/v1/knowledge/bases/{name}/unarchive", a.role(func(r *http.Request, p authorization.Principal) (int, any, error) {
		v, err := a.visibility(r.Context(), p)
		if err != nil {
			return 0, nil, err
		}
		out, err := a.Store.UnarchiveKnowledgeBase(r.Context(), p.Tenant, r.PathValue("name"), v)
		return 200, out, err
	}, admin, writer, reader))
	mux.Handle("POST /v1/knowledge/documents", a.role(func(r *http.Request, p authorization.Principal) (int, any, error) {
		raw, err := readBody(r)
		if err != nil {
			return 0, nil, err
		}
		var in struct {
			cmi.Document
			Text string `json:"text"`
		}
		if err := decodeRaw(raw, &in); err != nil {
			return 0, nil, err
		}
		v, err := a.visibility(r.Context(), p)
		if err != nil {
			return 0, nil, err
		}
		if _, err := a.authorize(r, p, "knowledge.write", pdp.Resource{Kind: "knowledge", Source: in.Source, Sensitivity: in.Sensitivity, Entities: in.Entities}, ""); err != nil {
			return 0, nil, err
		}
		return a.idempotent(r, p, raw, func() (int, any, error) {
			out, err := a.Store.CreateMemberDocument(r.Context(), p.Tenant, in.Document, in.Text, v)
			return http.StatusCreated, out, err
		})
	}, reader, writer))
	mux.Handle("GET /v1/knowledge/documents", a.role(func(r *http.Request, p authorization.Principal) (int, any, error) {
		v, err := a.memberView(r, p, pdp.Resource{Kind: "knowledge"})
		if err != nil {
			return 0, nil, err
		}
		limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
		f, err := memberDocFilter(r)
		if err != nil {
			return 0, nil, err
		}
		out, err := a.Store.ListMemberDocuments(r.Context(), p.Tenant, v, limit, f)
		return 200, map[string]any{"documents": out}, err
	}, reader, writer))
	mux.Handle("GET /v1/knowledge/documents/{id}", a.role(func(r *http.Request, p authorization.Principal) (int, any, error) {
		v, err := a.memberView(r, p, pdp.Resource{Kind: "knowledge", ID: r.PathValue("id")})
		if err != nil {
			return 0, nil, err
		}
		v.NamedOwner = r.URL.Query().Get("subject")
		out, err := a.Store.GetMemberDocument(r.Context(), p.Tenant, r.PathValue("id"), v)
		return 200, out, err
	}, reader, writer))
	mux.Handle("DELETE /v1/knowledge/documents/{id}", a.role(func(r *http.Request, p authorization.Principal) (int, any, error) {
		expected, err := ifMatch(r)
		if err != nil {
			return 0, nil, err
		}
		v, err := a.memberView(r, p, pdp.Resource{Kind: "knowledge", ID: r.PathValue("id")}, "knowledge.revoke")
		if err != nil {
			return 0, nil, err
		}
		out, err := a.Store.RevokeMemberDocument(r.Context(), p.Tenant, r.PathValue("id"), r.URL.Query().Get("reason"), v, expected)
		return 200, out, err
	}, reader, writer))
	mux.Handle("PUT /v1/knowledge/documents/{id}/original", a.transferDeadline(a.role(func(r *http.Request, p authorization.Principal) (int, any, error) {
		// order matters (D54): who the caller is and what the PDP says, then the right to attach an original to this
		// document, and only then the body is read - streamed, hashed as it goes, and bounded
		v, err := a.memberView(r, p, pdp.Resource{Kind: "knowledge", ID: r.PathValue("id")}, "knowledge.write")
		if err != nil {
			return 0, nil, err
		}
		media, _, _ := strings.Cut(r.Header.Get("Content-Type"), ";")
		media = strings.ToLower(strings.TrimSpace(media))
		limit, ok := postgres.OriginalLimit(media)
		if !ok {
			return 0, nil, transport.Fail(http.StatusUnprocessableEntity, "INVALID", "media type is not accepted")
		}
		if err := a.Store.CheckOriginalWrite(r.Context(), p.Tenant, r.PathValue("id"), v, media); err != nil {
			return 0, nil, err
		}
		release, ok := a.uploads.acquire(p.Tenant+"/"+p.Subject, MaxConcurrentUploads)
		if !ok {
			pb := transport.Fail(http.StatusTooManyRequests, "RATE_LIMITED", "too many originals are being uploaded by this caller; wait for one to finish")
			pb.RetryAfter = 1
			return 0, nil, pb
		}
		defer release()
		maxBytes := a.MaxUploadBytesInFlight
		if maxBytes <= 0 {
			maxBytes = DefaultUploadBytesInFlight
		}
		reserve := limit // what this upload may hold in memory: its own size when it says so, else the most its type may have
		if r.ContentLength > limit {
			return 0, nil, transport.Fail(http.StatusUnprocessableEntity, "INVALID", "original is larger than the limit of its type")
		} else if r.ContentLength >= 0 {
			reserve = max(r.ContentLength, 1)
		}
		releaseBytes, ok := a.upBytes.acquire(reserve, maxBytes)
		if !ok {
			pb := transport.Fail(http.StatusTooManyRequests, "RATE_LIMITED", "too many originals are being received at once; try again in a moment")
			pb.RetryAfter = 1
			return 0, nil, pb
		}
		defer releaseBytes()
		res, err := a.Store.PutOriginalOrDuplicate(r.Context(), p.Tenant, r.PathValue("id"), v, media, http.MaxBytesReader(nil, r.Body, limit+1))
		if err != nil {
			return 0, nil, err
		}
		if res.Duplicate != nil { // the same bytes are already in the base: kept once, this upload is an alias (D81)
			return 200, cmi.OriginalDuplicate{DuplicateOf: *res.Duplicate}, nil
		}
		return 200, res.Document, nil
	}, admin, reader, writer)))
	// D63: queue the conversion of the document's original again (a failed one, or another go at a finished one). The same
	// right as for storing the original: knowledge.write, and the right to write the document's base.
	mux.Handle("POST /v1/knowledge/documents/{id}/ingest", a.role(func(r *http.Request, p authorization.Principal) (int, any, error) {
		v, err := a.memberView(r, p, pdp.Resource{Kind: "knowledge", ID: r.PathValue("id")}, "knowledge.write")
		if err != nil {
			return 0, nil, err
		}
		out, err := a.Store.RetryConversion(r.Context(), p.Tenant, r.PathValue("id"), v)
		return 202, out, err
	}, admin, reader, writer))
	mux.Handle("GET /v1/knowledge/documents/{id}/original", a.transferDeadline(a.role(func(r *http.Request, p authorization.Principal) (int, any, error) {
		v, err := a.memberView(r, p, pdp.Resource{Kind: "knowledge", ID: r.PathValue("id")})
		if err != nil {
			return 0, nil, err
		}
		maxDownloads := a.MaxConcurrentDownloads
		if maxDownloads <= 0 {
			maxDownloads = DefaultConcurrentDownloads
		}
		perCaller := a.MaxDownloadsPerCaller
		if perCaller <= 0 {
			perCaller = DefaultDownloadsPerCaller
		}
		releaseCaller, ok := a.callerDownloads.acquire(p.Tenant+"/"+p.Subject, perCaller)
		if !ok {
			pb := transport.Fail(http.StatusTooManyRequests, "RATE_LIMITED", "too many of this caller's downloads are in progress; wait for one to finish")
			pb.RetryAfter = 1
			return 0, nil, pb
		}
		releaseAll, ok := a.downloads.acquire("downloads", maxDownloads)
		if !ok {
			releaseCaller()
			pb := transport.Fail(http.StatusTooManyRequests, "RATE_LIMITED", "too many originals are being downloaded at once; try again in a moment")
			pb.RetryAfter = 1
			return 0, nil, pb
		}
		release := func() { releaseAll(); releaseCaller() }
		v.NamedOwner = r.URL.Query().Get("subject")
		f, err := a.Store.GetOriginal(r.Context(), p.Tenant, r.PathValue("id"), v)
		if err != nil {
			release()
			return 0, nil, err
		}
		return 200, originalBody{media: f.MediaType, name: f.Name, size: f.Size, body: releasing{f.Body, release}}, nil
	}, admin, reader, writer)))
	a.kb5Routes(mux)
	mux.Handle("GET /api/v1/policy", a.role(func(r *http.Request, p authorization.Principal) (int, any, error) {
		out, err := a.Store.GetPolicy(r.Context(), p.Tenant)
		return 200, out, err
	}, admin))
	mux.Handle("PUT /api/v1/policy", a.role(func(r *http.Request, p authorization.Principal) (int, any, error) {
		var in postgres.Policy
		if err := decode(r, &in); err != nil {
			return 0, nil, err
		}
		out, err := a.Store.SetPolicy(r.Context(), p.Tenant, in, p.Subject)
		return 200, out, err
	}, admin))
	mux.Handle("GET /api/v1/audit", a.role(func(r *http.Request, p authorization.Principal) (int, any, error) {
		limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
		out, err := a.Store.ListAudit(r.Context(), p.Tenant, limit)
		return 200, map[string]any{"events": out}, err
	}, admin))

	// ---- consolidation (D15), connectors (D16), evaluation (D17): administrators ----
	mux.Handle("POST /api/v1/memory/consolidate", a.role(func(r *http.Request, p authorization.Principal) (int, any, error) {
		if a.Consolidator == nil {
			return 0, nil, transport.Fail(http.StatusServiceUnavailable, "NOT_CONFIGURED", "no consolidation model configured on this CMI")
		}
		var in struct {
			Scope *cmi.Scope `json:"scope"`
		}
		if r.ContentLength != 0 {
			if err := decode(r, &in); err != nil {
				return 0, nil, err
			}
		}
		if in.Scope != nil {
			if err := in.Scope.Validate(); err != nil {
				return 0, nil, transport.Fail(http.StatusUnprocessableEntity, "INVALID", err.Error())
			}
		}
		out, err := a.Consolidator.RunTenant(r.Context(), p.Tenant, in.Scope)
		if errors.Is(err, consolidate.ErrBusy) {
			return 0, nil, transport.Fail(http.StatusConflict, "CONSOLIDATION_RUNNING", err.Error())
		}
		return 200, out, err
	}, admin))
	mux.Handle("GET /api/v1/memory/consolidations", a.role(func(r *http.Request, p authorization.Principal) (int, any, error) {
		limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
		out, err := a.Store.ListConsolidations(r.Context(), p.Tenant, limit)
		return 200, map[string]any{"consolidations": out}, err
	}, admin))
	mux.Handle("POST /api/v1/connectors", a.role(func(r *http.Request, p authorization.Principal) (int, any, error) {
		var in postgres.Connector
		if err := decode(r, &in); err != nil {
			return 0, nil, err
		}
		if in.Kind == postgres.ConnectorFilesystem { // reads the server's own disk: only below the operator's root (ADR-0001 D42)
			if a.Ingester == nil {
				return 0, nil, transport.Fail(http.StatusServiceUnavailable, "NOT_CONFIGURED", "no ingester on this CMI")
			}
			if _, err := a.Ingester.FilesystemPath(in.Config.Path); err != nil {
				return 0, nil, transport.Fail(http.StatusUnprocessableEntity, "INVALID", err.Error())
			}
		}
		out, err := a.Store.CreateConnector(r.Context(), p.Tenant, in, p.Subject)
		return http.StatusCreated, out, err
	}, admin))
	mux.Handle("GET /api/v1/connectors", a.role(func(r *http.Request, p authorization.Principal) (int, any, error) {
		out, err := a.Store.ListConnectors(r.Context(), p.Tenant)
		return 200, map[string]any{"connectors": out}, err
	}, admin))
	mux.Handle("GET /api/v1/connectors/{ref}", a.role(func(r *http.Request, p authorization.Principal) (int, any, error) {
		out, err := a.Store.GetConnector(r.Context(), p.Tenant, r.PathValue("ref"))
		return 200, out, err
	}, admin))
	mux.Handle("POST /api/v1/connectors/{ref}/sync", a.role(func(r *http.Request, p authorization.Principal) (int, any, error) {
		if a.Ingester == nil {
			return 0, nil, transport.Fail(http.StatusServiceUnavailable, "NOT_CONFIGURED", "no ingestion worker on this CMI")
		}
		c, err := a.Store.GetConnector(r.Context(), p.Tenant, r.PathValue("ref"))
		if err != nil {
			return 0, nil, err
		}
		n, err := a.Ingester.Sync(r.Context(), p.Tenant, c, p.Subject)
		if err != nil {
			var se *postgres.Error
			if errors.As(err, &se) {
				return 0, nil, err
			}
			return 0, nil, transport.Fail(http.StatusBadGateway, "SYNC_FAILED", err.Error())
		}
		return 200, map[string]any{"queued": n}, nil
	}, admin))
	mux.Handle("GET /api/v1/connectors/{ref}/jobs", a.role(func(r *http.Request, p authorization.Principal) (int, any, error) {
		c, err := a.Store.GetConnector(r.Context(), p.Tenant, r.PathValue("ref"))
		if err != nil {
			return 0, nil, err
		}
		limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
		out, err := a.Store.ListJobs(r.Context(), p.Tenant, c.ID, limit)
		return 200, map[string]any{"jobs": out}, err
	}, admin))
	// ---- unit directory (D22): administrators ----
	mux.Handle("PUT /api/v1/units", a.role(func(r *http.Request, p authorization.Principal) (int, any, error) {
		var in cmi.Unit
		if err := decode(r, &in); err != nil {
			return 0, nil, err
		}
		out, err := a.Store.PutUnit(r.Context(), p.Tenant, in, p.Subject)
		return 200, out, err
	}, admin))
	mux.Handle("GET /api/v1/units", a.role(func(r *http.Request, p authorization.Principal) (int, any, error) {
		out, err := a.Store.ListUnits(r.Context(), p.Tenant)
		return 200, map[string]any{"units": out}, err
	}, admin))
	mux.Handle("DELETE /api/v1/units/{kind}/{id}", a.role(func(r *http.Request, p authorization.Principal) (int, any, error) {
		return http.StatusNoContent, nil, a.Store.DeleteUnit(r.Context(), p.Tenant, r.PathValue("kind"), r.PathValue("id"), p.Subject)
	}, admin))

	// ---- projections (D26): administrators ----
	mux.Handle("GET /api/v1/projections", a.role(func(r *http.Request, p authorization.Principal) (int, any, error) {
		out, err := a.Store.ProjectionBacklog(r.Context(), p.Tenant)
		return 200, out, err
	}, admin))

	// ---- erasure (D20, D82): erasers ----
	// Requesting and approving need the eraser role itself, not administration: an administrator who is no eraser cannot erase, so the
	// two pairs of eyes are both people who may only erase (H6). Reading the state is for erasers and administrators.
	mux.Handle("POST /api/v1/erasures", a.strictRole(func(r *http.Request, p authorization.Principal) (int, any, error) {
		var in postgres.ErasureSelector
		if err := decode(r, &in); err != nil {
			return 0, nil, err
		}
		key := strings.TrimSpace(r.Header.Get("Idempotency-Key"))
		if key == "" {
			return 0, nil, transport.Fail(http.StatusUnprocessableEntity, "INVALID", "Idempotency-Key is required")
		}
		if in.Subject != "" && in.Subject == p.Subject {
			return 0, nil, transport.Fail(http.StatusConflict, "CONFLICT", "an eraser cannot erase themselves: another eraser asks")
		}
		if _, err := a.authorize(r, p, "erasure.request", pdp.Resource{Kind: "erasure", Source: in.Ref}, "erasure"); err != nil { // the reason may name people: it is not sent to the PDP nor kept in the deny audit
			return 0, nil, err
		}
		out, created, err := a.Store.RequestErasure(r.Context(), p.Tenant, in, p.Subject, key)
		if err != nil {
			return 0, nil, err
		}
		if created {
			return http.StatusCreated, out, nil
		}
		return http.StatusOK, out, nil
	}, authorization.RoleEraser))
	mux.Handle("POST /api/v1/erasures/{id}/approve", a.strictRole(func(r *http.Request, p authorization.Principal) (int, any, error) {
		out, err := a.Store.ApproveErasure(r.Context(), p.Tenant, r.PathValue("id"), p.Subject)
		return 200, out, err
	}, authorization.RoleEraser))
	mux.Handle("GET /api/v1/erasures", a.role(func(r *http.Request, p authorization.Principal) (int, any, error) {
		limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
		out, err := a.Store.ListErasures(r.Context(), p.Tenant, limit)
		return 200, map[string]any{"erasures": out}, err
	}, authorization.RoleEraser))
	mux.Handle("GET /api/v1/erasures/{id}", a.role(func(r *http.Request, p authorization.Principal) (int, any, error) {
		out, err := a.Store.GetErasure(r.Context(), p.Tenant, r.PathValue("id"))
		return 200, out, err
	}, authorization.RoleEraser))
	// ---- HOST only (H6, D82) ----
	mux.Handle("POST /internal/v1/hosts/redactions", a.strictRole(func(r *http.Request, p authorization.Principal) (int, any, error) {
		var in struct {
			Subject    string   `json:"subject"` // optional: the owner of the deleted thread (HOST sends it)
			PackageIDs []string `json:"packageIds"`
			RunRefs    []string `json:"runRefs"`
		}
		if err := decode(r, &in); err != nil {
			return 0, nil, err
		}
		if err := postgres.ValidateHostRedactions(in.PackageIDs, in.RunRefs); err != nil {
			return 0, nil, transport.Fail(http.StatusUnprocessableEntity, "INVALID", err.Error())
		}
		if in.Subject != "" {
			if err := postgres.ValidSubject(in.Subject); err != nil {
				return 0, nil, transport.Fail(http.StatusUnprocessableEntity, "INVALID", err.Error())
			}
		}
		out, err := a.Store.HostRedactions(r.Context(), p.Tenant, p.Subject, in.Subject, in.PackageIDs, in.RunRefs)
		return 200, out, err
	}, authorization.RoleHost))
	mux.Handle("POST /api/v1/evaluations", a.role(func(r *http.Request, p authorization.Principal) (int, any, error) {
		if a.Evaluator == nil {
			return 0, nil, transport.Fail(http.StatusServiceUnavailable, "NOT_CONFIGURED", "no evaluator on this CMI")
		}
		out, err := a.Evaluator.Run(r.Context(), p.Tenant, p.Subject)
		return http.StatusCreated, out, err
	}, admin))
	mux.Handle("GET /api/v1/evaluations", a.role(func(r *http.Request, p authorization.Principal) (int, any, error) {
		limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
		out, err := a.Store.ListEvaluations(r.Context(), p.Tenant, limit)
		return 200, map[string]any{"evaluations": out}, err
	}, admin))
	mux.Handle("GET /api/v1/evaluations/{id}", a.role(func(r *http.Request, p authorization.Principal) (int, any, error) {
		out, err := a.Store.GetEvaluation(r.Context(), p.Tenant, r.PathValue("id"))
		return 200, out, err
	}, admin))

	// ---- memory (writers) ----
	mux.Handle("POST /v1/memory/records", a.writeRoute(func(r *http.Request, p authorization.Principal, flagged *bool) (int, any, error) {
		raw, err := readBody(r)
		if err != nil {
			return 0, nil, err
		}
		var in cmi.MemoryRecord
		if err := decodeRaw(raw, &in); err != nil {
			return 0, nil, err
		}
		v, err := a.visibility(r.Context(), p)
		if err != nil {
			return 0, nil, err
		}
		if _, err := a.authorize(r, p, "memory.write", pdp.Resource{Kind: "memory", Scope: &in.Scope, Sensitivity: in.Sensitivity, Source: in.Provenance.Source, Entities: in.Entities}, ""); err != nil {
			return 0, nil, err
		}
		if in.Scope.IsUnit() { // D22: writing into a unit needs membership
			ok, err := a.Store.IsMember(r.Context(), p.Tenant, v, in.Scope, p.Has(admin))
			if err != nil {
				return 0, nil, err
			}
			if !ok {
				return 0, nil, transport.Fail(http.StatusForbidden, "FORBIDDEN", "not a member of "+in.Scope.Kind+":"+in.Scope.ID)
			}
		}
		if err := a.checkWriteLimits(r.Context(), p, in.Scope); err != nil {
			return 0, nil, err
		}
		return a.writeMemory(r, p, raw, func(tx postgres.MemoryTx) (int, any, error) {
			out, err := tx.CreateMemory(r.Context(), in, p.Subject, v.Ceiling)
			*flagged = err == nil && len(out.Flags) > 0
			return http.StatusCreated, out, err
		})
	}, writer))
	// Facts (ADR-0001 D41): one current value per (scope, key); a new value closes the old one's validity.
	mux.Handle("POST /v1/memory/facts", a.writeRoute(func(r *http.Request, p authorization.Principal, flagged *bool) (int, any, error) {
		raw, err := readBody(r)
		if err != nil {
			return 0, nil, err
		}
		var in struct {
			Key   string `json:"key"`
			Value string `json:"value"`
			cmi.MemoryRecord
		}
		if err := decodeRaw(raw, &in); err != nil {
			return 0, nil, err
		}
		v, err := a.visibility(r.Context(), p)
		if err != nil {
			return 0, nil, err
		}
		if _, err := a.authorize(r, p, "memory.write", pdp.Resource{Kind: "memory", Scope: &in.Scope, Sensitivity: in.Sensitivity, Source: in.Provenance.Source, Entities: in.Entities}, ""); err != nil {
			return 0, nil, err
		}
		if in.Scope.IsUnit() {
			ok, err := a.Store.IsMember(r.Context(), p.Tenant, v, in.Scope, p.Has(admin))
			if err != nil {
				return 0, nil, err
			}
			if !ok {
				return 0, nil, transport.Fail(http.StatusForbidden, "FORBIDDEN", "not a member of "+in.Scope.Kind+":"+in.Scope.ID)
			}
		}
		if err := a.checkWriteLimits(r.Context(), p, in.Scope); err != nil {
			return 0, nil, err
		}
		return a.writeMemory(r, p, raw, func(tx postgres.MemoryTx) (int, any, error) {
			out, err := tx.UpsertFact(r.Context(), in.MemoryRecord, in.Key, in.Value, p.Subject, v.Ceiling)
			if err != nil {
				return 0, nil, err
			}
			*flagged = len(out.Record.Flags) > 0
			status := http.StatusCreated
			if out.Outcome == "unchanged" {
				status = http.StatusOK
			}
			return status, out, nil
		})
	}, writer))
	// The member's own memory as a file (access to one's data): the records the CMI holds as live about them.
	mux.Handle("GET /v1/memory/export", a.role(func(r *http.Request, p authorization.Principal) (int, any, error) {
		v, err := a.visibility(r.Context(), p)
		if err != nil {
			return 0, nil, err
		}
		const exportMax = 500
		out, err := a.Store.ListMemory(r.Context(), p.Tenant, cmi.Scope{Kind: cmi.ScopeSubject, ID: p.Subject}, v, exportMax, false)
		if err != nil {
			return 0, nil, err
		}
		a.Log.Info("memory export", "subject", p.Subject, "records", len(out), "trace", observability.TraceID(r.Context()))
		return 200, &withHeaders{body: map[string]any{"format": "idp-cmi.memory-export.v1", "exportedAt": time.Now().UTC(), "subject": p.Subject,
			"records": out, "truncated": len(out) == exportMax}, headers: map[string]string{"Content-Disposition": `attachment; filename="my-memory.json"`}}, nil
	}, writer, reader))
	mux.Handle("POST /v1/memory/records/{id}/share", a.role(func(r *http.Request, p authorization.Principal) (int, any, error) {
		var in struct {
			Scope  cmi.Scope `json:"scope"`
			Reason string    `json:"reason"`
		}
		if err := decode(r, &in); err != nil {
			return 0, nil, err
		}
		v, err := a.visibility(r.Context(), p)
		if err != nil {
			return 0, nil, err
		}
		// the record's owner (its subject) or an administrator shares; the sharer must belong to the unit
		rec, err := a.Store.GetMemory(r.Context(), p.Tenant, r.PathValue("id"), v)
		if err != nil {
			return 0, nil, err
		}
		if !p.Has(admin) && !(rec.Scope.Kind == cmi.ScopeSubject && rec.Scope.ID == p.Subject) {
			return 0, nil, transport.Fail(http.StatusForbidden, "FORBIDDEN", "only the record's subject or an administrator may share it")
		}
		ok, err := a.Store.IsMember(r.Context(), p.Tenant, v, in.Scope, p.Has(admin))
		if err != nil {
			return 0, nil, err
		}
		if !ok {
			return 0, nil, transport.Fail(http.StatusForbidden, "FORBIDDEN", "not a member of "+in.Scope.Kind+":"+in.Scope.ID)
		}
		if _, err := a.authorize(r, p, "memory.share", pdp.Resource{Kind: "memory", ID: rec.ID, Scope: &in.Scope, Sensitivity: rec.Sensitivity, Source: rec.Provenance.Source}, in.Reason); err != nil {
			return 0, nil, err
		}
		out, err := a.Store.Share(r.Context(), p.Tenant, rec.ID, in.Scope, in.Reason, p.Subject, v)
		return http.StatusCreated, out, err
	}, writer, reader))
	mux.Handle("GET /v1/units", a.role(func(r *http.Request, p authorization.Principal) (int, any, error) {
		v, err := a.visibility(r.Context(), p)
		if err != nil {
			return 0, nil, err
		}
		out, err := a.Store.UnitsOf(r.Context(), p.Tenant, v)
		if out == nil {
			out = []cmi.Scope{}
		}
		return 200, map[string]any{"units": out}, err
	}, writer, reader))
	mux.Handle("GET /v1/memory/records/{id}", a.role(func(r *http.Request, p authorization.Principal) (int, any, error) {
		v, err := a.visibility(r.Context(), p)
		if err != nil {
			return 0, nil, err
		}
		o, err := a.authorize(r, p, "memory.read", pdp.Resource{Kind: "memory", ID: r.PathValue("id")}, "")
		if err != nil {
			return 0, nil, err
		}
		out, err := a.Store.GetMemory(r.Context(), p.Tenant, r.PathValue("id"), narrow(v, o))
		if err == nil && !mayNameScope(p, out.Scope) { // somebody else's personal memory is not there for this caller
			return 0, nil, &postgres.Error{Code: "NOT_FOUND", Message: "memory record not found"}
		}
		if err == nil {
			if aerr := a.auditOtherMember(r, p, out.Scope, "get"); aerr != nil {
				return 0, nil, aerr
			}
		}
		if err == nil {
			for _, src := range o.ExcludeSources {
				if out.Provenance.Source == src {
					return 0, nil, &postgres.Error{Code: "NOT_FOUND", Message: "memory record not found"}
				}
			}
		}
		return 200, out, err
	}, writer, reader))
	mux.Handle("GET /v1/memory/records", a.role(func(r *http.Request, p authorization.Principal) (int, any, error) {
		q := r.URL.Query()
		flagged := q.Get("flagged") == "true" // D12: the quarantine review, administrators only
		review := q.Get("status")             // D21: candidate | disputed review, administrators only
		if (flagged || review != "") && !p.Has(admin) {
			return 0, nil, transport.Fail(http.StatusForbidden, "FORBIDDEN", "role cmi-admin required to review flagged, candidate or disputed records")
		}
		scope := cmi.Scope{Kind: q.Get("scopeKind"), ID: q.Get("scopeId")}
		if scope.Kind == "" && !flagged && review == "" {
			scope = cmi.Scope{Kind: cmi.ScopeSubject, ID: p.Subject}
		}
		if scope.Kind != "" {
			if err := scope.Validate(); err != nil {
				return 0, nil, transport.Fail(http.StatusUnprocessableEntity, "INVALID", err.Error())
			}
			if !mayNameScope(p, scope) {
				return 0, nil, errOtherMember
			}
			if err := a.auditOtherMember(r, p, scope, "list"); err != nil {
				return 0, nil, err
			}
		}
		v, err := a.visibility(r.Context(), p)
		if err != nil {
			return 0, nil, err
		}
		limit, _ := strconv.Atoi(q.Get("limit"))
		if review != "" {
			out, err := a.Store.ReviewMemory(r.Context(), p.Tenant, scope, v, limit, review)
			return 200, map[string]any{"records": out}, err
		}
		if q.Get("validAt") != "" || q.Get("recordedAt") != "" { // D25
			var asOf cmi.AsOf
			var err error
			if s := q.Get("validAt"); s != "" {
				if asOf.Valid, err = time.Parse(time.RFC3339, s); err != nil {
					return 0, nil, transport.Fail(http.StatusUnprocessableEntity, "INVALID", "validAt must be RFC 3339")
				}
			}
			if s := q.Get("recordedAt"); s != "" {
				if asOf.Recorded, err = time.Parse(time.RFC3339, s); err != nil {
					return 0, nil, transport.Fail(http.StatusUnprocessableEntity, "INVALID", "recordedAt must be RFC 3339")
				}
			}
			now := time.Now()
			if err := asOf.Validate(now); err != nil {
				return 0, nil, transport.Fail(http.StatusUnprocessableEntity, "INVALID", err.Error())
			}
			asOf.Normalize(now)
			out, err := a.Store.ListMemoryAsOf(r.Context(), p.Tenant, scope, v, limit, asOf)
			return 200, map[string]any{"records": out, "asOf": asOf}, err
		}
		out, err := a.Store.ListMemory(r.Context(), p.Tenant, scope, v, limit, flagged)
		return 200, map[string]any{"records": out}, err
	}, writer, reader))
	mux.Handle("POST /v1/memory/records/{id}/transitions", a.role(func(r *http.Request, p authorization.Principal) (int, any, error) {
		var in struct {
			To          string `json:"to"`
			Reason      string `json:"reason"`
			ApprovalRef string `json:"approvalRef"`
		}
		if err := decode(r, &in); err != nil {
			return 0, nil, err
		}
		expected, err := ifMatch(r)
		if err != nil {
			return 0, nil, err
		}
		if _, err := a.authorize(r, p, "memory.transition", pdp.Resource{Kind: "memory", ID: r.PathValue("id")}, in.To); err != nil {
			return 0, nil, err
		}
		approval := postgres.Approval{Ref: in.ApprovalRef}
		if in.ApprovalRef != "" && a.Approvals != nil { // D30: the approval system confirms the reference for this object
			ok, err := a.Approvals.Verify(r.Context(), approvals.Request{ApprovalRef: in.ApprovalRef, Tenant: p.Tenant, RecordID: r.PathValue("id"), To: in.To, Principal: p.Subject})
			switch {
			case errors.Is(err, approvals.ErrInvalid):
				return 0, nil, transport.Fail(http.StatusConflict, "APPROVAL_INVALID", err.Error())
			case err != nil:
				a.Log.Warn("approval system unavailable", "error", err)
				return 0, nil, transport.Fail(http.StatusServiceUnavailable, "APPROVAL_UNAVAILABLE", "the approval system is unavailable")
			}
			approval.Verified, approval.ApprovedBy, approval.ExpiresAt = true, ok.ApprovedBy, ok.ExpiresAt
		}
		out, err := a.Store.Transition(r.Context(), p.Tenant, r.PathValue("id"), in.To, in.Reason, approval, p.Subject, expected)
		return 200, out, err
	}, admin))
	mux.Handle("POST /v1/memory/revoke", a.role(func(r *http.Request, p authorization.Principal) (int, any, error) {
		var in struct {
			RecordID string `json:"recordId"`
			Ref      string `json:"ref"`
			Reason   string `json:"reason"`
		}
		if err := decode(r, &in); err != nil {
			return 0, nil, err
		}
		expected, err := ifMatch(r)
		if err != nil {
			return 0, nil, err
		}
		if _, err := a.authorize(r, p, "memory.revoke", pdp.Resource{Kind: "memory", ID: in.RecordID}, in.Reason); err != nil {
			return 0, nil, err
		}
		if !p.Has(writer) && !p.Has(admin) {
			// a reader who is neither writer nor administrator may erase what is remembered about themselves, one record
			// at a time (D26): their own subject scope only, never by provenance reference, no version precondition
			if in.RecordID == "" || in.Ref != "" {
				return 0, nil, transport.Fail(http.StatusForbidden, "FORBIDDEN", "role cmi-writer required to revoke by reference; a reader may revoke their own records by recordId")
			}
			n, err := a.Store.RevokeOwnMemory(r.Context(), p.Tenant, in.RecordID, p.Subject, in.Reason)
			return 200, map[string]any{"revoked": n}, err
		}
		n, err := a.Store.RevokeMemory(r.Context(), p.Tenant, in.RecordID, in.Ref, p.Subject, in.Reason, p.Has(admin), expected)
		return 200, map[string]any{"revoked": n}, err
	}, writer, reader))

	// ---- entities (D13) ----
	mux.Handle("GET /v1/entities/{type}/{id}", a.role(func(r *http.Request, p authorization.Principal) (int, any, error) {
		v, err := a.visibility(r.Context(), p)
		if err != nil {
			return 0, nil, err
		}
		o, err := a.authorize(r, p, "memory.read", pdp.Resource{Kind: "memory", Entities: []cmi.Entity{{Type: r.PathValue("type"), ID: r.PathValue("id")}}}, "")
		if err != nil {
			return 0, nil, err
		}
		limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
		out, err := a.Store.ListByEntity(r.Context(), p.Tenant, cmi.Entity{Type: r.PathValue("type"), ID: r.PathValue("id")}, narrow(v, o), limit)
		return 200, out, err
	}, reader, writer))

	// ---- context (readers) ----
	mux.Handle("POST /v1/context/resolve", a.role(func(r *http.Request, p authorization.Principal) (int, any, error) {
		var in cmictx.Request
		if err := decode(r, &in); err != nil {
			return 0, nil, err
		}
		if in.Scope != nil {
			if !mayNameScope(p, *in.Scope) {
				return 0, nil, errOtherMember
			}
			if err := a.auditOtherMember(r, p, *in.Scope, "resolve"); err != nil {
				return 0, nil, err
			}
		}
		for _, sc := range in.Scopes {
			if !mayNameScope(p, sc) {
				return 0, nil, errOtherMember
			}
			if err := a.auditOtherMember(r, p, sc, "resolve"); err != nil {
				return 0, nil, err
			}
		}
		v, err := a.visibility(r.Context(), p)
		if err != nil {
			return 0, nil, err
		}
		o, err := a.authorize(r, p, "context.resolve", pdp.Resource{Kind: "context", Scope: in.Scope, Scopes: in.Scopes, Entities: in.Entities}, in.Purpose)
		if err != nil {
			return 0, nil, err
		}
		v = narrow(v, o)
		pkg, env, err := a.Resolver.Resolve(r.Context(), p.Tenant, v, in)
		if err != nil {
			if a.resolves != nil {
				a.resolves.Inc("error")
			}
			return 0, nil, requestError(err)
		}
		if a.resolves != nil {
			a.resolves.Inc("ok")
		}
		return 200, map[string]any{"packageId": pkg.ID, "digest": env.Digest, "package": json.RawMessage(env.Document)}, nil
	}, reader, writer))
	// read and find look into one document by its id (D72, D73): the request is validated first; the version that would be read
	// is found under the visibility of resolve (a document the caller cannot see is a 404 whatever the reason); the PDP is
	// asked about that version, not about the id the caller named, so a rule on a document cannot be got round with the id of
	// an older version (D76); and the package they make is sealed and stored like resolve's
	lookInto := func(valid func() error, target func(ctx context.Context, tenant string, v postgres.Visibility) (*cmictx.Target, error), purpose func() string,
		run func(ctx context.Context, tenant string, v postgres.Visibility, version string) (*cmi.Package, *cmi.Envelope, error)) func(r *http.Request, p authorization.Principal) (int, any, error) {
		return func(r *http.Request, p authorization.Principal) (int, any, error) {
			if err := valid(); err != nil {
				return 0, nil, requestError(err)
			}
			v, err := a.visibility(r.Context(), p)
			if err != nil {
				return 0, nil, err
			}
			t, err := target(r.Context(), p.Tenant, v)
			if err != nil {
				return 0, nil, requestError(err)
			}
			o, err := a.authorize(r, p, "knowledge.read", pdp.Resource{Kind: "knowledge", ID: t.ID, Source: t.Source, Sensitivity: t.Sensitivity}, purpose())
			if err != nil {
				// a denial is the same 404 as a document that is not there, or the answer would say which ids exist (the denial is
				// still audited by authorize) (D77)
				var pb *transport.Problem
				if errors.As(err, &pb) && pb.Code == "PDP_DENIED" {
					return 0, nil, transport.Fail(http.StatusNotFound, "NOT_FOUND", "document not found")
				}
				return 0, nil, err
			}
			pkg, env, err := run(r.Context(), p.Tenant, narrow(v, o), t.ID)
			if err != nil {
				if a.resolves != nil {
					a.resolves.Inc("error")
				}
				return 0, nil, requestError(err)
			}
			if a.resolves != nil {
				a.resolves.Inc("ok")
			}
			return 200, map[string]any{"packageId": pkg.ID, "digest": env.Digest, "package": json.RawMessage(env.Document)}, nil
		}
	}
	mux.Handle("POST /v1/context/read", a.role(func(r *http.Request, p authorization.Principal) (int, any, error) {
		var in cmictx.ReadRequest
		if err := decode(r, &in); err != nil {
			return 0, nil, err
		}
		return lookInto(in.Validate, func(ctx context.Context, tenant string, v postgres.Visibility) (*cmictx.Target, error) {
			return a.Resolver.TargetOf(ctx, tenant, v, in.DocumentID, in.SensitivityCeiling, in.AsOf, in.Scope, in.Sources)
		}, func() string { return in.Purpose }, func(ctx context.Context, tenant string, v postgres.Visibility, version string) (*cmi.Package, *cmi.Envelope, error) {
			in.RequireVersion = version
			return a.Resolver.Read(ctx, tenant, v, in)
		})(r, p)
	}, reader, writer))
	mux.Handle("POST /v1/context/find", a.role(func(r *http.Request, p authorization.Principal) (int, any, error) {
		var in cmictx.FindRequest
		if err := decode(r, &in); err != nil {
			return 0, nil, err
		}
		return lookInto(in.Validate, func(ctx context.Context, tenant string, v postgres.Visibility) (*cmictx.Target, error) {
			return a.Resolver.TargetOf(ctx, tenant, v, in.DocumentID, in.SensitivityCeiling, in.AsOf, in.Scope, in.Sources)
		}, func() string { return in.Purpose }, func(ctx context.Context, tenant string, v postgres.Visibility, version string) (*cmi.Package, *cmi.Envelope, error) {
			in.RequireVersion = version
			return a.Resolver.Find(ctx, tenant, v, in)
		})(r, p)
	}, reader, writer))
	mux.Handle("GET /v1/context/packages/{id}", a.role(func(r *http.Request, p authorization.Principal) (int, any, error) {
		requester := p.Subject
		if p.Has(admin) {
			requester = ""
		}
		out, err := a.Store.GetPackage(r.Context(), p.Tenant, r.PathValue("id"), requester, p.Subject)
		if err != nil {
			return 0, nil, err
		}
		return 200, map[string]any{"packageId": r.PathValue("id"), "digest": out.Envelope.Digest, "package": out.Envelope.Document, "stale": out.Stale, "staleItems": out.StaleIDs, "expiresAt": out.ExpiredAt, "redacted": out.Redacted}, nil
	}, reader, writer))

	mux.Handle("POST /v1/context/packages/{id}/verify", a.role(func(r *http.Request, p authorization.Principal) (int, any, error) {
		requester := p.Subject
		if p.Has(admin) {
			requester = ""
		}
		if p.Has(writer) || p.Has(authorization.RoleHost) { // H6 (D82): HOST verifies a member's package with its own credential; audited as a read of another's
			requester = ""
		}
		out, err := a.Store.VerifyPackage(r.Context(), p.Tenant, r.PathValue("id"), requester, p.Subject)
		return 200, out, err
	}, reader, writer))

	var h http.Handler = a.authenticate(mux)
	if a.Metrics != nil {
		h = observability.HTTPMetrics(a.Metrics, "idp_cmi", h)
	}
	return h
}
