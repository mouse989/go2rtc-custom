package openapi

import (
	"net/http"

	"github.com/AlexxIT/go2rtc/docs"
)

// DocsPath serves the open API guide (docs/open-api.md, embedded in the
// binary) to logged-in users who may open the API Docs page:
//
//	GET /api/open-docs             the Markdown, to read on the page
//	GET /api/open-docs?download=1  the same as a file download
//
// Not under /api/open/v1/: that prefix is for key-authenticated callers; this
// is behind the normal login (tab "api_docs" or admin).
const DocsPath = "/api/open-docs"

func handleDocs(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	w.Header().Set("Content-Type", "text/markdown; charset=utf-8")
	w.Header().Set("Cache-Control", "no-cache")
	if r.URL.Query().Get("download") != "" {
		w.Header().Set("Content-Disposition", `attachment; filename="open-api.md"`)
	}
	_, _ = w.Write(docs.OpenAPIMarkdown)
}
