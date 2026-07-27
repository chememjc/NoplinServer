// Package mathext renders LaTeX math to MathML inside the goldmark pipeline.
//
// The rendering happens on the server: `$x^2$`, `$$…$$` and `\begin{env}…`
// become MathML elements in the response body, so math displays with no
// client-side script and needs no Content-Security-Policy relaxation. The
// public publish page — whose CSP is `default-src 'none'` with no script-src at
// all — renders math exactly like the authenticated view.
//
// Wire it in as a goldmark extension:
//
//	goldmark.New(goldmark.WithExtensions(extension.GFM, mathext.New()))
//
// Nothing the TeX-to-MathML library produces reaches the page unsanitized; see
// mathml.go for why that matters and what the sanitizer guarantees.
package mathext

import (
	"bytes"

	"github.com/yuin/goldmark"
	"github.com/yuin/goldmark/ast"
	"github.com/yuin/goldmark/parser"
	"github.com/yuin/goldmark/renderer"
	"github.com/yuin/goldmark/text"
	"github.com/yuin/goldmark/util"
)

// KindInlineMath identifies an InlineMath node.
var KindInlineMath = ast.NewNodeKind("InlineMath")

// InlineMath is math written inside a paragraph: `$…$`, or `$$…$$` when both
// delimiters sit on the same line. Display carries the `$$` form, which renders
// in display style but stays inline content (a block element cannot appear
// inside a paragraph).
type InlineMath struct {
	ast.BaseInline
	Value   []byte
	Display bool
}

// Kind implements ast.Node.
func (n *InlineMath) Kind() ast.NodeKind { return KindInlineMath }

// Dump implements ast.Node.
func (n *InlineMath) Dump(source []byte, level int) {
	ast.DumpHelper(n, source, level, map[string]string{"Value": string(n.Value)}, nil)
}

// KindDisplayMath identifies a DisplayMath node.
var KindDisplayMath = ast.NewNodeKind("DisplayMath")

// DisplayMath is a math block: a `$$` fence spanning lines, or a bare
// `\begin{env}…\end{env}`. Terminated is false when the block ran to the end of
// the document without its closing delimiter, in which case the source is shown
// literally rather than guessed at.
type DisplayMath struct {
	ast.BaseBlock
	Value      []byte
	Terminated bool

	// env is the environment name for a `\begin{env}` block, "" for a `$$`
	// block. closed marks the block as complete so Continue stops.
	env    string
	closed bool
}

// Kind implements ast.Node.
func (n *DisplayMath) Kind() ast.NodeKind { return KindDisplayMath }

// Dump implements ast.Node.
func (n *DisplayMath) Dump(source []byte, level int) {
	ast.DumpHelper(n, source, level, map[string]string{"Value": string(n.Value)}, nil)
}

func (n *DisplayMath) appendLine(line []byte) {
	if len(n.Value) > 0 {
		n.Value = append(n.Value, '\n')
	}
	n.Value = append(n.Value, line...)
}

// New returns the math extension.
func New() goldmark.Extender { return mathExtension{} }

type mathExtension struct{}

// Extend implements goldmark.Extender. The priorities only order parsers that
// share a trigger byte, and no default or GFM parser triggers on '$' or '\';
// they are chosen to sit next to the structurally similar built-ins (code span
// for the inline parser, the fenced code block for the block parser).
func (mathExtension) Extend(m goldmark.Markdown) {
	m.Parser().AddOptions(
		parser.WithInlineParsers(util.Prioritized(inlineParser{}, 150)),
		parser.WithBlockParsers(util.Prioritized(blockParser{}, 650)),
	)
	m.Renderer().AddOptions(
		renderer.WithNodeRenderers(util.Prioritized(mathRenderer{}, 500)),
	)
}

// --- inline ---------------------------------------------------------------

type inlineParser struct{}

// Trigger implements parser.InlineParser. goldmark suppresses the trigger for a
// backslash-escaped byte, so `\$` never reaches Parse.
func (inlineParser) Trigger() []byte { return []byte{'$'} }

// Parse implements parser.InlineParser.
func (inlineParser) Parse(parent ast.Node, block text.Reader, pc parser.Context) ast.Node {
	line, seg := block.PeekLine()
	if len(line) < 3 { // shortest possible math is "$x$"
		return nil
	}
	// A '$' glued to the end of a word is currency, not an opening delimiter:
	// without this, "cost a$5 and b$6" would render "5 and b" as math.
	if src := block.Source(); seg.Start > 0 && isWordByte(src[seg.Start-1]) {
		return nil
	}
	delim := 1
	if line[1] == '$' {
		delim = 2
	}
	if len(line) < 2*delim+1 {
		return nil
	}
	body, ok := scanInlineMath(line[delim:], delim)
	if !ok {
		return nil
	}
	block.Advance(len(body) + 2*delim)
	return &InlineMath{Value: bytes.Clone(body), Display: delim == 2}
}

// scanInlineMath returns the math body inside rest, which begins just after an
// opening delimiter of delim bytes. The body must be non-empty, stay on one
// line, and contain no backtick (a backtick means the author was writing code,
// not math). A single `$` additionally may not sit against whitespace on either
// side — that rule is what keeps "$5 or $6" from becoming an equation, and it
// does not apply to the unambiguous `$$` form.
func scanInlineMath(rest []byte, delim int) ([]byte, bool) {
	if len(rest) == 0 {
		return nil, false
	}
	if delim == 1 && isSpaceByte(rest[0]) {
		return nil, false
	}
	for i := 0; i < len(rest); i++ {
		switch rest[i] {
		case '\n', '\r':
			return nil, false
		case '`':
			return nil, false
		case '\\':
			i++ // skip the escaped byte, including `\$`
		case '$':
			if delim == 2 {
				if i+1 >= len(rest) || rest[i+1] != '$' {
					continue // a lone '$' is body text inside `$$…$$`
				}
			}
			if i == 0 {
				return nil, false
			}
			if delim == 1 && isSpaceByte(rest[i-1]) {
				return nil, false
			}
			if len(bytes.TrimSpace(rest[:i])) == 0 {
				return nil, false
			}
			return rest[:i], true
		}
	}
	return nil, false
}

func isSpaceByte(c byte) bool {
	return c == ' ' || c == '\t' || c == '\n' || c == '\r' || c == '\v' || c == '\f'
}

func isWordByte(c byte) bool {
	return c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9'
}

// --- block ----------------------------------------------------------------

type blockParser struct{}

// Trigger implements parser.BlockParser.
func (blockParser) Trigger() []byte { return []byte{'$', '\\'} }

var (
	beginPrefix = []byte(`\begin{`)
	dollarFence = []byte("$$")
)

// Open implements parser.BlockParser.
func (blockParser) Open(parent ast.Node, reader text.Reader, pc parser.Context) (ast.Node, parser.State) {
	line, _ := reader.PeekLine()
	pos := pc.BlockOffset()
	if pos < 0 || pos >= len(line) {
		return nil, parser.NoChildren
	}
	rest := trimRightSpace(line[pos:])
	switch {
	case bytes.HasPrefix(rest, beginPrefix):
		env := envName(rest[len(beginPrefix):])
		if env == "" {
			return nil, parser.NoChildren
		}
		n := &DisplayMath{env: env}
		n.appendLine(rest)
		if hasEnvEnd(rest, env) { // whole environment on one line
			n.Terminated, n.closed = true, true
		}
		return n, parser.NoChildren
	case bytes.HasPrefix(rest, dollarFence):
		inner := rest[2:]
		n := &DisplayMath{}
		if !bytes.Contains(inner, dollarFence) {
			n.appendLine(inner) // multi-line fence, body starts on the next line
			return n, parser.NoChildren
		}
		if !bytes.HasSuffix(inner, dollarFence) {
			// The closing `$$` is mid-line with text after it, so this is a
			// paragraph containing display math; the inline parser handles it.
			return nil, parser.NoChildren
		}
		n.appendLine(inner[:len(inner)-2])
		n.Terminated, n.closed = true, true
		return n, parser.NoChildren
	}
	return nil, parser.NoChildren
}

// Continue implements parser.BlockParser.
func (blockParser) Continue(node ast.Node, reader text.Reader, pc parser.Context) parser.State {
	n := node.(*DisplayMath)
	if n.closed {
		return parser.Close
	}
	line, _ := reader.PeekLine()
	rest := trimRightSpace(line)
	if n.env != "" {
		n.appendLine(rest)
		if hasEnvEnd(rest, n.env) {
			n.Terminated, n.closed = true, true
			reader.AdvanceToEOL()
			return parser.Close
		}
		reader.AdvanceToEOL()
		return parser.Continue | parser.NoChildren
	}
	if bytes.HasSuffix(rest, dollarFence) {
		n.appendLine(rest[:len(rest)-2])
		n.Terminated, n.closed = true, true
		reader.AdvanceToEOL()
		return parser.Close
	}
	n.appendLine(rest)
	reader.AdvanceToEOL()
	return parser.Continue | parser.NoChildren
}

// Close implements parser.BlockParser.
func (blockParser) Close(node ast.Node, reader text.Reader, pc parser.Context) {
	n := node.(*DisplayMath)
	n.Value = bytes.Trim(n.Value, "\n")
}

// CanInterruptParagraph implements parser.BlockParser: a `$$` line directly
// after a line of prose starts a math block, as it does in every other markdown
// renderer that speaks math.
func (blockParser) CanInterruptParagraph() bool { return true }

// CanAcceptIndentedLine implements parser.BlockParser: four spaces still means
// an indented code block.
func (blockParser) CanAcceptIndentedLine() bool { return false }

// envName returns the environment name at the start of b (which follows
// `\begin{`), or "" when b does not hold a plausible one.
func envName(b []byte) string {
	for i := 0; i < len(b) && i <= 32; i++ {
		c := b[i]
		switch {
		case c == '}':
			if i == 0 {
				return ""
			}
			return string(b[:i])
		case isWordByte(c) || c == '*':
		default:
			return ""
		}
	}
	return ""
}

// hasEnvEnd reports whether line carries the `\end{env}` that closes env.
func hasEnvEnd(line []byte, env string) bool {
	return bytes.Contains(line, []byte(`\end{`+env+`}`))
}

func trimRightSpace(b []byte) []byte { return bytes.TrimRight(b, " \t\r\n") }

// --- rendering ------------------------------------------------------------

type mathRenderer struct{}

// RegisterFuncs implements renderer.NodeRenderer.
func (r mathRenderer) RegisterFuncs(reg renderer.NodeRendererFuncRegisterer) {
	reg.Register(KindInlineMath, r.renderInlineMath)
	reg.Register(KindDisplayMath, r.renderDisplayMath)
}

func (mathRenderer) renderInlineMath(w util.BufWriter, source []byte, node ast.Node, entering bool) (ast.WalkStatus, error) {
	if !entering {
		return ast.WalkSkipChildren, nil
	}
	n := node.(*InlineMath)
	_, _ = w.WriteString(safeMathML(string(n.Value), n.Display))
	return ast.WalkSkipChildren, nil
}

func (mathRenderer) renderDisplayMath(w util.BufWriter, source []byte, node ast.Node, entering bool) (ast.WalkStatus, error) {
	if !entering {
		return ast.WalkSkipChildren, nil
	}
	n := node.(*DisplayMath)
	// The wrapper is what gets the centering and horizontal scrolling; a wide
	// equation must not stretch the page.
	_, _ = w.WriteString(`<div class="mathblock">`)
	if n.Terminated {
		_, _ = w.WriteString(safeMathML(string(n.Value), true))
	} else {
		_, _ = w.WriteString(mathFallback(string(n.Value), true))
	}
	_, _ = w.WriteString("</div>\n")
	return ast.WalkSkipChildren, nil
}
