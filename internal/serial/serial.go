// Package serial parses Joplin's serialized item format.
//
// A serialized item is UTF-8 text laid out as up to three blocks separated
// by blank lines: an optional title, an optional body (notes only), and a
// mandatory metadata tail of "key: value" lines whose last line is
// "type_: <n>". The props tail starts after the LAST blank line in the
// content (prop lines never contain blank lines; body text may).
//
// The sync server stores uploaded content verbatim and only needs the props
// tail to route items, so parsing is deliberately tolerant: unknown keys are
// preserved, and only the fields the server indexes are interpreted.
package serial

import (
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"
)

var ErrMalformed = errors.New("malformed serialized item")

// Prop is one metadata line, in file order. Value is the raw (still
// escaped) string as it appears in the file.
type Prop struct {
	Key   string
	Value string
}

// Props is the parsed metadata tail.
type Props struct {
	List []Prop
}

func (p *Props) Get(key string) (string, bool) {
	for _, kv := range p.List {
		if kv.Key == key {
			return kv.Value, true
		}
	}
	return "", false
}

var idRe = regexp.MustCompile(`^[0-9a-fA-F]{32}$`)

// timeFormat is the timestamp encoding used in serialized props:
// ISO 8601 UTC with milliseconds.
const timeFormat = "2006-01-02T15:04:05.000Z"

// ParseTime converts a serialized timestamp to unix milliseconds.
// Empty strings mean "unset" and return 0.
func ParseTime(v string) (int64, error) {
	if v == "" {
		return 0, nil
	}
	t, err := time.Parse(timeFormat, v)
	if err != nil {
		return 0, err
	}
	return t.UnixMilli(), nil
}

// FormatTime renders unix milliseconds in the serialized timestamp format.
func FormatTime(ms int64) string {
	if ms == 0 {
		return ""
	}
	return time.UnixMilli(ms).UTC().Format(timeFormat)
}

// Escape encodes a prop value for serialization (body text is exempt).
func Escape(v string) string {
	v = strings.ReplaceAll(v, "\\n", "\\\\n")
	v = strings.ReplaceAll(v, "\\r", "\\\\r")
	v = strings.ReplaceAll(v, "\n", "\\n")
	v = strings.ReplaceAll(v, "\r", "\\r")
	return v
}

// Unescape reverses Escape.
func Unescape(v string) string {
	var b strings.Builder
	for i := 0; i < len(v); i++ {
		if v[i] != '\\' || i+1 >= len(v) {
			b.WriteByte(v[i])
			continue
		}
		switch v[i+1] {
		case 'n':
			b.WriteByte('\n')
			i++
		case 'r':
			b.WriteByte('\r')
			i++
		case '\\':
			if i+2 < len(v) && (v[i+2] == 'n' || v[i+2] == 'r') {
				b.WriteByte('\\')
				b.WriteByte(v[i+2])
				i += 2
			} else {
				b.WriteByte(v[i])
			}
		default:
			b.WriteByte(v[i])
		}
	}
	return b.String()
}

// ParseProps extracts the metadata tail from serialized item content.
// It fails if the content has no parsable tail or contains a null byte.
func ParseProps(content []byte) (*Props, error) {
	if strings.ContainsRune(string(content), 0) {
		return nil, fmt.Errorf("%w: contains a null byte", ErrMalformed)
	}
	text := strings.ReplaceAll(string(content), "\r\n", "\n")
	text = strings.TrimRight(text, "\n")
	if text == "" {
		return nil, fmt.Errorf("%w: empty content", ErrMalformed)
	}

	// The props tail follows the last blank line; a props-only item has none.
	tail := text
	if idx := strings.LastIndex(text, "\n\n"); idx >= 0 {
		tail = text[idx+2:]
	}

	props := &Props{}
	for _, line := range strings.Split(tail, "\n") {
		key, value, found := strings.Cut(line, ":")
		if !found || key == "" || strings.ContainsAny(key, " \t") {
			return nil, fmt.Errorf("%w: bad prop line %q", ErrMalformed, line)
		}
		props.List = append(props.List, Prop{Key: key, Value: strings.TrimPrefix(value, " ")})
	}
	if len(props.List) == 0 {
		return nil, fmt.Errorf("%w: no props", ErrMalformed)
	}
	if last := props.List[len(props.List)-1]; last.Key != "type_" {
		return nil, fmt.Errorf("%w: last prop must be type_, got %q", ErrMalformed, last.Key)
	}
	return props, nil
}

// ItemFields are the indexed columns the server extracts from a Joplin item.
type ItemFields struct {
	ID                string
	ParentID          string
	ShareID           string
	Type              int
	EncryptionApplied bool
	UpdatedTime       int64 // unix ms
}

// ExtractFields parses content and validates/extracts the fields the server
// indexes. Content is otherwise stored verbatim.
func ExtractFields(content []byte) (*ItemFields, error) {
	props, err := ParseProps(content)
	if err != nil {
		return nil, err
	}
	f := &ItemFields{}

	id, _ := props.Get("id")
	if !idRe.MatchString(id) {
		return nil, fmt.Errorf("%w: invalid id %q", ErrMalformed, id)
	}
	f.ID = strings.ToLower(id)

	typeStr, ok := props.Get("type_")
	if !ok {
		return nil, fmt.Errorf("%w: missing type_", ErrMalformed)
	}
	f.Type, err = strconv.Atoi(strings.TrimSpace(typeStr))
	if err != nil || f.Type <= 0 {
		return nil, fmt.Errorf("%w: invalid type_ %q", ErrMalformed, typeStr)
	}

	if v, ok := props.Get("parent_id"); ok {
		f.ParentID = v
	}
	if v, ok := props.Get("share_id"); ok {
		f.ShareID = v
	}
	if v, ok := props.Get("encryption_applied"); ok {
		f.EncryptionApplied = v == "1"
	}
	if v, ok := props.Get("updated_time"); ok {
		if f.UpdatedTime, err = ParseTime(v); err != nil {
			return nil, fmt.Errorf("%w: invalid updated_time %q", ErrMalformed, v)
		}
	}
	return f, nil
}
