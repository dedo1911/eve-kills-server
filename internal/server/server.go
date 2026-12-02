// Package server answers the HTTP API.
package server

import (
	"bufio"
	"compress/gzip"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/dedo1911/eve-kills-server/internal/killmail"
	"github.com/dedo1911/eve-kills-server/internal/store"
	"github.com/dedo1911/eve-kills-server/internal/zkbvalue"
)

const (
	// DefaultMaxBatch is how many IDs one batch request takes.
	DefaultMaxBatch = 1000
	// DefaultPageSize and MaxPageSize bound the killmails and feed pages.
	DefaultPageSize = 1000
	MaxPageSize     = 10000
	// MaxWait caps the long poll of the feed.
	MaxWait = 60 * time.Second
)

// Options configures the server.
type Options struct {
	Store    *store.Store
	Logger   *slog.Logger
	Registry prometheus.Registerer
	Version  string
	MaxBatch int
	// Status, when set, adds the ingest state to /v1/meta.
	Status func() any
	// Names, when set, names the lists of /stats/alltime.
	Names Namer
	// TypeGroups, when set, returns every ship type's group, nil until the
	// SDE is loaded: /stats/history sums types into groups with it.
	TypeGroups func() map[int32]int32
	// Geography, when set, returns the systems of every constellation and
	// region, nil until the SDE is loaded: the activity of constellations
	// and regions sums their systems with it.
	Geography func() *zkbvalue.Geography
}

// Server is the HTTP API.
type Server struct {
	store    *store.Store
	log      *slog.Logger
	version  string
	maxBatch int
	status   func() any
	names    Namer
	// typeGroups is Options.TypeGroups.
	typeGroups func() map[int32]int32
	// geography is Options.Geography.
	geography func() *zkbvalue.Geography
	mux       *http.ServeMux
	metrics   *metrics
	// searchExamine caps the entries one search page reads.
	searchExamine int
	// valueExamine caps the entries one search by value reads.
	valueExamine int
	// now is the clock, time.Now outside tests.
	now func() time.Time
}

// New builds the server.
func New(o Options) *Server {
	if o.MaxBatch <= 0 {
		o.MaxBatch = DefaultMaxBatch
	}
	if o.Logger == nil {
		o.Logger = slog.Default()
	}
	if o.Registry == nil {
		o.Registry = prometheus.NewRegistry()
	}
	s := &Server{
		store:    o.Store,
		log:      o.Logger,
		version:  o.Version,
		maxBatch: o.MaxBatch,
		status:   o.Status,
		names:    o.Names,

		typeGroups: o.TypeGroups,
		geography:  o.Geography,
		mux:        http.NewServeMux(),
		metrics:    newMetrics(o.Registry, o.Store),

		searchExamine: DefaultSearchExamine,
		valueExamine:  DefaultValueExamine,
		now:           time.Now,
	}
	s.handle("GET /{$}", "index", s.index)
	s.handle("GET /v1/meta", "meta", s.meta)
	s.handle("GET /v1/killmails", "killmails", s.killmails)
	s.handle("GET /v1/killmails/{id}", "killmail", s.killmail)
	s.handle("GET /v1/killmails/batch", "batch", s.batch)
	s.handle("POST /v1/killmails/batch", "batch", s.batch)
	s.handle("GET /v1/killmails/search", "search", s.search)
	s.handle("POST /v1/killmails/search", "search", s.search)
	s.handle("GET /v1/days", "days", s.days)
	s.handle("GET /v1/days/{day}", "day", s.day)
	s.handle("GET /v1/feed", "feed", s.feed)
	s.handle("GET /ephemeral/{file}", "r2z2_ephemeral", s.ephemeral)
	s.handle("GET /api/killID/{id}/{$}", "zkill_killid", s.zkillKillID)
	s.handle("GET /api/killID/{id}", "zkill_killid", s.zkillKillID)
	s.entityRoutes()
	s.alltimeRoutes()
	s.intelRoutes()
	s.historyRoutes()
	s.activityRoutes()
	// For checks from outside the pod (the kubelet uses ADMIN_ADDR).
	s.handle("GET /healthz", "healthz", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		w.Write([]byte("ok\n"))
	})
	s.handle("/", "other", func(w http.ResponseWriter, r *http.Request) {
		writeError(w, http.StatusNotFound, "not found")
	})
	return s
}

// handle registers a route under a fixed name for the metrics.
func (s *Server) handle(pattern, route string, h http.HandlerFunc) {
	s.mux.HandleFunc(pattern, func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		s.metrics.inFlight.Inc()
		rw := &recorder{ResponseWriter: w, code: http.StatusOK}
		defer func() {
			s.metrics.inFlight.Dec()
			s.metrics.observe(route, r.UserAgent(), rw.code, rw.bytes, time.Since(start))
		}()
		h(rw, r)
	})
}

// ServeHTTP adds CORS: the API is public and read-only.
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	h := w.Header()
	h.Set("Access-Control-Allow-Origin", "*")
	h.Set("Access-Control-Expose-Headers", "X-Next-After, X-Next-Before, X-Next-Before-Value, X-More, X-Truncated, X-Scanned-From, X-Last-Sequence, X-Complete")
	if r.Method == http.MethodOptions {
		h.Set("Access-Control-Allow-Methods", "GET, HEAD, POST")
		h.Set("Access-Control-Allow-Headers", "Content-Type")
		h.Set("Access-Control-Max-Age", "86400")
		w.WriteHeader(http.StatusNoContent)
		return
	}
	s.mux.ServeHTTP(w, r)
}

func (s *Server) meta(w http.ResponseWriter, r *http.Request) {
	counts := s.store.Counts()
	var first, last killmail.Day
	for d := range counts {
		if first == 0 || d < first {
			first = d
		}
		if d > last {
			last = d
		}
	}
	seq, uploaded := s.store.LastSequence()
	out := map[string]any{
		"version":   s.version,
		"killmails": s.store.Total(),
		"days":      len(counts),
		"live": map[string]any{
			"last_sequence":    seq,
			"last_uploaded_at": unixOrNil(uploaded),
		},
	}
	if first != 0 {
		out["first_day"] = first
		out["last_day"] = last
	}
	if s.status != nil {
		out["ingest"] = s.status()
	}
	w.Header().Set("Cache-Control", "no-cache")
	writeJSON(w, http.StatusOK, out)
}

// killmail answers one record.
func (s *Server) killmail(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	prices, ok := pricesFlag(w, r)
	if !ok {
		return
	}
	rec, _, found, err := s.store.Get(id)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	if !found {
		writeError(w, http.StatusNotFound, "killmail not found")
		return
	}
	s.metrics.killmails.Add(1)
	w.Header().Set("Content-Type", "application/json")
	rec, all := s.pricedRecord(prices, id, rec)
	w.Header().Set("Cache-Control", cacheControl("public, max-age=300", all))
	w.Write(rec)
}

// zkillKillID answers like https://zkillboard.com/api/killID/{id}/: an
// array with the killmail, empty when it is unknown.
func (s *Server) zkillKillID(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id <= 0 {
		writeError(w, http.StatusBadRequest, "bad killmail id")
		return
	}
	rec, _, found, err := s.store.Get(id)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "public, max-age=300")
	if !found {
		w.Write([]byte("[]"))
		return
	}
	s.metrics.killmails.Add(1)
	w.Write([]byte("["))
	w.Write(rec)
	w.Write([]byte("]"))
}

// batch answers an object from each ID found to its record, in the order
// asked; IDs not found are left out.
func (s *Server) batch(w http.ResponseWriter, r *http.Request) {
	prices, ok := pricesFlag(w, r)
	if !ok {
		return
	}
	var ids []int64
	if r.Method == http.MethodPost {
		var body struct {
			IDs []int64 `json:"ids"`
		}
		dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20))
		if err := dec.Decode(&body); err != nil {
			writeError(w, http.StatusBadRequest, `body: want {"ids": [...]}`)
			return
		}
		ids = body.IDs
	} else {
		for _, part := range strings.Split(r.URL.Query().Get("ids"), ",") {
			if part = strings.TrimSpace(part); part == "" {
				continue
			}
			id, err := strconv.ParseInt(part, 10, 64)
			if err != nil {
				writeError(w, http.StatusBadRequest, "bad id "+strconv.Quote(part))
				return
			}
			ids = append(ids, id)
		}
	}
	// Each ID once, in the order first asked.
	seen := make(map[int64]bool, len(ids))
	unique := ids[:0]
	for _, id := range ids {
		if !seen[id] {
			seen[id] = true
			unique = append(unique, id)
		}
	}
	ids = unique
	if len(ids) == 0 {
		writeError(w, http.StatusBadRequest, "no ids")
		return
	}
	if len(ids) > s.maxBatch {
		writeError(w, http.StatusBadRequest, "at most "+strconv.Itoa(s.maxBatch)+" ids per request")
		return
	}
	s.metrics.batchIDs.Observe(float64(len(ids)))
	out := s.compressed(w, r, "application/json")
	defer out.Close()
	out.WriteByte('{')
	n := 0
	for _, id := range ids {
		rec, _, found, err := s.store.Get(id)
		if err != nil {
			s.log.Error("batch", "killmail_id", id, "err", err)
			continue
		}
		if !found {
			continue
		}
		if n > 0 {
			out.WriteByte(',')
		}
		out.WriteString(`"` + strconv.FormatInt(id, 10) + `":`)
		out.Write(s.withPrices(prices, id, rec))
		n++
	}
	out.WriteByte('}')
	s.metrics.killmails.Add(float64(n))
}

// killmails pages through the whole archive in ID order, as JSON Lines.
// X-Next-After carries the after of the next page while there may be one.
func (s *Server) killmails(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	after, ok := queryInt(w, q.Get("after"), "after", 0)
	if !ok {
		return
	}
	limit, ok := pageSize(w, q.Get("limit"))
	if !ok {
		return
	}
	prices, ok := pricesFlag(w, r)
	if !ok {
		return
	}
	// The header goes before the body, so read the page first.
	type row struct {
		id  int64
		rec []byte
	}
	var rows []row
	err := s.store.ScanIDs(after, limit, func(id int64, rec []byte) error {
		rows = append(rows, row{id, append([]byte(nil), rec...)})
		return nil
	})
	if err != nil {
		s.fail(w, r, err)
		return
	}
	if len(rows) == limit {
		w.Header().Set("X-Next-After", strconv.FormatInt(rows[len(rows)-1].id, 10))
	}
	out := s.compressed(w, r, "application/x-ndjson")
	defer out.Close()
	for _, row := range rows {
		out.Write(s.withPrices(prices, row.id, row.rec))
		out.WriteByte('\n')
	}
	s.metrics.killmails.Add(float64(len(rows)))
}

type dayInfo struct {
	Day       killmail.Day    `json:"day"`
	Killmails int64           `json:"killmails"`
	History   *store.DayState `json:"history,omitempty"`
}

// days lists every day with killmails or an import, oldest first.
func (s *Server) days(w http.ResponseWriter, r *http.Request) {
	counts := s.store.Counts()
	states, err := s.store.DayStates()
	if err != nil {
		s.fail(w, r, err)
		return
	}
	byDay := map[killmail.Day]*dayInfo{}
	for d, n := range counts {
		byDay[d] = &dayInfo{Day: d, Killmails: n}
	}
	for d, st := range states {
		if byDay[d] == nil {
			byDay[d] = &dayInfo{Day: d}
		}
		byDay[d].History = &st
	}
	out := make([]*dayInfo, 0, len(byDay))
	for _, d := range byDay {
		out = append(out, d)
	}
	slices.SortFunc(out, func(a, b *dayInfo) int { return int(a.Day) - int(b.Day) })
	w.Header().Set("Cache-Control", "no-cache")
	enc := s.compressed(w, r, "application/json")
	defer enc.Close()
	json.NewEncoder(enc).Encode(out)
}

// day answers every killmail of a UTC day as JSON Lines, in ID order.
func (s *Server) day(w http.ResponseWriter, r *http.Request) {
	day, err := killmail.ParseDay(r.PathValue("day"))
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	prices, ok := pricesFlag(w, r)
	if !ok {
		return
	}
	all := true
	if prices {
		// The header goes before the body: check the prices first, one
		// read of the q key per killmail.
		if all, err = s.store.DayPriced(day); err != nil {
			s.fail(w, r, err)
			return
		}
	}
	w.Header().Set("Cache-Control", cacheControl("public, max-age=300", all))
	out := s.compressed(w, r, "application/x-ndjson")
	n := 0
	err = s.store.ScanDay(day, func(id int64, rec []byte) error {
		n++
		if _, err := out.Write(s.withPrices(prices, id, rec)); err != nil {
			return err
		}
		return out.WriteByte('\n')
	})
	s.metrics.killmails.Add(float64(n))
	if err != nil {
		if isClientGone(err) {
			return
		}
		// The status is out: all that is left is to cut the stream, without
		// closing the gzip stream, so the client sees a broken answer
		// rather than a short one.
		s.log.Error("day", "day", day, "err", err)
		panic(http.ErrAbortHandler)
	}
	out.Close()
}

// feedLine is one line of /v1/feed.
type feedLine struct {
	Sequence   int64           `json:"sequence_id"`
	UploadedAt int64           `json:"uploaded_at"`
	Killmail   json.RawMessage `json:"killmail"`
}

// feed answers the killmails of the R2Z2 live feed stored after a
// sequence, as JSON Lines. With wait, an empty answer waits up to that
// long for the next killmail.
func (s *Server) feed(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	after, ok := queryInt(w, q.Get("after"), "after", 0)
	if !ok {
		return
	}
	limit, ok := pageSize(w, q.Get("limit"))
	if !ok {
		return
	}
	prices, ok := pricesFlag(w, r)
	if !ok {
		return
	}
	var wait time.Duration
	if v := q.Get("wait"); v != "" {
		d, err := time.ParseDuration(v)
		if err != nil {
			if n, err2 := strconv.Atoi(v); err2 == nil {
				d, err = time.Duration(n)*time.Second, nil
			}
		}
		if err != nil || d < 0 {
			writeError(w, http.StatusBadRequest, "wait: want seconds or a duration such as 30s")
			return
		}
		wait = min(d, MaxWait)
	}
	var lines [][]byte
	scan := func() error {
		return s.store.ScanFeed(after, limit, func(e store.FeedEntry) error {
			b, err := json.Marshal(feedLine{Sequence: e.Sequence, UploadedAt: e.UploadedAt, Killmail: s.withPrices(prices, e.ID, e.Record)})
			if err != nil {
				return err
			}
			lines = append(lines, b)
			return nil
		})
	}
	deadline := time.NewTimer(wait)
	defer deadline.Stop()
	for {
		changed := s.store.Changed()
		if err := scan(); err != nil {
			s.fail(w, r, err)
			return
		}
		if len(lines) > 0 || wait == 0 {
			break
		}
		select {
		case <-changed:
			continue
		case <-deadline.C:
		case <-r.Context().Done():
			return
		}
		break
	}
	last, _ := s.store.LastSequence()
	w.Header().Set("X-Last-Sequence", strconv.FormatInt(last, 10))
	w.Header().Set("Cache-Control", "no-store")
	out := s.compressed(w, r, "application/x-ndjson")
	defer out.Close()
	for _, l := range lines {
		out.Write(l)
		out.WriteByte('\n')
	}
	s.metrics.killmails.Add(float64(len(lines)))
}

func (s *Server) fail(w http.ResponseWriter, r *http.Request, err error) {
	s.log.Error("request", "path", r.URL.Path, "err", err)
	writeError(w, http.StatusInternalServerError, "internal error")
}

// compressed returns a buffered writer for the body, gzipped when the
// client accepts it: JSON Lines of killmails shrink about seven times.
func (s *Server) compressed(w http.ResponseWriter, r *http.Request, contentType string) *bodyWriter {
	h := w.Header()
	h.Set("Content-Type", contentType)
	h.Add("Vary", "Accept-Encoding")
	bw := &bodyWriter{}
	var dst io.Writer = w
	if acceptsGzip(r) {
		h.Set("Content-Encoding", "gzip")
		bw.gz, _ = gzip.NewWriterLevel(w, gzip.BestSpeed)
		dst = bw.gz
	}
	bw.Writer = bufio.NewWriterSize(dst, 64<<10)
	return bw
}

type bodyWriter struct {
	*bufio.Writer
	gz *gzip.Writer
}

func (b *bodyWriter) Close() error {
	err := b.Flush()
	if b.gz != nil {
		if e := b.gz.Close(); err == nil {
			err = e
		}
	}
	return err
}

func acceptsGzip(r *http.Request) bool {
	for _, part := range strings.Split(r.Header.Get("Accept-Encoding"), ",") {
		enc, params, _ := strings.Cut(strings.TrimSpace(part), ";")
		if strings.TrimSpace(enc) == "gzip" && !strings.Contains(strings.ReplaceAll(params, " ", ""), "q=0") {
			return true
		}
	}
	return false
}

func isClientGone(err error) bool {
	return errors.Is(err, http.ErrHandlerTimeout) || strings.Contains(err.Error(), "broken pipe") ||
		strings.Contains(err.Error(), "connection reset")
}

func pathID(w http.ResponseWriter, r *http.Request) (int64, bool) {
	v := r.PathValue("id")
	id, err := strconv.ParseInt(v, 10, 64)
	if err != nil || id <= 0 || strconv.FormatInt(id, 10) != v {
		writeError(w, http.StatusNotFound, "killmail not found")
		return 0, false
	}
	return id, true
}

func queryInt(w http.ResponseWriter, v, name string, def int64) (int64, bool) {
	if v == "" {
		return def, true
	}
	n, err := strconv.ParseInt(v, 10, 64)
	if err != nil || n < 0 {
		writeError(w, http.StatusBadRequest, name+": want a number")
		return 0, false
	}
	return n, true
}

func pageSize(w http.ResponseWriter, v string) (int, bool) {
	if v == "" {
		return DefaultPageSize, true
	}
	n, err := strconv.Atoi(v)
	if err != nil || n <= 0 || n > MaxPageSize {
		writeError(w, http.StatusBadRequest, "limit: want 1 to "+strconv.Itoa(MaxPageSize))
		return 0, false
	}
	return n, true
}

func unixOrNil(sec int64) any {
	if sec <= 0 {
		return nil
	}
	return time.Unix(sec, 0).UTC()
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(v)
}

func writeError(w http.ResponseWriter, code int, msg string) {
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, code, map[string]string{"error": msg})
}

// recorder keeps the status code and body size for the metrics.
type recorder struct {
	http.ResponseWriter
	code  int
	bytes int
	wrote bool
}

func (r *recorder) WriteHeader(code int) {
	if !r.wrote {
		r.code = code
		r.wrote = true
	}
	r.ResponseWriter.WriteHeader(code)
}

func (r *recorder) Write(b []byte) (int, error) {
	r.wrote = true
	n, err := r.ResponseWriter.Write(b)
	r.bytes += n
	return n, err
}

func (r *recorder) Unwrap() http.ResponseWriter { return r.ResponseWriter }
