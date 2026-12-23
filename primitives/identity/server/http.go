package server

import (
	"html/template"
	"net/http"
	"net/url"
)

// Routes adds the browser routes to m: the home domain sends the browser
// back to /login/grant/callback after an act-as approval.
func (s *Service) Routes(m *http.ServeMux) {
	m.HandleFunc("GET /login/grant/callback", s.grantCallback)
}

var page = template.Must(template.New("p").Parse(`<!doctype html>
<html lang="en"><head><meta charset="utf-8"><meta name="viewport" content="width=device-width, initial-scale=1">
<title>Magi</title><style>body{font-family:system-ui,sans-serif;max-width:32rem;margin:3rem auto;padding:0 1rem;line-height:1.5}</style></head><body>
<h1>{{.Title}}</h1>{{if .Text}}<p>{{.Text}}</p>{{end}}
{{if .Back}}<p><a href="{{.Back}}">Back to Magi</a></p>{{end}}
</body></html>`))

type view struct {
	Title, Text, Back string
}

func render(w http.ResponseWriter, code int, v view) {
	h := w.Header()
	h.Set("Content-Type", "text/html; charset=utf-8")
	h.Set("Cache-Control", "no-store")
	// The callback URL has the grant id and the nonce: other origins do
	// not get it as a referrer.
	h.Set("Referrer-Policy", "same-origin")
	h.Set("X-Frame-Options", "DENY")
	h.Set("Content-Security-Policy", "default-src 'none'; style-src 'unsafe-inline'; form-action 'none'; frame-ancestors 'none'")
	w.WriteHeader(code)
	page.Execute(w, v)
}

func (s *Service) origin() string {
	u, err := url.Parse(s.PublicURL)
	if err != nil {
		return ""
	}
	return u.Scheme + "://" + u.Host
}
