package mathext

import (
	"bytes"
	"strings"
	"testing"

	"github.com/yuin/goldmark"
	"github.com/yuin/goldmark/extension"
)

func render(t *testing.T, src string) string {
	t.Helper()
	md := goldmark.New(goldmark.WithExtensions(extension.GFM, New()))
	var buf bytes.Buffer
	if err := md.Convert([]byte(src), &buf); err != nil {
		t.Fatalf("Convert(%q): %v", src, err)
	}
	return buf.String()
}

// TestPerDocumentBudget verifies that a document holding far more math than the
// per-document budget stops converting past the cap — the surplus is left as
// literal text — so an unauthenticated public-share render cannot be turned
// into unbounded CPU/memory work by a note full of formulas.
func TestPerDocumentBudget(t *testing.T) {
	// Many more inline formulas than maxFormulasPerDoc, each tiny.
	src := strings.Repeat("$x$ ", maxFormulasPerDoc+500)
	out := render(t, src)
	got := strings.Count(out, "<math")
	if got > maxFormulasPerDoc {
		t.Fatalf("rendered %d <math> elements; budget is %d", got, maxFormulasPerDoc)
	}
	if got == 0 {
		t.Fatal("expected some math to render before the cap")
	}
	// Past the cap the source survives as literal text rather than vanishing.
	if !strings.Contains(out, "$x$") {
		t.Fatal("over-budget formulas should remain as literal source")
	}
}

// TestPerDocumentByteBudget verifies the cumulative-TeX-bytes cap: a handful of
// large formulas exhausts the byte budget even though the count cap is untouched.
func TestPerDocumentByteBudget(t *testing.T) {
	big := "$" + strings.Repeat("x+", 4000) + "x$\n\n" // ~8 KB of TeX per formula
	src := strings.Repeat(big, 200)                    // ~1.6 MB total, well over the byte cap
	out := render(t, src)
	got := strings.Count(out, "<math")
	if got*maxTeXBytesPerDoc == 0 && got != 0 {
		t.Fatal("unreachable")
	}
	// maxTeXBytesPerDoc / ~8KB ≈ a few dozen formulas; must be far below 200.
	if got >= 200 {
		t.Fatalf("byte budget did not bind: rendered %d formulas", got)
	}
}

func TestInlineMath(t *testing.T) {
	cases := []struct {
		name string
		src  string
		want []string
		not  []string
	}{
		{
			name: "inline",
			src:  `Euler: $e^{i\pi} = -1$ indeed.`,
			want: []string{"<p>Euler: <math", `display="inline"`, "<msup", "indeed.</p>"},
			not:  []string{"math-fallback", "$"},
		},
		{
			name: "display inside paragraph",
			src:  `before $$\int_0^1 x\,dx$$ after`,
			want: []string{"<p>before <math", `display="block"`, "after</p>"},
			not:  []string{"math-fallback"},
		},
		{
			name: "inside emphasis",
			src:  `*$x^2$* and **$y$**`,
			want: []string{"<em><math", "<strong><math"},
			not:  []string{"math-fallback"},
		},
		{
			name: "adjacent",
			src:  `$a$$b$`,
			want: []string{"<mi>a</mi>", "<mi>b</mi>"},
			not:  []string{"math-fallback"},
		},
		{
			name: "escaped dollars stay literal",
			src:  `Costs \$5 and \$6 today`,
			want: []string{"$5", "$6"},
			not:  []string{"<math"},
		},
		{
			name: "unclosed stays literal",
			src:  `$5 or $6 for lunch`,
			want: []string{"$5 or $6"},
			not:  []string{"<math"},
		},
		{
			name: "dollar glued to a word is currency",
			src:  `costs a$5 and b$6 total`,
			want: []string{"a$5", "b$6"},
			not:  []string{"<math"},
		},
		{
			name: "code span is not math",
			src:  "the `$x$` variable",
			want: []string{"<code>$x$</code>"},
			not:  []string{"<math"},
		},
		{
			name: "fenced code is not math",
			src:  "```\n$x^2$\n```\n",
			want: []string{"<pre><code>$x^2$"},
			not:  []string{"<math"},
		},
		{
			name: "backtick inside is not math",
			src:  "$a `b` c$",
			want: []string{"<code>b</code>"},
			not:  []string{"<math"},
		},
		{
			name: "whitespace after opener is not math",
			src:  `$ x $ and $y $`,
			not:  []string{"<math"},
		},
		{
			name: "padded display delimiters are math",
			src:  `see $$ x + y $$ here`,
			want: []string{"<p>see <math", `display="block"`, "here</p>"},
			not:  []string{"math-fallback"},
		},
		{
			name: "blank display delimiters are literal",
			src:  `a $$  $$ b`,
			not:  []string{"<math", "math-fallback"},
		},
		{
			name: "no math across lines",
			src:  "start $a\nb$ end",
			not:  []string{"<math"},
		},
		{
			name: "empty delimiters",
			src:  `nothing $$ here`,
			not:  []string{"<math"},
		},
		{
			name: "hostile inline math is neutralized",
			src:  `$\text{<script>alert(1)</script>}$`,
			want: []string{"math-fallback", "&lt;script&gt;"},
			not:  []string{"<script"},
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := render(t, c.src)
			for _, want := range c.want {
				if !strings.Contains(got, want) {
					t.Errorf("missing %q in:\n%s", want, got)
				}
			}
			for _, bad := range c.not {
				if strings.Contains(got, bad) {
					t.Errorf("unexpected %q in:\n%s", bad, got)
				}
			}
		})
	}
}

func TestDisplayMathBlocks(t *testing.T) {
	cases := []struct {
		name string
		src  string
		want []string
		not  []string
	}{
		{
			name: "single line fence",
			src:  "text\n\n$$x^2 + y^2 = z^2$$\n\nmore\n",
			want: []string{`<div class="mathblock">`, "<math", `display="block"`, "<p>more</p>"},
			not:  []string{"math-fallback"},
		},
		{
			name: "multi line fence",
			src:  "$$\n\\frac{1}{2}\n$$\n",
			want: []string{`<div class="mathblock">`, "<mfrac"},
			not:  []string{"math-fallback"},
		},
		{
			name: "interrupts a paragraph",
			src:  "prose here\n$$\nx = 1\n$$\nmore prose\n",
			want: []string{"<p>prose here</p>", `<div class="mathblock">`, "<math", "more prose"},
			not:  []string{"math-fallback"},
		},
		{
			name: "environment on the opening line",
			src:  "$$\\begin{aligned}\na &= b \\\\\nc &= d\n\\end{aligned}$$\n",
			want: []string{`<div class="mathblock">`, "<mtable", "<mtr"},
			not:  []string{"math-fallback"},
		},
		{
			name: "bare environment",
			src:  "\\begin{aligned}\nx &= 1 \\\\\ny &= 2\n\\end{aligned}\n",
			want: []string{`<div class="mathblock">`, "<mtable"},
			not:  []string{"math-fallback"},
		},
		{
			name: "single line environment",
			src:  `\begin{matrix} a & b \end{matrix}`,
			want: []string{`<div class="mathblock">`, "<mtable"},
			not:  []string{"math-fallback"},
		},
		{
			name: "unterminated fence shows its source",
			src:  "$$\nx = 1\nstill going\n",
			want: []string{"math-fallback", "x = 1"},
			not:  []string{"<math"},
		},
		{
			name: "unterminated environment shows its source",
			src:  "\\begin{aligned}\nx &= 1\n",
			want: []string{"math-fallback", `\begin{aligned}`},
			not:  []string{"<math"},
		},
		{
			name: "indented four spaces is a code block",
			src:  "    $$x$$\n",
			want: []string{"<pre><code>$$x$$"},
			not:  []string{"<math"},
		},
		{
			name: "fence inside a blockquote",
			src:  "> $$x^2$$\n",
			want: []string{"<blockquote>", `<div class="mathblock">`, "<math"},
			not:  []string{"math-fallback"},
		},
		{
			name: "unknown backslash command is not a math block",
			src:  `\beginning of the line`,
			not:  []string{"<math", "mathblock"},
		},
		{
			name: "closing fence with trailing text stays inline",
			src:  "$$x$$ trailing words\n",
			want: []string{"<p><math", "trailing words"},
			not:  []string{"mathblock", "math-fallback"},
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := render(t, c.src)
			for _, want := range c.want {
				if !strings.Contains(got, want) {
					t.Errorf("missing %q in:\n%s", want, got)
				}
			}
			for _, bad := range c.not {
				if strings.Contains(got, bad) {
					t.Errorf("unexpected %q in:\n%s", bad, got)
				}
			}
		})
	}
}

// TestMarkdownStructureUnaffected guards against the math parsers eating markup
// that has nothing to do with math.
func TestMarkdownStructureUnaffected(t *testing.T) {
	src := "# Title\n\n" +
		"- list item with $x$\n" +
		"- plain item\n\n" +
		"| a | b |\n| - | - |\n| 1 | 2 |\n\n" +
		"[link](https://example.com) and ![img](x.png)\n\n" +
		"```go\nfmt.Println(\"hi\")\n```\n"
	got := render(t, src)
	for _, want := range []string{
		"<h1>Title</h1>", "<ul>", "<li>list item with <math", "<table>",
		`<a href="https://example.com">link</a>`, `<img src="x.png"`, "fmt.Println",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q in:\n%s", want, got)
		}
	}
}
