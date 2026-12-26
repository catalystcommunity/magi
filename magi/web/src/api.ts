// The API clients and the state that all views share. The web client uses
// the generated clients and has no access that other clients do not have.
import { createSignal } from "solid-js";
import { MagiAsyncClient } from "../../../clients/typescript/magi/client.async.gen.ts";
import { TokenAsyncClient } from "../../../clients/typescript/linkchain/client.async.gen.ts";
import type { PersonaInfo } from "../../../clients/typescript/magi/types.gen.ts";

// Browser storage can be unavailable (private windows, blocked site data).
export const store = {
  get(k: string): string | null { try { return localStorage.getItem(k); } catch { return null; } },
  set(k: string, v: string | null) { try { v === null ? localStorage.removeItem(k) : localStorage.setItem(k, v); } catch { /* unavailable */ } },
};

export class RpcError extends Error { constructor(public code: number, message: string) { super(message); } }

const TOKEN_KEY = "magi.token";
let token = store.get(TOKEN_KEY);
export const hasToken = () => token !== null;
// authToken is for the one call that is not an RPC: the terminal WebSocket
// sends it in its first message.
export const authToken = () => token;
export function setToken(t: string | null) {
  token = t;
  store.set(TOKEN_KEY, t);
}

// --- Sign in through linkchain ------------------------------------------------
// People sign in through linkchain. The page gives the URL of linkchain
// (web.SignIn in web.go). The browser keeps a credential (a token of the
// audience linkchain that lives as long as the session) beside the token,
// and exchanges it at linkchain for a token of the audience magi (1 hour).
// All Magi calls use that token.
type SignInConfig = { linkchain_url?: string };
const signInConfig: SignInConfig = (() => {
  try { return JSON.parse(document.getElementById("magi-signin")?.textContent ?? ""); } catch { return {}; }
})();

const CREDENTIAL_KEY = "magi.credential";
const RENEWED_KEY = "magi.credential.renewed";
// The time to get a new token: 2/3 of its life, as the CLI does.
const TOKEN_DUE_KEY = "magi.token.due";
const CREDENTIAL_TYPE = "urn:linkchain:token-type:credential";
let credential = store.get(CREDENTIAL_KEY);
// The due time and the time of the last renewal are also in memory. The
// storage of a tab can lose a write (a full or blocked storage, a
// background tab of a phone), and then each call made an exchange and a
// renewal. The stored value can be newer (from another tab): the later
// value counts.
let tokenDueMs = 0;
let renewedMs = 0;

// The linkchain session of the credential (its claim sid), so that a person
// can find this tab in the logs of linkchain ("credential renewed",
// sid=ses_...). short is "ses_" and the 8 characters after it: the start of
// the sid in those logs. The credential is a JWS; the page reads its claims
// and does not check the signature, because linkchain checks it at each
// exchange. null: no credential, or no sid in it.
const SHORT_SESSION = "ses_".length + 8;
export type Session = { id: string; short: string };
export function credentialSession(c: string | null): Session | null {
  const claims = c?.split(".")[1];
  if (!claims) return null;
  try {
    const bytes = Uint8Array.from(atob(claims.replace(/-/g, "+").replace(/_/g, "/")), (ch) => ch.charCodeAt(0));
    const sid: unknown = JSON.parse(new TextDecoder().decode(bytes)).sid;
    return typeof sid === "string" && sid ? { id: sid, short: sid.slice(0, SHORT_SESSION) } : null;
  } catch { return null; }
}
// A renewal gives a new credential of the same session; a sign-out gives none.
const [session, setSession] = createSignal(credentialSession(credential));
export { session };

export const hasCredential = () => credential !== null;
export function setCredential(c: string | null) {
  credential = c;
  setSession(credentialSession(c));
  renewedMs = c === null ? 0 : Date.now();
  store.set(CREDENTIAL_KEY, c);
  store.set(RENEWED_KEY, c === null ? null : String(renewedMs));
}
const tokenDue = () => token === null || Date.now() >= Math.max(tokenDueMs, Number(store.get(TOKEN_DUE_KEY)) || 0);

async function failure(r: Response): Promise<RpcError> {
  let msg = r.statusText;
  try { msg = (await r.json()).message; } catch { /* not JSON */ }
  return new RpcError(r.status, msg);
}

// linkchain is a different origin. who-am-i and end-session take the
// credential as the bearer token; exchange has it in the request.
export const linkchain = new TokenAsyncClient({
  async call(service: string, op: string, req: Uint8Array): Promise<Uint8Array> {
    const headers: Record<string, string> = { "Content-Type": "application/cbor" };
    if (credential && (op === "who-am-i" || op === "end-session")) headers["Authorization"] = "Bearer " + credential;
    const r = await fetch(`${signInConfig.linkchain_url}/rpc/${service}/${op}`, { method: "POST", headers, body: req as BodyInit });
    if (!r.ok) throw await failure(r);
    return new Uint8Array(await r.arrayBuffer());
  },
});

// exchangeToken gets a new token of the audience magi for the credential.
// Calls at the same time share one exchange. When linkchain refuses the
// credential (expired, session ended, subject stopped), the browser forgets
// the sign-in, and the sign-in shows again. A network failure keeps it for
// the next try.
let exchanging: Promise<void> | null = null;
export function exchangeToken(): Promise<void> {
  exchanging ??= (async () => {
    try {
      if (credential === null) throw new RpcError(401, "Sign in again.");
      const now = Date.now();
      const r = await linkchain.exchange({ subjectToken: credential, subjectTokenType: CREDENTIAL_TYPE, audience: "magi" });
      setToken(r.token);
      tokenDueMs = now + (r.expiresMs - now) * 2 / 3;
      store.set(TOKEN_DUE_KEY, String(tokenDueMs));
    } catch (e) {
      if (e instanceof RpcError && e.code >= 400 && e.code < 500) forget();
      throw e;
    } finally { exchanging = null; }
  })();
  return exchanging;
}

// A hidden page makes no calls, and its token can expire. When the page
// shows again, it gets a new token before the person does something.
document.addEventListener("visibilitychange", () => {
  if (document.visibilityState === "visible" && credential !== null && tokenDue()) exchangeToken().catch(() => { /* the next call tries again */ });
});

// A sign in ends after a time with no use (24 hours by default, the idle
// time of linkchain). Each call of the app is a use: at most every 10
// minutes, a call also renews the credential, and that moves the end of
// the sign in. Calls at the same time share one renewal.
const REFRESH_EVERY_MS = 10 * 60 * 1000;
let refreshing = false;
function keepSignedIn() {
  const at = Math.max(renewedMs, Number(store.get(RENEWED_KEY)) || 0);
  if (refreshing || credential === null || Date.now() - at < REFRESH_EVERY_MS) return;
  refreshing = true;
  // The time is set before the renewal starts, as the Android app does: a
  // renewal with no answer (a suspended tab) or a failed one also waits 10
  // minutes, and the next calls do not each start one.
  renewedMs = Date.now();
  store.set(RENEWED_KEY, String(renewedMs));
  // An exchange for the audience linkchain is a renewal: a new credential
  // of the same session.
  linkchain.exchange({ subjectToken: credential, subjectTokenType: CREDENTIAL_TYPE, audience: "linkchain" }).then((r) => setCredential(r.token))
    .catch(() => { /* a call after 10 minutes tries again */ }).finally(() => { refreshing = false; });
}

const transport = {
  async call(service: string, op: string, req: Uint8Array): Promise<Uint8Array> {
    // A failed exchange keeps the old token: the call can still pass, and a
    // 401 tries once more.
    if (credential !== null && tokenDue()) await exchangeToken().catch(() => { /* see above */ });
    const send = () => {
      const headers: Record<string, string> = { "Content-Type": "application/cbor" };
      if (token) headers["Authorization"] = "Bearer " + token;
      return fetch(`/rpc/${service}/${op}`, { method: "POST", headers, body: req as BodyInit });
    };
    let r = await send();
    // Magi refused the token, for example after it expired in a sleep of
    // the computer: one new token, and one more try.
    if (r.status === 401 && credential !== null) {
      try { await exchangeToken(); r = await send(); } catch (e) {
        // linkchain refused the credential: exchangeToken forgot it, and
        // the 401 below shows the sign-in. Otherwise linkchain could not
        // be reached: keep the sign-in for the next call.
        if (credential !== null) throw e;
      }
    }
    if (!r.ok) {
      const e = await failure(r);
      if (r.status === 401) forget();
      throw e;
    }
    keepSignedIn();
    return new Uint8Array(await r.arrayBuffer());
  },
};
export const magi = new MagiAsyncClient(transport);

export type Me = { subject: string; name: string };
export const [me, setMe] = createSignal<Me | null>(null);
// forget drops the sign-in of this browser; the sign-in shows again.
function forget() { setToken(null); setCredential(null); tokenDueMs = 0; store.set(TOKEN_DUE_KEY, null); setMe(null); }
// signOut is the sign out of the person. It also ends the session at
// linkchain, so the credential does not work anywhere after it.
export async function signOut() {
  if (credential !== null) {
    try { await linkchain.endSession({}); } catch { /* the session ends at its idle time */ }
  }
  forget();
}

// operator: the caller can make operator calls (get-access). Clients use it
// only to show or hide links; the server checks each call again.
export const [operator, setOperator] = createSignal(false);

// --- Views ----------------------------------------------------------------
// The view is in the URL hash, so the back button and links work.
export type View = "talk" | "feed" | "questions" | "network" | "tasks" | "task" | "knowledge" | "words" | "page" | "terminal" | "admin" | "admin-runs" | "admin-run" | "admin-knowledge" | "admin-entity" | "admin-hosts" | "injections";
function parse(): { view: View; arg: string } {
  const [v, ...rest] = location.hash.replace(/^#\/?/, "").split("/");
  const views: View[] = ["talk", "feed", "questions", "network", "tasks", "task", "knowledge", "words", "page", "terminal", "admin", "admin-runs", "admin-run", "admin-knowledge", "admin-entity", "admin-hosts", "injections"];
  return { view: views.includes(v as View) ? (v as View) : "talk", arg: decodeURIComponent(rest.join("/")) };
}
export const [route, setRoute] = createSignal(parse());
window.addEventListener("hashchange", () => setRoute(parse()));
export function go(view: View, arg = "") { location.hash = "/" + view + (arg ? "/" + encodeURIComponent(arg) : ""); }

// --- Personas ---------------------------------------------------------------
export const [personas, setPersonas] = createSignal<PersonaInfo[]>([]);
export const [persona, setPersona] = createSignal(store.get("magi.persona") ?? "persona:magi");
// The system feed is not a persona: Magi tells about its own health there
// (docs/decisions/0025-system-feed.md).
export const SYSTEM_FEED = "system:magi";
export const personaName = (id: string) => id === SYSTEM_FEED ? "Magi system" : personas().find((p) => p.id === id)?.name ?? id.replace(/^persona:/, "");
export async function loadPersonas() {
  try { setPersonas((await magi.listPersonas({})).personas); } catch { setPersonas([]); }
}

// --- Counts in the navigation ---------------------------------------------
export const [questionCount, setQuestionCount] = createSignal(0);
// null: the person cannot review network requests (not an admin, or no proxy).
export const [networkCount, setNetworkCount] = createSignal<number | null>(null);
export async function refreshCounts() {
  try { setQuestionCount((await magi.listReviews({ limit: 100 })).reviews.length); } catch { /* optional */ }
  try { setNetworkCount((await magi.listEgressReviews({ limit: 100 })).reviews.length); } catch { setNetworkCount(null); }
}

// --- Notices --------------------------------------------------------------
// A page keeps the code of the build that it loaded. After a new build, an
// open page still runs the old code (also its bugs) until it loads again:
// it compares the hash of its own files (/s/<hash>/...) with the hash that
// the server has now (/web-version), and the person gets a reload.
const ownBuild = new URL(import.meta.url).pathname.split("/")[2] ?? "";
export const [updated, setUpdated] = createSignal(false);
export async function checkBuild() {
  try {
    const r = await fetch("/web-version", { cache: "no-store" });
    const now = r.ok ? (await r.text()).trim() : "";
    if (now && ownBuild && now !== ownBuild) setUpdated(true);
  } catch { /* offline: the next check tries again */ }
}
setInterval(checkBuild, 5 * 60 * 1000);
document.addEventListener("visibilitychange", () => { if (document.visibilityState === "visible") checkBuild(); });

export const [notice, setNotice] = createSignal<{ text: string; bad: boolean } | null>(null);
let noticeTimer = 0;
export function notify(text: string, bad = false) {
  setNotice({ text, bad });
  clearTimeout(noticeTimer);
  noticeTimer = setTimeout(() => setNotice(null), bad ? 9000 : 4000);
}
export const errText = (e: unknown) => (e instanceof Error ? e.message : String(e));
export function fail(what: string) { return (e: unknown) => notify(`${what}: ${errText(e)}`, true); }

// --- Formats --------------------------------------------------------------
export const time = (ms: number) => new Date(ms).toLocaleTimeString([], { hour: "numeric", minute: "2-digit" });
export const day = (ms: number) => new Date(ms).toLocaleDateString([], { weekday: "long", month: "long", day: "numeric" });
export const shortDay = (ms: number) => new Date(ms).toLocaleDateString([], { month: "short", day: "numeric" });
export const who = (subject: string) => subject.replace(/^(user|service|system|persona):/, "");
