package task

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
)

// getProjectOrg returns the caller's project organization document. The owner
// comes from the signed claims only; the body/query are never consulted.
func (h *Handler) getProjectOrg(w http.ResponseWriter, r *http.Request) {
	ownerID, err := h.Store.ResolveProjectOrgOwner(r.Context(), actorOf(r))
	if err != nil {
		writeTaskError(w, err)
		return
	}
	doc, err := h.Store.GetProjectOrg(r.Context(), ownerID, CallerFromRequest(r))
	if err != nil {
		writeTaskError(w, err)
		return
	}
	w.Header().Set("ETag", doc.ETag)
	writeJSON(w, http.StatusOK, doc)
}

// putProjectOrg full-replaces the caller's document under If-Match. A missing
// precondition is 428, a stale one 409 with the current ETag, and a reference
// to an invisible/missing project is the ACL-hidden 404.
func (h *Handler) putProjectOrg(w http.ResponseWriter, r *http.Request) {
	ownerID, err := h.Store.ResolveProjectOrgOwner(r.Context(), actorOf(r))
	if err != nil {
		writeTaskError(w, err)
		return
	}
	ifMatch := strings.TrimSpace(r.Header.Get("If-Match"))
	if ifMatch == "" {
		writeTaskError(w, ErrPreconditionRequired)
		return
	}
	var body ProjectOrgUpdate
	if err := decodeProjectOrgBody(r, &body); err != nil {
		writeTaskError(w, err)
		return
	}
	doc, err := h.Store.PutProjectOrg(r.Context(), ownerID, body, ifMatch, CallerFromRequest(r))
	if err != nil {
		var conflict *ProjectOrgConflictError
		if errors.As(err, &conflict) && conflict.CurrentETag != "" {
			w.Header().Set("ETag", conflict.CurrentETag)
		}
		writeTaskError(w, err)
		return
	}
	w.Header().Set("ETag", doc.ETag)
	writeJSON(w, http.StatusOK, doc)
}

// decodeProjectOrgBody enforces the PUT document shape: only the six document
// fields, no version/etag and no unknown nested keys.
func decodeProjectOrgBody(r *http.Request, dst *ProjectOrgUpdate) error {
	if r.ContentLength > DefaultBodyLimit {
		return requestTooLarge(DefaultBodyLimit)
	}
	body, err := io.ReadAll(http.MaxBytesReader(nil, r.Body, DefaultBodyLimit))
	if err != nil {
		var mbe *http.MaxBytesError
		if errors.As(err, &mbe) {
			return requestTooLarge(mbe.Limit)
		}
		return invalidRequest("task: invalid request body")
	}
	if int64(len(body)) > DefaultBodyLimit {
		return requestTooLarge(DefaultBodyLimit)
	}
	if len(bytes.TrimSpace(body)) == 0 {
		return invalidRequest("task: invalid request body")
	}
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		return invalidRequest("task: project org: invalid request body")
	}
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		return invalidRequest("task: project org: invalid request body")
	}
	return nil
}
