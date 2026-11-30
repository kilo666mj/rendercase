package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

const (
	MaxLiveBlocks    = 2000
	MaxLiveBlockRows = 4000
	LiveLeaseTTL     = 8 * time.Second
	LiveOpRetention  = 24 * time.Hour

	LiveChannelOps      = "rendercase_live"
	LiveChannelState    = "rendercase_live_state"
	LiveChannelPresence = "rendercase_live_presence"

	LiveOriginHuman = "human"
	LiveOriginAgent = "agent"

	LiveCodeBusy           = "block_busy"
	LiveCodeProtected      = "block_protected"
	LiveCodeNotFound       = "block_not_found"
	LiveCodeFinished       = "doc_finished"
	LiveCodeLimit          = "limit_reached"
	LiveCodeInvalid        = "invalid_op"
	LiveCodeTitleProtected = "title_protected"
)

var (
	// ErrLiveDocArtifact rejects hand-published versions of an artifact whose
	// content is a live doc; its versions come only from snapshots.
	ErrLiveDocArtifact = errors.New("this artifact is a live doc; publish it with a snapshot instead")
	// ErrLiveDocChanged reports that a finishing snapshot was rendered from an
	// older state than the doc now has.
	ErrLiveDocChanged = errors.New("live doc changed while the snapshot was rendered")
)

// LiveOpError is an expected rejection of an op. Its message and code are
// safe to return to the caller.
type LiveOpError struct {
	Code, BlockID, Message string
}

func (e *LiveOpError) Error() string { return e.Message }

func liveReject(code, blockID, message string) *LiveOpError {
	return &LiveOpError{Code: code, BlockID: blockID, Message: message}
}

// LiveUser names a person or agent. The live types carry JSON tags because the
// same encoding is stored in live_ops, streamed to browsers, and returned by REST.
type LiveUser struct {
	ID          string `json:"id"`
	DisplayName string `json:"display_name"`
}

type LiveLease struct {
	User     LiveUser  `json:"user"`
	ClientID string    `json:"client_id"`
	Until    time.Time `json:"until"`
}

type LiveBlock struct {
	ID        string          `json:"id"`
	Pos       string          `json:"pos"`
	Type      string          `json:"type"`
	Text      string          `json:"text"`
	Attrs     json.RawMessage `json:"attrs"`
	Origin    string          `json:"origin"`
	Protected bool            `json:"protected"`
	Rev       int             `json:"rev"`
	Seq       int64           `json:"seq"`
	CreatedBy LiveUser        `json:"created_by"`
	UpdatedBy LiveUser        `json:"updated_by"`
	UpdatedAt time.Time       `json:"updated_at"`
	DeletedAt *time.Time      `json:"deleted_at,omitempty"`
	Lease     *LiveLease      `json:"lease,omitempty"`
}

type LiveDoc struct {
	ArtifactID     string
	Title          string
	State          string
	Seq            int64
	SnapshotSeq    int64
	LatestVersion  int
	OwnerID        string
	OwnerSubject   string
	OwnerIsService bool
	CreatedAt      time.Time
	UpdatedAt      time.Time
	FinishedAt     *time.Time
}

// LiveOp is one requested change. Pointer fields distinguish "leave as is"
// from an explicit value on update.
type LiveOp struct {
	Kind       string          `json:"op"`
	ID         string          `json:"id,omitempty"`
	After      *string         `json:"after,omitempty"`
	Type       *string         `json:"type,omitempty"`
	Text       *string         `json:"text,omitempty"`
	Attrs      json.RawMessage `json:"attrs,omitempty"`
	Title      string          `json:"title,omitempty"`
	ClientOpID string          `json:"client_op_id,omitempty"`
}

// LiveEvent is one applied op as stored in live_ops and delivered to readers.
type LiveEvent struct {
	Seq    int64      `json:"seq"`
	Kind   string     `json:"op"`
	Origin string     `json:"origin"`
	Actor  LiveUser   `json:"actor"`
	Block  *LiveBlock `json:"block,omitempty"`
	Title  string     `json:"title,omitempty"`
}

type liveStoredOp struct {
	Kind  string     `json:"op"`
	Block *LiveBlock `json:"block,omitempty"`
	Title string     `json:"title,omitempty"`
}

// LiveApply is one op request. Normalize validates the block a request would
// produce (type, text and attrs together) and rewrites attrs to their
// canonical form; it runs inside the op transaction on the merged block.
type LiveApply struct {
	ArtifactID, ActorID, ClientID string
	// Agent marks the actor as an agent even though it is not a service user.
	Agent     bool
	Ops       []LiveOp
	Normalize func(b *LiveBlock) error
}

type NewLiveDoc struct {
	ArtifactID, UserID, Title, Visibility, ViewerSubject string
}

const liveDisplayName = `COALESCE(NULLIF(%[1]s.display_name,''),NULLIF(%[1]s.username,''),%[1]s.oidc_subject)`

func (d *DB) CreateLiveDoc(ctx context.Context, in NewLiveDoc) (err error) {
	if in.Visibility != "private" && in.Visibility != "authenticated" {
		return ErrInvalidVisibility
	}
	tx, err := d.Pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer rollbackTransaction(ctx, tx, &err)
	if _, err = tx.Exec(ctx, `INSERT INTO artifacts(id,owner_id,title,visibility) VALUES($1,$2,$3,$4)`, in.ArtifactID, in.UserID, in.Title, in.Visibility); err != nil {
		return err
	}
	if in.ViewerSubject != "" {
		viewerID, lookupErr := publisherViewerID(ctx, tx, in.ViewerSubject)
		if lookupErr != nil {
			return lookupErr
		}
		if _, err = tx.Exec(ctx, `INSERT INTO artifact_grants(artifact_id,user_id,role) VALUES($1,$2,'viewer') ON CONFLICT (artifact_id,user_id) DO NOTHING`, in.ArtifactID, viewerID); err != nil {
			return err
		}
	}
	if _, err = tx.Exec(ctx, `INSERT INTO live_docs(artifact_id,created_by) VALUES($1,$2)`, in.ArtifactID, in.UserID); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// LiveDoc returns the live doc of an active artifact, or ErrNotFound.
func (d *DB) LiveDoc(ctx context.Context, artifactID string) (LiveDoc, error) {
	var doc LiveDoc
	err := d.Pool.QueryRow(ctx, `SELECT d.artifact_id,a.title,d.state,d.seq,d.snapshot_seq,a.latest_version,a.owner_id,u.oidc_subject,u.is_service,d.created_at,d.updated_at,d.finished_at
		FROM live_docs d JOIN artifacts a ON a.id=d.artifact_id AND a.deleted_at IS NULL JOIN users u ON u.id=a.owner_id
		WHERE d.artifact_id=$1`, artifactID).
		Scan(&doc.ArtifactID, &doc.Title, &doc.State, &doc.Seq, &doc.SnapshotSeq, &doc.LatestVersion, &doc.OwnerID, &doc.OwnerSubject, &doc.OwnerIsService, &doc.CreatedAt, &doc.UpdatedAt, &doc.FinishedAt)
	return doc, translate(err)
}

// HasLiveDoc reports whether the artifact's content is a live doc.
func (d *DB) HasLiveDoc(ctx context.Context, artifactID string) (bool, error) {
	var ok bool
	err := d.Pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM live_docs WHERE artifact_id=$1)`, artifactID).Scan(&ok)
	return ok, err
}

var liveBlockSelect = `SELECT b.id,b.pos,b.type,b.text,b.attrs,b.origin,b.protected,b.rev,b.seq,
	b.created_by,` + fmt.Sprintf(liveDisplayName, "cu") + `,b.updated_by,` + fmt.Sprintf(liveDisplayName, "uu") + `,b.updated_at,b.deleted_at,
	COALESCE(b.lease_client,''),COALESCE(b.lease_user,''),COALESCE(` + fmt.Sprintf(liveDisplayName, "lu") + `,''),b.lease_until,
	(b.lease_until IS NOT NULL AND b.lease_until>now())
	FROM live_blocks b JOIN users cu ON cu.id=b.created_by JOIN users uu ON uu.id=b.updated_by LEFT JOIN users lu ON lu.id=b.lease_user `

type liveRowScanner interface{ Scan(dest ...any) error }

func scanLiveBlock(row liveRowScanner) (LiveBlock, error) {
	var b LiveBlock
	var leaseClient, leaseUser, leaseName string
	var leaseUntil *time.Time
	var leased bool
	err := row.Scan(&b.ID, &b.Pos, &b.Type, &b.Text, &b.Attrs, &b.Origin, &b.Protected, &b.Rev, &b.Seq,
		&b.CreatedBy.ID, &b.CreatedBy.DisplayName, &b.UpdatedBy.ID, &b.UpdatedBy.DisplayName, &b.UpdatedAt, &b.DeletedAt,
		&leaseClient, &leaseUser, &leaseName, &leaseUntil, &leased)
	if err != nil {
		return LiveBlock{}, err
	}
	if leased && leaseUntil != nil {
		b.Lease = &LiveLease{User: LiveUser{ID: leaseUser, DisplayName: leaseName}, ClientID: leaseClient, Until: *leaseUntil}
	}
	return b, nil
}

type liveQuerier interface {
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

func queryLiveBlocks(ctx context.Context, q liveQuerier, where string, args ...any) ([]LiveBlock, error) {
	rows, err := q.Query(ctx, liveBlockSelect+where, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []LiveBlock{}
	for rows.Next() {
		b, err := scanLiveBlock(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, b)
	}
	return out, rows.Err()
}

// LiveBlocks returns the doc's blocks in order. Deleted blocks are included
// only when includeDeleted is set.
func (d *DB) LiveBlocks(ctx context.Context, artifactID string, includeDeleted bool) ([]LiveBlock, error) {
	where := `WHERE b.artifact_id=$1 AND b.deleted_at IS NULL ORDER BY b.pos`
	if includeDeleted {
		where = `WHERE b.artifact_id=$1 ORDER BY b.pos`
	}
	return queryLiveBlocks(ctx, d.Pool, where, artifactID)
}

// LiveBlocksSince returns every block, deleted ones included, that an op after
// since touched.
func (d *DB) LiveBlocksSince(ctx context.Context, artifactID string, since int64) ([]LiveBlock, error) {
	return queryLiveBlocks(ctx, d.Pool, `WHERE b.artifact_id=$1 AND b.seq>$2 ORDER BY b.pos`, artifactID, since)
}

// LiveEventsSince returns up to limit applied ops after since, oldest first.
func (d *DB) LiveEventsSince(ctx context.Context, artifactID string, since int64, limit int) ([]LiveEvent, error) {
	rows, err := d.Pool.Query(ctx, `SELECT o.seq,o.origin,o.actor_id,`+fmt.Sprintf(liveDisplayName, "u")+`,o.op
		FROM live_ops o JOIN users u ON u.id=o.actor_id WHERE o.artifact_id=$1 AND o.seq>$2 ORDER BY o.seq LIMIT $3`, artifactID, since, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []LiveEvent
	for rows.Next() {
		var e LiveEvent
		var raw []byte
		if err := rows.Scan(&e.Seq, &e.Origin, &e.Actor.ID, &e.Actor.DisplayName, &raw); err != nil {
			return nil, err
		}
		var stored liveStoredOp
		if err := json.Unmarshal(raw, &stored); err != nil {
			return nil, err
		}
		e.Kind, e.Block, e.Title = stored.Kind, stored.Block, stored.Title
		out = append(out, e)
	}
	return out, rows.Err()
}

// ApplyLiveOps applies a request's ops in order in one transaction. Each
// accepted op takes the doc's next sequence number. Any rejection rolls the
// whole request back and is returned as a *LiveOpError.
func (d *DB) ApplyLiveOps(ctx context.Context, in LiveApply) (_ []LiveEvent, _ int64, err error) {
	tx, err := d.Pool.Begin(ctx)
	if err != nil {
		return nil, 0, err
	}
	defer rollbackTransaction(ctx, tx, &err)
	// Lock order is artifacts then live_docs everywhere, matching CommitVersion.
	var title string
	if err = tx.QueryRow(ctx, `SELECT title FROM artifacts WHERE id=$1 AND deleted_at IS NULL FOR UPDATE`, in.ArtifactID).Scan(&title); err != nil {
		return nil, 0, translate(err)
	}
	var state string
	var seq int64
	var titleHuman bool
	if err = tx.QueryRow(ctx, `SELECT state,seq,title_human FROM live_docs WHERE artifact_id=$1 FOR UPDATE`, in.ArtifactID).Scan(&state, &seq, &titleHuman); err != nil {
		return nil, 0, translate(err)
	}
	if state != "live" {
		return nil, 0, liveReject(LiveCodeFinished, "", "this live doc is finished; reopen it to edit")
	}
	var actor LiveUser
	var service bool
	if err = tx.QueryRow(ctx, `SELECT id,`+fmt.Sprintf(liveDisplayName, "u")+`,is_service FROM users u WHERE id=$1`, in.ActorID).Scan(&actor.ID, &actor.DisplayName, &service); err != nil {
		return nil, 0, translate(err)
	}
	origin := LiveOriginHuman
	if service || in.Agent {
		origin = LiveOriginAgent
	}
	a := &liveApplier{ctx: ctx, tx: tx, in: in, actor: actor, origin: origin, titleHuman: titleHuman}
	startSeq := seq
	var events []LiveEvent
	for _, op := range in.Ops {
		if op.ClientOpID != "" {
			var prevSeq int64
			var raw []byte
			scanErr := tx.QueryRow(ctx, `SELECT seq,op FROM live_ops WHERE artifact_id=$1 AND client_id=$2 AND client_op_id=$3`, in.ArtifactID, in.ClientID, op.ClientOpID).Scan(&prevSeq, &raw)
			if scanErr == nil {
				var stored liveStoredOp
				if err = json.Unmarshal(raw, &stored); err != nil {
					return nil, 0, err
				}
				events = append(events, LiveEvent{Seq: prevSeq, Kind: stored.Kind, Origin: origin, Actor: actor, Block: stored.Block, Title: stored.Title})
				continue
			}
			if !errors.Is(scanErr, pgx.ErrNoRows) {
				return nil, 0, scanErr
			}
		}
		seq++
		stored, applyErr := a.apply(op, seq)
		if applyErr != nil {
			return nil, 0, applyErr
		}
		raw, marshalErr := json.Marshal(stored)
		if marshalErr != nil {
			return nil, 0, marshalErr
		}
		if _, err = tx.Exec(ctx, `INSERT INTO live_ops(artifact_id,seq,client_id,client_op_id,actor_id,origin,op) VALUES($1,$2,$3,$4,$5,$6,$7)`,
			in.ArtifactID, seq, in.ClientID, op.ClientOpID, actor.ID, origin, raw); err != nil {
			return nil, 0, err
		}
		events = append(events, LiveEvent{Seq: seq, Kind: stored.Kind, Origin: origin, Actor: actor, Block: stored.Block, Title: stored.Title})
	}
	if seq != startSeq {
		if _, err = tx.Exec(ctx, `UPDATE live_docs SET seq=$2,title_human=$3,updated_at=now() WHERE artifact_id=$1`, in.ArtifactID, seq, a.titleHuman); err != nil {
			return nil, 0, err
		}
		if _, err = tx.Exec(ctx, `UPDATE artifacts SET updated_at=now() WHERE id=$1`, in.ArtifactID); err != nil {
			return nil, 0, err
		}
		if _, err = tx.Exec(ctx, `SELECT pg_notify($1,$2)`, LiveChannelOps, in.ArtifactID+":"+strconv.FormatInt(seq, 10)); err != nil {
			return nil, 0, err
		}
	}
	if err = tx.Commit(ctx); err != nil {
		return nil, 0, err
	}
	return events, seq, nil
}

type liveApplier struct {
	ctx        context.Context
	tx         pgx.Tx
	in         LiveApply
	actor      LiveUser
	origin     string
	titleHuman bool
}

func (a *liveApplier) human() bool { return a.origin == LiveOriginHuman }

func (a *liveApplier) block(id string) (LiveBlock, error) {
	b, err := scanLiveBlock(a.tx.QueryRow(a.ctx, liveBlockSelect+`WHERE b.artifact_id=$1 AND b.id=$2`, a.in.ArtifactID, id))
	if errors.Is(err, pgx.ErrNoRows) {
		return LiveBlock{}, liveReject(LiveCodeNotFound, id, "block not found")
	}
	return b, err
}

// writable loads a live block and applies the lease and protection rules that
// guard update, move and delete.
func (a *liveApplier) writable(id string) (LiveBlock, error) {
	b, err := a.block(id)
	if err != nil {
		return LiveBlock{}, err
	}
	if b.DeletedAt != nil {
		return LiveBlock{}, liveReject(LiveCodeNotFound, id, "block was deleted")
	}
	if b.Lease != nil && b.Lease.ClientID != a.in.ClientID {
		return LiveBlock{}, liveReject(LiveCodeBusy, id, b.Lease.User.DisplayName+" is editing this block")
	}
	if !a.human() && b.Protected {
		return LiveBlock{}, liveReject(LiveCodeProtected, id, "a person wrote or edited this block; add a new block instead of changing it")
	}
	return b, nil
}

func (a *liveApplier) position(after *string, moving string) (string, error) {
	prev := ""
	if after != nil && *after != "" {
		if *after == moving {
			return "", liveReject(LiveCodeInvalid, moving, "a block cannot be placed after itself")
		}
		err := a.tx.QueryRow(a.ctx, `SELECT pos FROM live_blocks WHERE artifact_id=$1 AND id=$2`, a.in.ArtifactID, *after).Scan(&prev)
		if errors.Is(err, pgx.ErrNoRows) {
			return "", liveReject(LiveCodeNotFound, *after, "the block to insert after was not found")
		}
		if err != nil {
			return "", err
		}
	}
	next := ""
	err := a.tx.QueryRow(a.ctx, `SELECT pos FROM live_blocks WHERE artifact_id=$1 AND pos>$2 AND id<>$3 ORDER BY pos LIMIT 1`, a.in.ArtifactID, prev, moving).Scan(&next)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return "", err
	}
	return livePosBetween(prev, next), nil
}

func (a *liveApplier) checkLimit(newRow bool) error {
	var live, rows int
	if err := a.tx.QueryRow(a.ctx, `SELECT count(*) FILTER (WHERE deleted_at IS NULL),count(*) FROM live_blocks WHERE artifact_id=$1`, a.in.ArtifactID).Scan(&live, &rows); err != nil {
		return err
	}
	if live >= MaxLiveBlocks || (newRow && rows >= MaxLiveBlockRows) {
		return liveReject(LiveCodeLimit, "", "this live doc has reached its block limit")
	}
	return nil
}

func (a *liveApplier) normalize(b *LiveBlock) error {
	if a.in.Normalize != nil {
		if err := a.in.Normalize(b); err != nil {
			return liveReject(LiveCodeInvalid, b.ID, err.Error())
		}
	}
	if len(b.Attrs) == 0 {
		b.Attrs = json.RawMessage(`{}`)
	}
	return nil
}

func (a *liveApplier) reload(id, kind string) (liveStoredOp, error) {
	b, err := a.block(id)
	if err != nil {
		return liveStoredOp{}, err
	}
	// Leases are delivered through presence, and a stored op must not replay one.
	b.Lease = nil
	return liveStoredOp{Kind: kind, Block: &b}, nil
}

func (a *liveApplier) apply(op LiveOp, seq int64) (liveStoredOp, error) {
	ctx, tx, artifactID := a.ctx, a.tx, a.in.ArtifactID
	switch op.Kind {
	case "insert":
		if err := a.checkLimit(true); err != nil {
			return liveStoredOp{}, err
		}
		var exists bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM live_blocks WHERE artifact_id=$1 AND id=$2)`, artifactID, op.ID).Scan(&exists); err != nil {
			return liveStoredOp{}, err
		}
		if exists {
			return liveStoredOp{}, liveReject(LiveCodeInvalid, op.ID, "a block with this id already exists")
		}
		b := LiveBlock{ID: op.ID, Type: "paragraph", Attrs: op.Attrs}
		if op.Type != nil {
			b.Type = *op.Type
		}
		if op.Text != nil {
			b.Text = *op.Text
		}
		if err := a.normalize(&b); err != nil {
			return liveStoredOp{}, err
		}
		pos, err := a.position(op.After, "")
		if err != nil {
			return liveStoredOp{}, err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO live_blocks(artifact_id,id,pos,type,text,attrs,origin,protected,seq,created_by,updated_by) VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$10)`,
			artifactID, b.ID, pos, b.Type, b.Text, b.Attrs, a.origin, a.human(), seq, a.actor.ID); err != nil {
			return liveStoredOp{}, err
		}
		return a.reload(op.ID, "insert")
	case "update":
		b, err := a.writable(op.ID)
		if err != nil {
			return liveStoredOp{}, err
		}
		typeChanged := op.Type != nil && *op.Type != b.Type
		if op.Type != nil {
			b.Type = *op.Type
		}
		if op.Text != nil {
			b.Text = *op.Text
		}
		if op.Attrs != nil {
			b.Attrs = op.Attrs
		} else if typeChanged {
			b.Attrs = nil
		}
		if err := a.normalize(&b); err != nil {
			return liveStoredOp{}, err
		}
		lease := `lease_client=NULL,lease_user=NULL,lease_until=NULL`
		args := []any{artifactID, op.ID, b.Type, b.Text, b.Attrs, seq, a.actor.ID, b.Protected || a.human()}
		if a.human() {
			lease = `lease_client=$9,lease_user=$7,lease_until=now()+$10*interval '1 second'`
			args = append(args, a.in.ClientID, LiveLeaseTTL.Seconds())
		}
		if _, err := tx.Exec(ctx, `UPDATE live_blocks SET type=$3,text=$4,attrs=$5,seq=$6,updated_by=$7,protected=$8,rev=rev+1,updated_at=now(),`+lease+` WHERE artifact_id=$1 AND id=$2`, args...); err != nil {
			return liveStoredOp{}, err
		}
		return a.reload(op.ID, "update")
	case "move":
		b, err := a.writable(op.ID)
		if err != nil {
			return liveStoredOp{}, err
		}
		pos, err := a.position(op.After, op.ID)
		if err != nil {
			return liveStoredOp{}, err
		}
		if _, err := tx.Exec(ctx, `UPDATE live_blocks SET pos=$3,seq=$4,updated_by=$5,protected=$6,rev=rev+1,updated_at=now() WHERE artifact_id=$1 AND id=$2`,
			artifactID, op.ID, pos, seq, a.actor.ID, b.Protected || a.human()); err != nil {
			return liveStoredOp{}, err
		}
		return a.reload(op.ID, "move")
	case "delete":
		if _, err := a.writable(op.ID); err != nil {
			return liveStoredOp{}, err
		}
		if _, err := tx.Exec(ctx, `UPDATE live_blocks SET deleted_at=now(),seq=$3,updated_by=$4,rev=rev+1,updated_at=now(),lease_client=NULL,lease_user=NULL,lease_until=NULL WHERE artifact_id=$1 AND id=$2`,
			artifactID, op.ID, seq, a.actor.ID); err != nil {
			return liveStoredOp{}, err
		}
		return a.reload(op.ID, "delete")
	case "restore":
		b, err := a.block(op.ID)
		if err != nil {
			return liveStoredOp{}, err
		}
		if b.DeletedAt == nil {
			return liveStoredOp{}, liveReject(LiveCodeInvalid, op.ID, "block is not deleted")
		}
		if !a.human() && b.Protected {
			return liveStoredOp{}, liveReject(LiveCodeProtected, op.ID, "a person wrote or edited this block")
		}
		if err := a.checkLimit(false); err != nil {
			return liveStoredOp{}, err
		}
		if _, err := tx.Exec(ctx, `UPDATE live_blocks SET deleted_at=NULL,seq=$3,updated_by=$4,protected=$5,rev=rev+1,updated_at=now() WHERE artifact_id=$1 AND id=$2`,
			artifactID, op.ID, seq, a.actor.ID, b.Protected || a.human()); err != nil {
			return liveStoredOp{}, err
		}
		return a.reload(op.ID, "restore")
	case "set_title":
		if !a.human() && a.titleHuman {
			return liveStoredOp{}, liveReject(LiveCodeTitleProtected, "", "a person set this title")
		}
		if _, err := tx.Exec(ctx, `UPDATE artifacts SET title=$2 WHERE id=$1`, artifactID, op.Title); err != nil {
			return liveStoredOp{}, err
		}
		if a.human() {
			a.titleHuman = true
		}
		return liveStoredOp{Kind: "set_title", Title: op.Title}, nil
	}
	return liveStoredOp{}, liveReject(LiveCodeInvalid, op.ID, "unknown op")
}

// AcquireLiveLease gives clientID the edit lease on a block when nobody else
// holds an unexpired one, and drops the client's leases on other blocks.
func (d *DB) AcquireLiveLease(ctx context.Context, artifactID, blockID, userID, clientID string) (bool, error) {
	if _, err := d.Pool.Exec(ctx, `UPDATE live_blocks SET lease_client=NULL,lease_user=NULL,lease_until=NULL WHERE artifact_id=$1 AND lease_client=$2 AND id<>$3`, artifactID, clientID, blockID); err != nil {
		return false, err
	}
	tag, err := d.Pool.Exec(ctx, `UPDATE live_blocks b SET lease_client=$4,lease_user=$3,lease_until=now()+$5*interval '1 second'
		WHERE b.artifact_id=$1 AND b.id=$2 AND b.deleted_at IS NULL AND (b.lease_until IS NULL OR b.lease_until<=now() OR b.lease_client=$4)
		AND EXISTS (SELECT 1 FROM live_docs d WHERE d.artifact_id=b.artifact_id AND d.state='live')`, artifactID, blockID, userID, clientID, LiveLeaseTTL.Seconds())
	return tag.RowsAffected() == 1, err
}

func (d *DB) ReleaseLiveLeases(ctx context.Context, artifactID, clientID string) error {
	_, err := d.Pool.Exec(ctx, `UPDATE live_blocks SET lease_client=NULL,lease_user=NULL,lease_until=NULL WHERE artifact_id=$1 AND lease_client=$2`, artifactID, clientID)
	return err
}

// ReopenLiveDoc returns a finished doc to the live state.
func (d *DB) ReopenLiveDoc(ctx context.Context, artifactID string) error {
	tag, err := d.Pool.Exec(ctx, `UPDATE live_docs d SET state='live',finished_at=NULL,updated_at=now()
		WHERE d.artifact_id=$1 AND d.state='finished' AND EXISTS (SELECT 1 FROM artifacts a WHERE a.id=d.artifact_id AND a.deleted_at IS NULL)`, artifactID)
	if err != nil {
		return err
	}
	if tag.RowsAffected() != 1 {
		return ErrNotFound
	}
	return d.NotifyLive(ctx, LiveChannelState, artifactID)
}

// NotifyLive publishes a payload to every replica's live listener.
func (d *DB) NotifyLive(ctx context.Context, channel, payload string) error {
	_, err := d.Pool.Exec(ctx, `SELECT pg_notify($1,$2)`, channel, payload)
	return err
}

// UserIsService reports whether the user is a non-person service identity.
func (d *DB) UserIsService(ctx context.Context, userID string) (bool, error) {
	var service bool
	err := d.Pool.QueryRow(ctx, `SELECT is_service FROM users WHERE id=$1`, userID).Scan(&service)
	return service, translate(err)
}

const (
	livePosDigits    = "0123456789ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz"
	livePosHeadWidth = 6
)

// livePosBetween returns an ordering key strictly between prev and next, where
// "" means the start or the end. A key is a fixed-width base-62 counter
// followed by an optional fraction, so appending at the end stays short and
// only inserting between neighbours grows the key.
func livePosBetween(prev, next string) string {
	head, tail := livePosSplit(prev)
	if next == "" {
		return livePosHead(head + 1)
	}
	nextHead, nextTail := livePosSplit(next)
	if nextHead > head {
		return livePosHead(head) + livePosMid(tail, "")
	}
	return livePosHead(head) + livePosMid(tail, nextTail)
}

func livePosSplit(pos string) (int64, string) {
	if len(pos) < livePosHeadWidth {
		return 0, ""
	}
	var head int64
	for _, c := range pos[:livePosHeadWidth] {
		head = head*int64(len(livePosDigits)) + int64(strings.IndexRune(livePosDigits, c))
	}
	return head, pos[livePosHeadWidth:]
}

func livePosHead(n int64) string {
	out := make([]byte, livePosHeadWidth)
	for i := livePosHeadWidth - 1; i >= 0; i-- {
		out[i] = livePosDigits[n%int64(len(livePosDigits))]
		n /= int64(len(livePosDigits))
	}
	return string(out)
}

// livePosMid returns a fraction strictly between a and b, read as base-62
// digits after a point. "" is zero for a and one for b. Neither input ends in
// the zero digit, and neither does the result.
func livePosMid(a, b string) string {
	if b != "" {
		n := 0
		for n < len(b) {
			digit := byte('0')
			if n < len(a) {
				digit = a[n]
			}
			if digit != b[n] {
				break
			}
			n++
		}
		if n > 0 {
			rest := ""
			if n < len(a) {
				rest = a[n:]
			}
			return b[:n] + livePosMid(rest, b[n:])
		}
	}
	digitA := 0
	if a != "" {
		digitA = strings.IndexByte(livePosDigits, a[0])
	}
	digitB := len(livePosDigits)
	if b != "" {
		digitB = strings.IndexByte(livePosDigits, b[0])
	}
	if digitB-digitA > 1 {
		return string(livePosDigits[(digitA+digitB+1)/2])
	}
	if len(b) > 1 {
		return b[:1]
	}
	rest := ""
	if len(a) > 1 {
		rest = a[1:]
	}
	return string(livePosDigits[digitA]) + livePosMid(rest, "")
}

// FinishLiveDoc closes a doc whose current state is already published. It
// returns ErrLiveDocChanged when the doc moved past seq.
func (d *DB) FinishLiveDoc(ctx context.Context, artifactID string, seq int64) (err error) {
	tx, err := d.Pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer rollbackTransaction(ctx, tx, &err)
	var id string
	if err = tx.QueryRow(ctx, `SELECT id FROM artifacts WHERE id=$1 AND deleted_at IS NULL FOR UPDATE`, artifactID).Scan(&id); err != nil {
		return translate(err)
	}
	var current int64
	if err = tx.QueryRow(ctx, `SELECT seq FROM live_docs WHERE artifact_id=$1 AND state='live' FOR UPDATE`, artifactID).Scan(&current); err != nil {
		return translate(err)
	}
	if current != seq {
		return ErrLiveDocChanged
	}
	if _, err = tx.Exec(ctx, `UPDATE live_docs SET state='finished',finished_at=now(),updated_at=now() WHERE artifact_id=$1`, artifactID); err != nil {
		return err
	}
	if _, err = tx.Exec(ctx, `DELETE FROM live_blocks WHERE artifact_id=$1 AND deleted_at IS NOT NULL`, artifactID); err != nil {
		return err
	}
	if _, err = tx.Exec(ctx, `UPDATE live_blocks SET lease_client=NULL,lease_user=NULL,lease_until=NULL WHERE artifact_id=$1`, artifactID); err != nil {
		return err
	}
	if _, err = tx.Exec(ctx, `SELECT pg_notify($1,$2)`, LiveChannelState, artifactID); err != nil {
		return err
	}
	return tx.Commit(ctx)
}
