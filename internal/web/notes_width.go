package web

import (
	"curtisanalytical.com/noplin/internal/model"
	"curtisanalytical.com/noplin/internal/settings"
)

// Note text width bounds (pixels). The default matches the settings key's
// absent-value behavior; the min/max clamp both the admin default and any
// per-user override to something a browser can sensibly lay out.
const (
	noteWidthMin     = 600
	noteWidthMax     = 3840
	noteWidthDefault = 1200
)

// clampNoteWidth clamps a note width to [noteWidthMin, noteWidthMax]. Zero is
// preserved: it means "no per-user override" in users.max_note_width.
func clampNoteWidth(n int64) int64 {
	if n == 0 {
		return 0
	}
	if n < noteWidthMin {
		return noteWidthMin
	}
	if n > noteWidthMax {
		return noteWidthMax
	}
	return n
}

// effectiveNoteWidth resolves the note text width for a page render: the
// admin-set system default, replaced by the user's stored override when one is
// set AND the admin allows overrides. A nil user (login pages, public pages)
// gets the system default. The result is always a usable positive width.
func (h *Handler) effectiveNoteWidth(user *model.User) int64 {
	w := h.settings.Int(settings.NotesMaxWidthDefault, noteWidthDefault)
	if user != nil && user.MaxNoteWidth > 0 && h.settings.Bool(settings.NotesMaxWidthOverride, true) {
		w = user.MaxNoteWidth
	}
	if w = clampNoteWidth(w); w == 0 {
		return noteWidthDefault
	}
	return w
}
