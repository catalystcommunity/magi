import { Fragment as _Fragment, jsx as _jsx, jsxs as _jsxs } from "solid-js/h/jsx-runtime";
// The admin views: what an operator sees. The run views check the role of the
// caller on the server again; the Admin tab only shows the links.
import { createSignal } from "solid-js";
import { For, Show } from "./flow.js";
import { magi, errText, time, shortDay, who, fail, store, RpcError } from "./api.js";
import { Status, Steps } from "./tasks.js";
export function Admin() {
    const [runners, setRunners] = createSignal(null);
    const [release, setRelease] = createSignal("");
    const [error, setError] = createSignal("");
    magi.listRunners({}).then((r) => { setRunners(r.runners); setRelease(r.release ?? ""); }, (e) => setError(errText(e)));
    return _jsxs("section", { class: "page", children: [_jsx("h1", { children: "Admin" }), _jsx("p", { class: "lede", children: "The state of this Magi. The run views check the role of the caller on the server; the runner list is open to every signed-in person." }), _jsx("h2", { children: "Runs" }), _jsxs("p", { children: [_jsx("a", { href: "#/admin-runs", children: "Runs" }), ": the runs of all people, with their steps and outputs."] }), _jsx("h2", { children: "Knowledge" }), _jsxs("p", { children: [_jsx("a", { href: "#/admin-knowledge", children: "Knowledge graph" }), ": what Magi knows for all people, with the facts and links of each thing."] }), _jsx("h2", { children: "Inference hosts" }), _jsxs("p", { children: [_jsx("a", { href: "#/admin-hosts", children: "Inference hosts" }), ": the GPUs, the engines, and the model files of each host, and the hosts of each model."] }), _jsx("h2", { children: "Runners" }), _jsx(Show, { when: error, children: _jsxs("p", { class: "error", children: ["Could not read the runners: ", error] }) }), _jsx(Show, { when: () => release(), children: _jsxs("p", { class: "quiet", children: ["Runner release ", () => release(), "."] }) }), _jsx(Show, { when: runners, fallback: _jsx(Show, { when: () => !error(), children: _jsx("p", { class: "quiet", children: "Loading." }) }), children: _jsx(Show, { when: () => runners().length, fallback: _jsx("p", { class: "empty", children: "No runner is connected." }), children: _jsx("div", { class: "page-body", children: _jsx("div", { class: "table-wrap", children: _jsxs("table", { children: [_jsx("thead", { children: _jsxs("tr", { children: [_jsx("th", { children: "Name" }), _jsx("th", { children: "Version" }), _jsx("th", { children: "Platform" }), _jsx("th", { children: "State" }), _jsx("th", { children: "Seen" }), _jsx("th", { children: "Update" })] }) }), _jsx("tbody", { children: _jsx(For, { each: () => runners(), children: (r) => _jsxs("tr", { children: [_jsx("td", { children: r.name }), _jsx("td", { children: r.version }), _jsxs("td", { children: [r.os, "/", r.arch] }), _jsxs("td", { children: [r.busy ? "Busy" : "Idle", r.status ? " (" + r.status + ")" : ""] }), _jsxs("td", { children: [time(r.seenMs), " on ", shortDay(r.seenMs)] }), _jsx("td", { children: r.updateError ?? "" })] }) }) })] }) }) }) }) })] });
}
// The kinds of runs that the workflow service knows, and the states that a
// run can have. The server checks both again.
const kinds = ["", "code-change", "investigation", "persona-turn", "todo"];
const states = ["", "running", "waiting", "succeeded", "failed", "cancelled"];
// All runs of all people. The workflow service returns them newest first.
export function AdminRuns() {
    const [runs, setRuns] = createSignal(null);
    const [error, setError] = createSignal("");
    const [kind, setKind] = createSignal(store.get("magi.runs.kind") ?? "");
    const [state, setState] = createSignal(store.get("magi.runs.state") ?? "");
    const load = () => magi.adminListRuns({ definition: kind() || undefined, status: state() || undefined }).then((r) => { setError(""); setRuns(r.runs); }, (e) => setError(errText(e)));
    load();
    // The filters stay for the next visit, as the persona does.
    const pick = (what, set, v) => { set(v); store.set("magi.runs." + what, v || null); load(); };
    return _jsxs("section", { class: "page", children: [_jsx("a", { class: "back", href: "#/admin", children: "Admin" }), _jsx("h1", { children: "Runs" }), _jsx("p", { class: "lede", children: "The runs of all people. Select a kind or a state to narrow the list." }), _jsxs("form", { class: "actions filters", onSubmit: (e) => e.preventDefault(), children: [_jsxs("label", { children: ["Kind ", _jsx("select", { value: kind, onChange: (e) => pick("kind", setKind, e.currentTarget.value), children: _jsx(For, { each: kinds, children: (k) => _jsx("option", { value: k, children: k || "All kinds" }) }) })] }), _jsxs("label", { children: ["State ", _jsx("select", { value: state, onChange: (e) => pick("state", setState, e.currentTarget.value), children: _jsx(For, { each: states, children: (s) => _jsx("option", { value: s, children: s || "All states" }) }) })] })] }), _jsx(Show, { when: error, children: _jsxs("p", { class: "error", children: ["Could not read the runs: ", error] }) }), _jsx(Show, { when: runs, fallback: _jsx(Show, { when: () => !error(), children: _jsx("p", { class: "quiet", children: "Loading." }) }), children: _jsx(Show, { when: () => runs().length, fallback: _jsx("p", { class: "empty", children: "No run has this kind and state." }), children: _jsx("ul", { class: "task-list", children: _jsx(For, { each: () => runs(), children: (r) => _jsx("li", { children: _jsxs("a", { href: "#/admin-run/" + encodeURIComponent(r.id), children: [_jsx(Status, { s: r.status }), _jsx("span", { class: "task-title", children: r.title || r.id }), _jsx("span", { class: "quiet", children: who(r.owner) }), _jsxs("span", { class: "quiet", children: [time(r.updatedMs), " on ", shortDay(r.updatedMs)] })] }) }) }) }) }) })] });
}
// One run of any person: the summary, the steps, the run data, and the
// outputs that the run made.
export function AdminRunView(props) {
    const [run, setRun] = createSignal(null);
    const [error, setError] = createSignal("");
    const [text, setText] = createSignal(null);
    // The knowledge context of the turn log; undefined when no turn log shows.
    const [uses, setUses] = createSignal(undefined);
    const load = () => magi.adminGetRun({ id: props.id }).then(setRun, (e) => setError(errText(e)));
    load();
    // A 404 means that this run has no such output; the other errors are real.
    const show = (label) => (e) => {
        if (e instanceof RpcError && e.code === 404) {
            setText(`The run has no ${label}.`);
            return;
        }
        fail(`Could not read the ${label}`)(e);
    };
    const output = (name, label) => magi.adminGetRunOutput({ id: props.id, name }).then((o) => { setUses(undefined); setText(o.text); }, show(label));
    const change = () => magi.adminGetRunDiff({ id: props.id }).then((d) => { setUses(undefined); setText(d.patch); }, show("change"));
    // The turn log is on the message of the person that the turn answered.
    const turnLog = (message) => magi.adminTurnLog({ message }).then((t) => {
        if (!t.log) {
            setUses(undefined);
            setText("The message has no turn log.");
            return;
        }
        let log;
        try {
            log = JSON.parse(t.log);
        }
        catch {
            setUses(undefined);
            setText(t.log);
            return;
        }
        setUses(log.context ?? null);
        setText(JSON.stringify(log, null, 2));
    }, fail("Could not read the turn log"));
    return _jsxs("section", { class: "page", children: [_jsx("a", { class: "back", href: "#/admin-runs", children: "All runs" }), _jsx(Show, { when: error, children: _jsxs("p", { class: "error", children: ["Could not read the run: ", error] }) }), _jsx(Show, { when: run, children: (r) => _jsxs(_Fragment, { children: [_jsxs("div", { class: "page-head", children: [_jsx("h1", { children: () => r().summary.title || r().summary.id }), _jsx(Status, { s: r().summary.status })] }), _jsx("p", { class: "quiet", children: () => `${r().summary.definition} of ${who(r().summary.owner)}. ` +
                                (r().summary.currentStep ? `Step ${r().summary.currentStep}. ` : "") + `Changed ${time(r().summary.updatedMs)} on ${shortDay(r().summary.updatedMs)}.` }), () => r().summary.error ? _jsx("p", { class: "error", children: r().summary.error }) : "", _jsx(Steps, { steps: () => r().steps }), _jsxs("details", { children: [_jsx("summary", { children: "Run data" }), _jsx("table", { class: "run-data", children: _jsx("tbody", { children: _jsx(For, { each: () => Object.keys(r().vars).sort(), children: (k) => _jsxs("tr", { children: [_jsx("th", { children: k }), _jsx("td", { children: _jsx("pre", { children: () => r().vars[k] }) })] }) }) }) })] }), _jsxs("div", { class: "actions", children: [_jsx("button", { onClick: () => output("check.output", "check output"), children: "Check output" }), _jsx("button", { onClick: () => output("apprentice.transcript", "transcript"), children: "Transcript" }), _jsx("button", { onClick: change, children: "Change" }), () => r().summary.definition === "persona-turn" && r().vars.utterance ?
                                    _jsx("button", { onClick: () => turnLog(r().vars.utterance), children: "Turn log" }) : "", _jsx("button", { onClick: load, children: "Refresh" })] }), () => uses() === undefined ? "" : turnContext(uses()), _jsx(Show, { when: () => text() !== null, children: _jsx("pre", { class: "output", children: () => text() }) })] }) })] });
}
// turnContext shows the records of each knowledge context of a turn as a
// short list: label, kind, and score. The last entry is the one in the
// prompt. A log from before the field (null) and a turn that did not search
// (an empty list) say so.
function turnContext(uses) {
    if (!uses)
        return _jsx("p", { class: "quiet turn-context", children: "The turn log does not name the records of the turn." });
    if (!uses.length)
        return _jsx("p", { class: "quiet turn-context", children: "The turn did not search the records." });
    return _jsxs("div", { class: "turn-context", children: [_jsx("h2", { children: "Records in the prompt" }), _jsx(For, { each: uses, children: (u, i) => _jsxs(_Fragment, { children: [_jsx("p", { class: "quiet", children: `${i() < uses.length - 1 ? "Before the notes" : "In the prompt"}: the search for "${u.query}", ${u.chars} characters.` }), u.records.length ? _jsx("ul", { children: _jsx(For, { each: u.records, children: (rec) => _jsxs("li", { children: [rec.label, " ", _jsx("span", { class: "quiet", children: rec.kind + (rec.score !== undefined ? `, score ${rec.score.toFixed(2)}` : "") })] }) }) }) : _jsx("p", { class: "quiet", children: "Nothing found." })] }) })] });
}
// The inference hosts and their reports (decision record 0016). Magi asks
// each host that connected to it since it started, and waits 3 s for each.
export function AdminHosts() {
    const [hosts, setHosts] = createSignal(null);
    const [models, setModels] = createSignal([]);
    const [placement, setPlacement] = createSignal({ roles: [], moves: [], incidents: [] });
    const [release, setRelease] = createSignal("");
    const [error, setError] = createSignal("");
    const load = () => magi.adminInferenceHosts({}).then((r) => { setError(""); setHosts(r.hosts); setModels(r.models); setPlacement(r.placement); setRelease(r.release ?? ""); }, (e) => setError(errText(e)));
    load();
    return _jsxs("section", { class: "page", children: [_jsx("a", { class: "back", href: "#/admin", children: "Admin" }), _jsx("h1", { children: "Inference hosts" }), _jsx("p", { class: "lede", children: "The hosts that connected to this Magi since it started: their GPUs, their engines, and the model files on their disks. A host that does not answer in 3 seconds shows its error. Under the hosts: the placement of the roles, and the hosts of each model." }), _jsx("div", { class: "actions", children: _jsx("button", { onClick: load, children: "Refresh" }) }), _jsx(Show, { when: release, children: _jsxs("p", { children: ["The hosts must run release ", release, ". A host with a different version updates itself when no request is in flight."] }) }), _jsx(Show, { when: error, children: _jsxs("p", { class: "error", children: ["Could not read the hosts: ", error] }) }), _jsxs(Show, { when: hosts, fallback: _jsx(Show, { when: () => !error(), children: _jsx("p", { class: "quiet", children: "Loading." }) }), children: [_jsx(Show, { when: () => hosts().length, fallback: _jsx("p", { class: "empty", children: "No inference host connected since Magi started." }), children: _jsx(For, { each: () => hosts(), children: (h) => _jsx(HostReport, { h: h }) }) }), placedRoles(placement), _jsx(Show, { when: () => models().length, children: placedModels(models) })] })] });
}
// placedRoles shows the last round of the placement controller: the
// model and the host of each role, the last moves, and the incidents.
function placedRoles(p) {
    return _jsxs("section", { class: "page-body", children: [_jsx("h2", { children: "Placement" }), _jsx("p", { class: "quiet", children: () => p().atMs !== undefined
                    ? `Magi places the model of each role on the hosts, the most important role first. Last round at ${time(p().atMs)}.`
                    : "The placement controller did not run yet." }), _jsx(Show, { when: () => p().roles.length, children: _jsx("div", { class: "table-wrap", children: _jsxs("table", { children: [_jsx("thead", { children: _jsxs("tr", { children: [_jsx("th", { children: "Role" }), _jsx("th", { children: "Importance" }), _jsx("th", { children: "State" }), _jsx("th", { children: "Model" }), _jsx("th", { children: "Host" }), _jsx("th", { children: "Reason" })] }) }), _jsx("tbody", { children: _jsx(For, { each: () => p().roles, children: (r) => _jsxs("tr", { children: [_jsx("td", { children: r.role }), _jsx("td", { children: String(r.importance) }), _jsx("td", { children: roleState(r.state) }), _jsx("td", { children: r.model ?? "" }), _jsx("td", { children: r.host ?? "" }), _jsx("td", { children: r.reason ?? "" })] }) }) })] }) }) }), _jsxs(Show, { when: () => p().moves.length, children: [_jsx("h3", { children: "Last moves" }), _jsx("div", { class: "table-wrap", children: _jsxs("table", { children: [_jsx("thead", { children: _jsxs("tr", { children: [_jsx("th", { children: "Time" }), _jsx("th", { children: "Role" }), _jsx("th", { children: "Model" }), _jsx("th", { children: "Host" }), _jsx("th", { children: "Reason" })] }) }), _jsx("tbody", { children: _jsx(For, { each: () => p().moves, children: (m) => _jsxs("tr", { children: [_jsx("td", { children: time(m.atMs) }), _jsx("td", { children: m.role }), _jsx("td", { children: m.model }), _jsx("td", { children: m.host }), _jsx("td", { children: m.reason + (m.error ? `; failed: ${m.error}` : "") })] }) }) })] }) })] }), _jsxs(Show, { when: () => p().incidents.length, children: [_jsx("h3", { children: "Incidents" }), _jsx("ul", { children: _jsx(For, { each: () => p().incidents, children: (i) => _jsxs("li", { children: [_jsx("span", { children: `${time(i.sinceMs)} ${i.subject}: ${i.message} ` }), _jsx("span", { class: "quiet", children: (i.endedMs !== undefined ? `Ended at ${time(i.endedMs)}. ` : "Open. ") +
                                            (i.repair.length ? `Repair: ${i.repair.join("; ")}.` : "Repair: none yet.") })] }) }) })] })] });
}
// roleState tells the state of a role in the placement.
function roleState(state) {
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
function placedModels(models) {
    return _jsxs("section", { class: "page-body", children: [_jsx("h2", { children: "Models" }), _jsx("p", { class: "quiet", children: "The models of the catalog with no host. Magi sends a request to a host that has the model loaded, or loads it on a host with room." }), _jsx("div", { class: "table-wrap", children: _jsxs("table", { children: [_jsx("thead", { children: _jsxs("tr", { children: [_jsx("th", { children: "Model" }), _jsx("th", { children: "Engine" }), _jsx("th", { children: "Pinned to" }), _jsx("th", { children: "GPU memory" }), _jsx("th", { children: "Hosts" })] }) }), _jsx("tbody", { children: _jsx(For, { each: models, children: (m) => _jsxs("tr", { children: [_jsx("td", { children: m.name + (m.enabled ? "" : " (off)") }), _jsx("td", { children: m.model }), _jsx("td", { children: m.pin ?? "" }), _jsx("td", { children: m.needMib !== undefined ? `${m.needMib} MiB` + (m.needMeasured === true ? " (measured)" : m.needMeasured === false ? " (set)" : "") : "?" }), _jsx("td", { children: m.hosts.length ? m.hosts.map(modelHost).join("; ") : "No host has an engine for it." })] }) }) })] }) })] });
}
// modelHost tells the state of a host for a model.
function modelHost(h) {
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
function HostReport(props) {
    const h = props.h;
    return _jsxs("section", { class: "host page-body", children: [_jsx("h2", { children: h.name }), _jsx("p", { class: "quiet", children: (h.connected ? "Connected" : "Not connected") + `. Report at ${time(h.atMs)} on ${shortDay(h.atMs)}.` }), h.error ? _jsxs("p", { class: "error", children: ["The host did not answer: ", h.error] }) : "", h.status ? _jsx(HostStatus, { st: h.status }) : ""] });
}
function HostStatus(props) {
    const st = props.st;
    return _jsxs(_Fragment, { children: [_jsx("p", { children: `State ${st.state}` + (st.reason ? ` (${st.reason})` : "") + `. ${st.inFlight} requests in flight. ` +
                    `Loaded: ${loadedModels(st.engines)}. ` +
                    (st.version ? `Version ${st.version}.` : "Version unknown: the host program is from before the updates.") }), st.updateError ? _jsxs("p", { class: "error", children: ["The last update failed: ", st.updateError] }) : "", _jsx("h3", { children: "GPUs" }), st.gpus.length ? _jsx("ul", { class: "gpus", children: _jsx(For, { each: st.gpus, children: (g) => _jsxs("li", { children: [_jsx("span", { class: "gpu-name", children: g.name }), g.totalMib ? _jsx("meter", { class: "gpu-bar", min: "0", max: g.totalMib, high: g.totalMib * 0.9, value: g.usedMib ?? 0 }) : "", _jsx("span", { class: "quiet", children: gpuMemory(g) })] }) }) }) : _jsx("p", { class: "empty", children: "The host reports no GPU." }), _jsx("h3", { children: "Engines" }), _jsx("div", { class: "table-wrap", children: _jsxs("table", { children: [_jsx("thead", { children: _jsxs("tr", { children: [_jsx("th", { children: "Engine" }), _jsx("th", { children: "State" }), _jsx("th", { children: "GPU memory" }), _jsx("th", { children: "In flight" }), _jsx("th", { children: "Last use" })] }) }), _jsx("tbody", { children: _jsx(For, { each: st.engines, children: (e) => _jsxs("tr", { children: [_jsx("td", { title: e.models.join(", ") + (e.port ? `, port ${e.port}` : ""), children: e.model }), _jsx("td", { children: engineState(e) }), _jsx("td", { children: e.usedMib !== undefined ? `${e.usedMib} MiB` : e.needMib !== undefined ? `needs ${e.needMib} MiB` : "?" }), _jsx("td", { children: String(e.inFlight) }), _jsx("td", { children: e.lastUsedMs ? time(e.lastUsedMs) : "" })] }) }) })] }) }), st.downloads.length ? _jsxs(_Fragment, { children: [_jsx("h3", { children: "Downloads" }), _jsx("ul", { children: _jsx(For, { each: st.downloads, children: (d) => _jsxs("li", { children: [_jsx("span", { title: d.artifact, children: d.path }), _jsx("meter", { class: "gpu-bar", min: "0", max: d.total, value: d.done }), _jsx("span", { class: "quiet", children: `${size(d.done)} of ${size(d.total)}, for ${d.models.join(", ")}` })] }) }) })] }) : "", _jsx("h3", { children: "Model files" }), st.modelFiles.length ? _jsx("div", { class: "table-wrap", children: _jsxs("table", { children: [_jsx("thead", { children: _jsxs("tr", { children: [_jsx("th", { children: "File" }), _jsx("th", { children: "Format" }), _jsx("th", { children: "Size" }), _jsx("th", { children: "SHA-256" }), _jsx("th", { children: "Engines" })] }) }), _jsx("tbody", { children: _jsx(For, { each: st.modelFiles, children: (f) => _jsxs("tr", { children: [_jsx("td", { title: f.dir, children: f.path }), _jsx("td", { children: f.format }), _jsx("td", { children: size(f.size) }), _jsx("td", { title: f.sha256 ?? f.error ?? "", children: f.sha256 ? f.sha256.slice(0, 12) : f.state === "error" ? "Error: " + (f.error ?? "") : "Hashing" }), _jsx("td", { children: f.engines.join(", ") })] }) }) })] }) }) : _jsx("p", { class: "empty", children: "The host reports no model file." })] });
}
// loaded tells if an engine is loaded: it runs or it starts.
function loaded(e) {
    return e.state === "ready" || e.state === "starting";
}
// loadedModels gives the base models of the loaded engines, or "none".
function loadedModels(engines) {
    const out = engines.filter(loaded).map((e) => e.model);
    return out.length ? out.join(", ") : "none";
}
// engineState tells the state of an engine: a loaded engine with the end
// of its hold, an other engine with why it stopped.
function engineState(e) {
    if (!loaded(e)) {
        return "Not loaded" + (e.state === "stopping" ? ", stopping" : "") + (e.reason ? `: ${e.reason}` : "");
    }
    return `Loaded, ${e.state}` + (e.holdUntilMs ? `, hold until ${time(e.holdUntilMs)}` : "");
}
// gpuMemory tells the used and the total memory of a GPU, and its use. A
// value that the host cannot read is a question mark.
function gpuMemory(g) {
    const mib = (v) => (v === undefined ? "?" : String(v));
    return `${mib(g.usedMib)} of ${mib(g.totalMib)} MiB used` + (g.util !== undefined ? `, ${g.util}% busy` : "");
}
// size gives a size in GiB, or in MiB below 1 GiB.
function size(n) {
    return n >= 2 ** 30 ? (n / 2 ** 30).toFixed(1) + " GiB" : (n / 2 ** 20).toFixed(1) + " MiB";
}
