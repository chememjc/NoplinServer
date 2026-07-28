package svgclean

import (
	"strings"
	"testing"
)

const svgHeader = `<svg xmlns="http://www.w3.org/2000/svg" xmlns:xlink="http://www.w3.org/1999/xlink" viewBox="0 0 10 10">`

// mustClean fails the test if Clean returns an error.
func mustClean(t *testing.T, in string) string {
	t.Helper()
	out, err := Clean([]byte(in), 0)
	if err != nil {
		t.Fatalf("Clean(%q) unexpected error: %v", in, err)
	}
	return string(out)
}

// TestReject covers inputs that must be rejected outright.
func TestReject(t *testing.T) {
	cases := []struct {
		name string
		in   string
	}{
		{"not xml", `not xml at all`},
		{"empty", ``},
		{"root not svg", `<html><body>hi</body></html>`},
		{"unclosed tag", `<svg><circle></svg>`},
		{"doctype plain", `<!DOCTYPE svg><svg></svg>`},
		{
			"billion laughs",
			`<!DOCTYPE lolz [
			  <!ENTITY lol "lol">
			  <!ENTITY lol2 "&lol;&lol;&lol;&lol;&lol;&lol;&lol;&lol;&lol;&lol;">
			]>
			<svg><title>&lol2;</title></svg>`,
		},
		{"external doctype", `<!DOCTYPE svg SYSTEM "http://evil.example/x.dtd"><svg></svg>`},
		{"trailing content after root", `<svg></svg><svg></svg>`},
		{"trailing garbage after root", `<svg></svg>garbage`},
		// #4: a non-SVG default namespace turns unknown tags into active HTML.
		{"xhtml root namespace", `<svg xmlns="http://www.w3.org/1999/xhtml"><p>hi</p></svg>`},
		{
			"xhtml namespaced subtree with meta refresh",
			`<svg xmlns="http://www.w3.org/2000/svg"><g xmlns="http://www.w3.org/1999/xhtml"><meta http-equiv="refresh" content="0;url=http://evil.example/"/></g></svg>`,
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if out, err := Clean([]byte(c.in), 0); err == nil {
				t.Fatalf("Clean(%q) = %q, <nil>; want an error", c.in, out)
			}
		})
	}
}

func TestMaxLen(t *testing.T) {
	in := svgHeader + `</svg>`
	if _, err := Clean([]byte(in), len(in)-1); err == nil {
		t.Fatal("Clean should reject input longer than maxLen")
	}
	if _, err := Clean([]byte(in), len(in)); err != nil {
		t.Fatalf("Clean should accept input exactly at maxLen, got %v", err)
	}
}

// TestDropsScriptAndEmbeds checks that entire dangerous elements (and their
// subtrees) are removed, not merely defanged.
func TestDropsScriptAndEmbeds(t *testing.T) {
	cases := []struct {
		name    string
		in      string
		mustNot []string // substrings that must not appear in the output
	}{
		{
			"script tag",
			svgHeader + `<script>alert(1)</script><circle r="1"/></svg>`,
			[]string{"script", "alert"},
		},
		{
			"script nested in g in defs",
			svgHeader + `<defs><g><script>alert(document.cookie)</script></g></defs><circle r="1"/></svg>`,
			[]string{"script", "alert"},
		},
		{
			"foreignObject with HTML",
			svgHeader + `<foreignObject><body xmlns="http://www.w3.org/1999/xhtml"><img src="x" onerror="alert(1)"/></body></foreignObject></svg>`,
			[]string{"foreignObject", "onerror", "body"},
		},
		{
			"iframe",
			svgHeader + `<iframe src="javascript:alert(1)"></iframe></svg>`,
			[]string{"iframe"},
		},
		{
			"object",
			svgHeader + `<object data="evil.swf"></object></svg>`,
			[]string{"object", "evil.swf"},
		},
		{
			"embed",
			svgHeader + `<embed src="evil.swf"></embed></svg>`,
			[]string{"embed", "evil.swf"},
		},
		{
			"style with url",
			svgHeader + `<style>.a{background:url(javascript:alert(1))}</style><rect class="a" width="1" height="1"/></svg>`,
			[]string{"<style", "url(javascript"},
		},
		{
			"CDATA script trick",
			svgHeader + `<script><![CDATA[alert(1)]]></script></svg>`,
			[]string{"script", "alert"},
		},
		{
			"animate targeting href",
			svgHeader + `<a href="#legit"><animate attributeName="href" values="javascript:alert(1)" begin="0s" dur="1s"/></a></svg>`,
			[]string{"javascript:alert"},
		},
		{
			"set targeting xlink:href",
			svgHeader + `<use xlink:href="#legit"><set attributeName="xlink:href" to="javascript:alert(1)"/></use></svg>`,
			[]string{"javascript:alert", "<set"},
		},
		{
			"animate targeting style",
			svgHeader + `<rect width="1" height="1"><animate attributeName="style" to="background:url(javascript:alert(1))" dur="1s"/></rect></svg>`,
			[]string{"javascript:alert", "<animate"},
		},
		{
			"SVG Tiny handler element",
			svgHeader + `<handler type="application/ecmascript">alert(1)</handler><circle r="1"/></svg>`,
			[]string{"handler", "alert"},
		},
		{
			"xlink href aliased through a custom prefix",
			`<svg xmlns="http://www.w3.org/2000/svg" xmlns:evil="http://www.w3.org/1999/xlink"><use evil:href="javascript:alert(1)"/></svg>`,
			[]string{"javascript:alert"},
		},
		{
			"anchor href aliased through a custom prefix",
			`<svg xmlns="http://www.w3.org/2000/svg" xmlns:e="http://www.w3.org/1999/xlink"><a e:href="javascript:alert(1)"><text>hi</text></a></svg>`,
			[]string{"javascript:alert"},
		},
		{
			// #3: attributeName carrying a prefix bound to the xlink namespace
			// still retargets href, so the whole animation element is dropped.
			"animate attributeName aliased through a custom prefix",
			`<svg xmlns="http://www.w3.org/2000/svg" xmlns:xlink="http://www.w3.org/1999/xlink" xmlns:evil="http://www.w3.org/1999/xlink"><a xlink:href="#x"><text>hi</text><animate attributeName="evil:href" to="javascript:alert(1)" begin="0s" dur="9s"/></a></svg>`,
			[]string{"javascript:alert", "<animate"},
		},
		{
			"set attributeName aliased prefix to external image href",
			`<svg xmlns="http://www.w3.org/2000/svg" xmlns:x="http://www.w3.org/1999/xlink"><image xlink:href="#x"><set attributeName="x:href" to="https://evil.example/beacon.png"/></image></svg>`,
			[]string{"evil.example", "<set"},
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			out := mustClean(t, c.in)
			for _, s := range c.mustNot {
				if strings.Contains(out, s) {
					t.Fatalf("Clean output still contains %q:\n%s", s, out)
				}
			}
			if _, err := Clean([]byte(out), 0); err != nil {
				t.Fatalf("Clean output failed to re-parse: %v\n%s", err, out)
			}
		})
	}
}

// TestStripsAttributes checks attribute-level sanitization: event handlers,
// style, and unsafe href values are removed but the element survives.
func TestStripsAttributes(t *testing.T) {
	cases := []struct {
		name        string
		in          string
		mustNot     []string
		mustSurvive string
	}{
		{
			"onload lowercase",
			svgHeader + `<circle cx="1" cy="1" r="1" onload="alert(1)"/></svg>`,
			[]string{"onload"},
			"circle",
		},
		{
			"ONLoad mixed case",
			svgHeader + `<circle cx="1" cy="1" r="1" ONLoad="alert(1)"/></svg>`,
			[]string{"onload", "ONLoad", "Onload"},
			"circle",
		},
		{
			"onclick",
			svgHeader + `<rect onclick="alert(1)" width="1" height="1"/></svg>`,
			[]string{"onclick"},
			"rect",
		},
		{
			"javascript href on anchor",
			svgHeader + `<a href="javascript:alert(1)"><text>click</text></a></svg>`,
			[]string{"javascript:"},
			"text",
		},
		{
			"xlink:href javascript",
			svgHeader + `<a xlink:href="javascript:alert(1)"><text>click</text></a></svg>`,
			[]string{"javascript:"},
			"text",
		},
		{
			"inline style attribute",
			svgHeader + `<rect style="fill:url(javascript:alert(1))" width="1" height="1"/></svg>`,
			[]string{"style", "javascript"},
			"rect",
		},
		{
			"external image href drops whole element",
			svgHeader + `<image href="https://evil.example/exfil.png" width="1" height="1"/></svg>`,
			[]string{"evil.example", "<image"},
			"",
		},
		{
			"external use href drops whole element",
			svgHeader + `<use xlink:href="https://evil.example/x.svg#y"/></svg>`,
			[]string{"evil.example", "<use"},
			"",
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			out := mustClean(t, c.in)
			for _, s := range c.mustNot {
				if strings.Contains(out, s) {
					t.Fatalf("Clean output still contains %q:\n%s", s, out)
				}
			}
			if c.mustSurvive != "" && !strings.Contains(out, c.mustSurvive) {
				t.Fatalf("Clean output missing expected element %q:\n%s", c.mustSurvive, out)
			}
			if _, err := Clean([]byte(out), 0); err != nil {
				t.Fatalf("Clean output failed to re-parse: %v\n%s", err, out)
			}
		})
	}
}

// TestAllowsSafeReferences checks that legitimate same-document and
// inline-image references are preserved, not stripped as collateral damage.
func TestAllowsSafeReferences(t *testing.T) {
	cases := []struct {
		name string
		in   string
		want string
	}{
		{
			"use fragment href",
			svgHeader + `<defs><circle id="c" r="1"/></defs><use xlink:href="#c"/></svg>`,
			`xlink:href="#c"`,
		},
		{
			"use plain fragment href (svg2)",
			svgHeader + `<defs><circle id="c" r="1"/></defs><use href="#c"/></svg>`,
			`href="#c"`,
		},
		{
			"image data URI png",
			svgHeader + `<image href="data:image/png;base64,iVBORw0KGgo=" width="1" height="1"/></svg>`,
			`data:image/png;base64,iVBORw0KGgo=`,
		},
		{
			"image data URI jpeg",
			svgHeader + `<image xlink:href="data:image/jpeg;base64,/9j/4AAQ" width="1" height="1"/></svg>`,
			`data:image/jpeg;base64,`,
		},
		{
			"textPath fragment href",
			svgHeader + `<defs><path id="p" d="M0 0 L10 10"/></defs><text><textPath href="#p">hi</textPath></text></svg>`,
			`href="#p"`,
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			out := mustClean(t, c.in)
			if !strings.Contains(out, c.want) {
				t.Fatalf("Clean output missing %q:\n%s", c.want, out)
			}
			if _, err := Clean([]byte(out), 0); err != nil {
				t.Fatalf("Clean output failed to re-parse: %v\n%s", err, out)
			}
		})
	}
}

// TestPreservesBenignContent checks that ordinary presentation markup
// (paths, gradients, transforms, text, viewBox) survives untouched in
// substance.
func TestPreservesBenignContent(t *testing.T) {
	in := svgHeader + `
	<defs>
	  <linearGradient id="g1" x1="0" y1="0" x2="1" y2="1">
	    <stop offset="0%" stop-color="#fff"/>
	    <stop offset="100%" stop-color="#000"/>
	  </linearGradient>
	</defs>
	<g transform="translate(1,2) rotate(45)">
	  <path d="M1 1 L9 9 Z" fill="url(#g1)"/>
	  <circle cx="5" cy="5" r="4" stroke="black" stroke-width="0.5"/>
	  <text x="1" y="9" font-size="2">Hello</text>
	</g>
	</svg>`
	out := mustClean(t, in)
	for _, want := range []string{
		"linearGradient", "stop-color", "translate(1,2) rotate(45)",
		`d="M1 1 L9 9 Z"`, `fill="url(#g1)"`, "circle", "Hello", "viewBox",
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("Clean dropped benign content %q:\n%s", want, out)
		}
	}
}

// TestIdempotent checks that re-running Clean on already-clean output (and
// on the sanitized result of every malicious fixture above) is a fixed
// point: nothing further gets stripped and no error occurs.
func TestIdempotent(t *testing.T) {
	inputs := []string{
		svgHeader + `<circle cx="1" cy="1" r="1" onload="alert(1)"/></svg>`,
		svgHeader + `<script>alert(1)</script></svg>`,
		svgHeader + `<image href="data:image/png;base64,iVBORw0KGgo=" width="1" height="1"/></svg>`,
		svgHeader + `<use xlink:href="#c"/></svg>`,
	}
	for _, in := range inputs {
		first := mustClean(t, in)
		second, err := Clean([]byte(first), 0)
		if err != nil {
			t.Fatalf("Clean of already-clean output errored: %v", err)
		}
		if string(second) != first {
			t.Fatalf("Clean is not idempotent:\nfirst:  %s\nsecond: %s", first, second)
		}
	}
}
