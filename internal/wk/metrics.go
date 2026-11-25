package wk

import "github.com/prometheus/client_golang/prometheus"

// Metrics are the compatibility layer's counters. NewMetrics(nil) makes
// unregistered ones, for tests.
type Metrics struct {
	connections *prometheus.GaugeVec
	live        prometheus.Counter
	pushed      *prometheus.CounterVec
	dropped     prometheus.Counter
	preloads    prometheus.Counter
	frames      *prometheus.CounterVec
	lookups     *prometheus.CounterVec
}

// NewMetrics creates the metrics and registers them on reg when it is not
// nil.
func NewMetrics(reg prometheus.Registerer) *Metrics {
	m := &Metrics{
		connections: prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Name: "evekills_compat_connections",
			Help: "Open wanderer-kills connections: sse, or websocket by protocol version (v1, v2).",
		}, []string{"kind"}),
		live: prometheus.NewCounter(prometheus.CounterOpts{
			Name: "evekills_compat_live_killmails_total",
			Help: "Killmails from the live feed passed to the subscribers.",
		}),
		pushed: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "evekills_compat_killmails_sent_total",
			Help: "Killmails sent to clients: sse, websocket (live) or preload.",
		}, []string{"kind"}),
		dropped: prometheus.NewCounter(prometheus.CounterOpts{
			Name: "evekills_compat_dropped_subscribers_total",
			Help: "Subscribers closed because they fell more than 1000 killmails behind.",
		}),
		preloads: prometheus.NewCounter(prometheus.CounterOpts{
			Name: "evekills_compat_preloads_total",
			Help: "Preloads run on a channel join or system subscription.",
		}),
		frames: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "evekills_compat_frames_total",
			Help: "Phoenix messages received, by event.",
		}, []string{"event"}),
		lookups: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "evekills_compat_killmail_lookups_total",
			Help: "GET /api/v1/killmail/{id}: found or not_found.",
		}, []string{"result"}),
	}
	// Every kind starts at 0: the first event counts in rate(), and with no
	// client connected the connections read 0 rather than nothing, which
	// is what the alert on SSE clients compares.
	for _, k := range []string{"sse", "v1", "v2"} {
		m.connections.WithLabelValues(k)
	}
	for _, k := range []string{"sse", "websocket", "preload"} {
		m.pushed.WithLabelValues(k)
	}
	for _, e := range []string{"heartbeat", "phx_join", "phx_leave", "subscribe_systems", "unsubscribe_systems",
		"subscribe_characters", "unsubscribe_characters", "get_status", "other", "invalid"} {
		m.frames.WithLabelValues(e)
	}
	for _, r := range []string{"found", "not_found"} {
		m.lookups.WithLabelValues(r)
	}
	if reg != nil {
		reg.MustRegister(m.connections, m.live, m.pushed, m.dropped, m.preloads, m.frames, m.lookups)
	}
	return m
}
