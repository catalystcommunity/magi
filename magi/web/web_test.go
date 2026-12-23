package web

import (
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"
)

func TestVersionedFiles(t *testing.T) {
	h := Handler(SignIn{LinkchainURL: "https://linkchain.example.local"})
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("GET", "/", nil))
	page := rec.Body.String()
	if rec.Code != 200 || rec.Header().Get("Cache-Control") != "no-cache" {
		t.Fatalf("index %d %q", rec.Code, rec.Header().Get("Cache-Control"))
	}
	m := regexp.MustCompile(`src="(/s/[0-9a-f]{16}/js/[^"]+)"`).FindStringSubmatch(page)
	if m == nil || !strings.Contains(page, `href="/s/`) || strings.Contains(page, "/s/@/") {
		t.Fatalf("index does not use versioned paths: %s", page)
	}
	// The import map names the versioned Solid files, and they exist.
	for _, f := range regexp.MustCompile(`"(/s/[0-9a-f]{16}/(?:vendor|js)/[^"]+\.js)"`).FindAllStringSubmatch(page, -1) {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest("GET", f[1], nil))
		if rec.Code != 200 {
			t.Fatalf("%s: %d", f[1], rec.Code)
		}
	}
	// /web-version gives the hash of the files that the page names, and no
	// cache keeps it.
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("GET", "/web-version", nil))
	if rec.Code != 200 || rec.Header().Get("Cache-Control") != "no-store" || !strings.HasPrefix(m[1], "/s/"+rec.Body.String()+"/") {
		t.Fatalf("web-version %d %q %q for %s", rec.Code, rec.Header().Get("Cache-Control"), rec.Body.String(), m[1])
	}
	if !strings.Contains(page, `"solid-js": "/s/`) {
		t.Fatalf("no import map for solid-js: %s", page)
	}
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("GET", m[1], nil))
	if rec.Code != 200 || !strings.Contains(rec.Header().Get("Cache-Control"), "immutable") {
		t.Fatalf("script %d %q", rec.Code, rec.Header().Get("Cache-Control"))
	}
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("GET", "/js/magi/web/src/app.js", nil))
	if rec.Code != 404 {
		t.Fatalf("unversioned path %d", rec.Code)
	}
}

func TestInjectionPage(t *testing.T) {
	h := Handler(SignIn{LinkchainURL: "https://linkchain.example.local"})
	// Get the index page to find the versioned paths.
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("GET", "/", nil))
	if rec.Code != 200 {
		t.Fatalf("index %d", rec.Code)
	}
	page := rec.Body.String()
	m := regexp.MustCompile(`src="(/s/[0-9a-f]{16}/js/[^"]+)"`).FindStringSubmatch(page)
	if m == nil {
		t.Fatalf("no versioned script in index")
	}
	// Fetch the versioned scripts from the index.
	var appJS string
	for _, f := range regexp.MustCompile(`"(/s/[0-9a-f]{16}/(?:vendor|js)/[^"]+\.js)"`).FindAllStringSubmatch(page, -1) {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest("GET", f[1], nil))
		if rec.Code != 200 {
			t.Fatalf("%s: %d", f[1], rec.Code)
		}
		body := rec.Body.String()
		if strings.Contains(f[1], "app.js") {
			appJS = body
		}
	}
	// Derive the base path from the app.js path.
	appPath := regexp.MustCompile(`src="(/s/[0-9a-f]{16}/js/magi/web/src/app\.js)"`).FindStringSubmatch(page)
	if len(appPath) < 2 {
		t.Fatalf("cannot find app.js path in index")
	}
	basePath := strings.TrimSuffix(appPath[1], "app.js")
	reviewPath := basePath + "review.js"
	apiPath := basePath + "api.js"
	// Fetch review.js and api.js.
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("GET", reviewPath, nil))
	if rec.Code != 200 {
		t.Fatalf("review.js: %d", rec.Code)
	}
	reviewJS := rec.Body.String()
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("GET", apiPath, nil))
	if rec.Code != 200 {
		t.Fatalf("api.js: %d", rec.Code)
	}
	apiJS := rec.Body.String()
	// app.js should contain the injections tab in the navigation.
	if !strings.Contains(appJS, `"injections"`) {
		t.Fatalf("app.js missing injections")
	}
	if !strings.Contains(appJS, "Injections") {
		t.Fatalf("app.js missing label")
	}
	// review.js should contain the heading and functions.
	if !strings.Contains(reviewJS, "Prompt injection review") {
		t.Fatalf("review.js missing heading")
	}
	if !strings.Contains(reviewJS, "listInjectionDetections") {
		t.Fatalf("review.js missing listInjectionDetections")
	}
	if !strings.Contains(reviewJS, "dismissInjectionDetection") {
		t.Fatalf("review.js missing dismissInjectionDetection")
	}
	// api.js should contain "injections" in the View type and views array.
	count := strings.Count(apiJS, `"injections"`)
	if count < 1 {
		t.Fatalf("api.js missing injections")
	}
}

// The built client has the page of the inference hosts: the route, the
// call, the facts of each host, and the hosts of each model.
func TestInferenceHostsPage(t *testing.T) {
	h := Handler(SignIn{LinkchainURL: "https://linkchain.example.local"})
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("GET", "/", nil))
	m := regexp.MustCompile(`src="(/s/[0-9a-f]{16}/js/magi/web/src/)app\.js"`).FindStringSubmatch(rec.Body.String())
	if m == nil {
		t.Fatal("no versioned app.js in the index")
	}
	get := func(name string) string {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest("GET", m[1]+name, nil))
		if rec.Code != 200 {
			t.Fatalf("%s: %d", name, rec.Code)
		}
		return rec.Body.String()
	}
	admin, app, api := get("admin.js"), get("app.js"), get("api.js")
	for _, want := range []string{"Inference hosts", "adminInferenceHosts", "#/admin-hosts", "gpu-bar", "modelFiles", "Not loaded", "Hashing",
		"Models", "r.models", "Pinned to", "can load", "no room", "busy with the work of its owner"} {
		if !strings.Contains(admin, want) {
			t.Errorf("admin.js has no %q", want)
		}
	}
	if !strings.Contains(app, `"admin-hosts"`) || !strings.Contains(app, "AdminHosts") {
		t.Error("app.js has no route to the inference hosts")
	}
	if !strings.Contains(api, `"admin-hosts"`) {
		t.Error("api.js does not know the view admin-hosts")
	}
}

// The page has the sign-in of the installation as JSON: the web client and
// the CLI read it there before a sign-in, with no token. People sign in
// through linkchain, so its URL is required.
func TestPageHasTheSignIn(t *testing.T) {
	for _, c := range []struct {
		url  string
		want string
	}{
		{"https://linkchain.example.local/", `{"linkchain_url":"https://linkchain.example.local"}`},
		{"http://linkchain.example.local:8080", `{"linkchain_url":"http://linkchain.example.local:8080"}`},
	} {
		s, err := ParseSignIn(c.url)
		if err != nil {
			t.Fatalf("%q: %v", c.url, err)
		}
		rec := httptest.NewRecorder()
		Handler(s).ServeHTTP(rec, httptest.NewRequest("GET", "/", nil))
		want := `<script id="magi-signin" type="application/json">` + c.want + `</script>`
		if page := rec.Body.String(); rec.Code != 200 || !strings.Contains(page, want) || strings.Index(page, want) > strings.Index(page, "</head>") {
			t.Fatalf("%q: the page has no %s in its head:\n%s", c.url, want, page)
		}
	}
	for _, u := range []string{"", "linkchain.example.local", "ftp://linkchain.example.local"} {
		if _, err := ParseSignIn(u); err == nil || !strings.Contains(err.Error(), "MAGI_LINKCHAIN_PUBLIC_URL") {
			t.Errorf("MAGI_LINKCHAIN_PUBLIC_URL=%q: err = %v", u, err)
		}
	}
	// A value cannot end the element.
	rec := httptest.NewRecorder()
	Handler(SignIn{LinkchainURL: "https://example.local/</script><script>x()"}).ServeHTTP(rec, httptest.NewRequest("GET", "/", nil))
	if strings.Contains(rec.Body.String(), "<script>x()") {
		t.Fatal("the sign-in value ends its element")
	}
}
