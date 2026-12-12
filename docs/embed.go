// Package docs embeds the documents the running server serves itself.
package docs

import _ "embed"

// OpenAPIMarkdown is docs/open-api.md — the guide to /api/open/v1, shown on
// the API Docs page and downloadable from it.
//
//go:embed open-api.md
var OpenAPIMarkdown []byte
