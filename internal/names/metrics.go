package names

import "github.com/prometheus/client_golang/prometheus"

// Metrics are the lookup counters. NewMetrics(nil) makes unregistered
// ones, for tests.
type Metrics struct {
	lookups     *prometheus.CounterVec
	tickers     *prometheus.CounterVec
	esiRequests *prometheus.CounterVec
	sdeRequests *prometheus.CounterVec
	budgetHold  prometheus.Counter
}

// NewMetrics creates the metrics and registers them on reg when it is not
// nil.
func NewMetrics(reg prometheus.Registerer) *Metrics {
	m := &Metrics{
		lookups: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "evekills_names_lookups_total",
			Help: "Character, corporation and alliance IDs looked up: cached, esi (asked /universe/names), missing (ESI refused it), failed.",
		}, []string{"result"}),
		tickers: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "evekills_names_tickers_total",
			Help: "Corporation and alliance tickers fetched from ESI: fetched, failed.",
		}, []string{"result"}),
		esiRequests: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "evekills_names_esi_requests_total",
			Help: "Requests to ESI for names and tickers, by status code.",
		}, []string{"code"}),
		sdeRequests: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "evekills_names_sde_requests_total",
			Help: "Requests to eve-sde-server for type names, by status code; 0 is a transport error.",
		}, []string{"code"}),
		budgetHold: prometheus.NewCounter(prometheus.CounterOpts{
			Name: "evekills_names_esi_budget_holds_total",
			Help: "ESI requests not made because the error budget was at or below the floor.",
		}),
	}
	// Every result starts at 0, so the first one counts in rate().
	for _, r := range []string{"cached", "esi", "missing", "failed"} {
		m.lookups.WithLabelValues(r)
	}
	for _, r := range []string{"fetched", "failed"} {
		m.tickers.WithLabelValues(r)
	}
	if reg != nil {
		reg.MustRegister(m.lookups, m.tickers, m.esiRequests, m.sdeRequests, m.budgetHold)
	}
	return m
}
