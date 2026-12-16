// Package web serves a small browser client. It is one replaceable client
// of the Magi API; it has no privileges that other clients do not have.
package web

import (
	"crypto/sha256"
	"embed"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io/fs"
	"net/http"
	"net/url"
	"sort"
	"strings"
)

//go:embed static
var static embed.FS

// SignIn is the sign-in that the clients of this installation use. The
// page has it as JSON in the element SignInElement: the web client reads
// it there, and the CLI reads it from the page, before a sign-in. It
// names no secret, so the page needs no token.
type SignIn struct {
	// Kind is "identity" (the identity primitive of Magi) or "linkchain".
	Kind string `json:"signin"`
	// LinkchainURL is the public URL of linkchain, with Kind "linkchain".
	LinkchainURL string `json:"linkchain_url,omitempty"`
}

// SignInElement is the id of the script element of SignIn in the page.
const SignInElement = "magi-signin"

// ParseSignIn gives the SignIn of the values of MAGI_SIGNIN and
// MAGI_LINKCHAIN_PUBLIC_URL. An empty kind is "identity": the sign-in of
// today until the cutover changes the value.
func ParseSignIn(kind, linkchainURL string) (SignIn, error) {
	switch kind {
	case "", "identity":
		return SignIn{Kind: "identity"}, nil
	case "linkchain":
		u, err := url.Parse(linkchainURL)
		if linkchainURL == "" || err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" {
			return SignIn{}, fmt.Errorf("MAGI_SIGNIN=linkchain needs MAGI_LINKCHAIN_PUBLIC_URL, the public URL of linkchain (got %q)", linkchainURL)
		}
		return SignIn{Kind: "linkchain", LinkchainURL: strings.TrimRight(linkchainURL, "/")}, nil
	}
	return SignIn{}, fmt.Errorf("MAGI_SIGNIN is %q: use identity or linkchain", kind)
}

// Handler serves index.html at "/" and the other files under
// "/s/<content hash>/". A new build has new file URLs, so caches (also
// caches between the browser and Magi) never mix files of two builds.
// "/web-version" gives the content hash: an open page compares it with the
// hash of its own files, and offers a reload after a new build (an old page
// keeps its old code until it loads again). index.html has signIn.
func Handler(signIn SignIn) http.Handler {
	sub, _ := fs.Sub(static, "static")
	hash := contentHash(sub)
	prefix := "/s/" + hash + "/"
	index, _ := fs.ReadFile(sub, "index.html")
	// index.html names each file as /s/@/<path>: in links, in scripts,
	// and in the import map.
	page := strings.ReplaceAll(string(index), "/s/@/", prefix)
	// json.Marshal escapes <, >, and &, so the value cannot end the
	// element. The type makes it data: the browser does not run it.
	config, _ := json.Marshal(signIn)
	page = strings.Replace(page, "</head>", `<script id="`+SignInElement+`" type="application/json">`+string(config)+"</script>\n</head>", 1)
	files := http.StripPrefix(prefix, http.FileServer(http.FS(sub)))
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasPrefix(r.URL.Path, prefix):
			w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
			files.ServeHTTP(w, r)
		case r.URL.Path == "/web-version":
			w.Header().Set("Cache-Control", "no-store")
			w.Header().Set("Content-Type", "text/plain; charset=utf-8")
			w.Write([]byte(hash))
		case r.URL.Path == "/" || r.URL.Path == "/index.html":
			w.Header().Set("Cache-Control", "no-cache")
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			w.Write([]byte(page))
		default:
			http.NotFound(w, r)
		}
	})
}

func contentHash(fsys fs.FS) string {
	var names []string
	fs.WalkDir(fsys, ".", func(p string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			names = append(names, p)
		}
		return nil
	})
	sort.Strings(names)
	h := sha256.New()
	for _, n := range names {
		b, _ := fs.ReadFile(fsys, n)
		h.Write([]byte(n))
		h.Write([]byte{0})
		h.Write(b)
	}
	return hex.EncodeToString(h.Sum(nil))[:16]
}
