package web

import (
	"strings"
	"testing"
)

// kgGraphCase draws the graph of the knowledge admin view (src/kggraph.ts)
// with n nodes and m links on three depths: at the numbers of the task (100
// nodes, 150 links) and past them (200 nodes, 400 links). It checks the
// time, the links of the nodes, the keyboard focus, the mark of the
// center, labels that do not cover each other, a label with markup, and the
// colors of the light and the dark theme.
const kgGraphCase = `
import { drawGraph } from "/s/@/js/magi/web/src/kggraph.js";
const out = [];
const check = (ok, what) => out.push(ok ? "ok" : what);
document.body.textContent = "WAITING";
const css = document.createElement("link");
css.rel = "stylesheet";
css.href = "/s/@/style.css";
await new Promise((ok) => { css.onload = ok; document.head.append(css); });
// Outside the body: the test reads the text of the body.
const box = document.createElement("div");
document.documentElement.append(box);
const evil = "<img src=x onerror=window.bad=1>";
const graph = (n, m) => {
  const center = { id: "ent_c", label: "Magi <b>center</b>" };
  const nodes = [], links = [];
  for (let i = 1; i < n; i++) nodes.push({ id: "ent_" + i, label: i === 5 ? evil : "Thing number " + i + " with a long label of words" });
  // Depth 1: 19 nodes; depth 2 and 3: the others.
  const third = Math.floor((n - 20) / 2);
  for (let i = 1; i < n; i++) links.push({ subject: i < 20 ? "ent_c" : "ent_" + (i < 20 + third ? 1 + i % 19 : 20 + i % third), object: "ent_" + i, relation: "uses" });
  for (let k = 0; links.length < m; k++) {
    const a = 1 + (k * 7) % (n - 1), b = 1 + (k * 13 + 5) % (n - 1);
    if (a !== b) links.push({ subject: "ent_" + a, object: "ent_" + b, relation: "knows" });
  }
  return [center, nodes, links];
};
// quad is the corners of the box of a label on the screen, after its turn.
const quad = (t) => {
  const b = t.getBBox(), c = t.getScreenCTM();
  return [[b.x, b.y], [b.x + b.width, b.y], [b.x + b.width, b.y + b.height], [b.x, b.y + b.height]].map(([x, y]) => [c.a * x + c.c * y + c.e, c.b * x + c.d * y + c.f]);
};
// apart: an axis of one of the two boxes separates them.
const apart = (p, q) => {
  for (const poly of [p, q]) for (let i = 0; i < 4; i++) {
    const [x1, y1] = poly[i], [x2, y2] = poly[(i + 1) % 4], nx = y2 - y1, ny = x1 - x2;
    const a = p.map(([x, y]) => x * nx + y * ny), b = q.map(([x, y]) => x * nx + y * ny);
    if (Math.max(...a) <= Math.min(...b) || Math.max(...b) <= Math.min(...a)) return true;
  }
  return false;
};
for (const [n, m] of [[100, 150], [200, 400]]) {
  const [center, nodes, links] = graph(n, m);
  const t0 = performance.now();
  const svg = drawGraph(center, nodes, links);
  box.replaceChildren(svg);
  svg.getBoundingClientRect();
  const ms = performance.now() - t0;
  // A wall-clock limit: two checks share the runner, and 100 ms failed
  // under that load (dev, 2026-12-14). 2000 ms still catches a layout that
  // grows far too fast, until a limit that load cannot break replaces it.
  check(ms < 2000, n + " nodes: " + ms.toFixed(1) + " ms");
  const as = [...svg.querySelectorAll("a")];
  check(as.length === n, n + " nodes: " + as.length + " links to entities");
  check(svg.querySelectorAll("line").length === m, n + " nodes: " + svg.querySelectorAll("line").length + " lines");
  const ids = new Set(as.map((a) => a.getAttribute("href").replace("#/admin-entity/", "")));
  check(ids.size === n && ids.has("ent_c") && ids.has("ent_" + (n - 1)) && as.every((a) => a.getAttribute("href").startsWith("#/admin-entity/ent_")), "hrefs");
  check(as.every((a) => a.getAttribute("tabindex") === "0"), "tabindex");
  const c = svg.querySelectorAll("a.kg-center");
  check(c.length === 1 && c[0].getAttribute("href") === "#/admin-entity/ent_c" && as[0] === c[0], "center: " + c.length);
  check(getComputedStyle(c[0].querySelector("circle")).fill !== getComputedStyle(as[1].querySelector("circle")).fill, "center color");
  as[3].focus();
  check(document.activeElement === as[3], "focus");
  check(!svg.querySelector("img, b") && window.bad === undefined && [...svg.querySelectorAll("a > title")].some((t) => t.textContent === evil), "markup in a label");
  const quads = [...svg.querySelectorAll("a text")].map(quad);
  let covered = 0;
  for (let i = 0; i < quads.length; i++) for (let j = i + 1; j < quads.length; j++) if (!apart(quads[i], quads[j])) covered++;
  check(covered === 0, n + " nodes: " + covered + " labels cover an other label");
}
const fill = (theme) => { document.documentElement.dataset.theme = theme; return getComputedStyle(box.querySelector("a text")).fill; };
const light = fill("light"), dark = fill("dark");
check(light === "rgb(31, 58, 95)" && dark === "rgb(227, 236, 247)", "theme colors: " + light + ", " + dark);
const bad = out.filter((x) => x !== "ok");
document.body.textContent = bad.length ? "FAIL " + bad.join("; ") : "PASS " + out.length;
`

func TestKnowledgeGraphInBrowser(t *testing.T) {
	if got := runInBrowser(t, kgGraphCase); !strings.HasPrefix(got, "PASS") {
		t.Fatalf("knowledge graph: %s", got)
	} else {
		t.Log(got)
	}
}
