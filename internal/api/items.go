package api

import (
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strconv"
	"strings"

	"curtisanalytical.com/noplin/internal/model"
	"curtisanalytical.com/noplin/internal/service"
)

var rootFormRe = regexp.MustCompile(`^root:/(.*):$`)

// parseItemPath splits the path after /api/items/ into the item name and the
// operation suffix. Two addressing forms are accepted:
//
//	id form:    "<name>", "<name>/content"
//	path form:  "root:/<name>:", "root:/<name>:/content", "root:/:/delta"
//
// The bare word "root" (or "root:/:") means the empty name (the sync root).
func parseItemPath(rest string) (name, op string) {
	for _, suffix := range []string{"/content", "/delta", "/children"} {
		if strings.HasSuffix(rest, suffix) {
			op = suffix[1:]
			rest = strings.TrimSuffix(rest, suffix)
			break
		}
	}
	switch {
	case rest == "root":
		name = ""
	case rootFormRe.MatchString(rest):
		name = rootFormRe.FindStringSubmatch(rest)[1]
	default:
		name = rest
	}
	return name, op
}

func (s *Server) handleItems(w http.ResponseWriter, r *http.Request, user *model.User) {
	rest := strings.TrimPrefix(r.URL.Path, "/api/items/")
	name, op := parseItemPath(rest)

	var err error
	switch {
	case op == "" && r.Method == http.MethodGet:
		err = s.itemStat(w, r, user, name)
	case op == "" && r.Method == http.MethodDelete:
		err = s.itemDelete(w, r, user, name)
	case op == "content" && r.Method == http.MethodGet:
		err = s.itemGetContent(w, r, user, name)
	case op == "content" && r.Method == http.MethodPut:
		err = s.itemPutContent(w, r, user, name)
	case op == "delta" && r.Method == http.MethodGet:
		err = s.itemDelta(w, r, user)
	case op == "children" && r.Method == http.MethodGet:
		err = s.itemChildren(w, r, user, name)
	default:
		err = &Error{HTTPCode: http.StatusMethodNotAllowed, Message: "method not allowed"}
	}
	if err != nil {
		s.writeError(w, r, err)
	}
}

func (s *Server) itemStat(w http.ResponseWriter, r *http.Request, user *model.User, name string) error {
	if name == "" {
		return errNotFound("not found: root has no metadata")
	}
	meta, err := s.st.Read().ItemMetaByName(r.Context(), user.ID, name)
	if err != nil {
		return err
	}
	if meta == nil {
		return errNotFound("Not found: " + name)
	}
	writeJSON(w, http.StatusOK, toItemJSON(meta))
	return nil
}

func (s *Server) itemGetContent(w http.ResponseWriter, r *http.Request, user *model.User, name string) error {
	it, err := s.st.Read().ItemByName(r.Context(), user.ID, name)
	if err != nil {
		return err
	}
	if it == nil {
		return errNotFound("Not found: " + name)
	}
	h := w.Header()
	h.Set("Content-Type", "application/octet-stream")
	h.Set("Content-Length", strconv.FormatInt(it.ContentSize, 10))
	h.Set("Content-Disposition", "attachment")
	h.Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(http.StatusOK)
	w.Write(it.Content)
	return nil
}

// readUploadBody returns the uploaded content. Joplin clients send the raw
// body as application/octet-stream; multipart/form-data with a "file" field
// is also accepted for tooling parity with the official server.
func readUploadBody(r *http.Request) ([]byte, error) {
	ct := r.Header.Get("Content-Type")
	if strings.HasPrefix(ct, "multipart/form-data") {
		f, _, err := r.FormFile("file")
		if err == http.ErrMissingFile {
			return []byte{}, nil
		}
		if err != nil {
			return nil, errBadRequest("invalid multipart body")
		}
		defer f.Close()
		return io.ReadAll(f)
	}
	return io.ReadAll(r.Body)
}

func (s *Server) itemPutContent(w http.ResponseWriter, r *http.Request, user *model.User, name string) error {
	if name == "" {
		return errBadRequest("cannot write to the root")
	}
	content, err := readUploadBody(r)
	if err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			return errTooLarge("request body too large")
		}
		return err
	}
	it, err := s.items.Save(r.Context(), user, name, content, r.URL.Query().Get("share_id"))
	if err != nil {
		return mapServiceErr(err)
	}
	writeJSON(w, http.StatusOK, toItemJSON(it))
	return nil
}

func (s *Server) itemDelete(w http.ResponseWriter, r *http.Request, user *model.User, name string) error {
	if name == "" {
		return &Error{HTTPCode: http.StatusMethodNotAllowed, Message: "deleting the root is not allowed"}
	}
	if err := s.items.Delete(r.Context(), user.ID, name); err != nil {
		return mapServiceErr(err)
	}
	writeJSON(w, http.StatusOK, map[string]any{})
	return nil
}

func (s *Server) itemDelta(w http.ResponseWriter, r *http.Request, user *model.User) error {
	q := r.URL.Query()
	limit, _ := strconv.Atoi(q.Get("limit"))
	page, err := s.delta.Changes(r.Context(), user.ID, q.Get("cursor"), limit)
	if err != nil {
		return mapServiceErr(err)
	}
	writeJSON(w, http.StatusOK, page)
	return nil
}

// childrenPage is the offset-pagination envelope for children listings. The
// cursor is opaque to clients.
type childrenPage struct {
	Items   []itemJSON `json:"items"`
	Cursor  string     `json:"cursor,omitempty"`
	HasMore bool       `json:"has_more"`
}

func encodeChildCursor(offset, limit int) string {
	return base64.StdEncoding.EncodeToString([]byte(fmt.Sprintf("%d:%d", offset, limit)))
}

func decodeChildCursor(cursor string) (offset, limit int, err error) {
	raw, err := base64.StdEncoding.DecodeString(cursor)
	if err != nil {
		return 0, 0, err
	}
	if _, err := fmt.Sscanf(string(raw), "%d:%d", &offset, &limit); err != nil {
		return 0, 0, err
	}
	return offset, limit, nil
}

func (s *Server) itemChildren(w http.ResponseWriter, r *http.Request, user *model.User, name string) error {
	const maxPage = 100
	limit := maxPage
	offset := 0
	if c := r.URL.Query().Get("cursor"); c != "" {
		var err error
		if offset, limit, err = decodeChildCursor(c); err != nil || limit <= 0 || offset < 0 {
			return errBadRequest("invalid cursor")
		}
	}
	if limit > maxPage {
		limit = maxPage
	}

	// A trailing "/*" wildcard (e.g. "temp/*") lists everything under the
	// prefix; a bare name lists items whose names start with it.
	prefix := strings.TrimSuffix(name, "*")
	metas, err := s.st.Read().ItemMetasByPrefix(r.Context(), user.ID, prefix, limit, offset)
	if err != nil {
		return err
	}
	page := childrenPage{Items: []itemJSON{}, HasMore: len(metas) >= limit}
	for i := range metas {
		page.Items = append(page.Items, toItemJSON(&metas[i]))
	}
	if page.HasMore {
		page.Cursor = encodeChildCursor(offset+len(metas), limit)
	}
	writeJSON(w, http.StatusOK, page)
	return nil
}

// mapServiceErr converts service-layer errors to wire errors with the exact
// status codes and code strings Joplin clients match on.
func mapServiceErr(err error) error {
	switch {
	case err == nil:
		return nil
	case errors.Is(err, service.ErrReadOnlyItem):
		return &Error{HTTPCode: http.StatusForbidden, Code: CodeIsReadOnly, Message: "You do not have permission to modify this item."}
	case errors.Is(err, service.ErrNotFound):
		return errNotFound(err.Error())
	case errors.Is(err, service.ErrForbidden):
		return errForbidden(err.Error())
	case errors.Is(err, service.ErrDuplicate):
		return errConflict("", err.Error())
	case errors.Is(err, service.ErrShareNotAllowed):
		return errUnprocessable(err.Error())
	case errors.Is(err, service.ErrMalformed):
		return errUnprocessable(err.Error())
	case errors.Is(err, service.ErrTooLarge):
		return errTooLarge(err.Error())
	case errors.Is(err, service.ErrQuotaExceeded):
		return errTooLarge(err.Error())
	case errors.Is(err, service.ErrResyncRequired):
		return errResyncRequired()
	case errors.Is(err, service.ErrHasExclusiveLock):
		return errConflict(CodeHasExclusiveLock, "Cannot acquire lock because an exclusive lock is active")
	case errors.Is(err, service.ErrHasSyncLock):
		return errConflict(CodeHasSyncLock, "Cannot acquire exclusive lock because a sync lock is active")
	case errors.Is(err, service.ErrInvalidLock):
		return errUnprocessable(err.Error())
	default:
		return err
	}
}
