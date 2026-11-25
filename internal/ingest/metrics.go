package ingest

import (
	"strconv"
	"time"

	"github.com/prometheus/client_golang/prometheus"
)

// Metrics are the ingest counters. NewMetrics(nil) makes unregistered ones,
// for tests.
type Metrics struct {
	requests          *prometheus.CounterVec
	reqTime           *prometheus.HistogramVec
	liveNext          prometheus.Gauge
	livePointer       prometheus.Gauge
	liveKillmails     *prometheus.CounterVec
	liveSkipped       *prometheus.CounterVec
	liveUploaded      prometheus.Gauge
	historyDays       *prometheus.CounterVec
	historyKillmails  *prometheus.CounterVec
	historyPending    prometheus.Gauge
	historyLastSync   prometheus.Gauge
	backfillNext      prometheus.Gauge
	backfillKillmails *prometheus.CounterVec
	blocked           prometheus.Gauge
	zkillKillmails    prometheus.Gauge
	zkillDays         prometheus.Gauge
	daysImported      prometheus.Gauge
	oldestImported    prometheus.Gauge
	indexDone         prometheus.Gauge
	indexAfter        prometheus.Gauge
	indexTarget       prometheus.Gauge
	indexKillmails    prometheus.Counter
}

// NewMetrics creates the metrics and registers them on reg when it is not
// nil.
func NewMetrics(reg prometheus.Registerer) *Metrics {
	m := &Metrics{
		requests: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "evekills_r2z2_requests_total",
			Help: "Requests to R2Z2 by kind (sequence, ephemeral, totals, hashes, raw) and status code; 0 is a transport error.",
		}, []string{"kind", "code"}),
		reqTime: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Name:    "evekills_r2z2_request_duration_seconds",
			Help:    "Time of a request to R2Z2, body included, by kind.",
			Buckets: []float64{.025, .05, .1, .25, .5, 1, 2.5, 5, 10, 30, 60},
		}, []string{"kind"}),
		liveNext: prometheus.NewGauge(prometheus.GaugeOpts{
			Name: "evekills_live_next_sequence",
			Help: "The next R2Z2 sequence the live feed will fetch.",
		}),
		livePointer: prometheus.NewGauge(prometheus.GaugeOpts{
			Name: "evekills_live_pointer_sequence",
			Help: "The sequence R2Z2's sequence.json gave last; it trails the newest file by up to 51.",
		}),
		liveKillmails: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "evekills_live_killmails_total",
			Help: "Killmails stored from the live feed: new, or updated (sent again by zKillboard, or first imported from the archive).",
		}, []string{"result"}),
		liveSkipped: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "evekills_live_skipped_sequences_total",
			Help: "Sequences the live feed or its backfill moved past without a killmail: hole (missing while later ones exist), expired (gone from R2Z2 before being read), invalid (not a killmail).",
		}, []string{"reason"}),
		liveUploaded: prometheus.NewGauge(prometheus.GaugeOpts{
			Name: "evekills_live_last_upload_timestamp_seconds",
			Help: "uploaded_at of the newest killmail read from the live feed.",
		}),
		historyDays: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "evekills_history_days_total",
			Help: "Days of R2Z2's archive processed: imported, missing (no archive), failed.",
		}, []string{"result"}),
		historyKillmails: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "evekills_history_killmails_total",
			Help: "Killmails read from R2Z2's archive: new, known (already stored), invalid.",
		}, []string{"result"}),
		historyPending: prometheus.NewGauge(prometheus.GaugeOpts{
			Name: "evekills_history_pending_days",
			Help: "Days whose count in totals.json differs from the one last imported.",
		}),
		historyLastSync: prometheus.NewGauge(prometheus.GaugeOpts{
			Name: "evekills_history_last_sync_timestamp_seconds",
			Help: "When the history import last finished a pass with nothing left to import.",
		}),
		backfillNext: prometheus.NewGauge(prometheus.GaugeOpts{
			Name: "evekills_backfill_next_sequence",
			Help: "The next sequence the backfill of the feed published before the first start will fetch.",
		}),
		backfillKillmails: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "evekills_backfill_killmails_total",
			Help: "Killmails read by the backfill: stored, or kept (the live feed's copy was newer).",
		}, []string{"result"}),
		blocked: prometheus.NewGauge(prometheus.GaugeOpts{
			Name: "evekills_r2z2_blocked",
			Help: "1 while every request to R2Z2 is held after a 403 or 429.",
		}),
		zkillKillmails: prometheus.NewGauge(prometheus.GaugeOpts{
			Name: "evekills_history_zkill_killmails",
			Help: "Killmails zKillboard has, the sum of history/totals.json at the last read.",
		}),
		zkillDays: prometheus.NewGauge(prometheus.GaugeOpts{
			Name: "evekills_history_zkill_days",
			Help: "Days in history/totals.json at the last read.",
		}),
		daysImported: prometheus.NewGauge(prometheus.GaugeOpts{
			Name: "evekills_history_days_imported",
			Help: "Days of the archive imported at least once.",
		}),
		oldestImported: prometheus.NewGauge(prometheus.GaugeOpts{
			Name: "evekills_history_oldest_imported_day_timestamp_seconds",
			Help: "Midnight UTC of the oldest day imported: the import runs newest first, so this is how far back it has got.",
		}),
		indexDone: prometheus.NewGauge(prometheus.GaugeOpts{
			Name: "evekills_index_complete",
			Help: "1 once every stored killmail is in the participant index (characters, corporations, alliances).",
		}),
		indexAfter: prometheus.NewGauge(prometheus.GaugeOpts{
			Name: "evekills_index_backfill_after_killmail_id",
			Help: "The last killmail ID the index backfill has indexed; it walks the stored killmails in ID order.",
		}),
		indexTarget: prometheus.NewGauge(prometheus.GaugeOpts{
			Name: "evekills_index_backfill_target_killmail_id",
			Help: "The highest killmail ID stored when the index backfill started: where it ends.",
		}),
		indexKillmails: prometheus.NewCounter(prometheus.CounterOpts{
			Name: "evekills_index_backfill_killmails_total",
			Help: "Killmails the index backfill has indexed.",
		}),
	}
	// Every result starts at 0: rate() and increase() count nothing for a
	// series until its second sample, so a series born at its first Add
	// hides that Add. The backfill's first expiry, 16,111 sequences in one
	// step, showed as 0 that way.
	zero(m.liveKillmails, "new", "updated")
	zero(m.liveSkipped, "hole", "expired", "invalid")
	zero(m.historyDays, "imported", "missing", "failed")
	zero(m.historyKillmails, "new", "known", "invalid")
	zero(m.backfillKillmails, "stored", "kept")
	if reg != nil {
		reg.MustRegister(m.requests, m.reqTime, m.liveNext, m.livePointer, m.liveKillmails, m.liveSkipped,
			m.liveUploaded, m.historyDays, m.historyKillmails, m.historyPending, m.historyLastSync,
			m.backfillNext, m.backfillKillmails, m.blocked,
			m.zkillKillmails, m.zkillDays, m.daysImported, m.oldestImported,
			m.indexDone, m.indexAfter, m.indexTarget, m.indexKillmails)
	}
	return m
}

// zero creates the series of a counter for each value of its one label.
func zero(c *prometheus.CounterVec, values ...string) {
	for _, v := range values {
		c.WithLabelValues(v)
	}
}

// ObserveRequest is the r2z2.Client Observe hook.
func (m *Metrics) ObserveRequest(kind string, status int, took time.Duration) {
	m.requests.WithLabelValues(kind, strconv.Itoa(status)).Inc()
	m.reqTime.WithLabelValues(kind).Observe(took.Seconds())
	if status == 403 || status == 429 {
		m.blocked.Set(1)
	} else if status != 0 {
		m.blocked.Set(0)
	}
}
