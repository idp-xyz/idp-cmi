package api

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"idp-cmi/adapters/identity"
	"idp-cmi/adapters/store/postgres"
	"idp-cmi/internal/authorization"
	"idp-cmi/internal/observability"
	"idp-cmi/internal/pdp"
	"idp-cmi/internal/transport"
)

// exposition is what a scrape of m gets, one line a series.
func exposition(m *observability.Metrics) map[string]string {
	var b strings.Builder
	m.Write(&b)
	out := map[string]string{}
	for _, l := range strings.Split(b.String(), "\n") {
		if i := strings.LastIndex(l, " "); i > 0 && !strings.HasPrefix(l, "#") {
			out[l[:i]] = l[i+1:]
		}
	}
	return out
}

// ADR-0001 D99: a counter that appears with its first count begins at 1, and rate() and increase() see nothing in that: the first refusal
// after a start was never alerted on. So every outcome is there, at 0, before the first write.
func TestEveryWriteOutcomeIsExportedFromTheStart(t *testing.T) {
	m := observability.NewMetrics()
	(&API{Metrics: m}).Handler()
	got := exposition(m)
	for _, outcome := range []string{"stored", "flagged", "quota", "rate_limited", "rejected", "failed"} {
		if v := got[`idp_cmi_memory_writes_total{outcome="`+outcome+`"}`]; v != "0" {
			t.Errorf("%s is %q before the first write, want 0", outcome, v)
		}
	}
}

// ADR-0001 D99: a caller who left is answered 499 and is not an error of the service; a deadline of the service's own is.
func TestACallerWhoLeftIsNotAnError(t *testing.T) {
	left, leave := context.WithCancel(context.Background())
	leave()
	late, done := context.WithTimeout(context.Background(), -time.Second)
	defer done()
	for _, c := range []struct {
		name   string
		ctx    context.Context
		err    error
		status int
		logged bool
	}{
		{"the caller left", left, fmt.Errorf("query: %w", context.Canceled), 499, false},
		{"the caller left, and what failed is something else", left, errors.New("disk full"), 500, true},
		{"the caller left after a deadline of the service's own", left, context.DeadlineExceeded, 500, true},
		{"the caller waits, and something inside was cancelled", context.Background(), context.Canceled, 500, true},
		{"the request's own deadline passed", late, context.DeadlineExceeded, 500, true},
	} {
		var log bytes.Buffer
		a := &API{Log: slog.New(slog.NewTextHandler(&log, nil))}
		h := a.role(func(*http.Request, authorization.Principal) (int, any, error) { return 0, nil, c.err }, authorization.RoleWriter)
		r := httptest.NewRequest("POST", "/v1/memory/records", nil).WithContext(context.WithValue(c.ctx, principalKey, authorization.Principal{Roles: []string{authorization.RoleWriter}}))
		rec := httptest.NewRecorder()
		h(rec, r)
		if rec.Code != c.status || strings.Contains(log.String(), "request failed") != c.logged {
			t.Errorf("%s: answered %d (log %q), want %d, logged: %v", c.name, rec.Code, log.String(), c.status, c.logged)
		}
	}
}

// ADR-0001 D99: a handler that panics is a failure of its route, through the real stack: with no store, the first use of it panics. The route
// matters: the rules leave out what matched none.
func TestAPanicIsCountedOnItsRoute(t *testing.T) {
	prof := identity.Profile{Issuer: "i", Audience: "a", TenantClaim: "tenant_id", RolesClaim: "roles"}
	secret := []byte("a-development-secret-of-at-least-32-bytes")
	v, err := identity.NewDevVerifier(prof, secret)
	if err != nil {
		t.Fatal(err)
	}
	tok, err := identity.DevToken(secret, prof, "bob", "11111111-1111-1111-1111-111111111111", []string{authorization.RoleWriter}, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	m := observability.NewMetrics()
	h := (&API{Auth: v, Metrics: m, Log: slog.New(slog.NewTextHandler(io.Discard, nil))}).Handler()
	r := httptest.NewRequest("POST", "/v1/memory/records", strings.NewReader("{}"))
	r.Header.Set("Authorization", "Bearer "+tok)
	func() {
		defer func() {
			if recover() == nil {
				t.Error("the panic was swallowed: net/http closes the connection on it")
			}
		}()
		h.ServeHTTP(httptest.NewRecorder(), r)
	}()
	got := exposition(m)
	for series, want := range map[string]string{
		`idp_cmi_http_requests_total{route="POST /v1/memory/records",status="500"}`:    "1",
		`idp_cmi_http_request_duration_seconds_count{route="POST /v1/memory/records"}`: "1",
		`idp_cmi_memory_writes_total{outcome="failed"}`:                                "1",
	} {
		if got[series] != want {
			t.Errorf("%s is %q, want %s", series, got[series], want)
		}
	}
	if t.Failed() {
		for s, n := range got {
			if strings.HasPrefix(s, "idp_cmi_http_requests_total") || strings.HasPrefix(s, "idp_cmi_memory") {
				t.Log(s, n)
			}
		}
	}
}

// The same while the policy decision point is asked: the PDP is not down, its question was withdrawn.
func TestACallerWhoLeftDuringThePolicyDecisionIsNotAnError(t *testing.T) {
	asked := make(chan struct{})
	policy := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body) // the server sees the caller leave once the body is read
		close(asked)
		<-r.Context().Done()
	}))
	defer policy.Close()
	ctx, leave := context.WithCancel(context.Background())
	go func() { <-asked; leave() }()
	var log bytes.Buffer
	a := &API{Log: slog.New(slog.NewTextHandler(&log, nil)), PDP: &pdp.Client{URL: policy.URL}, PDPOnError: "deny"}
	h := a.role(func(r *http.Request, p authorization.Principal) (int, any, error) {
		_, err := a.authorize(r, p, "memory.write", pdp.Resource{Kind: "memory"}, "")
		return http.StatusCreated, nil, err
	}, authorization.RoleWriter)
	r := httptest.NewRequest("POST", "/v1/memory/records", nil).WithContext(context.WithValue(ctx, principalKey, authorization.Principal{Roles: []string{authorization.RoleWriter}}))
	rec := httptest.NewRecorder()
	h(rec, r)
	if rec.Code != StatusCallerLeft || log.Len() != 0 {
		t.Errorf("answered %d (log %q), want 499 and nothing in the log", rec.Code, log.String())
	}
}

func TestTheOutcomeOfAWrite(t *testing.T) {
	for _, c := range []struct {
		err     error
		flagged bool
		status  int
		want    writeOutcome
	}{
		{nil, false, 0, writeStored},
		{nil, true, 0, writeFlagged},
		{transport.Fail(429, "RATE_LIMITED", ""), false, 429, writeRateLimited},
		{transport.Fail(429, "QUOTA_EXCEEDED", ""), false, 429, writeQuota},
		{transport.Fail(400, "BAD_REQUEST", ""), false, 400, writeRejected},
		{transport.Fail(403, "PDP_DENIED", ""), false, 403, writeRejected},
		{transport.Fail(503, "PDP_UNAVAILABLE", ""), false, 503, writeFailed},
		{&postgres.Error{Code: "INVALID"}, false, 422, writeRejected},
		{&postgres.Error{Code: "FORBIDDEN"}, false, 403, writeRejected},
		{&postgres.Error{Code: "CONFLICT"}, false, 409, writeRejected},
		{fmt.Errorf("wrapped: %w", &postgres.Error{Code: "SUBJECT_ERASING"}), false, 409, writeRejected},
		{&postgres.Error{Code: "a code nobody gave a status"}, false, 500, writeFailed},
		{errors.New("connection reset"), false, 500, writeFailed},
		{context.DeadlineExceeded, false, 500, writeFailed},
	} {
		if c.err != nil {
			if pb := problemOf(c.err); pb.Status != c.status {
				t.Errorf("%v: status %d, want %d", c.err, pb.Status, c.status)
			}
		}
		if got := outcomeOf(c.err, c.flagged); got != c.want {
			t.Errorf("%v (flagged: %v): %s, want %s", c.err, c.flagged, writeOutcomeNames[got], writeOutcomeNames[c.want])
		}
	}
	if s := fmt.Sprint(problemOf(errors.New("password=secret"))); strings.Contains(s, "secret") {
		t.Errorf("the answer tells what failed: %s", s)
	}
}

// ADR-0001 D99: a caller who breaks off while sending the body left like any other. A body that is wrong with the caller still there is the
// caller's mistake, and so is one that comes too slowly for the server's read timeout, which net/http ends the same way.
func TestACallerWhoBreaksOffTheBodyIsNotARejectedWrite(t *testing.T) {
	prof := identity.Profile{Issuer: "i", Audience: "a", TenantClaim: "tenant_id", RolesClaim: "roles"}
	secret := []byte("a-development-secret-of-at-least-32-bytes")
	v, err := identity.NewDevVerifier(prof, secret)
	if err != nil {
		t.Fatal(err)
	}
	tok, err := identity.DevToken(secret, prof, "bob", "11111111-1111-1111-1111-111111111111", []string{authorization.RoleWriter}, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	const part = `{"content": "likes`
	for _, c := range []struct {
		name     string
		body     string
		length   int // Content-Length
		leaves   bool
		timeout  time.Duration // the server's
		status   string
		rejected string
	}{
		{"breaks off", part, 1000, true, 0, "499", "0"},
		{"sends all of a body that is not JSON", part, len(part), false, 0, "400", "1"},
		{"sends more than a body may have", strings.Repeat(" ", MaxBody+1), MaxBody + 1, false, 0, "400", "1"},
		{"is too slow for the server", part, 1000, false, 200 * time.Millisecond, "400", "1"},
	} {
		t.Run(c.name, func(t *testing.T) {
			m := observability.NewMetrics()
			srv := httptest.NewUnstartedServer((&API{Auth: v, Metrics: m, Log: slog.New(slog.NewTextHandler(io.Discard, nil))}).Handler())
			srv.Config.ReadTimeout = c.timeout
			srv.Start()
			defer srv.Close()
			conn, err := net.Dial("tcp", srv.Listener.Addr().String())
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Close()
			fmt.Fprintf(conn, "POST /v1/memory/records HTTP/1.1\r\nHost: cmi\r\nAuthorization: Bearer %s\r\nContent-Length: %d\r\n\r\n%s", tok, c.length, c.body)
			if c.leaves {
				time.Sleep(50 * time.Millisecond) // the handler is reading the body
				conn.Close()
			}
			counted := func() map[string]string {
				out := map[string]string{}
				for s, n := range exposition(m) {
					if strings.HasPrefix(s, "idp_cmi_http_requests_total") {
						out[s] = n
					}
				}
				return out
			}
			for end := time.Now().Add(10 * time.Second); len(counted()) == 0; time.Sleep(10 * time.Millisecond) {
				if time.Now().After(end) {
					t.Fatal("the request was not counted within 10 s")
				}
			}
			if got := counted(); len(got) != 1 || got[`idp_cmi_http_requests_total{route="POST /v1/memory/records",status="`+c.status+`"}`] != "1" {
				t.Errorf("counted %v, want one %s", got, c.status)
			}
			for _, outcome := range writeOutcomeNames {
				want := "0"
				if outcome == "rejected" {
					want = c.rejected
				}
				if got := exposition(m)[`idp_cmi_memory_writes_total{outcome="`+outcome+`"}`]; got != want {
					t.Errorf("%s is %s, want %s", outcome, got, want)
				}
			}
		})
	}
}
