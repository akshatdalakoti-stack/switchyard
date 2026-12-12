"""Generates the provisioned Grafana dashboard.

Edit the panels here rather than the JSON, then regenerate:

    python infra/grafana/tools/build_dashboard.py infra/grafana/dashboards/gopaycore.json

Grafana picks up the new file within about 10 seconds.
"""
import json
import sys

DS = {"type": "prometheus", "uid": "prometheus"}
# Same validated categorical order as the React dashboard (dark surface).
GW = {"gateway_a": "#3987e5", "gateway_b": "#d55181", "gateway_c": "#9085e9"}
GO, STOP, CAUTION, MUTED = "#3fb37f", "#e5534b", "#f2b33d", "#8a99ad"


def sel(extra=""):
    """Label selector restricted to the chosen deployment(s)."""
    inner = 'deployment=~"$deployment"'
    if extra:
        inner += "," + extra
    return "{" + inner + "}"


J = sel()
panels = []
_id = [0]


def nid():
    _id[0] += 1
    return _id[0]


def row(title, y):
    panels.append({"type": "row", "title": title, "id": nid(), "collapsed": False,
                   "gridPos": {"h": 1, "w": 24, "x": 0, "y": y}, "panels": []})


def target(expr, legend="", ref="A", instant=False):
    t = {"datasource": DS, "expr": expr, "legendFormat": legend, "refId": ref}
    if instant:
        t["instant"] = True
        t["range"] = False
    return t


def color_overrides(mapping):
    return [{"matcher": {"id": "byName", "options": k},
             "properties": [{"id": "color", "value": {"mode": "fixed", "fixedColor": v}}]}
            for k, v in mapping.items()]


def stat(title, expr, x, y, unit, w=4, desc="", thresholds=None, decimals=None):
    steps = thresholds or [{"color": MUTED, "value": None}]
    # "–" rather than "No data" when there is nothing to measure (e.g. a
    # latency percentile while no payments are flowing).
    defaults = {"unit": unit, "color": {"mode": "thresholds"}, "noValue": "–",
                "thresholds": {"mode": "absolute", "steps": steps}}
    if decimals is not None:
        defaults["decimals"] = decimals
    panels.append({
        "type": "stat", "title": title, "description": desc, "id": nid(), "datasource": DS,
        "gridPos": {"h": 4, "w": w, "x": x, "y": y},
        "targets": [target(expr, instant=True)],
        "fieldConfig": {"defaults": defaults, "overrides": []},
        "options": {"reduceOptions": {"calcs": ["lastNotNull"], "fields": "", "values": False},
                    "colorMode": "value", "graphMode": "none", "textMode": "value", "justifyMode": "auto"},
    })


def ts(title, targets, x, y, unit, w=12, h=8, desc="", stack=False, overrides=None, fill=10, minv=None, maxv=None):
    custom = {"lineWidth": 2, "fillOpacity": fill, "showPoints": "never", "spanNulls": True,
              "stacking": {"mode": "normal" if stack else "none", "group": "A"}, "axisSoftMin": 0}
    defaults = {"unit": unit, "custom": custom, "color": {"mode": "palette-classic"}}
    if minv is not None:
        defaults["min"] = minv
    if maxv is not None:
        defaults["max"] = maxv
    panels.append({
        "type": "timeseries", "title": title, "description": desc, "id": nid(), "datasource": DS,
        "gridPos": {"h": h, "w": w, "x": x, "y": y}, "targets": targets,
        "fieldConfig": {"defaults": defaults, "overrides": overrides or []},
        "options": {"legend": {"displayMode": "list", "placement": "bottom", "showLegend": True},
                    "tooltip": {"mode": "multi", "sort": "desc"}},
    })


def gw():
    return color_overrides(GW)


y = 0
row("Payments", y)
y += 1
stat("Payments / min", f"sum(rate(gopaycore_payments_total{J}[5m])) * 60", 0, y, "short", decimals=1,
     desc="Payments reaching a final status, per minute (5-minute rate).")
stat("Capture rate",
     f'sum(rate(gopaycore_payments_total{sel(chr(34).join(["status=", "SUCCESS", ""]))}[15m])) / sum(rate(gopaycore_payments_total{J}[15m]))',
     4, y, "percentunit", decimals=1,
     desc="Share of final payments that were captured; declines and fraud blocks count against it.",
     thresholds=[{"color": STOP, "value": None}, {"color": CAUTION, "value": 0.6}, {"color": GO, "value": 0.75}])
stat("p95 processing",
     f"histogram_quantile(0.95, sum by (le) (rate(gopaycore_payment_processing_seconds_bucket{J}[5m])))",
     8, y, "s", decimals=2, desc="Creation to final status, 95th percentile.",
     thresholds=[{"color": GO, "value": None}, {"color": CAUTION, "value": 1}, {"color": STOP, "value": 2}])
stat("API 5xx rate",
     f'(sum(rate(gopaycore_http_requests_total{sel("code=~" + chr(34) + "5.." + chr(34))}[5m])) or vector(0)) / sum(rate(gopaycore_http_requests_total{J}[5m]))',
     12, y, "percentunit", decimals=2,
     thresholds=[{"color": GO, "value": None}, {"color": CAUTION, "value": 0.01}, {"color": STOP, "value": 0.05}])
stat("Breakers open",
     f'sum(max by (gateway) (gopaycore_gateway_breaker_state{sel("state=" + chr(34) + "OPEN" + chr(34))})) or vector(0)',
     16, y, "short", desc="Gateways whose circuit breaker is open.",
     thresholds=[{"color": GO, "value": None}, {"color": CAUTION, "value": 1}, {"color": STOP, "value": 3}])
stat("Outbox backlog", f"max(gopaycore_outbox_oldest_pending_seconds{J})", 20, y, "s", decimals=1,
     desc="Age of the oldest event not yet published to Kafka.",
     thresholds=[{"color": GO, "value": None}, {"color": CAUTION, "value": 10}, {"color": STOP, "value": 60}])
y += 4

Q = chr(34)
ts("Payments by outcome", [
    target(f"sum(rate(gopaycore_payments_total{sel('status=' + Q + 'SUCCESS' + Q)}[2m])) * 60", "Captured", "A"),
    target(f"sum(rate(gopaycore_payments_total{sel('status=' + Q + 'FAILED' + Q + ',failure_code!=' + Q + 'fraud_blocked' + Q)}[2m])) * 60",
           "Declined or failed", "B"),
    target(f"sum(rate(gopaycore_payments_total{sel('failure_code=' + Q + 'fraud_blocked' + Q)}[2m])) * 60",
           "Blocked by fraud screening", "C"),
], 0, y, "short", stack=True, fill=40, desc="Per minute.",
   overrides=color_overrides({"Captured": GO, "Declined or failed": STOP, "Blocked by fraud screening": CAUTION}))
ts("Why payments failed", [
    target(f"sum by (failure_code) (rate(gopaycore_payments_total{sel('status=' + Q + 'FAILED' + Q)}[5m])) * 60",
           "{{failure_code}}"),
], 12, y, "short", desc="Per minute, by failure code.")
y += 8
ts("Captured volume (minor units per minute)", [
    target(f"sum by (currency) (rate(gopaycore_payments_captured_amount_minor_total{J}[5m])) * 60", "{{currency}}"),
], 0, y, "short", desc="Minor units (cents; yen for JPY), so currencies are not comparable with each other.")
ts("Processing time", [
    target(f"histogram_quantile(0.5, sum by (le) (rate(gopaycore_payment_processing_seconds_bucket{J}[5m])))", "p50", "A"),
    target(f"histogram_quantile(0.95, sum by (le) (rate(gopaycore_payment_processing_seconds_bucket{J}[5m])))", "p95", "B"),
    target(f"histogram_quantile(0.99, sum by (le) (rate(gopaycore_payment_processing_seconds_bucket{J}[5m])))", "p99", "C"),
], 12, y, "s", fill=0)
y += 8

row("Gateways and routing", y)
y += 1
ts("Calls by gateway", [
    target(f"sum by (gateway) (rate(gopaycore_gateway_calls_total{J}[2m])) * 60", "{{gateway}}"),
], 0, y, "short", w=8, stack=True, fill=40, overrides=gw(), desc="Per minute: where the router sent traffic.")
ts("Technical failure rate", [
    target(f"sum by (gateway) (rate(gopaycore_gateway_calls_total{sel('outcome=~' + Q + 'error|timeout' + Q)}[5m]))"
           f" / sum by (gateway) (rate(gopaycore_gateway_calls_total{J}[5m]))", "{{gateway}}"),
], 8, y, "percentunit", w=8, fill=0, overrides=gw(), minv=0,
   desc="Errors and timeouts as a share of calls. Declines are not failures.")
ts("Gateway latency p95", [
    target(f"histogram_quantile(0.95, sum by (gateway, le) (rate(gopaycore_gateway_call_duration_seconds_bucket{sel('outcome!=' + Q + 'timeout' + Q)}[5m])))",
           "{{gateway}}"),
], 16, y, "s", w=8, fill=0, overrides=gw(), desc="Answered calls only; a timeout's duration is the router's own deadline.")
y += 8
ts("Routing score", [
    target(f"max by (gateway) (gopaycore_gateway_routing_score{J})", "{{gateway}}"),
], 0, y, "short", w=12, fill=0, overrides=gw(), minv=0, maxv=1,
   desc="Score for a 100.00 charge: 0.6 reliability + 0.15 speed + 0.25 cost. The highest healthy gateway wins.")
ts("Circuit breakers open", [
    target(f"max by (gateway) (gopaycore_gateway_breaker_state{sel('state=' + Q + 'OPEN' + Q)})", "{{gateway}}"),
], 12, y, "short", w=12, fill=30, overrides=gw(), minv=0, maxv=1, desc="1 while the gateway's breaker is open.")
y += 8

row("Fraud, idempotency and API", y)
y += 1
ts("Fraud screening decisions", [
    target(f"sum by (decision) (rate(gopaycore_fraud_screenings_total{J}[5m])) * 60", "{{decision}}"),
], 0, y, "short", w=8, stack=True, fill=40,
   overrides=color_overrides({"allowed": GO, "review": CAUTION, "blocked": STOP}), desc="Per minute.")
ts("Idempotent requests", [
    target(f"sum by (outcome) (rate(gopaycore_idempotency_requests_total{J}[5m])) * 60", "{{outcome}}"),
], 8, y, "short", w=8, fill=0, desc="Per minute. Replays are retries answered from the stored response.")
ts("API latency p95 by route", [
    target(f"topk(6, histogram_quantile(0.95, sum by (route, le) (rate(gopaycore_http_request_duration_seconds_bucket{J}[5m]))))",
           "{{route}}"),
], 16, y, "s", w=8, fill=0)
y += 8
ts("API requests by status class", [
    target(f'sum by (class) (label_replace(rate(gopaycore_http_requests_total{J}[2m]), "class", "${{1}}xx", "code", "(.).."))',
           "{{class}}"),
], 0, y, "reqps", w=12, stack=True, fill=40,
   overrides=color_overrides({"2xx": GO, "4xx": CAUTION, "5xx": STOP}))
ts("Rate-limited requests", [
    target(f"sum by (route) (rate(gopaycore_http_requests_total{sel('code=' + Q + '429' + Q)}[5m])) * 60", "{{route}}"),
], 12, y, "short", w=12, fill=0, desc="429 responses per minute: login throttling and write rate limits.")
y += 8

row("Event pipeline", y)
y += 1
ts("Outbox", [
    target(f"sum(rate(gopaycore_outbox_events_published_total{J}[2m])) * 60", "published / min", "A"),
    target(f"max(gopaycore_outbox_pending_events{J})", "pending", "B"),
], 0, y, "short", w=8, fill=0)
ts("Kafka consumer", [
    target(f"sum(rate(gopaycore_events_consumed_total{J}[2m])) * 60", "consumed / min", "A"),
    target(f"sum(increase(gopaycore_events_dead_lettered_total{J}[10m]))", "dead-lettered (10m)", "B"),
], 8, y, "short", w=8, fill=0, overrides=color_overrides({"dead-lettered (10m)": STOP}))
ts("Live dashboard streams", [
    target(f"sum(gopaycore_stream_subscribers{J})", "open streams", "A"),
    target(f"sum(increase(gopaycore_stream_dropped_events_total{J}[10m]))", "dropped (10m)", "B"),
], 16, y, "short", w=8, fill=0)
y += 8

row("Runtime", y)
y += 1
R = sel('job=' + Q + 'gopaycore-api' + Q)
ts("Goroutines", [target(f"go_goroutines{R}", "{{deployment}}")], 0, y, "short", w=8, fill=0)
ts("Heap in use", [target(f"go_memstats_heap_inuse_bytes{R}", "{{deployment}}")], 8, y, "bytes", w=8, fill=0)
ts("CPU", [target(f"rate(process_cpu_seconds_total{R}[2m])", "{{deployment}}")], 16, y, "percentunit", w=8, fill=0)

dashboard = {
    "uid": "gopaycore-overview", "title": "GoPayCore", "tags": ["gopaycore"],
    "timezone": "browser", "schemaVersion": 39, "version": 1, "editable": False,
    "refresh": "10s", "time": {"from": "now-1h", "to": "now"},
    "description": "Payments, routing, fraud and the event pipeline, from the API's /metrics.",
    "templating": {"list": [{
        "name": "deployment", "label": "API", "type": "query", "datasource": DS,
        "query": {"query": 'label_values(up{job="gopaycore-api"}, deployment)', "refId": "q"},
        "definition": 'label_values(up{job="gopaycore-api"}, deployment)',
        "includeAll": True, "multi": True, "allValue": ".*",
        "current": {"selected": True, "text": ["All"], "value": ["$__all"]}, "refresh": 2,
    }]},
    "annotations": {"list": []},
    "panels": panels,
}

with open(sys.argv[1], "w", encoding="utf-8", newline="\n") as f:
    json.dump(dashboard, f, indent=2)
    f.write("\n")
print(len(panels), "panels")
