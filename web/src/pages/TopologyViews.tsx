import React, { useMemo } from "react";
import { DEVICE_CSS, Device, DeviceDefs, LED_COLOR, deviceOf } from "../components/Devices";
import { FLOW_THEMES, type FlowTheme } from "../components/PacketLayer";

// Two structured topology layouts, alongside the free-form graph:
// - RackView: a control strip (desktop, NEXUS, AI engine) above one rack
//   card per server listing what runs on it.
// - TreeView: a tidy left-to-right tree (desktop → NEXUS → servers →
//   services/Docker → containers) with curved links that never cross nodes.
// Both animate data flow along the real links in the chosen theme's colour.

export type TNode = { id: string; kind: string; label: string; sub?: string; status: string; server_id?: string; group?: string; meta?: Record<string, any> };
export type TEdge = { from: string; to: string; kind: string; label?: string };
type Props = { nodes: TNode[]; edges: TEdge[]; highlight: string; selected?: string; onSelect: (n: TNode | null) => void; theme: FlowTheme };

const KIND_LABEL: Record<string, string> = { service: "Services", proxy: "Proxies", database: "Databases", docker: "Docker", container: "Containers" };
const ORDER = ["proxy", "database", "service", "docker"];

const matches = (n: TNode, hl: string) => !hl || `${n.label} ${n.sub ?? ""}`.toLowerCase().includes(hl.toLowerCase());
const actOf = (theme: FlowTheme) => FLOW_THEMES.find((t) => t.id === theme)!.act;
const animated = (theme: FlowTheme) => theme !== "off" && !window.matchMedia?.("(prefers-reduced-motion: reduce)").matches;

/** A device drawing at a given width. */
function Mini({ n, w, selected }: { n: TNode; w: number; selected?: boolean }) {
  const d = deviceOf(n.kind);
  const pad = 10;
  const h = (w * (d.h + 2 * pad)) / (d.w + 2 * pad);
  return (
    <svg width={w} height={h} viewBox={`${-d.w / 2 - pad} ${-d.h / 2 - pad} ${d.w + 2 * pad} ${d.h + 2 * pad}`} style={{ display: "block", overflow: "visible" }}>
      <Device id={n.id} kind={n.kind} status={n.status} selected={selected} />
    </svg>
  );
}

function Led({ status }: { status: string }) {
  const c = LED_COLOR[status] ?? LED_COLOR.unknown;
  return <span style={{ width: 7, height: 7, borderRadius: 4, background: c, boxShadow: status === "offline" ? "none" : `0 0 6px ${c}`, flex: "none", animation: status === "critical" ? "ledcrit .8s ease-in-out infinite" : undefined }} />;
}

// ---------------------------------------------------------------- racks

export function RackView({ nodes, edges, highlight, selected, onSelect, theme }: Props) {
  const act = actOf(theme);
  const anim = animated(theme);
  const byId = useMemo(() => new Map(nodes.map((n) => [n.id, n])), [nodes]);
  const children = useMemo(() => {
    const m = new Map<string, TNode[]>();
    for (const e of edges) {
      if (e.kind === "network" || e.kind === "agent" || e.kind === "control") continue;
      const c = byId.get(e.to);
      if (!c) continue;
      if (!m.has(e.from)) m.set(e.from, []);
      if (!m.get(e.from)!.some((x) => x.id === c.id)) m.get(e.from)!.push(c);
    }
    return m;
  }, [edges, byId]);
  const control = nodes.filter((n) => n.kind === "desktop" || n.kind === "core" || n.kind === "ollama");
  const sev: Record<string, number> = { critical: 0, offline: 1, warning: 2, unknown: 3, ok: 4 };
  const servers = nodes.filter((n) => n.kind === "server").sort((a, b) => (sev[a.status] ?? 3) - (sev[b.status] ?? 3) || a.label.localeCompare(b.label));
  const networks = useMemo(() => {
    const m = new Map<string, Set<string>>();
    for (const e of edges) if (e.kind === "network" && e.label) {
      if (!m.has(e.label)) m.set(e.label, new Set());
      m.get(e.label)!.add(e.from).add(e.to);
    }
    return m;
  }, [edges]);

  const Row = ({ n, depth = 0 }: { n: TNode; depth?: number }) => {
    const kids = children.get(n.id) ?? [];
    const nets = [...networks.entries()].filter(([, ids]) => ids.has(n.id)).map(([k]) => k);
    return (
      <>
        <button className={"topo-row" + (selected === n.id ? " sel" : "")} style={{ paddingLeft: 10 + depth * 18, opacity: matches(n, highlight) ? 1 : 0.25 }} onClick={() => onSelect(n)} title={n.sub}>
          {depth > 0 && <span className="topo-branch" style={{ left: depth * 18 - 6 }} />}
          <Led status={n.status} />
          <span className="topo-row-name">{n.label}</span>
          {n.sub && <span className="topo-row-sub mono">{n.sub}</span>}
          {nets.map((x) => <span key={x} className="chip" style={{ fontSize: 10, padding: "0 6px" }}>net {x}</span>)}
        </button>
        {kids.map((k) => <Row key={k.id} n={k} depth={depth + 1} />)}
      </>
    );
  };

  return (
    <div className="topo-racks" style={{ ["--act" as any]: act }}>
      <svg width="0" height="0" style={{ position: "absolute" }}><defs><DeviceDefs /></defs></svg>
      <style>{DEVICE_CSS + RACK_CSS}</style>
      <div className="topo-control">
        {control.map((n) => (
          <button key={n.id} className={"topo-ctl" + (selected === n.id ? " sel" : "")} onClick={() => onSelect(n)} style={{ opacity: matches(n, highlight) ? 1 : 0.25 }}>
            <Mini n={n} w={n.kind === "core" ? 54 : 74} />
            <div style={{ minWidth: 0 }}>
              <div className="topo-ctl-name">{n.label}</div>
              {n.sub && <div className="topo-row-sub mono">{n.sub}</div>}
            </div>
          </button>
        ))}
      </div>
      {servers.length > 0 && (
        <div className="topo-bus">
          <div className="topo-bus-line" />
          {anim && <div className="topo-bus-pulse" />}
        </div>
      )}
      <div className="topo-rack-grid">
        {servers.map((s) => {
          const kids = children.get(s.id) ?? [];
          const off = s.status === "offline";
          const groups = ORDER.map((k) => [k, kids.filter((c) => c.kind === k)] as const).filter(([, l]) => l.length);
          const other = kids.filter((c) => !ORDER.includes(c.kind));
          return (
            <div key={s.id} className={"topo-rack" + (off ? " off" : "")} style={{ opacity: matches(s, highlight) || kids.some((k) => matches(k, highlight)) ? 1 : 0.35 }}>
              <div className="topo-drop">
                {anim && !off && <><span className="topo-pkt up" /><span className="topo-pkt down" /><span className="topo-pkt up late" /></>}
              </div>
              <button className={"topo-rack-head" + (selected === s.id ? " sel" : "")} onClick={() => onSelect(s)}>
                <Mini n={s} w={128} />
                <div style={{ minWidth: 0, textAlign: "left" }}>
                  <div className="row" style={{ gap: 6 }}><Led status={s.status} /><b className="ellipsis">{s.label}</b></div>
                  {s.sub && <div className="topo-row-sub mono ellipsis">{s.sub}</div>}
                  <div className="faint" style={{ fontSize: 11, marginTop: 2 }}>{s.status}{s.group ? ` · ${s.group}` : ""} · {kids.length} component{kids.length === 1 ? "" : "s"}</div>
                </div>
              </button>
              <div className="topo-rack-body">
                {groups.map(([k, list]) => (
                  <div key={k}>
                    <div className="topo-group">{KIND_LABEL[k]} <span className="faint">{list.length}</span></div>
                    {list.map((c) => <Row key={c.id} n={c} depth={0} />)}
                  </div>
                ))}
                {other.length > 0 && other.map((c) => <Row key={c.id} n={c} />)}
                {kids.length === 0 && <div className="faint" style={{ padding: "8px 10px", fontSize: 12 }}>Nothing discovered yet.</div>}
              </div>
            </div>
          );
        })}
      </div>
    </div>
  );
}

const RACK_CSS = `
.topo-racks{position:absolute;inset:0;overflow:auto;padding:22px 22px 40px}
.topo-control{display:flex;gap:14px;justify-content:center;flex-wrap:wrap}
.topo-ctl{display:flex;align-items:center;gap:10px;padding:8px 14px 8px 8px;border:1px solid var(--line);border-radius:12px;background:var(--surface);cursor:pointer;color:inherit;text-align:left}
.topo-ctl.sel,.topo-rack-head.sel,.topo-row.sel{outline:1.5px solid var(--accent);outline-offset:-1px}
.topo-ctl-name{font-weight:600;font-size:13px}
.topo-bus{position:relative;height:26px;margin:0 6%}
.topo-bus-line{position:absolute;left:0;right:0;top:12px;height:1px;background:linear-gradient(90deg,transparent,var(--act) 15%,var(--act) 85%,transparent);opacity:.55;box-shadow:0 0 8px var(--act)}
.topo-bus-pulse{position:absolute;top:10px;width:60px;height:5px;border-radius:3px;background:radial-gradient(closest-side,#fff,var(--act) 45%,transparent);animation:buspulse 2.6s linear infinite;filter:blur(.3px)}
@keyframes buspulse{from{left:0}to{left:calc(100% - 60px)}}
.topo-rack-grid{display:grid;grid-template-columns:repeat(auto-fill,minmax(300px,1fr));gap:18px;align-items:start}
.topo-rack{position:relative;border:1px solid var(--line);border-radius:14px;background:linear-gradient(180deg,var(--surface),var(--surface-2,var(--surface)));box-shadow:0 8px 24px rgba(0,0,0,.18)}
.topo-rack.off{border-style:dashed;border-color:var(--crit)}
.topo-drop{position:absolute;left:50%;top:-30px;width:1px;height:30px;background:var(--act);opacity:.6;box-shadow:0 0 6px var(--act)}
.topo-rack.off .topo-drop{background:var(--crit);box-shadow:none;opacity:.4}
.topo-pkt{position:absolute;left:-2px;width:5px;height:9px;border-radius:3px;background:radial-gradient(closest-side,#fff,var(--act));box-shadow:0 0 8px var(--act)}
.topo-pkt.up{animation:pktup 1.6s linear infinite}
.topo-pkt.up.late{animation-delay:.8s}
.topo-pkt.down{animation:pktdown 2.3s linear infinite .4s}
@keyframes pktup{from{top:30px;opacity:0}15%{opacity:1}to{top:-4px;opacity:0}}
@keyframes pktdown{from{top:-4px;opacity:0}15%{opacity:1}to{top:30px;opacity:0}}
.topo-rack-head{display:flex;align-items:center;gap:12px;width:100%;padding:12px;border:0;border-bottom:1px solid var(--line);background:transparent;color:inherit;cursor:pointer;border-radius:14px 14px 0 0}
.topo-rack-body{padding:6px 0 8px;max-height:360px;overflow:auto}
.topo-group{font-size:10.5px;letter-spacing:.08em;text-transform:uppercase;color:var(--text-3);padding:8px 12px 3px}
.topo-row{position:relative;display:flex;align-items:center;gap:8px;width:100%;border:0;background:transparent;color:inherit;padding:5px 12px;cursor:pointer;text-align:left;font-size:12.5px}
.topo-row:hover{background:var(--surface-2,rgba(127,127,127,.08))}
.topo-branch{position:absolute;top:0;width:8px;height:50%;border-left:1px solid var(--line-3,var(--line));border-bottom:1px solid var(--line-3,var(--line))}
.topo-row-name{font-weight:500;white-space:nowrap;overflow:hidden;text-overflow:ellipsis}
.topo-row-sub{font-size:11px;color:var(--text-3);white-space:nowrap;overflow:hidden;text-overflow:ellipsis}
@media (prefers-reduced-motion:reduce){.topo-pkt,.topo-bus-pulse{display:none}}
`;

// ---------------------------------------------------------------- tree

const COL = 222, ROW = 44, NODE_W = 182, NODE_H = 34;
const DEPTH: Record<string, number> = { desktop: 0, core: 1, ollama: 2, server: 2, service: 3, proxy: 3, database: 3, docker: 3, container: 4 };

export function TreeView({ nodes, edges, highlight, selected, onSelect, theme }: Props) {
  const act = actOf(theme);
  const anim = animated(theme);
  const layout = useMemo(() => {
    const byId = new Map(nodes.map((n) => [n.id, n]));
    const parent = new Map<string, string>();
    for (const e of edges) {
      if (e.kind === "network" || parent.has(e.to) || !byId.has(e.from) || !byId.has(e.to)) continue;
      parent.set(e.to, e.from);
    }
    const kids = new Map<string, TNode[]>();
    for (const n of nodes) {
      const p = parent.get(n.id);
      if (!p) continue;
      if (!kids.has(p)) kids.set(p, []);
      kids.get(p)!.push(n);
    }
    const rank = (n: TNode) => (n.kind === "ollama" ? 0 : 1);
    for (const l of kids.values()) l.sort((a, b) => rank(a) - rank(b) || (DEPTH[a.kind] ?? 4) - (DEPTH[b.kind] ?? 4) || a.label.localeCompare(b.label));
    const pos = new Map<string, { x: number; y: number }>();
    let next = 0;
    const place = (n: TNode, depth: number): number => {
      const ch = kids.get(n.id) ?? [];
      let y: number;
      if (!ch.length) y = next++ * ROW;
      else {
        const ys = ch.map((c) => place(c, depth + 1));
        y = (ys[0] + ys[ys.length - 1]) / 2;
      }
      pos.set(n.id, { x: depth * COL, y });
      return y;
    };
    const roots = nodes.filter((n) => !parent.has(n.id)).sort((a, b) => (DEPTH[a.kind] ?? 4) - (DEPTH[b.kind] ?? 4));
    for (const r of roots) {
      place(r, DEPTH[r.kind] ?? 0);
      next += 0.6;
    }
    const height = Math.max(1, next) * ROW + 40;
    const width = 4 * COL + NODE_W + 50;
    return { pos, parent, height, width };
  }, [nodes, edges]);

  const links = edges.filter((e) => e.kind !== "network" && layout.parent.get(e.to) === e.from);
  const nets = edges.filter((e) => e.kind === "network");
  const path = (a: { x: number; y: number }, b: { x: number; y: number }) => {
    const x1 = a.x + NODE_W, y1 = a.y + NODE_H / 2, x2 = b.x, y2 = b.y + NODE_H / 2, mx = (x1 + x2) / 2;
    return `M${x1},${y1} C${mx},${y1} ${mx},${y2} ${x2},${y2}`;
  };
  const statusOf = (id: string) => nodes.find((n) => n.id === id)?.status;
  return (
    <div style={{ position: "absolute", inset: 0, overflow: "auto", padding: "40px 22px 40px", ["--act" as any]: act }}>
      <style>{DEVICE_CSS + TREE_CSS}</style>
      <svg width={layout.width} height={layout.height} style={{ display: "block", overflow: "visible", margin: "0 auto" }}>
        <defs>
          <DeviceDefs />
          <filter id="treeglow" x="-50%" y="-50%" width="200%" height="200%"><feGaussianBlur stdDeviation="2" result="b" /><feMerge><feMergeNode in="b" /><feMergeNode in="SourceGraphic" /></feMerge></filter>
        </defs>
        {["Console", "NEXUS", "Servers & AI", "Services & Docker", "Containers"].map((t, i) => (
          <text key={t} x={i * COL} y={-18} className="tree-col">{t}</text>
        ))}
        {links.map((e, i) => {
          const a = layout.pos.get(e.from), b = layout.pos.get(e.to);
          if (!a || !b) return null;
          const off = statusOf(e.from) === "offline" || statusOf(e.to) === "offline";
          const d = path(a, b);
          const agent = e.kind === "agent" || e.kind === "control";
          return (
            <g key={i}>
              <path d={d} fill="none" stroke={off ? "var(--crit)" : act} strokeOpacity={off ? 0.45 : 0.14} strokeWidth={5} />
              <path d={d} fill="none" stroke={off ? "var(--crit)" : act} strokeOpacity={off ? 0.6 : 0.7} strokeWidth={off ? 1 : 0.9} strokeDasharray={off ? "4 4" : undefined} />
              {anim && !off && (
                <>
                  <circle r={1.8} fill="#fff" filter="url(#treeglow)" style={{ color: act }}>
                    <animateMotion dur={`${agent ? 1.6 : 2.6}s`} repeatCount="indefinite" path={d} begin={`${(i % 7) * 0.31}s`} />
                  </circle>
                  {agent && (
                    <circle r={1.5} fill={act} filter="url(#treeglow)">
                      <animateMotion dur="2.2s" repeatCount="indefinite" path={d} keyPoints="1;0" keyTimes="0;1" calcMode="linear" begin={`${(i % 5) * 0.4}s`} />
                    </circle>
                  )}
                </>
              )}
            </g>
          );
        })}
        {nets.map((e, i) => {
          const a = layout.pos.get(e.from), b = layout.pos.get(e.to);
          if (!a || !b) return null;
          const x = Math.max(a.x, b.x) + NODE_W, y1 = a.y + NODE_H / 2, y2 = b.y + NODE_H / 2;
          return <path key={"n" + i} d={`M${x},${y1} C${x + 40},${y1} ${x + 40},${y2} ${x},${y2}`} fill="none" stroke={act} strokeOpacity={0.5} strokeDasharray="2 3" strokeWidth={0.9} />;
        })}
        {nodes.map((n) => {
          const p = layout.pos.get(n.id);
          if (!p) return null;
          const dim = !matches(n, highlight);
          const sel = selected === n.id;
          const d = deviceOf(n.kind);
          const iconW = 34, k = iconW / (d.w + 8);
          return (
            <g key={n.id} transform={`translate(${p.x},${p.y})`} style={{ cursor: "pointer", opacity: dim ? 0.25 : 1 }} onClick={() => onSelect(n)}>
              <rect width={NODE_W} height={NODE_H} rx={8} className={"tree-node" + (sel ? " sel" : "") + (n.status === "offline" ? " off" : "")} />
              <g transform={`translate(${6 + iconW / 2},${NODE_H / 2}) scale(${k})`}><Device id={n.id} kind={n.kind} status={n.status} /></g>
              <circle cx={NODE_W - 10} cy={NODE_H / 2} r={3} fill={LED_COLOR[n.status] ?? LED_COLOR.unknown} filter={n.status === "offline" ? undefined : "url(#treeglow)"} />
              <text x={iconW + 12} y={n.sub ? 14 : 21} className="tree-name">{n.label.length > 18 ? n.label.slice(0, 17) + "…" : n.label}</text>
              {n.sub && <text x={iconW + 12} y={27} className="tree-sub">{n.sub.length > 22 ? n.sub.slice(0, 21) + "…" : n.sub}</text>}
              <title>{`${n.label}${n.sub ? " · " + n.sub : ""} · ${n.status}`}</title>
            </g>
          );
        })}
      </svg>
    </div>
  );
}

const TREE_CSS = `
.tree-col{font:600 10.5px var(--font-ui);letter-spacing:.08em;text-transform:uppercase;fill:var(--text-3)}
.tree-node{fill:var(--surface);stroke:var(--line);stroke-width:1}
.tree-node.sel{stroke:var(--accent);stroke-width:1.6}
.tree-node.off{stroke:var(--crit);stroke-dasharray:4 3}
.tree-name{font:600 12px var(--font-ui);fill:var(--text)}
.tree-sub{font:10px var(--font-mono);fill:var(--text-3)}
`;

export const TOPO_LAYOUTS = [
  { id: "racks", label: "Racks", desc: "One card per server with everything that runs on it" },
  { id: "tree", label: "Tree", desc: "Left-to-right hierarchy without crossing lines" },
  { id: "graph", label: "Graph", desc: "Free-form graph you can drag" },
] as const;
export type TopoLayout = (typeof TOPO_LAYOUTS)[number]["id"];

export default React;
