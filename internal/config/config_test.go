package config

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestLoad(t *testing.T) {
	if f, err := Load(""); err != nil || f.Embedding != nil {
		t.Fatalf("%v %v", f, err)
	}
	dir := t.TempDir()
	key := filepath.Join(dir, "key")
	_ = os.WriteFile(key, []byte("sk-1\n"), 0o600)
	p := filepath.Join(dir, "cmi.yaml")
	_ = os.WriteFile(p, []byte("embedding:\n  baseUrl: http://127.0.0.1:8080/v1\n  model: e5\n  apiKeyFile: "+key+"\nconsolidation:\n  baseUrl: http://127.0.0.1:8080/v1\n  model: qwen\n  source: distiller\n"), 0o600)
	f, err := Load(p)
	if err != nil || f.Embedding.APIKey != "sk-1" || f.Embedding.Backfill == 0 || f.Consolidation.Source != "distiller" {
		t.Fatalf("%+v %v", f, err)
	}
	_ = os.WriteFile(p, []byte("embedding:\n  baseUrl: ftp://x\n  model: e5\n"), 0o600)
	if _, err := Load(p); err == nil {
		t.Fatal("bad baseUrl accepted")
	}
	_ = os.WriteFile(p, []byte("embeddings: {}\n"), 0o600)
	if _, err := Load(p); err == nil {
		t.Fatal("unknown key accepted")
	}
}

func TestLimits(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "cmi.yaml")
	_ = os.WriteFile(p, []byte("limits:\n  maxRecordsPerScope: 500\n  maxRecordsPerTenant: 100000\n  writesPerMinute: 120\n"), 0o600)
	f, err := Load(p)
	if err != nil || f.Limits == nil || f.Limits.MaxRecordsPerScope != 500 || f.Limits.MaxRecordsPerTenant != 100000 || f.Limits.WritesPerMinute != 120 {
		t.Fatalf("%+v %v", f, err)
	}
	_ = os.WriteFile(p, []byte("limits:\n  writesPerMinute: -1\n"), 0o600)
	if _, err := Load(p); err == nil {
		t.Fatal("a negative limit is refused")
	}
}

func TestEmbeddingCalibration(t *testing.T) {
	p := filepath.Join(t.TempDir(), "cmi.yaml")
	_ = os.WriteFile(p, []byte("embedding:\n  baseUrl: http://127.0.0.1:8080/v1\n  model: m\n  queryPrefix: \"Query: \"\n  documentPrefix: \"Passage: \"\n  floor: 0.45\n  memoryFloor: 0.2\n  lexicalBlend: 0.05\n"), 0o600)
	f, err := Load(p)
	if err != nil || f.Embedding.MemoryFloor != 0.2 || f.Embedding.QueryPrefix != "Query: " || f.Embedding.DocumentPrefix != "Passage: " || f.Embedding.Floor != 0.45 || f.Embedding.LexicalBlend != 0.05 {
		t.Fatalf("%+v %v", f.Embedding, err)
	}
	for _, bad := range []string{"floor: 1.5", "floor: -0.1", "lexicalBlend: 2"} {
		_ = os.WriteFile(p, []byte("embedding:\n  baseUrl: http://127.0.0.1:8080/v1\n  model: m\n  "+bad+"\n"), 0o600)
		if _, err := Load(p); err == nil {
			t.Fatalf("%s must be refused", bad)
		}
	}
}

func TestRerank(t *testing.T) {
	p := filepath.Join(t.TempDir(), "cmi.yaml")
	_ = os.WriteFile(p, []byte("rerank:\n  url: http://127.0.0.1:18095\n  model: bge-reranker-v2-m3\n  top: 20\n  floor: 0.3\n"), 0o600)
	f, err := Load(p)
	if err != nil || f.Rerank.Top != 20 || f.Rerank.Floor != 0.3 || f.Rerank.Timeout == 0 {
		t.Fatalf("%+v %v", f.Rerank, err)
	}
	for _, bad := range []string{"url: ftp://x", "url: http://x\n  style: other", "url: http://x\n  floor: 1", "url: http://x\n  top: 500"} {
		_ = os.WriteFile(p, []byte("rerank:\n  "+bad+"\n"), 0o600)
		if _, err := Load(p); err == nil {
			t.Fatalf("%q must be refused", bad)
		}
	}
}

func TestKnowledgeSettings(t *testing.T) {
	p := filepath.Join(t.TempDir(), "cmi.yaml")
	_ = os.WriteFile(p, []byte("knowledge:\n  indexContext: true\n  personalQuotaDocuments: 0\n  personalQuotaBytes: 1048576\n"), 0o600)
	f, err := Load(p)
	if err != nil || !f.Knowledge.IndexContext || f.Knowledge.PersonalQuotaDocuments == nil || *f.Knowledge.PersonalQuotaDocuments != 0 || *f.Knowledge.PersonalQuotaBytes != 1<<20 {
		t.Fatalf("%+v %v", f.Knowledge, err)
	}
	_ = os.WriteFile(p, []byte("knowledge:\n  personalQuotaBytes: -1\n"), 0o600)
	if _, err := Load(p); err == nil {
		t.Fatal("a negative quota was accepted")
	}
	_ = os.WriteFile(p, []byte("knowledge:\n  indexContext: false\n"), 0o600)
	if f, err := Load(p); err != nil || f.Knowledge.IndexContext || f.Knowledge.PersonalQuotaDocuments != nil {
		t.Fatalf("unset quotas must stay unset (the defaults apply): %+v %v", f.Knowledge, err)
	}
}

// ADR-0001 D59: queries may have an endpoint of their own, for the same model.
func TestEmbeddingQueryEndpoint(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "c.yaml")
	key := filepath.Join(dir, "k")
	_ = os.WriteFile(key, []byte("qk\n"), 0o600)
	write := func(q string) (*File, error) {
		_ = os.WriteFile(p, []byte("embedding:\n  baseUrl: http://main:8080/v1\n  model: m\n  dimensions: 1024\n  apiKey: mainkey\n  query:\n"+q), 0o600)
		return Load(p)
	}
	f, err := write("    baseUrl: http://q:8080/v1\n    apiKeyFile: " + key + "\n    timeout: 3s\n")
	if err != nil || f.Embedding.Query == nil || f.Embedding.Query.APIKey != "qk" || f.Embedding.Query.Timeout.Seconds() != 3 || f.Embedding.APIKey != "mainkey" {
		t.Fatalf("%+v %v", f.Embedding, err)
	}
	f, err = write("    baseUrl: https://q/v1\n    model: m\n    dimensions: 1024\n")
	if err != nil || f.Embedding.Query.Timeout.Seconds() != 10 || f.Embedding.Query.APIKey != "" { // the main key is not inherited
		t.Fatalf("%+v %v", f.Embedding.Query, err)
	}
	for name, q := range map[string]string{
		"another model":     "    baseUrl: http://q/v1\n    model: other\n",
		"other dimensions":  "    baseUrl: http://q/v1\n    dimensions: 512\n",
		"no address":        "    timeout: 1s\n",
		"not http":          "    baseUrl: ftp://q\n",
		"negative timeout":  "    baseUrl: http://q/v1\n    timeout: -1s\n",
		"prefix of its own": "    baseUrl: http://q/v1\n    queryPrefix: x\n",
		"both key and file": "    baseUrl: http://q/v1\n    apiKey: a\n    apiKeyFile: " + key + "\n",
	} {
		if _, err := write(q); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	_ = os.WriteFile(p, []byte("embedding:\n  baseUrl: http://main/v1\n  model: m\n"), 0o600)
	if f, err := Load(p); err != nil || f.Embedding.Query != nil {
		t.Fatalf("unset: %+v %v", f.Embedding, err)
	}
}

func conversionYAML(extra string) string {
	return "knowledge:\n  conversion:\n    enabled: true\n    gatewayUrl: https://system-gateway:8443/mcp\n    tokenUrl: https://idp/realms/x/protocol/openid-connect/token\n    clientId: cmi-ingest\n    clientSecretFile: /run/secrets/x\n" +
		"    workloadTenant: system\n    workloadSubject: svc-cmi-ingest\n    endpointUrl: http://cmi:8553\n" + extra
}

func TestConversionSettingsAndTheirDefaults(t *testing.T) {
	p := filepath.Join(t.TempDir(), "cmi.yaml")
	_ = os.WriteFile(p, []byte(conversionYAML("")), 0o600)
	f, err := Load(p)
	if err != nil {
		t.Fatal(err)
	}
	c := f.Knowledge.Conversion
	if c.ToolPrefix != "ingest__" || c.Concurrency != 4 || c.SandboxConcurrency != 8 || c.MaxAttempts != 6 || c.RunSeconds != 300 || c.TicketTTL != 5*time.Minute ||
		c.CallTimeout != 390*time.Second || c.JobTimeout != 15*time.Minute || c.Lease != 20*time.Minute {
		t.Fatalf("%+v", c)
	}
}

func TestConversionSettingsAreChecked(t *testing.T) {
	p := filepath.Join(t.TempDir(), "cmi.yaml")
	for name, extra := range map[string]string{
		"more concurrent conversions than the sandbox runs": "    concurrency: 9\n",
		"a limit of the sandbox of 2":                       "    sandboxConcurrency: 2\n    concurrency: 3\n",
		"a lease below the job timeout":                     "    lease: 10m\n",
		"a ticket that lives for hours":                     "    ticketTtl: 3h\n",
		"a negative interval":                               "    interval: -1s\n",
		"no attempts at all":                                "    maxAttempts: 99\n",
	} {
		_ = os.WriteFile(p, []byte(conversionYAML(extra)), 0o600)
		if _, err := Load(p); err == nil {
			t.Errorf("%s was accepted", name)
		}
	}
	_ = os.WriteFile(p, []byte("knowledge:\n  conversion:\n    enabled: true\n    gatewayUrl: https://g\n"), 0o600)
	if _, err := Load(p); err == nil {
		t.Error("an incomplete section was accepted")
	}
	_ = os.WriteFile(p, []byte("knowledge:\n  conversion:\n    enabled: false\n"), 0o600)
	if _, err := Load(p); err != nil {
		t.Errorf("a disabled section needs nothing: %v", err)
	}
}

func TestMaxMemoryTokensDefaultsAndIsRangeChecked(t *testing.T) {
	p := filepath.Join(t.TempDir(), "cmi.yaml")
	write := func(extra string) (*File, error) {
		_ = os.WriteFile(p, []byte("embedding:\n  baseUrl: http://127.0.0.1:8080/v1\n  model: e5\n"+extra), 0o600)
		return Load(p)
	}
	if f, err := write(""); err != nil || f.Embedding.MaxMemoryTokens != 1800 {
		t.Fatalf("%+v %v", f, err)
	}
	if f, err := write("  maxMemoryTokens: 900\n"); err != nil || f.Embedding.MaxMemoryTokens != 900 {
		t.Fatalf("%+v %v", f, err)
	}
	for _, v := range []string{"-1", "10", "9000"} {
		if _, err := write("  maxMemoryTokens: " + v + "\n"); err == nil {
			t.Fatalf("%s accepted", v)
		}
	}
}

func TestTheWriteTimeoutOfTheEmbedding(t *testing.T) {
	p := filepath.Join(t.TempDir(), "cmi.yaml")
	for line, want := range map[string]time.Duration{"": 0, "  writeTimeout: 3s\n": 3 * time.Second, "  writeTimeout: -1s\n": -1} { // 0: the store's default; -1: refused
		_ = os.WriteFile(p, []byte("embedding:\n  baseUrl: http://127.0.0.1:8080/v1\n  model: e5\n"+line), 0o600)
		f, err := Load(p)
		if (err != nil) != (want < 0) || err == nil && f.Embedding.WriteTimeout != want {
			t.Errorf("%q: %+v %v, want %v", line, f, err, want)
		}
	}
}

func pendingTTLFile(t *testing.T, line string) (*File, error) {
	t.Helper()
	p := filepath.Join(t.TempDir(), "cmi.yaml")
	body := "knowledge:\n  indexContext: false\n"
	if line != "" {
		body += "  " + line + "\n"
	}
	_ = os.WriteFile(p, []byte(body), 0o600)
	return Load(p)
}

// P6: the unit is spelled out, the range is 1 hour to 90 days, 0 switches the rule off, and the default is 7 days.
func TestPendingTTLIsParsedStrictly(t *testing.T) {
	for line, want := range map[string]time.Duration{
		"": 7 * 24 * time.Hour, "pendingTTL: 7d": 7 * 24 * time.Hour, "pendingTTL: 90d": 90 * 24 * time.Hour, "pendingTTL: 1h": time.Hour,
		"pendingTTL: 36h": 36 * time.Hour, "pendingTTL: 0": 0, "pendingTTL: 30d": 30 * 24 * time.Hour,
	} {
		f, err := pendingTTLFile(t, line)
		if err != nil {
			t.Errorf("%q: %v", line, err)
			continue
		}
		if got := f.PendingTTLValue(); got != want {
			t.Errorf("%q: got %v, want %v", line, got, want)
		}
	}
	for _, line := range []string{
		"pendingTTL: 7", "pendingTTL: 59m", "pendingTTL: 91d", "pendingTTL: 2160h1s", "pendingTTL: -7d", "pendingTTL: -1h", "pendingTTL: \"\"", "pendingTTL: 7days",
		"pendingTTL: seven", "pendingTTL: 1.5d", "pendingTTL: 0d", "pendingTTL: 0s", "pendingTTL: 1d12h", "pendingTTL: 7D", "pendingTTL: 3600", "pendingTTL: true", "pendingTTL: 1e3h", "pendingTTL: ' 7d'",
	} {
		if _, err := pendingTTLFile(t, line); err == nil {
			t.Errorf("%q was accepted", line)
		}
	}
	// no knowledge section at all: the default
	p := filepath.Join(t.TempDir(), "cmi.yaml")
	_ = os.WriteFile(p, []byte("limits:\n  writesPerMinute: 5\n"), 0o600)
	if f, err := Load(p); err != nil || f.PendingTTLValue() != 7*24*time.Hour {
		t.Fatalf("%v %v", f, err)
	}
	if (&File{}).PendingTTLValue() != 7*24*time.Hour {
		t.Fatal("no file, the default")
	}
}
