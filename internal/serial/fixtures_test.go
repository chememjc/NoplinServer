package serial

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

// fixtureExpectation mirrors testdata/serialized/EXPECTED.json, generated
// from the format spec in testdata/FORMAT.md.
type fixtureExpectation struct {
	File                  string            `json:"file"`
	ByteLength            int               `json:"byte_length"`
	EndsWithTrailingNL    bool              `json:"ends_with_trailing_newline"`
	Type                  int               `json:"type_"`
	Title                 string            `json:"title"`
	Body                  string            `json:"body"`
	UpdatedTimeMS         int64             `json:"updated_time_ms"`
	PropsRaw              map[string]string `json:"props_raw"`
}

func loadFixtures(t *testing.T) map[string]fixtureExpectation {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("..", "..", "testdata", "serialized", "EXPECTED.json"))
	if err != nil {
		t.Skipf("fixtures not present: %v", err)
	}
	var out map[string]fixtureExpectation
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("EXPECTED.json: %v", err)
	}
	return out
}

func TestFixturesParse(t *testing.T) {
	for name, want := range loadFixtures(t) {
		t.Run(name, func(t *testing.T) {
			content, err := os.ReadFile(filepath.Join("..", "..", "testdata", "serialized", want.File))
			if err != nil {
				t.Fatal(err)
			}
			if len(content) != want.ByteLength {
				t.Errorf("fixture is %d bytes, expected %d", len(content), want.ByteLength)
			}

			props, err := ParseProps(content)
			if err != nil {
				t.Fatalf("ParseProps: %v", err)
			}
			for key, wantVal := range want.PropsRaw {
				got, ok := props.Get(key)
				if !ok {
					t.Errorf("missing prop %q", key)
					continue
				}
				if got != wantVal {
					t.Errorf("prop %q = %q, want %q", key, got, wantVal)
				}
			}
			if len(props.List) != len(want.PropsRaw) {
				t.Errorf("parsed %d props, want %d", len(props.List), len(want.PropsRaw))
			}

			fields, err := ExtractFields(content)
			if err != nil {
				t.Fatalf("ExtractFields: %v", err)
			}
			if fields.Type != want.Type {
				t.Errorf("type = %d, want %d", fields.Type, want.Type)
			}
			if want.UpdatedTimeMS != 0 && fields.UpdatedTime != want.UpdatedTimeMS {
				t.Errorf("updated_time = %d, want %d", fields.UpdatedTime, want.UpdatedTimeMS)
			}
			if enc, ok := want.PropsRaw["encryption_applied"]; ok {
				if fields.EncryptionApplied != (enc == "1") {
					t.Errorf("encryption_applied = %v, want %q", fields.EncryptionApplied, enc)
				}
			}
			if id, ok := want.PropsRaw["id"]; ok && id != "" {
				if fields.ID != id {
					t.Errorf("id = %q, want %q", fields.ID, id)
				}
			}
		})
	}
}
