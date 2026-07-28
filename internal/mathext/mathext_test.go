package mathext

import (
	"html"
	"strings"
	"testing"
)

// dangerous is the set of substrings that must never appear in rendered math,
// whatever the input. They are checked outside the escaped fallback span, so a
// match is a finding even inside an element body or an attribute value.
var dangerous = []string{
	"<script", "</script", "<img", "<svg", "<iframe", "<style", "<a ",
	"onerror", "onload", "onmouseover", "javascript:", "data:text/html",
	"<annotation",
}

func assertSafe(t *testing.T, in, out string) {
	t.Helper()
	// The fallback echoes the TeX source as escaped text, where a string like
	// "onerror=" is inert; check the substring list against everything else.
	low := strings.ToLower(stripFallbacks(t, out))
	for _, bad := range dangerous {
		if strings.Contains(low, bad) {
			t.Errorf("unsafe substring %q in output for input %q:\n%s", bad, in, out)
		}
	}
	// Every '<' must open one of our allowlisted MathML tags (or a close tag or
	// the fallback <code>); author text is escaped, so it can never contribute
	// one. This catches breakout that the substring list above does not name.
	for i := 0; i < len(out); i++ {
		if out[i] != '<' {
			continue
		}
		rest := out[i+1:]
		rest = strings.TrimPrefix(rest, "/")
		name := rest
		if j := strings.IndexAny(name, " >"); j >= 0 {
			name = name[:j]
		}
		if allowedElements[strings.ToLower(name)] || name == "code" {
			continue
		}
		t.Errorf("unexpected element <%s> in output for input %q:\n%s", name, in, out)
	}
}

// stripFallbacks removes the body of every math-fallback code span, asserting on
// the way that the body carries no unescaped markup character.
func stripFallbacks(t *testing.T, out string) string {
	t.Helper()
	const open = `<code class="math-fallback">`
	const close = `</code>`
	var b strings.Builder
	for {
		i := strings.Index(out, open)
		if i < 0 {
			b.WriteString(out)
			return b.String()
		}
		b.WriteString(out[:i])
		out = out[i+len(open):]
		j := strings.Index(out, close)
		if j < 0 {
			t.Fatalf("unterminated fallback span: %q", out)
		}
		if body := out[:j]; html.EscapeString(html.UnescapeString(body)) != body {
			t.Errorf("fallback body is not fully escaped: %q", body)
		}
		out = out[j+len(close):]
	}
}

// TestSafeMathMLHostileInput drives the escaping-relevant cases through the
// wrapper. Several of these produce output from TreeBlood that would be an XSS
// if embedded directly (see mathml.go); the wrapper must neutralize all of them.
func TestSafeMathMLHostileInput(t *testing.T) {
	cases := []string{
		`<script>alert(1)</script>`,
		`a & "b" <c>`,
		`\href{javascript:alert(1)}{x}`,
		`"><img src=x onerror=alert(1)>`,
		// TreeBlood copies \text{} arguments into <mtext> verbatim.
		`\text{<script>alert(1)</script>}`,
		`\text{"><img src=x onerror=alert(1)>}`,
		`\textrm{<iframe src=javascript:alert(1)>}`,
		// TreeBlood writes attribute values without escaping.
		`\color{red"><script>alert(1)</script>}{x}`,
		`\textcolor{"><script>alert(1)</script>}{x}`,
		`\class{foo"><script>alert(1)</script>}{x}`,
		`\style{x:y"><script>alert(1)</script>}{z}`,
		`\mathrm{"onmouseover="alert(1)}`,
		`\ce{H2O <script>alert(1)</script>}`,
		// Broken TeX / degenerate input.
		`\frac{`,
		`{{{{`,
		`}`,
		`x^`,
		`\begin{matrix} <script> \end{matrix}`,
		`\begin{aligned} a &= b \\ c &= d \end{aligned}`,
		`\\\\\\`,
		"\x00\x01\x02",
		`\href{data:text/html,<script>alert(1)</script>}{x}`,
	}
	for _, in := range cases {
		for _, display := range []bool{false, true} {
			out := safeMathML(in, display)
			assertSafe(t, in, out)
			if out == "" {
				t.Errorf("empty output for input %q", in)
			}
		}
	}
}

// TestSafeMathMLFallback pins the cases that must degrade to an escaped source
// echo rather than to markup or to nothing.
func TestSafeMathMLFallback(t *testing.T) {
	const marker = `<code class="math-fallback">`
	t.Run("empty", func(t *testing.T) {
		for _, in := range []string{"", "   ", "\n\t"} {
			if out := safeMathML(in, false); !strings.Contains(out, marker) {
				t.Errorf("safeMathML(%q) = %q, want fallback", in, out)
			}
		}
	})
	t.Run("oversize", func(t *testing.T) {
		in := strings.Repeat("x", maxTeXBytes+1)
		out := safeMathML(in, false)
		if !strings.Contains(out, marker) {
			t.Errorf("oversize input did not fall back: %.120q", out)
		}
		if strings.Contains(out, "<math") {
			t.Error("oversize input produced MathML")
		}
	})
	t.Run("hundred_kb", func(t *testing.T) {
		in := strings.Repeat(`\frac{1}{2} `, 100*1024/12+1)
		if len(in) < 100*1024 {
			t.Fatalf("test input only %d bytes", len(in))
		}
		out := safeMathML(in, true)
		assertSafe(t, "100KB", out)
		if !strings.Contains(out, marker) {
			t.Errorf("100KB input did not fall back: %.120q", out)
		}
	})
	t.Run("broken_tex", func(t *testing.T) {
		for _, in := range []string{`\frac{`, `{{{{`, `\begin{aligned}`} {
			out := safeMathML(in, false)
			assertSafe(t, in, out)
			if !strings.Contains(out, marker) {
				t.Errorf("safeMathML(%q) = %q, want fallback", in, out)
			}
			// The library's error text embeds the input inside an HTML <pre>;
			// it must never be what the reader sees.
			if strings.Contains(out, "HERE") || strings.Contains(out, "<pre") {
				t.Errorf("library error text leaked for %q: %q", in, out)
			}
		}
	})
	t.Run("fallback_escapes", func(t *testing.T) {
		out := safeMathML(`\frac{<script>alert(1)</script>`, false)
		assertSafe(t, "escaped fallback", out)
		if !strings.Contains(out, "&lt;script&gt;") {
			t.Errorf("fallback did not escape markup: %q", out)
		}
	})
}

// TestSafeMathMLNeverPanics covers the inputs most likely to blow up a
// recursive-descent TeX parser. A panic here is a request-path crash.
func TestSafeMathMLNeverPanics(t *testing.T) {
	depth := (maxTeXBytes - 1) / 7 // `\frac{1{` … per level, inside the size cap
	inputs := []string{
		strings.Repeat(`\frac{1}{`, depth) + "2" + strings.Repeat("}", depth),
		strings.Repeat("{", maxTeXBytes/2) + strings.Repeat("}", maxTeXBytes/2),
		strings.Repeat("^", maxTeXBytes/2),
		strings.Repeat(`\begin{matrix}`, 100) + strings.Repeat(`\end{matrix}`, 100),
		strings.Repeat("$", 100),
		strings.Repeat(`\`, maxTeXBytes/2),
		"\xff\xfe\xfd invalid utf8",
		`\newcommand{\x}{\x\x}\x`,
	}
	for i, in := range inputs {
		out := safeMathML(in, i%2 == 0) // no panic, no unsafe output
		assertSafe(t, "panic case", out)
	}
}

// TestSanitizeMathMLRejects checks the re-serializer directly: it must reject,
// not repair, anything outside the allowlist.
func TestSanitizeMathMLRejects(t *testing.T) {
	cases := map[string]string{
		"foreign element":  `<math><mtext><script>alert(1)</script></mtext></math>`,
		"attribute escape": `<math><mi class="x"><script>alert(1)</script>">y</mi></math>`,
		"malformed":        `<math><mo><</mo></math>`,
		"unclosed":         `<math><mrow><mi>x</mi></math>`,
		"non math root":    `<div><math><mi>x</mi></math></div>`,
		"comment":          `<math><!-- x --><mi>y</mi></math>`,
		"doctype":          `<!DOCTYPE html><math><mi>x</mi></math>`,
		"too deep":         strings.Repeat("<mrow>", maxMathMLDepth+2),
		"empty":            ``,
		"text outside":     `hello<math><mi>x</mi></math>`,
	}
	for name, in := range cases {
		if out, err := sanitizeMathML(in); err == nil {
			t.Errorf("%s: sanitizeMathML accepted %q -> %q", name, in, out)
		}
	}
}

// TestSanitizeMathMLKeepsMath checks the re-serializer is not so strict that it
// throws away legitimate output.
func TestSanitizeMathMLKeepsMath(t *testing.T) {
	in := `<math display="block" xmlns="` + mathmlNS + `"><semantics><mrow>` +
		`<mi mathvariant="normal" class="drop-me" onclick="alert(1)">x</mi>` +
		`<mo stretchy="false">&lt;</mo><mn>1</mn><mspace width="2em"></mspace>` +
		`<mtext>a &amp; b</mtext>` +
		`</mrow><annotation encoding="application/x-tex">x &lt; 1</annotation></semantics></math>`
	out, err := sanitizeMathML(in)
	if err != nil {
		t.Fatalf("sanitizeMathML: %v", err)
	}
	assertSafe(t, in, out)
	for _, want := range []string{
		`<math xmlns="` + mathmlNS + `" display="block">`,
		`<mi mathvariant="normal">x</mi>`,
		`<mo stretchy="false">&lt;</mo>`,
		`<mspace width="2em">`,
		`<mtext>a &amp; b</mtext>`,
	} {
		if !strings.Contains(out, want) {
			t.Errorf("output missing %q:\n%s", want, out)
		}
	}
	for _, bad := range []string{"class=", "onclick", "annotation", "x-tex"} {
		if strings.Contains(out, bad) {
			t.Errorf("output kept %q:\n%s", bad, out)
		}
	}
}

func TestSanitizeMathMLMathColor(t *testing.T) {
	keep := `<math><mstyle mathcolor="#ff0000"><mi>x</mi></mstyle></math>`
	out, err := sanitizeMathML(keep)
	if err != nil {
		t.Fatalf("sanitizeMathML: %v", err)
	}
	if !strings.Contains(out, `mathcolor="#ff0000"`) {
		t.Errorf("dropped a valid color: %s", out)
	}
	drop := `<math><mstyle mathcolor="url(x);background:url(y)"><mi>x</mi></mstyle></math>`
	if out, err = sanitizeMathML(drop); err != nil {
		t.Fatalf("sanitizeMathML: %v", err)
	}
	if strings.Contains(out, "mathcolor") {
		t.Errorf("kept a non-color mathcolor: %s", out)
	}
}

func TestEscapeBareAmpersands(t *testing.T) {
	cases := map[string]string{
		"a & b":       "a &amp; b",
		"&lt;":        "&lt;",
		"&#38;":       "&#38;",
		"&#x26;":      "&#x26;",
		"&nbsp;":      "&nbsp;",
		"&notreal;":   "&amp;notreal;",
		"a&":          "a&amp;",
		"&amp;amp;":   "&amp;amp;",
		"no amps":     "no amps",
		"&&":          "&amp;&amp;",
		"a &= b \\\\": "a &amp;= b \\\\",
	}
	for in, want := range cases {
		if got := escapeBareAmpersands(in); got != want {
			t.Errorf("escapeBareAmpersands(%q) = %q, want %q", in, got, want)
		}
	}
}

// TestSafeMathMLHappyPath is the "it actually works" counterweight to all the
// rejection tests above.
func TestSafeMathMLHappyPath(t *testing.T) {
	cases := []struct {
		tex     string
		display bool
		want    []string
	}{
		{`x^2`, false, []string{"<math", `display="inline"`, "<msup", "<mn>2</mn>"}},
		{`\int_0^1 x\,dx`, true, []string{"<math", `display="block"`, "<msubsup"}},
		{`\frac{a}{b}`, false, []string{"<mfrac", "<mi>a</mi>"}},
		{`\begin{aligned} a &= b \\ c &= d \end{aligned}`, true, []string{"<mtable", "<mtr"}},
		{`\alpha + \beta`, false, []string{"α", "β"}},
	}
	for _, c := range cases {
		out := safeMathML(c.tex, c.display)
		assertSafe(t, c.tex, out)
		if strings.Contains(out, "math-fallback") {
			t.Errorf("safeMathML(%q) fell back:\n%s", c.tex, out)
			continue
		}
		for _, want := range c.want {
			if !strings.Contains(out, want) {
				t.Errorf("safeMathML(%q) missing %q:\n%s", c.tex, want, out)
			}
		}
	}
}
