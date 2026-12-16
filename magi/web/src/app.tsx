// Browser client of the Magi API: the shell, the sign in, and the views.
import { createSignal } from "solid-js";
import { For, Show, Switch, Match, aria } from "./flow.ts";
import { render } from "solid-js/web";
import { identity, magi, me, setMe, hasToken, setToken, signOut, route, go, notice, updated, questionCount, networkCount, refreshCounts, errText, operator, setOperator, type View,
  viaLinkchain, linkchain, hasCredential, setCredential, exchangeToken } from "./api.ts";
import { Conversation, PersonaList, PersonaOrb, SystemFeed, startConversation } from "./conversation.tsx";
import { Questions, Network, Injections } from "./review.tsx";
import { Tasks, TaskView } from "./tasks.tsx";
import { PageView } from "./page.tsx";
import { TerminalView } from "./terminal.tsx";
import { Knowledge, Words } from "./knowledge.tsx";
import { Admin, AdminRuns, AdminRunView, AdminHosts } from "./admin.tsx";
import { AdminKnowledge, AdminEntityView } from "./adminknowledge.tsx";
import { startAttention } from "./attention.ts";
import { PageBanner, NoticeTray } from "./notices.tsx";

// --- Sign in ----------------------------------------------------------------
// The sign in is a redirect flow in one tab. The page posts the start token
// to the identity service, LinkKeys sends the browser back to this page,
// and the page then takes the token with the login_id that it kept in
// sessionStorage. The login_id never leaves this origin. With linkchain
// (viaLinkchain), the page opens the URL of linkchain, and takes a
// credential with the login_id; it exchanges the credential for a token.
const PENDING_KEY = "magi.login";
type Pending = { loginId: string; expiresMs: number; hash?: string };
const pending = {
  get(): Pending | null { try { return JSON.parse(sessionStorage.getItem(PENDING_KEY) ?? "null"); } catch { return null; } },
  set(v: Pending | null) { try { v ? sessionStorage.setItem(PENDING_KEY, JSON.stringify(v)) : sessionStorage.removeItem(PENDING_KEY); } catch { /* unavailable */ } },
};

const [phase, setPhase] = createSignal<"start" | "signin" | "app">("start");
const [signInStatus, setSignInStatus] = createSignal("");

// chooseIdentity (linkchain only): linkchain remembers the identity in the
// browser and goes straight to LinkKeys. With chooseIdentity, it shows its
// page with an empty identity field, so a person can sign in as someone
// else.
async function beginLogin(id: string, chooseIdentity = false) {
  setSignInStatus("Opening your identity provider.");
  try {
    if (viaLinkchain) {
      const b = await linkchain.beginLogin({ client: "magi", returnUrl: location.origin + location.pathname, chooseIdentity: chooseIdentity || undefined });
      pending.set({ loginId: b.loginId, expiresMs: b.expiresMs, hash: location.hash || undefined });
      // linkchain asks for the identity on its own page.
      location.assign(b.url);
      return;
    }
    const b = await identity.beginLogin({ identity: id, client: "web", returnUrl: location.origin + location.pathname });
    // The return URL cannot have a hash; keep the view (a page or a
    // terminal link) to open it after the sign in.
    pending.set({ loginId: b.loginId, expiresMs: b.expiresMs, hash: location.hash || undefined });
    const u = new URL(b.url);
    const form = document.createElement("form");
    form.method = "post";
    form.action = u.origin + u.pathname;
    form.hidden = true;
    const t = document.createElement("input");
    t.type = "hidden"; t.name = "t"; t.value = u.searchParams.get("t") ?? "";
    form.append(t);
    document.body.append(form);
    form.submit();
  } catch (e) { setSignInStatus(errText(e)); }
}

// finishLogin takes the token (with linkchain: the credential) of a login
// that this tab started. The identity service and linkchain add ?code= to
// the return URL; the token needs it.
async function finishLogin(p: Pending) {
  setPhase("signin");
  setSignInStatus("Finishing the sign in.");
  const here = new URL(location.href);
  const code = here.searchParams.get("code") ?? undefined;
  if (code) {
    here.searchParams.delete("code");
    history.replaceState(null, "", here.pathname + here.search + here.hash);
  }
  try {
    while (Date.now() < p.expiresMs) {
      let status: string, message: string | undefined, keep: (() => void) | undefined;
      try {
        if (viaLinkchain) {
          const r = await linkchain.pollLogin({ loginId: p.loginId, waitMs: 5000, code });
          const c = r.credential;
          status = r.status;
          // start() exchanges it for the first token.
          if (c) keep = () => setCredential(c);
        } else {
          const r = await identity.pollLogin({ loginId: p.loginId, waitMs: 5000, code });
          const t = r.token;
          status = r.status, message = r.message;
          if (t) keep = () => setToken(t);
        }
      } catch { await new Promise((ok) => setTimeout(ok, 2000)); continue; }
      if (status === "pending") continue;
      pending.set(null);
      if (status !== "complete" || !keep) throw new Error(message ?? `The sign in is ${status}.`);
      keep();
      setSignInStatus("");
      if (p.hash && !location.hash) location.hash = p.hash;
      return start();
    }
    pending.set(null);
    throw new Error("The sign in expired. Sign in again.");
  } catch (e) { setSignInStatus(errText(e)); }
}

async function start() {
  try {
    // With linkchain, the exchange checks the session: a refused credential
    // shows the sign-in.
    if (viaLinkchain) await exchangeToken();
    const w = await (viaLinkchain ? linkchain : identity).whoAmI({});
    setMe({ subject: w.subject, name: w.name ?? w.subject.replace(/^user:/, "") });
  } catch { setMe(null); return setPhase("signin"); }
  try { setOperator((await magi.getAccess({})).operator); } catch { setOperator(false); }
  setPhase("app");
  startConversation();
  startAttention();
  refreshCounts();
}

function SignIn() {
  let input: HTMLInputElement | undefined;
  return <main class="signin">
    <div class="signin-sky" aria-hidden="true"><span class="orb huge" /></div>
    <section class="signin-card">
      <h1 class="wordmark">Magi</h1>
      <p class="signin-lede">A household of personas that remember what you said, do work for you, and ask before they share.</p>
      {viaLinkchain
        ? <form onSubmit={(e: SubmitEvent) => { e.preventDefault(); beginLogin(""); }}>
          <button class="primary">Sign in with LinkKeys</button>
          <button type="button" class="text-button" onClick={() => beginLogin("", true)}>Sign in as someone else</button>
        </form>
        : <form onSubmit={(e: SubmitEvent) => { e.preventDefault(); beginLogin(input!.value.trim()); }}>
          <label for="identity">Your LinkKeys identity</label>
          <input id="identity" ref={(el: HTMLInputElement) => (input = el)} placeholder="name@example.com" autocomplete="username" required />
          <button class="primary">Sign in</button>
        </form>}
      <Show when={signInStatus}><p class="signin-status" role="status">{signInStatus}</p></Show>
    </section>
  </main>;
}

// --- Shell --------------------------------------------------------------------
type Tab = { view: View; label: string; count?: () => number | null };
const tabs: Tab[] = [
  { view: "talk", label: "Talk" },
  { view: "questions", label: "Questions", count: questionCount },
  { view: "network", label: "Network", count: networkCount },
  { view: "tasks", label: "Tasks" },
  { view: "knowledge", label: "Knowledge" },
  { view: "words", label: "Words" },
  { view: "admin", label: "Admin" },
  { view: "injections", label: "Injections" },
];

function Shell() {
  // The Admin tab stays active in the admin views, as the Tasks tab does for
  // a task, and the Talk tab for the system feed.
  const active = (v: View) => route().view === v || (v === "tasks" && (route().view === "task" || route().view === "terminal")) ||
    (v === "talk" && route().view === "feed") ||
    (v === "admin" && route().view.startsWith("admin"));
  return <div class={() => "shell" + (route().view === "terminal" ? " terminal-mode" : "")}>
    <PageBanner />
    <header class="top">
      <a class="brand" href="#/talk" aria-label="Magi, talk"><PersonaOrb /><span class="wordmark">Magi</span></a>
      <nav class="tabs" aria-label="Sections">
        <For each={tabs.filter((t) => t.view !== "network" && t.view !== "admin")}>{(t: Tab) => <TabLink t={t} active={active} />}</For>
        <Show when={() => networkCount() !== null}><TabLink t={tabs[2]} active={active} /></Show>
        <Show when={operator}><TabLink t={tabs[6]} active={active} /></Show>
      </nav>
      <div class="me">
        <span class="me-name" title={() => me()?.subject ?? ""}>{() => me()?.name}</span>
        <button class="text-button" onClick={signOut}>Sign out</button>
      </div>
    </header>
    <div class="body">
      <aside class="rail"><PersonaList /></aside>
      <main class="main">
        <Switch>
          <Match when={() => route().view === "feed"}><SystemFeed /></Match>
          <Match when={() => route().view === "questions"}><Questions /></Match>
          <Match when={() => route().view === "network"}><Network /></Match>
          <Match when={() => route().view === "tasks"}><Tasks /></Match>
          <Match when={() => route().view === "task"}>{() => <TaskView id={route().arg} />}</Match>
          <Match when={() => route().view === "knowledge"}><Knowledge /></Match>
          <Match when={() => route().view === "words"}><Words /></Match>
          <Match when={() => route().view === "page"}>{() => <PageView id={route().arg} />}</Match>
          <Match when={() => route().view === "terminal"}>{() => <TerminalView id={route().arg} />}</Match>
          <Match when={() => route().view === "admin"}><Admin /></Match>
          <Match when={() => route().view === "admin-runs"}><AdminRuns /></Match>
          <Match when={() => route().view === "admin-run"}>{() => <AdminRunView id={route().arg} />}</Match>
          <Match when={() => route().view === "admin-knowledge"}><AdminKnowledge /></Match>
          <Match when={() => route().view === "admin-entity"}>{() => <AdminEntityView id={route().arg} />}</Match>
          <Match when={() => route().view === "admin-hosts"}><AdminHosts /></Match>
          <Match when={() => route().view === "injections"}><Injections /></Match>
        </Switch>
        {/* The conversation stays mounted, so its long poll and scroll position stay. */}
        <div class="talk-wrap" hidden={() => route().view !== "talk"}><Conversation /></div>
      </main>
    </div>
    <Show when={updated}>
      <div class="update-bar" role="status">Magi was updated. Reload the page to use the new version. <button onClick={() => location.reload()}>Reload</button></div>
    </Show>
    <Show when={notice}>
      <div class={() => "notice" + (notice()?.bad ? " bad" : "")} role="status">{() => notice()?.text}</div>
    </Show>
    <NoticeTray />
  </div>;
}

function TabLink(props: { t: Tab; active: (v: View) => boolean }) {
  const t = props.t;
  return <a class={() => "tab" + (props.active(t.view) ? " active" : "")} href={"#/" + t.view} {...aria("current", () => (props.active(t.view) ? "page" : undefined))}
    onClick={() => { if (t.view === "talk") go("talk"); }}>
    {t.label}
    {t.count ? <Show when={() => (t.count!() ?? 0) > 0}><span class="count">{() => t.count!()}</span></Show> : ""}
  </a>;
}

function App() {
  return <Switch>
    <Match when={() => phase() === "app" && me() !== null}><Shell /></Match>
    <Match when={() => phase() !== "start"}><SignIn /></Match>
    <Match when={() => phase() === "start"}><main class="loading" aria-label="Loading"><span class="orb large speaking" /></main></Match>
  </Switch>;
}

render(App, document.getElementById("root")!);
const p = pending.get();
if (p) finishLogin(p);
else if (hasToken() || hasCredential()) start();
else setPhase("signin");
