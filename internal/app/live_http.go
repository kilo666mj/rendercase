package app

import (
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"time"

	"github.com/kilo666mj/rendercase/internal/blob"
	"github.com/kilo666mj/rendercase/internal/store"
)

func (s *Server) writeLiveError(w http.ResponseWriter, r *http.Request, err error) {
	var input liveInputError
	var rejected *store.LiveOpError
	switch {
	case errors.As(err, &input):
		writeError(w, http.StatusBadRequest, input.Error())
	case errors.As(err, &rejected):
		body := map[string]string{"error": rejected.Message, "code": rejected.Code}
		if rejected.BlockID != "" {
			body["block_id"] = rejected.BlockID
		}
		writeJSON(w, http.StatusConflict, body)
	case errors.Is(err, errLiveNotFound):
		writeError(w, http.StatusNotFound, err.Error())
	case errors.Is(err, errLiveForbidden):
		writeError(w, http.StatusForbidden, err.Error())
	case errors.Is(err, errLiveRateLimited), errors.Is(err, errLiveTooManyStreams):
		writeError(w, http.StatusTooManyRequests, err.Error())
	case errors.Is(err, errLiveBusy):
		writeError(w, http.StatusConflict, err.Error())
	case blob.IsSizeLimitError(err):
		writeError(w, http.StatusRequestEntityTooLarge, "this live doc is too large to publish: "+err.Error())
	default:
		s.fail(w, r, err)
	}
}

func (s *Server) createLiveDocHTTP(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Title      string         `json:"title"`
		Visibility string         `json:"visibility"`
		Blocks     []liveNewBlock `json:"blocks"`
	}
	if !decodeJSONLimit(w, r, &in, maxLiveRequestBytes) {
		return
	}
	doc, err := s.createLiveDoc(r.Context(), currentUser(r), in.Title, in.Visibility, in.Blocks, "")
	if err != nil {
		s.writeLiveError(w, r, err)
		return
	}
	writeJSON(w, http.StatusCreated, doc)
}

func (s *Server) getLiveDocHTTP(w http.ResponseWriter, r *http.Request) {
	doc, err := s.getLiveDoc(r.Context(), currentUser(r), r.PathValue("artifact"), true)
	if err != nil {
		s.writeLiveError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, doc)
}

func (s *Server) liveOpsHTTP(w http.ResponseWriter, r *http.Request) {
	var in struct {
		ClientID string         `json:"client_id"`
		Ops      []store.LiveOp `json:"ops"`
	}
	if !decodeJSONLimit(w, r, &in, maxLiveRequestBytes) {
		return
	}
	events, seq, err := s.applyLiveOps(r.Context(), currentUser(r), r.PathValue("artifact"), in.ClientID, in.Ops)
	if err != nil {
		s.writeLiveError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"seq": seq, "events": events})
}

func (s *Server) liveChangesHTTP(w http.ResponseWriter, r *http.Request) {
	since, err := strconv.ParseInt(r.URL.Query().Get("since"), 10, 64)
	if err != nil && r.URL.Query().Get("since") != "" {
		s.writeLiveError(w, r, liveInputError{"since must be a sequence number"})
		return
	}
	changes, err := s.liveChanges(r.Context(), currentUser(r), r.PathValue("artifact"), since)
	if err != nil {
		s.writeLiveError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, changes)
}

func (s *Server) livePresenceHTTP(w http.ResponseWriter, r *http.Request) {
	var in livePresenceInput
	if !decodeJSONLimit(w, r, &in, 4<<10) {
		return
	}
	leased, err := s.livePresence(r.Context(), currentUser(r), r.PathValue("artifact"), in)
	if err != nil {
		s.writeLiveError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"leased": leased})
}

func (s *Server) liveSnapshotHTTP(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Finish bool `json:"finish"`
	}
	if !decodeJSONLimit(w, r, &in, 4<<10) {
		return
	}
	out, err := s.snapshotLiveDoc(r.Context(), currentUser(r), r.PathValue("artifact"), in.Finish, "")
	if err != nil {
		s.writeLiveError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) liveReopenHTTP(w http.ResponseWriter, r *http.Request) {
	doc, err := s.reopenLiveDoc(r.Context(), currentUser(r), r.PathValue("artifact"), "")
	if err != nil {
		s.writeLiveError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, doc)
}

// liveEventsHTTP streams applied ops, state changes and presence as
// Server-Sent Events. It relies on the HTTP server having no write timeout.
func (s *Server) liveEventsHTTP(w http.ResponseWriter, r *http.Request) {
	user := currentUser(r)
	_, doc, err := s.liveAccess(r.Context(), user, r.PathValue("artifact"))
	if err != nil {
		s.writeLiveError(w, r, err)
		return
	}
	since := doc.Seq
	raw := r.Header.Get("Last-Event-ID")
	if raw == "" {
		raw = r.URL.Query().Get("since")
	}
	if raw != "" {
		if since, err = strconv.ParseInt(raw, 10, 64); err != nil {
			s.writeLiveError(w, r, liveInputError{"since must be a sequence number"})
			return
		}
	}
	hub := s.live()
	sub, err := hub.subscribe(r.Context(), doc.ArtifactID, user.ID, since)
	if err != nil {
		s.writeLiveError(w, r, err)
		return
	}
	defer hub.unsubscribe(doc.ArtifactID, sub)
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)
	rc := http.NewResponseController(w)
	if _, err = fmt.Fprint(w, "retry: 2000\n\n"); err != nil || rc.Flush() != nil {
		return
	}
	heartbeat := time.NewTicker(liveHeartbeat)
	defer heartbeat.Stop()
	recheck := time.NewTicker(liveAccessRecheck)
	defer recheck.Stop()
	for {
		select {
		case <-r.Context().Done():
			return
		case m, ok := <-sub.ch:
			if !ok {
				return
			}
			if m.id > 0 {
				_, err = fmt.Fprintf(w, "event: %s\nid: %d\ndata: %s\n\n", m.event, m.id, m.data)
			} else {
				_, err = fmt.Fprintf(w, "event: %s\ndata: %s\n\n", m.event, m.data)
			}
		case <-heartbeat.C:
			// A named event, not a comment: the browser must see it to tell a
			// quiet stream from a dead connection.
			_, err = fmt.Fprint(w, "event: ping\ndata: {}\n\n")
		case <-recheck.C:
			// The stream outlives the request's own authentication, so both the
			// identity and its access to the doc are checked again.
			if current, authErr := s.requestUser(r); authErr != nil || current.ID != user.ID {
				return
			}
			if _, _, accessErr := s.liveAccess(r.Context(), user, doc.ArtifactID); accessErr != nil {
				return
			}
			continue
		}
		if err != nil || rc.Flush() != nil {
			return
		}
	}
}
