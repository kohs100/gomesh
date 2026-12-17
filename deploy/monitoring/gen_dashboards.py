#!/usr/bin/env python3
"""Generate the gomesh Grafana dashboards for file provisioning.

Metric semantics: docs/metrics.md. Alert rules: prometheus-rules.yml (same directory).

    python3 gen_dashboards.py [-o OUT_DIR] [--nodes a,b,c] [--default-node a]

  -o              output directory (default /etc/grafana/dashboards/gomesh), see grafana/dashboards.yaml
  --nodes         column order of the connection and reservation matrices (registry aliases).
                  Nodes not listed still appear.
  --default-node  node preselected in the Host dashboard

The dashboards expect a Prometheus data source with uid "prometheus" (grafana/datasource.yaml) that scrapes
gomesh-dash /metrics with job="gomesh". Grafana re-reads changed files on its own; provisioned dashboards
cannot be saved from the UI, so change this script and run it again.

Layout target: readable at 1280px and 1440px wide with Grafana's sidebar docked. Stats with a description
icon need >= 6 grid columns; a bottom table legend needs a panel height of ~17 to list 8 series.
"""
import argparse
import json
import os

DS = {"type": "prometheus", "uid": "prometheus"}

# Interfaces hidden by default: docker bridges carry container-local traffic.
NIC_EXCLUDE = "br-.*|docker.*"
NODES = []            # matrix column order, set from --nodes
DEFAULT_NODE = None   # Host dashboard preselection, set from --default-node
FS_USED = ("gomesh_host_filesystem_used_bytes"
           " / (gomesh_host_filesystem_used_bytes + gomesh_host_filesystem_avail_bytes)")


def cpu(sel=""):
    """Busy share of all CPUs. Nodes whose CPU counters are all 0 (pre-928a8dd builds) are dropped, not NaN."""
    busy_sel = '{mode="busy"' + ("," + sel if sel else "") + "}"
    all_sel = "{" + sel + "}" if sel else ""
    total = f"sum by (node) (rate(gomesh_host_cpu_seconds_total{all_sel}[$__rate_interval]))"
    return (f"sum by (node) (rate(gomesh_host_cpu_seconds_total{busy_sel}[$__rate_interval]))"
            f" / ({total} > 0)")


def mem(sel=""):
    s = "{" + sel + "}" if sel else ""
    return f"1 - gomesh_host_memory_available_bytes{s} / gomesh_host_memory_total_bytes{s}"


# ---------------------------------------------------------------- builders

class Layout:
    """Places panels on the 24-column grid left to right, wrapping rows."""

    def __init__(self):
        self.panels, self.x, self.y, self.rowh, self.next_id = [], 0, 0, 0, 1

    def row(self, title):
        self.newline()
        self.panels.append({"type": "row", "title": title, "collapsed": False, "id": self._id(),
                            "gridPos": {"x": 0, "y": self.y, "w": 24, "h": 1}, "panels": []})
        self.y += 1

    def newline(self):
        if self.x:
            self.y += self.rowh
        self.x, self.rowh = 0, 0

    def add(self, panel, w, h):
        if self.x + w > 24:
            self.newline()
        panel["id"] = self._id()
        panel["gridPos"] = {"x": self.x, "y": self.y, "w": w, "h": h}
        self.panels.append(panel)
        self.x += w
        self.rowh = max(self.rowh, h)

    def _id(self):
        self.next_id += 1
        return self.next_id - 1


def target(expr, legend="", ref="A", instant=False, fmt="time_series"):
    return {"datasource": DS, "expr": expr, "refId": ref, "legendFormat": legend or "__auto",
            "range": not instant, "instant": instant, "format": fmt}


def thresholds(*steps, base="green"):
    s = [{"color": base, "value": None}]
    s += [{"color": c, "value": v} for v, c in steps]
    return {"mode": "absolute", "steps": s}


def stat(title, expr, unit="none", th=None, mappings=None, desc="", color_mode="background",
         legend="", text_mode="auto", decimals=None, graph=False):
    d = {"unit": unit, "thresholds": th or thresholds(), "mappings": mappings or [],
         "color": {"mode": "thresholds"}}
    if decimals is not None:
        d["decimals"] = decimals
    return {"type": "stat", "title": title, "description": desc, "datasource": DS,
            "targets": [target(expr, legend, instant=not graph)],
            "fieldConfig": {"defaults": d, "overrides": []},
            "options": {"reduceOptions": {"calcs": ["lastNotNull"], "fields": "", "values": False},
                        "colorMode": color_mode, "graphMode": "area" if graph else "none",
                        "textMode": text_mode, "justifyMode": "center", "orientation": "auto",
                        "showPercentChange": False, "wideLayout": True}}


def ts(title, targets, unit="none", desc="", stack=False, minv=None, maxv=None, th=None,
       calcs=("lastNotNull", "max"), draw="line", fill=10, overrides=None, legend="table"):
    """legend: 'table' (below, with calcs), 'list' (below, names only), 'right' (table on the right,
    only for full-width panels), 'hidden'."""
    custom = {"drawStyle": draw, "lineWidth": 1, "fillOpacity": fill, "showPoints": "never",
              "spanNulls": False, "stacking": {"mode": "normal" if stack else "none", "group": "A"}}
    if minv is None:
        custom["axisSoftMin"] = 0
    if th:
        custom["thresholdsStyle"] = {"mode": "dashed"}
    d = {"unit": unit, "custom": custom, "color": {"mode": "palette-classic"}}
    if th:
        d["thresholds"] = th
    if minv is not None:
        d["min"] = minv
    if maxv is not None:
        d["max"] = maxv
    lg = {"showLegend": legend != "hidden", "displayMode": "list" if legend == "list" else "table",
          "placement": "right" if legend == "right" else "bottom",
          "calcs": [] if legend == "list" else list(calcs)}
    if lg["calcs"]:
        lg.update(sortBy="Last *" if "lastNotNull" in calcs else None, sortDesc=True)
    return {"type": "timeseries", "title": title, "description": desc, "datasource": DS,
            "targets": targets, "fieldConfig": {"defaults": d, "overrides": overrides or []},
            "options": {"legend": lg, "tooltip": {"mode": "multi", "sort": "desc"}}}


def table(title, targets, transformations, overrides=None, unit="none", desc="", sort=None,
          mappings=None):
    return {"type": "table", "title": title, "description": desc, "datasource": DS,
            "targets": targets, "transformations": transformations,
            "fieldConfig": {"defaults": {"unit": unit, "mappings": mappings or [],
                                         "custom": {"align": "auto", "cellOptions": {"type": "auto"},
                                                    "filterable": False},
                                         "thresholds": thresholds()},
                            "overrides": overrides or []},
            "options": {"showHeader": True, "cellHeight": "sm", "sortBy": sort or [],
                        "footer": {"show": False, "reducer": ["sum"], "fields": ""}}}


_OV = {"unit": "unit", "decimals": "decimals", "min": "min", "max": "max", "mappings": "mappings",
       "thresholds": "thresholds", "displayName": "displayName", "color": "color",
       "width": "custom.width", "cell": "custom.cellOptions", "hidden": "custom.hidden",
       "links": "links", "align": "custom.align"}


def ov(name, **props):
    """Override for one field by display name."""
    return {"matcher": {"id": "byName", "options": name},
            "properties": [{"id": _OV[k], "value": v} for k, v in props.items()]}


def ov_regex(rx, **props):
    o = ov("", **props)
    o["matcher"] = {"id": "byRegexp", "options": rx}
    return o


def organize(exclude=(), rename=None, order=()):
    return {"id": "organize", "options": {"excludeByName": {k: True for k in exclude},
                                          "renameByName": rename or {},
                                          "indexByName": {k: i for i, k in enumerate(order)}}}


TIMES = ["Time"] + [f"Time {i}" for i in range(1, 16)]
GAUGE_CELL = {"type": "gauge", "mode": "basic", "valueDisplayMode": "text"}
BG_CELL = {"type": "color-background", "mode": "basic"}
TEXT_CELL = {"type": "color-text"}
PCT_TH = thresholds((0.8, "orange"), (0.9, "red"))
UPDOWN = [{"type": "value", "options": {"0": {"text": "DOWN", "color": "red"},
                                        "1": {"text": "UP", "color": "green"}}}]
OKFAIL = [{"type": "value", "options": {"0": {"text": "FAIL", "color": "red"},
                                        "1": {"text": "OK", "color": "green"}}}]
HOST_LINK = [{"title": "Host: ${__data.fields.node}",
              "url": "/d/gomesh-host?var-node=${__data.fields.node}&${__url_time_range}"}]


def var_query(name, label, query, multi=False, include_all=False, regex="", current=None):
    v = {"name": name, "label": label, "type": "query", "datasource": DS,
         "query": {"query": query, "refId": "PrometheusVariableQueryEditor-VariableQuery", "qryType": 1},
         "definition": query, "refresh": 2, "sort": 1, "multi": multi, "includeAll": include_all,
         "regex": regex, "hide": 0}
    if current is not None:
        v["current"] = current
    return v


def dashboard(uid, title, panels, variables=(), links=(), refresh="30s", time_from="now-6h", desc=""):
    return {"uid": uid, "title": title, "description": desc, "tags": ["gomesh"], "timezone": "browser",
            "editable": False, "graphTooltip": 1, "refresh": refresh, "schemaVersion": 39,
            "time": {"from": time_from, "to": "now"},
            "templating": {"list": list(variables)}, "annotations": {"list": []},
            "links": list(links), "panels": panels, "version": 1}


# ---------------------------------------------------------------- overview

def overview():
    L = Layout()

    L.row("Dashboard poller")
    health = stat("Collector", "", th=thresholds((1, "green"), base="red"), text_mode="value_and_name",
                  mappings=[{"type": "value", "options": {"0": {"text": "FAIL", "color": "red"},
                                                          "1": {"text": "OK", "color": "green"}}}],
                  desc="scrape: Prometheus → gomesh-dash /metrics (job=\"gomesh\"). poll: gomesh_dash_poll_ok, registry/"
                       "status/metrics reads succeeded on the dashboard node (per-node failures not included).")
    health["targets"] = [target('up{job="gomesh"}', "scrape", ref="A", instant=True),
                         target("gomesh_dash_poll_ok", "poll", ref="B", instant=True)]
    L.add(health, 6, 4)
    L.add(stat("Poll age", "time() - gomesh_dash_poll_timestamp_seconds", unit="s", decimals=0,
               th=thresholds((60, "orange"), (120, "red")),
               desc="Time since the last completed poll. Alert at 120s; normally under 30s."), 6, 4)
    L.add(stat("Poll time", "gomesh_dash_poll_duration_seconds", unit="s", decimals=1,
               th=thresholds((10, "orange"), (14, "red")), graph=True, color_mode="value",
               desc="Duration of the last poll. Grows to a node's timeout when a node does not answer."), 6, 4)
    L.add(stat("Alerts", 'count(ALERTS{alertstate="firing", severity=~"warning|critical"}) or vector(0)',
               th=thresholds((1, "orange")),
               desc="Firing Prometheus alerts (warning/critical), rules from prometheus-rules.yml"), 6, 4)

    L.add(table("Firing alerts", [target('ALERTS{alertstate="firing"}', instant=True, fmt="table")],
                [organize(exclude=TIMES + ["Value", "__name__", "alertstate", "job", "instance"],
                          order=["severity", "alertname", "node"])],
                overrides=[ov("severity", width=90, cell=BG_CELL, mappings=[
                    {"type": "value", "options": {"critical": {"color": "red"}, "warning": {"color": "orange"},
                                                  "info": {"color": "blue"}}}]),
                           ov("alertname", width=230), ov("node", width=110)],
                sort=[{"displayName": "severity", "desc": False}],
                desc="All firing alerts incl. info. Summaries: Prometheus /alerts."),
          24, 5)

    # ------------------------------------------------------------ nodes
    L.row("Nodes")
    q = [("A", "max by (node, version, relay, tags) (gomesh_node_info)"),
         ("B", "max by (node) (gomesh_node_up)"),
         ("C", "max by (node) (gomesh_node_metrics_up)"),
         ("D", "max by (node) (gomesh_node_registry_revision)"),
         ("E", cpu()),
         ("F", mem()),
         ("G", f"max by (node) ({FS_USED})"),
         ("H", 'max by (node) (gomesh_host_load_average{period="5m"}) / max by (node) (gomesh_host_cpus)'),
         ("I", "max by (node) (gomesh_host_uptime_seconds)")]
    names = {"Value #B": "daemon", "Value #C": "metrics", "Value #D": "rev", "Value #E": "CPU",
             "Value #F": "mem", "Value #G": "max FS", "Value #H": "load/CPU", "Value #I": "uptime"}
    order = ["node", "Value #B", "Value #C", "Value #E", "Value #F", "Value #G", "Value #H", "Value #I",
             "version", "Value #D", "relay", "tags"]
    pct = dict(unit="percentunit", decimals=0, cell=TEXT_CELL, width=70)
    L.add(table("Nodes", [target(e, ref=r, instant=True, fmt="table") for r, e in q], [
        {"id": "joinByField", "options": {"byField": "node", "mode": "outer"}},
        organize(exclude=TIMES + ["Value #A"], rename=names, order=order)],
        overrides=[
            ov("node", links=HOST_LINK, width=100),
            ov("daemon", cell=BG_CELL, width=72, align="center", mappings=UPDOWN + [
                {"type": "special", "options": {"match": "null", "result": {"text": "none", "color": "transparent"}}}]),
            ov("metrics", cell=BG_CELL, width=72, align="center", mappings=OKFAIL + [
                {"type": "special", "options": {"match": "null", "result": {"text": "—", "color": "transparent"}}}]),
            ov("CPU", thresholds=thresholds((0.8, "orange"), (0.95, "red")), **pct),
            ov("mem", thresholds=thresholds((0.85, "orange"), (0.95, "red")), **pct),
            ov("max FS", thresholds=PCT_TH, **pct),
            ov("load/CPU", decimals=2, width=78, cell=TEXT_CELL, thresholds=thresholds((1, "orange"), (2, "red"))),
            ov("uptime", unit="dtdurations", decimals=0, width=90),
            ov("version", width=115), ov("rev", width=50), ov("relay", width=60),
        ],
        sort=[{"displayName": "node", "desc": False}],
        desc="Nodes given to gomesh-dash -expect-down have no daemon/metrics values. Click a node for its host "
             "dashboard. CPU is empty for nodes whose build predates host CPU counters (928a8dd). "
             "max FS = fullest filesystem on the node."), 24, 11)

    L.add({"type": "state-timeline", "title": "Daemon reachability", "datasource": DS,
           "description": "gomesh_node_up per poll. Gaps = no data (dashboard or Prometheus down).",
           "targets": [target("max by (node) (gomesh_node_up)", "{{node}}")],
           "fieldConfig": {"defaults": {"mappings": UPDOWN, "color": {"mode": "thresholds"},
                                        "thresholds": thresholds((1, "green"), base="red"),
                                        "custom": {"fillOpacity": 80, "lineWidth": 0}}, "overrides": []},
           "options": {"showValue": "never", "mergeValues": True, "rowHeight": 0.8, "alignValue": "left",
                       "legend": {"showLegend": False}, "tooltip": {"mode": "single"}}}, 24, 7)

    # ------------------------------------------------------------ mesh
    L.row("Mesh")
    L.add(stat("Direct pairs", """count(
  count by (a, b) (
    label_replace(label_replace(gomesh_node_connections{mode="direct"}, "a", "$1", "node", "(.*)"), "b", "$1", "peer", "(.*)")
      or
    label_replace(label_replace(gomesh_node_connections{mode="direct"}, "a", "$1", "peer", "(.*)"), "b", "$1", "node", "(.*)")
  )
) / 2""", color_mode="none", graph=True,
               desc="Node pairs with a direct libp2p connection reported by either side"), 6, 5)
    L.add(stat("Sessions", "sum(gomesh_node_active_sessions) / 2", color_mode="none", graph=True, decimals=0,
               desc="Open sessions. Each is counted at both ends, hence /2"), 6, 5)
    L.add(stat("Relayed (1h)",
               'sum(rate(gomesh_sessions_opened_total{hops!="0"}[1h])) / sum(rate(gomesh_sessions_opened_total[1h]))',
               unit="percentunit", color_mode="none", decimals=0,
               desc="Share of sessions opened in the last hour that went through at least one relay"), 6, 5)
    L.add(stat("Relay traffic", "sum(rate(gomesh_relay_forwarded_bytes_total[$__rate_interval])) * 8",
               unit="bps", color_mode="none", graph=True, desc="Bytes forwarded by all relays, both directions"),
          6, 5)
    L.add(table("Direct connections: row = reporting node, column = peer",
                [target('max by (node, peer, transport) (gomesh_node_connections{mode="direct"})',
                        instant=True, fmt="table")],
                [{"id": "groupingToMatrix", "options": {"columnField": "peer", "rowField": "node",
                                                        "valueField": "transport", "emptyValue": "null"}},
                 {"id": "sortBy", "options": {"sort": [{"field": "node\\peer"}]}},
                 organize(order=["node\\peer"] + NODES)],
                overrides=[ov_regex(".*", cell=BG_CELL, align="center", width=90, mappings=[
                    {"type": "value", "options": {"quic": {"color": "green", "text": "quic"},
                                                  "tcp": {"color": "blue", "text": "tcp"}}},
                    {"type": "special", "options": {"match": "null", "result": {"text": "·", "color": "transparent"}}}]),
                           ov("node\\peer", cell={"type": "auto"}, align="left", width=110)],
                desc="Empty = no direct connection seen by that node. TCP is expected where QUIC is blocked and "
                     "for NATed nodes without an observed UDP address; two nodes behind the same NAT (no hairpin) "
                     "have no direct link."), 24, 11)

    L.add(table("Relay reservations (node × relay)",
                [target("max by (node, relay) (gomesh_node_reservation)", instant=True, fmt="table"),
                 ],
                [{"id": "groupingToMatrix", "options": {"columnField": "relay", "rowField": "node",
                                                        "valueField": "Value", "emptyValue": "null"}},
                 {"id": "sortBy", "options": {"sort": [{"field": "node\\relay"}]}},
                 organize(order=["node\\relay"] + NODES)],
                overrides=[ov_regex(".*", cell=BG_CELL, align="center", width=80, mappings=[
                    {"type": "value", "options": {"1": {"color": "green", "text": "✓"}}},
                    {"type": "special", "options": {"match": "null", "result": {"text": "·", "color": "transparent"}}}]),
                           ov("node\\relay", cell={"type": "auto"}, align="left", width=110)],
                desc="Reservation = a NATed node holds a slot on a relay so peers can reach it via a circuit."),
          10, 10)
    L.add(table("Hole punch success (1d)", [
        target('sum by (node) (increase(gomesh_fwd_punch_total{result="success"}[1d]))'
               ' / (sum by (node) (increase(gomesh_fwd_punch_total[1d])) > 0)', ref="A", instant=True, fmt="table"),
        target('sum by (node) (increase(gomesh_fwd_punch_total[1d]))', ref="B", instant=True, fmt="table"),
        target('sum by (node) (increase(gomesh_dcutr_total{result="success"}[1d]))'
               ' / (sum by (node) (increase(gomesh_dcutr_total[1d])) > 0)', ref="C", instant=True, fmt="table"),
        target('sum by (node) (increase(gomesh_dcutr_total[1d]))', ref="D", instant=True, fmt="table")],
        [{"id": "joinByField", "options": {"byField": "node", "mode": "outer"}},
         organize(exclude=TIMES, rename={"Value #A": "fwd", "Value #B": "fwd tries", "Value #C": "dcutr",
                                         "Value #D": "dcutr tries"},
                  order=["node", "Value #A", "Value #B", "Value #C", "Value #D"])],
        overrides=[ov_regex("^(fwd|dcutr)$", unit="percentunit", decimals=0, cell=TEXT_CELL,
                            thresholds=thresholds((0.5, "orange"), (0.8, "green"), base="red")),
                   ov_regex("tries", decimals=0), ov("node", width=100)],
        desc="Success share of hole punch attempts in the last day (empty = no attempts). fwd = gomesh punch "
             "signalled over the forwarding path; dcutr = libp2p DCUtR over a relay circuit."), 14, 10)

    L.add(ts("Open sessions by hops", [target("sum by (hops) (gomesh_node_active_sessions) / 2", "hops={{hops}}")],
             stack=True, desc="0 = direct", legend="list"), 8, 8)
    L.add(ts("Sessions opened /min by hops",
             [target("sum by (hops) (rate(gomesh_sessions_opened_total[$__rate_interval])) * 60", "hops={{hops}}")],
             stack=True, draw="bars", fill=80, legend="list"), 8, 8)
    L.add(ts("Service sessions", [target("sum by (service) (gomesh_service_active_sessions)", "{{service}}")],
             stack=True, legend="list",
             desc="Open sessions into local services (borg, internet, …), all nodes. Per node: Host dashboard."),
          8, 8)

    L.add(ts("Relay forwarding", [target(
        "sum by (node) (rate(gomesh_relay_forwarded_bytes_total[$__rate_interval])) * 8",
        "{{node}}")], unit="bps",
        desc="Both directions. Per direction (to_target / to_opener): gomesh_relay_forwarded_bytes_total"), 12, 11)
    L.add(ts("Relay sessions", [target("max by (node) (gomesh_relay_active_sessions)", "{{node}}"),
                                target("sum(gomesh_relay_pending_sessions)", "pending (all)", ref="B")],
             desc="Forwarded sessions per relay, plus sessions being set up on any relay"), 12, 11)
    L.add(ts("Hole punch attempts /h", [
        target('sum by (result) (increase(gomesh_fwd_punch_total[1h]))', "fwd {{result}}"),
        target('sum by (result) (increase(gomesh_dcutr_total[1h]))', "dcutr {{result}}", ref="B")],
        legend="list",
        desc="fwd = gomesh punch over the forwarding path; dcutr = libp2p DCUtR over a relay circuit",
        overrides=[ov_regex(".*failure", color={"mode": "fixed", "fixedColor": "red"})]), 24, 7)

    # ------------------------------------------------------------ hosts
    L.row("Hosts")
    L.add(ts("CPU busy", [target(cpu(), "{{node}}")], unit="percentunit", minv=0, maxv=1,
             desc="All CPUs; idle includes iowait. Nodes on builds before 928a8dd are missing (counters are 0)."), 12, 17)
    L.add(ts("Memory used", [target(mem(), "{{node}}")], unit="percentunit", minv=0, maxv=1,
             desc="1 - MemAvailable/MemTotal. ZFS ARC may count as used, depending on the kernel."), 12, 17)
    L.add(ts("Load 5m per CPU", [target('gomesh_host_load_average{period="5m"} / on (node) gomesh_host_cpus',
                                        "{{node}}")]), 12, 17)
    L.add(ts("Network in+out (physical NICs)", [target(
        f'sum by (node) (rate(gomesh_host_network_receive_bytes_total{{interface!~"{NIC_EXCLUDE}|tailscale.*|gomesh.*"}}[$__rate_interval])'
        f' + rate(gomesh_host_network_transmit_bytes_total{{interface!~"{NIC_EXCLUDE}|tailscale.*|gomesh.*"}}[$__rate_interval])) * 8',
        "{{node}}")], unit="bps", desc="Excludes docker bridges and overlay interfaces (tailscale, gomesh)"), 12, 17)

    L.add(table("Filesystems", [
        target(f"max by (node, mount, fstype, source) ({FS_USED})", ref="A", instant=True, fmt="table"),
        target("max by (node, mount, fstype, source) (gomesh_host_filesystem_avail_bytes)", ref="B",
               instant=True, fmt="table"),
        target("max by (node, mount, fstype, source) (gomesh_host_filesystem_size_bytes)", ref="C",
               instant=True, fmt="table"),
        target("max by (node, mount, fstype, source) "
               "(predict_linear(gomesh_host_filesystem_avail_bytes[1d], 7 * 86400))", ref="D",
               instant=True, fmt="table")],
        [{"id": "merge", "options": {}},
         organize(exclude=TIMES, rename={"Value #A": "used", "Value #B": "avail", "Value #C": "size",
                                         "Value #D": "avail in 7d"},
                  order=["node", "mount", "Value #A", "Value #B", "Value #C", "Value #D", "fstype", "source"])],
        overrides=[ov("node", links=HOST_LINK, width=100), ov("mount", width=150),
                   ov("used", unit="percentunit", min=0, max=1, thresholds=PCT_TH, cell=GAUGE_CELL, width=180),
                   ov("avail", unit="bytes", width=90), ov("size", unit="bytes", width=90),
                   ov("avail in 7d", unit="bytes", width=100, cell=TEXT_CELL,
                      thresholds=thresholds((0, "green"), base="red")),
                   ov("fstype", width=65)],
        sort=[{"displayName": "used", "desc": True}],
        desc="used = used/(used+avail), same as df. Alerts at 80% / 90%. avail in 7d = linear forecast from "
             "the last day (red when negative; meaningless until Prometheus holds a day of data)."), 24, 11)

    L.add(table("ZFS pools", [
        target("max by (node, pool, health) (gomesh_host_zfs_pool_healthy)", ref="A", instant=True, fmt="table"),
        target("max by (node, pool) (gomesh_host_zfs_pool_allocated_bytes / gomesh_host_zfs_pool_size_bytes)",
               ref="B", instant=True, fmt="table"),
        target("max by (node, pool) (gomesh_host_zfs_pool_fragmentation_ratio)", ref="C", instant=True, fmt="table"),
        target("sum by (node, pool) (gomesh_host_zfs_device_errors)", ref="D", instant=True, fmt="table")],
        [{"id": "merge", "options": {}},
         organize(exclude=TIMES + ["Value #A"],
                  rename={"Value #B": "allocated", "Value #C": "frag", "Value #D": "dev errors"},
                  order=["node", "pool", "health", "Value #B", "Value #C", "Value #D"])],
        overrides=[ov("health", cell=BG_CELL, width=90, mappings=[
            {"type": "value", "options": {"ONLINE": {"color": "green"}}},
            {"type": "regex", "options": {"pattern": ".+", "result": {"color": "red"}}}]),
                   ov("allocated", unit="percentunit", min=0, max=1, thresholds=PCT_TH, cell=GAUGE_CELL),
                   ov("frag", unit="percentunit", decimals=0, width=60),
                   ov("dev errors", cell=BG_CELL, width=85, thresholds=thresholds((1, "red")))],
        desc="Raw size incl. parity (zpool list). dev errors = zpool status counts, cleared by zpool clear."),
          13, 5)
    L.add(table("md RAID", [
        target("max by (node, array, level, state) (gomesh_host_md_degraded)", ref="A", instant=True, fmt="table"),
        target("max by (node, array) (gomesh_host_md_syncing)", ref="B", instant=True, fmt="table")],
        [{"id": "merge", "options": {}},
         organize(exclude=TIMES, rename={"Value #A": "degraded", "Value #B": "sync"},
                  order=["node", "array", "level", "state", "Value #A", "Value #B"])],
        overrides=[ov("degraded", cell=BG_CELL, width=85, mappings=[{"type": "value", "options": {
            "0": {"text": "no", "color": "green"}, "1": {"text": "DEGRADED", "color": "red"}}}]),
                   ov("sync", cell=BG_CELL, width=60, mappings=[{"type": "value", "options": {
                       "0": {"text": "-", "color": "transparent"}, "1": {"text": "sync", "color": "blue"}}}])]),
          11, 5)

    return dashboard("gomesh-overview", "gomesh / Overview", L.panels,
                     links=[{"title": "Host", "type": "link", "url": "/d/gomesh-host", "icon": "dashboard",
                             "keepTime": True}],
                     desc="gomesh-dash /metrics. Generated by deploy/monitoring/gen_dashboards.py")


# ---------------------------------------------------------------- host

def host():
    L = Layout()
    n = 'node="$node"'

    L.row("$node")
    L.add(stat("Daemon", f"gomesh_node_up{{{n}}}", mappings=UPDOWN, th=thresholds((1, "green"), base="red")), 4, 4)
    L.add(stat("Metrics", f"gomesh_node_metrics_up{{{n}}}", mappings=OKFAIL,
               th=thresholds((1, "green"), base="red")), 4, 4)
    L.add(stat("Uptime", f"gomesh_host_uptime_seconds{{{n}}}", unit="dtdurations", decimals=0,
               color_mode="none"), 4, 4)
    L.add(stat("CPUs", f"gomesh_host_cpus{{{n}}}", color_mode="none"), 4, 4)
    L.add(stat("Memory", f"gomesh_host_memory_total_bytes{{{n}}}", unit="bytes", color_mode="none"), 4, 4)
    L.add(stat("Sampled", f"time() - gomesh_host_sample_timestamp_seconds{{{n}}}", unit="s", decimals=0,
               th=thresholds((60, "orange"), (120, "red"))), 4, 4)
    L.add(table("Host", [target(f"gomesh_host_info{{{n}}}", instant=True, fmt="table", ref="A"),
                         target(f"max by (node, version) (gomesh_node_info{{{n}}})", instant=True, fmt="table",
                                ref="B"),
                         target(f"max by (node) (gomesh_host_collection_errors{{{n}}})", instant=True,
                                fmt="table", ref="C")],
                [{"id": "joinByField", "options": {"byField": "node", "mode": "outer"}},
                 organize(exclude=TIMES + ["Value #A", "Value #B", "__name__", "job", "instance", "node"],
                          rename={"Value #C": "collection errors"},
                          order=["hostname", "version", "os", "kernel", "arch", "cpu_model", "Value #C"])],
                overrides=[ov("collection errors", cell=BG_CELL, width=130, thresholds=thresholds((1, "red"))),
                           ov("version", width=115), ov("os", width=110), ov("kernel", width=210), ov("arch", width=65)]), 24, 4)

    L.row("CPU and memory")
    cpu_ts = ts("CPU busy", [target(cpu(n), "busy")], unit="percentunit", minv=0, maxv=1, legend="hidden")
    cpu_ts["fieldConfig"]["defaults"]["noValue"] = "no CPU counters (build before 928a8dd)"
    L.add(cpu_ts, 8, 8)
    L.add(ts("Load average", [target(f"gomesh_host_load_average{{{n}}}", "{{period}}"),
                              target(f"gomesh_host_cpus{{{n}}}", "CPUs", ref="B")], legend="list",
             overrides=[ov("CPUs", color={"mode": "fixed", "fixedColor": "red"})]), 8, 8)
    L.add(ts("Memory", [
        target(f"gomesh_host_memory_total_bytes{{{n}}} - gomesh_host_memory_available_bytes{{{n}}}", "used"),
        target(f"gomesh_host_memory_total_bytes{{{n}}}", "total", ref="B"),
        target(f"gomesh_host_swap_total_bytes{{{n}}} - gomesh_host_swap_free_bytes{{{n}}}", "swap used", ref="C")],
        unit="bytes", legend="list", overrides=[ov("total", color={"mode": "fixed", "fixedColor": "red"})]), 8, 8)
    L.add(ts("gomesh daemon", [
        target(f"rate(gomesh_process_cpu_seconds_total{{{n}}}[$__rate_interval])", "CPU (cores)"),
        target(f"gomesh_process_memory_bytes{{{n}}}", "memory", ref="B")], legend="list",
        overrides=[{"matcher": {"id": "byName", "options": "memory"},
                    "properties": [{"id": "unit", "value": "bytes"},
                                   {"id": "custom.axisPlacement", "value": "right"}]}],
        desc="CPU counter resets on daemon restart"), 12, 7)
    L.add(ts("Services", [target(f"gomesh_service_active_sessions{{{n}}}", "{{service}}")],
             stack=True, legend="list", desc="Open sessions into this node's local services"), 6, 7)
    L.add(ts("OOM kills", [target(f"increase(gomesh_host_oom_kills_total{{{n}}}[$__rate_interval])", "OOM kills")],
             draw="bars", fill=80, legend="hidden"), 6, 7)

    L.row("Filesystems")
    fs_used_n = FS_USED.replace("_bytes", "_bytes{" + n + "}")
    L.add(ts("Used", [target(fs_used_n, "{{mount}}")], unit="percentunit", minv=0, maxv=1, th=PCT_TH), 12, 9)
    L.add(ts("Available", [target(f"gomesh_host_filesystem_avail_bytes{{{n}}}", "{{mount}}")], unit="bytes"),
          12, 9)

    L.row("Network")
    nic = f'{n}, interface=~"$interface"'
    L.add(ts("Receive", [target(f"rate(gomesh_host_network_receive_bytes_total{{{nic}}}[$__rate_interval]) * 8",
                                "{{interface}}")], unit="bps"), 12, 9)
    L.add(ts("Transmit", [target(f"rate(gomesh_host_network_transmit_bytes_total{{{nic}}}[$__rate_interval]) * 8",
                                 "{{interface}}")], unit="bps"), 12, 9)
    L.add(ts("Errors and drops /s", [
        target(f"rate(gomesh_host_network_receive_errors_total{{{nic}}}[$__rate_interval])", "{{interface}} rx err"),
        target(f"rate(gomesh_host_network_transmit_errors_total{{{nic}}}[$__rate_interval])", "{{interface}} tx err", ref="B"),
        target(f"rate(gomesh_host_network_receive_drops_total{{{nic}}}[$__rate_interval])", "{{interface}} rx drop", ref="C"),
        target(f"rate(gomesh_host_network_transmit_drops_total{{{nic}}}[$__rate_interval])", "{{interface}} tx drop", ref="D")],
        unit="pps", legend="right"), 24, 7)

    L.row("Disks")
    dsk = f'{n}, device=~"$device"'
    L.add(ts("Utilization", [target(f"rate(gomesh_host_disk_io_time_seconds_total{{{dsk}}}[$__rate_interval])",
                                    "{{device}} {{label}}")], unit="percentunit", minv=0, maxv=1, legend="right",
             desc="Time with I/O in flight. Builds before 928a8dd report 0."), 24, 9)
    L.add(ts("Read", [target(f"rate(gomesh_host_disk_read_bytes_total{{{dsk}}}[$__rate_interval])",
                             "{{device}} {{label}}")], unit="Bps"), 12, 10)
    L.add(ts("Write", [target(f"rate(gomesh_host_disk_written_bytes_total{{{dsk}}}[$__rate_interval])",
                              "{{device}} {{label}}")], unit="Bps"), 12, 10)

    L.row("ZFS and md")
    L.add(ts("ZFS pool allocated", [target(
        f"gomesh_host_zfs_pool_allocated_bytes{{{n}}} / gomesh_host_zfs_pool_size_bytes{{{n}}}", "{{pool}}")],
        unit="percentunit", minv=0, maxv=1, th=PCT_TH, legend="list"), 8, 7)
    L.add(table("ZFS device errors (non-zero)", [target(f"gomesh_host_zfs_device_errors{{{n}}} > 0", instant=True,
                                                        fmt="table")],
                [organize(exclude=TIMES + ["__name__", "job", "instance", "node"], rename={"Value": "errors"})]),
          8, 7)
    L.add(table("md arrays", [
        target(f"max by (array, level, state) (gomesh_host_md_degraded{{{n}}})", instant=True, fmt="table", ref="A"),
        target(f"max by (array) (gomesh_host_md_syncing{{{n}}})", instant=True, fmt="table", ref="B")],
        [{"id": "joinByField", "options": {"byField": "array", "mode": "outer"}},
         organize(exclude=TIMES, rename={"Value #A": "degraded", "Value #B": "sync"})],
        overrides=[ov("degraded", cell=BG_CELL, width=80, mappings=[{"type": "value", "options": {
            "0": {"text": "no", "color": "green"}, "1": {"text": "DEGRADED", "color": "red"}}}]),
                   ov("sync", cell=BG_CELL, width=55, mappings=[{"type": "value", "options": {
                       "0": {"text": "-", "color": "transparent"}, "1": {"text": "sync", "color": "blue"}}}]),
                   ov("array", width=65), ov("level", width=55)]), 8, 7)

    variables = [
        var_query("node", "node", "label_values(gomesh_host_info, node)",
                  current={"text": DEFAULT_NODE, "value": DEFAULT_NODE} if DEFAULT_NODE else None),
        # No allValue: "All" expands to the regex-filtered list, so docker bridges stay hidden.
        var_query("interface", "interface",
                  'label_values(gomesh_host_network_receive_bytes_total{node="$node"}, interface)',
                  multi=True, include_all=True, regex=f"/^(?!{NIC_EXCLUDE}).*$/",
                  current={"text": "All", "value": "$__all"}),
        var_query("device", "device", 'label_values(gomesh_host_disk_io_time_seconds_total{node="$node"}, device)',
                  multi=True, include_all=True, current={"text": "All", "value": "$__all"}),
    ]
    variables[2]["allValue"] = ".*"
    return dashboard("gomesh-host", "gomesh / Host", L.panels, variables=variables,
                     links=[{"title": "Overview", "type": "link", "url": "/d/gomesh-overview", "icon": "dashboard",
                             "keepTime": True}],
                     desc="One gomesh node's host metrics. Generated by deploy/monitoring/gen_dashboards.py")


def all_exprs(d):
    for p in d["panels"]:
        for t in p.get("targets", []):
            yield p["title"], t["expr"]


if __name__ == "__main__":
    ap = argparse.ArgumentParser(description="Generate the gomesh Grafana dashboards.")
    ap.add_argument("-o", "--out", default="/etc/grafana/dashboards/gomesh", help="output directory")
    ap.add_argument("--nodes", default="", help="comma-separated aliases: matrix column order")
    ap.add_argument("--default-node", default=None, help="node preselected in the Host dashboard")
    args = ap.parse_args()
    NODES[:] = [n for n in args.nodes.split(",") if n]
    DEFAULT_NODE = args.default_node
    os.makedirs(args.out, exist_ok=True)
    for d in (overview(), host()):
        path = os.path.join(args.out, d["uid"] + ".json")
        with open(path + ".tmp", "w") as f:
            json.dump(d, f, indent=1, ensure_ascii=False)
        os.replace(path + ".tmp", path)
        print(path)
