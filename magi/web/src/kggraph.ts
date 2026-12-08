// The graph of an entity and its neighbors in the knowledge admin view. It
// replaces mermaid there: mermaid is 3.5 MB and lays out slowly at 100
// nodes. The layout is radial: the entity is in the middle, and each depth
// of links is a ring around it. The labels point away from the middle, so
// that the labels of one ring do not cover each other. The text of a label
// goes into SVG text nodes (textContent), never into markup.

export type GraphNode = { id: string; label: string };
export type GraphLink = { subject: string; object: string; relation: string };
export type Placed = GraphNode & { x: number; y: number; depth: number; angle: number; text: string };

const svgNS = "http://www.w3.org/2000/svg";
const font = 11;        // px, the labels of the nodes
const maxChars = 28;    // a longer label is cut; the title has all of it
const gap = 18;         // px between two nodes of a ring
const relationsUpTo = 30; // more links have their relation only in the title

const cut = (s: string) => (s.length > maxChars ? s.slice(0, maxChars - 1) + "…" : s);
// width estimates the width of a label: no layout pass of the browser.
const width = (s: string) => s.length * font * 0.6 + 6;

// layout gives the place of each node: the center at (0, 0), the others on
// a ring for their depth (the count of links from the center). A node that
// the links do not reach is on one more ring. In a ring, the nodes are in
// the order of their parents, so that the links of one parent stay close.
export function layout(center: GraphNode, nodes: GraphNode[], links: GraphLink[]): { placed: Placed[]; radius: number } {
  const byId = new Map<string, GraphNode>([[center.id, center]]);
  for (const n of nodes) if (!byId.has(n.id)) byId.set(n.id, n);
  const next = new Map<string, string[]>();
  for (const l of links) {
    if (l.subject === l.object || !byId.has(l.subject) || !byId.has(l.object)) continue;
    for (const [a, b] of [[l.subject, l.object], [l.object, l.subject]]) {
      if (!next.has(a)) next.set(a, []);
      next.get(a)!.push(b);
    }
  }
  const depth = new Map<string, number>([[center.id, 0]]);
  const parent = new Map<string, string>();
  const queue = [center.id];
  for (let i = 0; i < queue.length; i++) {
    for (const b of next.get(queue[i]) ?? []) {
      if (depth.has(b)) continue;
      depth.set(b, depth.get(queue[i])! + 1);
      parent.set(b, queue[i]);
      queue.push(b);
    }
  }
  const far = Math.max(0, ...depth.values()) + 1;
  for (const id of byId.keys()) if (!depth.has(id)) { depth.set(id, far); queue.push(id); }

  const rings: string[][] = [];
  for (const id of queue) (rings[depth.get(id)!] ??= []).push(id);
  const placed = new Map<string, Placed>();
  const c = byId.get(center.id)!;
  placed.set(c.id, { ...c, x: 0, y: 0, depth: 0, angle: -Math.PI / 2, text: cut(c.label) });
  // The first ring leaves room for the label of the center, under it.
  let radius = Math.max(110, width(cut(c.label)) / 2 + 40);
  let labels = 0;
  for (let d = 1; d < rings.length; d++) {
    const ring = rings[d] ?? [];
    if (!ring.length) continue;
    const order = (id: string) => placed.get(parent.get(id) ?? "")?.angle ?? Infinity;
    ring.sort((a, b) => order(a) - order(b));
    radius = Math.max(d === 1 ? radius : radius + labels + 40, (ring.length * gap) / (2 * Math.PI));
    labels = 0;
    ring.forEach((id, i) => {
      const n = byId.get(id)!;
      const angle = -Math.PI / 2 + (2 * Math.PI * i) / ring.length;
      const text = cut(n.label);
      labels = Math.max(labels, width(text));
      placed.set(id, { ...n, x: radius * Math.cos(angle), y: radius * Math.sin(angle), depth: d, angle, text });
    });
  }
  return { placed: [...placed.values()], radius: radius + labels + 16 };
}

function el<K extends keyof SVGElementTagNameMap>(tag: K, attrs: Record<string, string | number>, text?: string): SVGElementTagNameMap[K] {
  const e = document.createElementNS(svgNS, tag);
  for (const [k, v] of Object.entries(attrs)) e.setAttribute(k, String(v));
  if (text !== undefined) e.textContent = text;
  return e;
}

let seq = 0;

// drawGraph makes the SVG of the graph. Each node is a link to its entity
// page; the links are in the tab order, the center first.
export function drawGraph(center: GraphNode, nodes: GraphNode[], links: GraphLink[]): SVGSVGElement {
  const { placed, radius } = layout(center, nodes, links);
  const at = new Map(placed.map((p) => [p.id, p]));
  const half = Math.ceil(Math.max(radius, width(at.get(center.id)!.text) / 2 + 16));
  const svg = el("svg", {
    class: "kg-svg", width: 2 * half, height: 2 * half, viewBox: `${-half} ${-half} ${2 * half} ${2 * half}`,
    role: "group", "aria-label": `Links of ${center.label}`,
  });
  const arrow = "kg-arrow-" + ++seq;
  const defs = el("defs", {});
  const marker = el("marker", { id: arrow, viewBox: "0 0 10 10", refX: 10, refY: 5, markerWidth: 7, markerHeight: 7, orient: "auto-start-reverse" });
  marker.append(el("path", { d: "M 0 0 L 10 5 L 0 10 z", class: "kg-arrow" }));
  defs.append(marker);
  svg.append(defs);

  const edges = el("g", { class: "kg-edges" });
  const relations = el("g", { class: "kg-relations" });
  const shown = links.filter((l) => l.subject !== l.object && at.has(l.subject) && at.has(l.object));
  for (const l of shown) {
    const a = at.get(l.subject)!, b = at.get(l.object)!;
    const dx = b.x - a.x, dy = b.y - a.y, len = Math.hypot(dx, dy) || 1;
    // The arrow ends at the edge of the circle of the object.
    const end = l.object === center.id ? 10 : 7;
    const line = el("line", { x1: a.x, y1: a.y, x2: b.x - (dx / len) * end, y2: b.y - (dy / len) * end, "marker-end": `url(#${arrow})` });
    line.append(el("title", {}, `${a.label} ${l.relation} ${b.label}`));
    edges.append(line);
    if (shown.length <= relationsUpTo) relations.append(el("text", { x: (a.x + b.x) / 2, y: (a.y + b.y) / 2, "text-anchor": "middle" }, l.relation));
  }
  svg.append(edges, relations);

  const nodesG = el("g", { class: "kg-nodes" });
  for (const p of placed) {
    const isCenter = p.id === center.id;
    const a = el("a", {
      href: "#/admin-entity/" + encodeURIComponent(p.id), tabindex: 0, class: isCenter ? "kg-node kg-center" : "kg-node",
      "aria-label": isCenter ? `${p.label} (this entity)` : p.label,
    });
    a.append(el("title", {}, p.label), el("circle", { cx: p.x, cy: p.y, r: isCenter ? 9 : 6 }));
    if (isCenter) {
      a.append(el("text", { x: 0, y: 26, "text-anchor": "middle" }, p.text));
    } else {
      // Away from the center; on the left half turned by 180 degrees, so
      // that no label is upside down.
      const left = Math.cos(p.angle) < 0;
      const deg = (p.angle * 180) / Math.PI + (left ? 180 : 0);
      const x = p.x + Math.cos(p.angle) * 10, y = p.y + Math.sin(p.angle) * 10;
      a.append(el("text", { x, y, "text-anchor": left ? "end" : "start", "dominant-baseline": "central", transform: `rotate(${deg.toFixed(2)} ${x.toFixed(1)} ${y.toFixed(1)})` }, p.text));
    }
    nodesG.append(a);
  }
  svg.append(nodesG);
  return svg;
}
