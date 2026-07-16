package serial

import (
	"strings"
	"testing"
)

func TestParsePropsNote(t *testing.T) {
	content := "My Title\n\nBody paragraph one.\n\nBody paragraph two with fake prop:\nid: not-a-real-prop\n\n" +
		"id: 0123456789abcdef0123456789abcdef\n" +
		"parent_id: fedcba9876543210fedcba9876543210\n" +
		"updated_time: 2026-07-16T10:00:00.123Z\n" +
		"type_: 1"

	props, err := ParseProps([]byte(content))
	if err != nil {
		t.Fatal(err)
	}
	// Only the tail after the LAST blank line is props; the body's
	// prop-looking line must not leak in.
	if len(props.List) != 4 {
		t.Fatalf("expected 4 props, got %+v", props.List)
	}
	if id, _ := props.Get("id"); id != "0123456789abcdef0123456789abcdef" {
		t.Fatalf("id = %q", id)
	}

	f, err := ExtractFields([]byte(content))
	if err != nil {
		t.Fatal(err)
	}
	if f.Type != 1 || f.ParentID != "fedcba9876543210fedcba9876543210" {
		t.Fatalf("fields: %+v", f)
	}
	if f.UpdatedTime != 1784196000123 {
		t.Fatalf("updated_time ms = %d", f.UpdatedTime)
	}
}

func TestParsePropsOnlyTail(t *testing.T) {
	// A props-only item (no title/body blocks) must parse too.
	content := "id: 0123456789abcdef0123456789abcdef\ntype_: 5"
	f, err := ExtractFields([]byte(content))
	if err != nil {
		t.Fatal(err)
	}
	if f.Type != 5 {
		t.Fatalf("type = %d", f.Type)
	}
}

func TestParsePropsRejects(t *testing.T) {
	cases := map[string]string{
		"empty":            "",
		"no type_ tail":    "Title\n\nBody only",
		"type_ not last":   "type_: 1\nid: 0123456789abcdef0123456789abcdef",
		"bad id":           "id: zz\ntype_: 1",
		"missing id":       "parent_id: x\ntype_: 1",
		"null byte":        "id: 0123456789abcdef0123456789abcdef\ntype_: 1\x00",
		"bad type":         "id: 0123456789abcdef0123456789abcdef\ntype_: banana",
		"bad updated_time": "id: 0123456789abcdef0123456789abcdef\nupdated_time: yesterday\ntype_: 1",
	}
	for name, content := range cases {
		if _, err := ExtractFields([]byte(content)); err == nil {
			t.Errorf("%s: expected error", name)
		}
	}
}

func TestEncryptedItemParses(t *testing.T) {
	content := "id: 0123456789abcdef0123456789abcdef\n" +
		"parent_id: \n" +
		"share_id: \n" +
		"encryption_applied: 1\n" +
		"encryption_cipher_text: JED01000024090123456789abcdef0123456789abcdefDEADBEEF\n" +
		"updated_time: 2026-01-01T00:00:00.000Z\n" +
		"type_: 1"
	f, err := ExtractFields([]byte(content))
	if err != nil {
		t.Fatal(err)
	}
	if !f.EncryptionApplied || f.Type != 1 {
		t.Fatalf("fields: %+v", f)
	}
}

func TestEscapeRoundTrip(t *testing.T) {
	for _, v := range []string{
		"plain", "line1\nline2", "cr\rhere", `literal\n backslash-n`, "mixed\n\r" + `\n`,
	} {
		if got := Unescape(Escape(v)); got != v {
			t.Errorf("round trip %q -> %q -> %q", v, Escape(v), got)
		}
	}
}

func TestTimeRoundTrip(t *testing.T) {
	const ms = int64(1784196000123)
	s := FormatTime(ms)
	if !strings.HasSuffix(s, "Z") || !strings.Contains(s, ".123") {
		t.Fatalf("format = %q", s)
	}
	back, err := ParseTime(s)
	if err != nil || back != ms {
		t.Fatalf("round trip = %d, %v", back, err)
	}
	if FormatTime(0) != "" {
		t.Fatal("zero time must format empty")
	}
	if v, err := ParseTime(""); err != nil || v != 0 {
		t.Fatal("empty time must parse to 0")
	}
}

func FuzzParseProps(f *testing.F) {
	f.Add([]byte("Title\n\nBody\n\nid: 0123456789abcdef0123456789abcdef\ntype_: 1"))
	f.Add([]byte("id: 0123456789abcdef0123456789abcdef\ntype_: 1"))
	f.Add([]byte(":\n\n:::"))
	f.Fuzz(func(t *testing.T, data []byte) {
		// Must never panic; errors are fine.
		props, err := ParseProps(data)
		if err == nil && len(props.List) == 0 {
			t.Fatal("nil error with empty props")
		}
	})
}
