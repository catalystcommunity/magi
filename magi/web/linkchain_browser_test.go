package web

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	linkchainapi "github.com/catalystcommunity/linkchain/api"
	"github.com/catalystcommunity/magi/lib/rpc"
	magiapi "github.com/catalystcommunity/magi/magi/api"
)

// fakeLinkchain is a linkchain for the browser tests: the generated
// dispatch of the linkchain contract with a TokenService that knows one
// person. It serves under /lc/: the RPC at /lc/rpc/, the browser part of a
// sign-in at /lc/login/start, and the state of the fake at /lc/state. The
// fake Magi at /rpc/ takes only the magi tokens that it issued.
type fakeLinkchain struct {
	mu          sync.Mutex
	Begins      []linkchainapi.BeginLoginRequest `json:"begins"`
	Polls       []linkchainapi.PollLoginRequest  `json:"polls"`
	Audiences   []string                         `json:"audiences"` // of each exchange
	Ended       []string                         `json:"ended"`     // the bearer of each end-session
	MagiBearers []string                         `json:"magi_bearers"`
	MagiRefused int                              `json:"magi_refused"`
	credentials map[string]bool
	tokens      map[string]bool
	issued      int
	// skew moves the clock of the fake, as the test moves the clock of
	// the page.
	skew time.Duration
}

func (f *fakeLinkchain) now() time.Time { return time.Now().Add(f.skew) }

type fakeCallKey struct{}

// fakeCall is what the transport of a call to the fake gives it.
type fakeCall struct{ bearer, origin string }

func newFakeLinkchain(credentials ...string) *fakeLinkchain {
	f := &fakeLinkchain{credentials: map[string]bool{}, tokens: map[string]bool{}}
	for _, c := range credentials {
		f.credentials[c] = true
	}
	return f
}

func (f *fakeLinkchain) handlers(t *testing.T) map[string]http.Handler {
	srv := &rpc.Server{Anonymous: map[string]bool{}}
	ops := linkchainapi.TokenServiceOps(f)
	for op := range ops {
		srv.Anonymous["TokenService/"+op] = true
	}
	srv.Register("TokenService", ops)
	lc := http.NewServeMux()
	lc.Handle("/lc/rpc/", http.StripPrefix("/lc", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c := fakeCall{bearer: strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer "), origin: "http://" + r.Host}
		srv.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), fakeCallKey{}, c)))
	})))
	// The browser part of a sign-in: linkchain sends the browser back to
	// return_url with the one-time code.
	lc.HandleFunc("GET /lc/login/start", func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		back := ""
		if n := len(f.Begins); n > 0 && f.Begins[n-1].ReturnUrl != nil {
			back = *f.Begins[n-1].ReturnUrl
		}
		f.mu.Unlock()
		if back == "" || r.URL.Query().Get("t") != "start-1" {
			http.Error(w, "no login", http.StatusBadRequest)
			return
		}
		http.Redirect(w, r, back+"?code=code-1", http.StatusFound)
	})
	lc.HandleFunc("GET /lc/state", func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		json.NewEncoder(w).Encode(f)
	})
	// expire: the magi tokens expire (the computer slept). clock: the
	// clock moves. end: the session ends at linkchain.
	lc.HandleFunc("POST /lc/expire", func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		f.tokens = map[string]bool{}
		f.mu.Unlock()
	})
	lc.HandleFunc("POST /lc/clock", func(w http.ResponseWriter, r *http.Request) {
		ms, err := strconv.Atoi(r.URL.Query().Get("ms"))
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		f.mu.Lock()
		f.skew = time.Duration(ms) * time.Millisecond
		f.mu.Unlock()
	})
	lc.HandleFunc("POST /lc/end", func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		f.credentials, f.tokens = map[string]bool{}, map[string]bool{}
		f.mu.Unlock()
	})
	// The fake Magi: get-access with a magi token of the fake; other
	// operations are not found.
	magi := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		bearer := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		f.mu.Lock()
		ok := f.tokens[bearer]
		if r.URL.Path == "/rpc/MagiService/get-access" {
			f.MagiBearers = append(f.MagiBearers, bearer)
			if !ok {
				f.MagiRefused++
			}
		}
		f.mu.Unlock()
		if !ok {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusUnauthorized)
			w.Write([]byte(`{"code":401,"message":"token expired"}`))
			return
		}
		if r.URL.Path != "/rpc/MagiService/get-access" {
			http.NotFound(w, r)
			return
		}
		b, err := magiapi.EncodeAccess(magiapi.Access{Operator: false})
		if err != nil {
			t.Error(err)
		}
		w.Header().Set("Content-Type", "application/cbor")
		w.Write(b)
	})
	return map[string]http.Handler{"/lc/": lc, "/rpc/": magi}
}

func call(ctx context.Context) fakeCall { c, _ := ctx.Value(fakeCallKey{}).(fakeCall); return c }

func (f *fakeLinkchain) BeginLogin(ctx context.Context, req linkchainapi.BeginLoginRequest) (linkchainapi.BeginLoginResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.Begins = append(f.Begins, req)
	return linkchainapi.BeginLoginResponse{LoginId: "login-secret-1", Url: call(ctx).origin + "/lc/login/start?t=start-1",
		ExpiresMs: uint64(f.now().Add(10 * time.Minute).UnixMilli())}, nil
}

func (f *fakeLinkchain) PollLogin(ctx context.Context, req linkchainapi.PollLoginRequest) (linkchainapi.PollLoginResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.Polls = append(f.Polls, req)
	switch {
	case req.LoginId != "login-secret-1":
		return linkchainapi.PollLoginResponse{}, rpc.NotFound("unknown login")
	case req.Code == nil:
		return linkchainapi.PollLoginResponse{Status: "needs_code"}, nil
	case *req.Code != "code-1":
		return linkchainapi.PollLoginResponse{Status: "failed"}, nil
	}
	f.credentials["cred-1"] = true
	exp := uint64(f.now().Add(24 * time.Hour).UnixMilli())
	return linkchainapi.PollLoginResponse{Status: "complete", Credential: ptr("cred-1"), Subject: ptr("user:ada@example.local"), ExpiresMs: &exp}, nil
}

// Exchange gives magi-token-N for the audience magi, and a new credential
// cred-N for the audience linkchain (a renewal).
func (f *fakeLinkchain) Exchange(ctx context.Context, req linkchainapi.ExchangeRequest) (linkchainapi.ExchangeResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.Audiences = append(f.Audiences, req.Audience)
	if req.SubjectTokenType != "urn:linkchain:token-type:credential" {
		return linkchainapi.ExchangeResponse{}, rpc.Errorf(400, "credential_type_unsupported")
	}
	if !f.credentials[req.SubjectToken] {
		return linkchainapi.ExchangeResponse{}, rpc.Errorf(401, "credential_invalid: the session ended")
	}
	f.issued++
	life := time.Hour
	tok := fmt.Sprintf("magi-token-%d", f.issued)
	switch req.Audience {
	case "magi":
		f.tokens[tok] = true
	case "linkchain":
		tok, life = fmt.Sprintf("cred-%d", f.issued), 24*time.Hour
		f.credentials[tok] = true
	default:
		return linkchainapi.ExchangeResponse{}, rpc.Errorf(404, "unknown_audience")
	}
	return linkchainapi.ExchangeResponse{Token: tok, Audience: req.Audience, Subject: "user:ada@example.local", Scope: []string{},
		ExpiresMs: uint64(f.now().Add(life).UnixMilli())}, nil
}

func (f *fakeLinkchain) WhoAmI(ctx context.Context, req linkchainapi.WhoAmIRequest) (linkchainapi.WhoAmIResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if !f.credentials[call(ctx).bearer] {
		return linkchainapi.WhoAmIResponse{}, rpc.Errorf(401, "credential_invalid")
	}
	return linkchainapi.WhoAmIResponse{Subject: "user:ada@example.local", Audience: "linkchain", Scope: []string{},
		ExpiresMs: uint64(f.now().Add(24 * time.Hour).UnixMilli()), Name: ptr("Ada")}, nil
}

func (f *fakeLinkchain) EndSession(ctx context.Context, req linkchainapi.EndSessionRequest) (linkchainapi.EndSessionResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.Ended = append(f.Ended, call(ctx).bearer)
	delete(f.credentials, call(ctx).bearer)
	return linkchainapi.EndSessionResponse{}, nil
}

func ptr[T any](v T) *T { return &v }

// linkchainPage is the start of the cases of the linkchain sign-in: the
// sign-in of the page is linkchain at /lc/ of the test server, as
// web.Handler puts it in index.html. The app renders out of the body: the
// test server takes the body as the result.
const linkchainPage = `
document.head.insertAdjacentHTML("beforeend", '<script id="magi-signin" type="application/json">' +
  JSON.stringify({ signin: "linkchain", linkchain_url: location.origin + "/lc" }) + "<\/script>");
const out = [];
const check = (ok, what) => out.push(ok ? "ok" : what);
const until = async (ok) => { for (let i = 0; i < 250 && !(await ok()); i++) await new Promise((r) => setTimeout(r, 20)); };
const state = async () => (await fetch("/lc/state")).json();
const done = () => { const bad = out.filter((x) => x !== "ok"); document.body.textContent = bad.length ? "FAIL " + bad.join("; ") : "PASS " + out.length; };
`

// linkchainSignInCase signs in through the app: the button opens the URL of
// linkchain, linkchain sends the browser back with ?code=, and the page
// takes the credential, exchanges it, and shows the app. Sign out ends the
// session and forgets the credential and the token.
const linkchainSignInCase = linkchainPage + `
const root = document.createElement("div");
root.id = "root";
document.documentElement.append(root);
const code = new URL(location.href).searchParams.get("code");
if (!code) {
  // Before the sign-in: the sign-in page of linkchain asks for the identity.
  await import("/s/@/js/magi/web/src/app.js");
  let button;
  await until(() => (button = [...root.querySelectorAll("button")].find((b) => b.textContent === "Sign in with LinkKeys")));
  if (!button || root.querySelector("#identity")) { check(false, "no linkchain sign-in button: " + root.textContent); done(); }
  else button.click();
} else {
  const s0 = await state();
  check(s0.begins.length === 1, "begins: " + JSON.stringify(s0.begins));
  const b = s0.begins[0] ?? {};
  // The main button lets linkchain use the identity that it remembers.
  check(b.client === "magi" && b.return_url === location.origin + "/test" && b.identity_hint === undefined && b.choose_identity === undefined && b.credential_key === undefined,
    "begin-login: " + JSON.stringify(b));
  check(code === "code-1" && !location.href.includes("login-secret-1"), "return URL: " + location.href);
  check((sessionStorage.getItem("magi.login") ?? "").includes("login-secret-1"), "the tab has no login_id");
  await import("/s/@/js/magi/web/src/app.js");
  const name = () => root.querySelector(".me-name")?.textContent;
  await until(() => name() === "Ada");
  check(name() === "Ada", "no app after the sign-in: " + root.textContent);
  check(!location.search.includes("code"), "the code stays in the URL: " + location.href);
  const s1 = await state();
  const polls = s1.polls.filter((p) => p.code === "code-1");
  check(polls.length === 1 && polls[0].login_id === "login-secret-1", "polls: " + JSON.stringify(s1.polls));
  check(localStorage.getItem("magi.credential") === "cred-1", "credential: " + localStorage.getItem("magi.credential"));
  const token = localStorage.getItem("magi.token");
  check(/^magi-token-\d+$/.test(token ?? "") && s1.audiences.every((a) => a === "magi"), "token " + token + ", exchanges " + s1.audiences.join(","));
  check(s1.magi_bearers.length > 0 && s1.magi_bearers.every((x) => x === token) && s1.magi_refused === 0, "magi calls: " + s1.magi_bearers.join(",") + ", refused " + s1.magi_refused);
  check(sessionStorage.getItem("magi.login") === null, "the login_id stays after the sign-in");
  [...root.querySelectorAll("button")].find((b) => b.textContent === "Sign out")?.click();
  await until(() => [...root.querySelectorAll("button")].some((b) => b.textContent === "Sign in with LinkKeys"));
  const s2 = await state();
  check(s2.ended.length === 1 && s2.ended[0] === "cred-1", "end-session: " + JSON.stringify(s2.ended));
  check(localStorage.getItem("magi.credential") === null && localStorage.getItem("magi.token") === null, "sign out keeps the credential or the token");
  check([...root.querySelectorAll("button")].some((b) => b.textContent === "Sign in with LinkKeys"), "no sign-in after sign out: " + root.textContent);
  check([...root.querySelectorAll("button")].some((b) => b.textContent === "Sign in as someone else"), "no sign-in as someone else after sign out: " + root.textContent);
  done();
}
`

// linkchainSomeoneElseCase: "Sign in as someone else" begins the login with
// choose_identity, so that linkchain shows its page with an empty identity
// field. The rest of the sign-in is the same.
const linkchainSomeoneElseCase = linkchainPage + `
const root = document.createElement("div");
root.id = "root";
document.documentElement.append(root);
const code = new URL(location.href).searchParams.get("code");
if (!code) {
  await import("/s/@/js/magi/web/src/app.js");
  let button;
  await until(() => (button = [...root.querySelectorAll("button")].find((b) => b.textContent === "Sign in as someone else")));
  if (!button) { check(false, "no sign-in as someone else: " + root.textContent); done(); }
  else button.click();
} else {
  const s0 = await state();
  check(s0.begins.length === 1, "begins: " + JSON.stringify(s0.begins));
  const b = s0.begins[0] ?? {};
  check(b.client === "magi" && b.choose_identity === true && b.identity_hint === undefined && b.return_url === location.origin + "/test", "begin-login: " + JSON.stringify(b));
  await import("/s/@/js/magi/web/src/app.js");
  const name = () => root.querySelector(".me-name")?.textContent;
  await until(() => name() === "Ada");
  check(name() === "Ada", "no app after the sign-in: " + root.textContent);
  check(localStorage.getItem("magi.credential") === "cred-1", "credential: " + localStorage.getItem("magi.credential"));
  done();
}
`

// linkchainTokenCases: a Magi call gets a token by exchange; a 401 gets
// one new token and one more try; a page that shows again after the token
// expired gets a new token before a call, and the call needs no sign-in;
// use renews the credential; a refused credential forgets the sign-in.
const linkchainTokenCases = linkchainPage + `
const api = await import("/s/@/js/magi/web/src/api.js");
api.setCredential("cred-0");
const access = async () => { try { await api.magi.getAccess({}); return "ok"; } catch (e) { return "error " + e.code + " " + e.message; } };
check(await access() === "ok", "first call");
let s = await state();
check(s.audiences.join(",") === "magi" && s.magi_refused === 0, "first exchange: " + s.audiences.join(",") + ", refused " + s.magi_refused);

// Magi refuses the token (it expired in a sleep): one exchange, one more try.
await fetch("/lc/expire", { method: "POST" });
check(await access() === "ok", "call after a 401");
s = await state();
check(s.audiences.join(",") === "magi,magi" && s.magi_refused === 1 && api.hasCredential(), "after a 401: " + s.audiences.join(",") + ", refused " + s.magi_refused);

// Hide the page, and move the time past the end of the token. The session
// stays valid. When the page shows, it gets a new token with no call.
let shown = "visible";
Object.defineProperty(document, "visibilityState", { configurable: true, get: () => shown });
shown = "hidden";
document.dispatchEvent(new Event("visibilitychange"));
const realNow = Date.now;
Date.now = () => realNow() + 2 * 3600 * 1000;
await fetch("/lc/clock?ms=" + 2 * 3600 * 1000, { method: "POST" });
await fetch("/lc/expire", { method: "POST" });
shown = "visible";
document.dispatchEvent(new Event("visibilitychange"));
await until(async () => (await state()).audiences.length === 3);
s = await state();
check(s.audiences.length === 3 && s.magi_bearers.length === 3, "no exchange when the page shows: " + s.audiences.join(",") + ", magi calls " + s.magi_bearers.length);
check(await access() === "ok", "call after the page shows");
s = await state();
check(s.magi_refused === 1 && s.magi_bearers.at(-1) === localStorage.getItem("magi.token"), "the call after the page shows got a 401: refused " + s.magi_refused);

// The call was a use more than 10 minutes after the last renewal: the
// credential renews, and the next exchanges use the new one.
await until(() => localStorage.getItem("magi.credential") !== "cred-0");
s = await state();
check(s.audiences.at(-1) === "linkchain" && /^cred-\d+$/.test(localStorage.getItem("magi.credential")) && localStorage.getItem("magi.credential") !== "cred-0",
  "no renewal: " + s.audiences.join(",") + ", credential " + localStorage.getItem("magi.credential"));

// The session ends at linkchain: the exchange after the 401 is refused, and
// the browser forgets the sign-in.
api.setMe({ subject: "user:ada@example.local", name: "Ada" });
await fetch("/lc/end", { method: "POST" });
const r = await access();
check(r.startsWith("error 401"), "call with an ended session: " + r);
check(!api.hasCredential() && localStorage.getItem("magi.credential") === null && localStorage.getItem("magi.token") === null && api.me() === null,
  "the refused credential stays: " + localStorage.getItem("magi.credential"));
Date.now = realNow;
done();
`

func TestLinkchainSignInInBrowser(t *testing.T) {
	f := newFakeLinkchain()
	if got := runInBrowserWith(t, linkchainSignInCase, f.handlers(t)); !strings.HasPrefix(got, "PASS") {
		t.Fatalf("linkchain sign-in: %s", got)
	} else {
		t.Log(got)
	}
}

func TestLinkchainSignInAsSomeoneElseInBrowser(t *testing.T) {
	f := newFakeLinkchain()
	if got := runInBrowserWith(t, linkchainSomeoneElseCase, f.handlers(t)); !strings.HasPrefix(got, "PASS") {
		t.Fatalf("linkchain sign-in as someone else: %s", got)
	} else {
		t.Log(got)
	}
}

func TestLinkchainTokensInBrowser(t *testing.T) {
	f := newFakeLinkchain("cred-0")
	if got := runInBrowserWith(t, linkchainTokenCases, f.handlers(t)); !strings.HasPrefix(got, "PASS") {
		t.Fatalf("linkchain tokens: %s", got)
	} else {
		t.Log(got)
	}
}
