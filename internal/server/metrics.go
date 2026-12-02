package server

import (
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/dedo1911/eve-kills-server/internal/store"
)

type metrics struct {
	requests  *prometheus.CounterVec
	duration  *prometheus.HistogramVec
	bytes     *prometheus.CounterVec
	inFlight  prometheus.Gauge
	clients   *prometheus.CounterVec
	killmails prometheus.Counter
	batchIDs  prometheus.Histogram
	// The search, by order: newest or value.
	searchDuration  *prometheus.HistogramVec
	searchExamined  *prometheus.HistogramVec
	searchTruncated prometheus.Counter
	// How each search by value was answered (store.ValuePaths).
	searchValuePath *prometheus.CounterVec
	names           clientNames
}

// searchSorts are the values of the sort label of the search metrics.
var searchSorts = []string{"newest", "value"}

func newMetrics(reg prometheus.Registerer, st *store.Store) *metrics {
	m := &metrics{
		requests: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "evekills_requests_total",
			Help: "HTTP requests by route and status code.",
		}, []string{"route", "code"}),
		duration: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Name:    "evekills_request_duration_seconds",
			Help:    "Time to answer a request, by route.",
			Buckets: []float64{.0001, .00025, .0005, .001, .0025, .005, .01, .025, .05, .1, .25, .5, 1, 2.5, 10, 60},
		}, []string{"route"}),
		bytes: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "evekills_response_bytes_total",
			Help: "Response body bytes sent (after compression), by route.",
		}, []string{"route"}),
		inFlight: prometheus.NewGauge(prometheus.GaugeOpts{
			Name: "evekills_requests_in_flight",
			Help: "Requests being answered, long polls included.",
		}),
		clients: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "evekills_client_requests_total",
			Help: "Requests by client: the product name at the start of the User-Agent.",
		}, []string{"client"}),
		killmails: prometheus.NewCounter(prometheus.CounterOpts{
			Name: "evekills_killmails_served_total",
			Help: "Killmails sent to clients.",
		}),
		batchIDs: prometheus.NewHistogram(prometheus.HistogramOpts{
			Name:    "evekills_batch_ids",
			Help:    "IDs asked for in one batch request.",
			Buckets: prometheus.ExponentialBuckets(1, 4, 6),
		}),
		searchDuration: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Name:    "evekills_search_duration_seconds",
			Help:    "Time to answer a search that got past the checks, by order: newest or value.",
			Buckets: []float64{.001, .0025, .005, .01, .025, .05, .1, .25, .5, 1, 2.5, 5, 10, 30, 60},
		}, []string{"sort"}),
		searchExamined: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Name:    "evekills_search_examined",
			Help:    "Index entries and records one search read, by order: newest or value.",
			Buckets: prometheus.ExponentialBuckets(100, 4, 9),
		}, []string{"sort"}),
		searchTruncated: prometheus.NewCounter(prometheus.CounterOpts{
			Name: "evekills_search_truncated_total",
			Help: "Searches by value that stopped at their cap and ranked only the newest part of the window.",
		}),
		searchValuePath: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "evekills_search_value_path_total",
			Help: "Searches by value by how they were answered: index (the value index), scan (every set small), backfill (scan: the value index does not cover the window yet), budget (scan: the index read too much).",
		}, []string{"path"}),
		names: clientNames{seen: map[string]bool{}},
	}
	for _, sort := range searchSorts {
		m.searchDuration.WithLabelValues(sort)
		m.searchExamined.WithLabelValues(sort)
	}
	for _, path := range store.ValuePaths {
		m.searchValuePath.WithLabelValues(path)
	}
	reg.MustRegister(m.requests, m.duration, m.bytes, m.inFlight, m.clients, m.killmails, m.batchIDs,
		m.searchDuration, m.searchExamined, m.searchTruncated, m.searchValuePath)
	if st != nil {
		reg.MustRegister(&storeCollector{st: st})
	}
	return m
}

func (m *metrics) observe(route, userAgent string, code, bytes int, d time.Duration) {
	m.requests.WithLabelValues(route, strconv.Itoa(code)).Inc()
	m.duration.WithLabelValues(route).Observe(d.Seconds())
	m.bytes.WithLabelValues(route).Add(float64(bytes))
	m.clients.WithLabelValues(m.names.of(userAgent)).Inc()
}

// searched records one search answered: its order, its time, what it read
// and whether it stopped at the cap.
func (m *metrics) searched(sort string, d time.Duration, examined int, truncated bool) {
	m.searchDuration.WithLabelValues(sort).Observe(d.Seconds())
	m.searchExamined.WithLabelValues(sort).Observe(float64(examined))
	if truncated {
		m.searchTruncated.Inc()
	}
}

// searchedByValue records how a search by value was answered.
func (m *metrics) searchedByValue(path string) {
	m.searchValuePath.WithLabelValues(path).Inc()
}

// maxClients caps the client label: past it, new names count as "other".
const maxClients = 64

type clientNames struct {
	mu   sync.Mutex
	seen map[string]bool
}

// of turns a User-Agent into a client label: "zkillbot/1.2 (+url)" gives
// "zkillbot", no header gives "none".
func (c *clientNames) of(ua string) string {
	name := ua
	if i := strings.IndexAny(name, "/ ;("); i >= 0 {
		name = name[:i]
	}
	if len(name) > 40 {
		name = name[:40]
	}
	for _, r := range name {
		if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '-' || r == '_' || r == '.') {
			return "other"
		}
	}
	if name == "" {
		return "none"
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.seen[name] {
		if len(c.seen) >= maxClients {
			return "other"
		}
		c.seen[name] = true
	}
	return name
}

// storeCollector reads the store at scrape time.
type storeCollector struct{ st *store.Store }

var (
	descKillmails = prometheus.NewDesc("evekills_store_killmails",
		"Killmails stored.", nil, nil)
	descDays = prometheus.NewDesc("evekills_store_days",
		"Days with at least one killmail stored.", nil, nil)
	descDisk = prometheus.NewDesc("evekills_store_disk_bytes",
		"Disk space the database uses: sstables, WAL, manifest.", nil, nil)
	descTables = prometheus.NewDesc("evekills_store_sstables",
		"Number of sstables.", nil, nil)
	descReadAmp = prometheus.NewDesc("evekills_store_read_amplification",
		"Sorted runs a point lookup may have to read.", nil, nil)
	descCompactions = prometheus.NewDesc("evekills_store_compactions_total",
		"Compactions run since the start.", nil, nil)
	descCacheHits = prometheus.NewDesc("evekills_store_block_cache_hits_total",
		"Block cache hits since the start.", nil, nil)
	descCacheMisses = prometheus.NewDesc("evekills_store_block_cache_misses_total",
		"Block cache misses since the start.", nil, nil)
	descCacheBytes = prometheus.NewDesc("evekills_store_block_cache_bytes",
		"Bytes in the block cache.", nil, nil)
	descPricesPending = prometheus.NewDesc("evekills_killmail_prices_pending",
		"Killmails from the live feed or its backfill waiting for the prices of their item lines.", nil, nil)
	descIntelStored = prometheus.NewDesc("evekills_intel_stored_killmails_total",
		"Killmails counted for Pilot Intel as they were stored (the backfill counts the others).", nil, nil)
	descActivityStored = prometheus.NewDesc("evekills_activity_stored_killmails_total",
		"Killmails counted in the activity heatmap statistics as they were stored (the backfill counts the others).", nil, nil)
)

func (c *storeCollector) Describe(ch chan<- *prometheus.Desc) {
	for _, d := range []*prometheus.Desc{descKillmails, descDays, descDisk, descTables, descReadAmp,
		descCompactions, descCacheHits, descCacheMisses, descCacheBytes, descPricesPending, descIntelStored, descActivityStored} {
		ch <- d
	}
}

func (c *storeCollector) Collect(ch chan<- prometheus.Metric) {
	ch <- prometheus.MustNewConstMetric(descKillmails, prometheus.GaugeValue, float64(c.st.Total()))
	ch <- prometheus.MustNewConstMetric(descDays, prometheus.GaugeValue, float64(len(c.st.Counts())))
	ch <- prometheus.MustNewConstMetric(descPricesPending, prometheus.GaugeValue, float64(c.st.PricesPending()))
	ch <- prometheus.MustNewConstMetric(descIntelStored, prometheus.CounterValue, float64(c.st.IntelStored()))
	ch <- prometheus.MustNewConstMetric(descActivityStored, prometheus.CounterValue, float64(c.st.ActivityStored()))
	m := c.st.Metrics()
	ch <- prometheus.MustNewConstMetric(descDisk, prometheus.GaugeValue, float64(m.DiskSpaceUsage()))
	ch <- prometheus.MustNewConstMetric(descTables, prometheus.GaugeValue, float64(m.Total().TablesCount))
	ch <- prometheus.MustNewConstMetric(descReadAmp, prometheus.GaugeValue, float64(m.ReadAmp()))
	ch <- prometheus.MustNewConstMetric(descCompactions, prometheus.CounterValue, float64(m.Compact.Count))
	ch <- prometheus.MustNewConstMetric(descCacheHits, prometheus.CounterValue, float64(m.BlockCache.Hits))
	ch <- prometheus.MustNewConstMetric(descCacheMisses, prometheus.CounterValue, float64(m.BlockCache.Misses))
	ch <- prometheus.MustNewConstMetric(descCacheBytes, prometheus.GaugeValue, float64(m.BlockCache.Size))
}
