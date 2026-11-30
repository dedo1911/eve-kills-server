package server

import (
	"encoding/json"
	"errors"
	"math"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/dedo1911/eve-kills-server/internal/killmail"
	"github.com/dedo1911/eve-kills-server/internal/store"
)

const (
	// DefaultSearchLimit and MaxSearchLimit bound a page of the search.
	DefaultSearchLimit = 100
	MaxSearchLimit     = 1000
	// MaxSearchIDs is how many IDs one search takes, all lists of all
	// filter sets together.
	MaxSearchIDs = 500
	// MaxSearchFilters is how many filter sets one search takes.
	MaxSearchFilters = 20
	// MaxSearchRanges caps the index ranges one search reads, each an open
	// iterator: an ID is one range, or two with both roles.
	MaxSearchRanges = 1000
	// DefaultSearchExamine is how many index entries and records one
	// search page reads at most before it stops and says where.
	DefaultSearchExamine = 50000
)

// searchFilter is one filter set, as the query string or the JSON body
// gives it.
type searchFilter struct {
	Systems      []int64  `json:"systems"`
	Ships        []int64  `json:"ships"`
	ShipRole     string   `json:"ship_role"`
	Characters   []int64  `json:"characters"`
	Corporations []int64  `json:"corporations"`
	Alliances    []int64  `json:"alliances"`
	Side         string   `json:"side"`
	From         string   `json:"from"`
	To           string   `json:"to"`
	MinValue     *float64 `json:"min_value"`
	MaxValue     *float64 `json:"max_value"`
	Solo         *bool    `json:"solo"`
	NPC          *bool    `json:"npc"`
	Awox         *bool    `json:"awox"`
}

func (f searchFilter) empty() bool {
	return len(f.Systems)+len(f.Ships)+len(f.Characters)+len(f.Corporations)+len(f.Alliances) == 0 &&
		f.ShipRole == "" && f.Side == "" && f.From == "" && f.To == "" &&
		f.MinValue == nil && f.MaxValue == nil && f.Solo == nil && f.NPC == nil && f.Awox == nil
}

func (f searchFilter) ids() int {
	return len(f.Systems) + len(f.Ships) + len(f.Characters) + len(f.Corporations) + len(f.Alliances)
}

type searchBody struct {
	searchFilter
	Filters []searchFilter `json:"filters"`
	Limit   int            `json:"limit"`
	Before  int64          `json:"before"`
}

// searchComplete reports whether a search answers for the whole archive:
// the history import finished a pass and both indexes are complete.
func (s *Server) searchComplete() bool {
	return s.complete() && s.store.SearchIndexComplete()
}

// search answers the killmails matching any of one or more filter sets as
// JSON Lines, newest first by day, then by ID. A page can be short, even
// empty, and still not be the last: X-More says whether to go on, with
// X-Next-Before as before.
func (s *Server) search(w http.ResponseWriter, r *http.Request) {
	prices, ok := pricesFlag(w, r)
	if !ok {
		return
	}
	var body searchBody
	if r.Method == http.MethodPost {
		dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 256<<10))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&body); err != nil {
			writeError(w, http.StatusBadRequest, "body: "+err.Error())
			return
		}
	} else {
		var err error
		if body, err = searchQuery(r); err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
	}
	filters := body.Filters
	switch {
	case body.Filters == nil:
		filters = []searchFilter{body.searchFilter}
	case len(body.Filters) == 0:
		writeError(w, http.StatusBadRequest, "filters: empty")
		return
	case !body.searchFilter.empty():
		writeError(w, http.StatusBadRequest, "filters: give either filters or conditions at the top level, not both")
		return
	}
	if len(filters) > MaxSearchFilters {
		writeError(w, http.StatusBadRequest, "at most "+strconv.Itoa(MaxSearchFilters)+" filter sets per request")
		return
	}
	n := 0
	for _, f := range filters {
		n += f.ids()
	}
	if n > MaxSearchIDs {
		writeError(w, http.StatusBadRequest, "at most "+strconv.Itoa(MaxSearchIDs)+" ids per request")
		return
	}
	var q store.SearchQuery
	for i, f := range filters {
		set, err := f.set()
		if err != nil {
			if len(filters) > 1 {
				err = errors.New("filters[" + strconv.Itoa(i) + "]: " + err.Error())
			}
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		q.Sets = append(q.Sets, set)
	}
	limit := body.Limit
	switch {
	case limit == 0:
		limit = DefaultSearchLimit
	case limit < 0 || limit > MaxSearchLimit:
		writeError(w, http.StatusBadRequest, "limit: want 1 to "+strconv.Itoa(MaxSearchLimit))
		return
	}
	if body.Before < 0 {
		writeError(w, http.StatusBadRequest, "before: want a killmail ID")
		return
	}
	if body.Before > 0 {
		ref, found, err := s.store.RefOf(body.Before)
		if err != nil {
			s.fail(w, r, err)
			return
		}
		if !found {
			writeError(w, http.StatusBadRequest, "before: killmail not stored")
			return
		}
		q.Before = &ref
	}
	if q.SearchRanges() > MaxSearchRanges {
		writeError(w, http.StatusBadRequest, "too many index ranges: at most "+strconv.Itoa(MaxSearchRanges)+
			" (an id is one, or two with both roles or sides)")
		return
	}
	// The headers go before the body, so read the page first.
	var rows [][]byte
	all := true
	res, err := s.store.Search(q, limit, s.searchExamine, func(ref store.Ref, rec []byte) error {
		if prices {
			var ok bool
			rec, ok = s.pricedRecord(true, ref.ID, rec)
			all = all && ok
		}
		rows = append(rows, append([]byte(nil), rec...))
		return nil
	})
	if err != nil {
		s.fail(w, r, err)
		return
	}
	h := w.Header()
	if res.More {
		h.Set("X-Next-Before", strconv.FormatInt(res.Next.ID, 10))
	}
	h.Set("X-More", strconv.FormatBool(res.More))
	h.Set("X-Complete", strconv.FormatBool(s.searchComplete()))
	h.Set("Cache-Control", cacheControl("public, max-age=60", all))
	out := s.compressed(w, r, "application/x-ndjson")
	defer out.Close()
	for _, rec := range rows {
		out.Write(rec)
		out.WriteByte('\n')
	}
	s.metrics.killmails.Add(float64(len(rows)))
}

// searchQuery reads one filter set, limit and before from the query
// string: lists comma-separated.
func searchQuery(r *http.Request) (searchBody, error) {
	q := r.URL.Query()
	var b searchBody
	f := &b.searchFilter
	for _, l := range []struct {
		name string
		dst  *[]int64
	}{{"systems", &f.Systems}, {"ships", &f.Ships}, {"characters", &f.Characters},
		{"corporations", &f.Corporations}, {"alliances", &f.Alliances}} {
		for _, part := range strings.Split(q.Get(l.name), ",") {
			if part = strings.TrimSpace(part); part == "" {
				continue
			}
			id, err := strconv.ParseInt(part, 10, 64)
			if err != nil {
				return b, errors.New(l.name + ": bad id " + strconv.Quote(part))
			}
			*l.dst = append(*l.dst, id)
		}
	}
	f.ShipRole, f.Side, f.From, f.To = q.Get("ship_role"), q.Get("side"), q.Get("from"), q.Get("to")
	for _, v := range []struct {
		name string
		dst  **float64
	}{{"min_value", &f.MinValue}, {"max_value", &f.MaxValue}} {
		if s := q.Get(v.name); s != "" {
			x, err := strconv.ParseFloat(s, 64)
			if err != nil || math.IsNaN(x) {
				return b, errors.New(v.name + ": want a number")
			}
			*v.dst = &x
		}
	}
	for _, v := range []struct {
		name string
		dst  **bool
	}{{"solo", &f.Solo}, {"npc", &f.NPC}, {"awox", &f.Awox}} {
		switch q.Get(v.name) {
		case "":
		case "true":
			t := true
			*v.dst = &t
		case "false":
			no := false
			*v.dst = &no
		default:
			return b, errors.New(v.name + ": want true or false")
		}
	}
	if s := q.Get("limit"); s != "" {
		n, err := strconv.Atoi(s)
		if err != nil || n <= 0 {
			return b, errors.New("limit: want 1 to " + strconv.Itoa(MaxSearchLimit))
		}
		b.Limit = n
	}
	if s := q.Get("before"); s != "" {
		id, err := strconv.ParseInt(s, 10, 64)
		if err != nil || id <= 0 {
			return b, errors.New("before: want a killmail ID")
		}
		b.Before = id
	}
	return b, nil
}

// set checks a filter set and turns it into the store's.
func (f searchFilter) set() (store.SearchSet, error) {
	var set store.SearchSet
	for _, l := range []struct {
		name string
		ids  []int64
		dst  *[]int64
	}{{"systems", f.Systems, &set.Systems}, {"ships", f.Ships, &set.Ships}, {"characters", f.Characters, &set.Characters},
		{"corporations", f.Corporations, &set.Corporations}, {"alliances", f.Alliances, &set.Alliances}} {
		for _, id := range l.ids {
			if id <= 0 || id > math.MaxUint32 {
				return set, errors.New(l.name + ": bad id " + strconv.FormatInt(id, 10))
			}
		}
		*l.dst = l.ids
	}
	switch f.ShipRole {
	case "", "any":
	case "victim":
		set.ShipRoles = []store.Role{store.Loss}
	case "attacker":
		set.ShipRoles = []store.Role{store.Kill}
	default:
		return set, errors.New("ship_role: want victim, attacker or any")
	}
	switch f.Side {
	case "", "any":
	case "kill":
		set.Sides = []store.Role{store.Kill}
	case "loss":
		set.Sides = []store.Role{store.Loss}
	default:
		return set, errors.New("side: want kill, loss or any")
	}
	from, fromExact, err := timeBound(f.From, false)
	if err != nil {
		return set, errors.New("from: " + err.Error())
	}
	to, toExact, err := timeBound(f.To, true)
	if err != nil {
		return set, errors.New("to: " + err.Error())
	}
	if !from.IsZero() && !to.IsZero() && from.After(to) {
		return set, errors.New("from is after to")
	}
	if !from.IsZero() {
		set.From = killmail.DayOf(from)
	}
	if !to.IsZero() {
		set.To = killmail.DayOf(to)
	}
	if f.MinValue != nil && f.MaxValue != nil && *f.MinValue > *f.MaxValue {
		return set, errors.New("min_value is above max_value")
	}
	if f.ids() == 0 && from.IsZero() {
		return set, errors.New("unbounded search: give systems, ships, characters, corporations, alliances or from")
	}
	if !fromExact && !toExact && f.MinValue == nil && f.MaxValue == nil && f.Solo == nil && f.NPC == nil && f.Awox == nil {
		return set, nil
	}
	set.Accept = func(rec []byte) bool {
		var k struct {
			Time time.Time `json:"killmail_time"`
			ZKB  struct {
				TotalValue float64 `json:"totalValue"`
				Solo       bool    `json:"solo"`
				NPC        bool    `json:"npc"`
				Awox       bool    `json:"awox"`
			} `json:"zkb"`
		}
		if json.Unmarshal(rec, &k) != nil {
			return false
		}
		switch {
		case fromExact && k.Time.Before(from), toExact && k.Time.After(to),
			f.MinValue != nil && k.ZKB.TotalValue < *f.MinValue,
			f.MaxValue != nil && k.ZKB.TotalValue > *f.MaxValue,
			f.Solo != nil && k.ZKB.Solo != *f.Solo,
			f.NPC != nil && k.ZKB.NPC != *f.NPC,
			f.Awox != nil && k.ZKB.Awox != *f.Awox:
			return false
		}
		return true
	}
	return set, nil
}

// timeBound reads YYYYMMDD, a whole UTC day, or an RFC 3339 time, which
// the killmail_time of the record is checked against. For a whole day the
// time is its start, or with end its last nanosecond.
func timeBound(v string, end bool) (t time.Time, exact bool, err error) {
	if v == "" {
		return time.Time{}, false, nil
	}
	if len(v) == 8 {
		d, err := killmail.ParseDay(v)
		if err != nil {
			return time.Time{}, false, err
		}
		t = d.Time()
		if end {
			t = t.AddDate(0, 0, 1).Add(-time.Nanosecond)
		}
		return t, false, nil
	}
	t, err = time.Parse(time.RFC3339, v)
	if err != nil {
		return time.Time{}, false, errors.New("want YYYYMMDD or an RFC 3339 time")
	}
	return t.UTC(), true, nil
}
