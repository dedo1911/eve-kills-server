# eve-kills-server

Mirrors every EVE Online killmail zKillboard has, from December 2007 on,
and serves them over HTTP to the other services of the cluster. The source
is zKillboard's R2Z2: the daily archives under `/history` and the live feed
under `/ephemeral`, which the server follows a few seconds behind
zKillboard.

Inside the cluster it is a ClusterIP Service,
`http://eve-kills-server.dedo1911.svc.cluster.local:8080`; the same API is
public at `https://eve-kills.dedo1911.xyz` through the Cloudflare tunnel and
the `public` Gateway. Every answer carries `Access-Control-Allow-Origin: *`.

## What a killmail looks like

A killmail is CCP's ESI killmail with zKillboard's metadata added as a last
`zkb` field: the element of `https://zkillboard.com/api/killID/{id}/`
without the array around it, and without names or other ESI lookups.

```json
{"attackers":[...],"killmail_id":140159417,"killmail_time":"2026-11-25T14:59:09Z",
 "solar_system_id":30003502,"victim":{...},
 "zkb":{"locationID":40222284,"hash":"e32eb2e5...","fittedValue":326269.17,
        "droppedValue":60280.92,"destroyedValue":266001.17,"totalValue":326282.09,
        "totalDroppableValue":121265.42,"points":1,"npc":true,"solo":false,"awox":false,
        "labels":["tz:ru","cat:6","#:1","npc","loc:highsec","isk:under1b"],
        "attackerCount":1,"href":"https://esi.evetech.net/killmails/140159417/e32eb2e5.../"}}
```

The `zkb` object is what R2Z2's live feed published, field for field. The
archive is different: `history/raw/{day}.json` holds the ESI killmail only,
and `history/{day}.json` its hash. That covers everything older than the
day the server first started, minus the week of feed R2Z2 still had then
(see "First start"). A killmail the server first saw in the archive is
stored with `"zkb": {"hash": "..."}`, and the value pass then adds the value
fields, points and flags it computes the way zKillboard does (see "Values of
archived killmails"), marked `"computed": true`:

```json
"zkb":{"hash":"e32eb2e5...","fittedValue":326269.17,"droppedValue":60280.92,
       "destroyedValue":266001.17,"totalValue":326282.09,"totalDroppableValue":121265.42,
       "points":1,"npc":true,"solo":false,"awox":false,"computed":true}
```

`labels`, `locationID` and `attackerCount` stay zKillboard's alone. A handful of archived killmails (16 of 12,441 on
2026-11-19) have no entry in the hash index and get no `hash`.

With `?prices=true` the native routes add the price of every item line as
the last field of `zkb`, once it is computed (see "Prices of the item
lines"):

```json
"zkb":{"hash":"e32eb2e5...",...,"computed":true,"prices":{"587":312500.25,"2873":1180000,"12608":98.5}}
```

## API

```
GET  /                                   a short help in plain text
GET  /v1/meta                            counts, newest feed sequence, ingest state
GET  /v1/killmails/{id}                  one killmail
GET  /api/killID/{id}/                   the same as zKillboard answers it: [killmail], [] if unknown
GET  /v1/killmails/batch?ids=1,2,3       killmails by ID, as one object keyed by ID
POST /v1/killmails/batch                 same, body {"ids": [1, 2, 3]}
GET  /v1/killmails?after=0&limit=1000    JSON Lines: the whole archive in ID order, a page at a time
GET  /v1/killmails/search?systems=1,2    JSON Lines: killmails by system, ship, character, corporation,
                                         alliance, time, value and flags, newest first or by value
POST /v1/killmails/search                same, body {"systems": [...], ...} or {"filters": [{...}, ...]}
GET  /v1/days                            per UTC day: killmails stored, history import state
GET  /v1/days/{YYYYMMDD}                 JSON Lines: every killmail of a UTC day (by killmail_time)
GET  /v1/feed?after=SEQ&limit=&wait=30s  JSON Lines: the live feed as stored here
GET  /ephemeral/sequence.json            R2Z2-compatible: the newest sequence stored
GET  /ephemeral/{seq}.json               R2Z2-compatible: one file of the feed
GET  /wanderer                           the wanderer-kills API and its help page (public route only;
                                         in the cluster, port 4004)
GET  /v1/characters/{id}/killmails       JSON Lines: a character's kills and losses, newest first
GET  /v1/characters/{id}/stats           how many kills and losses
GET  /v1/characters/stats?ids=1,2,3      the same for up to 100 characters, each and in total
POST /v1/characters/stats                same, body {"ids": [...], "from": "YYYYMMDD", "to": "YYYYMMDD"}
GET  /v1/characters/{id}/stats/alltime   all-time statistics, in eve-kill's shape
GET  /v1/characters/stats/alltime?ids=   the same for up to 100 characters, without the lists
POST /v1/characters/stats/alltime        same, body {"ids": [...]}
GET  /v1/characters/{id}/stats/history   kills and losses by group of the victim's ship, and per month
GET  /v1/{characters,corporations,alliances,systems,constellations,regions,ships}/{id}/activity?days=90
                                         kills per UTC hour and weekday over the last days (1 to 90), losses, ISK, daily totals
GET  /v1/characters/intel?ids=1,2,3      Pilot Intel of up to 250 characters over the last 90 days
POST /v1/characters/intel                same, body {"ids": [...], "days": 30}
GET  /healthz                            ok while the server runs
```

The eight `/v1/characters/` routes before `/intel` also answer under
`/v1/corporations/` and `/v1/alliances/`.

- **By ID.** An unknown or badly written ID (`0123`) is a 404 with
  `{"error": "..."}`. `/api/killID/{id}/` answers 200 with `[]` instead, as
  zKillboard does, so a client of zKillboard can switch by changing the host.
- **Batch.** Up to `MAX_BATCH` (1000) distinct IDs. The answer lists the
  killmails found, in the order asked, and leaves the others out, so a Go
  client can decode it into a `map[int64]Killmail`.
- **Pages.** `/v1/killmails` returns up to `limit` (1 to 10,000) killmails
  with an ID above `after`. While a page is full, `X-Next-After` holds the
  `after` of the next one. Walking the whole archive is about 96,000 pages
  of 1000.
- **Days.** `/v1/days/{YYYYMMDD}` is one JSON Lines answer per day, up to
  42,000 killmails and 100 MB of JSON on the busiest day so far.
- **Feed.** `/v1/feed` is R2Z2's live feed kept for good: one line per file
  of the feed, `{"sequence_id": N, "uploaded_at": unix, "killmail": {...}}`,
  in sequence order, starting after `after`. A consumer keeps the last
  `sequence_id` it handled and asks for the ones after it, with no 24-hour
  limit, no six-second rule and no per-IP rate limit to share. With `wait`
  (seconds or a duration, at most 60 s) an empty answer waits for the next
  killmail instead of returning at once. `X-Last-Sequence` is the newest
  sequence stored. zKillboard sends a killmail again under a new sequence
  when it reprocesses it; the feed lists it at both, each time with the
  newest copy. Only killmails that came through R2Z2's feed (live or
  backfill) are on it, not the archive.
- **R2Z2.** `/ephemeral/sequence.json` and `/ephemeral/{seq}.json` answer
  like `r2z2.zkillboard.com`, from the feed stored here: `{"killmail_id",
  "hash", "esi", "zkb", "sequence_id", "uploaded_at"}`, 404 for a sequence
  not stored. A client written for R2Z2 moves over by changing its base URL,
  and gets files that never expire and no per-IP limit.
- **Characters, corporations, alliances.** `/v1/characters/{id}/killmails`
  lists the killmails the character was on, newest first by day, then by
  ID. A kill is a killmail with the character among the attackers, a loss
  one with it as the victim; `type=kills`, `type=losses` or `type=all` (the
  default) picks. `from` and `to` (`YYYYMMDD`, both included) bound the day,
  `limit` works as above, and while a page is full `X-Next-Before` holds the
  last killmail ID, to pass as `before` for the next page. A corporation or
  an alliance counts for every member on the killmail, so an awox (a member
  killing another) is both a kill and a loss, listed once.
  `/stats` counts kills and losses over the same `from` and `to`. The batch
  form takes up to 100 IDs and adds a `total` where a killmail with several
  of them counts once, which is what a family of alts wants. Until the
  archive is fully imported and indexed, `X-Complete` (or `complete` in the
  stats) is `false` and the answers can miss older killmails. NPCs and
  factions are not indexed.
- **Search.** `/v1/killmails/search` lists the killmails matching a set of
  conditions, newest first by day, then by ID. `systems`, `ships`,
  `characters`, `corporations` and `alliances` take IDs, comma-separated in
  the query string, arrays in a POST body. A killmail matches a list when it
  has any of its IDs, and must match every list given. A ship is the
  victim's (`ship_role=victim`), one an attacker flew (`attacker`) or either
  (`any`, the default); `side=kill|loss|any` picks the role of the
  characters, corporations and alliances as `type` does above. Each list is
  a condition on the killmail, not on one party: `characters=1&ships=587`
  is a killmail with character 1 on it and a ship of type 587 on it, flown
  by anyone. `from` and `to` take a day, `YYYYMMDD`, or an RFC 3339 time
  checked against `killmail_time`, both included. `min_value` and
  `max_value` bound `zkb.totalValue`, and `solo`, `npc` and `awox` (`true`
  or `false`) zKillboard's flags; an archived killmail the value pass has
  not reached yet has none of them, so it counts as worth 0 and false on
  all three. A POST body takes the same names, or `"filters": [{...},
  ...]`, up to 20 sets of them, for the killmails matching any set: a
  battle report, each system with its own window. A body with `filters`
  takes no conditions beside it; `limit` and `before` stay at the top
  level. A killmail comes once however many sets match it. One request
  takes up to 500 IDs and 1000 index ranges (an ID is one range, or two with
  both roles or sides), `limit` 1 to 1000, 100 by default. A set with no
  list and no `from` would read the whole archive and is refused with a
  400; with `from` and no list the search reads the day index.

  The lists of a set are intersected on the indexes alone, each one jumping
  past the killmails another lacks. Records are read only for the
  killmails that match every list of a set, to send them and to check what
  the indexes do not hold: exact times, value, flags. Nothing is asked of
  ESI, the SDE or zKillboard. A page reads about 50,000 index entries and
  records at most. When it stops there, or at `limit`, `X-More` is `true` and
  `X-Next-Before` holds the last killmail it decided on, to pass as
  `before`; so a page can be short, or empty, and not be the last. A client
  goes on while `X-More` is `true`. `X-Complete` is `false` until the
  history import has finished a pass and both the participant and the
  search index are complete.
- **Search by value.** `sort=value` (in a POST body `"sort": "value"`, at
  the top level beside `limit`) lists the killmails the same conditions
  select by `zkb.totalValue`, highest first, and on equal values by
  killmail ID, highest first; `sort=newest` is the default. A killmail
  without a value, an archived one the value pass has not reached, is left
  out, where the newest-first order counts it as worth 0. A set without
  `from` takes the last 90 days, from midnight UTC 90 days ago as the
  activity counts them, so a set with no list is accepted too; `to`, the
  record filters and `filters` work as above. While a page is full,
  `X-More` is `true` and `X-Next-Before` and `X-Next-Before-Value` hold the
  ID and the exact value of the last killmail sent, to pass as `before` and
  `before_value`, always both. They are a place in the order by value, so
  the same killmail need not be stored to page past it.

  A page is read from the value index (see Storage), which lists each
  day's killmails highest value first under every solar system and ship
  type and under the day itself. A set is driven by its smallest list of
  systems or ships, or by every killmail of the day when it has neither:
  the page reads the head of every day of the window that has an entry
  and merges them, about `limit` + days entries, and checks each candidate
  for the set's other lists (looked up in the participant and search
  indexes, a point read each, or read from the record when a list has more
  than 16 keys or an index is still being rebuilt) and for the record
  filters. `min_value` and `max_value` bound where each day is read. A set
  whose smallest list is small next to its driver, a character with a few
  thousand killmails among every killmail of 90 days, is faster read from
  its own index: such a set is walked as below and merged with the others.
  The choice counts the lists on the indexes alone, up to what it needs:
  a set is walked when c² < 2 (`limit` + 1) d, c being its smallest list
  and d its driver.

  The walk is the fallback too: while the value index backfill has not
  reached a window (see "First start"), and when a page through the index
  has read 100,000 entries and records without filling up, which happens
  when the driver is much bigger than what the set selects. It walks the
  whole window of its sets as the newest-first search does, reads the
  record of every killmail the indexes select, and keeps the best `limit`
  + 1 in a heap: the memory follows the page, the time follows the window.
  It reads at most 1,000,000 index entries and records, about 500,000
  killmails. Past that `X-Truncated` is `true` and the ranking covers only
  the newest part of the window, the killmails from the day in
  `X-Scanned-From` (`YYYYMMDD`, that day partly) on; a client shows that
  date or narrows the search. `X-Truncated` is `false` otherwise, always
  through the index, and absent from the newest-first order. Both ways give
  the same order, so a cursor from one pages on with the other.
  `evekills_search_duration_seconds{sort}`,
  `evekills_search_examined{sort}` and `evekills_search_truncated_total`
  follow both orders apart, and `evekills_search_value_path_total{path}`
  how each search by value was answered (Metrics).

  Measured on a desktop, on a synthetic database of 30 days at the real
  daily volume (484,950 killmails, built like the 90 days below) with every
  index complete, warm, a page of 100: through the value index 0.7 ms for
  every killmail of 7 days or of the 30 days (the walk: 0.7 s and 3.0 s),
  1 to 2 ms for the biggest system or ship type (1.0 and 1.4 s), 4 ms for
  a region of 90 systems (1.4 s), 3 to 4 ms for an alliance with 308,000
  killmails, its kills alone included (1.7 s), 33 ms for a smaller
  alliance (0.33 s) and for a character with 33,000 killmails (0.37 s), 6
  ms for a system and an alliance together (0.57 s); the next page costs
  the same. A page of 1,000 took 20 ms for every killmail and 36 ms for the
  big alliance. A character with a few hundred killmails is walked, 2 ms,
  as is the 33,000-killmail character for a page of 1,000 (0.37 s), where
  the index would read 0.65 s and give up. The backfill walked the 484,950
  killmails in 16 s, 30,000 a second: about a minute for 90 days and an
  hour for the whole archive, in the same order as the other backfills.

  The walk, measured before the value index on a synthetic database of 90
  days at the real volume (1,454,850 killmails, 16,165 a day, where the
  public instance had 1,454,846 over the 90 days to 1 December 2026), with
  1 to 300 attackers
  and 4 to 19 item lines a killmail and Zipf-distributed characters,
  corporations, alliances, systems and ships, 1.1 GB compacted with every
  index, and the default 256 MiB cache: the cost is about 5 µs a killmail
  when the killmails selected are most of the days' (one record after the
  other in the same blocks) and 15 to 45 µs when they are sparse (nearly a
  block for each record). "Cold" below is an empty Pebble cache with the
  files in the operating system's page cache; it costs about what warm
  does, since 90 days do not fit the cache. A page of 100 took 0.4 to 0.6 s for every
  killmail of 7 days (113,000), 2.6 s for 30 days (485,000, just under the
  cap) and 2.6 s for 90 days, stopped at the cap on the newest 31 days; an
  alliance with 621,000 killmails in 90 days 3.7 s, stopped on the newest
  70 days, and the same alliance's kills over 30 days (179,000) 1.5 s;
  52,000 killmails of a smaller alliance 1.6 s, 83,000 of a character 2.1
  s, 90,000 of a system 2.1 s, 191,000 of 90 systems (a region) 2.9 s, and
  the same 90 systems over 7 days (15,000) 60 ms warm and 230 ms cold. The
  same searches newest first take 0.1 to 6 ms a page. On the public
  instance Goonswarm Federation had at most 187,000 kills and losses in
  those 90 days and Jita 33,000: well under the cap. The synthetic numbers
  say how the walk scales, not what production will measure.

  An explicit `from` is not bounded, so that an entity's most expensive
  killmails of all time can be asked. Through the value index a window of
  years costs a seek for each day with an entry, about 7,000 over the
  whole archive. When it walks, a big entity over years means up to
  500,000 records spread over the whole archive, each nearly a block of
  its own: at the sparse rate above, 10 to 20 seconds of CPU for one page
  with the files in memory, and more when they have to be read from the
  volume. Both cases are extrapolations, not measured.
- **All-time statistics.** `/stats/alltime` answers like eve-kill's
  `/characters/{id}/stats?type=alltime` (and `/corporations/{id}/stats/alltime`,
  `/alliances/{id}/stats/alltime`), so a client of eve-kill switches by
  changing the base URL: `character_id` (or `corporation_id`, `alliance_id`),
  `period: "alltime"`, `kills`, `losses`, `isk_destroyed`, `isk_lost`,
  `efficiency` and `isk_efficiency` (whole percent), `damage_dealt`,
  `damage_taken`, `final_blows`, `solo_kills`, `npc_losses`, `points`, the ten
  most used ships and systems as `topShips` and `topSystems` (with kills,
  losses and `ship_name` / `system_name`), for a corporation or an alliance
  `topMembers`, its ten members with the most kills while in it (with their
  losses, ISK and `name`; eve-kill ranks members by their whole career
  instead), and `recentStats`, the kills, losses and ISK of the last 90 days.
  Names come from the names cache of the compatible API (ESI's
  `/universe/names`, the SDE for ships); one not cached within two seconds is
  left out. A corporation or an alliance counts a killmail once however many
  members were on it, with all their damage. `complete` is false until the history import, the value pass and
  the stats backfill are done. The numbers come from zKillboard's whole
  archive, so they are higher than eve-kill's: for one character checked,
  58,363 kills against eve-kill's 55,669.
- **History.** `/stats/history` answers what zKillboard's entity page
  shows: `groups`, the ship groups of the victims the entity killed and of
  the ships it lost (structures included), each with `group_id`, `killed`
  and `lost`, most killed first; and `months`, newest first, each with
  `year`, `month`, `kills`, `points`, `isk_destroyed`, `losses`,
  `points_lost`, `isk_lost`, `efficiency` (ISK destroyed over destroyed and
  lost, in percent with one decimal, as zKillboard counts it) and
  `computed`, how many of the month's kills and losses are archived
  killmails whose points and ISK were computed here rather than sent by
  zKillboard. A killmail counts once for each character, corporation and
  alliance on it, with its full points and value, and membership is the one
  on the killmail. Groups come from the SDE at read time (`group_id` 0 for a
  type it does not know); the site names them. `complete` is false until
  the history import, the value pass and the monthly backfill are done and
  the groups are loaded. On the whole archive Goonswarm (199 months, 113
  groups, 41 KB) answers in 60 to 140 ms from outside the cluster, and the
  server's p95 for these routes was 23 ms in their first hour.
- **Activity.** `/v1/{characters,corporations,alliances,systems,constellations,
  regions,ships}/{id}/activity?days=90` answers the heatmap Capsuleers draws:
  the kills per UTC hour and weekday over the last `days` days (1 to 90, 90
  by default). The window starts at midnight UTC `days` days ago and runs to
  now, as Pilot Intel's does; `from` is its first day. `grid` is seven rows,
  Monday first (row 0), of 24 columns, the UTC hour, with kills only;
  `kills`, `losses`, `isk_destroyed` and `isk_lost` are sums over the window;
  `daily` lists the days with data, newest first, with `date`, `kills` and
  `losses`; `last_24h` is the kills in the hour buckets of the last 24
  hours, the current hour included, so it covers between 23 and 24 hours
  (the buckets are whole hours). A character, corporation or alliance counts
  a killmail once, a kill when it is among the attackers and a loss when it
  is the victim, with the membership on the killmail, as the totals do. A
  solar system counts every killmail in it as a kill and no loss. A ship
  type counts a kill when any attacker flew it (once per killmail) and a
  loss when it is the victim's ship. Nothing filters out padding. A
  constellation or a region is the sum of its solar systems, which the
  server reads from the SDE at read time (`mapSolarSystems`, loaded at start
  and once a day, like the ship groups): it answers 503 until they are
  loaded. `complete` is false until the activity backfill is done. An ID
  with no killmail in the window is a 200 with zeros; a bad ID or a `days`
  outside 1 to 90 is a 400. The requests are `route` `characters_activity`,
  `corporations_activity`, `alliances_activity`, `systems_activity`,
  `constellations_activity`, `regions_activity` and `ships_activity`.
- **Pilot Intel.** `/v1/characters/intel` answers, for up to 250
  characters, what Capsuleers' Pilot Intel needs about their last `days`
  days (1 to 90, 90 by default): the window starts at midnight UTC `days`
  days ago and runs to now, as Capsuleers' `activity_date >= CURRENT_DATE -
  days`. Each character gets `has_data`, `counts`, `ships`, `targets` and
  `last_ships`; `from` is the first day of the window and `complete` is false
  until the intel backfill is done. `counts` are sums over the window, with
  the definitions of Capsuleers' daily rollup: `kills` (killmails the
  character is on as an attacker), `solo`, `small_gang`, `mid_gang`, `fleet`
  and `blob` (1, 2 to 5, 6 to 15, 16 to 50 and more attackers, NPCs
  included), `sum_attacker_count` (the attackers of those killmails, for the
  average fleet size), `highsec`, `lowsec`, `nullsec` and `wspace` (by
  zKillboard's location label, computed from the system for every
  killmail), `monitor_appearances` (kills in a Monitor), `zero_damage_fleet`
  (no damage, ten attackers or more), `gank_appearances` (highsec kills at a
  security status under -5), `awox_kills` (a victim of the same alliance and
  another corporation), `losses`, `cheap_deaths` (worth less than 50 million)
  and `cyno_deaths` (a cynosural field generator fitted in a slot). `ships`
  lists every ship type flown or lost, most flown first; `targets` the ten
  corporations or alliances killed most (the victim's alliance, or its
  corporation without one); `last_ships` the five ship types flown last,
  newest first, each with its kills in the window, its last use and, when
  the character lost one in the window, the ID and time of the last loss, to
  open its fit with `/v1/killmails/{id}`. A character asked twice is
  answered once. Names, tags and their thresholds, fleet partners and bait
  stay with the site: the first need ESI and the SDE, the others other
  killmails than the character's. Archived killmails count with their
  computed value, and with a value of 0 (so as cheap deaths) until the value
  pass reaches them. Measured on a desktop over the 92 days kept, the 250
  busiest characters take 110 to 145 ms over HTTP for 90 days (148 KB
  gzipped) and 32 ms for 30 days; one character well under a millisecond.
- **Prices.** `prices=true` in the query string (POST included) of
  `/v1/killmails/{id}`, the batch, `/v1/killmails`, the search,
  `/v1/days/{day}`, `/v1/feed` and the `/killmails` lists of characters,
  corporations and alliances adds `"prices": {"<typeID>": isk, ...}` to the
  `zkb` of every killmail that has them: the price of one unit of the
  victim's ship and of every item type, the items inside containers
  included, at the kill's time, by zKillboard's rule, rounded to the cent.
  A client shows the value of each line (price times quantity) without
  asking zKillboard's `/api/prices/` per type. A killmail not priced yet
  comes without the field. A live killmail is priced seconds after it
  arrives, so a reader at the head of `/v1/feed` (or of the SSE stream)
  normally gets it without prices and asks again for them a few seconds
  later, with `/v1/killmails/{id}` or the batch. An answer to
  `prices=true` where a killmail had none yet carries `Cache-Control:
  public, max-age=10` instead of the usual 60 or 300 seconds, so a cache
  does not keep it. Each record costs one more read of the database, nothing is
  computed at request time. Without the flag the answers are unchanged,
  byte for byte. The borrowed shapes (`/api/killID/`, `/ephemeral/`,
  `/stats/alltime`, port 4004) never carry it. zKillboard prices a few
  lines apart from their type, which a client applies itself: blueprint
  copies (`singleton` 2), ships in a frigate bay (flag 179) and the golden
  pod implant (33329 in flag 89) count 0.01 each.
- **Health.** `/healthz` answers `ok` on this port too, for checks through
  the Service or the public route; the kubelet asks `ADMIN_ADDR`.

JSON Lines and batch answers are gzipped when the client accepts it, which
Go's HTTP client does by default; a day shrinks about seven times.
Killmails by ID and days carry `Cache-Control: max-age=300`, because a
killmail zKillboard reprocesses changes.

## wanderer-kills compatibility

On a second port, `COMPAT_ADDR` (`:4004`, the port wanderer-kills used),
the server answers like wanderer-kills 1.6.2 did, so its clients moved over
by changing a URL. The code is in [internal/wk](internal/wk). In the
cluster it is the Service's port 4004; from outside it is under
`https://eve-kills.dedo1911.xyz/wanderer`, where the Gateway strips the
prefix before passing the request on. Wanderer and zkillbot append
`/socket/websocket` and `/api/v1/...` to the base URL they are given, so
`wss://eve-kills.dedo1911.xyz/wanderer` and
`https://eve-kills.dedo1911.xyz/wanderer` work as base URLs. Like the rest
of the API, it has no authentication. The root, the public `/wanderer`, is
a page in English on how to point Wanderer, wanderer-notifier or an SSE
client at the API, with the URLs as the visitor reached it
([help.html](internal/wk/help.html)): the HTTPRoute passes the stripped
prefix in `X-Forwarded-Prefix`. Every other unknown path answers
wanderer-kills' JSON 404.

```
GET /                            help page (HTML)
GET /api/v1/kills/stream         SSE: every killmail of the live feed (zkillbot, capsuleers-killfeed)
GET /api/v1/killmail/{id}        {"data": killmail, "timestamp": ...}, 404 if unknown (capsuleers' gap recovery)
GET /socket/websocket?vsn=       Phoenix Channels, topic killmails:lobby (Wanderer vsn=2.0.0, wanderer-notifier vsn=1.0.0)
```

The killmail is in wanderer-kills' live shape, checked against what it
sent in production for the same killmail (`TestShapeMatchesWandererKills`):
`kill_time` and `system_id` instead of `killmail_time` and
`solar_system_id`, no items, `zkb` without `href`, `attackerCount` and
`totalDroppableValue`, null keys left out, plus `character_name` and
`ship_name` on the victim and every attacker. wanderer-kills declared
corporation and alliance names and tickers but never filled them in; here
they are filled in when known.

- **SSE.** `retry: 2000`, then one `data: <json>` per killmail and a `:
  ping` comment after 10 s of silence. `system_ids=` picks systems; without
  it the stream has them all. No resume, as before.
- **WebSocket.** Join `killmails:lobby` with `{systems, character_ids}`; the
  reply is `{status: "connected", subscription_id, subscribed_systems,
  subscribed_characters}`. A second join replaces the subscription
  (wanderer-notifier rejoins when its tracked systems change).
  `subscribe_systems`, `unsubscribe_systems`, `subscribe_characters`,
  `unsubscribe_characters` and `get_status` answer like wanderer-kills. A
  join, and every newly subscribed system, gets a preload: up to 5
  killmails per system from the last 24 hours, newest first, in one
  `killmail_update` per system with `preload: true`. Live killmails come
  one per `killmail_update`, for the subscribed systems, or with no system
  subscribed for the subscribed characters. Heartbeats on topic `phoenix`
  get a reply; a socket silent for 60 s, pings included, is closed. Refs
  go back as the client sent them (Wanderer's library sends integers). On
  shutdown a joined socket gets `phx_close` before the socket closes:
  Wanderer's client reconnects on that within seconds, while it did not
  notice the socket itself going away until its 15-minute silence check.
- **Differences, on purpose.** wanderer-kills sent every live killmail
  twice on the WebSocket, dropped killmails published more than an hour
  after the kill, kept two days in memory and forgot them on restart. Here
  a killmail goes out once (a reprocessed one is not sent again), late
  ones go out too, and the preload and the lookup read the whole archive.
  `kill_count_update` and the preload status events never fired in
  wanderer-kills and are not sent.
- **A client that falls 1000 killmails behind** is disconnected; it
  reconnects and gets a preload.

### Names

Names are looked up at serve time and cached in the database (key `n`);
the stored records stay as zKillboard sent them.

- Characters, corporations and alliances: ESI `POST /universe/names`, up
  to 1000 IDs a request. ESI refuses a whole batch over one unknown ID, so
  a refused batch is split in half until the bad IDs are alone, and those
  are remembered as missing for a day. Names are trusted for 7 days.
- Corporation and alliance tickers: `/corporations/{id}` and
  `/alliances/{id}`, fetched in the background for 30 days, and added to
  killmails once known.
- Ship names: eve-sde-server (`SDE_URL`), one batch request, cached for the
  life of the process.

ESI's error budget is per IP and shared with vip-portal-be, so no request
goes out while `X-ESI-Error-Limit-Remain` is 50 or less, until the window
resets. A live killmail waits at most 3 s for its names, and goes out
without the ones not known by then.

## How the data gets in

Three loops run in the process, all against R2Z2. zKillboard's terms are a
non-empty User-Agent, compression, at most 15 requests a second per IP, and
at least six seconds before asking again for a sequence that answered 404.
Past the limit zKillboard bans the IP for an hour.

We count on 10 a second, not 15, because we don't trust the figure.
`R2Z2_RATE` refuses more than 10.

R2Z2 also bans an IP for an hour over "excessive 404 responses", as its
answer says, at a threshold it doesn't publish. That is what banned ours
four times in November 2026, while the two replicas made under 2 requests
a second between them. At the head of the feed each one asked again six
seconds after every 404, so the IP got twice the 404s of a single client:
about 20 a minute, every minute, with no spike before any of the bans. The
wait after a 404 at the head is `R2Z2_IDLE_WAIT`: six seconds times the
replicas behind one IP. Production ran two at 12 s, one 404 every six
seconds from the IP, from 29 November to 3 December 2026; it now runs them
at 30 s (below).

The IP was banned again on 2 December 2026, at about 10 404s a minute.
zKillboard's own figures for our IP over the 24 hours before showed no
other client, and Squizz pointed at `sequence.json`: the live feed read it
after every 404, 13,460 times that day. He wants it read only at startup,
when a client doesn't know where to begin. The live feed now reads it once
per start.

That was not the cause. On 3 December 2026 at 09:26 UTC the IP was banned
again after 13 hours at a median of 10 404s a minute between the two
replicas, never more than 16 in a minute, with no spike before the ban and
one read of `sequence.json` per replica. Our traffic looked the same before
every ban, and stayed well under the 50 404s a minute Squizz described, so
the rule counts something we can't see from here. Until he says what,
production waits 30 s after a 404 at the head: about 4 404s a minute from
the IP, at the cost of about nine more seconds, on average, before a new
killmail arrives.

The limit is per IP and the cluster leaves from one, which it shares with
every device behind the same connection. So the process holds every
request it makes, from all three loops, to `R2Z2_RATE` (2 a second, no
bursts). A 403 or 429 holds every request for `R2Z2_BLOCK` (15 minutes),
or longer if `Retry-After` asks. In production the two replicas run at 4
each: 8 of the 10, with 2 left for whatever else goes out from that IP.

The live feed goes first. While one of its requests waits or runs, and for
a second after (`r2z2.Urgent`), the backfill and the history import wait,
so a fight is read at the full rate and they resume once the feed is back
at its head. Nothing is queued here: R2Z2 is the queue, numbered files
kept for at least a day. When zKillboard publishes faster than the budget,
the cursor falls behind and catches up afterwards. The busiest day on
record, 2018-03-03, had 42,399 killmails, 3,320 in its busiest hour (0.9 a
second) and 224 in its busiest minute (3.7 a second), counted by
killmail_time. At 2 a second the feed lags a few minutes at most on a day
like that, if zKillboard publishes them as they happen; at production's 4
it keeps up even with that minute.

**Live feed** ([internal/ingest/live.go](internal/ingest/live.go)). It
fetches `ephemeral/{N}.json`, stores the killmail and moves to N+1. A 404
past the feed's pointer (`sequence.json`, which trails the newest file by up
to 51) is the head: wait `R2Z2_IDLE_WAIT` (six seconds) and ask again. The
pointer is read once, at the first 404 after a start, and never again while
the process runs. A hole at the head looks like the head, except that it
never fills: once a sequence has answered 404 for a minute (`HoleWait`),
the loop looks one file past it, then two, up to ten, one look a minute. If
a later file exists, it asks for the missing one again (files can land out
of order) and skips it only if it is still missing. In a quiet minute that
is one more 404. A killmail the feed sends again replaces the stored copy.

The next sequence to fetch is written in the same batch as the killmail, so
the cursor and the data never disagree. After a crash, a restart or an
outage of zKillboard the loop resumes where it stopped. A 404 at or below
the pointer read at the start means the file should exist: after a second
404 on it the loop tries the next ten. If one of them exists, the missing
ones were a hole and
are skipped. If none does, the feed expired past the cursor, and a binary
search finds the oldest file R2Z2 still has. R2Z2 promises 24 hours of feed
and in November 2026 kept seven days, deleting what is older in bulk rather
than file by file. Only an outage longer than that loses killmails here,
and the history import brings them back, without zKillboard's values. Both
cases are logged and counted in `evekills_live_skipped_sequences_total`.

**Backfill** ([internal/ingest/backfill.go](internal/ingest/backfill.go)).
The live feed starts at the head on an empty database, so it is real time
from the first minute. The files R2Z2 had already published, about a week,
are read by the backfill instead: oldest first, with its own cursor, once.
They carry zKillboard's values, which the archive lacks. A killmail the live
feed stored meanwhile keeps the live copy. If files expire while the
backfill runs, it looks for the oldest one again and goes on from there,
counting the jump as `expired`. On the first deploy (2026-11-25) R2Z2 deleted
the files older than seven days ten minutes after the backfill started at
them: 16,111 sequences, 27 hours of uploads, that came in from the archive
without zKillboard's values. Every counter starts at 0, so a jump like that
shows in `increase()`; a series born at its first `Add` hides it.

**History import** ([internal/ingest/history.go](internal/ingest/history.go)).
Every hour (`HISTORY_INTERVAL`) it reads `history/totals.json`, the number of
killmails zKillboard has for each day, and imports every day before today
whose count differs from the one recorded when the day was last imported,
newest first. On the first start that is every day since 2007-12-05. Later
it is the day just closed, which R2Z2 publishes around 06:30 UTC, plus the
old days zKillboard received late killmails for. A day is two requests,
`history/{day}.json` (ID to hash) and `history/raw/{day}.json` (ID to ESI
killmail, streamed, never held whole), with `HISTORY_PAUSE` (1 s) between
days. A killmail already stored, from the feed or an earlier import, is
left alone. The day's state is written only after all its killmails are,
so an interrupted day is imported again on the next pass, and the
killmails it already stored are skipped. `/v1/days` shows the state.

**Values of archived killmails** ([internal/zkbvalue](internal/zkbvalue),
[internal/ingest/values.go](internal/ingest/values.go)). zKillboard's own
code, ported: `Price::getItemPrice` and `Build::getItemPrice` for the price
of a type on a date, and the sums of `cron/3.queueProcess.php` for the five
value fields (github.com/zKillboard/zKillboard, commit f90a16e8 of
2026-11-26). A type's price on a date is the average of its last 34 daily
prices without the two highest and two lowest, or the day's own price when
that is lower. Rare ships and manipulated items have hand-set prices, some
changing on a date. Rigs, titans, supercarriers and types without a usable
price cost their blueprint's materials at ME 10. SKINs are worth 0.01 and
capsules 10,000. The sums count what zKillboard counts: modules, rigs,
subsystems and fighters in their slots as fitted; everything inside a
destroyed container as destroyed; blueprint copies, ships in a frigate bay
and the golden pod implant at 0.01; rigs and subsystems out of the
droppable value. `points`, `npc`, `solo` and `awox` are `Points::getKillPoints`
and the `isNPC`, `isSolo` and `isAwox` of `cron/3.queueProcess.php`, with the
groups, categories and three dogma attributes (meta level, heat damage, rig
size) from the SDE; on 231 sampled killmails they match zKillboard's on 230,
the other being a killmail zKillboard marks NPC with 16 points. Before killmail 21112472 zKillboard has no
`totalDroppableValue`, so neither does the computed `zkb`; killmails 1 and 3
(December 2007) come out equal to zKillboard's to the cent.

The daily prices are zKillboard's, from `/api/prices/{typeID}/`: one request
per type, at `ZKB_RATE` (one a second), stored for good under `p<type>`.
About 30,000 types appear on killmails, so the first pass spends about eight
hours on prices. Each replica fetches its own; Cloudflare serves zKillboard's
answers from its cache for an hour, so the second replica's requests mostly
stop there. A 429 holds every price request for its `Retry-After` (or
`ZKB_BLOCK`, 15 minutes), a 403 four times as long.

zKillboard computes a killmail's values when it comes in, with the history
it has then: the days before the kill. At some point it recalculated every
killmail up to mid-2023 with the whole history. The pass does the same:
killmails before `VALUES_FULL_HISTORY_BEFORE` are priced with the whole
history, later ones with the days before their price day (the kill time
minus an hour, as zKillboard uses). Compared with zKillboard's `totalValue`
on samples of real killmails (`ZKB_CHECK=1 go test -run
TestCheckAgainstZKillboard ./internal/zkbprices/`, November 2026):

| killmails | priced with | sampled | median off, per day | within 1% | within 5% |
|---|---|---|---|---|---|
| five days from 2010-06-10 to 2023-06-20 | the whole history | 46 | 0.00% | 46 | 46 |
| sixteen days from 2023-06-23 to 2026-11-10 | the days before the kill | 128 | 0.00% to 0.33% | 117 | 126 |
| live feed, 2026-11-20, two samples | the days before the kill | 54 | 0.14% and 0.16% | 50 | 51 |

2023-06-20 matches the whole history and 2023-06-23 the days before, so the
default cut-off is 2023-06-21.

The misses are items new to the market with a short, falling history, such
as the Strategic Intel of the faction warfare update: zKillboard priced them
with the few days it had when the killmail came in. zKillboard also adds
hand-set prices now and then (`fixed.go` mirrors them at that commit).

The pass walks every stored killmail once, in ID order, keeping its position
in `m values`, and rewrites the archived ones; a killmail from the live feed
or its backfill is never touched, and one that the live feed replaces while
the pass runs keeps the live copy. Archived killmails stored later (after an
outage longer than the feed's seven days, or ones zKillboard got late) are
marked pending by the history import and computed two days after their
kill, once their prices are in zKillboard's history. A new `valuesVersion`
in the code starts the walk over.

**Prices of the item lines** ([internal/ingest/prices.go](internal/ingest/prices.go),
[internal/store/prices.go](internal/store/prices.go)). zKillboard's `zkb`
carries only totals; clients such as capsuleers-killfeed priced each line
by asking zKillboard's `/api/prices/{typeID}/` per type on arrival. The
value pass already prices every type of an archived killmail, so the
prices of every killmail are stored, once: the victim's ship and every
`item_type_id` in `victim.items`, with the items of containers down to
three levels, capsuleers-killfeed's set. They are written only when every
type has a price. A killmail keeps the first prices written for it:
whoever writes them later only clears its mark.

A killmail with a type whose history cannot be had (zKillboard failing
for that type, an answer that cannot be read) gets no prices and holds up
nothing else: it is marked with its attempts and tried again after a
minute, then 4, 16 and 64, and given up after five attempts, about an
hour and a half: its mark goes, it is logged and counted `failed`. While
zKillboard holds requests (429, 403) everything waits, as before, and
that is not counted as an attempt.

- Archived killmails get them from the value pass, in the batch that writes
  their values, from the same Pricer: the values are the sums of those
  prices (times the quantities, with the exceptions above). When only the
  prices fail (a ship in a frigate bay counts 0.01 in the values, but its
  line has its type's price), the record and its values are written all
  the same and the killmail is marked for its prices. A failure of the
  values holds the value pass for a minute, and nothing else.
- A killmail from the live feed or its backfill is marked in the batch
  that stores it (`a`), and the value loop prices it about five seconds
  later (to take a fight's killmails together), with the same rule and the
  same history cutoff as an archived killmail of that time: the days
  before the kill's price day, which is what zKillboard had when it valued
  it, `currentPrice` for a type with a market history. Its `zkb` stays
  zKillboard's; the prices are stored beside it and are not zKillboard's
  own, so they do not always sum to its totals (within a few tenths of a
  percent on samples, as in the table above). A type whose stored history
  was fetched more than 12 hours ago is fetched again first, at
  `ZKB_RATE`: a killmail with several such types waits a few seconds more,
  and all of them wait while zKillboard holds requests. Live killmails go
  first at every turn of the loop, ahead of the value pass and the walk,
  which yield after five seconds of work; while the value pass runs its
  first walk on an empty volume, a batch of it can hold them longer.
- The killmails stored before the prices existed (the whole archive and
  the live feed since 2026-11-25 on the first deploy) are priced by a walk
  in ID order, with its position in `m prices`, from the stored histories
  (fetching one, at `ZKB_RATE`, only when it is too old for the killmail,
  as the value pass does). It leaves archived killmails without values to
  the value pass, and marked killmails to their retries; one it cannot
  price is marked and the walk goes on past it. For archived killmails it prices with today's stored
  histories, which are the ones the values were computed from unless
  zKillboard changed a history since. It runs in the same loop and reads
  only the database for most killmails; on the whole archive expect a few
  hours, like the CPU part of the value pass (an estimate, not measured).
  `evekills_killmail_prices_complete` turns 1 when it is done.

Prices need the value loop: with `VALUES` off nothing is priced, and live
killmails keep their marks until it is on again.

**Statistics** ([internal/stats](internal/stats),
[internal/store/stats.go](internal/store/stats.go)). Every number of
`/stats/alltime` is a sum, so every killmail stored adds to them with Pebble
merge operands in the same batch: no read, nothing lost in a crash. Storing a
killmail again (the live feed's copy, or the archive's with values) takes
the old copy's contribution back and adds the new one's. The killmails
stored before the statistics existed are counted by a backfill that walks
them in ID order once the value pass is done, so the archive is counted
with its values; a killmail stored meanwhile carries an `x` mark and is
skipped, which is what keeps it from being counted twice. The recent days
are kept for 100 days and pruned daily.

**Pilot Intel** ([internal/intel](internal/intel),
[internal/store/intel.go](internal/store/intel.go)). The counters, ships and
targets of a character are summed per UTC day with merge operands in the
batch that stores the killmail, as the statistics are, and a new copy of a
killmail moves its contribution the same way: the value pass or the feed
can turn a cheap death into an expensive one. Only the last 92 days are kept
(the 91 a window of 90 days can touch, and one more for the expiry to run
after midnight); older killmails are never counted. The last use and last
loss of each ship type by each character are a maximum, not a sum: the
writer reads the stored one first, under the store's lock, and keeps what
the batch already wrote, since a read of the database does not see it. The
killmails stored before the keys existed are counted by a backfill that
walks the day index from the first day kept, without waiting for the value
pass, with a `z` mark playing the part of the statistics' `x`: 1 minute 32
seconds for the 1.47 million killmails of 92 days, on a desktop. Once done,
a pass at the first hourly check after midnight UTC drops the day that fell
out, and the last uses and losses older than every day kept: 58,000 keys in
half a second, or about 3 seconds with a cold cache.

The location label is zKillboard's (`cron/3.queueProcess.php`, commit
f90a16e8): highsec from security 0.45, lowsec from 0, nullsec below 0 out of
Pochven and Zarzakh, w-space, Drifter and Abyssal space by region. The
table of systems is generated from the SDE into
[internal/intel/bands.go](internal/intel/bands.go) by `task bands`, so a
write never waits for eve-sde-server; a new SDE that moves a system across a
band needs the task run again, and `intelVersion` bumped only if the counts
of the days kept should change.

**Monthly statistics** ([internal/stats/monthly.go](internal/stats/monthly.go),
[internal/store/monthly.go](internal/store/monthly.go)). The months and the
ship types killed of `/stats/history` are sums like the totals, written in
the same batch and moved the same way when a killmail is stored again, but a
family of their own: they have their own version, their own `e` mark and
their own backfill, so adding them did not count the totals again, and a new
`monthlyVersion` counts the archive again without touching them. The
backfill walks the stored killmails in ID order once the value pass is done;
on 92 days of killmails it counted 24,000 a second on a desktop. In the
cluster, on 1 December 2026, the 96.5 million killmails of the archive took
1 hour 9 minutes on one replica and 1 hour 28 minutes on the other. The ship types lost are the losses of `u`, so they need no key of
their own. The groups are read from eve-sde-server at start and once a day
(`types`, `typeID` and `groupID` only), apart from the value loop, so the
endpoint works with `VALUES` off.

**Activity heatmap** ([internal/stats/activity.go](internal/stats/activity.go),
[internal/store/activity.go](internal/store/activity.go),
[internal/ingest/activityfill.go](internal/ingest/activityfill.go)). The
kills per UTC hour of each character, corporation, alliance, solar system and
ship type are one key per entity and day (`H`), holding the 24 hourly kill
counts, the losses and the ISK destroyed and lost, summed with merge
operands in the batch that stores the killmail. A killmail stored again
(the value pass, a live copy of an archived one) takes its old contribution
back and adds the new one, so the ISK follows and nothing counts twice; its
hour and day, which do not change, give the same keys. The day comes first
in the key, as in `r`, so the expiry is one range. Only the last 92 days are
kept, like Pilot Intel's, and a killmail of an older day writes nothing, so
the archive's 96 million killmails cost the writers only a read of their
time. The backfill walks the day index over the days kept, in day and ID
order, with a `G` mark playing the part of Pilot Intel's `z`, and does not
wait for the value pass. After midnight UTC the expiry drops the day that
fell out. Constellations and regions are not stored: they are the sum of
their systems at read time, so a region of 120 systems is 120 keys a day.
`activityVersion` has its own version, cheap like `intelVersion`: bump it
and the next start counts the 92 days again. It touches no other version.

### First start

On an empty database the live feed starts at the head (`LIVE_START=latest`)
and the backfill takes the week before it. `LIVE_START=oldest` makes the
live feed start at the oldest file instead, with no backfill, and a number
starts at that sequence.

The participant index (see Storage) is written with each killmail. A
database filled by a version without it is indexed by a backfill that walks
the stored killmails in ID order, keeps its position in the database and
reads only the disk. Its first run on ore, with the history import going on
and the pod at its 2-CPU limit, indexed 27 million killmails in 15 to 18
minutes (25,000 to 30,000 a second); the whole archive would take about an
hour. `evekills_index_complete` turns 1 when it is done.

The search index (solar systems and ship types, see Storage) is written
with each killmail too, and a database filled before it existed is indexed
by its own backfill: the same walk with its own position, started once the
participant index is complete. It reads the same records, so it should take
about as long, an hour for the whole archive (expected, not measured yet).
`evekills_search_index_complete` turns 1 when it is done.

The value index (see Storage) is written with each killmail with a value
too, and a database filled before it existed is indexed by its own
backfill, started once the search index is complete. It walks the day
index from the newest day back, under the write lock a batch at a time,
so the recent windows that a search by value asks most are complete
first: a search whose window starts after the day the backfill has
reached is read from the index already, the others scan until then. A
database created empty starts with it done.
`evekills_value_index_backfill_day_timestamp_seconds` says how far back it
has got and `evekills_value_index_complete` turns 1 when it is done.

The history import walks back to 2007: 6,930 days, about 30 GB downloaded,
at about three seconds a day on the busy years. Expect seven to eight hours.
The backfill shares the request budget with it, so its 100,000 files take
about a day. The API answers throughout, with whatever is in so far, but
`/readyz` fails until the history import has finished a pass (see Volume).

## Storage

The killmails are in a [Pebble](https://github.com/cockroachdb/pebble)
database (CockroachDB's LSM storage engine, pure Go) under `DATA_DIR`. Its
sstables are cut into 64 KiB blocks and compressed with zstd. Killmails
sorted by ID are sorted by time, so a block holds about 25 killmails of the
same minutes that share most of their JSON, and it compresses about eight
times. A lookup by ID reads one block, decompresses it in well under a
millisecond and keeps it in the block cache (`CACHE_BYTES`, 256 MiB).

Keys ([internal/store/store.go](internal/store/store.go)), integers big-endian:

```
k <id:8>            the record: format byte, source byte (history or live), JSON
d <day:4> <id:8>    day index (day = killmail_time as yyyymmdd), empty value
s <seq:8>           live feed: <id:8> <uploaded_at:8>
c <day:4>           killmails stored for the day
h <day:4>           history import state of the day, JSON
m r2z2-next         next R2Z2 sequence to fetch
m r2z2-backfill     backfill cursor and end
m history-synced    last finished pass of the history import
n <id:8>            name cache of the compatible API, JSON
i <kind:1> <entity:4> <role:1> <day:4> <id:8>
                    participant index, empty value: kind is character,
                    corporation or alliance, role kill (attacker) or loss (victim)
m index             index layout version, done flag and backfill position
g <kind:1> <id:4> <role:1> <day:4> <id:8>
                    search index, empty value: kind is solar system (role 0) or
                    ship type, role kill (an attacker flew it) or loss (the victim's)
m search-index      search index layout version, done flag and backfill position
V <kind:1> <id:4> <role:1> <day:4> <^value:8> <^id:8>
                    value index, empty value: the search index's systems and ship types,
                    each day's killmails by zkb.totalValue, highest first, then highest ID
W <day:4> <^value:8> <^id:8>
                    value index of every killmail with a value, by day
m value-index       value index layout version, done flag and backfill position (day and ID)
p <type:4>          zKillboard's price history of a type: fetch time, current price, days, prices
v <id:8>            archived killmail waiting for its values, empty value
m values            value pass version, done flag and walk position
q <id:8>            prices of the item lines of a killmail: format byte, count, then
                    type ID deltas and prices in cents as uvarints, types ascending
a <id:8>            killmail waiting for its prices: empty for a live or backfilled one,
                    <attempts:1> <next try:8, Unix seconds> for one whose prices failed
m prices            prices walk version, done flag and walk position
t <kind:1> <entity:4>              statistics totals, a merge of zigzag varints
r <day:4> <kind:1> <entity:4>      one day's kills, losses and ISK, kept 100 days
u <kind:1> <entity:4> <ship:4>     kills and losses by ship type
y <kind:1> <entity:4> <system:4>   kills and losses by solar system
w <kind:1> <entity:4> <char:4>     a corporation's or alliance's member: kills, losses, ISK
x <id:8>            killmail counted in the statistics ahead of their backfill, empty value
m stats             statistics version, done flag and backfill position
j <char:4> <day:4>                       Pilot Intel: a character's counters of the day, kept 92 days
l <char:4> <day:4> <ship:4>              ... ships flown and lost
o <char:4> <day:4> <kind:1> <entity:4>   ... kills by the victim's alliance or corporation
L <char:4> <ship:4>                      ... last use and last loss of a ship type:
                                         <used at:4> <id:8> <lost at:4> <id:8>
z <id:8>            killmail counted for Pilot Intel ahead of its backfill, empty value
m intel             Pilot Intel version, done flag and backfill position (day and ID)
b <kind:1> <entity:4> <month:4>    one month (yyyymm): kills, points, ISK destroyed, losses,
                                   points and ISK lost, killmails with computed values
f <kind:1> <entity:4> <type:4>     killmails on which the entity killed a victim of this type
e <id:8>            killmail counted in the monthly statistics ahead of their backfill, empty value
m monthly           monthly statistics version, done flag and backfill position
H <day:4> <kind:1> <entity:4>      activity heatmap, kept 92 days: kills of each UTC hour (24),
                                   losses, ISK destroyed and lost; kind is character, corporation,
                                   alliance, solar system (4) or ship type (5)
G <id:8>            killmail counted in the activity ahead of its backfill, empty value
m activity          activity version, done flag and backfill position (day and ID)
```

The merge operator sums the values element by element. Pebble records the
merger's name in the database and refuses another, and this database was
created with the default, so the summing merger carries the default's name,
`pebble.concatenate`; nothing was merged before it existed.

Under one entity and role the index keys sort by day and then by ID, so a
period is one range and the newest killmails are at its end. A list or a
count over several roles or entities merges the ranges in that order. The
victim and the attackers of a killmail never change, so a newer copy of a
killmail writes the same keys and the index never removes any. A new
`indexVersion` in the code drops the index at the next start and builds it
again.

The search index has the same layout under its own prefix and state, so a
new `searchIndexVersion` drops and rebuilds it alone, and a new
`indexVersion` leaves it alone. A ship type that several attackers flew is
one key. The value pass rewrites records but never the system or the
ships, so it writes no entries.

The value index (V and W) lists each day's killmails by value under the
search index's systems and ship types, and all of them under W. `^value`
is the float64 of `zkb.totalValue` in an order-preserving form (sign bit
set for a positive number, every bit flipped for a negative one),
inverted, and `^id` the killmail ID inverted, so a day read forward is the
order of the search by value: highest value first, then highest ID. The
value is the exact float64, not cents: the search's cursor
(`before_value`) is exact, and some computed values have more than two
decimals. A killmail without a value has no entries. Unlike the other
indexes this one follows the record: the live feed replacing an archived
copy, the feed sending a killmail again with another value, and the value
pass rewriting a killmail (every one, at a new `valuesVersion`) delete the
old entries and write the new ones in the batch that writes the record. A
killmail is never deleted, so its entries are not either. A new
`valueIndexVersion` drops V and W and walks again.

### Size

Measured on 878,000 real killmails (October and November 2026) after a full
compaction, which is where nearly all the data sits in steady state: 263 MB
of sstables, **about 300 bytes a killmail**. Older killmails are smaller
(about 215 bytes in 2009). For the 96.4 million killmails of `totals.json`
in November 2026:

| | |
|---|---|
| whole archive, compacted | about 27 GB |
| peak during the first import (compactions in flight) | about 35 GB |
| WAL, fixed | about 250 MB |
| growth | about 1.6 GB a year (5 to 6 million killmails) |
| participant index | at most about 6 GB |
| search index | about 4 to 6 GB, estimated |
| value index | about 5 to 7 GB, synthetic estimate |
| statistics | at most about 4 GB |
| prices of the item lines | about 7 to 9 GB, estimated |
| Pilot Intel, the 92 days kept | about 76 MB |
| monthly statistics | about 1.3 to 1.4 GB, measured |
| activity heatmap, the 92 days kept | about 90 MB, synthetic estimate |

The index was measured on two days (10 June 2025 and 18 November 2026,
28,000 killmails): 4 to 6 characters a killmail, 50 bytes a killmail for
the characters and 63 with corporations and alliances, against 318 for the
records. That is an upper bound: over the whole archive the keys of one
entity sit closer together and compress better.

The search index is not measured yet. It writes a key for the system, one
for the victim's ship and one for each ship type among the attackers:
about 4 to 6 keys a killmail. At the 10 bytes a key the characters took,
that is 40 to 60 bytes a killmail, 4 to 6 GB over the archive, and less in
practice: a system or a ship type has far more killmails than a character,
so its keys sit closer together.

The value index was measured on a synthetic week at the real volume
(113,155 killmails, compacted): 10.6 bytes a V key, against 4.8 for the
same keys of the search index, because the value and the ID in the middle
of the key do not repeat from one key to the next, and 8.8 bytes a
killmail for W. At the 4 to 6 search keys a killmail of the real archive
(the synthetic attackers fly more ships: 9.6 keys) that is 50 to 75 bytes
a killmail, 5 to 7 GB over the 96.4 million. Indexing characters,
corporations and alliances too would add about 12 keys a killmail, over
12 GB, which is why it is not done: those searches are answered as
"Search by value" says.

The statistics were measured on 28 consecutive days of June 2025 (483,000
killmails): 3.7 bytes a killmail for the totals, 11.7 for the ships and
18.4 for the systems, all three falling as the period grows (15.3, 28.0 and
28.5 on one day), because the same entities come back. The members of
corporations and alliances add 8.4 bytes a killmail on seven days, where
the ships take 18.1. About 40 bytes a killmail over the whole archive is
the upper bound above.

The prices are not measured yet. A killmail of 2026-06-10 (15,089
killmails) has 11.2 distinct types on average, which makes a value of
about 80 to 90 bytes, mostly the prices in cents; the same type comes back
at the same price all day, so compression should take some of it off.
About 7 to 9 GB over the archive is the estimate without it.

Pilot Intel was measured on the 92 days from 1 September to 1 December 2026
(1,473,307 killmails, 197,049 characters) after a full compaction: 76.4 MB,
52 bytes a killmail. The day counters take 15.6 MB (1.38 million keys), the
ships 19.1 MB (2.20 million), the targets 22.9 MB (2.36 million) and the last
uses and losses 18.8 MB (0.96 million). It keeps about that size: the expiry
drops about 58,000 keys a night.

The monthly statistics were measured on the same 92 days: the months take
7.8 MB (397,000 keys, 5.3 bytes a killmail) and the types killed 21.0 MB
(2.87 million keys, 14.3 bytes a killmail). A month is a key of its own, so
the months grow with the archive: about 0.5 GB for 96.5 million killmails.
The types killed are an upper bound at 1.4 GB: like the ships of `u`, the same
entity kills the same types again, so over a longer period they take less
for each killmail. In production the database grew by 1.39 GiB on one
replica and 1.28 GiB on the other between the start of the backfill and its
end (1 December 2026), with compactions still running: inside the estimate.

The activity heatmap has not been measured in production yet. On a
synthetic load (1,473,307 killmails spread over 92 days, an attacker count
averaging 6 and Zipf-distributed characters, corporations, systems and ships,
so the figures say how it scales, not what the data will be) after a full
compaction: 4.95 million keys, 210 MB of keys and values, **89 MB on disk, 60
bytes a killmail**, 25.8 operands written for each. Writing the 1.47 million
killmails took 87 seconds (16,900 a second, merge and decode included, on a
desktop). Reading 90 days of one entity is 90 point reads: 0.2 to 1.2 ms
for a character or an alliance, and about 18 ms for a region of 120 systems,
10,800 reads, with the cache warm and 17 to 36 ms the first time. The real
numbers are to be put here once measured on a replica.

The same killmails measured in other shapes, for comparison:

| storage | per killmail | whole archive |
|---|---|---|
| JSON as served (raw) | 2.2 KB | 212 GB |
| one file per killmail, 4 KiB blocks | 4.5 KB | 430 GB and 96 million inodes |
| Postgres 18, `jsonb` with lz4 TOAST, primary key only | 1.1 KB | 110 GB per instance |
| zstd per record, no dictionary | 520 B | 50 GB |
| zstd per record, trained dictionary | 340 B | 33 GB |
| Pebble, zstd on 64 KiB blocks | 300 B | 27 GB |

Postgres stores most killmails uncompressed: TOAST only compresses values
over 2 KB, and many killmails are smaller. A CNPG cluster also keeps three
copies, and its backups a fourth.

### Volume

One process owns a database (Pebble locks its directory), so availability
comes from replicas that each keep their own: a StatefulSet of two, each
with its own volume and its own reading of R2Z2. A rolling update takes
them one at a time, and a node that dies takes one replica with it while the
other answers. The two answer the same killmails, give or take the seconds
between their reads of the feed; a `/v1/feed` client can move between them,
since both use R2Z2's sequence numbers.

The volumes are LINSTOR `nvme-single` (one copy each, bound to the node of
its pod): the second replica is the redundancy. An LSM tree fsyncs, renames
and locks files, which is what NFS does worst, so `quantum-nfs` is not used.

`/readyz` fails until the history import has finished a pass over every day,
a mark stored in the database. A replica rebuilding from an empty volume
stays out of the Service for the hours of the import while the other
answers; a restart is ready at once. On the very first deploy both are
rebuilding, so the Service has no replica for the first seven to eight
hours. `READY_AFTER_HISTORY=false` turns the check off. Opening the database
reads Pebble's manifest and replays the last WAL, not the data (half a
second for the test database above).

Everything but zKillboard's values can be downloaded again from R2Z2, so a
lost volume costs a re-import and the values of the killmails that replica
saw live; the other replica still has them.

## Configuration

Every setting is a flag or an environment variable; the flag wins.

| variable | default | |
|---|---|---|
| `LISTEN_ADDR` | `:8080` | API |
| `ADMIN_ADDR` | `:9090` | `/healthz`, `/readyz`, `/metrics` (not in the Service; `/healthz` is on `LISTEN_ADDR` too) |
| `DATA_DIR` | `/data/db` | database directory |
| `CACHE_BYTES` | `256MiB` | Pebble block cache |
| `R2Z2_URL` | `https://r2z2.zkillboard.com` | |
| `USER_AGENT` | `eve-kills-server/<version> (+https://github.com/dedo1911/eve-kills-server)` | sent to R2Z2 |
| `R2Z2_RATE` | `2` | requests a second to R2Z2, all loops together (at most 10) |
| `R2Z2_BLOCK` | `15m` | hold every R2Z2 request this long after a 403 or 429 |
| `R2Z2_IDLE_WAIT` | `6s` | wait after a 404 at the head of the live feed (at least 6s; 6s times the replicas behind one IP) |
| `LIVE` | `true` | follow the live feed |
| `LIVE_START` | `latest` | first sequence on an empty database: `latest`, `oldest` or a number |
| `BACKFILL` | `true` | after a `latest` start, read the week R2Z2 had already published |
| `HISTORY` | `true` | import the daily archives |
| `HISTORY_INTERVAL` | `1h` | time between two reads of `totals.json` once nothing is left |
| `HISTORY_PAUSE` | `1s` | wait between two days of an import |
| `VALUES` | `true` | compute zKillboard's values for archived killmails, and the prices of the item lines of every killmail (needs `SDE_URL`) |
| `VALUES_FULL_HISTORY_BEFORE` | `2023-06-21` | killmails before this day are priced with the whole history |
| `ZKB_URL` | `https://zkillboard.com` | for `/api/prices/{typeID}/` |
| `ZKB_RATE` | `1` | requests a second to zKillboard's price API (at most 5) |
| `ZKB_BLOCK` | `15m` | hold price requests this long after a 429, four times as long after a 403 |
| `READY_AFTER_HISTORY` | `true` | fail `/readyz` until the history import has finished a pass |
| `COMPAT_ADDR` | `:4004` | wanderer-kills-compatible API, empty to disable |
| `ESI_URL` | `https://esi.evetech.net` | names for the compatible API |
| `ESI_RATE` | `10` | requests a second to ESI for names and tickers |
| `SDE_URL` | `http://eve-sde-server.dedo1911.svc.cluster.local:8080` | ship names, empty to leave them out |
| `MAX_BATCH` | `1000` | IDs per batch request |
| `LOG_LEVEL` | `info` | |
| `SHUTDOWN_DELAY` | `2s` | wait after SIGTERM before stopping |
| `GOMEMLIMIT` | 85% of the cgroup limit | |

On SIGTERM the server fails `/readyz`, waits `SHUTDOWN_DELAY`, stops the
loops, ends the long polls and drains requests for up to 15 s. Every write
is synced, so a kill at any point loses nothing.

## Metrics

The Grafana dashboard (uid `eve-kills-server`) is generated by
[scripts/dashboard.py](scripts/dashboard.py) into the kube repo (`task
dashboard`). Its first row says how much of zKillboard's archive is in:
killmails stored over zKillboard's total, days imported over the days in
`totals.json`, how far back the import has got and how many days are left.
The kube repo also has the alerts (PrometheusRule `eve-kills-server`).

On `ADMIN_ADDR`, `/metrics`:

- `evekills_requests_total{route,code}`, `evekills_request_duration_seconds{route}`,
  `evekills_response_bytes_total{route}`, `evekills_client_requests_total{client}`
  (the product name at the start of the User-Agent), `evekills_killmails_served_total`
- `evekills_search_duration_seconds{sort=newest|value}` and
  `evekills_search_examined{sort}` (index entries and records read) for the
  searches that got past the checks, and `evekills_search_truncated_total`, the
  searches by value stopped at their cap, and
  `evekills_search_value_path_total{path=index|scan|backfill|budget}`, how each
  search by value was answered: the value index, the walk of small sets, or the
  walk as a fallback while the value index backfill has not reached the window
  or when the index read too much; the dashboard's Search row shows the
  latency by order, the share truncated, the share of fallbacks and the value
  index backfill
- `evekills_r2z2_requests_total{kind,code}` and `evekills_r2z2_request_duration_seconds{kind}`,
  kind being `sequence`, `ephemeral`, `totals`, `hashes` or `raw`;
  `evekills_r2z2_blocked` is 1 while a 403 or 429 holds every request
- `evekills_live_next_sequence`, `evekills_live_pointer_sequence`,
  `evekills_live_last_upload_timestamp_seconds` (lag: `time() - ` this),
  `evekills_live_killmails_total{result=new|updated}`,
  `evekills_live_skipped_sequences_total{reason=hole|expired|invalid}` (backfill included)
- `evekills_backfill_next_sequence`, `evekills_backfill_killmails_total{result=stored|kept}`
- `evekills_history_days_total{result=imported|missing|failed}`,
  `evekills_history_killmails_total{result=new|known|invalid}`,
  `evekills_history_pending_days`, `evekills_history_last_sync_timestamp_seconds`
- `evekills_history_zkill_killmails`, `evekills_history_zkill_days`,
  `evekills_history_days_imported`, `evekills_history_oldest_imported_day_timestamp_seconds`:
  the archive's coverage
- `evekills_index_complete`, `evekills_index_backfill_after_killmail_id`,
  `evekills_index_backfill_target_killmail_id`, `evekills_index_backfill_killmails_total`:
  the backfill of the participant index
- `evekills_search_index_complete`, `evekills_search_index_backfill_after_killmail_id`,
  `evekills_search_index_backfill_target_killmail_id`,
  `evekills_search_index_backfill_killmails_total`: the backfill of the search index
- `evekills_value_index_complete`, `evekills_value_index_backfill_day_timestamp_seconds`,
  `evekills_value_index_backfill_target_killmails`,
  `evekills_value_index_backfill_killmails_total`: the backfill of the value index
- `evekills_values_killmails_total{result=computed|kept}`, `evekills_values_walk_after_killmail_id`,
  `evekills_values_walk_target_killmail_id`, `evekills_values_complete`: the value pass
- `evekills_prices_types`, `evekills_prices_requests_total{code}`, `evekills_prices_blocked`:
  zKillboard's price histories
- `evekills_killmail_prices_total{source=value|live|walk,result=written|missing|failed|kept}`
  (missing: an attempt failed, tried again; failed: given up; retries count as live),
  `evekills_killmail_prices_pending`, `evekills_killmail_prices_walk_after_killmail_id`,
  `evekills_killmail_prices_walk_target_killmail_id`, `evekills_killmail_prices_complete`:
  the prices of the item lines
- `evekills_stats_complete`, `evekills_stats_backfill_after_killmail_id`,
  `evekills_stats_backfill_target_killmail_id`, `evekills_stats_backfill_killmails_total`:
  the backfill of the statistics
- `evekills_intel_complete`, `evekills_intel_backfill_after_killmail_id`,
  `evekills_intel_backfill_day_timestamp_seconds`, `evekills_intel_backfill_target_killmails`,
  `evekills_intel_backfill_killmails_total`: the backfill of Pilot Intel;
  `evekills_intel_stored_killmails_total` counts the killmails counted as they
  are stored; `evekills_intel_expired_keys_total`, `evekills_intel_expiry_seconds`
  and `evekills_intel_expiry_timestamp_seconds`: the daily expiry. Its requests
  are `route="characters_intel"` in the request metrics.
- `evekills_monthly_complete`, `evekills_monthly_backfill_after_killmail_id`,
  `evekills_monthly_backfill_target_killmail_id`, `evekills_monthly_backfill_killmails_total`:
  the backfill of the monthly statistics; their requests are `route` ending in
  `_history` (`characters_history`, `corporations_history`, `alliances_history`)
- `evekills_activity_complete`, `evekills_activity_backfill_after_killmail_id`,
  `evekills_activity_backfill_day_timestamp_seconds`, `evekills_activity_backfill_target_killmails`,
  `evekills_activity_backfill_killmails_total`: the backfill of the activity heatmap;
  `evekills_activity_stored_killmails_total` counts the killmails counted as they are
  stored; `evekills_activity_expired_keys_total`, `evekills_activity_expiry_seconds`
  and `evekills_activity_expiry_timestamp_seconds`: the daily expiry. Its requests are
  `route` ending in `_activity` in the request metrics.
- `evekills_compat_connections{kind=sse|v1|v2}`, `evekills_compat_killmails_sent_total{kind}`,
  `evekills_compat_preloads_total`, `evekills_compat_dropped_subscribers_total`,
  `evekills_compat_frames_total{event}`, `evekills_compat_killmail_lookups_total{result}`
- `evekills_names_lookups_total{result}`, `evekills_names_tickers_total{result}`,
  `evekills_names_esi_requests_total{code}`, `evekills_names_sde_requests_total{code}`,
  `evekills_names_esi_budget_holds_total`
- `evekills_store_killmails`, `evekills_store_days`, `evekills_store_disk_bytes`,
  `evekills_store_sstables`, `evekills_store_read_amplification`,
  `evekills_store_compactions_total`, `evekills_store_block_cache_{hits,misses}_total`,
  `evekills_store_block_cache_bytes`

## Development

```bash
task test          # go vet and the unit tests, with -race
task run           # run on data/db, following the feed from its head
task build         # build the image locally
task               # build and push :latest and :<commit> to git.dedo1911.xyz/vip/eve-kills-server
```

The image tag is the commit; put it in
`clusters/ore/dedo1911/eve-kills-server.yaml` of the kube repo to deploy.
