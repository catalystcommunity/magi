// The admin views: what an operator sees. The run views check the role of the
// caller on the server again; the Admin tab only shows the links.
import { createSignal } from "solid-js";
import { For, Show } from "./flow.ts";
import type { RunnerInfo, AdminRunSummary, AdminRun, AdminTurnLogResponse, TaskOutput, TaskDiff, AdminInferenceHost, AdminInferenceStatus, AdminInferenceGpu, AdminModelFile, AdminInferenceEngine, AdminInferenceDownload, AdminPlacedModel, AdminModelHost, AdminPlacement, AdminRolePlacement, AdminPlacementMove, AdminPlacementIncident } from "../../../clients/typescript/magi/types.gen.ts";
import { magi, errText, time, shortDay, who, fail, store, RpcError } from "./api.ts";
import { Status, Steps } from "./tasks.tsx";

export function Admin() {
  const [runners, setRunners] = createSignal<RunnerInfo[] | null>(null);
  const [release, setRelease] = createSignal("");
  const [error, setError] = createSignal("");
  magi.listRunners({}).then((r) => { setRunners(r.runners); setRelease(r.release ?? ""); },
    (e) => setError(errText(e)));
  return <section class="page">
    <h1>Admin</h1>
    <p class="lede">The state of this Magi. The run views check the role of the caller on the server; the runner list is open to every signed-in person.</p>
    <h2>Runs</h2>
    <p><a href="#/admin-runs">Runs</a>: the runs of all people, with their steps and outputs.</p>
    <h2>Knowledge</h2>
    <p><a href="#/admin-knowledge">Knowledge graph</a>: what Magi knows for all people, with the facts and links of each thing.</p>
    <h2>Inference hosts</h2>
    <p><a href="#/admin-hosts">Inference hosts</a>: the GPUs, the engines, and the model files of each host, and the hosts of each model.</p>
    <h2>Runners</h2>
    <Show when={error}><p class="error">Could not read the runners: {error}</p></Show>
    <Show when={() => release()}><p class="quiet">Runner release {() => release()}.</p></Show>
    <Show when={runners} fallback={<Show when={() => !error()}><p class="quiet">Loading.</p></Show>}>
      <Show when={() => runners()!.length} fallback={<p class="empty">No runner is connected.</p>}>
        <div class="page-body"><div class="table-wrap"><table>
          <thead><tr><th>Name</th><th>Version</th><th>Platform</th><th>State</th><th>Seen</th><th>Update</th></tr></thead>
          <tbody>
            <For each={() => runners()!}>{(r: RunnerInfo) =>
              <tr>
                <td>{r.name}</td>
                <td>{r.version}</td>
                <td>{r.os}/{r.arch}</td>
                <td>{r.busy ? "Busy" : "Idle"}{r.status ? " (" + r.status + ")" : ""}</td>
                <td>{time(r.seenMs)} on {shortDay(r.seenMs)}</td>
                <td>{r.updateError ?? ""}</td>
              </tr>}
            </For>
          </tbody>
        </table></div></div>
      </Show>
    </Show>
  </section>;
}

// The kinds of runs that the workflow service knows, and the states that a
// run can have. The server checks both again.
const kinds = ["", "code-change", "investigation", "persona-turn", "todo"];
const states = ["", "running", "waiting", "succeeded", "failed", "cancelled"];

// All runs of all people. The workflow service returns them newest first.
export function AdminRuns() {
  const [runs, setRuns] = createSignal<AdminRunSummary[] | null>(null);
  const [error, setError] = createSignal("");
  const [kind, setKind] = createSignal(store.get("magi.runs.kind") ?? "");
  const [state, setState] = createSignal(store.get("magi.runs.state") ?? "");
  const load = () => magi.adminListRuns({ definition: kind() || undefined, status: state() || undefined }).then(
    (r) => { setError(""); setRuns(r.runs); }, (e) => setError(errText(e)));
  load();
  // The filters stay for the next visit, as the persona does.
  const pick = (what: string, set: (v: string) => void, v: string) => { set(v); store.set("magi.runs." + what, v || null); load(); };
  return <section class="page">
    <a class="back" href="#/admin">Admin</a>
    <h1>Runs</h1>
    <p class="lede">The runs of all people. Select a kind or a state to narrow the list.</p>
    <form class="actions filters" onSubmit={(e) => e.preventDefault()}>
      <label>Kind <select value={kind} onChange={(e) => pick("kind", setKind, e.currentTarget.value)}>
        <For each={kinds}>{(k: string) => <option value={k}>{k || "All kinds"}</option>}</For>
      </select></label>
      <label>State <select value={state} onChange={(e) => pick("state", setState, e.currentTarget.value)}>
        <For each={states}>{(s: string) => <option value={s}>{s || "All states"}</option>}</For>
      </select></label>
    </form>
    <Show when={error}><p class="error">Could not read the runs: {error}</p></Show>
    <Show when={runs} fallback={<Show when={() => !error()}><p class="quiet">Loading.</p></Show>}>
      <Show when={() => runs()!.length} fallback={<p class="empty">No run has this kind and state.</p>}>
        <ul class="task-list">
          <For each={() => runs()!}>{(r: AdminRunSummary) =>
            <li><a href={"#/admin-run/" + encodeURIComponent(r.id)}>
              <Status s={r.status} />
              <span class="task-title">{r.title || r.id}</span>
              <span class="quiet">{who(r.owner)}</span>
              <span class="quiet">{time(r.updatedMs)} on {shortDay(r.updatedMs)}</span>
            </a></li>}
          </For>
        </ul>
      </Show>
    </Show>
  </section>;
}

// One run of any person: the summary, the steps, the run data, and the
// outputs that the run made.
export function AdminRunView(props: { id: string }) {
  const [run, setRun] = createSignal<AdminRun | null>(null);
  const [error, setError] = createSignal("");
  const [text, setText] = createSignal<string | null>(null);
  // The knowledge context of the turn log; undefined when no turn log shows.
  const [uses, setUses] = createSignal<KnowledgeUse[] | null | undefined>(undefined);
  const load = () => magi.adminGetRun({ id: props.id }).then(setRun, (e) => setError(errText(e)));
  load();
  // A 404 means that this run has no such output; the other errors are real.
  const show = (label: string) => (e: unknown) => {
    if (e instanceof RpcError && e.code === 404) { setText(`The run has no ${label}.`); return; }
    fail(`Could not read the ${label}`)(e);
  };
  const output = (name: string, label: string) => magi.adminGetRunOutput({ id: props.id, name }).then(
    (o: TaskOutput) => { setUses(undefined); setText(o.text); }, show(label));
  const change = () => magi.adminGetRunDiff({ id: props.id }).then((d: TaskDiff) => { setUses(undefined); setText(d.patch); }, show("change"));
  // The turn log is on the message of the person that the turn answered.
  const turnLog = (message: string) => magi.adminTurnLog({ message }).then((t: AdminTurnLogResponse) => {
    if (!t.log) { setUses(undefined); setText("The message has no turn log."); return; }
    let log: { context?: KnowledgeUse[] | null };
    try { log = JSON.parse(t.log); } catch { setUses(undefined); setText(t.log); return; }
    setUses(log.context ?? null);
    setText(JSON.stringify(log, null, 2));
  }, fail("Could not read the turn log"));
  return <section class="page">
    <a class="back" href="#/admin-runs">All runs</a>
    <Show when={error}><p class="error">Could not read the run: {error}</p></Show>
    <Show when={run}>{(r: () => AdminRun) => <>
      <div class="page-head"><h1>{() => r().summary.title || r().summary.id}</h1><Status s={r().summary.status} /></div>
      <p class="quiet">{() => `${r().summary.definition} of ${who(r().summary.owner)}. ` +
        (r().summary.currentStep ? `Step ${r().summary.currentStep}. ` : "") + `Changed ${time(r().summary.updatedMs)} on ${shortDay(r().summary.updatedMs)}.`}</p>
      {() => r().summary.error ? <p class="error">{r().summary.error}</p> : ""}
      <Steps steps={() => r().steps} />
      <details><summary>Run data</summary>
        <table class="run-data">
          <tbody><For each={() => Object.keys(r().vars).sort()}>{(k: string) =>
            <tr><th>{k}</th><td><pre>{() => r().vars[k]}</pre></td></tr>}
          </For></tbody>
        </table>
      </details>
      <div class="actions">
        <button onClick={() => output("check.output", "check output")}>Check output</button>
        <button onClick={() => output("apprentice.transcript", "transcript")}>Transcript</button>
        <button onClick={change}>Change</button>
        {() => r().summary.definition === "persona-turn" && r().vars.utterance ?
          <button onClick={() => turnLog(r().vars.utterance)}>Turn log</button> : ""}
        <button onClick={load}>Refresh</button>
      </div>
      {() => uses() === undefined ? "" : turnContext(uses())}
      <Show when={() => text() !== null}><pre class="output">{() => text()}</pre></Show>
    </>}</Show>
  </section>;
}

// KnowledgeUse is an entry of the field "context" of a turn log: the
// records that a knowledge context put into the prompt of the turn
// (magi/compose/knowledge.go, knowledgeUse).
interface KnowledgeUse {
  query: string;
  records: { id: string; type: string; kind: string; label: string; score?: number }[];
  chars: number;
}

// turnContext shows the records of each knowledge context of a turn as a
// short list: label, kind, and score. The last entry is the one in the
// prompt. A log from before the field (null) and a turn that did not search
// (an empty list) say so.
function turnContext(uses: KnowledgeUse[] | null | undefined) {
  if (!uses) return <p class="quiet turn-context">The turn log does not name the records of the turn.</p>;
  if (!uses.length) return <p class="quiet turn-context">The turn did not search the records.</p>;
  return <div class="turn-context">
    <h2>Records in the prompt</h2>
    <For each={uses}>{(u: KnowledgeUse, i: () => number) => <>
      <p class="quiet">{`${i() < uses.length - 1 ? "Before the notes" : "In the prompt"}: the search for "${u.query}", ${u.chars} characters.`}</p>
      {u.records.length ? <ul>
        <For each={u.records}>{(rec) =>
          <li>{rec.label} <span class="quiet">{rec.kind + (rec.score !== undefined ? `, score ${rec.score.toFixed(2)}` : "")}</span></li>}
        </For>
      </ul> : <p class="quiet">Nothing found.</p>}
    </>}</For>
  </div>;
}

// The inference hosts and their reports (decision record 0016). Magi asks
// each host that connected to it since it started, and waits 3 s for each.
export function AdminHosts() {
  const [hosts, setHosts] = createSignal<AdminInferenceHost[] | null>(null);
  const [models, setModels] = createSignal<AdminPlacedModel[]>([]);
  const [placement, setPlacement] = createSignal<AdminPlacement>({ roles: [], moves: [], incidents: [] });
  const [release, setRelease] = createSignal("");
  const [error, setError] = createSignal("");
  const load = () => magi.adminInferenceHosts({}).then(
    (r) => { setError(""); setHosts(r.hosts); setModels(r.models); setPlacement(r.placement); setRelease(r.release ?? ""); }, (e) => setError(errText(e)));
  load();
  return <section class="page">
    <a class="back" href="#/admin">Admin</a>
    <h1>Inference hosts</h1>
    <p class="lede">The hosts that connected to this Magi since it started: their GPUs, their engines, and the model files on their disks. A host that does not answer in 3 seconds shows its error. Under the hosts: the placement of the roles, and the hosts of each model.</p>
    <div class="actions"><button onClick={load}>Refresh</button></div>
    <Show when={release}><p>The hosts must run release {release}. A host with a different version updates itself when no request is in flight.</p></Show>
    <Show when={error}><p class="error">Could not read the hosts: {error}</p></Show>
    <Show when={hosts} fallback={<Show when={() => !error()}><p class="quiet">Loading.</p></Show>}>
      <Show when={() => hosts()!.length} fallback={<p class="empty">No inference host connected since Magi started.</p>}>
        <For each={() => hosts()!}>{(h: AdminInferenceHost) => <HostReport h={h} />}</For>
      </Show>
      {placedRoles(placement)}
      <Show when={() => models().length}>{placedModels(models)}</Show>
    </Show>
  </section>;
}

// placedRoles shows the last round of the placement controller: the
// model and the host of each role, the last moves, and the incidents.
function placedRoles(p: () => AdminPlacement) {
  return <section class="page-body">
    <h2>Placement</h2>
    <p class="quiet">{() => p().atMs !== undefined
      ? `Magi places the model of each role on the hosts, the most important role first. Last round at ${time(p().atMs!)}.`
      : "The placement controller did not run yet."}</p>
    <Show when={() => p().roles.length}>
      <div class="table-wrap"><table>
        <thead><tr><th>Role</th><th>Importance</th><th>State</th><th>Model</th><th>Host</th><th>Reason</th></tr></thead>
        <tbody><For each={() => p().roles}>{(r: AdminRolePlacement) =>
          <tr>
            <td>{r.role}</td>
            <td>{String(r.importance)}</td>
            <td>{roleState(r.state)}</td>
            <td>{r.model ?? ""}</td>
            <td>{r.host ?? ""}</td>
            <td>{r.reason ?? ""}</td>
          </tr>}
        </For></tbody>
      </table></div>
    </Show>
    <Show when={() => p().moves.length}>
      <h3>Last moves</h3>
      <div class="table-wrap"><table>
        <thead><tr><th>Time</th><th>Role</th><th>Model</th><th>Host</th><th>Reason</th></tr></thead>
        <tbody><For each={() => p().moves}>{(m: AdminPlacementMove) =>
          <tr>
            <td>{time(m.atMs)}</td>
            <td>{m.role}</td>
            <td>{m.model}</td>
            <td>{m.host}</td>
            <td>{m.reason + (m.error ? `; failed: ${m.error}` : "")}</td>
          </tr>}
        </For></tbody>
      </table></div>
    </Show>
    <Show when={() => p().incidents.length}>
      <h3>Incidents</h3>
      <ul>
        <For each={() => p().incidents}>{(i: AdminPlacementIncident) =>
          <li>
            <span>{`${time(i.sinceMs)} ${i.subject}: ${i.message} `}</span>
            <span class="quiet">{(i.endedMs !== undefined ? `Ended at ${time(i.endedMs)}. ` : "Open. ") +
              (i.repair.length ? `Repair: ${i.repair.join("; ")}.` : "Repair: none yet.")}</span>
          </li>}
        </For>
      </ul>
    </Show>
  </section>;
}

// roleState tells the state of a role in the placement.
function roleState(state: string): string {
  switch (state) {
    case "ready": return "Loaded";
    case "loading": return "Loading";
    case "waiting": return "Waits for the host";
    case "provider": return "A provider";
    case "on_demand": return "On request";
    case "none": return "No model";
  }
  return state;
}

// placedModels shows each model of the inference hosts with the hosts
// that have it loaded or that can load it. The models have no host in
// their names: Magi selects the host of each request.
function placedModels(models: () => AdminPlacedModel[]) {
  return <section class="page-body">
    <h2>Models</h2>
    <p class="quiet">The models of the catalog with no host. Magi sends a request to a host that has the model loaded, or loads it on a host with room.</p>
    <div class="table-wrap"><table>
      <thead><tr><th>Model</th><th>Engine</th><th>Pinned to</th><th>GPU memory</th><th>Hosts</th></tr></thead>
      <tbody><For each={models}>{(m: AdminPlacedModel) =>
        <tr>
          <td>{m.name + (m.enabled ? "" : " (off)")}</td>
          <td>{m.model}</td>
          <td>{m.pin ?? ""}</td>
          <td>{m.needMib !== undefined ? `${m.needMib} MiB` + (m.needMeasured === true ? " (measured)" : m.needMeasured === false ? " (set)" : "") : "?"}</td>
          <td>{m.hosts.length ? m.hosts.map(modelHost).join("; ") : "No host has an engine for it."}</td>
        </tr>}
      </For></tbody>
    </table></div>
  </section>;
}

// modelHost tells the state of a host for a model.
function modelHost(h: AdminModelHost): string {
  const free = h.freeMib !== undefined ? `, ${h.freeMib} MiB free` : "";
  switch (h.state) {
    case "ready": return `${h.name}: loaded, ${h.inFlight} in flight`;
    case "starting": return `${h.name}: loading`;
    case "room": return `${h.name}: can load${free}`;
    case "no_room": return `${h.name}: no room${free}`;
    case "busy": return `${h.name}: busy with the work of its owner`;
  }
  return `${h.name}: ${h.state}`;
}

function HostReport(props: { h: AdminInferenceHost }) {
  const h = props.h;
  return <section class="host page-body">
    <h2>{h.name}</h2>
    <p class="quiet">{(h.connected ? "Connected" : "Not connected") + `. Report at ${time(h.atMs)} on ${shortDay(h.atMs)}.`}</p>
    {h.error ? <p class="error">The host did not answer: {h.error}</p> : ""}
    {h.status ? <HostStatus st={h.status} /> : ""}
  </section>;
}

function HostStatus(props: { st: AdminInferenceStatus }) {
  const st = props.st;
  return <>
    <p>{`State ${st.state}` + (st.reason ? ` (${st.reason})` : "") + `. ${st.inFlight} requests in flight. ` +
      `Loaded: ${loadedModels(st.engines)}. ` +
      (st.version ? `Version ${st.version}.` : "Version unknown: the host program is from before the updates.")}</p>
    {st.updateError ? <p class="error">The last update failed: {st.updateError}</p> : ""}
    <h3>GPUs</h3>
    {st.gpus.length ? <ul class="gpus">
      <For each={st.gpus}>{(g: AdminInferenceGpu) =>
        <li>
          <span class="gpu-name">{g.name}</span>
          {g.totalMib ? <meter class="gpu-bar" min="0" max={g.totalMib} high={g.totalMib * 0.9} value={g.usedMib ?? 0} /> : ""}
          <span class="quiet">{gpuMemory(g)}</span>
        </li>}
      </For>
    </ul> : <p class="empty">The host reports no GPU.</p>}
    <h3>Engines</h3>
    <div class="table-wrap"><table>
      <thead><tr><th>Engine</th><th>State</th><th>GPU memory</th><th>In flight</th><th>Last use</th></tr></thead>
      <tbody><For each={st.engines}>{(e: AdminInferenceEngine) =>
        <tr>
          <td title={e.models.join(", ") + (e.port ? `, port ${e.port}` : "")}>{e.model}</td>
          <td>{engineState(e)}</td>
          <td>{e.usedMib !== undefined ? `${e.usedMib} MiB` : e.needMib !== undefined ? `needs ${e.needMib} MiB` : "?"}</td>
          <td>{String(e.inFlight)}</td>
          <td>{e.lastUsedMs ? time(e.lastUsedMs) : ""}</td>
        </tr>}
      </For></tbody>
    </table></div>
    {st.downloads.length ? <>
      <h3>Downloads</h3>
      <ul>
        <For each={st.downloads}>{(d: AdminInferenceDownload) =>
          <li>
            <span title={d.artifact}>{d.path}</span>
            <meter class="gpu-bar" min="0" max={d.total} value={d.done} />
            <span class="quiet">{`${size(d.done)} of ${size(d.total)}, for ${d.models.join(", ")}`}</span>
          </li>}
        </For>
      </ul>
    </> : ""}
    <h3>Model files</h3>
    {st.modelFiles.length ? <div class="table-wrap"><table>
      <thead><tr><th>File</th><th>Format</th><th>Size</th><th>SHA-256</th><th>Engines</th></tr></thead>
      <tbody><For each={st.modelFiles}>{(f: AdminModelFile) =>
        <tr>
          <td title={f.dir}>{f.path}</td>
          <td>{f.format}</td>
          <td>{size(f.size)}</td>
          <td title={f.sha256 ?? f.error ?? ""}>{f.sha256 ? f.sha256.slice(0, 12) : f.state === "error" ? "Error: " + (f.error ?? "") : "Hashing"}</td>
          <td>{f.engines.join(", ")}</td>
        </tr>}
      </For></tbody>
    </table></div> : <p class="empty">The host reports no model file.</p>}
  </>;
}

// loaded tells if an engine is loaded: it runs or it starts.
function loaded(e: AdminInferenceEngine): boolean {
  return e.state === "ready" || e.state === "starting";
}

// loadedModels gives the base models of the loaded engines, or "none".
function loadedModels(engines: AdminInferenceEngine[]): string {
  const out = engines.filter(loaded).map((e) => e.model);
  return out.length ? out.join(", ") : "none";
}

// engineState tells the state of an engine: a loaded engine with the end
// of its hold, an other engine with why it stopped.
function engineState(e: AdminInferenceEngine): string {
  if (!loaded(e)) {
    return "Not loaded" + (e.state === "stopping" ? ", stopping" : "") + (e.reason ? `: ${e.reason}` : "");
  }
  return `Loaded, ${e.state}` + (e.holdUntilMs ? `, hold until ${time(e.holdUntilMs)}` : "");
}

// gpuMemory tells the used and the total memory of a GPU, and its use. A
// value that the host cannot read is a question mark.
function gpuMemory(g: AdminInferenceGpu): string {
  const mib = (v?: number) => (v === undefined ? "?" : String(v));
  return `${mib(g.usedMib)} of ${mib(g.totalMib)} MiB used` + (g.util !== undefined ? `, ${g.util}% busy` : "");
}

// size gives a size in GiB, or in MiB below 1 GiB.
function size(n: number): string {
  return n >= 2 ** 30 ? (n / 2 ** 30).toFixed(1) + " GiB" : (n / 2 ** 20).toFixed(1) + " MiB";
}
