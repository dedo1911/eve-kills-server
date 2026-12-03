#!/usr/bin/env python3
"""Writes the Grafana dashboard of eve-kills-server as the ConfigMap the kube
repo keeps in clusters/ore/monitoring/dashboards/eve-kills-server.yaml.

Usage: scripts/dashboard.py > ../kube/clusters/ore/monitoring/dashboards/eve-kills-server.yaml
(or task dashboard). Edit this file, not the generated one.
"""

import json
import sys

PROM = {"type": "prometheus", "uid": "${datasource}"}
LOKI = {"type": "loki", "uid": "loki"}
SEL = 'namespace=~"$namespace",pod=~"$pod"'
CONTAINER = 'namespace=~"$namespace",pod=~"$pod",container="eve-kills-server"'

BLUE, ORANGE, GREEN, OCHRE = "#3987e5", "#d95926", "#199e70", "#c98500"
LIGHT_BLUE, PURPLE, GREY = "#86b6ef", "#9a5fd0", "#8e8d87"
OK, WARN, BAD = "#0ca30c", "#fab219", "#d03b3b"
STATUS = {"2xx": OK, "3xx": BLUE, "4xx": WARN, "5xx": BAD}
QUANTILES = {"p50": LIGHT_BLUE, "p95": BLUE, "p99": ORANGE}

panels = []
next_id = [1]
y = [0]


def pid():
    next_id[0] += 1
    return next_id[0]


def colors(mapping):
    return [
        {
            "matcher": {"id": "byName", "options": name},
            "properties": [{"id": "color", "value": {"mode": "fixed", "fixedColor": color}}],
        }
        for name, color in mapping.items()
    ]


def target(expr, legend="__auto", ref="A", instant=False, datasource=PROM):
    t = {"datasource": datasource, "expr": expr, "legendFormat": legend, "refId": ref}
    if instant:
        t.update({"range": False, "instant": True, "format": "table"})
    else:
        t.update({"range": True, "instant": False})
    return t


def row(title):
    panels.append({
        "type": "row", "title": title, "id": pid(), "collapsed": False,
        "gridPos": {"x": 0, "y": y[0], "w": 24, "h": 1}, "panels": [],
    })
    y[0] += 1


def stat(x, w, title, desc, expr, unit, decimals=None, steps=None, legend="__auto", text="value", graph="area"):
    color_mode = "value" if steps else "none"
    panels.append({
        "type": "stat", "title": title, "id": pid(), "description": desc, "datasource": PROM,
        "gridPos": {"x": x, "y": y[0], "w": w, "h": 4},
        "targets": [target(expr, legend)],
        "fieldConfig": {
            "defaults": {
                "unit": unit, "decimals": decimals, "color": {"mode": "thresholds"},
                "thresholds": {"mode": "absolute", "steps": steps or [{"color": "text", "value": None}]},
            },
            "overrides": [],
        },
        "options": {
            "reduceOptions": {"calcs": ["lastNotNull"], "fields": "", "values": False},
            "colorMode": color_mode, "graphMode": graph, "textMode": text, "justifyMode": "auto",
            "orientation": "auto", "showPercentChange": False, "wideLayout": True,
        },
    })


def gauge(x, w, title, desc, expr, legend="{{pod}}"):
    panels.append({
        "type": "bargauge", "title": title, "id": pid(), "description": desc, "datasource": PROM,
        "gridPos": {"x": x, "y": y[0], "w": w, "h": 4},
        "targets": [target(expr, legend)],
        "fieldConfig": {
            "defaults": {
                "unit": "percentunit", "min": 0, "max": 1, "decimals": 1,
                "color": {"mode": "thresholds"},
                "thresholds": {"mode": "absolute", "steps": [
                    {"color": BAD, "value": None}, {"color": WARN, "value": 0.5}, {"color": OK, "value": 0.99}]},
            },
            "overrides": [],
        },
        "options": {
            "reduceOptions": {"calcs": ["lastNotNull"], "fields": "", "values": False},
            "orientation": "horizontal", "displayMode": "gradient", "showUnfilled": True,
            "valueMode": "color", "namePlacement": "left", "sizing": "auto",
        },
    })


def ts(x, w, title, desc, targets, unit, stack=False, overrides=None, calcs=("mean", "max"), h=8):
    over = colors(overrides or {})
    panels.append({
        "type": "timeseries", "title": title, "id": pid(), "description": desc, "datasource": PROM,
        "gridPos": {"x": x, "y": y[0], "w": w, "h": h},
        "targets": targets,
        "fieldConfig": {
            "defaults": {
                "unit": unit, "decimals": None,
                "custom": {
                    "drawStyle": "line", "lineWidth": 2, "lineInterpolation": "linear",
                    "fillOpacity": 70 if stack else 0, "gradientMode": "none", "showPoints": "never",
                    "pointSize": 8, "spanNulls": False, "axisSoftMin": 0, "axisBorderShow": False,
                    "stacking": {"mode": "normal" if stack else "none", "group": "A"},
                    "barAlignment": 0, "barWidthFactor": 0.8,
                },
                "color": {"mode": "palette-classic"}, "min": 0,
            },
            "overrides": over,
        },
        "options": {
            "legend": {"displayMode": "table", "placement": "bottom", "calcs": list(calcs), "showLegend": True},
            "tooltip": {"mode": "multi", "sort": "desc"},
        },
    })


def rate(metric, extra="", window="$__rate_interval"):
    sel = SEL + ("," + extra if extra else "")
    return f"rate({metric}{{{sel}}}[{window}])"


def m(metric, extra=""):
    sel = SEL + ("," + extra if extra else "")
    return f"{metric}{{{sel}}}"


def quantiles(metric, extra=""):
    return [
        target(f"histogram_quantile({q}, sum by (le) ({rate(metric + '_bucket', extra)}))", name, ref)
        for (q, name, ref) in ((0.5, "p50", "A"), (0.95, "p95", "B"), (0.99, "p99", "C"))
    ]


# Archive: how much of zKillboard's history is in.
row("Archive")
stat(0, 4, "Killmails stored", "Killmails in the database, most in any replica.",
     f"max({m('evekills_store_killmails')})", "short", 0, graph="none")
stat(4, 4, "zKillboard killmails", "The sum of R2Z2's history/totals.json at its last read: every killmail "
     "zKillboard has, up to yesterday.",
     f"max({m('evekills_history_zkill_killmails')})", "short", 0, graph="none")
stat(8, 4, "Archive indexed", "Killmails stored over zKillboard's total, least in any replica. Above 100% "
     "means today's live killmails are counted and totals.json has not got them yet.",
     f"min({m('evekills_store_killmails')} / on (pod) {m('evekills_history_zkill_killmails')})",
     "percentunit", 1, [{"color": BAD, "value": None}, {"color": WARN, "value": 0.5}, {"color": OK, "value": 0.99}])
stat(12, 4, "Days imported", "Days of the archive imported at least once, least in any replica, over the "
     "days in totals.json (since 2007-12-05).",
     f"min({m('evekills_history_days_imported')} / on (pod) {m('evekills_history_zkill_days')})",
     "percentunit", 1, [{"color": BAD, "value": None}, {"color": WARN, "value": 0.5}, {"color": OK, "value": 0.99}])
stat(16, 4, "Imported back to", "The oldest day imported, least far back in any replica. The import runs "
     "newest first, so this walks back to 2007-12-05 during the first import.",
     f"max({m('evekills_history_oldest_imported_day_timestamp_seconds')}) * 1000", "dateTimeAsLocalNoDateIfToday",
     graph="none")
stat(20, 4, "Days to import", "Days whose count in totals.json differs from the one last imported, most "
     "in any replica. After the first import: the day just closed and the days zKillboard got late "
     "killmails for, cleared within the hour.",
     f"max({m('evekills_history_pending_days')})", "short", 0,
     [{"color": OK, "value": None}, {"color": WARN, "value": 3}, {"color": BAD, "value": 100}])
y[0] += 4
gauge(0, 6, "Archive indexed by replica", "Killmails stored over zKillboard's total, per replica.",
      f"{m('evekills_store_killmails')} / on (pod) {m('evekills_history_zkill_killmails')}")
gauge(6, 6, "Days imported by replica", "Days imported over the days in totals.json, per replica.",
      f"{m('evekills_history_days_imported')} / on (pod) {m('evekills_history_zkill_days')}")
gauge(12, 6, "Participant index by replica", "How far the backfill of the character, corporation and "
      "alliance index has got, by killmail ID, per replica. Killmails stored since the index exists are "
      "indexed as they come; at 100% the lists and counts cover every stored killmail.",
      f"({m('evekills_index_complete')} == 1) or on (pod) clamp_max({m('evekills_index_backfill_after_killmail_id')}"
      f" / on (pod) {m('evekills_index_backfill_target_killmail_id')}, 1)")
gauge(18, 6, "Search index by replica", "How far the backfill of the system and ship type index behind "
      "/v1/killmails/search has got, by killmail ID, per replica. It starts once the participant index is "
      "done; until 100% a search answers X-Complete: false and can miss older killmails.",
      f"({m('evekills_search_index_complete')} == 1) or on (pod) clamp_max("
      f"{m('evekills_search_index_backfill_after_killmail_id')}"
      f" / on (pod) {m('evekills_search_index_backfill_target_killmail_id')}, 1)")
y[0] += 4
ts(0, 12, "Killmails stored", "Per replica, with zKillboard's total for reference.",
   [target(f"sum by (pod) ({m('evekills_store_killmails')})", "{{pod}}"),
    target(f"max({m('evekills_history_zkill_killmails')})", "zKillboard", "B")],
   "short", overrides={"zKillboard": GREY}, calcs=("lastNotNull",))
ts(12, 12, "Import rate", "Killmails stored per second, by source: the archive, the live feed and its backfill.",
   [target(f"sum by (pod) ({rate('evekills_history_killmails_total', 'result=\"new\"')})", "{{pod}} archive"),
    target(f"sum by (pod) ({rate('evekills_live_killmails_total', 'result=\"new\"')})", "{{pod}} live", "B"),
    target(f"sum by (pod) ({rate('evekills_backfill_killmails_total', 'result=\"stored\"')})", "{{pod}} backfill", "C")],
   "short")
y[0] += 8
ts(0, 12, "Index backfills", "Stored killmails walked per second by the backfills that index what was "
   "stored before an index existed: participants, then search. Zero once both are done.",
   [target(f"sum by (pod) ({rate('evekills_index_backfill_killmails_total')})", "{{pod}} participants"),
    target(f"sum by (pod) ({rate('evekills_search_index_backfill_killmails_total')})", "{{pod}} search", "B")],
   "short")
ts(12, 12, "Searches", "Requests to /v1/killmails/search by status, all replicas.",
   [target(f"sum by (code) ({rate('evekills_requests_total', 'route=\"search\"')})", "{{code}}")],
   "reqps", stack=True)
y[0] += 8
ts(0, 8, "Days imported per hour", "Days of the archive imported, by result. missing: R2Z2 had no file.",
   [target(f"sum by (result) (increase({m('evekills_history_days_total')}[1h]))", "{{result}}")],
   "short", stack=True, overrides={"imported": OK, "missing": WARN, "failed": BAD})
ts(8, 8, "Disk used", "Database size per replica: sstables, WAL and manifest. About 27 GB once the "
   "whole archive is in and compacted.",
   [target(f"sum by (pod) ({m('evekills_store_disk_bytes')})", "{{pod}}")], "bytes", calcs=("lastNotNull", "max"))
ts(16, 8, "Read amplification", "Sorted runs a lookup may read, per replica. High during the first import, "
   "until compactions catch up.",
   [target(f"sum by (pod) ({m('evekills_store_read_amplification')})", "{{pod}}")], "short",
   calcs=("lastNotNull", "max"))
y[0] += 8

# Values of archived killmails: computed from zKillboard's price history.
row("Archive values")
gauge(0, 8, "Value pass by replica", "How far the pass that computes zKillboard's values for archived "
      "killmails has walked, by killmail ID, per replica. At 100% every archived killmail has values; "
      "later ones are computed two days after their kill.",
      f"({m('evekills_values_complete')} == 1) or on (pod) clamp_max({m('evekills_values_walk_after_killmail_id')}"
      f" / on (pod) {m('evekills_values_walk_target_killmail_id')}, 1)")
stat(8, 4, "Price histories", "Types whose zKillboard price history is stored, most in any replica. Each "
     "is one request to zkillboard.com/api/prices/, made once.",
     f"max({m('evekills_prices_types')})", "short", 0, graph="none")
stat(12, 4, "Price API held", "1 while zKillboard has asked us to wait (429) or blocked us (403), any replica.",
     f"max({m('evekills_prices_blocked')}) or vector(0)", "short", 0,
     [{"color": OK, "value": None}, {"color": BAD, "value": 1}], graph="none")
ts(16, 8, "Values computed", "Archived killmails rewritten with values per second, and price requests to "
   "zKillboard by status code.",
   [target(f"sum by (pod) ({rate('evekills_values_killmails_total', 'result=\"computed\"')})", "{{pod}} killmails"),
    target(f"sum by (code) ({rate('evekills_prices_requests_total')})", "prices {{code}}", "B")],
   "short", h=4)
y[0] += 4
gauge(0, 8, "Statistics by replica", "How far the backfill of the statistics per character, corporation "
      "and alliance has got, by killmail ID, per replica. It starts once the value pass is done; killmails "
      "stored meanwhile are counted as they come.",
      f"({m('evekills_stats_complete')} == 1) or on (pod) clamp_max({m('evekills_stats_backfill_after_killmail_id')}"
      f" / on (pod) {m('evekills_stats_backfill_target_killmail_id')}, 1)")
gauge(8, 8, "Item prices walk by replica", "How far the walk that prices the item lines of the killmails "
      "stored before the prices existed has got, by killmail ID, per replica. Later killmails are priced as "
      "they come: archived ones with their values, live ones seconds after they arrive.",
      f"({m('evekills_killmail_prices_complete')} == 1) or on (pod) clamp_max("
      f"{m('evekills_killmail_prices_walk_after_killmail_id')}"
      f" / on (pod) {m('evekills_killmail_prices_walk_target_killmail_id')}, 1)")
stat(16, 4, "Prices pending", "Live killmails waiting for the prices of their item lines, most in any "
     "replica. A few at most while zKillboard answers; it grows while the price API is held.",
     f"max({m('evekills_killmail_prices_pending')})", "short", 0,
     [{"color": OK, "value": None}, {"color": WARN, "value": 100}, {"color": BAD, "value": 1000}])
stat(20, 4, "Prices given up", "Killmails given up in the time range, after five failed attempts at a "
     "type's price history over about an hour and a half, or unreadable. Failed attempts that are tried "
     "again count as missing on the graph below.",
     f"sum(increase({m('evekills_killmail_prices_total', 'result=\"failed\"')}[$__range])) or vector(0)",
     "short", 0, [{"color": OK, "value": None}, {"color": WARN, "value": 1}], graph="none")
y[0] += 4
ts(0, 12, "Item prices written", "Killmails whose item line prices were stored per second, by source: value "
   "(with an archived killmail's values), live (from the live feed or its backfill) and walk (stored before "
   "the prices existed); kept is a killmail that had them already, missing a failed attempt tried again, "
   "failed a killmail given up.",
   [target(f"sum by (source, result) ({rate('evekills_killmail_prices_total')})",
           "{{source}} {{result}}")], "short", stack=True)
ts(12, 12, "Prices pending by replica", "Live killmails waiting for their prices, per replica.",
   [target(f"sum by (pod) ({m('evekills_killmail_prices_pending')})", "{{pod}}")], "short",
   calcs=("lastNotNull", "max"))
y[0] += 8

# Live feed
row("Live feed")
stat(0, 4, "Lag", "Seconds since the upload time of the newest killmail read from the feed, worst replica. "
     "Low as long as zKillboard publishes: a quiet minute raises it without anything being wrong.",
     f"time() - min({m('evekills_live_last_upload_timestamp_seconds')})", "s", 0,
     [{"color": OK, "value": None}, {"color": WARN, "value": 300}, {"color": BAD, "value": 1800}])
stat(4, 4, "R2Z2 404s/min", "404s from R2Z2 a minute, every replica: R2Z2 bans the IP for an hour over "
     "excessive 404s. At the head each replica asks again every R2Z2_IDLE_WAIT (30 s in production, so about "
     "4 a minute for two) and looks past a sequence missing for a minute at most once a minute.",
     f"sum({rate('evekills_r2z2_requests_total', 'code=\"404\"')}) * 60", "short", 1,
     [{"color": OK, "value": None}, {"color": WARN, "value": 6}, {"color": BAD, "value": 10}])
stat(8, 4, "R2Z2 requests/s", "All requests to R2Z2 from every replica. We count on 10 per IP (zKillboard "
     "says 15), shared with everything that goes out from the same IP.",
     f"sum({rate('evekills_r2z2_requests_total')})", "reqps", 2,
     [{"color": OK, "value": None}, {"color": WARN, "value": 6}, {"color": BAD, "value": 8}])
stat(12, 4, "R2Z2 held", "Replicas holding every R2Z2 request after a 403 or 429.",
     f"sum({m('evekills_r2z2_blocked')}) or vector(0)", "short", 0,
     [{"color": OK, "value": None}, {"color": BAD, "value": 1}], graph="none")
stat(16, 4, "Skipped sequences", "Feed sequences moved past without a killmail in the time range: holes, "
     "expired files, invalid ones. Expired ones come back from the archive without zKillboard's values.",
     f"sum(increase({m('evekills_live_skipped_sequences_total')}[$__range])) or vector(0)", "short", 0,
     [{"color": OK, "value": None}, {"color": WARN, "value": 1}], graph="none")
stat(20, 4, "Ready replicas", "Replicas in the Service. A replica is ready once its history import has "
     "finished a pass (unless READY_AFTER_HISTORY is off).",
     'sum(kube_pod_status_ready{namespace=~"$namespace",pod=~"eve-kills-server-.*",condition="true"}) or vector(0)',
     "short", 0, [{"color": BAD, "value": None}, {"color": WARN, "value": 1}, {"color": OK, "value": 2}], graph="none")
y[0] += 4
ts(0, 12, "Feed killmails", "Killmails read from the feed per second: new, or updated (sent again by zKillboard).",
   [target(f"sum by (pod, result) ({rate('evekills_live_killmails_total')})", "{{pod}} {{result}}")], "short")
ts(12, 12, "Lag by replica", "Seconds since the upload time of the newest killmail read.",
   [target(f"time() - {m('evekills_live_last_upload_timestamp_seconds')}", "{{pod}}")], "s",
   calcs=("lastNotNull", "max"))
y[0] += 8
ts(0, 12, "R2Z2 requests by kind", "Requests per second from every replica, by kind, with the limit we count on.",
   [target(f"sum by (kind) ({rate('evekills_r2z2_requests_total')})", "{{kind}}"),
    target("vector(10)", "limit per IP", "B")], "reqps", stack=False, overrides={"limit per IP": BAD})
ts(12, 12, "R2Z2 answers", "By status code. 404 on ephemeral is the head of the feed; 403 or 429 hold "
   "every request; 0 is a transport error.",
   [target(f"sum by (code) ({rate('evekills_r2z2_requests_total')})", "{{code}}")], "reqps", stack=True)
y[0] += 8
ts(0, 12, "Backfill", "Next sequence of the backfill of the week R2Z2 had published when the database was "
   "created; it stops at the first live sequence.",
   [target(f"sum by (pod) ({m('evekills_backfill_next_sequence')})", "{{pod}}"),
    target(f"sum by (pod) ({m('evekills_live_next_sequence')})", "{{pod}} live", "B")], "short",
   calcs=("lastNotNull",))
ts(12, 12, "R2Z2 latency p95", "Time of a request, body included, by kind. raw is a whole day of the archive.",
   [target(f"histogram_quantile(0.95, sum by (le, kind) ({rate('evekills_r2z2_request_duration_seconds_bucket')}))",
           "{{kind}}")], "s")
y[0] += 8

# API
row("API")
ts(0, 12, "Requests by route", "The zKillboard-format API on port 8080.",
   [target(f"sum by (route) ({rate('evekills_requests_total')})", "{{route}}")], "reqps", stack=True)
ts(12, 12, "Responses by status", "404 is an unknown killmail.",
   [target(f'sum by (class) (label_replace({rate("evekills_requests_total")}, "class", "${{1}}xx", "code", "([0-9])[0-9][0-9]"))',
           "{{class}}")], "reqps", stack=True, overrides=STATUS)
y[0] += 8
ts(0, 8, "Latency", "Time to answer, all routes except the feed's long polls.",
   quantiles("evekills_request_duration_seconds", 'route!="feed"'), "s", overrides=QUANTILES)
ts(8, 8, "Requests by client", "The product name at the start of the User-Agent.",
   [target(f"sum by (client) ({rate('evekills_client_requests_total')})", "{{client}}")], "reqps", stack=True)
ts(16, 8, "Killmails served", "Killmails sent by the API, the compatible one included.",
   [target(f"sum by (pod) ({rate('evekills_killmails_served_total')})", "{{pod}} api"),
    target(f"sum by (kind) ({rate('evekills_compat_killmails_sent_total')})", "compat {{kind}}", "B")], "short",
   stack=True)
y[0] += 8

# Pilot Intel: per character counters of the last 92 days.
row("Pilot Intel")
INTEL = 'route="characters_intel"'
gauge(0, 8, "Intel backfill by replica", "How far the backfill of the Pilot Intel keys has got over the "
      "killmails of the 92 days kept, per replica. A few minutes on the first start or after a version bump; "
      "killmails stored meanwhile are counted as they come.",
      f"({m('evekills_intel_complete')} == 1) or on (pod) clamp_max({m('evekills_intel_backfill_killmails_total')}"
      f" / on (pod) {m('evekills_intel_backfill_target_killmails')}, 1)")
stat(8, 4, "Intel requests/s", "Requests to /v1/characters/intel, every replica. One request asks for up to "
     "250 characters.", f"sum({rate('evekills_requests_total', INTEL)}) or vector(0)", "reqps", 2)
stat(12, 4, "Intel errors", "Answers of /v1/characters/intel with a 5xx in the time range.",
     f"sum(increase({m('evekills_requests_total', INTEL + ',code=~\"5..\"')}[$__range])) or vector(0)", "short", 0,
     [{"color": OK, "value": None}, {"color": BAD, "value": 1}], graph="none")
stat(16, 4, "Last expiry", "Time since the last pass that drops the day falling out of the 92 kept, oldest "
     "replica. It runs at the first hourly check after midnight UTC.",
     f"time() - min({m('evekills_intel_expiry_timestamp_seconds')} > 0)", "s", 0,
     [{"color": OK, "value": None}, {"color": WARN, "value": 26 * 3600}, {"color": BAD, "value": 50 * 3600}],
     graph="none")
stat(20, 4, "Keys expired", "Pilot Intel keys dropped in the time range: a day of counters, ships and targets, "
     "and the last use and loss of ships not seen for 92 days.",
     f"sum(increase({m('evekills_intel_expired_keys_total')}[$__range])) or vector(0)", "short", 0, graph="none")
y[0] += 4
ts(0, 12, "Intel latency", "Time to answer /v1/characters/intel, whatever the number of characters asked.",
   quantiles("evekills_request_duration_seconds", INTEL), "s", overrides=QUANTILES)
ts(12, 12, "Killmails counted", "Killmails counted for Pilot Intel per second: as they are stored, and by the "
   "backfill.",
   [target(f"sum by (pod) ({rate('evekills_intel_stored_killmails_total')})", "{{pod}} stored"),
    target(f"sum by (pod) ({rate('evekills_intel_backfill_killmails_total')})", "{{pod}} backfill", "B")],
   "short", stack=True)
y[0] += 8

# Entity history: /stats/history, the monthly statistics.
row("Entity history")
HIST = 'route=~".+_history"'
gauge(0, 8, "Monthly backfill by replica", "How far the backfill of the monthly statistics (/stats/history) "
      "has got, by killmail ID, per replica. It starts once the value pass is done and walks the whole archive: "
      "about an hour on a desktop, more in the cluster. Killmails stored meanwhile are counted as they come.",
      f"({m('evekills_monthly_complete')} == 1) or on (pod) clamp_max({m('evekills_monthly_backfill_after_killmail_id')}"
      f" / on (pod) {m('evekills_monthly_backfill_target_killmail_id')}, 1)")
stat(8, 4, "History requests/s", "Requests to /stats/history of characters, corporations and alliances, every "
     "replica.", f"sum({rate('evekills_requests_total', HIST)}) or vector(0)", "reqps", 2)
stat(12, 4, "History errors", "Answers of /stats/history with a 5xx in the time range.",
     f"sum(increase({m('evekills_requests_total', HIST + ',code=~\"5..\"')}[$__range])) or vector(0)", "short", 0,
     [{"color": OK, "value": None}, {"color": BAD, "value": 1}], graph="none")
ts(16, 8, "History latency", "Time to answer /stats/history.",
   quantiles("evekills_request_duration_seconds", HIST), "s", overrides=QUANTILES, h=4)
y[0] += 4

# Search: /v1/killmails/search, newest first or by value.
row("Search")
VAL = 'sort="value"'
stat(0, 4, "Searches by value/s", "Searches with sort=value answered per second, every replica. A page reads "
     "the head of every day of its window from the value index, or walks the whole window when it scans.",
     f"sum({rate('evekills_search_duration_seconds_count', VAL)}) or vector(0)", "reqps", 2)
stat(4, 4, "Truncated by value", "Share of the searches by value in the time range that stopped at their cap "
     "(1,000,000 index entries and records) and ranked only the newest part of the window (X-Truncated).",
     f"(sum(increase({m('evekills_search_truncated_total')}[$__range]))"
     f" / sum(increase({m('evekills_search_duration_seconds_count', VAL)}[$__range]))) or vector(0)",
     "percentunit", 1,
     [{"color": OK, "value": None}, {"color": WARN, "value": 0.1}, {"color": BAD, "value": 0.5}], graph="none")
ts(8, 16, "Search latency by order", "Time to answer a search that got past the checks: newest first reads "
   "at most 50,000 entries a page, by value about limit + days entries from the value index, or the whole "
   "window up to its cap when it scans.",
   [target(f"histogram_quantile({q}, sum by (le, sort) ({rate('evekills_search_duration_seconds_bucket')}))",
           f"{{{{sort}}}} {name}", ref)
    for (q, name, ref) in ((0.5, "p50", "A"), (0.95, "p95", "B"), (0.99, "p99", "C"))],
   "s", h=8)
y[0] += 4
stat(0, 4, "Truncated searches", "Searches by value that stopped at their cap in the time range.",
     f"sum(increase({m('evekills_search_truncated_total')}[$__range])) or vector(0)", "short", 0, graph="none")
stat(4, 4, "Scan fallbacks by value", "Share of the searches by value in the time range that should have "
     "been read from the value index and were scanned instead: backfill (the index does not cover the window "
     "yet) or budget (the index read more than 100,000 entries and records). The scans of small sets are not "
     "counted: they are the faster way.",
     f"(sum(increase({m('evekills_search_value_path_total', 'path=~\"backfill|budget\"')}[$__range]))"
     f" / sum(increase({m('evekills_search_value_path_total')}[$__range]))) or vector(0)",
     "percentunit", 1,
     [{"color": OK, "value": None}, {"color": WARN, "value": 0.05}, {"color": BAD, "value": 0.25}], graph="none")
y[0] += 4
gauge(0, 8, "Value index backfill by replica", "How far the backfill of the value index has got, newest day "
      "first, in killmails walked since the start over those it had left, per replica. Killmails stored since "
      "the index exists are indexed as they come; a window that starts after the day walked is read from the "
      "index already.",
      f"({m('evekills_value_index_complete')} == 1) or on (pod) clamp_max("
      f"{m('evekills_value_index_backfill_killmails_total')}"
      f" / on (pod) {m('evekills_value_index_backfill_target_killmails')}, 1)")
ts(8, 16, "Searches by value by path", "Searches by value answered per second, every replica, by how: index "
   "(the value index), scan (every set small: an entity read from its own index), backfill and budget (scans "
   "that fell back).",
   [target(f"sum by (path) ({rate('evekills_search_value_path_total')})", "{{path}}")],
   "reqps", stack=True, overrides={"index": OK, "scan": BLUE, "backfill": WARN, "budget": BAD})
y[0] += 4
stat(0, 8, "Value index walked back to", "The day the value index backfill has reached, least far back in "
     "any replica; empty once it is done or before it starts.",
     f"max({m('evekills_value_index_backfill_day_timestamp_seconds')} > 0"
     f" unless on (pod) {m('evekills_value_index_complete')} == 1) * 1000",
     "dateTimeAsLocalNoDateIfToday", graph="none")
y[0] += 4
ts(0, 12, "Search reads", "Index entries and records one search read, p95 by order; the cap of a search by "
   "value that scans is 1,000,000.",
   [target(f"histogram_quantile(0.95, sum by (le, sort) ({rate('evekills_search_examined_bucket')}))",
           "{{sort}} p95")], "short")
ts(12, 12, "Searches by order", "Searches answered per second by order, every replica.",
   [target(f"sum by (sort) ({rate('evekills_search_duration_seconds_count')})", "{{sort}}")],
   "reqps", stack=True, overrides={"newest": BLUE, "value": ORANGE})
y[0] += 8

# Activity heatmap: /v1/*/activity.
row("Activity heatmap")
ACT = 'route=~".+_activity"'
gauge(0, 8, "Activity backfill by replica", "How far the backfill of the activity heatmap has got over the "
      "killmails of the 92 days kept, per replica. It walks them in day order and does not wait for the value pass: a few "
      "minutes. Killmails stored meanwhile are counted as they come.",
      f"({m('evekills_activity_complete')} == 1) or on (pod) clamp_max({m('evekills_activity_backfill_killmails_total')}"
      f" / on (pod) {m('evekills_activity_backfill_target_killmails')}, 1)")
stat(8, 4, "Activity requests/s", "Requests to /v1/*/activity, every replica.",
     f"sum({rate('evekills_requests_total', ACT)}) or vector(0)", "reqps", 2)
stat(12, 4, "Activity errors", "Answers of /v1/*/activity with a 5xx in the time range.",
     f"sum(increase({m('evekills_requests_total', ACT + ',code=~\"5..\"')}[$__range])) or vector(0)", "short", 0,
     [{"color": OK, "value": None}, {"color": BAD, "value": 1}], graph="none")
ts(16, 8, "Activity latency", "Time to answer /v1/*/activity; a region sums about 120 systems.",
   quantiles("evekills_request_duration_seconds", ACT), "s", overrides=QUANTILES, h=4)
y[0] += 4
ts(0, 12, "Activity keys dropped", "Keys dropped by the daily expiry of the days that fell out of the 92 kept.",
   [target(f"sum(increase({m('evekills_activity_expired_keys_total')}[1d]))", "keys a day")], "short", h=6)
ts(12, 12, "Killmails counted", "Killmails counted for the activity heatmap per second: as they are stored, "
   "and by the backfill.",
   [target(f"sum({rate('evekills_activity_stored_killmails_total')})", "stored", "A"),
    target(f"sum({rate('evekills_activity_backfill_killmails_total')})", "backfill", "B")], "short", stack=True, h=6)
y[0] += 6

# wanderer-kills compatibility
row("wanderer-kills compatibility")
stat(0, 6, "WebSocket clients", "Phoenix sockets: Wanderer (v2) and wanderer-notifier (v1).",
     f"sum({m('evekills_compat_connections', 'kind=~\"v1|v2\"')}) or vector(0)", "short", 0, graph="none")
stat(6, 6, "SSE clients", "Streams: zkillbot and capsuleers-killfeed.",
     f"sum({m('evekills_compat_connections', 'kind=\"sse\"')}) or vector(0)", "short", 0, graph="none")
stat(12, 6, "Dropped subscribers", "Clients closed in the time range for falling 1000 killmails behind.",
     f"sum(increase({m('evekills_compat_dropped_subscribers_total')}[$__range])) or vector(0)", "short", 0,
     [{"color": OK, "value": None}, {"color": WARN, "value": 1}], graph="none")
stat(18, 6, "ESI error budget holds", "Name lookups not made in the time range because ESI's error budget "
     "(shared with vip-portal-be) was at the floor.",
     f"sum(increase({m('evekills_names_esi_budget_holds_total')}[$__range])) or vector(0)", "short", 0,
     [{"color": OK, "value": None}, {"color": WARN, "value": 1}], graph="none")
y[0] += 4
ts(0, 8, "Connections", "Open connections by kind and replica.",
   [target(f"sum by (pod, kind) ({m('evekills_compat_connections')})", "{{pod}} {{kind}}")], "short",
   calcs=("lastNotNull", "max"))
ts(8, 8, "Killmails sent", "Per second, by kind: sse, websocket (live) and preload.",
   [target(f"sum by (kind) ({rate('evekills_compat_killmails_sent_total')})", "{{kind}}")], "short", stack=True)
ts(16, 8, "Phoenix messages", "Messages from WebSocket clients, by event.",
   [target(f"sum by (event) ({rate('evekills_compat_frames_total')})", "{{event}}")], "short", stack=True)
y[0] += 8
ts(0, 8, "Name lookups", "Character, corporation and alliance IDs: cached, asked of ESI, refused, failed.",
   [target(f"sum by (result) ({rate('evekills_names_lookups_total')})", "{{result}}")], "short", stack=True)
ts(8, 8, "ESI requests", "Requests for names and tickers, by status code.",
   [target(f"sum by (code) ({rate('evekills_names_esi_requests_total')})", "{{code}}")], "reqps", stack=True)
ts(16, 8, "Killmail lookups", "GET /api/v1/killmail/{id}: capsuleers-killfeed's gap recovery.",
   [target(f"sum by (result) ({rate('evekills_compat_killmail_lookups_total')})", "{{result}}")], "short",
   stack=True, overrides={"found": OK, "not_found": WARN})
y[0] += 8

# Logs
row("Logs")
panels.append({
    "type": "logs", "title": "Warnings and errors", "id": pid(), "datasource": LOKI,
    "description": "WARN and ERROR lines of the server.",
    "gridPos": {"x": 0, "y": y[0], "w": 24, "h": 10},
    "targets": [{
        "datasource": LOKI, "refId": "A", "queryType": "range",
        "expr": '{namespace=~"$namespace", container="eve-kills-server"} | pattern "<_> <_> <_> <body>" '
                '| line_format "{{.body}}" | json | level=~"WARN|ERROR"',
    }],
    "options": {"showTime": True, "wrapLogMessage": True, "sortOrder": "Descending", "enableLogDetails": True,
                "dedupStrategy": "none", "prettifyLogMessage": False, "showCommonLabels": False, "showLabels": False},
})
y[0] += 10

# Resources
row("Resources")
ts(0, 8, "Memory working set", "What the kubelet compares with the limit, per replica.",
   [target(f"sum by (pod) (container_memory_working_set_bytes{{{CONTAINER}}})", "{{pod}}"),
    target(f'max(kube_pod_container_resource_limits{{{CONTAINER},resource="memory"}})', "limit", "B")],
   "bytes", overrides={"limit": BAD}, calcs=("lastNotNull", "max"))
ts(8, 8, "Go heap in use", "Block cache, memtables and the import's batches.",
   [target(f'sum by (pod) (go_memstats_heap_inuse_bytes{{{SEL},job=~".+/eve-kills-server"}})', "{{pod}}")],
   "bytes", calcs=("lastNotNull", "max"))
ts(16, 8, "CPU", "CPU used per replica, against the limit.",
   [target(f"sum by (pod) (rate(container_cpu_usage_seconds_total{{{CONTAINER}}}[$__rate_interval]))", "{{pod}}"),
    target(f'max(kube_pod_container_resource_limits{{{CONTAINER},resource="cpu"}})', "limit", "B")],
   "short", overrides={"limit": BAD})
y[0] += 8

dashboard = {
    "uid": "eve-kills-server",
    "title": "EVE Kills Server",
    "description": "EVE Online killmails mirrored from zKillboard's R2Z2 (github.com/dedo1911/eve-kills-server)",
    "tags": ["eve", "dedo1911"],
    "timezone": "browser",
    "editable": True,
    "graphTooltip": 1,
    "refresh": "30s",
    "schemaVersion": 41,
    "time": {"from": "now-6h", "to": "now"},
    "links": [{"title": "Repository", "type": "link", "url": "https://github.com/dedo1911/eve-kills-server",
               "targetBlank": True}],
    "annotations": {"list": [
        {"builtIn": 1, "datasource": {"type": "grafana", "uid": "-- Grafana --"}, "enable": True, "hide": True,
         "iconColor": "rgba(0, 211, 255, 1)", "name": "Annotations & Alerts", "type": "dashboard"},
        {"datasource": PROM, "enable": True, "iconColor": GREY, "name": "Rollouts",
         "expr": 'changes(kube_statefulset_status_observed_generation{namespace=~"$namespace",statefulset="eve-kills-server"}[2m]) > 0',
         "step": "1m", "titleFormat": "Rollout", "textFormat": "eve-kills-server rolled out"},
    ]},
    "templating": {"list": [
        {"name": "datasource", "label": "Prometheus", "type": "datasource", "query": "prometheus",
         "current": {"text": "Prometheus", "value": "prometheus"}, "hide": 0, "refresh": 1, "regex": ""},
        {"name": "namespace", "label": "Namespace", "type": "query", "datasource": PROM,
         "definition": "label_values(evekills_store_killmails, namespace)",
         "query": {"query": "label_values(evekills_store_killmails, namespace)", "refId": "namespace"},
         "current": {"text": "dedo1911", "value": "dedo1911"}, "refresh": 1, "sort": 1, "hide": 0},
        {"name": "pod", "label": "Pod", "type": "query", "datasource": PROM,
         "definition": 'label_values(evekills_store_killmails{namespace=~"$namespace"}, pod)',
         "query": {"query": 'label_values(evekills_store_killmails{namespace=~"$namespace"}, pod)', "refId": "pod"},
         "current": {"text": "All", "value": "$__all"}, "multi": True, "includeAll": True, "allValue": ".*",
         "refresh": 2, "sort": 1, "hide": 0},
    ]},
    "panels": panels,
}

body = json.dumps(dashboard, indent=2, ensure_ascii=False)
out = sys.stdout
out.write("# Dashboard Grafana di eve-kills-server, generata da scripts/dashboard.py del repo\n")
out.write("# dedo1911/eve-kills-server (uid eve-kills-server): modificare lo script, non questo file.\n")
out.write("# Metriche dal PodMonitor in dedo1911 (porta admin 9090), log da Loki.\n")
out.write("apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: grafana-dashboard-eve-kills-server\n"
          "  namespace: monitoring\n  labels:\n    grafana_dashboard: \"1\"\ndata:\n  eve-kills-server.json: |\n")
for line in body.splitlines():
    out.write("    " + line + "\n")
