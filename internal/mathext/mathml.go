package mathext

import (
	"encoding/xml"
	"errors"
	"fmt"
	"html"
	"io"
	"strings"

	"github.com/wyatt915/treeblood"
)

// TreeBlood's output is NOT safe to embed as-is, so nothing it produces is
// written to a page without passing through sanitizeMathML first.
//
// Verified against treeblood v0.1.16 (see mathext_test.go for live cases):
//   - `\text{<script>alert(1)</script>}` puts the argument in an <mtext> body
//     verbatim — a raw <script> element in the output.
//   - attribute values are written without escaping, so `\color{red"><script>…}`
//     and `\class{…}` / `\textcolor{…}` break out of the quoted attribute.
//   - the mhchem path (`\ce{…}`) emits raw '<' and '>' as <mo> text.
//   - error strings embed the input TeX inside an HTML <pre> block, so a
//     TreeBlood error must never be shown to a user.
//
// One more habit of the library to know about: it recovers its own parse panics
// (a few percent of malformed input panics internally) but prints the panic and
// the offending TeX to os.Stdout on the way — attacker-chosen lines in whatever
// collects stdout. `noplin serve` mitigates this by pointing os.Stdout at
// /dev/null before request handling starts (see cmd/noplin/serve.go); a real
// fix needs a library patch.
//
// Only the escaping of the <annotation> TeX echo and of single-character
// operators is done by the library, and only for '<'. Rather than trust an
// allowlist over a string we did not build, sanitizeMathML re-serializes the
// output: every byte we emit is written by us, escaped by us, from an element
// and attribute allowlist. Anything unexpected — a foreign element, malformed
// markup, excessive size — fails closed to an escaped copy of the TeX source.

// maxTeXBytes bounds one formula's source. TreeBlood parses recursively, so an
// unbounded formula is both a CPU and a stack-depth question; 10 kB is far more
// than any real equation and keeps the worst case small.
const maxTeXBytes = 10_000

// maxMathMLBytes bounds TreeBlood's raw output and our re-serialized copy. A
// single formula's MathML is a few kB at most.
const maxMathMLBytes = 1 << 18

// maxMathMLDepth bounds element nesting in the sanitized output.
const maxMathMLDepth = 256

const mathmlNS = "http://www.w3.org/1998/Math/MathML"

// maxAttrBytes bounds an attribute value. Values are escaped on the way out, so
// this is a sanity bound rather than a control.
const maxAttrBytes = 128

var (
	errMathTooBig    = errors.New("mathext: MathML output too large")
	errMathTooDeep   = errors.New("mathext: MathML nesting too deep")
	errMathBadRoot   = errors.New("mathext: MathML root is not <math>")
	errMathBadToken  = errors.New("mathext: unexpected token in MathML")
	errMathBadTag    = errors.New("mathext: element not allowed in MathML")
	errMathUnbalance = errors.New("mathext: unbalanced MathML")
)

// safeMathML renders tex to MathML, or to an escaped copy of the source when
// that cannot be done safely. It never returns unsanitized markup and never
// panics: every failure mode (oversize input, TeX syntax error, library panic,
// output that does not survive sanitizeMathML) lands on the same fallback.
func safeMathML(tex string, display bool) string {
	if strings.TrimSpace(tex) == "" || len(tex) > maxTeXBytes {
		return mathFallback(tex, display)
	}
	raw, err := renderTeX(tex, display)
	if err != nil {
		// err carries the input TeX wrapped in HTML; it is deliberately dropped.
		return mathFallback(tex, display)
	}
	clean, err := sanitizeMathML(raw)
	if err != nil {
		return mathFallback(tex, display)
	}
	return clean
}

// renderTeX calls TreeBlood behind a recover. The library recovers its own
// parse panics, but it is a third-party parser fed attacker-controlled input in
// a request path, so a panic must not take the server down either way.
func renderTeX(tex string, display bool) (out string, err error) {
	defer func() {
		if r := recover(); r != nil {
			out, err = "", fmt.Errorf("mathext: treeblood panicked: %v", r)
		}
	}()
	if display {
		return treeblood.DisplayStyle(tex, nil)
	}
	return treeblood.InlineStyle(tex, nil)
}

// mathFallback renders the TeX source as an inert, escaped code span. The
// delimiters are restored so the reader sees what was written; environments
// (`\begin{…}`) carry their own delimiters already.
func mathFallback(tex string, display bool) string {
	src := tex
	if !strings.HasPrefix(strings.TrimSpace(tex), `\begin{`) {
		if display {
			src = "$$" + tex + "$$"
		} else {
			src = "$" + tex + "$"
		}
	}
	return `<code class="math-fallback">` + html.EscapeString(src) + `</code>`
}

// sanitizeMathML re-serializes raw MathML from an element/attribute allowlist,
// escaping all text and attribute values itself. It returns an error — never
// partial output — when raw is malformed or contains anything outside the
// allowlist, so a caller can only either emit fully sanitized markup or fall
// back. Note this is a re-serializer, not a filter: the returned string shares
// no bytes with raw.
func sanitizeMathML(raw string) (string, error) {
	if len(raw) > maxMathMLBytes {
		return "", errMathTooBig
	}
	dec := xml.NewDecoder(strings.NewReader(escapeBareAmpersands(raw)))
	dec.Strict = true
	// TreeBlood emits HTML named entities (&nbsp;) that XML does not predefine.
	dec.Entity = xml.HTMLEntity
	var b strings.Builder
	depth := 0
	skip := 0
	sawRoot := false
	for {
		tok, err := dec.Token()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return "", err
		}
		switch t := tok.(type) {
		case xml.StartElement:
			name := strings.ToLower(t.Name.Local)
			if skip > 0 {
				skip++
				continue
			}
			// <annotation> is TreeBlood's verbatim echo of the TeX source and is
			// not rendered by browsers. Dropping it is what makes the guarantee
			// simple: no span of author input is copied into the page at all,
			// only math tokens the parser recognized.
			if name == "annotation" {
				skip = 1
				continue
			}
			if t.Name.Space != "" && t.Name.Space != mathmlNS {
				return "", errMathBadTag
			}
			if !allowedElements[name] {
				return "", errMathBadTag
			}
			if depth == 0 {
				if name != "math" || sawRoot {
					return "", errMathBadRoot
				}
				sawRoot = true
			}
			if depth >= maxMathMLDepth {
				return "", errMathTooDeep
			}
			depth++
			b.WriteByte('<')
			b.WriteString(name)
			if name == "math" {
				b.WriteString(` xmlns="` + mathmlNS + `"`)
			}
			writeAttrs(&b, t.Attr)
			b.WriteByte('>')
		case xml.EndElement:
			if skip > 0 {
				skip--
				continue
			}
			if depth == 0 {
				return "", errMathUnbalance
			}
			depth--
			b.WriteString("</")
			b.WriteString(strings.ToLower(t.Name.Local))
			b.WriteByte('>')
		case xml.CharData:
			if skip > 0 {
				continue
			}
			if depth == 0 {
				if strings.TrimSpace(string(t)) != "" {
					return "", errMathBadToken
				}
				continue
			}
			b.WriteString(html.EscapeString(string(t)))
		default:
			// Comments, processing instructions and directives have no place in
			// generated MathML; treat their presence as corruption.
			return "", errMathBadToken
		}
		if b.Len() > maxMathMLBytes {
			return "", errMathTooBig
		}
	}
	if !sawRoot || depth != 0 || skip != 0 {
		return "", errMathUnbalance
	}
	return b.String(), nil
}

// writeAttrs emits the allowlisted attributes of a start element. Unknown or
// namespaced attributes are dropped rather than failing the whole formula:
// TreeBlood's attribute set moves between versions, and a dropped presentation
// hint costs at most some layout polish.
func writeAttrs(b *strings.Builder, attrs []xml.Attr) {
	for _, a := range attrs {
		if a.Name.Space != "" {
			continue
		}
		name := strings.ToLower(a.Name.Local)
		if !allowedAttrs[name] {
			continue
		}
		if len(a.Value) > maxAttrBytes || strings.ContainsFunc(a.Value, isControl) {
			continue
		}
		if name == "mathcolor" && !isColorToken(a.Value) {
			continue
		}
		b.WriteByte(' ')
		b.WriteString(name)
		b.WriteString(`="`)
		b.WriteString(html.EscapeString(a.Value))
		b.WriteByte('"')
	}
}

func isControl(r rune) bool { return r < 0x20 || r == 0x7f }

// isColorToken accepts a bare CSS color keyword or hex triplet. mathcolor is
// the one attribute whose value comes from the author (`\color{…}`), and a
// color is all it is ever meant to be.
func isColorToken(v string) bool {
	if v == "" || len(v) > 32 {
		return false
	}
	s := strings.TrimPrefix(v, "#")
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' {
			continue
		}
		return false
	}
	return true
}

// escapeBareAmpersands escapes every '&' that does not begin a character
// reference or a known HTML entity. TreeBlood copies the TeX source into
// <annotation> escaping only '<', so an alignment '&' (`\begin{aligned} a &= b`)
// would otherwise make the output un-parseable and send every aligned
// environment to the fallback. Escaping more is always safe here: the decoded
// text is re-escaped on output regardless.
func escapeBareAmpersands(s string) string {
	if !strings.Contains(s, "&") {
		return s
	}
	var b strings.Builder
	b.Grow(len(s) + 16)
	for i := 0; i < len(s); i++ {
		if s[i] != '&' {
			b.WriteByte(s[i])
			continue
		}
		if isEntityRef(s[i:]) {
			b.WriteByte('&')
			continue
		}
		b.WriteString("&amp;")
	}
	return b.String()
}

// isEntityRef reports whether s starts with a numeric character reference or a
// named entity that encoding/xml's HTMLEntity table can resolve.
func isEntityRef(s string) bool {
	end := strings.IndexByte(s, ';')
	if end < 2 || end > 12 {
		return false
	}
	ref := s[1:end]
	if ref[0] == '#' {
		digits := ref[1:]
		base10 := true
		if len(digits) > 1 && (digits[0] == 'x' || digits[0] == 'X') {
			digits, base10 = digits[1:], false
		}
		if digits == "" {
			return false
		}
		for i := 0; i < len(digits); i++ {
			c := digits[i]
			switch {
			case c >= '0' && c <= '9':
			case !base10 && (c >= 'a' && c <= 'f' || c >= 'A' && c <= 'F'):
			default:
				return false
			}
		}
		return true
	}
	_, ok := xml.HTMLEntity[ref]
	return ok
}

// allowedElements is presentation MathML plus <semantics>. Deliberately absent:
// <annotation> and <annotation-xml> (verbatim/foreign markup — annotation is
// dropped with its subtree in sanitizeMathML), <maction> (actiontype behaviour)
// and <mglyph> (external src).
var allowedElements = map[string]bool{
	"math": true, "semantics": true,
	"mrow": true, "mi": true, "mn": true, "mo": true, "mtext": true, "ms": true,
	"mspace": true, "mfrac": true, "msqrt": true, "mroot": true, "mstyle": true,
	"merror": true, "mpadded": true, "mphantom": true, "menclose": true,
	"msub": true, "msup": true, "msubsup": true, "munder": true, "mover": true,
	"munderover": true, "mmultiscripts": true, "mprescripts": true, "none": true,
	"mtable": true, "mtr": true, "mlabeledtr": true, "mtd": true,
	"maligngroup": true, "malignmark": true,
}

// allowedAttrs is the presentation-MathML attribute set TreeBlood uses.
// Deliberately absent: href (MathML links), class/style/id (author-controlled
// strings that would reach our stylesheet or an inline style), and by omission
// every event handler.
var allowedAttrs = map[string]bool{
	"accent": true, "accentunder": true, "columnalign": true,
	"columnlines": true, "columnspacing": true, "columnspan": true,
	"depth": true, "dir": true, "display": true, "displaystyle": true,
	"fence": true, "form": true, "height": true,
	"intent": true, "largeop": true, "linebreak": true, "linethickness": true,
	"lspace": true, "mathcolor": true, "mathsize": true, "mathvariant": true,
	"maxsize": true, "minsize": true, "movablelimits": true, "notation": true,
	"rowalign": true, "rowlines": true, "rowspacing": true, "rowspan": true,
	"rspace": true, "scriptlevel": true, "separator": true, "stretchy": true,
	"symmetric": true, "voffset": true, "width": true,
}
