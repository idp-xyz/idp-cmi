package observability

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"sync/atomic"
	"testing"
)

// ADR-0001 D97: the metrics listener carries the worker's probes, and says at once when it cannot be bound.
func TestTheMetricsListenerHasProbesAndReportsAnAddressInUse(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close() // held: the address stays in use
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	var down atomic.Bool
	ready := func(context.Context) error {
		if down.Load() {
			return errors.New("connection refused to db.internal:5432")
		}
		return nil
	}
	if _, _, err := ServeMetrics(ln.Addr().String(), NewMetrics(), ready, log); err == nil {
		t.Fatal("an address in use was accepted")
	}
	srv, _, err := ServeMetrics("127.0.0.1:0", NewMetrics(), ready, log)
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()
	get := func(path string) (int, string) {
		resp, err := http.Get("http://" + srv.Addr + path)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(b)
	}
	for _, p := range []string{"/healthz", "/readyz", "/metrics"} {
		if st, _ := get(p); st != 200 {
			t.Errorf("%s: %d", p, st)
		}
	}
	down.Store(true)
	if st, body := get("/readyz"); st != 503 || body != "not ready\n" { // the reason (an address) is not told
		t.Errorf("not ready: %d %q", st, body)
	}
	if st, _ := get("/healthz"); st != 200 {
		t.Errorf("alive though not ready: %d", st)
	}
}
