// The knowledge graph of all people, for an operator (decision record
// 0022). The server checks the role of the caller on each call and logs it.
import { createSignal, untrack } from "solid-js";
import { For, Show } from "./flow.ts";
import type { AdminEntity, AdminFact, AdminKnowledgeEntityResponse } from "../../../clients/typescript/magi/types.gen.ts";
import { magi, errText, time, shortDay, who, store } from "./api.ts";
import { loadMermaid } from "./page.tsx";

// The kinds of the knowledge service (contracts/knowledge.csil).
const kinds = ["", "person", "place", "organization", "system", "calendar", "device", "account", "project", "thing"];

// owners gives the owners of a record: the name of a person who signed in,
// else the subject or group.
const owners = (os: string[], names: Record<string, string>) => os.map((o) => names[o] || who(o)).join(", ");

export function AdminKnowledge() {
  const [entities, setEntities] = createSignal<AdminEntity[] | null>(null);
  const [names, setNames] = createSignal<Record<string, string>>({});
  const [error, setError] = createSignal("");
  const [text, setText] = createSignal(store.get("magi.kg.text") ?? "");
  const [kind, setKind] = createSignal(store.get("magi.kg.kind") ?? "");
  const load = () => {
    // Untracked, as in the entity view: the body of a view must not
    // depend on its own signals.
    const [w, k] = untrack(() => [text(), kind()]);
    store.set("magi.kg.text", w || null);
    store.set("magi.kg.kind", k || null);
    magi.adminSearchKnowledge({ text: w || undefined, kind: k || undefined, limit: 100 }).then(
      (r) => { setError(""); setNames(r.names); setEntities(r.entities); }, (e) => setError(errText(e)));
  };
  load();
  return <section class="page">
    <a class="back" href="#/admin">Admin</a>
    <h1>Knowledge graph</h1>
    <p class="lede">The things, people, and places that Magi knows, for all people. With no words, the list shows the things that changed last.</p>
    <form class="actions filters" onSubmit={(e) => { e.preventDefault(); load(); }}>
      <label>Words <input type="search" value={text} onInput={(e) => setText(e.currentTarget.value)} placeholder="Longhouse, Corndogs, Rivera" /></label>
      <label>Kind <select value={kind} onChange={(e) => { setKind(e.currentTarget.value); load(); }}>
        <For each={kinds}>{(k: string) => <option value={k}>{k || "All kinds"}</option>}</For>
      </select></label>
      <button type="submit">Search</button>
    </form>
    <Show when={error}><p class="error">Could not read the knowledge: {error}</p></Show>
    <Show when={entities} fallback={<Show when={() => !error()}><p class="quiet">Loading.</p></Show>}>
      <Show when={() => entities()!.length} fallback={<p class="empty">Nothing matches these words and kind.</p>}>
        <ul class="task-list">
          <For each={() => entities()!}>{(e: AdminEntity) =>
            <li><a href={"#/admin-entity/" + encodeURIComponent(e.id)}>
              <span class="task-title">{e.label}</span>
              <span class="quiet">{e.kind}</span>
              <span class="quiet">{owners(e.owners, names())}</span>
              <span class="quiet">{time(e.updatedMs)} on {shortDay(e.updatedMs)}</span>
            </a></li>}
          </For>
        </ul>
      </Show>
    </Show>
  </section>;
}

// diagram is a mermaid graph of the links: one node for each entity, one
// edge for each fact between two entities. The labels are text in quotes;
// mermaid runs with securityLevel "strict".
function diagram(r: AdminKnowledgeEntityResponse): string {
  const q = (s: string) => '"' + s.replace(/["#<>]/g, (c) => "#" + c.charCodeAt(0) + ";").slice(0, 60) + '"';
  const ids = new Map<string, string>();
  const node = (id: string) => { if (!ids.has(id)) ids.set(id, "n" + ids.size); return ids.get(id)!; };
  const lines = ["graph LR"];
  const label = new Map<string, string>([[r.entity.id, r.entity.label], ...r.neighbors.map((e): [string, string] => [e.id, e.label])]);
  lines.push(`  ${node(r.entity.id)}[${q(r.entity.label)}]`, `  style ${node(r.entity.id)} stroke-width:3px`);
  for (const e of r.neighbors) lines.push(`  ${node(e.id)}[${q(e.label)}]`);
  for (const f of r.links.slice(0, 80)) {
    if (!f.object || !label.has(f.subject) || !label.has(f.object)) continue;
    lines.push(`  ${node(f.subject)} -->|${q(f.relation)}| ${node(f.object)}`);
  }
  return lines.join("\n");
}

let seq = 0;
async function draw(box: HTMLElement, code: string) {
  box.textContent = "Drawing the graph.";
  try {
    const m = await loadMermaid();
    const { svg } = await m.render("magi-kg-" + ++seq, code);
    // securityLevel "strict" makes mermaid sanitize the SVG.
    box.innerHTML = svg;
  } catch (e) {
    box.textContent = "Could not draw the graph: " + errText(e);
  }
}

export function AdminEntityView(props: { id: string }) {
  const [r, setR] = createSignal<AdminKnowledgeEntityResponse | null>(null);
  const [error, setError] = createSignal("");
  const [depth, setDepth] = createSignal(Number(store.get("magi.kg.depth") ?? "1") || 1);
  let box: HTMLElement | undefined;
  // The view is made in a reactive scope (the route): a signal that the
  // body reads makes the view again, and each new view loads again. So the
  // body reads its signals untracked, and the graph is drawn after a load.
  const load = () => magi.adminKnowledgeEntity({ id: props.id, depth: untrack(depth) }).then(
    (v) => { setError(""); setR(v); if (box) draw(box, diagram(v)); }, (e) => setError(errText(e)));
  load();
  const other = (f: AdminFact) => f.object
    ? <a href={"#/admin-entity/" + encodeURIComponent(f.object)}>{f.objectLabel ?? f.object}</a>
    : <span>{f.value ?? ""}</span>;
  const subject = (f: AdminFact) => <a href={"#/admin-entity/" + encodeURIComponent(f.subject)}>{f.subjectLabel}</a>;
  return <section class="page">
    <a class="back" href="#/admin-knowledge">Knowledge graph</a>
    <Show when={error}><p class="error">Could not read the entity: {error}</p></Show>
    <Show when={r} fallback={<Show when={() => !error()}><p class="quiet">Loading.</p></Show>}>
      <h1>{() => r()!.entity.label}</h1>
      <p class="lede">{() => {
        const e = r()!.entity;
        return [e.kind, e.summary, e.aliases.length ? "also " + e.aliases.join(", ") : "", "owners: " + owners(e.owners, r()!.names)]
          .filter(Boolean).join(". ") + ".";
      }}</p>
    </Show>
    <form class="actions filters" onSubmit={(e) => e.preventDefault()}>
      <label>Depth <select value={() => String(depth())} onChange={(e) => {
        setDepth(Number(e.currentTarget.value)); store.set("magi.kg.depth", e.currentTarget.value); load();
      }}>
        <For each={["1", "2", "3"]}>{(d: string) => <option value={d}>{d}</option>}</For>
      </select></label>
    </form>
    <div class="page-body kg-graph" ref={(e: HTMLElement) => { box = e; }} />
    <Show when={r}>
      <h2>Facts</h2>
      <Show when={() => r()!.facts.length} fallback={<p class="empty">No fact names this entity.</p>}>
        <div class="page-body"><div class="table-wrap"><table class="run-data kg-facts">
          <thead><tr><th>Subject</th><th>Relation</th><th>Object or value</th><th>State</th><th>Owners</th><th>Since</th></tr></thead>
          <tbody>
            <For each={() => r()!.facts}>{(f: AdminFact) =>
              <tr>
                <td>{subject(f)}</td>
                <td>{f.relation}</td>
                <td>{other(f)}</td>
                <td>{f.status}</td>
                <td>{owners(f.owners, r()!.names)}</td>
                <td>{shortDay(f.validFromMs ?? f.createdMs)}</td>
              </tr>}
            </For>
          </tbody>
        </table></div></div>
      </Show>
      <h2>Linked things</h2>
      <Show when={() => r()!.neighbors.length} fallback={<p class="empty">No fact links this entity to another one.</p>}>
        <ul class="task-list">
          <For each={() => r()!.neighbors}>{(e: AdminEntity) =>
            <li><a href={"#/admin-entity/" + encodeURIComponent(e.id)}>
              <span class="task-title">{e.label}</span>
              <span class="quiet">{e.kind}</span>
              <span class="quiet">{owners(e.owners, r()!.names)}</span>
            </a></li>}
          </For>
        </ul>
      </Show>
    </Show>
  </section>;
}
