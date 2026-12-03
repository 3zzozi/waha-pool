// Package ui is the built-in web dashboard: one HTML shell plus a small
// vanilla JavaScript app and CSS, all embedded in the binary (no Node, no
// CDN, no third-party scripts). It talks only to the local API, with the
// session cookie and CSRF token issued by the api package.
package ui

import (
	"embed"
	"html/template"
	"io/fs"
	"net/http"

	"github.com/3zzozi/waha-pool/internal/api"
	"github.com/3zzozi/waha-pool/internal/i18n"
	"github.com/3zzozi/waha-pool/internal/service"
	"github.com/3zzozi/waha-pool/internal/version"
)

//go:embed templates/*.html
var templates embed.FS

//go:embed static
var static embed.FS

var shell = template.Must(template.New("index.html").ParseFS(templates, "templates/index.html"))

// New returns the dashboard handler.
func New(srv *api.Server, svc *service.Service) http.Handler {
	staticFS, _ := fs.Sub(static, "static")
	files := http.StripPrefix("/static/", http.FileServer(http.FS(staticFS)))
	mux := http.NewServeMux()
	mux.Handle("GET /static/", files)
	mux.HandleFunc("GET /i18n.json", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		_ = jsonEncode(w, i18n.Table(lang(r, svc)))
	})
	mux.HandleFunc("GET /{$}", func(w http.ResponseWriter, r *http.Request) {
		l := lang(r, svc)
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_ = shell.Execute(w, map[string]any{
			"Lang": l, "Dir": i18n.Dir(l), "CSRF": srv.CSRFToken(r), "Version": version.Get().Version,
			"Title": i18n.T(l, "app.name"), "Tagline": i18n.T(l, "app.tagline"), "Skip": i18n.T(l, "nav.skip"),
			"Loading": i18n.T(l, "common.loading"),
		})
	})
	return mux
}

// lang picks the dashboard language: the waha_lang cookie (set by the
// language switch), then the configured language, then English.
func lang(r *http.Request, svc *service.Service) string {
	if c, err := r.Cookie("waha_lang"); err == nil {
		for _, l := range i18n.Languages {
			if c.Value == l {
				return l
			}
		}
	}
	if l := svc.Config().UI.Language; l != "" {
		return l
	}
	return "en"
}
