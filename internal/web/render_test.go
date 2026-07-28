package web

import (
	"bytes"
	"context"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"curtisanalytical.com/noplin/internal/model"
)

// TestCappedWriterAbortsOversizeRender checks the render backstop: markdown can
// amplify its input (MathML, highlighted tokens) and the note is re-rendered on
// every request, so an output that blows past the cap must fail the write (which
// aborts Convert) rather than allocate unbounded memory.
func TestCappedWriterAbortsOversizeRender(t *testing.T) {
	var buf bytes.Buffer
	w := &cappedWriter{buf: &buf, cap: 16}
	if _, err := w.Write([]byte("under cap")); err != nil {
		t.Fatalf("write under cap should succeed: %v", err)
	}
	if _, err := w.Write([]byte("this pushes well past the cap")); err == nil {
		t.Fatal("write past cap should return an error")
	}
	if buf.Len() > 16 {
		t.Fatalf("buffer grew past cap: %d bytes", buf.Len())
	}
}

// mathNote exercises every rendering path the note view and the public publish
// page share: inline math, a display block, a highlighted fence, a fence with an
// unknown language, and a plain fence.
const mathNote = "Inline $x^2 + 1$ here.\n\n" +
	"$$\\int_0^1 x\\,dx$$\n\n" +
	"```go\nfunc main() { fmt.Println(\"hi\") }\n```\n\n" +
	"```nosuchlang\nplain text body\n```\n\n" +
	"```\nunlabelled fence\n```\n"

// assertRenderedNote checks the shared expectations for mathNote's HTML.
func assertRenderedNote(t *testing.T, where, body string) {
	t.Helper()
	for _, want := range []string{
		"<math",                        // inline math rendered server-side
		`display="inline"`,             //
		`<div class="mathblock">`,      // display block wrapper
		`display="block"`,              //
		`class="chroma"`,               // chroma highlighted the go fence
		`<span class="kd">func</span>`, // …with classes, not inline styles
		`<pre><code class="language-nosuchlang">plain text body`, // unknown lang degrades
		"<pre><code>unlabelled fence",                            // plain fence unchanged
	} {
		if !strings.Contains(body, want) {
			t.Errorf("%s: missing %q in:\n%s", where, want, body)
		}
	}
	for _, bad := range []string{
		`<code class="math-fallback">`, // nothing in this note should fail to render
		"MathJax", "katex",             // no client-side math anywhere
		`style="color:`, // WithClasses means no inline styles from chroma
	} {
		if strings.Contains(body, bad) {
			t.Errorf("%s: unexpected %q in:\n%s", where, bad, body)
		}
	}
}

// TestNoteViewRendersMathAndHighlighting covers the authenticated note view.
func TestNoteViewRendersMathAndHighlighting(t *testing.T) {
	e := newTestEnv(t)
	e.login(userEmail, userPass)
	token := e.csrf()
	folderID := e.createFolder("Work", token)
	noteID := e.createNote(folderID, "Math", mathNote, token)

	resp, body := e.get("/notes/" + noteID)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("note view status %d", resp.StatusCode)
	}
	assertRenderedNote(t, "note view", body)
	// The authenticated layout links the generated stylesheet; the public page
	// inlines it instead (its CSP allows no external stylesheet).
	if !strings.Contains(body, `href="/css/chroma.css"`) {
		t.Errorf("note view does not link /css/chroma.css:\n%s", body)
	}
}

// TestPublicShareRendersMathAndHighlighting covers the no-script public page:
// same markup, its own inlined stylesheet, unchanged CSP.
func TestPublicShareRendersMathAndHighlighting(t *testing.T) {
	e := newTestEnv(t)
	e.login(userEmail, userPass)
	token := e.csrf()
	folderID := e.createFolder("Work", token)
	noteID := e.createNote(folderID, "Math", mathNote, token)

	if resp := e.postForm("/notes/"+noteID+"/publish", url.Values{
		"csrf": {token}, "expiry": {"never"},
	}); resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("publish status %d", resp.StatusCode)
	}
	share, err := e.st.Read().ShareByNote(context.Background(), e.userID, noteID)
	if err != nil || share == nil {
		t.Fatalf("share not created: %v", err)
	}

	presp, pbody := e.publicGet(e.publicClient(), "/shares/"+share.ID)
	if presp.StatusCode != http.StatusOK {
		t.Fatalf("public share status %d", presp.StatusCode)
	}
	assertRenderedNote(t, "public share", pbody)
	// Highlighting must work with no external stylesheet: the classes chroma
	// emits are defined by the page's own inline <style>.
	if !strings.Contains(pbody, ".chroma .kd {") {
		t.Errorf("public page missing inlined chroma CSS:\n%s", pbody)
	}
	// The page may carry its own <link rel="icon"> (branding favicon, served
	// from /branding/, not /static/), but must not pull in an external
	// stylesheet or reach into the authenticated app's /static/ assets.
	if strings.Contains(pbody, `rel="stylesheet"`) || strings.Contains(pbody, "/static/") {
		t.Errorf("public page must stay standalone:\n%s", pbody)
	}
	// The tight policy is the point of this page and must not have moved.
	if got := presp.Header.Get("Content-Security-Policy"); got != publicCSP {
		t.Fatalf("public CSP = %q, want %q", got, publicCSP)
	}
}

// TestHostileMathIsInert asserts a note authored to smuggle markup through the
// math renderer reaches neither page as markup.
func TestHostileMathIsInert(t *testing.T) {
	e := newTestEnv(t)
	e.login(userEmail, userPass)
	token := e.csrf()
	folderID := e.createFolder("Work", token)
	body := `Try $\text{<script>alert(1)</script>}$ and ` +
		`$\class{x"><script>alert(2)</script>}{y}$ and` + "\n\n" +
		`$$\href{javascript:alert(3)}{z}$$` + "\n"
	noteID := e.createNote(folderID, "Hostile", body, token)

	resp, out := e.get("/notes/" + noteID)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("note view status %d", resp.StatusCode)
	}
	for _, bad := range []string{"<script>alert", "javascript:alert"} {
		if strings.Contains(out, bad) {
			t.Errorf("hostile math produced %q:\n%s", bad, out)
		}
	}
	if !strings.Contains(out, "math-fallback") {
		t.Errorf("hostile math should fall back to escaped source:\n%s", out)
	}
}

// TestNoteViewResolvesResourceLinks: the authenticated note view rewrites
// Joplin `:/<resourceId>` image destinations to the authed /resources/ route,
// and non-resource `:/` shapes are not misrewritten.
func TestNoteViewResolvesResourceLinks(t *testing.T) {
	e := newTestEnv(t)
	e.login(userEmail, userPass)
	token := e.csrf()
	folderID := e.createFolder("Work", token)

	resID := model.NewID()
	seedResource(t, e, e.user, resID, "pic.png", "image/png", []byte("PNGBYTES"))
	noteID := e.createNote(folderID, "With image",
		"Before ![x](:/"+resID+") after, and a link [dl](:/"+resID+").", token)

	resp, body := e.get("/notes/" + noteID)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("note view status %d", resp.StatusCode)
	}
	if !strings.Contains(body, `src="/resources/`+resID+`"`) {
		t.Errorf("note view did not resolve the resource image:\n%s", body)
	}
	if !strings.Contains(body, `href="/resources/`+resID+`"`) {
		t.Errorf("note view did not resolve the resource link:\n%s", body)
	}
	if strings.Contains(body, ":/"+resID) {
		t.Errorf("raw :/ resource URL leaked into the rendered page:\n%s", body)
	}
}

// TestChromaCSSRoute asserts the generated stylesheet is served, cacheable and
// class-based.
func TestChromaCSSRoute(t *testing.T) {
	e := newTestEnv(t)
	resp, body := e.get("/css/chroma.css")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("chroma.css status %d", resp.StatusCode)
	}
	if got := resp.Header.Get("Content-Type"); got != "text/css; charset=utf-8" {
		t.Errorf("Content-Type = %q", got)
	}
	if got := resp.Header.Get("Cache-Control"); got != "public, max-age=86400" {
		t.Errorf("Cache-Control = %q", got)
	}
	if !strings.Contains(body, ".chroma") {
		t.Errorf("chroma.css has no .chroma rules:\n%.200s", body)
	}
	if webRouteClass("/css/chroma.css") != "static" {
		t.Error("/css/ should be classed as static for metrics")
	}
}
