package server

import (
	"fmt"
	"net/http"
	"strings"
)

// index answers / with a short help in plain text.
func (s *Server) index(w http.ResponseWriter, r *http.Request) {
	var b strings.Builder
	fmt.Fprintf(&b, "eve-kills-server %s\n", s.version)
	fmt.Fprintf(&b, "EVE Online killmails mirrored from zKillboard's R2Z2: %d stored.\n\n", s.store.Total())
	b.WriteString(`A killmail is CCP's ESI killmail with zKillboard's metadata in "zkb", like
https://zkillboard.com/api/killID/{id}/ without the array. Killmails from the
live feed carry zKillboard's values and labels; older ones come from R2Z2's
daily archive, which has only the hash: their zkb is {"hash": "..."}.

GET  /v1/meta                         counts, newest feed sequence, ingest state
GET  /v1/killmails/{id}               one killmail
GET  /api/killID/{id}/                the same as zKillboard answers it: [killmail], [] if unknown
GET  /v1/killmails/batch?ids=1,2,3    killmails by ID, as one object keyed by ID
POST /v1/killmails/batch              same, body {"ids": [1, 2, 3]}
GET  /v1/killmails?after=0&limit=1000 JSON Lines: the whole archive in ID order, page by page;
                                      X-Next-After is the after of the next page
GET  /v1/killmails/search?systems=30000142&from=20261120
                                      JSON Lines: killmails matching every list given, newest
                                      first: systems, ships (ship_role=victim|attacker|any),
                                      characters, corporations, alliances (side=kill|loss|any),
                                      from/to=YYYYMMDD or RFC 3339, min_value, max_value,
                                      solo, npc, awox, limit (100, at most 1000), before;
                                      a short or empty page is not the last while X-More is
                                      true, go on with before=X-Next-Before
                                      sort=value: by zkb.totalValue, highest first, killmails
                                      without a value left out, from the last 90 days unless
                                      from is given; go on with before=X-Next-Before and
                                      before_value=X-Next-Before-Value; read from a value
                                      index, or walked when it cannot serve the window:
                                      X-Truncated=true when that walk hit its cap and ranked
                                      from X-Scanned-From on
POST /v1/killmails/search             same, body {"systems": [...], ...}, or
                                      {"filters": [{...}, {...}]} for any of several sets
GET  /v1/days                         per UTC day: killmails stored, history import state
GET  /v1/days/{YYYYMMDD}              JSON Lines: every killmail of a UTC day (by killmail_time)
GET  /v1/feed?after=SEQ&wait=30s      JSON Lines: the R2Z2 live feed as stored here, one
                                      {"sequence_id", "uploaded_at", "killmail"} per line,
                                      without R2Z2's 24-hour limit; wait long-polls
GET  /v1/characters/{id}/killmails    JSON Lines: a character's killmails, newest first;
                                      type=all|kills|losses, from/to=YYYYMMDD,
                                      before=<killmail_id> from X-Next-Before, limit
GET  /v1/corporations/{id}/killmails  the same for a corporation
GET  /v1/alliances/{id}/killmails     the same for an alliance
GET  /v1/characters/{id}/stats        kills and losses, from/to=YYYYMMDD
GET  /v1/characters/stats?ids=1,2     the same for up to 100 IDs, each and in total
POST /v1/characters/stats             same, body {"ids": [1, 2], "from": "YYYYMMDD", "to": "YYYYMMDD"}
                                      (also under /v1/corporations and /v1/alliances)
                                      X-Complete, or "complete", is false until the
                                      archive is fully imported and indexed
GET  /v1/characters/{id}/stats/alltime
                                      all-time statistics in eve-kill's shape: kills, losses,
                                      ISK, damage, final blows, solo, NPC losses, points,
                                      topShips, topSystems, topMembers (corporations and
                                      alliances), recentStats (90 days)
GET  /v1/characters/stats/alltime?ids=1,2
                                      the same for up to 100 IDs, without the lists
                                      (also POST, and under /v1/corporations and /v1/alliances)
GET  /v1/characters/{id}/stats/history
                                      as zKillboard's entity page: groups (group_id, killed,
                                      lost) and months, newest first (kills, points, ISK,
                                      losses, efficiency, computed); also under
                                      /v1/corporations and /v1/alliances
GET  /v1/characters/{id}/activity?days=90
                                      activity heatmap: kills per UTC hour and weekday (grid,
                                      Monday first), losses, ISK, last_24h and daily totals over
                                      the last days (1 to 90); also under /v1/corporations,
                                      /v1/alliances, /v1/systems, /v1/constellations,
                                      /v1/regions and /v1/ships (kills by ship type flown)
GET  /v1/characters/intel?ids=1,2&days=30
                                      Pilot Intel of up to 250 characters over the last days
                                      days (1 to 90, 90 by default): counters, ships flown and
                                      lost, top 10 targets, the 5 ships used last with their
                                      last loss; "complete" is false until its backfill is done
POST /v1/characters/intel             same, body {"ids": [1, 2], "days": 30}
GET  /healthz                         ok while the server runs
GET  /ephemeral/sequence.json         R2Z2-compatible: the newest sequence stored
GET  /ephemeral/{seq}.json            R2Z2-compatible: one file of the feed, as R2Z2 serves it,
                                      so an R2Z2 client moves over by changing its base URL
GET  /wanderer                        the wanderer-kills API, for Wanderer, wanderer-notifier and
                                      SSE clients: open it for how to set them up (in the
                                      cluster it is port 4004, without /wanderer)

prices=true on /v1/killmails/{id}, batch, /v1/killmails, search, /v1/days/{day},
/v1/feed and the /killmails lists adds "prices": {"<typeID>": isk, ...} to zkb:
the price of one unit of the hull and of every item type, at the kill's time,
by zKillboard's rule, once computed (seconds after a live killmail arrives:
a reader at the head of the feed asks again for them).

JSON Lines and batch answers are gzipped for clients that accept it.

Try: /v1/killmails/100386926
`)
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("Cache-Control", "no-cache")
	w.Write([]byte(b.String()))
}
