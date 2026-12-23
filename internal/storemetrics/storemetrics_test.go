package storemetrics

import (
	"context"
	"net"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"idp-cmi/adapters/store/postgres"
	"idp-cmi/internal/observability"
)

// The bound of ADR-0001 D99: Prometheus gives a scrape 10 seconds, and one that takes longer loses idp_cmi_db_up with everything else, so
// the alert that comes says "no API" and not "no database".
const scrapeBound = 3 * time.Second

// A database that takes the connection and never answers (a network policy that drops the packets looks the same) is told by a scrape that
// still answers in time.
func TestAScrapeAnswersWhileTheDatabaseHangs(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	var asked atomic.Int32
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			defer c.Close() // held open, and never answered
			asked.Add(1)
		}
	}()
	pool, err := pgxpool.New(context.Background(), "postgres://svc:x@"+ln.Addr().String()+"/cmi?sslmode=disable")
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	m := observability.NewMetrics()
	Register(m, &postgres.Store{Pool: pool})

	for i, scrape := range []string{"the first scrape", "the next one"} {
		if i > 0 {
			time.Sleep(reuse) // scrapes are further apart than this
		}
		start := time.Now()
		rec := httptest.NewRecorder()
		m.Handler().ServeHTTP(rec, httptest.NewRequest("GET", "/metrics", nil))
		if took := time.Since(start); took > scrapeBound {
			t.Errorf("%s took %v, want at most %v", scrape, took.Round(time.Millisecond), scrapeBound)
		}
		if n := asked.Load(); n != int32(i+1) {
			t.Errorf("%s: the database was asked %d times so far, want once a scrape", scrape, n)
		}
		if !strings.Contains(rec.Body.String(), "\nidp_cmi_db_up 0\n") {
			t.Errorf("%s does not say that the database is away", scrape)
		}
		for _, name := range []string{"idp_cmi_erasures_waiting_for_store", "idp_cmi_erasures_waiting_oldest_seconds", "idp_cmi_projection_pending", "idp_cmi_projection_oldest_age_seconds"} {
			if strings.Contains(rec.Body.String(), "\n"+name+" ") {
				t.Errorf("%s gives a value for %s, which only the database knows", scrape, name)
			}
		}
	}
}
