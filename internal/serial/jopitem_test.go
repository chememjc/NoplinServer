package serial

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"
)

// normalizeJSON round-trips a value through encoding/json so that all numbers
// become float64 and map/slice types are canonical. This lets us deep-compare
// BuildJopItem output (which uses int64 for integer columns) against the Node
// oracle / golden JSON (whose numbers decode as float64) without caring about
// the Go-side integer vs float representation.
func normalizeJSON(t *testing.T, v any) any {
	t.Helper()
	raw, err := json.Marshal(v)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	var out any
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	return out
}

func readFixture(t *testing.T, name string) []byte {
	t.Helper()
	p := filepath.Join("..", "..", "testdata", "serialized", name)
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatalf("read fixture %s: %v", name, err)
	}
	return b
}

// TestBuildJopItemGolden checks BuildJopItem against the checked-in golden
// files under testdata/jopitem/, one per serialized fixture. The goldens were
// produced by the real client via testdata/jopitem/oracle.mjs. This test runs
// with no external dependencies (pure Go).
func TestBuildJopItemGolden(t *testing.T) {
	goldenDir := filepath.Join("..", "..", "testdata", "jopitem")
	entries, err := os.ReadDir(goldenDir)
	if err != nil {
		t.Fatalf("read golden dir: %v", err)
	}
	count := 0
	for _, e := range entries {
		if !strings.HasSuffix(e.Name(), ".json") {
			continue
		}
		name := e.Name()
		t.Run(name, func(t *testing.T) {
			goldenRaw, err := os.ReadFile(filepath.Join(goldenDir, name))
			if err != nil {
				t.Fatal(err)
			}
			var want any
			if err := json.Unmarshal(goldenRaw, &want); err != nil {
				t.Fatalf("golden %s: %v", name, err)
			}

			fixture := strings.TrimSuffix(name, ".json") + ".md"
			got, err := BuildJopItem(readFixture(t, fixture))
			if err != nil {
				t.Fatalf("BuildJopItem(%s): %v", fixture, err)
			}
			if !reflect.DeepEqual(normalizeJSON(t, got), want) {
				gj, _ := json.MarshalIndent(normalizeJSON(t, got), "", "  ")
				t.Errorf("BuildJopItem(%s) mismatch\n--- got ---\n%s\n--- want ---\n%s",
					fixture, gj, goldenRaw)
			}
		})
		count++
	}
	if count == 0 {
		t.Fatal("no golden files found under testdata/jopitem")
	}
}

type oracleOutput struct {
	Schema map[string]map[string]string `json:"schema"`
	Items  map[string]json.RawMessage   `json:"items"`
}

// TestBuildJopItemOracleNode runs the REAL Joplin client BaseItem.unserialize
// (via testdata/jopitem/oracle.mjs) over every serialized fixture and asserts
// BuildJopItem reproduces it exactly. It also asserts that serial's transcribed
// field-type table (jopSchema) matches the client's live SQLite schema. Skipped
// when node or the pinned @joplin/lib is unavailable.
func TestBuildJopItemOracleNode(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not found; skipping jopItem oracle harness")
	}
	harness, _ := filepath.Abs(filepath.Join("..", "..", "testdata", "jopitem", "oracle.mjs"))
	out, err := exec.Command(node, harness).CombinedOutput()
	if err != nil {
		t.Fatalf("oracle harness failed: %v\n%s", err, out)
	}
	if strings.HasPrefix(strings.TrimSpace(string(out)), "SKIP:") {
		t.Skipf("oracle skipped: %s", strings.TrimSpace(string(out)))
	}

	var oracle oracleOutput
	if err := json.Unmarshal(out, &oracle); err != nil {
		t.Fatalf("parse oracle output: %v\n%s", err, out)
	}

	// 1. The transcribed field table must match the live client schema exactly.
	kindName := map[fieldKind]string{kindInt: "INT", kindText: "TEXT", kindNumeric: "NUMERIC"}
	for typeStr, cols := range oracle.Schema {
		typeNum, err := strconv.Atoi(typeStr)
		if err != nil {
			t.Fatalf("bad schema type key %q", typeStr)
		}
		goTable, ok := jopSchema[typeNum]
		if !ok {
			t.Errorf("jopSchema missing type %d", typeNum)
			continue
		}
		if len(goTable) != len(cols) {
			t.Errorf("type %d: jopSchema has %d columns, client has %d", typeNum, len(goTable), len(cols))
		}
		for col, wantKind := range cols {
			gk, ok := goTable[col]
			if !ok {
				t.Errorf("type %d: jopSchema missing column %q (client: %s)", typeNum, col, wantKind)
				continue
			}
			if kindName[gk] != wantKind {
				t.Errorf("type %d col %q: jopSchema=%s client=%s", typeNum, col, kindName[gk], wantKind)
			}
		}
	}

	// 2. BuildJopItem must reproduce the client's unserialize output per fixture.
	for fixture, wantRaw := range oracle.Items {
		t.Run(fixture, func(t *testing.T) {
			var want any
			if err := json.Unmarshal(wantRaw, &want); err != nil {
				t.Fatalf("oracle item %s: %v", fixture, err)
			}
			got, err := BuildJopItem(readFixture(t, fixture))
			if err != nil {
				t.Fatalf("BuildJopItem(%s): %v", fixture, err)
			}
			if !reflect.DeepEqual(normalizeJSON(t, got), want) {
				gj, _ := json.MarshalIndent(normalizeJSON(t, got), "", "  ")
				wj, _ := json.MarshalIndent(want, "", "  ")
				t.Errorf("BuildJopItem(%s) != client unserialize\n--- got ---\n%s\n--- want ---\n%s",
					fixture, gj, wj)
			}
		})
	}
}

// TestBuildJopItemNoPanic feeds malformed / adversarial input to BuildJopItem
// and requires an error (never a panic). BuildJopItem is on the sync hot path;
// a panic on a corrupt stored item must never take down the server.
func TestBuildJopItemNoPanic(t *testing.T) {
	garbage := []string{
		"",
		"\x00",
		"no colon here",
		"type_",
		"type_:",
		"type_: ",
		"type_: 0",
		"type_: abc",
		"type_: 999",        // unknown type
		"type_: 3",          // Setting: not a sync item type
		"id: x\ntype_: 1",   // note, minimal
		":\ntype_: 1",       // empty key line
		"\n\n\n",            // only blank lines
		"title\n\ntype_: 2", // folder with title, no id
		"latitude: nope\ntype_: 1\nid: " + strings.Repeat("g", 32),
		"title_diff: {bad json\ntype_: 13\nid: 1234567890abcdef1234567890abcdef",
		strings.Repeat("a: b\n", 5000) + "type_: 1", // many props
		"created_time: not-a-date\ntype_: 1\nid: abcdef01abcdef01abcdef01abcdef01",
		"type_: 1\r\nid: x", // CR handling
	}
	for i, g := range garbage {
		func() {
			defer func() {
				if r := recover(); r != nil {
					t.Errorf("case %d %q panicked: %v", i, g, r)
				}
			}()
			// Result is ignored; we only require no panic. Errors are fine.
			_, _ = BuildJopItem([]byte(g))
		}()
	}
}
