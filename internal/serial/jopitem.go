package serial

import (
	"encoding/json"
	"fmt"
	"math"
	"strconv"
	"strings"
)

// BuildJopItem reproduces exactly what the Joplin client's
// BaseItem.unserialize(content) returns for a serialized item, as a
// JSON-marshalable map. This is wire-compatibility code for the
// delta-with-items sync optimization: the client consumes this output with no
// fallback, so the value TYPES must match the client byte-for-byte after JSON
// marshaling.
//
// The pipeline mirrors models/BaseItem.js from the pinned Joplin 3.6.2 client
// (integration/node_modules/@joplin/lib):
//
//   - The raw props tail is parsed (ParseDoc), first occurrence of a duplicate
//     key wins (the client's backward scan overwrites, leaving the earliest
//     line).
//   - Keys that are not columns of the item's table are dropped
//     (removeUnknownFields); type_ always survives.
//   - title is emitted (unescaped) whenever the file had a title block AND the
//     table has a title column. body is emitted (raw, never unescaped) only for
//     notes (type_ == 1), possibly empty.
//   - Per-field coercion follows BaseItem.unserialize_format:
//   - created_time / updated_time / user_created_time / user_updated_time:
//     ISO-8601 -> epoch-ms, then formatValue(INT) -> NUMBER (empty -> 0).
//   - latitude / longitude -> Number(v).toFixed(8) STRING; altitude ->
//     .toFixed(4) STRING.
//   - title_diff / body_diff -> JSON.parse'd value ("" stays "").
//   - INT / NUMERIC columns -> NUMBER (empty -> 0); TEXT columns -> unescaped
//     STRING.
//   - type_ -> NUMBER.
//
// NOTE ON A KNOWN DIVERGENCE: testdata/FORMAT.md and testdata/serialized/
// EXPECTED.json claim the four ISO timestamp fields come out of unserialize as
// STRINGS. That is wrong for the pinned 3.6.2 client: those columns are declared
// INT, so unserialize_format runs the moment('x') string back through
// Database.formatValue(INT, ...) = Number(...), yielding NUMBERS. Verified live
// via testdata/jopitem/oracle.mjs against the real BaseItem.unserialize.
func BuildJopItem(content []byte) (map[string]any, error) {
	doc, err := ParseDoc(content)
	if err != nil {
		return nil, err
	}

	// ParseDoc guarantees the last prop line is type_. The client does
	// Number(output.type_) and rejects a falsy result (missing, "0", NaN).
	typeRaw, _ := doc.Props.Get("type_")
	t, err := strconv.Atoi(strings.TrimSpace(typeRaw))
	if err != nil || t == 0 {
		return nil, fmt.Errorf("%w: missing/invalid type_ %q", ErrMalformed, typeRaw)
	}
	schema, ok := jopSchema[t]
	if !ok {
		// The client throws JoplinError('unknownItemType') from itemClass().
		return nil, fmt.Errorf("%w: unknown/unsupported type_ %d", ErrMalformed, t)
	}

	out := map[string]any{"type_": int64(t)}
	seen := map[string]bool{"type_": true}
	for _, p := range doc.Props.List {
		if seen[p.Key] {
			continue // first occurrence wins (matches the client's backward scan)
		}
		seen[p.Key] = true
		kind, isColumn := schema[p.Key]
		if !isColumn {
			continue // removeUnknownFields drops non-columns
		}
		v, err := coerceField(p.Key, kind, p.Value)
		if err != nil {
			return nil, err
		}
		out[p.Key] = v
	}

	// title/body blocks are added after the prop loop, so a title/body block
	// overrides any (malformed) same-named prop line, exactly as the client does.
	if doc.HasTitle {
		if _, hasTitle := schema["title"]; hasTitle {
			out["title"] = doc.Title // already unescaped by ParseDoc
		}
	}
	if t == typeNote {
		out["body"] = doc.Body // raw block text, never unescaped
	}
	return out, nil
}

const typeNote = 1

// isoTimestampField is the exact set of prop names unserialize_format converts
// from an ISO-8601 string to epoch-ms (all four are INT columns wherever they
// appear, so the result is a NUMBER).
var isoTimestampField = map[string]bool{
	"created_time":      true,
	"updated_time":      true,
	"user_created_time": true,
	"user_updated_time": true,
}

// coerceField replicates BaseItem.unserialize_format for a single (column,
// rawValue) pair. rawValue is the still-escaped wire value.
func coerceField(name string, kind fieldKind, raw string) (any, error) {
	switch name {
	case "latitude", "longitude":
		return jsToFixed(raw, 8), nil
	case "altitude":
		return jsToFixed(raw, 4), nil
	case "title_diff", "body_diff":
		if raw == "" {
			return "", nil
		}
		var v any
		if err := json.Unmarshal([]byte(raw), &v); err != nil {
			return nil, fmt.Errorf("%w: %s is not valid JSON: %v", ErrMalformed, name, err)
		}
		// JSON.parse of a bare string still passes through the unescape cascade;
		// arrays/objects/numbers do not.
		if s, ok := v.(string); ok {
			return Unescape(s), nil
		}
		return v, nil
	}

	if isoTimestampField[name] {
		ms, err := ParseTime(raw) // "" -> 0
		if err != nil {
			return nil, fmt.Errorf("%w: %s: %v", ErrMalformed, name, err)
		}
		return ms, nil // int64; formatValue(INT) makes this a NUMBER
	}

	switch kind {
	case kindInt, kindNumeric:
		return coerceNumber(raw), nil
	default: // kindText
		return Unescape(raw), nil
	}
}

// coerceNumber mimics JavaScript Number(rawValue) for INT/NUMERIC columns.
// Empty string -> 0. Integers become int64 (avoids exponent formatting when
// marshaled); non-integers become float64; unparseable values become nil so
// json.Marshal emits null (matching JSON.stringify(NaN) === "null").
func coerceNumber(raw string) any {
	s := strings.TrimSpace(raw)
	if s == "" {
		return int64(0)
	}
	if i, err := strconv.ParseInt(s, 10, 64); err == nil {
		return i
	}
	f := jsParseFloat(s)
	if math.IsNaN(f) || math.IsInf(f, 0) {
		return nil
	}
	return f
}

// jsToFixed reproduces Number(rawValue).toFixed(places) as a string.
func jsToFixed(raw string, places int) string {
	f := jsParseFloat(raw)
	return strconv.FormatFloat(f, 'f', places, 64)
}

// jsParseFloat mimics JavaScript Number(string): empty -> 0, otherwise a
// numeric parse, with NaN on failure.
func jsParseFloat(raw string) float64 {
	s := strings.TrimSpace(raw)
	if s == "" {
		return 0
	}
	f, err := strconv.ParseFloat(s, 64)
	if err != nil {
		return math.NaN()
	}
	return f
}

type fieldKind int

const (
	kindText fieldKind = iota
	kindInt
	kindNumeric
)

// jopSchema maps each supported jop type_ to its table columns and SQL kinds.
// Transcribed directly from the live Joplin 3.6.2 schema (JoplinDatabase
// structureSql + migrations), captured via testdata/jopitem/oracle.mjs and
// asserted to match in TestJopSchemaMatchesOracle. Column order is irrelevant
// here: unserialize produces an unordered object, so only the column set and
// its kind matter.
//
// Notable for this pin: notes have neither is_locked nor extracted_resource_ids;
// resources have ocr_driver_id but no is_locked; revisions carry metadata_diff
// (TEXT, not JSON-parsed) alongside title_diff/body_diff.
var jopSchema = map[int]map[string]fieldKind{
	1: { // Note
		"id":                     kindText,
		"parent_id":              kindText,
		"title":                  kindText,
		"body":                   kindText,
		"created_time":           kindInt,
		"updated_time":           kindInt,
		"is_conflict":            kindInt,
		"latitude":               kindNumeric,
		"longitude":              kindNumeric,
		"altitude":               kindNumeric,
		"author":                 kindText,
		"source_url":             kindText,
		"is_todo":                kindInt,
		"todo_due":               kindInt,
		"todo_completed":         kindInt,
		"source":                 kindText,
		"source_application":     kindText,
		"application_data":       kindText,
		"order":                  kindNumeric,
		"user_created_time":      kindInt,
		"user_updated_time":      kindInt,
		"encryption_cipher_text": kindText,
		"encryption_applied":     kindInt,
		"markup_language":        kindInt,
		"is_shared":              kindInt,
		"share_id":               kindText,
		"conflict_original_id":   kindText,
		"master_key_id":          kindText,
		"user_data":              kindText,
		"deleted_time":           kindInt,
	},
	2: { // Folder
		"id":                     kindText,
		"title":                  kindText,
		"created_time":           kindInt,
		"updated_time":           kindInt,
		"user_created_time":      kindInt,
		"user_updated_time":      kindInt,
		"encryption_cipher_text": kindText,
		"encryption_applied":     kindInt,
		"parent_id":              kindText,
		"is_shared":              kindInt,
		"share_id":               kindText,
		"master_key_id":          kindText,
		"icon":                   kindText,
		"user_data":              kindText,
		"deleted_time":           kindInt,
	},
	4: { // Resource
		"id":                        kindText,
		"title":                     kindText,
		"mime":                      kindText,
		"filename":                  kindText,
		"created_time":              kindInt,
		"updated_time":              kindInt,
		"user_created_time":         kindInt,
		"user_updated_time":         kindInt,
		"file_extension":            kindText,
		"encryption_cipher_text":    kindText,
		"encryption_applied":        kindInt,
		"encryption_blob_encrypted": kindInt,
		"size":                      kindInt,
		"is_shared":                 kindInt,
		"share_id":                  kindText,
		"master_key_id":             kindText,
		"user_data":                 kindText,
		"blob_updated_time":         kindInt,
		"ocr_text":                  kindText,
		"ocr_details":               kindText,
		"ocr_status":                kindInt,
		"ocr_error":                 kindText,
		"ocr_driver_id":             kindInt,
	},
	5: { // Tag
		"id":                     kindText,
		"title":                  kindText,
		"created_time":           kindInt,
		"updated_time":           kindInt,
		"user_created_time":      kindInt,
		"user_updated_time":      kindInt,
		"encryption_cipher_text": kindText,
		"encryption_applied":     kindInt,
		"is_shared":              kindInt,
		"parent_id":              kindText,
		"user_data":              kindText,
	},
	6: { // NoteTag
		"id":                     kindText,
		"note_id":                kindText,
		"tag_id":                 kindText,
		"created_time":           kindInt,
		"updated_time":           kindInt,
		"user_created_time":      kindInt,
		"user_updated_time":      kindInt,
		"encryption_cipher_text": kindText,
		"encryption_applied":     kindInt,
		"is_shared":              kindInt,
	},
	9: { // MasterKey
		"id":                 kindText,
		"created_time":       kindInt,
		"updated_time":       kindInt,
		"source_application": kindText,
		"encryption_method":  kindInt,
		"checksum":           kindText,
		"content":            kindText,
	},
	13: { // Revision
		"id":                     kindText,
		"parent_id":              kindText,
		"item_type":              kindInt,
		"item_id":                kindText,
		"item_updated_time":      kindInt,
		"title_diff":             kindText,
		"body_diff":              kindText,
		"metadata_diff":          kindText,
		"encryption_cipher_text": kindText,
		"encryption_applied":     kindInt,
		"updated_time":           kindInt,
		"created_time":           kindInt,
	},
}
