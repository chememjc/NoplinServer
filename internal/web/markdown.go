package web

import (
	"bytes"
	"errors"
	"html/template"
	"regexp"
	"strings"

	"github.com/yuin/goldmark/ast"
	"github.com/yuin/goldmark/parser"
	"github.com/yuin/goldmark/text"
)

// M9: goldmark does not sanitize link/image destinations. Without this an
// authored note could smuggle `javascript:`, `data:text/html`, `vbscript:` or
// `file:` URLs into the rendered HTML (both the authenticated note view and the
// public publish page share this pipeline). urlSanitizer is an AST transformer
// that blanks any destination whose scheme is not explicitly allowed. Raw HTML
// stays escaped (goldmark WithUnsafe is deliberately OFF), so this transformer
// is the only place link/image URLs enter the DOM.

// resourceResolverKey carries an optional Joplin-resource URL rewriter through
// the parser context. The public publish page sets it so `:/<resourceId>`
// links resolve to its streaming sub-route; the authenticated view leaves it
// nil and such links are passed through untouched (they simply do not resolve).
var resourceResolverKey = parser.NewContextKey()

// resourceIDRe matches the leading 32-hex Joplin resource id in a `:/…` link.
var resourceIDRe = regexp.MustCompile(`^[0-9a-f]{32}`)

// Math nodes (internal/mathext) are deliberately not visited: they carry TeX,
// not URLs, and their MathML is sanitized where it is generated — by a
// re-serializer that emits no href-bearing element at all. There is nothing here
// for this transformer to clean, and reaching into them would only create a
// second, weaker copy of that rule.
type urlSanitizer struct{}

func (urlSanitizer) Transform(doc *ast.Document, _ text.Reader, pc parser.Context) {
	var resolve func(string) string
	if v := pc.Get(resourceResolverKey); v != nil {
		resolve, _ = v.(func(string) string)
	}
	_ = ast.Walk(doc, func(n ast.Node, entering bool) (ast.WalkStatus, error) {
		if !entering {
			return ast.WalkContinue, nil
		}
		switch node := n.(type) {
		case *ast.Link:
			node.Destination = cleanURL(node.Destination, resolve, false)
		case *ast.Image:
			node.Destination = cleanURL(node.Destination, resolve, true)
		}
		return ast.WalkContinue, nil
	})
}

// dataImageSubtypes are the only data:image/* media types permitted, and only
// in an <img> destination. SVG is deliberately excluded: an inline SVG can carry
// scripts, so `data:image/svg+xml` is treated like any other unsafe scheme.
var dataImageSubtypes = []string{"png", "jpeg", "gif", "webp"}

// cleanURL returns a safe destination for dest. Joplin `:/<id>` resource links
// are rewritten via resolve when one is provided; otherwise scheme rules apply:
// http/https/mailto and relative URLs pass, and everything else (javascript:,
// data:text/html, vbscript:, file:, …) is neutralized to "#". data: URLs are
// allowed ONLY for images (isImage), and only for the raster subtypes in
// dataImageSubtypes — never as a link (<a href>) destination, and never SVG.
func cleanURL(dest []byte, resolve func(string) string, isImage bool) []byte {
	s := string(dest)
	if strings.HasPrefix(s, ":/") {
		if resolve != nil {
			if id := resourceIDRe.FindString(s[2:]); id != "" {
				return []byte(resolve(id))
			}
		}
		return dest // no rewriter (authenticated view): leave untouched.
	}
	switch scheme(s) {
	case "", "http", "https", "mailto":
		return dest
	case "data":
		if isImage && allowedDataImage(s) {
			return dest
		}
	}
	return []byte("#")
}

// allowedDataImage reports whether s is a data: URL for one of the permitted
// raster image subtypes (dataImageSubtypes). The subtype must be delimited by
// the media-type terminator (';' for parameters or ',' for the payload) so that
// e.g. "data:image/svg+xml" is not matched by the "png"/"gif" prefixes.
func allowedDataImage(s string) bool {
	const prefix = "data:image/"
	low := strings.ToLower(s)
	if !strings.HasPrefix(low, prefix) {
		return false
	}
	rest := low[len(prefix):]
	for _, sub := range dataImageSubtypes {
		if strings.HasPrefix(rest, sub) &&
			(len(rest) == len(sub) || rest[len(sub)] == ';' || rest[len(sub)] == ',') {
			return true
		}
	}
	return false
}

// scheme returns the lowercase URL scheme of s per RFC 3986, or "" when s has
// no scheme (a relative reference). It does not use net/url so that odd inputs
// like ":/id" or "//host" are classified as relative rather than erroring.
func scheme(s string) string {
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9',
			c == '+', c == '-', c == '.':
			continue
		case c == ':' && i > 0:
			return strings.ToLower(s[:i])
		default:
			return "" // first non-scheme char before any ':' => relative.
		}
	}
	return ""
}

// renderMarkdown converts note body markdown to safe HTML for the authenticated
// view (raw HTML escaped; URLs sanitized by urlSanitizer). Resource links are
// left as-is.
func (h *Handler) renderMarkdown(src string) template.HTML {
	return h.renderMarkdownWithResources(src, nil)
}

// maxRenderedBytes caps the HTML a single note may render to. Markdown can
// amplify its input (a MathML formula, a highlighted code token), and the note
// is re-rendered on every request including unauthenticated public-share GETs,
// so an unbounded expansion is a memory-exhaustion lever. Past this cap the
// render is abandoned and the escaped source is served instead — safe, and
// bounded by the note size rather than its expansion. 8 MiB is far above any
// genuine note's rendered size (the math extension has its own per-document
// budget; this is the catch-all backstop).
const maxRenderedBytes = 8 << 20

// errRenderTooLarge aborts Convert once the output passes maxRenderedBytes.
var errRenderTooLarge = errors.New("web: rendered output exceeds cap")

// cappedWriter fails the write (and thus Convert) once total exceeds cap.
type cappedWriter struct {
	buf *bytes.Buffer
	cap int
}

func (c *cappedWriter) Write(p []byte) (int, error) {
	if c.buf.Len()+len(p) > c.cap {
		return 0, errRenderTooLarge
	}
	return c.buf.Write(p)
}

// renderMarkdownWithResources renders markdown to sanitized HTML, additionally
// rewriting Joplin `:/<resourceId>` links via resolve when non-nil (used by the
// public publish page to point resource images at its streaming sub-route).
func (h *Handler) renderMarkdownWithResources(src string, resolve func(string) string) template.HTML {
	pc := parser.NewContext()
	if resolve != nil {
		pc.Set(resourceResolverKey, resolve)
	}
	var buf bytes.Buffer
	if err := h.md.Convert([]byte(src), &cappedWriter{buf: &buf, cap: maxRenderedBytes}, parser.WithContext(pc)); err != nil {
		return template.HTML(template.HTMLEscapeString(src))
	}
	return template.HTML(buf.String())
}
