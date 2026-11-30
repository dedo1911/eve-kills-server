package server

import (
	"encoding/json"
	"math"
	"net/http"
	"strconv"
	"strings"

	"github.com/dedo1911/eve-kills-server/internal/killmail"
	"github.com/dedo1911/eve-kills-server/internal/store"
)

// MaxStatsIDs is how many entities one stats request takes: each costs
// two scans of the index.
const MaxStatsIDs = 100

type entityKind struct {
	path string // in the URL: /v1/{path}/...
	kind store.Kind
}

var entityKinds = []entityKind{
	{"characters", store.Character},
	{"corporations", store.Corporation},
	{"alliances", store.Alliance},
}

func (s *Server) entityRoutes() {
	for _, e := range entityKinds {
		s.handle("GET /v1/"+e.path+"/{id}/killmails", e.path+"_killmails", s.entityKillmails(e.kind))
		s.handle("GET /v1/"+e.path+"/{id}/stats", e.path+"_stats", s.entityStats(e.kind))
		s.handle("GET /v1/"+e.path+"/stats", e.path+"_stats", s.entityStatsBatch(e.kind))
		s.handle("POST /v1/"+e.path+"/stats", e.path+"_stats", s.entityStatsBatch(e.kind))
	}
}

// complete reports whether the index answers for the whole archive: the
// history import finished a pass and every killmail is in the index.
func (s *Server) complete() bool {
	if !s.store.IndexComplete() {
		return false
	}
	_, ok, err := s.store.HistorySynced()
	return err == nil && ok
}

// entityKillmails answers the killmails of a character, corporation or
// alliance as JSON Lines, newest first by day, then by ID. type picks
// kills (among the attackers), losses (the victim) or all; from and to
// bound the day; before is the last killmail of the previous page, and
// X-Next-Before carries it while there may be another.
func (s *Server) entityKillmails(kind store.Kind) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id, ok := entityID(w, r.PathValue("id"))
		if !ok {
			return
		}
		q := r.URL.Query()
		iq := store.IndexQuery{Kind: kind, IDs: []int64{id}}
		switch q.Get("type") {
		case "", "all":
		case "kills":
			iq.Roles = []store.Role{store.Kill}
		case "losses":
			iq.Roles = []store.Role{store.Loss}
		default:
			writeError(w, http.StatusBadRequest, "type: want all, kills or losses")
			return
		}
		if iq.From, iq.To, ok = period(w, q.Get("from"), q.Get("to")); !ok {
			return
		}
		if v := q.Get("before"); v != "" {
			bid, err := strconv.ParseInt(v, 10, 64)
			if err != nil || bid <= 0 {
				writeError(w, http.StatusBadRequest, "before: want a killmail ID")
				return
			}
			ref, found, err := s.store.RefOf(bid)
			if err != nil {
				s.fail(w, r, err)
				return
			}
			if !found {
				writeError(w, http.StatusBadRequest, "before: killmail not stored")
				return
			}
			iq.Before = &ref
		}
		limit, ok := pageSize(w, q.Get("limit"))
		if !ok {
			return
		}
		prices, ok := pricesFlag(w, r)
		if !ok {
			return
		}
		// The headers go before the body, so read the page first.
		var rows [][]byte
		var last int64
		all := true
		err := s.store.ScanIndex(iq, limit, func(ref store.Ref, rec []byte) error {
			if prices {
				var ok bool
				rec, ok = s.pricedRecord(true, ref.ID, rec)
				all = all && ok
			}
			rows = append(rows, append([]byte(nil), rec...))
			last = ref.ID
			return nil
		})
		if err != nil {
			s.fail(w, r, err)
			return
		}
		h := w.Header()
		if len(rows) == limit {
			h.Set("X-Next-Before", strconv.FormatInt(last, 10))
		}
		h.Set("X-Complete", strconv.FormatBool(s.complete()))
		h.Set("Cache-Control", cacheControl("public, max-age=60", all))
		out := s.compressed(w, r, "application/x-ndjson")
		defer out.Close()
		for _, rec := range rows {
			out.Write(rec)
			out.WriteByte('\n')
		}
		s.metrics.killmails.Add(float64(len(rows)))
	}
}

type entityStats struct {
	ID       int64         `json:"id"`
	Kills    int64         `json:"kills"`
	Losses   int64         `json:"losses"`
	From     *killmail.Day `json:"from"`
	To       *killmail.Day `json:"to"`
	Complete bool          `json:"complete"`
}

// entityStats answers how many kills and losses an entity has, over a
// period with from and to.
func (s *Server) entityStats(kind store.Kind) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id, ok := entityID(w, r.PathValue("id"))
		if !ok {
			return
		}
		q := r.URL.Query()
		from, to, ok := period(w, q.Get("from"), q.Get("to"))
		if !ok {
			return
		}
		per, _, err := s.store.CountIndex(store.IndexQuery{Kind: kind, IDs: []int64{id}, From: from, To: to})
		if err != nil {
			s.fail(w, r, err)
			return
		}
		t := per[id]
		w.Header().Set("Cache-Control", "public, max-age=60")
		writeJSON(w, http.StatusOK, entityStats{
			ID: id, Kills: t.Kills, Losses: t.Losses,
			From: dayOrNil(from), To: dayOrNil(to), Complete: s.complete(),
		})
	}
}

type statsBatch struct {
	IDs      map[string]store.Tally `json:"ids"`
	Total    store.Tally            `json:"total"`
	From     *killmail.Day          `json:"from"`
	To       *killmail.Day          `json:"to"`
	Complete bool                   `json:"complete"`
}

// entityStatsBatch answers the kills and losses of up to MaxStatsIDs
// entities, each and in total; in the total a killmail with several of
// them counts once. GET takes ids=1,2,3&from=&to=, POST the same as
// {"ids": [...], "from": "YYYYMMDD", "to": "YYYYMMDD"}.
func (s *Server) entityStatsBatch(kind store.Kind) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var ids []int64
		var fromS, toS string
		if r.Method == http.MethodPost {
			var body struct {
				IDs  []int64 `json:"ids"`
				From string  `json:"from"`
				To   string  `json:"to"`
			}
			if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10)).Decode(&body); err != nil {
				writeError(w, http.StatusBadRequest, `body: want {"ids": [...], "from": "YYYYMMDD", "to": "YYYYMMDD"}`)
				return
			}
			ids, fromS, toS = body.IDs, body.From, body.To
		} else {
			q := r.URL.Query()
			for _, part := range strings.Split(q.Get("ids"), ",") {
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
			fromS, toS = q.Get("from"), q.Get("to")
		}
		if len(ids) == 0 {
			writeError(w, http.StatusBadRequest, "no ids")
			return
		}
		if len(ids) > MaxStatsIDs {
			writeError(w, http.StatusBadRequest, "at most "+strconv.Itoa(MaxStatsIDs)+" ids per request")
			return
		}
		for _, id := range ids {
			if id <= 0 || id > math.MaxUint32 {
				writeError(w, http.StatusBadRequest, "bad id "+strconv.FormatInt(id, 10))
				return
			}
		}
		from, to, ok := period(w, fromS, toS)
		if !ok {
			return
		}
		per, total, err := s.store.CountIndex(store.IndexQuery{Kind: kind, IDs: ids, From: from, To: to})
		if err != nil {
			s.fail(w, r, err)
			return
		}
		out := statsBatch{IDs: make(map[string]store.Tally, len(per)), Total: total,
			From: dayOrNil(from), To: dayOrNil(to), Complete: s.complete()}
		for id, t := range per {
			out.IDs[strconv.FormatInt(id, 10)] = t
		}
		w.Header().Set("Cache-Control", "no-store")
		writeJSON(w, http.StatusOK, out)
	}
}

func entityID(w http.ResponseWriter, v string) (int64, bool) {
	id, err := strconv.ParseInt(v, 10, 64)
	if err != nil || id <= 0 || id > math.MaxUint32 || strconv.FormatInt(id, 10) != v {
		writeError(w, http.StatusBadRequest, "bad id")
		return 0, false
	}
	return id, true
}

// period reads from and to, YYYYMMDD and both included; an empty one is no
// bound.
func period(w http.ResponseWriter, fromS, toS string) (from, to killmail.Day, ok bool) {
	var err error
	if fromS != "" {
		if from, err = killmail.ParseDay(fromS); err != nil {
			writeError(w, http.StatusBadRequest, "from: "+err.Error())
			return 0, 0, false
		}
	}
	if toS != "" {
		if to, err = killmail.ParseDay(toS); err != nil {
			writeError(w, http.StatusBadRequest, "to: "+err.Error())
			return 0, 0, false
		}
	}
	if from != 0 && to != 0 && from > to {
		writeError(w, http.StatusBadRequest, "from is after to")
		return 0, 0, false
	}
	return from, to, true
}

func dayOrNil(d killmail.Day) *killmail.Day {
	if d == 0 {
		return nil
	}
	return &d
}
