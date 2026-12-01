package wk

import (
	_ "embed"
	"html/template"
	"net/http"
	"net/url"
	"strings"
)

//go:embed help.html
var helpHTML string

var helpPage = template.Must(template.New("help").Parse(helpHTML))

// help is the page at the root: how to point Wanderer, wanderer-notifier
// and an SSE client at this API. No client of wanderer-kills asks for the
// root; every other unknown path still answers wanderer-kills' 404.
func (s *Server) help(w http.ResponseWriter, r *http.Request) {
	base := baseURL(r)
	h := w.Header()
	h.Set("Content-Type", "text/html; charset=utf-8")
	h.Set("Cache-Control", "public, max-age=300")
	helpPage.Execute(w, map[string]string{
		"Base": base,
		"WS":   "ws" + strings.TrimPrefix(base, "http"),
	})
}

// baseURL is the address the client reached this API at, as far as the
// request tells. Through the Gateway the scheme is in X-Forwarded-Proto,
// and the /wanderer prefix the Gateway strips is in X-Forwarded-Prefix,
// which the HTTPRoute sets (Envoy does not pass the original path on). The
// page's script corrects both from the browser's location; this is for
// curl and the like.
func baseURL(r *http.Request) string {
	scheme := "http"
	if r.TLS != nil {
		scheme = "https"
	}
	if p := r.Header.Get("X-Forwarded-Proto"); p == "http" || p == "https" {
		scheme = p
	}
	prefix := ""
	if p := r.Header.Get("X-Forwarded-Prefix"); strings.HasPrefix(p, "/") {
		if u, err := url.Parse(p); err == nil {
			prefix = strings.TrimRight(u.Path, "/")
		}
	}
	return scheme + "://" + r.Host + prefix
}
