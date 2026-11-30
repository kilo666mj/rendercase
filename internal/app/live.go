package app

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"unicode/utf8"

	"github.com/jackc/pgx/v5/pgconn"

	"github.com/kilo666mj/rendercase/internal/securetoken"
	"github.com/kilo666mj/rendercase/internal/store"
)

const (
	maxLiveBlockRunes    = 10000
	maxLiveOpsPerRequest = 50
	maxLiveRequestBytes  = 256 << 10
	maxLiveClientOpID    = 128
	maxLiveDeletedListed = 50
	liveSnapshotAttempts = 5
)

// liveInputError marks client mistakes; its message is safe to return.
type liveInputError struct{ msg string }

func (e liveInputError) Error() string { return e.msg }

var (
	errLiveNotFound    = errors.New("live doc not found")
	errLiveForbidden   = errors.New("only the owner can publish, finish, or reopen this live doc")
	errLiveRateLimited = errors.New("too many requests; slow down")
	errLiveBusy        = errors.New("the live doc kept changing; try again")

	liveBlockIDPattern  = regexp.MustCompile(`^b_[0-9a-z]{16,26}$`)
	liveClientIDPattern = regexp.MustCompile(`^[A-Za-z0-9_.:-]{8,64}$`)
)

type liveAttrs struct {
	Level   *int  `json:"level,omitempty" jsonschema:"heading level 1-3"`
	Indent  *int  `json:"indent,omitempty" jsonschema:"list indent 0-3"`
	Checked *bool `json:"checked,omitempty" jsonschema:"whether a todo is done"`
}

func (a *liveAttrs) raw() json.RawMessage {
	if a == nil {
		return nil
	}
	b, err := json.Marshal(a)
	if err != nil {
		return nil
	}
	return b
}

func liveMultiline(blockType string) bool { return blockType == "code" || blockType == "quote" }

// normalizeLiveBlock validates a block's type, text and attrs together and
// rewrites attrs to their canonical encoding.
func normalizeLiveBlock(b *store.LiveBlock) error {
	var attrs liveAttrs
	if raw := bytes.TrimSpace(b.Attrs); len(raw) > 0 && !bytes.Equal(raw, []byte("null")) {
		dec := json.NewDecoder(bytes.NewReader(raw))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&attrs); err != nil || dec.More() {
			return errors.New("attrs may only contain level, indent, and checked")
		}
	}
	canonical := liveAttrs{}
	switch b.Type {
	case "heading":
		level := 1
		if attrs.Level != nil {
			level = *attrs.Level
		}
		if level < 1 || level > 3 {
			return errors.New("heading level must be 1, 2, or 3")
		}
		canonical.Level, attrs.Level = &level, nil
	case "bullet", "numbered", "todo":
		indent := 0
		if attrs.Indent != nil {
			indent = *attrs.Indent
		}
		if indent < 0 || indent > 3 {
			return errors.New("indent must be between 0 and 3")
		}
		canonical.Indent, attrs.Indent = &indent, nil
		if b.Type == "todo" {
			checked := attrs.Checked != nil && *attrs.Checked
			canonical.Checked, attrs.Checked = &checked, nil
		}
	case "paragraph", "quote", "code", "divider":
	default:
		return errors.New("type must be heading, paragraph, bullet, numbered, todo, quote, code, or divider")
	}
	if attrs != (liveAttrs{}) {
		return fmt.Errorf("attrs do not apply to a %s block", b.Type)
	}
	if !utf8.ValidString(b.Text) {
		return errors.New("text must be valid UTF-8")
	}
	if utf8.RuneCountInString(b.Text) > maxLiveBlockRunes {
		return fmt.Errorf("block text exceeds %d characters", maxLiveBlockRunes)
	}
	for _, r := range b.Text {
		switch {
		case r == '\n':
			if !liveMultiline(b.Type) {
				return errors.New("only code and quote blocks may contain line breaks; use one block per line")
			}
		case r == '\t':
		case r < 0x20 || r == 0x7f:
			return errors.New("text must not contain control characters")
		}
	}
	if b.Type == "divider" && b.Text != "" {
		return errors.New("a divider has no text")
	}
	raw, err := json.Marshal(canonical)
	if err != nil {
		return err
	}
	b.Attrs = raw
	return nil
}

type liveDocView struct {
	ArtifactID    string            `json:"artifact_id"`
	Title         string            `json:"title"`
	State         string            `json:"state"`
	Seq           int64             `json:"seq"`
	LatestVersion int               `json:"latest_version"`
	CanEdit       bool              `json:"can_edit"`
	CanFinish     bool              `json:"can_finish"`
	URL           string            `json:"url"`
	Blocks        []store.LiveBlock `json:"blocks"`
	Deleted       []store.LiveBlock `json:"deleted,omitempty"`
}

type liveChangesView struct {
	ArtifactID    string            `json:"artifact_id"`
	Title         string            `json:"title"`
	State         string            `json:"state"`
	Seq           int64             `json:"seq"`
	LatestVersion int               `json:"latest_version"`
	Reset         bool              `json:"reset"`
	Blocks        []store.LiveBlock `json:"blocks"`
	Deleted       []string          `json:"deleted"`
}

type liveSnapshotView struct {
	ArtifactID string `json:"artifact_id"`
	Version    int    `json:"version"`
	State      string `json:"state"`
	URL        string `json:"url"`
}

func (s *Server) artifactURL(artifactID string) string {
	return strings.TrimRight(s.cfg.PublicURL.String(), "/") + "/a/" + artifactID
}

// agentSubject reports whether an identity's live doc writes are an agent's:
// a service user, or a subject the deployment lists as an agent.
func (s *Server) agentSubject(subject string) bool {
	_, ok := s.cfg.AgentSubjects[subject]
	return ok
}

// liveCanFinish lets the owner publish, finish and reopen. A doc an agent owns
// has no person in charge, so anyone with access may.
func (s *Server) liveCanFinish(a store.Artifact, doc store.LiveDoc) bool {
	return a.Role == "owner" || doc.OwnerIsService || s.agentSubject(doc.OwnerSubject)
}

// liveAccess resolves a live doc the user can see. Everyone who can see the
// artifact can edit its live doc.
func (s *Server) liveAccess(ctx context.Context, user store.User, artifactID string) (store.Artifact, store.LiveDoc, error) {
	a, err := s.db.ArtifactForUser(ctx, artifactID, user.ID)
	if err != nil {
		return store.Artifact{}, store.LiveDoc{}, notFoundAs(err, errLiveNotFound)
	}
	doc, err := s.db.LiveDoc(ctx, a.ID)
	if err != nil {
		return store.Artifact{}, store.LiveDoc{}, notFoundAs(err, errLiveNotFound)
	}
	return a, doc, nil
}

func (s *Server) liveDocView(a store.Artifact, doc store.LiveDoc) liveDocView {
	return liveDocView{ArtifactID: doc.ArtifactID, Title: doc.Title, State: doc.State, Seq: doc.Seq, LatestVersion: doc.LatestVersion,
		CanEdit: doc.State == "live", CanFinish: s.liveCanFinish(a, doc), URL: s.artifactURL(doc.ArtifactID), Blocks: []store.LiveBlock{}}
}

func (s *Server) getLiveDoc(ctx context.Context, user store.User, artifactID string, withDeleted bool) (liveDocView, error) {
	a, doc, err := s.liveAccess(ctx, user, artifactID)
	if err != nil {
		return liveDocView{}, err
	}
	blocks, err := s.db.LiveBlocks(ctx, doc.ArtifactID, withDeleted)
	if err != nil {
		return liveDocView{}, err
	}
	// The doc row is read before the blocks, so the returned seq is never newer
	// than them: a reader resuming from it may see an op twice but never miss one.
	view := s.liveDocView(a, doc)
	for _, b := range blocks {
		if b.DeletedAt == nil {
			view.Blocks = append(view.Blocks, b)
		} else if len(view.Deleted) < maxLiveDeletedListed {
			view.Deleted = append(view.Deleted, b)
		}
	}
	return view, nil
}

type liveNewBlock struct {
	Type  string     `json:"type,omitempty" jsonschema:"heading, paragraph, bullet, numbered, todo, quote, code, or divider; defaults to paragraph"`
	Text  string     `json:"text,omitempty" jsonschema:"plain text; may use **bold**, *italic*, backtick code, and [label](https://url)"`
	Attrs *liveAttrs `json:"attrs,omitempty" jsonschema:"heading takes level 1-3; bullet, numbered and todo take indent 0-3; todo takes checked"`
}

// liveInsertOps turns new blocks into insert ops chained after one another.
// A block whose type holds one line is split at line breaks, so an agent can
// pass several lines of notes as one block.
func liveInsertOps(blocks []liveNewBlock, after *string, clientOpID string) ([]store.LiveOp, error) {
	var ops []store.LiveOp
	for _, nb := range blocks {
		blockType := nb.Type
		if blockType == "" {
			blockType = "paragraph"
		}
		texts := []string{nb.Text}
		if !liveMultiline(blockType) && strings.Contains(nb.Text, "\n") {
			texts = texts[:0]
			for line := range strings.SplitSeq(nb.Text, "\n") {
				if line = strings.TrimRight(line, "\r"); strings.TrimSpace(line) != "" {
					texts = append(texts, line)
				}
			}
		}
		for _, text := range texts {
			id, err := securetoken.ID()
			if err != nil {
				return nil, err
			}
			id = "b_" + id
			op := store.LiveOp{Kind: "insert", ID: id, After: after, Type: &blockType, Text: &text, Attrs: nb.Attrs.raw()}
			if clientOpID != "" {
				op.ClientOpID = fmt.Sprintf("%s#%d", clientOpID, len(ops))
			}
			ops = append(ops, op)
			after = &id
		}
	}
	return ops, nil
}

func (s *Server) createLiveDoc(ctx context.Context, user store.User, title, visibility string, blocks []liveNewBlock, iface string) (liveDocView, error) {
	title, err := normalizeTitle(title)
	if err != nil {
		return liveDocView{}, liveInputError{err.Error()}
	}
	if visibility == "" {
		visibility = "private"
	}
	if visibility != "private" && visibility != "authenticated" {
		return liveDocView{}, liveInputError{store.ErrInvalidVisibility.Error()}
	}
	ops, err := liveInsertOps(blocks, nil, "")
	if err != nil {
		return liveDocView{}, err
	}
	if len(ops) > maxLiveOpsPerRequest {
		return liveDocView{}, liveInputError{fmt.Sprintf("at most %d blocks can be created at once", maxLiveOpsPerRequest)}
	}
	for _, op := range ops {
		b := store.LiveBlock{Type: *op.Type, Text: *op.Text, Attrs: op.Attrs}
		if err := normalizeLiveBlock(&b); err != nil {
			return liveDocView{}, liveInputError{err.Error()}
		}
	}
	id, err := securetoken.ID()
	if err != nil {
		return liveDocView{}, err
	}
	artifactID := "a_" + id
	if err = s.db.CreateLiveDoc(ctx, store.NewLiveDoc{ArtifactID: artifactID, UserID: user.ID, Title: title, Visibility: visibility, ViewerSubject: s.cfg.PublisherViewers[user.Subject]}); err != nil {
		return liveDocView{}, err
	}
	details := map[string]any{"visibility": visibility, "blocks": len(ops)}
	if iface != "" {
		details["interface"] = iface
	}
	s.auditContext(ctx, user.ID, "", artifactID, "live.create", details)
	if len(ops) > 0 {
		if _, _, err = s.db.ApplyLiveOps(ctx, store.LiveApply{ArtifactID: artifactID, ActorID: user.ID, ClientID: "create:" + id, Agent: s.agentSubject(user.Subject), Ops: ops, Normalize: normalizeLiveBlock}); err != nil {
			return liveDocView{}, err
		}
	}
	return s.getLiveDoc(ctx, user, artifactID, false)
}

func validateLiveOps(clientID string, ops []store.LiveOp) error {
	if !liveClientIDPattern.MatchString(clientID) {
		return liveInputError{"client_id must be 8 to 64 letters, digits, or _ . : -"}
	}
	if len(ops) == 0 || len(ops) > maxLiveOpsPerRequest {
		return liveInputError{fmt.Sprintf("a request must hold 1 to %d ops", maxLiveOpsPerRequest)}
	}
	for i := range ops {
		op := &ops[i]
		if len(op.ClientOpID) > maxLiveClientOpID || hasControl(op.ClientOpID) {
			return liveInputError{fmt.Sprintf("client_op_id must be at most %d printable bytes", maxLiveClientOpID)}
		}
		switch op.Kind {
		case "insert", "update", "move", "delete", "restore":
			if !liveBlockIDPattern.MatchString(op.ID) {
				return liveInputError{"block ids are b_ followed by 16 to 26 lowercase letters or digits"}
			}
			if op.After != nil && *op.After != "" && !liveBlockIDPattern.MatchString(*op.After) {
				return liveInputError{"after must be a block id or null"}
			}
			if op.Text != nil && len(*op.Text) > 4*maxLiveBlockRunes {
				return liveInputError{fmt.Sprintf("block text exceeds %d characters", maxLiveBlockRunes)}
			}
			if op.Kind == "update" && op.Type == nil && op.Text == nil && op.Attrs == nil {
				return liveInputError{"update needs text, type, or attrs"}
			}
		case "set_title":
			title, err := normalizeTitle(op.Title)
			if err != nil {
				return liveInputError{err.Error()}
			}
			if hasControl(title) {
				return liveInputError{"title must not contain control characters"}
			}
			op.Title = title
		default:
			return liveInputError{"op must be insert, update, move, delete, restore, or set_title"}
		}
	}
	return nil
}

func (s *Server) applyLiveOps(ctx context.Context, user store.User, artifactID, clientID string, ops []store.LiveOp) ([]store.LiveEvent, int64, error) {
	if err := validateLiveOps(clientID, ops); err != nil {
		return nil, 0, err
	}
	if _, _, err := s.liveAccess(ctx, user, artifactID); err != nil {
		return nil, 0, err
	}
	if !s.live().allow(user.ID + "/" + clientID) {
		return nil, 0, errLiveRateLimited
	}
	events, seq, err := s.db.ApplyLiveOps(ctx, store.LiveApply{ArtifactID: artifactID, ActorID: user.ID, ClientID: clientID, Agent: s.agentSubject(user.Subject), Ops: ops, Normalize: normalizeLiveBlock})
	if err != nil {
		return nil, 0, notFoundAs(err, errLiveNotFound)
	}
	return events, seq, nil
}

func (s *Server) liveChanges(ctx context.Context, user store.User, artifactID string, since int64) (liveChangesView, error) {
	_, doc, err := s.liveAccess(ctx, user, artifactID)
	if err != nil {
		return liveChangesView{}, err
	}
	out := liveChangesView{ArtifactID: doc.ArtifactID, Title: doc.Title, State: doc.State, Seq: doc.Seq, LatestVersion: doc.LatestVersion, Blocks: []store.LiveBlock{}, Deleted: []string{}}
	if since < 0 || since > doc.Seq {
		out.Reset, since = true, 0
	}
	blocks, err := s.db.LiveBlocksSince(ctx, doc.ArtifactID, since)
	if err != nil {
		return liveChangesView{}, err
	}
	for _, b := range blocks {
		switch {
		case b.DeletedAt == nil:
			out.Blocks = append(out.Blocks, b)
		case !out.Reset:
			out.Deleted = append(out.Deleted, b.ID)
		}
	}
	return out, nil
}

func isSerializationFailure(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && (pgErr.Code == "40001" || pgErr.Code == "40P01")
}

// snapshotLiveDoc publishes the doc as an immutable version. With finish it
// also closes the doc, which only succeeds for the exact state it rendered.
func (s *Server) snapshotLiveDoc(ctx context.Context, user store.User, artifactID string, finish bool, iface string) (liveSnapshotView, error) {
	for range liveSnapshotAttempts {
		a, doc, err := s.liveAccess(ctx, user, artifactID)
		if err != nil {
			return liveSnapshotView{}, err
		}
		if !s.liveCanFinish(a, doc) {
			return liveSnapshotView{}, errLiveForbidden
		}
		view := liveSnapshotView{ArtifactID: doc.ArtifactID, Version: doc.LatestVersion, State: doc.State, URL: s.artifactURL(doc.ArtifactID)}
		if doc.State != "live" {
			return view, nil
		}
		details := map[string]any{}
		if iface != "" {
			details["interface"] = iface
		}
		if doc.LatestVersion > 0 && doc.Seq == doc.SnapshotSeq {
			if !finish {
				return view, nil
			}
			switch err = s.db.FinishLiveDoc(ctx, doc.ArtifactID, doc.Seq); {
			case errors.Is(err, store.ErrLiveDocChanged):
				continue
			case err != nil:
				return liveSnapshotView{}, err
			}
			details["version"] = doc.LatestVersion
			s.auditContext(ctx, user.ID, "", doc.ArtifactID, "live.finish", details)
			view.State = "finished"
			return view, nil
		}
		blocks, err := s.db.LiveBlocks(ctx, doc.ArtifactID, false)
		if err != nil {
			return liveSnapshotView{}, err
		}
		after, err := s.db.LiveDoc(ctx, doc.ArtifactID)
		if err != nil {
			return liveSnapshotView{}, notFoundAs(err, errLiveNotFound)
		}
		if after.Seq != doc.Seq || after.Title != doc.Title {
			continue
		}
		branding, err := s.branding(ctx)
		if err != nil {
			return liveSnapshotView{}, err
		}
		bundle, err := renderLiveBundle(doc, blocks, branding)
		if err != nil {
			return liveSnapshotView{}, err
		}
		_, v, err := s.publishStaged(ctx, user, doc.ArtifactID, doc.Title, bundle, &store.CommitInput{LiveSnapshot: true, LiveSnapshotSeq: doc.Seq, LiveFinish: finish})
		if errors.Is(err, store.ErrLiveDocChanged) || isSerializationFailure(err) {
			continue
		}
		if err != nil {
			return liveSnapshotView{}, err
		}
		details["version"], details["blocks"] = v.Version, len(blocks)
		s.auditContext(ctx, user.ID, "", doc.ArtifactID, "live.snapshot", details)
		view.Version = v.Version
		if finish {
			s.auditContext(ctx, user.ID, "", doc.ArtifactID, "live.finish", details)
			view.State = "finished"
		}
		return view, nil
	}
	return liveSnapshotView{}, errLiveBusy
}

func (s *Server) reopenLiveDoc(ctx context.Context, user store.User, artifactID, iface string) (liveDocView, error) {
	a, doc, err := s.liveAccess(ctx, user, artifactID)
	if err != nil {
		return liveDocView{}, err
	}
	if !s.liveCanFinish(a, doc) {
		return liveDocView{}, errLiveForbidden
	}
	if doc.State == "finished" {
		if err = s.db.ReopenLiveDoc(ctx, doc.ArtifactID); err != nil && !errors.Is(err, store.ErrNotFound) {
			return liveDocView{}, err
		}
		details := map[string]any{}
		if iface != "" {
			details["interface"] = iface
		}
		s.auditContext(ctx, user.ID, "", doc.ArtifactID, "live.reopen", details)
	}
	return s.getLiveDoc(ctx, user, artifactID, false)
}

type livePresenceInput struct {
	ClientID string `json:"client_id"`
	BlockID  string `json:"block_id"`
	Focus    bool   `json:"focus"`
	Leave    bool   `json:"leave"`
}

// livePresence records that a browser tab is viewing the doc. With focus it
// also takes or renews the edit lease on a block and reports whether it holds it.
func (s *Server) livePresence(ctx context.Context, user store.User, artifactID string, in livePresenceInput) (bool, error) {
	if !liveClientIDPattern.MatchString(in.ClientID) {
		return false, liveInputError{"client_id must be 8 to 64 letters, digits, or _ . : -"}
	}
	if in.BlockID != "" && !liveBlockIDPattern.MatchString(in.BlockID) {
		return false, liveInputError{"block_id must be a block id"}
	}
	_, doc, err := s.liveAccess(ctx, user, artifactID)
	if err != nil {
		return false, err
	}
	if !s.live().allow(user.ID + "/" + in.ClientID) {
		return false, errLiveRateLimited
	}
	leased := false
	switch {
	case in.Focus && in.BlockID != "" && !in.Leave && doc.State == "live":
		if leased, err = s.db.AcquireLiveLease(ctx, doc.ArtifactID, in.BlockID, user.ID, in.ClientID); err != nil {
			return false, err
		}
	default:
		if err = s.db.ReleaseLiveLeases(ctx, doc.ArtifactID, in.ClientID); err != nil {
			return false, err
		}
	}
	name := user.DisplayName
	if name == "" {
		name = user.Username
	}
	if r := []rune(name); len(r) > 80 {
		name = string(r[:80])
	}
	payload, err := json.Marshal(livePresenceNote{Artifact: doc.ArtifactID, User: user.ID, Name: name, Client: in.ClientID, Block: in.BlockID, Leased: leased, Leave: in.Leave})
	if err != nil {
		return false, err
	}
	return leased, s.db.NotifyLive(ctx, store.LiveChannelPresence, string(payload))
}
