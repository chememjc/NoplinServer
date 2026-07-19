package web

import (
	"bytes"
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
			node.Destination = cleanURL(node.Destination, resolve)
		case *ast.Image:
			node.Destination = cleanURL(node.Destination, resolve)
		}
		return ast.WalkContinue, nil
	})
}

// cleanURL returns a safe destination for dest. Joplin `:/<id>` resource links
// are rewritten via resolve when one is provided; otherwise scheme rules apply:
// http/https/mailto and relative URLs pass, data: is allowed only for images
// (data:image/*), and everything else (javascript:, data:text/html, vbscript:,
// file:, …) is neutralized to "#".
func cleanURL(dest []byte, resolve func(string) string) []byte {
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
		if strings.HasPrefix(strings.ToLower(s), "data:image/") {
			return dest
		}
	}
	return []byte("#")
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

// renderMarkdownWithResources renders markdown to sanitized HTML, additionally
// rewriting Joplin `:/<resourceId>` links via resolve when non-nil (used by the
// public publish page to point resource images at its streaming sub-route).
func (h *Handler) renderMarkdownWithResources(src string, resolve func(string) string) template.HTML {
	pc := parser.NewContext()
	if resolve != nil {
		pc.Set(resourceResolverKey, resolve)
	}
	var buf bytes.Buffer
	if err := h.md.Convert([]byte(src), &buf, parser.WithContext(pc)); err != nil {
		return template.HTML(template.HTMLEscapeString(src))
	}
	return template.HTML(buf.String())
}
