package serial

import (
	"fmt"
	"strings"
)

// Doc is a fully parsed serialized item, able to round-trip back to bytes.
// Unknown props are preserved verbatim (raw, still-escaped values), which
// keeps the web editor and JEX import forward-compatible with fields newer
// clients may add.
//
// Layout rules (see testdata/FORMAT.md):
//   - Title block: single line, present for item types with a title column
//     (notes, folders, resources, tags — not note_tags), even when empty.
//   - Body block: present only when the body is non-empty (notes only).
//   - Props block: always present; last line is "type_: <n>".
//   - Blocks join with "\n\n"; no trailing newline.
type Doc struct {
	Title    string // unescaped
	HasTitle bool
	Body     string // raw, never escaped
	Props    *Props // raw (escaped) values, file order preserved
}

// ParseDoc splits serialized content into title/body/props.
func ParseDoc(content []byte) (*Doc, error) {
	if strings.ContainsRune(string(content), 0) {
		return nil, fmt.Errorf("%w: contains a null byte", ErrMalformed)
	}
	lines := strings.Split(string(content), "\n")

	// Scan backward for the last blank line: the props/body boundary.
	boundary := -1
	for i := len(lines) - 1; i >= 0; i-- {
		if strings.TrimSpace(lines[i]) == "" {
			boundary = i
			break
		}
	}

	var before, propLines []string
	if boundary == -1 {
		propLines = lines
	} else {
		before = lines[:boundary]
		propLines = lines[boundary+1:]
	}

	props := &Props{}
	for _, line := range propLines {
		key, value, found := strings.Cut(line, ":")
		key = strings.TrimSpace(key)
		if !found || key == "" {
			return nil, fmt.Errorf("%w: bad prop line %q", ErrMalformed, line)
		}
		props.List = append(props.List, Prop{Key: key, Value: strings.TrimSpace(value)})
	}
	if len(props.List) == 0 {
		return nil, fmt.Errorf("%w: no props", ErrMalformed)
	}
	if last := props.List[len(props.List)-1]; last.Key != "type_" {
		return nil, fmt.Errorf("%w: last prop must be type_, got %q", ErrMalformed, last.Key)
	}

	doc := &Doc{Props: props}
	if len(before) > 0 {
		doc.HasTitle = true
		doc.Title = Unescape(before[0])
	}
	if len(before) > 2 {
		doc.Body = strings.Join(before[2:], "\n")
	}
	return doc, nil
}

// Bytes reassembles the document into serialized form.
func (d *Doc) Bytes() []byte {
	var blocks []string
	if d.HasTitle {
		blocks = append(blocks, Escape(d.Title))
	}
	if d.Body != "" {
		blocks = append(blocks, d.Body)
	}
	var b strings.Builder
	for i, p := range d.Props.List {
		if i > 0 {
			b.WriteByte('\n')
		}
		b.WriteString(p.Key)
		b.WriteString(": ")
		b.WriteString(p.Value)
	}
	blocks = append(blocks, b.String())
	return []byte(strings.Join(blocks, "\n\n"))
}

// GetProp returns the unescaped value of key.
func (d *Doc) GetProp(key string) (string, bool) {
	raw, ok := d.Props.Get(key)
	if !ok {
		return "", false
	}
	return Unescape(raw), true
}

// SetProp sets key to the given unescaped value, escaping it for storage.
// New keys are inserted just before the trailing type_ line.
func (d *Doc) SetProp(key, value string) {
	escaped := Escape(value)
	for i := range d.Props.List {
		if d.Props.List[i].Key == key {
			d.Props.List[i].Value = escaped
			return
		}
	}
	last := len(d.Props.List) - 1 // type_ line
	d.Props.List = append(d.Props.List[:last],
		append([]Prop{{Key: key, Value: escaped}}, d.Props.List[last:]...)...)
}
