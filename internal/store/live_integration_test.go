package store_test

import (
	"errors"
	"fmt"
	"sort"
	"sync"
	"testing"
	"time"

	"github.com/kilo666mj/rendercase/internal/store"
	"github.com/kilo666mj/rendercase/internal/testdb"
)

type liveStoreFixture struct {
	t                  *testing.T
	db                 *store.DB
	doc                string
	alice, bob, agent  store.User
	nextBlock, nextDoc int
}

func newLiveStoreFixture(t *testing.T) *liveStoreFixture {
	t.Helper()
	db := testdb.New(t)
	ctx := t.Context()
	f := &liveStoreFixture{t: t, db: db}
	var err error
	if f.alice, err = db.UpsertUser(ctx, "alice-subject", "alice", "alice@example.com", "Alice", false); err != nil {
		t.Fatal(err)
	}
	if f.bob, err = db.UpsertUser(ctx, "bob-subject", "bob", "bob@example.com", "Bob", false); err != nil {
		t.Fatal(err)
	}
	if f.agent, err = db.UpsertServiceUser(ctx, "service:example:notes", "Notes agent"); err != nil {
		t.Fatal(err)
	}
	f.doc = f.newDoc(f.alice)
	return f
}

func (f *liveStoreFixture) newDoc(owner store.User) string {
	f.t.Helper()
	f.nextDoc++
	id := fmt.Sprintf("a_livedoc%d", f.nextDoc)
	if err := f.db.CreateLiveDoc(f.t.Context(), store.NewLiveDoc{ArtifactID: id, UserID: owner.ID, Title: "Notes", Visibility: "private"}); err != nil {
		f.t.Fatal(err)
	}
	return id
}

func (f *liveStoreFixture) blockID() string {
	f.nextBlock++
	return fmt.Sprintf("b_%016d", f.nextBlock)
}

func (f *liveStoreFixture) apply(user store.User, client string, ops ...store.LiveOp) ([]store.LiveEvent, int64, error) {
	return f.db.ApplyLiveOps(f.t.Context(), store.LiveApply{ArtifactID: f.doc, ActorID: user.ID, ClientID: client, Ops: ops})
}

func (f *liveStoreFixture) must(user store.User, client string, ops ...store.LiveOp) []store.LiveEvent {
	f.t.Helper()
	events, _, err := f.apply(user, client, ops...)
	if err != nil {
		f.t.Fatal(err)
	}
	return events
}

func (f *liveStoreFixture) insert(user store.User, client, text string, after *string) string {
	f.t.Helper()
	id := f.blockID()
	f.must(user, client, store.LiveOp{Kind: "insert", ID: id, After: after, Text: &text})
	return id
}

func (f *liveStoreFixture) texts() []string {
	f.t.Helper()
	blocks, err := f.db.LiveBlocks(f.t.Context(), f.doc, false)
	if err != nil {
		f.t.Fatal(err)
	}
	out := make([]string, 0, len(blocks))
	for _, b := range blocks {
		out = append(out, b.Text)
	}
	return out
}

func wantLiveCode(t *testing.T, what string, err error, code string) {
	t.Helper()
	var rejected *store.LiveOpError
	if !errors.As(err, &rejected) || rejected.Code != code {
		t.Fatalf("%s: err = %v, want code %s", what, err, code)
	}
}

func strPtr(v string) *string { return &v }

func TestLiveOpsOrderAndPositionsIntegration(t *testing.T) {
	f := newLiveStoreFixture(t)
	a := f.insert(f.alice, "client-a", "a", nil)
	c := f.insert(f.alice, "client-a", "c", &a)
	b := f.insert(f.alice, "client-a", "b", &a)
	f.insert(f.alice, "client-a", "first", nil)
	f.insert(f.alice, "client-a", "d", &c)
	if got := fmt.Sprint(f.texts()); got != "[first a b c d]" {
		t.Fatalf("order = %s", got)
	}
	f.must(f.alice, "client-a", store.LiveOp{Kind: "move", ID: a, After: &c})
	f.must(f.alice, "client-a", store.LiveOp{Kind: "move", ID: b, After: nil})
	if got := fmt.Sprint(f.texts()); got != "[b first c a d]" {
		t.Fatalf("order after moves = %s", got)
	}
	if _, _, err := f.apply(f.alice, "client-a", store.LiveOp{Kind: "move", ID: a, After: &a}); err == nil {
		t.Fatal("moved a block after itself")
	}

	// Concurrent writers each get distinct, gapless sequence numbers.
	var wg sync.WaitGroup
	errs := make(chan error, 8)
	for w := range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range 10 {
				id, text := fmt.Sprintf("b_w%02dn%02dxxxxxxxxxx", w, i), fmt.Sprintf("w%d-%d", w, i)
				if _, _, err := f.db.ApplyLiveOps(t.Context(), store.LiveApply{ArtifactID: f.doc, ActorID: f.bob.ID, ClientID: fmt.Sprintf("writer-%d", w), Ops: []store.LiveOp{{Kind: "insert", ID: id, After: &c, Text: &text}}}); err != nil {
					errs <- err
					return
				}
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}
	doc, err := f.db.LiveDoc(t.Context(), f.doc)
	if err != nil || doc.Seq != 87 {
		t.Fatalf("doc = %+v, %v", doc, err)
	}
	events, err := f.db.LiveEventsSince(t.Context(), f.doc, 0, 1000)
	if err != nil || len(events) != 87 {
		t.Fatalf("events = %d, %v", len(events), err)
	}
	for i, e := range events {
		if e.Seq != int64(i+1) {
			t.Fatalf("event %d has seq %d", i, e.Seq)
		}
	}
	blocks, err := f.db.LiveBlocks(t.Context(), f.doc, false)
	if err != nil || len(blocks) != 85 {
		t.Fatalf("blocks = %d, %v", len(blocks), err)
	}
	if !sort.SliceIsSorted(blocks, func(i, j int) bool { return blocks[i].Pos < blocks[j].Pos }) {
		t.Fatal("blocks are not ordered by position")
	}
	seen := map[string]bool{}
	for _, b := range blocks {
		if seen[b.Pos] {
			t.Fatalf("duplicate position %q", b.Pos)
		}
		seen[b.Pos] = true
	}
	limited, err := f.db.LiveEventsSince(t.Context(), f.doc, 80, 3)
	if err != nil || len(limited) != 3 || limited[0].Seq != 81 {
		t.Fatalf("limited events = %+v, %v", limited, err)
	}
}

func TestLiveProtectionAndLeasesIntegration(t *testing.T) {
	f := newLiveStoreFixture(t)
	if _, err := f.db.Pool.Exec(t.Context(), `INSERT INTO artifact_grants(artifact_id,user_id,role) VALUES($1,$2,'viewer')`, f.doc, f.agent.ID); err != nil {
		t.Fatal(err)
	}
	mine := f.insert(f.agent, "mcp:agent", "agent note", nil)
	events := f.must(f.agent, "mcp:agent", store.LiveOp{Kind: "update", ID: mine, Text: strPtr("agent note, revised")})
	if b := events[0].Block; b.Origin != store.LiveOriginAgent || b.Protected || b.Rev != 2 || events[0].Origin != store.LiveOriginAgent {
		t.Fatalf("agent block = %+v", b)
	}
	human := f.insert(f.alice, "client-a", "human note", &mine)
	_, _, err := f.apply(f.agent, "mcp:agent", store.LiveOp{Kind: "update", ID: human, Text: strPtr("overwritten")})
	wantLiveCode(t, "agent updates human block", err, store.LiveCodeProtected)

	// A person's edit protects an agent block for good.
	events = f.must(f.alice, "client-a", store.LiveOp{Kind: "update", ID: mine, Text: strPtr("corrected by Alice")})
	if b := events[0].Block; !b.Protected || b.Origin != store.LiveOriginAgent || b.UpdatedBy.DisplayName != "Alice" || b.Lease != nil {
		t.Fatalf("edited block = %+v", b)
	}
	if _, err := f.db.Pool.Exec(t.Context(), `UPDATE live_blocks SET lease_until=now()-interval '1 second' WHERE artifact_id=$1`, f.doc); err != nil {
		t.Fatal(err)
	}
	for _, kind := range []string{"update", "move", "delete"} {
		op := store.LiveOp{Kind: kind, ID: mine}
		if kind == "update" {
			op.Text = strPtr("agent again")
		}
		_, _, err = f.apply(f.agent, "mcp:agent", op)
		wantLiveCode(t, "agent "+kind+" on protected block", err, store.LiveCodeProtected)
	}
	next := f.insert(f.agent, "mcp:agent", "agent adds next to it", &mine)
	if got := fmt.Sprint(f.texts()); got != "[corrected by Alice agent adds next to it human note]" {
		t.Fatalf("order = %s", got)
	}

	// A human edit holds the block for one browser tab.
	f.must(f.alice, "client-a", store.LiveOp{Kind: "update", ID: human, Text: strPtr("Alice is typing")})
	_, _, err = f.apply(f.bob, "client-b", store.LiveOp{Kind: "update", ID: human, Text: strPtr("Bob too")})
	wantLiveCode(t, "second person", err, store.LiveCodeBusy)
	_, _, err = f.apply(f.alice, "client-a2", store.LiveOp{Kind: "delete", ID: human})
	wantLiveCode(t, "same person, other tab", err, store.LiveCodeBusy)
	f.must(f.alice, "client-a", store.LiveOp{Kind: "update", ID: human, Text: strPtr("Alice keeps typing")})
	if _, err := f.db.Pool.Exec(t.Context(), `UPDATE live_blocks SET lease_until=now()-interval '1 second' WHERE artifact_id=$1 AND id=$2`, f.doc, human); err != nil {
		t.Fatal(err)
	}
	f.must(f.bob, "client-b", store.LiveOp{Kind: "update", ID: human, Text: strPtr("Bob after the lease expired")})

	// Focus leases: one holder at a time, and focusing elsewhere releases.
	if ok, err := f.db.AcquireLiveLease(t.Context(), f.doc, next, f.alice.ID, "client-a"); err != nil || !ok {
		t.Fatalf("acquire = %v, %v", ok, err)
	}
	if ok, err := f.db.AcquireLiveLease(t.Context(), f.doc, next, f.bob.ID, "client-b"); err != nil || ok {
		t.Fatalf("second acquire = %v, %v", ok, err)
	}
	_, _, err = f.apply(f.agent, "mcp:agent", store.LiveOp{Kind: "update", ID: next, Text: strPtr("agent while leased")})
	wantLiveCode(t, "agent on leased block", err, store.LiveCodeBusy)
	if ok, err := f.db.AcquireLiveLease(t.Context(), f.doc, mine, f.alice.ID, "client-a"); err != nil || !ok {
		t.Fatalf("acquire other block = %v, %v", ok, err)
	}
	if ok, err := f.db.AcquireLiveLease(t.Context(), f.doc, next, f.bob.ID, "client-b"); err != nil || !ok {
		t.Fatalf("acquire released block = %v, %v", ok, err)
	}
	if err := f.db.ReleaseLiveLeases(t.Context(), f.doc, "client-b"); err != nil {
		t.Fatal(err)
	}
	f.must(f.agent, "mcp:agent", store.LiveOp{Kind: "update", ID: next, Text: strPtr("agent after release")})

	// Titles: an agent may rename until a person has.
	f.must(f.agent, "mcp:agent", store.LiveOp{Kind: "set_title", Title: "Agent title"})
	f.must(f.alice, "client-a", store.LiveOp{Kind: "set_title", Title: "Alice title"})
	_, _, err = f.apply(f.agent, "mcp:agent", store.LiveOp{Kind: "set_title", Title: "Agent again"})
	wantLiveCode(t, "agent retitles", err, store.LiveCodeTitleProtected)
	if doc, err := f.db.LiveDoc(t.Context(), f.doc); err != nil || doc.Title != "Alice title" {
		t.Fatalf("doc = %+v, %v", doc, err)
	}
}

func TestLiveAtomicityDedupeAndRestoreIntegration(t *testing.T) {
	f := newLiveStoreFixture(t)
	first := f.insert(f.alice, "client-a", "kept", nil)
	rolled := f.blockID()
	_, _, err := f.apply(f.alice, "client-a",
		store.LiveOp{Kind: "insert", ID: rolled, Text: strPtr("rolled back")},
		store.LiveOp{Kind: "update", ID: "b_missing0000000000", Text: strPtr("nope")})
	wantLiveCode(t, "request with a bad op", err, store.LiveCodeNotFound)
	if got := fmt.Sprint(f.texts()); got != "[kept]" {
		t.Fatalf("blocks after rollback = %s", got)
	}
	if doc, _ := f.db.LiveDoc(t.Context(), f.doc); doc.Seq != 1 {
		t.Fatalf("seq after rollback = %d", doc.Seq)
	}
	_, _, err = f.apply(f.alice, "client-a", store.LiveOp{Kind: "insert", ID: first, Text: strPtr("duplicate id")})
	wantLiveCode(t, "duplicate id", err, store.LiveCodeInvalid)

	op := store.LiveOp{Kind: "insert", ID: f.blockID(), Text: strPtr("once"), ClientOpID: "retry-1"}
	firstTry := f.must(f.alice, "client-a", op)
	retry := f.must(f.alice, "client-a", op)
	if firstTry[0].Seq != retry[0].Seq || retry[0].Block.ID != op.ID {
		t.Fatalf("retry = %+v, first = %+v", retry[0], firstTry[0])
	}
	if got := fmt.Sprint(f.texts()); got != "[once kept]" && got != "[kept once]" {
		t.Fatalf("blocks after retry = %s", got)
	}
	// The same op id from another client is a different op.
	other := op
	other.ID = f.blockID()
	f.must(f.alice, "client-other", other)
	if len(f.texts()) != 3 {
		t.Fatalf("blocks = %v", f.texts())
	}

	f.must(f.alice, "client-a", store.LiveOp{Kind: "delete", ID: first})
	if len(f.texts()) != 2 {
		t.Fatalf("blocks after delete = %v", f.texts())
	}
	_, _, err = f.apply(f.alice, "client-a", store.LiveOp{Kind: "update", ID: first, Text: strPtr("ghost")})
	wantLiveCode(t, "update deleted block", err, store.LiveCodeNotFound)
	doc, _ := f.db.LiveDoc(t.Context(), f.doc)
	changed, err := f.db.LiveBlocksSince(t.Context(), f.doc, doc.Seq-1)
	if err != nil || len(changed) != 1 || changed[0].ID != first || changed[0].DeletedAt == nil {
		t.Fatalf("changes = %+v, %v", changed, err)
	}
	f.must(f.alice, "client-a", store.LiveOp{Kind: "restore", ID: first})
	if len(f.texts()) != 3 {
		t.Fatalf("blocks after restore = %v", f.texts())
	}
	_, _, err = f.apply(f.alice, "client-a", store.LiveOp{Kind: "restore", ID: first})
	wantLiveCode(t, "restore live block", err, store.LiveCodeInvalid)
}

func TestLiveLimitsFinishAndCleanupIntegration(t *testing.T) {
	f := newLiveStoreFixture(t)
	ctx := t.Context()
	if _, err := f.db.Pool.Exec(ctx, `INSERT INTO live_blocks(artifact_id,id,pos,type,origin,created_by,updated_by)
		SELECT $1,'b_bulk'||lpad(n::text,12,'0'),'1'||lpad(n::text,8,'0'),'paragraph','human',$2,$2 FROM generate_series(1,$3::int) n`, f.doc, f.alice.ID, store.MaxLiveBlocks); err != nil {
		t.Fatal(err)
	}
	_, _, err := f.apply(f.alice, "client-a", store.LiveOp{Kind: "insert", ID: f.blockID(), Text: strPtr("one too many")})
	wantLiveCode(t, "insert past the limit", err, store.LiveCodeLimit)

	second := f.newDoc(f.alice)
	f.doc = second
	kept := f.insert(f.alice, "client-a", "kept", nil)
	gone := f.insert(f.alice, "client-a", "deleted", &kept)
	f.must(f.alice, "client-a", store.LiveOp{Kind: "delete", ID: gone})
	doc, err := f.db.LiveDoc(ctx, second)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.db.FinishLiveDoc(ctx, second, doc.Seq-1); !errors.Is(err, store.ErrLiveDocChanged) {
		t.Fatalf("finish at stale seq: %v", err)
	}
	if err := f.db.FinishLiveDoc(ctx, second, doc.Seq); err != nil {
		t.Fatal(err)
	}
	_, _, err = f.apply(f.alice, "client-a", store.LiveOp{Kind: "update", ID: kept, Text: strPtr("late")})
	wantLiveCode(t, "op on finished doc", err, store.LiveCodeFinished)
	if all, err := f.db.LiveBlocks(ctx, second, true); err != nil || len(all) != 1 || all[0].Lease != nil {
		t.Fatalf("blocks after finish = %+v, %v", all, err)
	}
	if ok, err := f.db.AcquireLiveLease(ctx, second, kept, f.alice.ID, "client-a"); err != nil || ok {
		t.Fatalf("lease on finished doc = %v, %v", ok, err)
	}
	if err := f.db.ReopenLiveDoc(ctx, second); err != nil {
		t.Fatal(err)
	}
	f.must(f.alice, "client-a", store.LiveOp{Kind: "update", ID: kept, Text: strPtr("after reopen")})
	if err := f.db.ReopenLiveDoc(ctx, second); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("reopen live doc: %v", err)
	}

	// A hand-published version cannot interleave with a live doc's snapshots.
	if err := f.db.CreateUpload(ctx, store.Upload{ID: "handpublish", ArtifactID: second, CreatedBy: f.alice.ID, Title: "x", Entrypoint: "index.html", TokenHash: []byte("handpublish"), ExpiresAt: time.Now().Add(time.Hour)}); err != nil {
		t.Fatal(err)
	}
	_, _, err = f.db.CommitVersion(ctx, store.CommitInput{UploadID: "handpublish", UserID: f.alice.ID, ArtifactID: second, Title: "x", Entrypoint: "index.html", ObjectDir: "handpublish", Manifest: []byte(`{}`), ManifestSHA256: "x", ByteSize: 1, FileCount: 1})
	if !errors.Is(err, store.ErrLiveDocArtifact) {
		t.Fatalf("hand publish to live doc: %v", err)
	}

	// Old ops are pruned; recent ones stay.
	if _, err := f.db.Pool.Exec(ctx, `UPDATE live_ops SET created_at=now()-interval '25 hours' WHERE artifact_id=$1 AND seq=1`, second); err != nil {
		t.Fatal(err)
	}
	result, locked, err := f.db.CleanupExpired(ctx, time.Now().Add(-time.Hour))
	if err != nil || !locked || result.LiveOps != 1 {
		t.Fatalf("cleanup = %+v, %v, %v", result, locked, err)
	}
	if events, err := f.db.LiveEventsSince(ctx, second, 0, 100); err != nil || len(events) == 0 || events[0].Seq != 2 {
		t.Fatalf("events after prune = %+v, %v", events, err)
	}

	// A soft-deleted artifact hides its live doc and refuses ops.
	if _, err := f.db.Pool.Exec(ctx, `UPDATE artifacts SET deleted_at=now() WHERE id=$1`, second); err != nil {
		t.Fatal(err)
	}
	if _, err := f.db.LiveDoc(ctx, second); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("doc of deleted artifact: %v", err)
	}
	if _, _, err := f.apply(f.alice, "client-a", store.LiveOp{Kind: "update", ID: kept, Text: strPtr("x")}); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("op on deleted artifact: %v", err)
	}
}
