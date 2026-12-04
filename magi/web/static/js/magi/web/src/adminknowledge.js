import { jsx as _jsx, jsxs as _jsxs } from "solid-js/h/jsx-runtime";
// The knowledge graph of all people, for an operator (decision record
// 0022). The server checks the role of the caller on each call and logs it.
import { createSignal, untrack } from "solid-js";
import { For, Show } from "./flow.js";
import { magi, errText, time, shortDay, who, store } from "./api.js";
import { loadMermaid } from "./page.js";
// The kinds of the knowledge service (contracts/knowledge.csil).
const kinds = ["", "person", "place", "organization", "system", "calendar", "device", "account", "project", "thing"];
// owners gives the owners of a record: the name of a person who signed in,
// else the subject or group.
const owners = (os, names) => os.map((o) => names[o] || who(o)).join(", ");
export function AdminKnowledge() {
    const [entities, setEntities] = createSignal(null);
    const [names, setNames] = createSignal({});
    const [error, setError] = createSignal("");
    const [text, setText] = createSignal(store.get("magi.kg.text") ?? "");
    const [kind, setKind] = createSignal(store.get("magi.kg.kind") ?? "");
    const load = () => {
        // Untracked, as in the entity view: the body of a view must not
        // depend on its own signals.
        const [w, k] = untrack(() => [text(), kind()]);
        store.set("magi.kg.text", w || null);
        store.set("magi.kg.kind", k || null);
        magi.adminSearchKnowledge({ text: w || undefined, kind: k || undefined, limit: 100 }).then((r) => { setError(""); setNames(r.names); setEntities(r.entities); }, (e) => setError(errText(e)));
    };
    load();
    return _jsxs("section", { class: "page", children: [_jsx("a", { class: "back", href: "#/admin", children: "Admin" }), _jsx("h1", { children: "Knowledge graph" }), _jsx("p", { class: "lede", children: "The things, people, and places that Magi knows, for all people. With no words, the list shows the things that changed last." }), _jsxs("form", { class: "actions filters", onSubmit: (e) => { e.preventDefault(); load(); }, children: [_jsxs("label", { children: ["Words ", _jsx("input", { type: "search", value: text, onInput: (e) => setText(e.currentTarget.value), placeholder: "Longhouse, Corndogs, Rivera" })] }), _jsxs("label", { children: ["Kind ", _jsx("select", { value: kind, onChange: (e) => { setKind(e.currentTarget.value); load(); }, children: _jsx(For, { each: kinds, children: (k) => _jsx("option", { value: k, children: k || "All kinds" }) }) })] }), _jsx("button", { type: "submit", children: "Search" })] }), _jsx(Show, { when: error, children: _jsxs("p", { class: "error", children: ["Could not read the knowledge: ", error] }) }), _jsx(Show, { when: entities, fallback: _jsx(Show, { when: () => !error(), children: _jsx("p", { class: "quiet", children: "Loading." }) }), children: _jsx(Show, { when: () => entities().length, fallback: _jsx("p", { class: "empty", children: "Nothing matches these words and kind." }), children: _jsx("ul", { class: "task-list", children: _jsx(For, { each: () => entities(), children: (e) => _jsx("li", { children: _jsxs("a", { href: "#/admin-entity/" + encodeURIComponent(e.id), children: [_jsx("span", { class: "task-title", children: e.label }), _jsx("span", { class: "quiet", children: e.kind }), _jsx("span", { class: "quiet", children: owners(e.owners, names()) }), _jsxs("span", { class: "quiet", children: [time(e.updatedMs), " on ", shortDay(e.updatedMs)] })] }) }) }) }) }) })] });
}
// diagram is a mermaid graph of the links: one node for each entity, one
// edge for each fact between two entities. The labels are text in quotes;
// mermaid runs with securityLevel "strict".
function diagram(r) {
    const q = (s) => '"' + s.replace(/["#<>]/g, (c) => "#" + c.charCodeAt(0) + ";").slice(0, 60) + '"';
    const ids = new Map();
    const node = (id) => { if (!ids.has(id))
        ids.set(id, "n" + ids.size); return ids.get(id); };
    const lines = ["graph LR"];
    const label = new Map([[r.entity.id, r.entity.label], ...r.neighbors.map((e) => [e.id, e.label])]);
    lines.push(`  ${node(r.entity.id)}[${q(r.entity.label)}]`, `  style ${node(r.entity.id)} stroke-width:3px`);
    for (const e of r.neighbors)
        lines.push(`  ${node(e.id)}[${q(e.label)}]`);
    for (const f of r.links.slice(0, 80)) {
        if (!f.object || !label.has(f.subject) || !label.has(f.object))
            continue;
        lines.push(`  ${node(f.subject)} -->|${q(f.relation)}| ${node(f.object)}`);
    }
    return lines.join("\n");
}
let seq = 0;
async function draw(box, code) {
    box.textContent = "Drawing the graph.";
    try {
        const m = await loadMermaid();
        const { svg } = await m.render("magi-kg-" + ++seq, code);
        // securityLevel "strict" makes mermaid sanitize the SVG.
        box.innerHTML = svg;
    }
    catch (e) {
        box.textContent = "Could not draw the graph: " + errText(e);
    }
}
export function AdminEntityView(props) {
    const [r, setR] = createSignal(null);
    const [error, setError] = createSignal("");
    const [depth, setDepth] = createSignal(Number(store.get("magi.kg.depth") ?? "1") || 1);
    let box;
    // The view is made in a reactive scope (the route): a signal that the
    // body reads makes the view again, and each new view loads again. So the
    // body reads its signals untracked, and the graph is drawn after a load.
    const load = () => magi.adminKnowledgeEntity({ id: props.id, depth: untrack(depth) }).then((v) => { setError(""); setR(v); if (box)
        draw(box, diagram(v)); }, (e) => setError(errText(e)));
    load();
    const other = (f) => f.object
        ? _jsx("a", { href: "#/admin-entity/" + encodeURIComponent(f.object), children: f.objectLabel ?? f.object })
        : _jsx("span", { children: f.value ?? "" });
    const subject = (f) => _jsx("a", { href: "#/admin-entity/" + encodeURIComponent(f.subject), children: f.subjectLabel });
    return _jsxs("section", { class: "page", children: [_jsx("a", { class: "back", href: "#/admin-knowledge", children: "Knowledge graph" }), _jsx(Show, { when: error, children: _jsxs("p", { class: "error", children: ["Could not read the entity: ", error] }) }), _jsxs(Show, { when: r, fallback: _jsx(Show, { when: () => !error(), children: _jsx("p", { class: "quiet", children: "Loading." }) }), children: [_jsx("h1", { children: () => r().entity.label }), _jsx("p", { class: "lede", children: () => {
                            const e = r().entity;
                            return [e.kind, e.summary, e.aliases.length ? "also " + e.aliases.join(", ") : "", "owners: " + owners(e.owners, r().names)]
                                .filter(Boolean).join(". ") + ".";
                        } })] }), _jsx("form", { class: "actions filters", onSubmit: (e) => e.preventDefault(), children: _jsxs("label", { children: ["Depth ", _jsx("select", { value: () => String(depth()), onChange: (e) => {
                                setDepth(Number(e.currentTarget.value));
                                store.set("magi.kg.depth", e.currentTarget.value);
                                load();
                            }, children: _jsx(For, { each: ["1", "2", "3"], children: (d) => _jsx("option", { value: d, children: d }) }) })] }) }), _jsx("div", { class: "page-body kg-graph", ref: (e) => { box = e; } }), _jsxs(Show, { when: r, children: [_jsx("h2", { children: "Facts" }), _jsx(Show, { when: () => r().facts.length, fallback: _jsx("p", { class: "empty", children: "No fact names this entity." }), children: _jsx("div", { class: "page-body", children: _jsx("div", { class: "table-wrap", children: _jsxs("table", { class: "run-data kg-facts", children: [_jsx("thead", { children: _jsxs("tr", { children: [_jsx("th", { children: "Subject" }), _jsx("th", { children: "Relation" }), _jsx("th", { children: "Object or value" }), _jsx("th", { children: "State" }), _jsx("th", { children: "Owners" }), _jsx("th", { children: "Since" })] }) }), _jsx("tbody", { children: _jsx(For, { each: () => r().facts, children: (f) => _jsxs("tr", { children: [_jsx("td", { children: subject(f) }), _jsx("td", { children: f.relation }), _jsx("td", { children: other(f) }), _jsx("td", { children: f.status }), _jsx("td", { children: owners(f.owners, r().names) }), _jsx("td", { children: shortDay(f.validFromMs ?? f.createdMs) })] }) }) })] }) }) }) }), _jsx("h2", { children: "Linked things" }), _jsx(Show, { when: () => r().neighbors.length, fallback: _jsx("p", { class: "empty", children: "No fact links this entity to another one." }), children: _jsx("ul", { class: "task-list", children: _jsx(For, { each: () => r().neighbors, children: (e) => _jsx("li", { children: _jsxs("a", { href: "#/admin-entity/" + encodeURIComponent(e.id), children: [_jsx("span", { class: "task-title", children: e.label }), _jsx("span", { class: "quiet", children: e.kind }), _jsx("span", { class: "quiet", children: owners(e.owners, r().names) })] }) }) }) }) })] })] });
}
