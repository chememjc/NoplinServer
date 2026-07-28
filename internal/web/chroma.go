package web

import (
	"bytes"
	"html/template"
	"net/http"

	chromahtml "github.com/alecthomas/chroma/v2/formatters/html"
	"github.com/alecthomas/chroma/v2/styles"
)

// chromaStyleName is the chroma style whose class definitions back both the
// /css/chroma.css stylesheet and the inline copy on the public publish page.
// Changing it changes only colors: the markup carries class names, never inline
// styles (chromahtml.WithClasses in web.go), which is what lets highlighting
// work under the public page's `default-src 'none'` policy.
const chromaStyleName = "github"

// chromaCSS is the generated syntax-highlighting stylesheet. It is built once at
// init: the output depends on nothing but the style name, and the public page
// needs it as a template.CSS to inline (its CSP allows no external stylesheet).
var chromaCSS = buildChromaCSS()

// chromaCSSBytes is the same stylesheet as a response body.
var chromaCSSBytes = []byte(chromaCSS)

func buildChromaCSS() template.CSS {
	style := styles.Get(chromaStyleName)
	if style == nil {
		style = styles.Fallback
	}
	var buf bytes.Buffer
	// WithClasses must match the formatter options used by the markdown
	// pipeline, or the emitted class names and this stylesheet disagree.
	if err := chromahtml.New(chromahtml.WithClasses(true)).WriteCSS(&buf, style); err != nil {
		return ""
	}
	return template.CSS(buf.String())
}

// handleChromaCSS serves the syntax-highlighting stylesheet for the
// authenticated UI. It is public (the login pages use the same layout) and
// carries no user data, so it is cacheable.
func (h *Handler) handleChromaCSS(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/css; charset=utf-8")
	w.Header().Set("Cache-Control", "public, max-age=86400")
	w.Write(chromaCSSBytes)
}
