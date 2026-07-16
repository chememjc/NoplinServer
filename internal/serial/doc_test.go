package serial

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"
)

// Every fixture must round-trip byte-exactly through ParseDoc → Bytes.
func TestDocRoundTripFixtures(t *testing.T) {
	for name, want := range loadFixtures(t) {
		t.Run(name, func(t *testing.T) {
			content, err := os.ReadFile(filepath.Join("..", "..", "testdata", "serialized", want.File))
			if err != nil {
				t.Fatal(err)
			}
			doc, err := ParseDoc(content)
			if err != nil {
				t.Fatal(err)
			}
			if got := doc.Bytes(); !bytes.Equal(got, content) {
				t.Fatalf("round trip diverged:\n--- got ---\n%s\n--- want ---\n%s", got, content)
			}
			// Title/body must match the expectations where defined.
			if want.Title != "" || want.Body != "" {
				if doc.Title != want.Title {
					t.Errorf("title = %q, want %q", doc.Title, want.Title)
				}
				if doc.Body != want.Body {
					t.Errorf("body = %q, want %q", doc.Body, want.Body)
				}
			}
		})
	}
}

func TestDocEditPreservesUnknownProps(t *testing.T) {
	content := "Old Title\n\nOld body\n\n" +
		"id: 0123456789abcdef0123456789abcdef\n" +
		"parent_id: fedcba9876543210fedcba9876543210\n" +
		"future_field_x: some\\nescaped\n" +
		"updated_time: 2026-01-01T00:00:00.000Z\n" +
		"type_: 1"
	doc, err := ParseDoc([]byte(content))
	if err != nil {
		t.Fatal(err)
	}
	doc.Title = "New Title"
	doc.Body = "New body\n\nwith paragraphs"
	doc.SetProp("updated_time", "2026-02-02T00:00:00.000Z")

	out := string(doc.Bytes())
	for _, want := range []string{
		"New Title\n\nNew body\n\nwith paragraphs\n\n",
		"future_field_x: some\\nescaped\n",
		"updated_time: 2026-02-02T00:00:00.000Z\n",
		"type_: 1",
	} {
		if !contains(out, want) {
			t.Errorf("output missing %q:\n%s", want, out)
		}
	}
	// The edited doc must still be a valid item.
	if _, err := ExtractFields(doc.Bytes()); err != nil {
		t.Fatal(err)
	}
}

func TestDocSetPropInsertsBeforeType(t *testing.T) {
	doc, err := ParseDoc([]byte("id: 0123456789abcdef0123456789abcdef\ntype_: 2"))
	if err != nil {
		t.Fatal(err)
	}
	doc.SetProp("title", "escaped\nnewline")
	out := string(doc.Bytes())
	want := "id: 0123456789abcdef0123456789abcdef\ntitle: escaped\\nnewline\ntype_: 2"
	if out != want {
		t.Fatalf("got %q want %q", out, want)
	}
}

func TestDocEmptyTitleNote(t *testing.T) {
	// A note with an empty title serializes with an empty title line.
	content := "\n\nBody here\n\nid: 0123456789abcdef0123456789abcdef\ntype_: 1"
	doc, err := ParseDoc([]byte(content))
	if err != nil {
		t.Fatal(err)
	}
	if !doc.HasTitle || doc.Title != "" || doc.Body != "Body here" {
		t.Fatalf("doc = %+v", doc)
	}
	if got := string(doc.Bytes()); got != content {
		t.Fatalf("round trip %q != %q", got, content)
	}
}

func contains(s, sub string) bool { return bytes.Contains([]byte(s), []byte(sub)) }
