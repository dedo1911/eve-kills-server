package ingest

import (
	"strconv"
	"time"

	"github.com/prometheus/client_golang/prometheus"
)

// Metrics are the ingest counters. NewMetrics(nil) makes unregistered ones,
// for tests.
type Metrics struct {
	requests            *prometheus.CounterVec
	reqTime             *prometheus.HistogramVec
	liveNext            prometheus.Gauge
	livePointer         prometheus.Gauge
	liveKillmails       *prometheus.CounterVec
	liveSkipped         *prometheus.CounterVec
	liveUploaded        prometheus.Gauge
	historyDays         *prometheus.CounterVec
	historyKillmails    *prometheus.CounterVec
	historyPending      prometheus.Gauge
	historyLastSync     prometheus.Gauge
	backfillNext        prometheus.Gauge
	backfillKillmails   *prometheus.CounterVec
	blocked             prometheus.Gauge
	zkillKillmails      prometheus.Gauge
	zkillDays           prometheus.Gauge
	daysImported        prometheus.Gauge
	oldestImported      prometheus.Gauge
	indexDone           prometheus.Gauge
	indexAfter          prometheus.Gauge
	indexTarget         prometheus.Gauge
	indexKillmails      prometheus.Counter
	searchDone          prometheus.Gauge
	searchAfter         prometheus.Gauge
	searchTarget        prometheus.Gauge
	searchKillmails     prometheus.Counter
	valuesKillmails     *prometheus.CounterVec
	valuesAfter         prometheus.Gauge
	valuesTarget        prometheus.Gauge
	valuesDone          prometheus.Gauge
	priceTypes          prometheus.Gauge
	priceRequests       *prometheus.CounterVec
	priceBlocked        prometheus.Gauge
	linePrices          *prometheus.CounterVec
	linePricesAfter     prometheus.Gauge
	linePricesTarget    prometheus.Gauge
	linePricesDone      prometheus.Gauge
	statsDone           prometheus.Gauge
	statsAfter          prometheus.Gauge
	statsTarget         prometheus.Gauge
	statsKillmails      prometheus.Counter
	intelDone           prometheus.Gauge
	intelAfter          prometheus.Gauge
	intelDay            prometheus.Gauge
	intelTarget         prometheus.Gauge
	intelKillmails      prometheus.Counter
	intelExpired        prometheus.Counter
	intelExpiry         prometheus.Gauge
	intelExpiryAt       prometheus.Gauge
	monthlyDone         prometheus.Gauge
	monthlyAfter        prometheus.Gauge
	monthlyTarget       prometheus.Gauge
	monthlyKillmails    prometheus.Counter
	activityDone        prometheus.Gauge
	activityAfter       prometheus.Gauge
	activityDay         prometheus.Gauge
	activityTarget      prometheus.Gauge
	activityKillmails   prometheus.Counter
	activityExpired     prometheus.Counter
	activityExpiry      prometheus.Gauge
	activityExpiryAt    prometheus.Gauge
	valueIndexDone      prometheus.Gauge
	valueIndexDay       prometheus.Gauge
	valueIndexTarget    prometheus.Gauge
	valueIndexKillmails prometheus.Counter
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
			Help: "The sequence R2Z2's sequence.json gave at the live feed's start, its only read; it trailed the newest file by up to 51 then.",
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
		searchDone: prometheus.NewGauge(prometheus.GaugeOpts{
			Name: "evekills_search_index_complete",
			Help: "1 once every stored killmail is in the search index (solar systems, ship types).",
		}),
		searchAfter: prometheus.NewGauge(prometheus.GaugeOpts{
			Name: "evekills_search_index_backfill_after_killmail_id",
			Help: "The last killmail ID the search index backfill has indexed; it walks the stored killmails in ID order.",
		}),
		searchTarget: prometheus.NewGauge(prometheus.GaugeOpts{
			Name: "evekills_search_index_backfill_target_killmail_id",
			Help: "The highest killmail ID stored when the search index backfill started: where it ends.",
		}),
		searchKillmails: prometheus.NewCounter(prometheus.CounterOpts{
			Name: "evekills_search_index_backfill_killmails_total",
			Help: "Killmails the search index backfill has indexed.",
		}),
		valuesKillmails: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "evekills_values_killmails_total",
			Help: "Archived killmails the value pass handled: computed (rewritten with values), kept (the live feed's copy had replaced it).",
		}, []string{"result"}),
		valuesAfter: prometheus.NewGauge(prometheus.GaugeOpts{
			Name: "evekills_values_walk_after_killmail_id",
			Help: "The last killmail ID the value pass has walked past; it walks the stored killmails in ID order.",
		}),
		valuesTarget: prometheus.NewGauge(prometheus.GaugeOpts{
			Name: "evekills_values_walk_target_killmail_id",
			Help: "The highest killmail ID stored when the value pass started its walk: where it ends.",
		}),
		valuesDone: prometheus.NewGauge(prometheus.GaugeOpts{
			Name: "evekills_values_complete",
			Help: "1 once the value pass has walked every stored killmail; later archived killmails are computed as they come.",
		}),
		priceTypes: prometheus.NewGauge(prometheus.GaugeOpts{
			Name: "evekills_prices_types",
			Help: "Types with zKillboard's price history stored.",
		}),
		priceRequests: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "evekills_prices_requests_total",
			Help: "Requests to zKillboard's /api/prices/{typeID}/ by status code; 0 is a transport error.",
		}, []string{"code"}),
		priceBlocked: prometheus.NewGauge(prometheus.GaugeOpts{
			Name: "evekills_prices_blocked",
			Help: "1 while every request to zKillboard's price API is held after a 429 or a 403.",
		}),
		linePrices: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "evekills_killmail_prices_total",
			Help: "Killmails whose item line prices were computed, by source (value: the value pass, with an archived killmail's values; live: a killmail from the live feed or its backfill; walk: the walk over the killmails stored before the prices existed) and result (written; missing: an attempt failed, tried again later; failed: given up after its attempts, or unreadable; kept: the killmail had its prices already). Retries of failed killmails count as live.",
		}, []string{"source", "result"}),
		linePricesAfter: prometheus.NewGauge(prometheus.GaugeOpts{
			Name: "evekills_killmail_prices_walk_after_killmail_id",
			Help: "The last killmail ID the prices walk has walked past; it walks the killmails stored before the prices existed, in ID order.",
		}),
		linePricesTarget: prometheus.NewGauge(prometheus.GaugeOpts{
			Name: "evekills_killmail_prices_walk_target_killmail_id",
			Help: "The highest killmail ID stored when the prices walk started: where it ends.",
		}),
		linePricesDone: prometheus.NewGauge(prometheus.GaugeOpts{
			Name: "evekills_killmail_prices_complete",
			Help: "1 once the prices walk has walked every stored killmail; later ones are priced as they come.",
		}),
		statsDone: prometheus.NewGauge(prometheus.GaugeOpts{
			Name: "evekills_stats_complete",
			Help: "1 once every stored killmail is in the statistics per character, corporation and alliance.",
		}),
		statsAfter: prometheus.NewGauge(prometheus.GaugeOpts{
			Name: "evekills_stats_backfill_after_killmail_id",
			Help: "The last killmail ID the stats backfill has counted; it walks the stored killmails in ID order.",
		}),
		statsTarget: prometheus.NewGauge(prometheus.GaugeOpts{
			Name: "evekills_stats_backfill_target_killmail_id",
			Help: "The highest killmail ID stored when the stats backfill started: where it ends.",
		}),
		statsKillmails: prometheus.NewCounter(prometheus.CounterOpts{
			Name: "evekills_stats_backfill_killmails_total",
			Help: "Killmails the stats backfill has counted.",
		}),
		intelDone: prometheus.NewGauge(prometheus.GaugeOpts{
			Name: "evekills_intel_complete",
			Help: "1 once every stored killmail of the days Pilot Intel keeps is counted.",
		}),
		intelAfter: prometheus.NewGauge(prometheus.GaugeOpts{
			Name: "evekills_intel_backfill_after_killmail_id",
			Help: "The last killmail ID the intel backfill has counted; it walks the days kept in day order, then ID order.",
		}),
		intelDay: prometheus.NewGauge(prometheus.GaugeOpts{
			Name: "evekills_intel_backfill_day_timestamp_seconds",
			Help: "Midnight UTC of the day the intel backfill is walking, 0 before it starts.",
		}),
		intelTarget: prometheus.NewGauge(prometheus.GaugeOpts{
			Name: "evekills_intel_backfill_target_killmails",
			Help: "Killmails stored on the days the intel backfill had left when it started.",
		}),
		intelKillmails: prometheus.NewCounter(prometheus.CounterOpts{
			Name: "evekills_intel_backfill_killmails_total",
			Help: "Killmails the intel backfill has counted.",
		}),
		intelExpired: prometheus.NewCounter(prometheus.CounterOpts{
			Name: "evekills_intel_expired_keys_total",
			Help: "Pilot Intel keys dropped because their day, or their ship's last use and loss, fell out of the days kept.",
		}),
		intelExpiry: prometheus.NewGauge(prometheus.GaugeOpts{
			Name: "evekills_intel_expiry_seconds",
			Help: "How long the last expiry pass over the Pilot Intel keys took.",
		}),
		monthlyDone: prometheus.NewGauge(prometheus.GaugeOpts{
			Name: "evekills_monthly_complete",
			Help: "1 once every stored killmail is in the monthly statistics per character, corporation and alliance.",
		}),
		monthlyAfter: prometheus.NewGauge(prometheus.GaugeOpts{
			Name: "evekills_monthly_backfill_after_killmail_id",
			Help: "The last killmail ID the monthly backfill has counted; it walks the stored killmails in ID order.",
		}),
		monthlyTarget: prometheus.NewGauge(prometheus.GaugeOpts{
			Name: "evekills_monthly_backfill_target_killmail_id",
			Help: "The highest killmail ID stored when the monthly backfill started: where it ends.",
		}),
		monthlyKillmails: prometheus.NewCounter(prometheus.CounterOpts{
			Name: "evekills_monthly_backfill_killmails_total",
			Help: "Killmails the monthly backfill has counted.",
		}),
		activityDone: prometheus.NewGauge(prometheus.GaugeOpts{
			Name: "evekills_activity_complete",
			Help: "1 once every killmail of the days kept is in the activity heatmap statistics.",
		}),
		activityAfter: prometheus.NewGauge(prometheus.GaugeOpts{
			Name: "evekills_activity_backfill_after_killmail_id",
			Help: "The last killmail ID the activity backfill has counted; it walks the days kept in day and ID order.",
		}),
		activityDay: prometheus.NewGauge(prometheus.GaugeOpts{
			Name: "evekills_activity_backfill_day_timestamp_seconds",
			Help: "Midnight UTC of the day the activity backfill is walking, 0 before it starts.",
		}),
		activityTarget: prometheus.NewGauge(prometheus.GaugeOpts{
			Name: "evekills_activity_backfill_target_killmails",
			Help: "Killmails stored on the days the activity backfill had left when it started.",
		}),
		activityKillmails: prometheus.NewCounter(prometheus.CounterOpts{
			Name: "evekills_activity_backfill_killmails_total",
			Help: "Killmails the activity backfill has counted.",
		}),
		activityExpired: prometheus.NewCounter(prometheus.CounterOpts{
			Name: "evekills_activity_expired_keys_total",
			Help: "Activity keys dropped with the days that fell out of the 92 kept.",
		}),
		activityExpiry: prometheus.NewGauge(prometheus.GaugeOpts{
			Name: "evekills_activity_expiry_seconds",
			Help: "How long the last expiry pass over the activity keys took.",
		}),
		activityExpiryAt: prometheus.NewGauge(prometheus.GaugeOpts{
			Name: "evekills_activity_expiry_timestamp_seconds",
			Help: "When the last expiry pass over the activity keys ended, 0 before the first.",
		}),
		intelExpiryAt: prometheus.NewGauge(prometheus.GaugeOpts{
			Name: "evekills_intel_expiry_timestamp_seconds",
			Help: "When the last expiry pass over the Pilot Intel keys ended, 0 before the first.",
		}),
		valueIndexDone: prometheus.NewGauge(prometheus.GaugeOpts{
			Name: "evekills_value_index_complete",
			Help: "1 once every stored killmail is in the value index (the search by value).",
		}),
		valueIndexDay: prometheus.NewGauge(prometheus.GaugeOpts{
			Name: "evekills_value_index_backfill_day_timestamp_seconds",
			Help: "Midnight UTC of the day the value index backfill is walking, newest day first, 0 before it starts; a search by value whose window starts after it is read from the index.",
		}),
		valueIndexTarget: prometheus.NewGauge(prometheus.GaugeOpts{
			Name: "evekills_value_index_backfill_target_killmails",
			Help: "Killmails stored on the days the value index backfill had left when it started.",
		}),
		valueIndexKillmails: prometheus.NewCounter(prometheus.CounterOpts{
			Name: "evekills_value_index_backfill_killmails_total",
			Help: "Killmails the value index backfill has walked, with a value or not.",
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
	zero(m.valuesKillmails, "computed", "kept")
	for _, source := range []string{"value", "live", "walk"} {
		for _, result := range []string{"written", "missing", "failed", "kept"} {
			m.linePrices.WithLabelValues(source, result)
		}
	}
	if reg != nil {
		reg.MustRegister(m.requests, m.reqTime, m.liveNext, m.livePointer, m.liveKillmails, m.liveSkipped,
			m.liveUploaded, m.historyDays, m.historyKillmails, m.historyPending, m.historyLastSync,
			m.backfillNext, m.backfillKillmails, m.blocked,
			m.zkillKillmails, m.zkillDays, m.daysImported, m.oldestImported,
			m.indexDone, m.indexAfter, m.indexTarget, m.indexKillmails,
			m.searchDone, m.searchAfter, m.searchTarget, m.searchKillmails,
			m.valuesKillmails, m.valuesAfter, m.valuesTarget, m.valuesDone, m.priceTypes, m.priceRequests, m.priceBlocked,
			m.linePrices, m.linePricesAfter, m.linePricesTarget, m.linePricesDone,
			m.statsDone, m.statsAfter, m.statsTarget, m.statsKillmails,
			m.intelDone, m.intelAfter, m.intelDay, m.intelTarget, m.intelKillmails,
			m.intelExpired, m.intelExpiry, m.intelExpiryAt,
			m.monthlyDone, m.monthlyAfter, m.monthlyTarget, m.monthlyKillmails,
			m.activityDone, m.activityAfter, m.activityDay, m.activityTarget, m.activityKillmails,
			m.activityExpired, m.activityExpiry, m.activityExpiryAt,
			m.valueIndexDone, m.valueIndexDay, m.valueIndexTarget, m.valueIndexKillmails)
	}
	return m
}

// zero creates the series of a counter for each value of its one label.
func zero(c *prometheus.CounterVec, values ...string) {
	for _, v := range values {
		c.WithLabelValues(v)
	}
}

// ObservePrices is the zkbprices.Client Observe hook.
func (m *Metrics) ObservePrices(status int, _ time.Duration) {
	m.priceRequests.WithLabelValues(strconv.Itoa(status)).Inc()
	switch {
	case status == 403 || status == 429:
		m.priceBlocked.Set(1)
	case status != 0:
		m.priceBlocked.Set(0)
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

// addPrices counts what a write did with the prices of one source.
func (m *Metrics) addPrices(source string, written, kept int) {
	m.linePrices.WithLabelValues(source, "written").Add(float64(written))
	m.linePrices.WithLabelValues(source, "kept").Add(float64(kept))
}
