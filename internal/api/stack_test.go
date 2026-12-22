package api

import (
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"

	"idp-cmi/adapters/identity"
	"idp-cmi/internal/observability"
)

// ADR-0001 D98: the pattern a request matched reaches the metric's route label and the span's name through the real stack (tracing, then
// the metrics, then authenticate, which hands the mux a copy of the request). The latency alert reads route="POST /v1/context/resolve".
func TestTheRoutePatternReachesTheMetricAndTheSpanThroughTheRealStack(t *testing.T) {
	prof := identity.Profile{Issuer: "i", Audience: "a", TenantClaim: "tenant_id", RolesClaim: "roles"}
	secret := []byte("a-development-secret-of-at-least-32-bytes")
	v, err := identity.NewDevVerifier(prof, secret)
	if err != nil {
		t.Fatal(err)
	}
	// a role that no route wants: every route answers 403 before it needs a database
	tok, err := identity.DevToken(secret, prof, "bob", "11111111-1111-1111-1111-111111111111", []string{"nobody"}, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	m := observability.NewMetrics()
	a := &API{Auth: v, Metrics: m, Log: slog.New(slog.NewTextHandler(io.Discard, nil)), Version: "t"}
	spans := tracetest.NewInMemoryExporter()
	h := observability.HTTPMiddleware(sdktrace.NewTracerProvider(sdktrace.WithSyncer(spans)), "idp-cmi/test", a.Handler())
	call := func(method, path, token string, want int) {
		t.Helper()
		r := httptest.NewRequest(method, path, strings.NewReader("{}"))
		if token != "" {
			r.Header.Set("Authorization", "Bearer "+token)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, r)
		if rec.Code != want {
			t.Fatalf("%s %s: %d %s", method, path, rec.Code, rec.Body)
		}
	}
	call(http.MethodPost, "/v1/context/resolve", tok, 403)
	call(http.MethodGet, "/v1/knowledge/documents/SECRET-77", tok, 403)
	call(http.MethodGet, "/version", "", 200)
	call(http.MethodPost, "/v1/context/resolve", "", 401) // refused before the mux: no route
	call(http.MethodGet, "/nowhere", tok, 404)

	var b strings.Builder
	m.Write(&b)
	for _, want := range []string{
		`idp_cmi_http_requests_total{route="POST /v1/context/resolve",status="403"} 1`,
		`idp_cmi_http_request_duration_seconds_count{route="POST /v1/context/resolve"} 1`,
		`idp_cmi_http_requests_total{route="GET /v1/knowledge/documents/{id}",status="403"} 1`,
		`idp_cmi_http_requests_total{route="GET /version",status="200"} 1`,
		`idp_cmi_http_requests_total{route="unmatched",status="401"} 1`,
		`idp_cmi_http_requests_total{route="unmatched",status="404"} 1`,
	} {
		if !strings.Contains(b.String(), want+"\n") {
			t.Errorf("no %s", want)
		}
	}
	if strings.Contains(b.String(), "SECRET") {
		t.Error("a path is in a label")
	}
	names := map[string]bool{}
	for _, s := range spans.GetSpans() {
		names[s.Name] = true
	}
	if !names["POST /v1/context/resolve"] || !names["GET /v1/knowledge/documents/{id}"] {
		t.Errorf("the spans' names: %v", names)
	}
	if t.Failed() {
		for _, l := range strings.Split(b.String(), "\n") {
			if strings.HasPrefix(l, "idp_cmi_http_requests_total") {
				t.Log(l)
			}
		}
	}
}
