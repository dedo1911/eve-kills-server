# CLAUDE.md

Guidance for Claude Code in this repository. README.md is the reference for
the API, the ingest loops, the storage layout, configuration and metrics;
this file covers how to work on the code and what breaks if you are not
careful.

## What it is

eve-kills-server mirrors every killmail zKillboard has (from December 2007)
by reading R2Z2: the daily archives under `/history` and the live feed under
`/ephemeral`. It stores them in Pebble and serves them over HTTP, in its own
API and in several borrowed shapes so that existing clients moved over by
changing a URL. It runs on the `ore` cluster, namespace `dedo1911`, as a
StatefulSet of two replicas, each with its own volume and its own reading
of R2Z2. Public at `https://eve-kills.dedo1911.xyz`, in the cluster at
`http://eve-kills-server.dedo1911.svc.cluster.local:8080`, with the
wanderer-kills-compatible API on port 4004 in the cluster and under
`https://eve-kills.dedo1911.xyz/wanderer` from outside.

## Commands

```bash
task test        # go vet + go test -race ./...
task run         # run on data/db, live feed from its head, debug logs
task build       # build the image only
task             # build and push :latest and :<commit>
task dashboard   # write the Grafana dashboard into ../kube
```

Use `ENGINE=podman`: there is no docker on this machine.

`task run` reads the real R2Z2. R2Z2 limits and bans per IP, and the
cluster's two replicas already use 8 of the 10 requests a second we count
on. A local run from the same connection as the cluster adds to that
budget and to the 404s at the head of the feed, which is what got the IP
banned for an hour four times in November 2026. Keep local runs short, or
turn the loops off (`-live=false -backfill=false -history=false
-values=false`), or point `-r2z2` at a fake.

`ZKB_CHECK=1 go test -run TestCheckAgainstZKillboard ./internal/zkbprices/`
compares computed values with zKillboard's on real killmails. It makes real
requests to zKillboard and to this server, so it is opt-in.

## Releasing

Images are built on this PC and pushed to
`git.dedo1911.xyz/vip/eve-kills-server`; the only CI is the SDE update
below. The tag is the
commit, and `task` refuses to build it with uncommitted changes under
`cmd/`, `internal/`, the module files or the Dockerfile. Deploying is a
commit in the kube repo (`~/repo/github/dedo1911/kube`): put the tag in
`clusters/ore/dedo1911/eve-kills-server.yaml` and push `main`. That file
also holds the alerts (PrometheusRule `eve-kills-server`) and the
production settings (`R2Z2_RATE` 4, `R2Z2_IDLE_WAIT` 30s), with comments in
Italian on why.

- Always pass `--context ore` to kubectl: the default context is a work
  cluster.
- The kube checkout is shared with other sessions. Pull before editing,
  `git add` only your paths, and read `git log` for the manifest first.
- The rollout takes the replicas one at a time. A restart is ready at once;
  a replica on an empty volume stays unready for the seven to eight hours of
  the history import, while the other answers.

### SDE update in GitHub Actions

`.github/workflows/sde-update.yml` runs every day at 12:30 UTC (and by hand
from the Actions tab). When `sde.evetech.net` has a release newer than the
one in the header of `internal/intel/bands.go`, it waits (up to 75 minutes)
for eve-sde-server to serve it, runs `scripts/bands.py` and commits the
file to main as `github-actions[bot]`: pull before working. When a system
changed band, it also builds the image and moves the tag in
`clusters/ore/dedo1911/eve-kills-server.yaml` on `main` of the kube repo,
but only if the bands are the one change in the build inputs since the
deployed commit; otherwise the run fails and the release is by hand.
Secrets: `REGISTRY_USERNAME`, `REGISTRY_PASSWORD`, `KUBE_TOKEN` (contents
write on dedo1911/kube).

The `force` input of a run by hand builds and deploys main even when no
system changed band, under the same check on the build inputs.

## Layout

```
cmd/eve-kills-server   main: flags, the loops, the two HTTP servers
internal/r2z2          R2Z2 client: shared rate limiter, Urgent priority, 403/429 hold
internal/ingest        live feed, backfill, history import, value pass and item prices, stats backfill
internal/store         Pebble keys, day, participant, search and value indexes, statistics, versions
internal/stats         statistics records, the activity heatmap keys and the summing merge operator
internal/intel         Pilot Intel: per character counters of the last 92 days, security bands
internal/killmail      killmail parsing and the stored record format
internal/zkbvalue      zKillboard's value, points and flag code, ported from PHP
internal/zkbprices     zKillboard's daily price histories
internal/names         names from ESI and ship names from eve-sde-server, cached
internal/server        the API, the zKillboard, R2Z2 and eve-kill shapes, metrics
internal/wk            the wanderer-kills API: SSE and Phoenix Channels
scripts/dashboard.py   the Grafana dashboard (uid eve-kills-server)
scripts/bands.py       internal/intel/bands.go from the SDE (task bands)
```

## Invariants

- **R2Z2's limits are not ours to test.** All requests, from every loop, go
  through the one limiter in `internal/r2z2`; a new kind of request must
  too. `R2Z2_RATE` refuses more than 10 and `R2Z2_IDLE_WAIT` less than 6s
  for a reason (README, "How the data gets in"). `sequence.json` is read
  once per start and never while running: zKillboard wants it read only at
  startup, and the IP was banned while we read it after every 404. Holes at
  the head are found by looking past the missing file (`HoleWait`), not by
  the pointer. The live feed marks its requests `Urgent` so the backfill
  and the history import yield to it; keep that order.
- **Other budgets are shared too.** ESI's error budget is shared with
  vip-portal-be: `internal/names` stops at 50 errors left
  (`ErrorFloor`). zKillboard's price API runs at `ZKB_RATE`, one a second,
  at most 5.
- **The cursor moves with the data.** The next sequence, a day's import
  state, the walk positions of the backfills are written in the same Pebble
  batch as the killmails they cover, and every write is synced. A new
  writer follows the same rule, or a crash leaves the two disagreeing.
- **The merge operator keeps its name.** The statistics are summed by a
  merger named `pebble.concatenate` (`internal/stats`), because Pebble
  records the merger's name in the database and refuses to open it with
  another. Renaming it locks both replicas out of their data.
- **A version bump is hours of work in production.** `indexVersion`,
  `searchIndexVersion`, `valuesVersion`, `statsVersion`, `monthlyVersion` and `pricesVersion` (`internal/store`)
  and `formatVersion` (`internal/zkbprices`) start their rebuild or walk
  over on the next start: about an hour for the index, many hours for the
  value pass and the statistics on 96 million killmails. Bump one only when the stored data
  is really wrong, and say so in the commit. `intelVersion` and `activityVersion` are the
  cheap ones: their backfills read only the 92 days kept, a few minutes.
  `valueIndexVersion` walks every killmail too, about an hour, but newest day first: the
  last 90 days are back in the index within minutes and searches scan until then.
- **The value index follows the record.** Unlike the other indexes, its keys
  hold the value, so every write that replaces a record with another value
  (`putFeed`, `PutComputed`) must delete the old keys and set the new ones in
  the same batch (`valueReplace`). A new record writer must too.
- **Keys are documented.** Every key prefix is listed in README's Storage
  section. A new one goes there, and must not collide with the others.
- **Live data is never overwritten by computed data.** A killmail from the
  live feed or its backfill keeps zKillboard's `zkb`; only archived ones get
  computed values, marked `"computed": true`.
- **Borrowed shapes are contracts.** `/api/killID/{id}/` answers like
  zKillboard, `/ephemeral/*` like R2Z2, `/stats/alltime` like eve-kill, and
  port 4004 like wanderer-kills 1.6.2 for zkillbot, capsuleers-killfeed,
  Wanderer and wanderer-notifier. `TestShapeMatchesWandererKills` checks the
  last one against a killmail it really sent (`internal/wk/testdata`).
  Change one of those shapes only to follow the original.
- **zKillboard's code is ported, not reinvented.** `internal/zkbvalue`
  follows zKillboard at commit f90a16e8, hand-set prices included
  (`fixed.go`). When zKillboard changes, port the change and record the new
  commit in README. The security bands of Pilot Intel are zKillboard's
  location labels (`cron/3.queueProcess.php`), applied to the SDE's systems by
  `scripts/bands.py`.
- **Counters start at zero.** Every labelled counter is created with all its
  label values at startup, so `increase()` sees a jump in the first scrape.
  A series born at its first `Add` hides it.

## Tests

`task test` needs no network. R2Z2, zKillboard, ESI and the SDE server are
faked with `httptest`; the store tests open a Pebble database in a temp
directory. For changes to ingest or values, also run the server locally on
a copy of a small database rather than against an empty one, mindful of
the R2Z2 budget above.

## Metrics and dashboard

Metrics are `evekills_*` on the admin port (README lists them). The
dashboard is generated by `scripts/dashboard.py`; edit the script, run
`task dashboard`, commit the generated file in the kube repo, and check
that every query returns data in Prometheus. Loki lines arrive in CRI
format, so LogQL needs
`| pattern "<_> <_> <_> <body>" | line_format "{{.body}}" | json` before
field filters.

## Writing

README.md is kept current in the same commit as the behavior it describes,
measured numbers included. Commit messages have an imperative subject and a
body that says why, with concrete figures when there are any, and no
attribution lines.
