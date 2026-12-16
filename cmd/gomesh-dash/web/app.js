"use strict";
// gomesh dashboard: renders the snapshot gomesh-dash polls from the local
// daemon (registry, status --all, metrics --all, CPU/memory history).

const $ = (id) => document.getElementById(id);
let snap = null;
let selected = new URLSearchParams(location.search).get("node"); // ?node=alias opens that node

// ---------- formatting ----------
const esc = (s) => String(s ?? "").replace(/[&<>"']/g, (c) => ({ "&": "&amp;", "<": "&lt;", ">": "&gt;", '"': "&quot;", "'": "&#39;" }[c]));
function bytes(n) {
  if (n == null) return "–";
  const units = ["B", "KiB", "MiB", "GiB", "TiB", "PiB"];
  let i = 0;
  while (n >= 1024 && i < units.length - 1) { n /= 1024; i++; }
  return (i === 0 ? n.toFixed(0) : n.toFixed(n < 10 ? 1 : 0)) + " " + units[i];
}
const rate = (n) => (n == null ? "–" : bytes(n) + "/s");
const pct = (x) => (x == null || isNaN(x) ? "–" : (x * 100).toFixed(x < 0.1 ? 1 : 0) + "%");
function duration(sec) {
  if (sec == null) return "–";
  const d = Math.floor(sec / 86400), h = Math.floor((sec % 86400) / 3600), m = Math.floor((sec % 3600) / 60);
  return d ? `${d}d ${h}h` : h ? `${h}h ${m}m` : `${m}m`;
}
function ago(t) {
  if (!t || t.startsWith("0001")) return "never";
  const s = (Date.now() - Date.parse(t)) / 1000;
  return s < 60 ? `${Math.max(0, Math.round(s))}s ago` : s < 3600 ? `${Math.round(s / 60)}m ago` : duration(s) + " ago";
}
const short = (id) => (id ? id.slice(0, 8) + "…" + id.slice(-4) : "");

const ICON = { critical: "✖", serious: "▲", warning: "!", info: "i", good: "✓" };
const LABEL = { critical: "Critical", serious: "Serious", warning: "Warning", info: "Info", good: "OK" };
const badge = (level, text) => `<span class="badge ${level}"><span class="icon" aria-hidden="true">${ICON[level]}</span>${esc(text ?? LABEL[level])}</span>`;

// ---------- model ----------
// One entry per registry node, joining its status, metrics and history.
function model(s) {
  const reg = s.registry || { nodes: [] };
  const byPeer = new Map(reg.nodes.map((n) => [n.peer_id, n.alias]));
  const nodes = reg.nodes.map((n) => {
    const status = s.status?.nodes?.[n.alias] || null;
    const metrics = s.metrics?.nodes?.[n.alias] || null;
    return {
      ...n, status, metrics, host: metrics?.host || null, history: s.history?.[n.alias] || null,
      noDaemon: (s.no_daemon || []).includes(n.alias),
      statusFailure: s.status?.failures?.[n.alias] || null,
      metricsFailure: s.metrics?.failures?.[n.alias] || null,
    };
  });
  const aliasOf = (id) => byPeer.get(id) || short(id);
  return { reg, nodes, aliasOf };
}

function fullest(host) {
  let best = null;
  for (const f of host?.filesystems || []) {
    if (!f.total_bytes) continue;
    const u = f.used_bytes / f.total_bytes;
    if (!best || u > best.u) best = { ...f, u };
  }
  return best;
}

// Alerts are derived on every render; nothing is stored.
function alerts(m) {
  const out = [];
  const add = (level, node, text) => out.push({ level, node, text });
  if (snap.error) add("critical", null, "dashboard cannot read the daemon: " + snap.error);
  if (m.reg.last_error) add("warning", m.reg.self, "registry fetch failing: " + m.reg.last_error);
  const maxRev = Math.max(0, ...m.nodes.map((n) => n.status?.registry_revision || 0));
  const versions = {};
  for (const n of m.nodes) if (n.status?.version) versions[n.status.version] = (versions[n.status.version] || 0) + 1;
  const common = Object.entries(versions).sort((a, b) => b[1] - a[1])[0]?.[0];
  for (const n of m.nodes) {
    if (n.statusFailure && !n.noDaemon) add("serious", n.alias, "unreachable: " + n.statusFailure);
    const st = n.status;
    if (st) {
      if (st.registry_revision < maxRev) add("warning", n.alias, `registry revision ${st.registry_revision}, others have ${maxRev}`);
      if (common && (st.version || "") !== common) add("info", n.alias, `version ${st.version || "unknown (older build)"}, most run ${common}`);
      const r = st.relay;
      if (r?.limits?.max_sessions && r.active_sessions >= 0.9 * r.limits.max_sessions) add("warning", n.alias, `relay at ${r.active_sessions}/${r.limits.max_sessions} sessions`);
    }
    const h = n.host;
    if (!h) continue;
    for (const f of h.filesystems || []) {
      const u = f.total_bytes ? f.used_bytes / f.total_bytes : 0;
      if (u >= 0.9) add("critical", n.alias, `${f.mount} ${pct(u)} full (${bytes(f.available_bytes)} left)`);
      else if (u >= 0.8) add("warning", n.alias, `${f.mount} ${pct(u)} full (${bytes(f.available_bytes)} left)`);
    }
    for (const a of h.md_arrays || []) {
      if (a.degraded) add("critical", n.alias, `md ${a.name} degraded ${a.devices || ""} ${a.status || ""}`);
      if (a.action) add("info", n.alias, `md ${a.name}: ${a.action}`);
    }
    for (const p of h.zfs_pools || []) {
      if (p.health !== "ONLINE") add("critical", n.alias, `zfs ${p.name} ${p.health}`);
      if (p.errors && p.errors !== "No known data errors") add("critical", n.alias, `zfs ${p.name}: ${p.errors}`);
      const bad = (p.devices || []).filter((d) => d.read_errors || d.write_errors || d.checksum_errors);
      if (bad.length) add("serious", n.alias, `zfs ${p.name}: errors on ${bad.map((d) => d.name).join(", ")}`);
      if (/in progress/.test(p.scan || "")) add("info", n.alias, `zfs ${p.name}: ${p.scan}`);
    }
    for (const e of h.errors || []) add("info", n.alias, "collection: " + e);
  }
  const order = { critical: 0, serious: 1, warning: 2, info: 3 };
  return out.sort((a, b) => order[a.level] - order[b.level]);
}

// ---------- tooltip & charts ----------
const tip = $("tooltip");
function showTip(evt, html) {
  tip.innerHTML = html;
  tip.hidden = false;
  const x = Math.min(evt.clientX + 14, window.innerWidth - tip.offsetWidth - 8);
  const y = Math.min(evt.clientY + 14, window.innerHeight - tip.offsetHeight - 8);
  tip.style.left = x + "px";
  tip.style.top = y + "px";
}
const hideTip = () => { tip.hidden = true; };

// lineChart draws one series (0..1 values) with a crosshair tooltip.
// Small sparklines and the larger detail charts share it.
function lineChart(svg, times, values, { width, height, axis = false, label = "" }) {
  const padL = axis ? 42 : 1, padR = 4, padT = axis ? 8 : 2, padB = axis ? 18 : 2;
  svg.setAttribute("viewBox", `0 0 ${width} ${height}`);
  svg.setAttribute("width", width);
  svg.setAttribute("height", height);
  if (!values || values.length < 2) {
    svg.innerHTML = axis ? `<text x="${padL}" y="${height / 2}">collecting…</text>` : "";
    return;
  }
  const n = values.length, w = width - padL - padR, h = height - padT - padB;
  const max = Math.max(0.05, ...values) > 0.5 ? 1 : Math.min(1, Math.ceil(Math.max(...values) * 10 + 0.5) / 10);
  const x = (i) => padL + (i / (n - 1)) * w;
  const y = (v) => padT + h - (Math.min(v, max) / max) * h;
  const line = values.map((v, i) => `${i ? "L" : "M"}${x(i).toFixed(1)},${y(v).toFixed(1)}`).join("");
  let html = "";
  if (axis) {
    for (const g of [0, 0.5, 1]) {
      const gy = padT + h - g * h;
      html += `<line class="gridline" x1="${padL}" x2="${width - padR}" y1="${gy}" y2="${gy}"/><text x="${padL - 6}" y="${gy + 4}" text-anchor="end">${pct(g * max)}</text>`;
    }
    const span = (times[n - 1] - times[0]) / 60;
    html += `<text x="${padL}" y="${height - 4}">${Math.round(span)}m ago</text><text x="${width - padR}" y="${height - 4}" text-anchor="end">now</text>`;
    html += `<path class="area" d="${line}L${x(n - 1)},${padT + h}L${x(0)},${padT + h}Z"/>`;
  }
  html += `<path class="line" d="${line}"/><line class="cross" y1="${padT}" y2="${padT + h}" visibility="hidden"/><circle class="crossdot" r="4" visibility="hidden"/>`;
  svg.innerHTML = html;
  const cross = svg.querySelector(".cross"), dot = svg.querySelector(".crossdot");
  svg.onmousemove = (evt) => {
    const box = svg.getBoundingClientRect();
    const px = ((evt.clientX - box.left) / box.width) * width;
    const i = Math.max(0, Math.min(n - 1, Math.round(((px - padL) / w) * (n - 1))));
    cross.setAttribute("x1", x(i)); cross.setAttribute("x2", x(i)); cross.setAttribute("visibility", "visible");
    dot.setAttribute("cx", x(i)); dot.setAttribute("cy", y(values[i])); dot.setAttribute("visibility", "visible");
    const t = new Date(times[i] * 1000).toLocaleTimeString();
    showTip(evt, `<b>${esc(label)}</b> ${pct(values[i])}<br><span class="muted">${t}</span>`);
  };
  svg.onmouseleave = () => { cross.setAttribute("visibility", "hidden"); dot.setAttribute("visibility", "hidden"); hideTip(); };
}

function meter(fraction, extra = "") {
  if (fraction == null || isNaN(fraction)) return "–";
  const level = fraction >= 0.9 ? "critical" : fraction >= 0.8 ? "warning" : "";
  return `<div class="meter"><div class="track"><div class="fill ${level}" style="width:${Math.min(100, fraction * 100).toFixed(1)}%"></div></div><span class="pct">${pct(fraction)}</span>${extra}</div>`;
}

// ---------- sections ----------
function renderHeader(m) {
  const r = m.reg;
  $("network").textContent = r.domain ? "· " + r.domain : "";
  $("meta").innerHTML = r.self
    ? `via <b>${esc(r.self)}</b> · registry rev ${r.revision}${r.started_from_cache ? " (from cache)" : ""} · fetched ${ago(r.last_success)} · polled ${ago(snap.polled)} in ${snap.took_seconds.toFixed(1)}s`
    : `<span class="err">${esc(snap.error || "no data yet")}</span>`;
}

function renderTiles(m, list) {
  const reachable = m.nodes.filter((n) => n.status).length;
  const daemons = m.nodes.filter((n) => !n.noDaemon || n.status).length;
  const relays = m.nodes.filter((n) => n.relay);
  const relaysUp = relays.filter((n) => n.status).length;
  const pairs = pairReports(m).filter((p) => p.direct.size).length;
  const sessions = m.nodes.reduce((a, n) => a + (n.status?.active_sessions_by_hop_count || []).reduce((x, y) => x + y, 0), 0);
  const worst = list.find((a) => a.level !== "info");
  const tile = (label, value, sub) => `<div class="tile"><div class="label">${label}</div><div class="value">${value}</div><div class="sub">${sub}</div></div>`;
  $("tiles").innerHTML =
    tile("Nodes answering", `${reachable}/${daemons}`, daemons < m.nodes.length ? `${m.nodes.length - daemons} without a daemon` : "status reached through the mesh") +
    tile("Relays", `${relaysUp}/${relays.length}`, "answering") +
    tile("Direct links", pairs, "node pairs with a direct connection") +
    tile("Open sessions", sessions, "sum over nodes, both ends counted") +
    tile("Alerts", list.filter((a) => a.level !== "info").length, worst ? badge(worst.level) : badge("good", "none"));
}

function renderAlerts(list) {
  $("alerts").hidden = list.length === 0;
  $("alertlist").innerHTML = list
    .map((a) => `<li>${badge(a.level)}<span>${a.node ? `<b>${esc(a.node)}</b> ` : ""}${esc(a.text)}</span></li>`)
    .join("");
}

// renderMatrix shows what every node reports about every other: row A,
// column B is A's own connection list entry for B. A matrix stays readable
// as links grow, and shows asymmetry (A sees B, B does not see A).
function renderMatrix(m) {
  const order = [...m.nodes].sort((a, b) => (b.relay - a.relay) || a.alias.localeCompare(b.alias));
  const report = new Map();
  for (const n of order) {
    const row = new Map();
    for (const c of n.status?.connections || []) {
      const other = m.aliasOf(c.peer);
      const cell = row.get(other) || { direct: new Set(), circuit: false, since: c.since };
      if (c.mode === "direct") cell.direct.add(c.transport); else cell.circuit = true;
      if (c.since < cell.since) cell.since = c.since;
      row.set(other, cell);
    }
    const reserved = new Set(Object.keys(n.status?.reservations || {}).map(m.aliasOf));
    report.set(n.alias, { row, reserved });
  }
  const tips = [];
  const head = order.map((n) => `<th class="col${n.relay ? " relay" : ""}" scope="col"><span>${esc(n.alias)}</span></th>`).join("");
  const rows = order.map((a) => {
    const r = report.get(a.alias);
    const cells = order.map((b) => {
      if (a.alias === b.alias) return `<td class="self"></td>`;
      if (!a.status) {
        tips.push(`<b>${esc(a.alias)}</b> does not report (${a.noDaemon ? "no daemon" : "not answering"})`);
        return `<td><span class="cell unknown" data-tip="${tips.length - 1}"></span></td>`;
      }
      const cell = r.row.get(b.alias);
      const res = r.reserved.has(b.alias);
      let cls = "none", what = "no connection";
      if (cell?.direct.size) {
        cls = cell.direct.size > 1 ? "both" : cell.direct.has("quic") ? "quic" : "tcp";
        what = "direct " + [...cell.direct].join(" + ");
      } else if (cell?.circuit) { cls = "circuit"; what = "circuit only (signaling through a relay)"; }
      tips.push(`<b>${esc(a.alias)} → ${esc(b.alias)}</b><br>${what}${cell ? `<br><span class="muted">since ${ago(cell.since)}</span>` : ""}${res ? "<br>holds a relay reservation" : ""}`);
      return `<td><span class="cell ${cls}${res ? " res" : ""}" data-tip="${tips.length - 1}"></span></td>`;
    }).join("");
    const state = a.status ? "" : a.noDaemon ? ' <span class="muted small">no daemon</span>' : ' <span class="err small">down</span>';
    return `<tr class="${a.alias === selected ? "selected" : ""}"><th scope="row" data-node="${esc(a.alias)}">${a.relay ? '<span class="relaymark" title="relay">R</span>' : ""}${esc(a.alias)}${state}</th>${cells}</tr>`;
  }).join("");
  const table = $("matrix");
  table.innerHTML = `<thead><tr><th class="corner"><span class="muted small">reports ↓ · about →</span></th>${head}</tr></thead><tbody>${rows}</tbody>`;
  table.querySelectorAll("[data-tip]").forEach((el) => {
    el.onmousemove = (evt) => showTip(evt, tips[+el.dataset.tip]);
    el.onmouseleave = hideTip;
    el.onclick = (evt) => { evt.stopPropagation(); showTip(evt, tips[+el.dataset.tip]); }; // touch screens
  });
  table.querySelectorAll("th[data-node]").forEach((th) => (th.onclick = () => select(th.dataset.node)));
}

let view = new URLSearchParams(location.search).get("view") ||
  (() => { try { return localStorage.getItem("gomesh-dash-view") || "graph"; } catch { return "graph"; } })();

function renderLegend() {
  const line = (style) => `<svg width="26" height="8" aria-hidden="true"><line x1="0" x2="26" y1="4" y2="4" stroke-width="2.2" style="${style}"/></svg>`;
  $("matrixlegend").innerHTML = view === "graph"
    ? `<span>${line("stroke:var(--series-1)")}direct TCP</span><span>${line("stroke:var(--series-2)")}direct QUIC</span>` +
      `<span>${line("stroke:var(--neutral-mark);stroke-dasharray:5 4")}circuit only</span>` +
      `<span>${line("stroke:var(--series-1);stroke-dasharray:2 4")}seen by one end only</span>` +
      `<span><svg width="10" height="10" aria-hidden="true"><circle cx="5" cy="5" r="3.5" style="fill:var(--text-primary)"/></svg>reservation (dot near the relay)</span>` +
      `<span><svg width="14" height="14" aria-hidden="true"><rect x="1" y="1" width="12" height="12" rx="3" style="fill:none;stroke:var(--text-primary)"/></svg>relay</span>` +
      `<span><svg width="14" height="14" aria-hidden="true"><circle cx="7" cy="7" r="6" style="fill:none;stroke:var(--series-1);stroke-width:2.5"/></svg>this dashboard's node</span>`
    : `<span><span class="cell tcp"></span>direct TCP</span><span><span class="cell quic"></span>direct QUIC</span>` +
      `<span><span class="cell both"></span>both</span><span><span class="cell circuit"></span>circuit only</span>` +
      `<span><span class="cell none"></span>none</span><span><span class="cell tcp res"></span>reservation held</span>`;
}

function setView(v) {
  view = v;
  try { localStorage.setItem("gomesh-dash-view", v); } catch {}
  $("view-graph").hidden = v !== "graph";
  $("view-matrix").hidden = v !== "matrix";
  document.querySelectorAll("#viewtoggle button").forEach((b) => b.classList.toggle("active", b.dataset.view === v));
  render();
}

// pairReports joins both ends' connection lists into one entry per pair.
function pairReports(m) {
  const pairs = new Map();
  for (const n of m.nodes) {
    for (const c of n.status?.connections || []) {
      const other = m.aliasOf(c.peer);
      const [a, b] = [n.alias, other].sort();
      const key = a + "\u0000" + b;
      const p = pairs.get(key) || { a, b, direct: new Set(), circuit: false, since: c.since, saidBy: new Set() };
      if (c.mode === "direct") p.direct.add(c.transport); else p.circuit = true;
      if (c.since < p.since) p.since = c.since;
      p.saidBy.add(n.alias);
      pairs.set(key, p);
    }
  }
  return [...pairs.values()];
}

// renderGraph: every node on one ring (relays first, as in the matrix),
// one chord per connected pair. Hovering a node fades everything else.
function renderGraph(m) {
  const svg = $("graph");
  // Sizes are in viewBox units, chosen from the drawn width so labels stay
  // about 12px on a phone as on a desktop.
  const W = 720, cx = W / 2, cy = W / 2;
  const scale = W / (svg.getBoundingClientRect().width || 680);
  const order = [...m.nodes].sort((a, b) => (b.relay - a.relay) || a.alias.localeCompare(b.alias));
  const N = order.length;
  const fs = 12.5 * scale, r = Math.max(N > 14 ? 10 : 13, 8 * scale), gap = 8 * scale;
  const longest = Math.max(4, ...order.map((n) => n.alias.length + (n.alias === selected ? 2 : 0)));
  const R = Math.max(W * 0.18, W / 2 - r - gap - 0.58 * fs * longest - 6);
  const pos = new Map(), angle = new Map();
  order.forEach((n, i) => {
    const a = -Math.PI / 2 + (2 * Math.PI * i) / Math.max(1, N);
    angle.set(n.alias, a);
    pos.set(n.alias, N === 1 ? [cx, cy] : [cx + R * Math.cos(a), cy + R * Math.sin(a)]);
  });
  const byAlias = new Map(order.map((n) => [n.alias, n]));
  const tips = [];
  let edges = "", dots = "";
  for (const p of pairReports(m)) {
    if (!pos.has(p.a) || !pos.has(p.b)) continue;
    const [x1, y1] = pos.get(p.a), [x2, y2] = pos.get(p.b);
    const cls = p.direct.size ? (p.direct.has("tcp") ? "tcp" : "quic") : "circuit";
    // Both ends answer status but only one lists the connection.
    const oneway = p.saidBy.size === 1 && byAlias.get(p.a)?.status && byAlias.get(p.b)?.status;
    const d = `M${x1.toFixed(1)},${y1.toFixed(1)}L${x2.toFixed(1)},${y2.toFixed(1)}`;
    const ends = `data-a="${esc(p.a)}" data-b="${esc(p.b)}"`;
    edges += `<path class="edge ${cls}${oneway ? " oneway" : ""}" ${ends} d="${d}"/>`;
    if (p.direct.size > 1) edges += `<path class="edge quic" ${ends} d="${d}" stroke-dasharray="3 9"/>`;
    const who = [...p.saidBy].map(esc).join(" and ");
    tips.push(`<b>${esc(p.a)} ↔ ${esc(p.b)}</b><br>${p.direct.size ? "direct " + [...p.direct].join(" + ") : "circuit only"}<br><span class="muted">reported by ${who} · since ${ago(p.since)}</span>`);
    edges += `<path class="hit" data-tip="${tips.length - 1}" d="${d}"/>`;
  }
  for (const n of order) {
    for (const id of Object.keys(n.status?.reservations || {})) {
      const relay = m.aliasOf(id);
      if (!pos.has(relay)) continue;
      const [x1, y1] = pos.get(n.alias), [x2, y2] = pos.get(relay);
      const len = Math.hypot(x2 - x1, y2 - y1) || 1, t = 1 - (r + 4 * scale + 3) / len;
      dots += `<circle class="res" data-a="${esc(n.alias)}" data-b="${esc(relay)}" cx="${(x1 + (x2 - x1) * t).toFixed(1)}" cy="${(y1 + (y2 - y1) * t).toFixed(1)}" r="${(3 * scale).toFixed(1)}"/>`;
    }
  }
  let nodes = "";
  for (const n of order) {
    const [x, y] = pos.get(n.alias), a = angle.get(n.alias);
    const state = !n.status ? (n.noDaemon ? " nodaemon" : " down") : "";
    const cls = `node${state}${n.alias === m.reg.self ? " self" : ""}`;
    const shape = n.relay
      ? `<rect class="${cls}" x="${x - r}" y="${y - r}" width="${2 * r}" height="${2 * r}" rx="5"/>`
      : `<circle class="${cls}" cx="${x}" cy="${y}" r="${r}"/>`;
    const lx = cx + (R + r + gap) * Math.cos(a), ly = cy + (R + r + gap) * Math.sin(a);
    const anchor = Math.cos(a) > 0.3 ? "start" : Math.cos(a) < -0.3 ? "end" : "middle";
    const dy = Math.sin(a) > 0.3 ? fs * 0.85 : Math.sin(a) < -0.3 ? -fs * 0.15 : fs * 0.35;
    const label = n.alias + (n.alias === selected ? " ◂" : "");
    nodes += `<g class="nodeg" data-node="${esc(n.alias)}">${shape}<text x="${lx.toFixed(1)}" y="${(ly + dy).toFixed(1)}" text-anchor="${anchor}" font-size="${fs.toFixed(1)}">${esc(label)}</text></g>`;
  }
  svg.innerHTML = edges + dots + nodes;
  svg.querySelectorAll(".hit").forEach((el) => {
    el.onmousemove = (evt) => showTip(evt, tips[+el.dataset.tip]);
    el.onmouseleave = hideTip;
    el.onclick = (evt) => { evt.stopPropagation(); showTip(evt, tips[+el.dataset.tip]); };
  });
  const focus = (alias) => {
    svg.classList.toggle("focus", !!alias);
    const linked = new Set([alias]);
    svg.querySelectorAll(".edge, .res").forEach((el) => {
      const hit = alias && (el.dataset.a === alias || el.dataset.b === alias);
      el.classList.toggle("hl", !!hit);
      if (hit) { linked.add(el.dataset.a); linked.add(el.dataset.b); }
    });
    svg.querySelectorAll("g.nodeg").forEach((g) => g.classList.toggle("hl", linked.has(g.dataset.node)));
  };
  svg.querySelectorAll("g.nodeg").forEach((g) => {
    const n = byAlias.get(g.dataset.node);
    g.onmouseenter = () => focus(n.alias);
    g.onmousemove = (evt) => showTip(evt, `<b>${esc(n.alias)}</b>${n.relay ? " (relay)" : ""}<br>${n.status ? `${(n.status.connections || []).length} connections` : n.noDaemon ? "no daemon" : "not answering: " + esc(n.statusFailure || "")}`);
    g.onmouseleave = () => { focus(null); hideTip(); };
    g.onclick = () => select(n.alias);
  });
}

function nodeState(n) {
  if (!n.status && n.noDaemon) return badge("info", "no daemon");
  if (!n.status) return badge("serious", "unreachable");
  if (n.metricsFailure === "DENIED") return badge("info", "no metrics");
  if (n.metricsFailure) return badge("warning", "metrics failed");
  return badge("good", "up");
}

function renderNodes(m) {
  const rows = m.nodes.map((n) => {
    const h = n.host, st = n.status;
    const mem = h?.memory?.total_bytes ? 1 - h.memory.available_bytes / h.memory.total_bytes : null;
    const fs = fullest(h);
    const direct = (st?.connections || []).filter((c) => c.mode === "direct").length;
    const sessions = (st?.active_sessions_by_hop_count || []).reduce((a, b) => a + b, 0);
    return `<tr data-node="${esc(n.alias)}" class="${n.alias === selected ? "selected" : ""}">
      <td data-label="Node"><b>${esc(n.alias)}</b>${n.relay ? ' <span class="tag">relay</span>' : ""}<br>${(n.tags || []).filter((t) => t !== "relay").map((t) => `<span class="tag">${esc(t)}</span>`).join("")}</td>
      <td data-label="State">${nodeState(n)}</td>
      <td class="mono" data-label="Version">${esc(st?.version || (st ? "older" : "–"))}</td>
      <td class="num" data-label="Rev">${st ? st.registry_revision : "–"}</td>
      <td class="num" data-label="Uptime">${h ? duration(h.uptime_seconds) : "–"}</td>
      <td data-label="CPU (1h)"><div class="meter"><svg class="spark" data-spark="${esc(n.alias)}"></svg><span class="pct">${h ? pct(h.cpu.utilization) : "–"}</span></div></td>
      <td data-label="Memory">${meter(mem)}</td>
      <td data-label="Fullest disk">${fs ? meter(fs.u, `<span class="muted small">${esc(fs.mount)}</span>`) : "–"}</td>
      <td class="num" data-label="Direct">${st ? direct : "–"}</td>
      <td class="num" data-label="Sessions">${st ? sessions : "–"}</td>
    </tr>`;
  });
  $("nodes").innerHTML = `<thead><tr><th>Node</th><th>State</th><th>Version</th><th class="num">Rev</th><th class="num">Uptime</th><th>CPU (1h)</th><th>Memory</th><th>Fullest disk</th><th class="num">Direct</th><th class="num">Sessions</th></tr></thead><tbody>${rows.join("")}</tbody>`;
  $("nodes").querySelectorAll("tbody tr").forEach((tr) => (tr.onclick = () => select(tr.dataset.node)));
  $("nodes").querySelectorAll("svg[data-spark]").forEach((svg) => {
    const hist = m.nodes.find((n) => n.alias === svg.dataset.spark)?.history;
    lineChart(svg, hist?.t, hist?.cpu, { width: 90, height: 22, label: "CPU" });
  });
}

function renderDetail(m) {
  const n = m.nodes.find((x) => x.alias === selected);
  const el = $("detail");
  if (!n) { el.hidden = true; return; }
  el.hidden = false;
  const h = n.host, st = n.status, mt = n.metrics;
  let html = `<div class="detailhead"><div><span class="title">${esc(n.alias)}</span> ${nodeState(n)}</div><div class="muted mono">${esc(n.peer_id)}</div></div>`;
  html += `<dl class="kv">
    <dt>Overlay</dt><dd class="mono">${esc(n.ipv6)}${m.reg.domain ? ` · ${esc(n.alias)}.${esc(m.reg.domain)}` : ""}</dd>
    <dt>Tags</dt><dd>${(n.tags || []).map((t) => `<span class="tag">${esc(t)}</span>`).join("") || "–"}</dd>`;
  if (h) html += `<dt>Host</dt><dd>${esc(h.hostname)} · ${esc(h.os)} · ${esc(h.kernel)} · ${esc(h.arch)}</dd>
    <dt>CPU</dt><dd>${h.cpu.model ? esc(h.cpu.model) + " × " : ""}${h.cpu.count} CPUs · load ${h.cpu.load_average.map((v) => v.toFixed(2)).join(" ")}</dd>
    <dt>Memory</dt><dd>${bytes(h.memory.total_bytes - h.memory.available_bytes)} used of ${bytes(h.memory.total_bytes)}${h.memory.swap_total_bytes ? ` · swap ${bytes(h.memory.swap_total_bytes - h.memory.swap_free_bytes)} of ${bytes(h.memory.swap_total_bytes)}` : ""}${h.oom_kills ? ` · <span class="err">${h.oom_kills} OOM kills</span>` : ""}</dd>
    <dt>Uptime</dt><dd>${duration(h.uptime_seconds)} · sampled ${ago(h.sampled)}</dd>`;
  if (st) html += `<dt>Registry</dt><dd>rev ${st.registry_revision}${st.started_from_cache ? " (started from cache)" : ""} · fetched ${ago(st.last_registry_fetch)}</dd>`;
  if (n.statusFailure) html += `<dt>Status</dt><dd class="err">${esc(n.statusFailure)}</dd>`;
  if (n.metricsFailure) html += `<dt>Metrics</dt><dd>${esc(n.metricsFailure)}${n.metricsFailure === "DENIED" ? " (its inbound rules do not list metrics for this node)" : ""}</dd>`;
  html += `</dl>`;
  if (n.history) html += `<div class="charts"><div><h3>CPU</h3><svg class="chart" id="chartcpu"></svg></div><div><h3>Memory used</h3><svg class="chart" id="chartmem"></svg></div></div>`;
  if (h) html += storageHTML(h) + networkHTML(h);
  if (st || mt) html += meshHTML(m, st, mt);
  el.innerHTML = html;
  // Every table scrolls on its own instead of widening the page.
  el.querySelectorAll("table").forEach((t) => {
    if (t.parentElement.classList.contains("tablewrap")) return;
    const wrap = document.createElement("div");
    wrap.className = "tablewrap";
    t.replaceWith(wrap);
    wrap.appendChild(t);
  });
  if (n.history) {
    const width = el.clientWidth < 700 ? Math.max(260, el.clientWidth - 30) : Math.min(640, (el.clientWidth - 60) / 2);
    lineChart($("chartcpu"), n.history.t, n.history.cpu, { width, height: 140, axis: true, label: "CPU" });
    lineChart($("chartmem"), n.history.t, n.history.mem, { width, height: 140, axis: true, label: "Memory" });
  }
}

function storageHTML(h) {
  let html = `<h3>Filesystems</h3><div class="tablewrap"><table><thead><tr><th>Mount</th><th>Used</th><th class="num">Free</th><th class="num">Size</th><th>Type</th><th>Source</th></tr></thead><tbody>`;
  for (const f of h.filesystems || []) {
    const u = f.total_bytes ? f.used_bytes / f.total_bytes : 0;
    html += `<tr><td class="mono">${esc(f.mount)}</td><td>${meter(u)}</td><td class="num">${bytes(f.available_bytes)}</td><td class="num">${bytes(f.total_bytes)}</td><td>${esc(f.type)}</td><td class="mono">${esc(f.source)}</td></tr>`;
  }
  html += `</tbody></table></div>`;
  if ((h.md_arrays || []).length) {
    html += `<h3>md RAID</h3><table><thead><tr><th>Array</th><th>Level</th><th>State</th><th>Members</th><th>Progress</th></tr></thead><tbody>`;
    for (const a of h.md_arrays) html += `<tr><td class="mono">${esc(a.name)}</td><td>${esc(a.level)}</td><td>${a.degraded ? badge("critical", "degraded") : badge("good", esc(a.state))}</td><td class="mono">${esc(a.devices)} ${esc(a.status)}</td><td>${esc(a.action || "")}</td></tr>`;
    html += `</tbody></table>`;
  }
  for (const p of h.zfs_pools || []) {
    html += `<h3>ZFS pool ${esc(p.name)} ${p.health === "ONLINE" ? badge("good", "ONLINE") : badge("critical", p.health)}</h3>`;
    html += `<dl class="kv"><dt>Capacity</dt><dd>${meter((p.capacity_percent || 0) / 100, `<span class="muted small">${bytes(p.allocated_bytes)} of ${bytes(p.size_bytes)} raw · fragmentation ${p.fragmentation_percent || 0}%</span>`)}</dd>
      <dt>Scan</dt><dd>${esc(p.scan || "–")}</dd><dt>Errors</dt><dd${p.errors && p.errors !== "No known data errors" ? ' class="err"' : ""}>${esc(p.errors || "–")}</dd>${p.status ? `<dt>Note</dt><dd class="muted">${esc(p.status)}</dd>` : ""}</dl>`;
    html += `<div class="tablewrap"><table><thead><tr><th>Device</th><th>State</th><th class="num">Read</th><th class="num">Write</th><th class="num">Cksum</th><th></th></tr></thead><tbody>`;
    for (const d of p.devices || []) {
      const errs = (v) => `<td class="num${v ? " err" : ""}">${d.state ? v : ""}</td>`;
      const state = !d.state ? "" : d.state === "ONLINE" || d.state === "AVAIL" ? esc(d.state) : `<span class="err">${esc(d.state)}</span>`;
      html += `<tr><td class="mono indent${Math.min(3, d.depth)}">${esc(d.name)}</td><td>${state}</td>${errs(d.read_errors)}${errs(d.write_errors)}${errs(d.checksum_errors)}<td class="muted">${esc(d.note || "")}</td></tr>`;
    }
    html += `</tbody></table></div>`;
  }
  return html;
}

function networkHTML(h) {
  let html = `<div class="cols"><div><h3>Network</h3><table><thead><tr><th>Interface</th><th class="num">Receive</th><th class="num">Send</th><th class="num">Total in / out</th><th class="num">Errors / drops</th></tr></thead><tbody>`;
  // Busiest first; container bridges and idle links fold under "more".
  const ifs = [...(h.interfaces || [])].sort((a, b) => b.rx_bytes_per_second + b.tx_bytes_per_second - a.rx_bytes_per_second - a.tx_bytes_per_second || b.rx_bytes + b.tx_bytes - a.rx_bytes - a.tx_bytes);
  const row = (i) => {
    const bad = i.rx_errors + i.tx_errors + i.rx_drops + i.tx_drops;
    return `<tr><td class="mono">${esc(i.name)}</td><td class="num">${rate(i.rx_bytes_per_second)}</td><td class="num">${rate(i.tx_bytes_per_second)}</td><td class="num">${bytes(i.rx_bytes)} / ${bytes(i.tx_bytes)}</td><td class="num">${bad ? `${i.rx_errors + i.tx_errors} / ${i.rx_drops + i.tx_drops}` : "0"}</td></tr>`;
  };
  html += ifs.slice(0, 6).map(row).join("") + `</tbody></table>`;
  if (ifs.length > 6) html += `<details><summary class="muted small">${ifs.length - 6} more interfaces</summary><table><tbody>${ifs.slice(6).map(row).join("")}</tbody></table></details>`;
  html += `</div><div><h3>Disk I/O</h3><table><thead><tr><th>Device</th><th class="num">Read</th><th class="num">Write</th><th>Busy</th></tr></thead><tbody>`;
  const disks = [...(h.disks || [])].sort((a, b) => b.busy - a.busy || a.name.localeCompare(b.name, undefined, { numeric: true }));
  const disk = (d) => `<tr><td class="mono">${esc(d.name)}${d.label ? ` <span class="muted">${esc(d.label)}</span>` : ""}</td><td class="num">${rate(d.read_bytes_per_second)}</td><td class="num">${rate(d.write_bytes_per_second)}</td><td>${meter(d.busy)}</td></tr>`;
  html += disks.slice(0, 8).map(disk).join("") + `</tbody></table>`;
  if (disks.length > 8) html += `<details><summary class="muted small">${disks.length - 8} more devices</summary><table><tbody>${disks.slice(8).map(disk).join("")}</tbody></table></details>`;
  return html + `</div></div>`;
}

function meshHTML(m, st, mt) {
  let html = `<div class="cols"><div><h3>Connections</h3><table><thead><tr><th>Peer</th><th>Mode</th><th>Transport</th><th class="num">Since</th></tr></thead><tbody>`;
  const conns = [...(st?.connections || [])].sort((a, b) => m.aliasOf(a.peer).localeCompare(m.aliasOf(b.peer)));
  for (const c of conns) html += `<tr><td>${esc(m.aliasOf(c.peer))}</td><td>${c.mode === "direct" ? "direct" : "circuit"}</td><td>${esc(c.transport)}</td><td class="num">${ago(c.since)}</td></tr>`;
  html += `</tbody></table>`;
  const resv = Object.entries(st?.reservations || {});
  if (resv.length) html += `<h3>Relay reservations</h3><table><tbody>${resv.map(([id, t]) => `<tr><td>${esc(m.aliasOf(id))}</td><td class="num muted">expires ${new Date(t).toLocaleTimeString()}</td></tr>`).join("")}</tbody></table>`;
  html += `</div><div>`;
  if (st?.relay) {
    const r = st.relay;
    html += `<h3>Relay service</h3><dl class="kv"><dt>Sessions</dt><dd>${r.limits.max_sessions ? meter(r.active_sessions / r.limits.max_sessions, `<span class="muted small">${r.active_sessions}/${r.limits.max_sessions}, ${r.pending_sessions} pending</span>`) : r.active_sessions}</dd>
      <dt>Forwarded</dt><dd>${bytes(r.forwarded_bytes_by_direction[0])} / ${bytes(r.forwarded_bytes_by_direction[1])}</dd><dt>Limits</dt><dd>${esc(r.limits.bandwidth || "unlimited")} total, ${esc(r.limits.per_session_bandwidth || "unlimited")} per session</dd></dl>`;
  }
  if (mt) {
    html += `<h3>Services</h3><table><tbody>${Object.entries(mt.services || {}).map(([name, s]) => `<tr><td>${esc(name)}</td><td>${s.state === "running" ? badge("good", `running ×${s.active}`) : `<span class="muted">${esc(s.state)}</span>`}</td></tr>`).join("") || '<tr><td class="muted">none</td></tr>'}</tbody></table>`;
    const hops = (mt.sessions_by_hop_count || []).map((v, i) => `${i === 0 ? "direct" : i + " relay" + (i > 1 ? "s" : "")}: ${v}`).join(" · ");
    html += `<h3>Session history</h3><dl class="kv"><dt>Opened</dt><dd>${esc(hops) || "–"}</dd>
      <dt>DCUtR</dt><dd>${mt.dcutr_success} ok / ${mt.dcutr_failure} failed</dd><dt>fwd punch</dt><dd>${mt.fwd_punch_success} ok / ${mt.fwd_punch_failure} failed</dd>
      <dt>Daemon</dt><dd>${mt.cpu_seconds.toFixed(0)} s CPU · ${bytes(mt.go_memory_bytes)} memory</dd></dl>`;
    const fwd = mt.forwarded_sessions || [];
    if (fwd.length) {
      html += `<h3>Sessions through this node${mt.truncated ? " (first 256)" : ""}</h3><table><tbody>`;
      for (const f of fwd) html += `<tr><td>${esc(m.aliasOf(f.source))} → ${(f.relays || []).map((r) => esc(m.aliasOf(r))).join(" → ")} → ${esc(m.aliasOf(f.target))}</td></tr>`;
      html += `</tbody></table>`;
    }
  }
  return html + `</div></div>`;
}

// ---------- wiring ----------
$("viewtoggle").addEventListener("click", (evt) => { if (evt.target.dataset.view) setView(evt.target.dataset.view); });
document.querySelectorAll("#viewtoggle button").forEach((b) => b.classList.toggle("active", b.dataset.view === view));
$("view-graph").hidden = view !== "graph";
$("view-matrix").hidden = view !== "matrix";
document.addEventListener("click", hideTip);
// Graph sizes depend on the drawn width (phone rotation, window resize).
let resizeTimer = null;
window.addEventListener("resize", () => { clearTimeout(resizeTimer); resizeTimer = setTimeout(render, 150); });
window.addEventListener("scroll", hideTip, { passive: true });
function select(alias) {
  selected = alias;
  render();
  $("detail").scrollIntoView({ behavior: "smooth", block: "start" });
}

function render() {
  if (!snap) return;
  const m = model(snap);
  if (!selected || !m.nodes.some((n) => n.alias === selected)) selected = m.reg.self || m.nodes[0]?.alias || null;
  const list = alerts(m);
  renderHeader(m);
  renderTiles(m, list);
  renderAlerts(list);
  renderLegend();
  if (view === "graph") renderGraph(m); else renderMatrix(m);
  renderNodes(m);
  renderDetail(m);
}

function connect() {
  const events = new EventSource("api/events");
  events.addEventListener("snapshot", (evt) => {
    snap = JSON.parse(evt.data);
    $("livedot").className = "dot on";
    $("livetext").textContent = "live";
    render();
  });
  events.onerror = () => {
    $("livedot").className = "dot off";
    $("livetext").textContent = "reconnecting";
  };
}

// ?once loads a single snapshot and does not stream (printing, screenshots).
async function once() {
  const res = await fetch("api/snapshot");
  snap = await res.json();
  $("livetext").textContent = "snapshot";
  render();
}

if (new URLSearchParams(location.search).has("once")) once();
else {
  setInterval(() => snap && renderHeader(model(snap)), 5000);
  connect();
}
