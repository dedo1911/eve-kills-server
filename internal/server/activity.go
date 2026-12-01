package server

import (
	"net/http"
	"strconv"
	"time"

	"github.com/dedo1911/eve-kills-server/internal/killmail"
	"github.com/dedo1911/eve-kills-server/internal/stats"
	"github.com/dedo1911/eve-kills-server/internal/zkbvalue"
)

// activityKind is one of the things an activity heatmap is asked for.
type activityKind struct {
	path string
	kind byte
	// by is "constellation" or "region" for the kinds that are the sum of
	// their solar systems, read at the time from the SDE.
	by string
}

var activityKinds = []activityKind{
	{"characters", stats.Character, ""},
	{"corporations", stats.Corporation, ""},
	{"alliances", stats.Alliance, ""},
	{"systems", stats.System, ""},
	{"constellations", stats.System, "constellation"},
	{"regions", stats.System, "region"},
	{"ships", stats.ShipType, ""},
}

func (s *Server) activityRoutes() {
	for _, k := range activityKinds {
		s.handle("GET /v1/"+k.path+"/{id}/activity", k.path+"_activity", s.activity(k))
		// The series of the codes that alerts watch exist from the start.
		for _, code := range []string{"200", "400", "500", "503"} {
			s.metrics.requests.WithLabelValues(k.path+"_activity", code)
		}
	}
}

type activityDay struct {
	Date   string `json:"date"`
	Kills  int64  `json:"kills"`
	Losses int64  `json:"losses"`
}

// activity answers the heatmap of an entity over the last days days (1 to
// 90, 90 by default): the window starts at midnight UTC days days ago and
// runs to now. The grid has the kills by weekday (Monday is row 0) and UTC
// hour. last_24h adds the kills of the hour buckets of the last 24 hours,
// the current one included, so it spans 23 to 24 hours. A constellation or
// a region is the sum of its solar systems.
func (s *Server) activity(k activityKind) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id, ok := entityID(w, r.PathValue("id"))
		if !ok {
			return
		}
		days := stats.ActivityMaxDays
		if v := r.URL.Query().Get("days"); v != "" {
			n, err := strconv.Atoi(v)
			if err != nil || n < 1 || n > stats.ActivityMaxDays {
				writeError(w, http.StatusBadRequest, "days: want 1 to "+strconv.Itoa(stats.ActivityMaxDays))
				return
			}
			days = n
		}
		ids := []int64{id}
		if k.by != "" {
			var geo *zkbvalue.Geography
			if s.geography != nil {
				geo = s.geography()
			}
			if geo == nil {
				writeError(w, http.StatusServiceUnavailable, "the SDE's constellations and regions are not loaded yet")
				return
			}
			systems := geo.Constellations[int32(id)]
			if k.by == "region" {
				systems = geo.Regions[int32(id)]
			}
			ids = ids[:0]
			for _, sys := range systems {
				ids = append(ids, int64(sys))
			}
		}
		now := time.Now().UTC()
		from := stats.ActivityWindowStart(now, days)
		rows, err := s.store.Activity(k.kind, ids, from, killmail.DayOf(now))
		if err != nil {
			s.fail(w, r, err)
			return
		}
		var grid [7][24]int64
		var kills, losses, last24, iskD, iskL int64
		daily := make([]activityDay, 0, len(rows))
		// The first hour bucket of the last 24 hours.
		thr := now.Truncate(time.Hour).Add(-23 * time.Hour)
		for _, row := range rows {
			t := row.Day.Time()
			weekday := (int(t.Weekday()) + 6) % 7
			d := activityDay{Date: t.Format("2006-01-02"), Losses: row.Values[stats.ActivityLosses]}
			for h := 0; h < 24; h++ {
				n := row.Values[h]
				grid[weekday][h] += n
				d.Kills += n
				if !t.Add(time.Duration(h) * time.Hour).Before(thr) {
					last24 += n
				}
			}
			kills += d.Kills
			losses += d.Losses
			iskD += row.Values[stats.ActivityISKDestroyed]
			iskL += row.Values[stats.ActivityISKLost]
			daily = append(daily, d)
		}
		for i, j := 0, len(daily)-1; i < j; i, j = i+1, j-1 {
			daily[i], daily[j] = daily[j], daily[i]
		}
		w.Header().Set("Cache-Control", "public, max-age=60")
		writeJSON(w, http.StatusOK, map[string]any{
			"from":          from.Time().Format("2006-01-02"),
			"complete":      s.store.ActivityState().Done,
			"grid":          grid,
			"kills":         kills,
			"losses":        losses,
			"isk_destroyed": float64(iskD) / 100,
			"isk_lost":      float64(iskL) / 100,
			"last_24h":      last24,
			"daily":         daily,
		})
	}
}
