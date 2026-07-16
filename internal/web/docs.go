package web

import (
	"strconv"

	"curtisanalytical.com/noplin/internal/serial"
)

// Source identifiers stamped on items the web UI creates. Kept distinct from
// the Joplin desktop/mobile values so provenance is visible in synced items.
const (
	sourceName = "noplin"
	sourceApp  = "com.curtisanalytical.noplin"
)

// buildNoteDoc constructs a fresh note document whose props tail replicates
// the key order of testdata/serialized/note_full.md exactly (title and body
// are separate blocks, not props). All timestamps and order use nowMS.
func buildNoteDoc(id, parentID, title, body string, nowMS int64) *serial.Doc {
	ts := serial.FormatTime(nowMS)
	props := []serial.Prop{
		{Key: "id", Value: id},
		{Key: "parent_id", Value: parentID},
		{Key: "created_time", Value: ts},
		{Key: "updated_time", Value: ts},
		{Key: "is_conflict", Value: "0"},
		{Key: "latitude", Value: "0.00000000"},
		{Key: "longitude", Value: "0.00000000"},
		{Key: "altitude", Value: "0.0000"},
		{Key: "author", Value: ""},
		{Key: "source_url", Value: ""},
		{Key: "is_todo", Value: "0"},
		{Key: "todo_due", Value: "0"},
		{Key: "todo_completed", Value: "0"},
		{Key: "source", Value: sourceName},
		{Key: "source_application", Value: sourceApp},
		{Key: "application_data", Value: ""},
		{Key: "order", Value: strconv.FormatInt(nowMS, 10)},
		{Key: "user_created_time", Value: ts},
		{Key: "user_updated_time", Value: ts},
		{Key: "encryption_cipher_text", Value: ""},
		{Key: "encryption_applied", Value: "0"},
		{Key: "markup_language", Value: "1"},
		{Key: "is_shared", Value: "0"},
		{Key: "share_id", Value: ""},
		{Key: "conflict_original_id", Value: ""},
		{Key: "master_key_id", Value: ""},
		{Key: "user_data", Value: ""},
		{Key: "deleted_time", Value: "0"},
		{Key: "is_locked", Value: "0"},
		{Key: "extracted_resource_ids", Value: ""},
		{Key: "type_", Value: "1"},
	}
	return &serial.Doc{
		HasTitle: true,
		Title:    title,
		Body:     body,
		Props:    &serial.Props{List: props},
	}
}

// buildFolderDoc constructs a fresh folder (notebook) document whose props
// tail replicates the key order of testdata/serialized/folder.md exactly.
func buildFolderDoc(id, parentID, title string, nowMS int64) *serial.Doc {
	ts := serial.FormatTime(nowMS)
	props := []serial.Prop{
		{Key: "id", Value: id},
		{Key: "created_time", Value: ts},
		{Key: "updated_time", Value: ts},
		{Key: "user_created_time", Value: ts},
		{Key: "user_updated_time", Value: ts},
		{Key: "encryption_cipher_text", Value: ""},
		{Key: "encryption_applied", Value: "0"},
		{Key: "parent_id", Value: parentID},
		{Key: "is_shared", Value: "0"},
		{Key: "share_id", Value: ""},
		{Key: "master_key_id", Value: ""},
		{Key: "icon", Value: ""},
		{Key: "user_data", Value: ""},
		{Key: "deleted_time", Value: "0"},
		{Key: "type_", Value: "2"},
	}
	return &serial.Doc{
		HasTitle: true,
		Title:    title,
		Props:    &serial.Props{List: props},
	}
}
