// Package storemetrics registers what the store knows as metrics: the projection backlog, the erasures that wait for the object store,
// whether the database answers, and the embedding failures the store reports. It belongs to every run form of the service (ADR-0001
// D97), so it hangs on the store and not on the API's handler.
package storemetrics

import (
	"context"
	"time"

	"idp-cmi/adapters/store/postgres"
	"idp-cmi/internal/embedwire"
	"idp-cmi/internal/observability"
)

// Register exposes the store's metrics and sets its failure hooks. Call it before anything uses the store; calling it again with the
// same registry changes nothing. The gauges are read from the database at scrape time with a short timeout, so every process gives the
// same numbers; a query that fails reports nothing rather than a wrong zero.
func Register(m *observability.Metrics, s *postgres.Store) {
	failures := m.Counter("idp_cmi_embed_failures_total", embedwire.FailuresHelp, "kind", "role")
	s.OnEmbedFailure = func(kind string) { failures.Inc(kind, "documents") }
	probeFailures := m.Counter("idp_cmi_embed_probe_failures_total", "Probe texts the embedding endpoint refused (by role): the endpoint is failing, or the probe text is refused by its configuration.", "role")
	s.OnProbeFailure = func() { probeFailures.Inc("documents") }
	one := func(v float64) []observability.LabeledValue { return []observability.LabeledValue{{Value: v}} }
	m.GaugeFunc("idp_cmi_erasures_waiting_for_store", "Erasures held up because the object store of the originals cannot be reached (all tenants, from the database).", nil, func() []observability.LabeledValue {
		n, _ := s.WaitingErasures()
		if n < 0 {
			return nil
		}
		return one(float64(n))
	})
	m.GaugeFunc("idp_cmi_erasures_waiting_oldest_seconds", "How long the longest-waiting such erasure has been waiting (0 when none).", nil, func() []observability.LabeledValue {
		n, age := s.WaitingErasures()
		if n < 0 {
			return nil
		}
		return one(age)
	})
	projection := func(pick func(n int, age float64) float64) func() []observability.LabeledValue {
		return func() []observability.LabeledValue {
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			n, age, err := s.ProjectionTotals(ctx)
			if err != nil {
				return nil
			}
			return one(pick(n, age))
		}
	}
	m.GaugeFunc("idp_cmi_projection_pending", "Embedding projection events not yet processed (all tenants).", nil, projection(func(n int, _ float64) float64 { return float64(n) }))
	m.GaugeFunc("idp_cmi_projection_oldest_age_seconds", "Age of the oldest unprocessed projection event (0 when none).", nil, projection(func(_ int, age float64) float64 { return age }))
	m.GaugeFunc("idp_cmi_db_up", "1 when the database answers, 0 when it does not.", nil, func() []observability.LabeledValue {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		if s.Pool.Ping(ctx) != nil {
			return one(0)
		}
		return one(1)
	})
}
