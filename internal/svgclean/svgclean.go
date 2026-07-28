// Package svgclean sanitizes an admin-uploaded SVG so it is safe to store and
// later serve as a branding asset (logo/favicon) to arbitrary visitors.
//
// SVG is an XML dialect that can carry an active-content payload: <script>,
// event-handler attributes (onload, onclick, ...), <foreignObject>-embedded
// HTML, <style> blocks with CSS url()/expression() tricks, SMIL animations
// that retarget an href over time, and href/xlink:href references that pull
// in external resources or run javascript: URLs. None of that is needed to
// render a static logo, so Clean parses the document as XML and rebuilds it
// from an allowlist: known-dangerous elements are dropped with their entire
// subtree, dangerous attributes are stripped, and anything that fails to
// parse as well-formed, single-root XML is rejected outright rather than
// best-effort repaired.
//
// This is a structural sanitizer, not a CSS or ECMAScript parser: it does not
// attempt to sanitize the contents of a <style> block or a "style" attribute
// value, since doing that safely requires a real CSS parser. Both are simply
// dropped.
//
// Output is written by hand rather than through xml.Encoder.EncodeToken:
// Go's Encoder re-derives its own namespace-prefix bindings for namespaced
// names and is well known to mishandle re-emitting a document that already
// declares its own xmlns/xmlns:xlink attributes (it invents duplicate,
// mangled declarations). Decoding with Decoder.RawToken instead of Token
// sidesteps that entirely: element/attribute names keep their original
// literal prefix (e.g. "xlink") rather than being resolved to a namespace
// URI, so serialization is just "prefix:local" text reconstruction and an
// xmlns declaration round-trips as the ordinary attribute it already is.
// The cost is that RawToken does not itself verify that start/end tags
// match or that every opened element gets closed, so Clean tracks the open
// element stack itself and rejects on any mismatch.
package svgclean

import (
	"bytes"
	"encoding/xml"
	"fmt"
	"io"
	"regexp"
	"strings"
)

// dropAlways lists element local names (lowercased) that are removed along
// with their entire subtree regardless of attributes:
//   - script: direct code execution.
//   - foreignObject: embeds arbitrary foreign-namespace content, typically
//     HTML, inside the SVG tree — the classic sandbox escape.
//   - iframe, object, embed: not part of the SVG spec but accepted by some
//     renderers inside foreignObject-less contexts; each can load another
//     document or plugin.
//   - style: CSS can exfiltrate data or execute behavior via url(),
//     @import, or (legacy IE) expression(); dropping the whole element is
//     the only sound option without a CSS parser.
var dropAlways = map[string]bool{
	"script":        true,
	"foreignobject": true,
	"iframe":        true,
	"object":        true,
	"embed":         true,
	"style":         true,
	// handler is SVG Tiny 1.2's script-binding element; obscure, but some
	// renderers honor it and a logo never needs it.
	"handler": true,
}

// animationElements are the SMIL animation elements that can retarget an
// unrelated attribute — most dangerously attributeName="href" or
// "xlink:href" — to an attacker-chosen value over time. That bypasses any
// static check of the target element's own href attribute entirely, so an
// animation element found doing this is dropped whole rather than merely
// having its own attributes cleaned.
var animationElements = map[string]bool{
	"animate":          true,
	"animatecolor":     true,
	"animatemotion":    true,
	"animatetransform": true,
	"set":              true,
}

// dataImageRe matches the data: URI prefixes allowed as an href value on
// <use>/<image> in place of a same-document "#fragment" reference: inline
// raster image formats only. This intentionally excludes "image/svg+xml"
// (which could smuggle another active SVG document) and non-image schemes.
var dataImageRe = regexp.MustCompile(`(?i)^data:image/(png|jpeg|jpg|gif|webp)[;,]`)

// defaultMaxLen is used when the caller passes maxLen <= 0.
const defaultMaxLen = 1 << 20 // 1 MiB

// svgNS is the SVG namespace; a default-namespace declaration to anything else
// is rejected (see checkDefaultNS).
const svgNS = "http://www.w3.org/2000/svg"

// checkDefaultNS rejects a default-namespace declaration (xmlns="…") whose
// value is anything but the SVG namespace. Prefixed declarations (xmlns:foo)
// are not checked here: names are dropped by local part regardless of prefix
// (dropAlways, isHrefAttr, attrTargetsHref all ignore the prefix), so a
// rebound prefix cannot smuggle a dangerous element or attribute past them.
func checkDefaultNS(attrs []xml.Attr) error {
	for _, a := range attrs {
		if a.Name.Space == "" && a.Name.Local == "xmlns" {
			if a.Value != "" && a.Value != svgNS {
				return fmt.Errorf("svgclean: non-SVG default namespace %q", a.Value)
			}
		}
	}
	return nil
}

// Clean parses in as XML, rejects it outright if it is malformed, oversized,
// carries a DOCTYPE, or does not have <svg> as its root element, and
// otherwise returns a rebuilt document with dangerous elements and
// attributes removed. The output of Clean always passes Clean again
// unchanged (idempotent), which is exercised in the tests as a fixed point.
func Clean(in []byte, maxLen int) ([]byte, error) {
	if maxLen <= 0 {
		maxLen = defaultMaxLen
	}
	if len(in) > maxLen {
		return nil, fmt.Errorf("svgclean: input is %d bytes, exceeds limit of %d", len(in), maxLen)
	}

	dec := xml.NewDecoder(bytes.NewReader(in))
	// Strict is already the NewDecoder default; set explicitly because it is
	// load-bearing here — Strict=false would invent missing end tags and
	// pass through malformed character entities instead of erroring.
	dec.Strict = true
	// Never let the document choose its own decoding charset.
	dec.CharsetReader = nil
	// Leave Entity nil: only the five predefined XML entities (&amp; &lt;
	// &gt; &apos; &quot;) plus ordinary numeric character references are
	// recognized. Go's decoder does not parse or expand DOCTYPE-declared
	// <!ENTITY> definitions at all regardless of this map, so a
	// "billion laughs" payload's entity references fail to resolve and the
	// document is rejected as malformed — the explicit DOCTYPE rejection
	// below exists as defense in depth, not as the only guard.
	dec.Entity = nil

	var out bytes.Buffer

	var openStack []xml.Name // real (name-matched) nesting of every open element
	skipDepth := 0           // >0 while discarding a dropped element's subtree
	seenRoot := false
	rootClosed := false

	for {
		tok, err := dec.RawToken()
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("svgclean: malformed XML: %w", err)
		}

		switch t := tok.(type) {
		case xml.Directive:
			// DOCTYPE (and any other markup declaration) is rejected
			// outright: an internal subset can declare entities (XXE /
			// billion-laughs) or SYSTEM/PUBLIC external references.
			return nil, fmt.Errorf("svgclean: DOCTYPE and other directives are not allowed")

		case xml.ProcInst:
			// Drop processing instructions, including the XML declaration
			// and <?xml-stylesheet?> (which can load an external
			// stylesheet). None are needed to render an SVG.
			continue

		case xml.Comment:
			continue

		case xml.StartElement:
			if rootClosed {
				return nil, fmt.Errorf("svgclean: content after the root element is closed")
			}
			if !seenRoot {
				if !strings.EqualFold(t.Name.Local, "svg") {
					return nil, fmt.Errorf("svgclean: root element must be <svg>, got <%s>", t.Name.Local)
				}
				seenRoot = true
			}
			openStack = append(openStack, t.Name)

			if skipDepth > 0 {
				skipDepth++
				continue
			}

			local := strings.ToLower(t.Name.Local)
			switch {
			case dropAlways[local]:
				skipDepth = 1
				continue
			case animationElements[local] && attrTargetsHref(t.Attr):
				skipDepth = 1
				continue
			case (local == "use" || local == "image") && hasDisallowedHref(t.Attr):
				skipDepth = 1
				continue
			}

			// The element survives. Reject it if it declares a non-SVG default
			// namespace: this is a blocklist, so it keeps unknown tags (<img>,
			// <meta>, <p>) that are inert in the SVG namespace but become active
			// when a subtree — or the root — is switched to the XHTML namespace
			// via xmlns=. A <meta http-equiv="refresh"> inside an xhtml <g>
			// would otherwise survive and redirect anyone who opens the asset.
			// (Elements in a dropped subtree never reach here, so a stray xmlns
			// inside e.g. a <foreignObject> is simply discarded with it.)
			if err := checkDefaultNS(t.Attr); err != nil {
				return nil, err
			}

			writeStartTag(&out, t.Name, cleanAttrs(local, t.Attr))

		case xml.EndElement:
			// RawToken does not check that end tags match their start tags
			// or that every element gets closed; do that ourselves so
			// "malformed XML" is actually rejected rather than silently
			// reshuffled.
			if len(openStack) == 0 {
				return nil, fmt.Errorf("svgclean: malformed XML: unmatched end tag </%s>", t.Name.Local)
			}
			top := openStack[len(openStack)-1]
			if top != t.Name {
				return nil, fmt.Errorf("svgclean: malformed XML: end tag </%s> does not match start tag <%s>", t.Name.Local, top.Local)
			}
			openStack = openStack[:len(openStack)-1]

			if skipDepth > 0 {
				skipDepth--
				continue
			}
			writeEndTag(&out, t.Name)
			if len(openStack) == 0 {
				rootClosed = true
			}

		case xml.CharData:
			if skipDepth > 0 {
				continue
			}
			if rootClosed && len(bytes.TrimSpace(t)) > 0 {
				return nil, fmt.Errorf("svgclean: content after the root element is closed")
			}
			if err := xml.EscapeText(&out, t); err != nil {
				return nil, fmt.Errorf("svgclean: write: %w", err)
			}
		}
	}

	if !seenRoot {
		return nil, fmt.Errorf("svgclean: no root element found")
	}
	if len(openStack) != 0 {
		return nil, fmt.Errorf("svgclean: malformed XML: unclosed element <%s>", openStack[len(openStack)-1].Local)
	}
	return out.Bytes(), nil
}

// qname reconstructs the "prefix:local" (or bare "local") text of a name
// decoded via RawToken, which leaves the original literal prefix in
// name.Space instead of resolving it to a namespace URI.
func qname(name xml.Name) string {
	if name.Space == "" {
		return name.Local
	}
	return name.Space + ":" + name.Local
}

// writeStartTag writes an opening tag with the given (already-filtered)
// attributes, escaping each attribute value.
func writeStartTag(out *bytes.Buffer, name xml.Name, attrs []xml.Attr) {
	out.WriteByte('<')
	out.WriteString(qname(name))
	for _, a := range attrs {
		out.WriteByte(' ')
		out.WriteString(qname(a.Name))
		out.WriteString(`="`)
		// EscapeText also escapes both quote characters, so the value is
		// safe to wrap in double quotes regardless of what it contains. The
		// error is always nil here: the underlying writer is a
		// bytes.Buffer, whose Write never fails.
		_ = xml.EscapeText(out, []byte(a.Value))
		out.WriteByte('"')
	}
	out.WriteByte('>')
}

func writeEndTag(out *bytes.Buffer, name xml.Name) {
	out.WriteString("</")
	out.WriteString(qname(name))
	out.WriteByte('>')
}

// isHrefAttr reports whether name is an href attribute under ANY prefix.
// Because RawToken leaves prefixes unresolved, checking only for the literal
// "xlink" prefix would be bypassable: xmlns:evil="http://www.w3.org/1999/xlink"
// on an ancestor makes evil:href a real xlink:href to the renderer while
// looking like an unrelated attribute here. No legitimate SVG attribute is
// named "href" in any other namespace, so treating every prefix as href-like
// costs nothing and closes the aliasing hole.
func isHrefAttr(name xml.Name) bool {
	return strings.EqualFold(name.Local, "href")
}

// attrTargetsHref reports whether attrs contains an attributeName (the SMIL
// attribute naming the property an <animate>/<set> element drives) whose
// target is an href or style property — either would undo a static check
// (retarget a reference, or reintroduce the inline CSS cleanAttrs strips).
//
// The target QName may itself carry a prefix (attributeName="evil:href" with
// xmlns:evil bound to the xlink namespace on an ancestor), so the prefix is
// stripped before comparing the local part — mirroring isHrefAttr, which
// treats every prefix as href-like for exactly this reason.
func attrTargetsHref(attrs []xml.Attr) bool {
	for _, a := range attrs {
		if !strings.EqualFold(a.Name.Local, "attributeName") {
			continue
		}
		v := strings.ToLower(strings.TrimSpace(a.Value))
		if i := strings.LastIndexByte(v, ':'); i >= 0 {
			v = v[i+1:] // drop any prefix, keep the local part
		}
		if v == "href" || v == "style" {
			return true
		}
	}
	return false
}

// hasDisallowedHref reports whether attrs contains an href/xlink:href whose
// value is neither a same-document "#fragment" reference nor an allowed
// inline raster data: URI. An element with no href attribute at all is not
// disallowed by this check (nothing to exploit).
func hasDisallowedHref(attrs []xml.Attr) bool {
	for _, a := range attrs {
		if !isHrefAttr(a.Name) {
			continue
		}
		v := strings.TrimSpace(a.Value)
		if strings.HasPrefix(v, "#") || dataImageRe.MatchString(v) {
			continue
		}
		return true
	}
	return false
}

// cleanAttrs returns attrs with event handlers, inline style, and unsafe
// href values removed. local is the lowercased element name; <use>/<image>
// (which have already survived the whole-element hasDisallowedHref check
// above) are additionally allowed to keep an href that is an inline raster
// data: URI, not just a "#fragment".
func cleanAttrs(local string, attrs []xml.Attr) []xml.Attr {
	allowDataImage := local == "use" || local == "image"
	var kept []xml.Attr
	for _, a := range attrs {
		nameLocal := strings.ToLower(a.Name.Local)

		// Event-handler attributes (onload, onclick, ONLoad, ...) run
		// script on their own regardless of what "href" checks pass.
		if strings.HasPrefix(nameLocal, "on") {
			continue
		}
		// Inline style carries the same CSS injection risk as <style>; see
		// the package doc comment.
		if nameLocal == "style" && a.Name.Space == "" {
			continue
		}
		if isHrefAttr(a.Name) {
			v := strings.TrimSpace(a.Value)
			switch {
			case strings.HasPrefix(v, "#"):
				kept = append(kept, a)
			case allowDataImage && dataImageRe.MatchString(v):
				kept = append(kept, a)
			}
			continue
		}
		kept = append(kept, a)
	}
	return kept
}
