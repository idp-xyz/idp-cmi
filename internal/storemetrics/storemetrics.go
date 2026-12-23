// Package storemetrics registers what the store knows as metrics: the projection backlog, the erasures that wait for the object store,
// whether the database answers, and the embedding failures the store reports. It belongs to every run form of the service (ADR-0001
// D97), so it hangs on the store and not on the API's handler.
package storemetrics

import (
	"context"
	"sync"
	"time"

	"idp-cmi/adapters/store/postgres"
	"idp-cmi/internal/embedwire"
	"idp-cmi/internal/observability"
)

// askTimeout bounds everything one scrape asks the database: the scrape answers within 3 seconds although the database hangs (D99).
const askTimeout = 2 * time.Second

// reuse is how long an answer serves the gauges: long enough for all of one scrape, shorter than any interval between two.
const reuse = time.Second

// gauges are read from the database; ask gives their values.
var gauges = map[string]string{
	"idp_cmi_db_up":                           "1 when the database answers, 0 when it does not.",
	"idp_cmi_erasures_waiting_for_store":      "Erasures held up because the object store of the originals cannot be reached (all tenants, from the database).",
	"idp_cmi_erasures_waiting_oldest_seconds": "How long the longest-waiting such erasure has been waiting (0 when none).",
	"idp_cmi_projection_pending":              "Embedding projection events not yet processed (all tenants).",
	"idp_cmi_projection_oldest_age_seconds":   "Age of the oldest unprocessed projection event (0 when none).",
}

// Register exposes the store's metrics and sets its failure hooks. Call it before anything uses the store; calling it again with the
// same registry changes nothing. The gauges are read from the database at scrape time, so every process gives the same numbers; all of a
// scrape's come from one question with one deadline, and what the database did not say has no value rather than a wrong zero.
func Register(m *observability.Metrics, s *postgres.Store) {
	failures := m.Counter("idp_cmi_embed_failures_total", embedwire.FailuresHelp, "kind", "role")
	s.OnEmbedFailure = func(kind string) { failures.Inc(kind, "documents") }
	probeFailures := m.Counter("idp_cmi_embed_probe_failures_total", "Probe texts the embedding endpoint refused (by role): the endpoint is failing, or the probe text is refused by its configuration.", "role")
	s.OnProbeFailure = func() { probeFailures.Inc("documents") }
	var mu sync.Mutex
	var answer map[string]float64
	var at time.Time
	for name, help := range gauges {
		m.GaugeFunc(name, help, nil, func() []observability.LabeledValue {
			mu.Lock()
			defer mu.Unlock()
			if time.Since(at) >= reuse {
				answer = ask(s)
				at = time.Now()
			}
			if v, ok := answer[name]; ok {
				return []observability.LabeledValue{{Value: v}}
			}
			return nil
		})
	}
}

// ask puts one question to the database: whether it answers and, if it does, what waits.
func ask(s *postgres.Store) map[string]float64 {
	ctx, cancel := context.WithTimeout(context.Background(), askTimeout)
	defer cancel()
	if s.Pool.Ping(ctx) != nil {
		return map[string]float64{"idp_cmi_db_up": 0}
	}
	out := map[string]float64{"idp_cmi_db_up": 1}
	if n, age := s.WaitingErasures(ctx); n >= 0 {
		out["idp_cmi_erasures_waiting_for_store"], out["idp_cmi_erasures_waiting_oldest_seconds"] = float64(n), age
	}
	if n, age, err := s.ProjectionTotals(ctx); err == nil {
		out["idp_cmi_projection_pending"], out["idp_cmi_projection_oldest_age_seconds"] = float64(n), age
	}
	return out
}
