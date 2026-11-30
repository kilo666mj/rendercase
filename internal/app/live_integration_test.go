package app

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"html/template"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/kilo666mj/rendercase/internal/store"
)

type liveFixture struct {
	*commentFixture
	agent store.User
}

func newLiveFixture(t *testing.T) *liveFixture {
	t.Helper()
	f := &liveFixture{commentFixture: newCommentFixture(t)}
	var err error
	if f.s.tpl, err = template.ParseFS(webFS, "web/*.html"); err != nil {
		t.Fatal(err)
	}
	if f.agent, err = f.db.UpsertServiceUser(t.Context(), "service:example:notes", "Notes agent"); err != nil {
		t.Fatal(err)
	}
	return f
}

// newDoc creates a live doc owned by owner that every signed-in person can see.
func (f *liveFixture) newDoc(owner store.User, blocks ...liveNewBlock) liveDocView {
	f.t.Helper()
	doc, err := f.s.createLiveDoc(f.t.Context(), owner, "Weekly sync", "authenticated", blocks, "")
	if err != nil {
		f.t.Fatal(err)
	}
	return doc
}

func liveOps(ops ...map[string]any) map[string]any {
	return map[string]any{"client_id": "client-0001", "ops": ops}
}

func TestNormalizeLiveBlock(t *testing.T) {
	ok := []struct{ blockType, text, attrs, want string }{
		{"paragraph", "plain **bold**", ``, `{}`},
		{"heading", "Title", ``, `{"level":1}`},
		{"heading", "Title", `{"level":3}`, `{"level":3}`},
		{"bullet", "item", `{"indent":2}`, `{"indent":2}`},
		{"todo", "do it", `{"checked":true}`, `{"indent":0,"checked":true}`},
		{"code", "a\n\tb", `null`, `{}`},
		{"quote", "line one\nline two", ``, `{}`},
		{"divider", "", ``, `{}`},
	}
	for _, c := range ok {
		b := store.LiveBlock{Type: c.blockType, Text: c.text, Attrs: json.RawMessage(c.attrs)}
		if err := normalizeLiveBlock(&b); err != nil || string(b.Attrs) != c.want {
			t.Errorf("%s %q %s: attrs = %s, err = %v", c.blockType, c.text, c.attrs, b.Attrs, err)
		}
	}
	bad := []struct{ blockType, text, attrs string }{
		{"table", "x", ``},
		{"heading", "x", `{"level":4}`},
		{"bullet", "x", `{"indent":4}`},
		{"paragraph", "x", `{"indent":1}`},
		{"paragraph", "x", `{"color":"red"}`},
		{"paragraph", "two\nlines", ``},
		{"paragraph", "bell\a", ``},
		{"divider", "text", ``},
		{"paragraph", strings.Repeat("x", maxLiveBlockRunes+1), ``},
		{"paragraph", "\xff", ``},
	}
	for _, c := range bad {
		b := store.LiveBlock{Type: c.blockType, Text: c.text, Attrs: json.RawMessage(c.attrs)}
		if err := normalizeLiveBlock(&b); err == nil {
			t.Errorf("%s %q %s was accepted", c.blockType, c.text[:min(len(c.text), 20)], c.attrs)
		}
	}
}

func TestLiveInlineHTML(t *testing.T) {
	cases := map[string]string{
		"plain <b> & text":               "plain &lt;b&gt; &amp; text",
		"a **bold and *italic* text** b": "a <strong>bold and <em>italic</em> text</strong> b",
		"`<script>` stays code":          "<code>&lt;script&gt;</code> stays code",
		"[docs](https://example.com/a)":  `<a href="https://example.com/a" rel="noopener noreferrer">docs</a>`,
		"[x](javascript:alert(1))":       "[x](javascript:alert(1))",
		"2 * 3 * 4":                      "2 * 3 * 4",
		"unclosed **bold":                "unclosed **bold",
		`[q](https://e.example/"onx=1)`:  "[q](https://e.example/&#34;onx=1)",
		"*a*":                            "<em>a</em>",
		"`unclosed":                      "`unclosed",
		"**`code` in bold** and [l](x)":  "<strong><code>code</code> in bold</strong> and [l](x)",
		"[a](http://example.com) [b](z)": `<a href="http://example.com" rel="noopener noreferrer">a</a> [b](z)`,
	}
	for in, want := range cases {
		if got := liveInlineHTML(in); got != want {
			t.Errorf("liveInlineHTML(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestLiveAPIPermissionsIntegration(t *testing.T) {
	f := newLiveFixture(t)
	private, err := f.s.createLiveDoc(t.Context(), f.owner, "Private notes", "", nil, "")
	if err != nil {
		t.Fatal(err)
	}
	base := "/api/v1/live/" + private.ArtifactID
	insert := liveOps(map[string]any{"op": "insert", "id": "b_0000000000000001", "text": "hello"})
	for _, route := range []struct {
		method, path string
		body         any
	}{
		{http.MethodGet, base, nil},
		{http.MethodPost, base + "/ops", insert},
		{http.MethodGet, base + "/changes?since=0", nil},
		{http.MethodGet, base + "/events", nil},
		{http.MethodPost, base + "/presence", map[string]any{"client_id": "client-0001"}},
		{http.MethodPost, base + "/snapshot", map[string]any{"finish": true}},
		{http.MethodPost, base + "/reopen", map[string]any{}},
	} {
		code, out := f.do(&f.stranger, route.method, route.path, route.body)
		expectStatus(t, "stranger "+route.method+" "+route.path, code, http.StatusNotFound, out)
	}
	code, out := f.do(nil, http.MethodGet, base, nil)
	expectStatus(t, "anonymous read", code, http.StatusUnauthorized, out)

	// Everyone who can view can edit; only the owner publishes a person's doc.
	if _, err := f.db.Pool.Exec(t.Context(), `INSERT INTO artifact_grants(artifact_id,user_id,role) VALUES($1,$2,'viewer')`, private.ArtifactID, f.viewer.ID); err != nil {
		t.Fatal(err)
	}
	code, out = f.do(&f.viewer, http.MethodPost, base+"/ops", insert)
	expectStatus(t, "viewer edits", code, http.StatusOK, out)
	event := out["events"].([]any)[0].(map[string]any)
	if out["seq"].(float64) != 1 || event["origin"] != "human" || event["block"].(map[string]any)["protected"] != true {
		t.Fatalf("op result = %v", out)
	}
	code, out = f.do(&f.viewer, http.MethodGet, base, nil)
	expectStatus(t, "viewer reads", code, http.StatusOK, out)
	if out["can_edit"] != true || out["can_finish"] != false || len(out["blocks"].([]any)) != 1 {
		t.Fatalf("doc for viewer = %v", out)
	}
	code, out = f.do(&f.viewer, http.MethodPost, base+"/snapshot", map[string]any{"finish": false})
	expectStatus(t, "viewer snapshots a person's doc", code, http.StatusForbidden, out)
	code, out = f.do(&f.viewer, http.MethodPost, base+"/reopen", map[string]any{})
	expectStatus(t, "viewer reopens a person's doc", code, http.StatusForbidden, out)

	// Invalid requests.
	for name, body := range map[string]any{
		"bad client id": map[string]any{"client_id": "x", "ops": []any{map[string]any{"op": "insert", "id": "b_0000000000000002"}}},
		"no ops":        map[string]any{"client_id": "client-0001", "ops": []any{}},
		"bad block id":  liveOps(map[string]any{"op": "insert", "id": "nope"}),
		"unknown op":    liveOps(map[string]any{"op": "explode", "id": "b_0000000000000002"}),
		"empty update":  liveOps(map[string]any{"op": "update", "id": "b_0000000000000001"}),
		"empty title":   liveOps(map[string]any{"op": "set_title", "title": "  "}),
	} {
		code, out = f.do(&f.owner, http.MethodPost, base+"/ops", body)
		expectStatus(t, name, code, http.StatusBadRequest, out)
	}
	code, out = f.do(&f.owner, http.MethodPost, base+"/ops", liveOps(map[string]any{"op": "update", "id": "b_0000000000000001", "text": "two\nlines"}))
	expectStatus(t, "line break in a paragraph", code, http.StatusConflict, out)
	if out["code"] != store.LiveCodeInvalid || out["block_id"] != "b_0000000000000001" {
		t.Fatalf("rejection = %v", out)
	}

	// Sharing and hand-publishing are refused for a doc with no snapshot.
	code, out = f.do(&f.owner, http.MethodPost, "/api/v1/artifacts/"+private.ArtifactID+"/shares", map[string]any{})
	expectStatus(t, "share before a snapshot", code, http.StatusConflict, out)
	code, out = f.do(&f.owner, http.MethodPost, "/api/v1/artifacts/uploads", map[string]any{"ArtifactID": private.ArtifactID, "Title": "By hand"})
	expectStatus(t, "upload to a live doc", code, http.StatusConflict, out)
	if _, err := f.s.publishBundleForUser(t.Context(), f.owner, publishInput{Title: "By hand", ArtifactID: private.ArtifactID, BundleBase64: zipBundle(t, map[string]string{"index.html": "<p>x</p>"})}); err == nil {
		t.Fatal("published a bundle over a live doc")
	}

	// A doc owned by a service identity can be finished by anyone with access.
	agentDoc := f.newDoc(f.agent, liveNewBlock{Type: "heading", Text: "Decisions"})
	agentBase := "/api/v1/live/" + agentDoc.ArtifactID
	if agentDoc.Blocks[0].Origin != store.LiveOriginAgent || agentDoc.Blocks[0].Protected {
		t.Fatalf("agent block = %+v", agentDoc.Blocks[0])
	}
	code, out = f.do(&f.viewer, http.MethodGet, agentBase, nil)
	expectStatus(t, "person reads an agent doc", code, http.StatusOK, out)
	if out["can_finish"] != true {
		t.Fatalf("doc = %v", out)
	}
	code, out = f.do(&f.viewer, http.MethodPost, agentBase+"/snapshot", map[string]any{"finish": true})
	expectStatus(t, "person finishes an agent doc", code, http.StatusOK, out)
	if out["version"].(float64) != 1 || out["state"] != "finished" {
		t.Fatalf("snapshot = %v", out)
	}
	code, out = f.do(&f.viewer, http.MethodPost, agentBase+"/ops", insert)
	expectStatus(t, "op on a finished doc", code, http.StatusConflict, out)
	if out["code"] != store.LiveCodeFinished {
		t.Fatalf("rejection = %v", out)
	}
	code, out = f.do(&f.viewer, http.MethodPost, agentBase+"/reopen", map[string]any{})
	expectStatus(t, "person reopens an agent doc", code, http.StatusOK, out)
	if out["state"] != "live" || out["latest_version"].(float64) != 1 {
		t.Fatalf("reopened = %v", out)
	}

	// Audit events record ids and counts, never block text.
	var leaked int
	if err := f.db.Pool.QueryRow(t.Context(), `SELECT count(*) FROM audit_events WHERE action LIKE 'live.%' AND (details::text LIKE '%hello%' OR details::text LIKE '%Decisions%')`).Scan(&leaked); err != nil || leaked != 0 {
		t.Fatalf("audit events leaking text = %d, %v", leaked, err)
	}
	var actions int
	if err := f.db.Pool.QueryRow(t.Context(), `SELECT count(DISTINCT action) FROM audit_events WHERE action IN ('live.create','live.snapshot','live.finish','live.reopen')`).Scan(&actions); err != nil || actions != 4 {
		t.Fatalf("live audit actions = %d, %v", actions, err)
	}
}

func readZip(t *testing.T, s *Server, v store.Version) map[string]string {
	t.Helper()
	out := map[string]string{}
	for _, name := range []string{"index.html", "notes.md", "doc.json"} {
		obj, err := s.blobs.Open(t.Context(), v.ObjectDir, name)
		if err != nil {
			t.Fatalf("open %s: %v", name, err)
		}
		body, err := io.ReadAll(obj.Body)
		_ = obj.Body.Close()
		if err != nil {
			t.Fatal(err)
		}
		out[name] = string(body)
	}
	return out
}

func TestLiveSnapshotIntegration(t *testing.T) {
	f := newLiveFixture(t)
	ctx := t.Context()
	hostile := `<script>alert(1)</script> & "quotes" </style>`
	checked := true
	level := 2
	doc := f.newDoc(f.owner,
		liveNewBlock{Type: "heading", Text: "Decisions " + hostile, Attrs: &liveAttrs{Level: &level}},
		liveNewBlock{Type: "todo", Text: "Ship **it** " + hostile, Attrs: &liveAttrs{Checked: &checked}},
		liveNewBlock{Type: "numbered", Text: "first"},
		liveNewBlock{Type: "numbered", Text: "second"},
		liveNewBlock{Type: "code", Text: "if a < b {\n\treturn ``` }"},
		liveNewBlock{Type: "quote", Text: "said\ntwice"},
		liveNewBlock{Type: "divider"},
		liveNewBlock{Text: "line one\nline two"},
	)
	if len(doc.Blocks) != 9 {
		t.Fatalf("blocks = %d", len(doc.Blocks))
	}
	if _, _, err := f.s.applyLiveOps(ctx, f.owner, doc.ArtifactID, "client-0001", []store.LiveOp{{Kind: "set_title", Title: "Sync " + hostile}}); err != nil {
		t.Fatal(err)
	}
	first, err := f.s.snapshotLiveDoc(ctx, f.owner, doc.ArtifactID, false, "")
	if err != nil || first.Version != 1 || first.State != "live" {
		t.Fatalf("snapshot = %+v, %v", first, err)
	}
	again, err := f.s.snapshotLiveDoc(ctx, f.owner, doc.ArtifactID, false, "")
	if err != nil || again.Version != 1 {
		t.Fatalf("unchanged snapshot = %+v, %v", again, err)
	}
	v, err := f.db.Version(ctx, doc.ArtifactID, 1)
	if err != nil || v.FileCount != 3 || v.Entrypoint != "index.html" || v.CreatedBy != f.owner.ID {
		t.Fatalf("version = %+v, %v", v, err)
	}
	files := readZip(t, f.s, v)
	page := files["index.html"]
	if strings.Contains(strings.ToLower(page), "<script") || strings.Contains(page, `"quotes" </style>`) {
		t.Fatalf("snapshot HTML carries unescaped text:\n%s", page)
	}
	for _, want := range []string{
		`<h2 id="` + doc.Blocks[0].ID + `">Decisions &lt;script&gt;`,
		`<div class="li i0 done" id="` + doc.Blocks[1].ID + `">`,
		`Ship <strong>it</strong>`,
		`<span class="mark">2.</span>`,
		`<pre id="` + doc.Blocks[4].ID + `"><code>if a &lt; b {`,
		`<hr id="` + doc.Blocks[6].ID + `">`,
		`<title>Sync &lt;script&gt;`,
	} {
		if !strings.Contains(page, want) {
			t.Errorf("snapshot HTML lacks %q", want)
		}
	}
	for _, want := range []string{"# Sync <script>", "## Decisions", "- [x] Ship **it**", "1. first", "````\nif a < b {", "> said\n> twice", "---", "line one\n\nline two"} {
		if !strings.Contains(files["notes.md"], want) {
			t.Errorf("notes.md lacks %q:\n%s", want, files["notes.md"])
		}
	}
	var data struct {
		Title  string
		Blocks []struct{ ID, Type, Origin string }
	}
	if err := json.Unmarshal([]byte(files["doc.json"]), &data); err != nil || len(data.Blocks) != 9 || data.Blocks[0].ID != doc.Blocks[0].ID || data.Blocks[0].Origin != "human" {
		t.Fatalf("doc.json = %+v, %v", data, err)
	}

	// The same blocks keep their ids in the next snapshot, and finishing
	// publishes the change before closing the doc.
	if _, _, err := f.s.applyLiveOps(ctx, f.viewer, doc.ArtifactID, "client-0002", []store.LiveOp{{Kind: "delete", ID: doc.Blocks[8].ID}}); err != nil {
		t.Fatal(err)
	}
	done, err := f.s.snapshotLiveDoc(ctx, f.owner, doc.ArtifactID, true, "")
	if err != nil || done.Version != 2 || done.State != "finished" {
		t.Fatalf("finish = %+v, %v", done, err)
	}
	v2, err := f.db.Version(ctx, doc.ArtifactID, 2)
	if err != nil {
		t.Fatal(err)
	}
	if page := readZip(t, f.s, v2)["index.html"]; !strings.Contains(page, `id="`+doc.Blocks[0].ID+`"`) || strings.Contains(page, doc.Blocks[8].ID) {
		t.Fatal("second snapshot lost a stable id or kept a deleted block")
	}
	if all, err := f.db.LiveBlocks(ctx, doc.ArtifactID, true); err != nil || len(all) != 8 {
		t.Fatalf("blocks after finish = %d, %v", len(all), err)
	}
	if repeat, err := f.s.snapshotLiveDoc(ctx, f.owner, doc.ArtifactID, true, ""); err != nil || repeat.Version != 2 || repeat.State != "finished" {
		t.Fatalf("finish again = %+v, %v", repeat, err)
	}
	// Finishing an already-published state closes the doc without a new version.
	if _, err := f.s.reopenLiveDoc(ctx, f.owner, doc.ArtifactID, ""); err != nil {
		t.Fatal(err)
	}
	if closed, err := f.s.snapshotLiveDoc(ctx, f.owner, doc.ArtifactID, true, ""); err != nil || closed.Version != 2 || closed.State != "finished" {
		t.Fatalf("finish unchanged = %+v, %v", closed, err)
	}

	// Once published, the doc is a normal artifact: it can be shared, and the
	// viewer page serves the snapshot.
	code, out := f.do(&f.owner, http.MethodPost, "/api/v1/artifacts/"+doc.ArtifactID+"/shares", map[string]any{})
	expectStatus(t, "share a snapshot", code, http.StatusCreated, out)
	for path, want := range map[string]string{"/a/" + doc.ArtifactID: `id="live-reopen"`} {
		req := httptest.NewRequest(http.MethodGet, "https://rendercase.example"+path, nil)
		req.AddCookie(&http.Cookie{Name: sessionCookieName, Value: f.sessions[f.owner.ID]})
		rec := httptest.NewRecorder()
		f.s.Handler().ServeHTTP(rec, req)
		if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), want) || !strings.Contains(rec.Body.String(), "iframe") {
			t.Fatalf("GET %s = %d, lacks %q", path, rec.Code, want)
		}
	}
}

func TestLiveEditorPageIntegration(t *testing.T) {
	f := newLiveFixture(t)
	doc := f.newDoc(f.owner, liveNewBlock{Text: "secret body text"})
	get := func(user *store.User, path string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, "https://rendercase.example"+path, nil)
		if user != nil {
			req.AddCookie(&http.Cookie{Name: sessionCookieName, Value: f.sessions[user.ID]})
		}
		rec := httptest.NewRecorder()
		f.s.Handler().ServeHTTP(rec, req)
		return rec
	}
	rec := get(&f.viewer, "/a/"+doc.ArtifactID)
	body := rec.Body.String()
	if rec.Code != http.StatusOK || !strings.Contains(body, `data-artifact="`+doc.ArtifactID+`"`) || !strings.Contains(body, "/static/live.js") || strings.Contains(body, "<iframe") {
		t.Fatalf("live editor page = %d\n%s", rec.Code, body)
	}
	if strings.Contains(body, "secret body text") || strings.Contains(body, "<script>") || strings.Contains(body, "style=") {
		t.Fatal("live editor page inlines content, script, or style")
	}
	// With no snapshot yet, the published view falls back to the editor.
	if rec = get(&f.viewer, "/a/"+doc.ArtifactID+"?view=published"); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "/static/live.js") {
		t.Fatalf("published view before a snapshot = %d", rec.Code)
	}
	if _, err := f.s.snapshotLiveDoc(t.Context(), f.owner, doc.ArtifactID, false, ""); err != nil {
		t.Fatal(err)
	}
	if rec = get(&f.viewer, "/a/"+doc.ArtifactID+"?view=published"); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "<iframe") {
		t.Fatalf("published view = %d", rec.Code)
	}
	if rec = get(&f.viewer, "/a/"+doc.ArtifactID); !strings.Contains(rec.Body.String(), "/static/live.js") {
		t.Fatal("a live doc with a snapshot no longer opens in the editor")
	}
	if rec = get(&f.viewer, "/static/live.js"); rec.Code != http.StatusOK || !strings.HasPrefix(rec.Header().Get("Content-Type"), "text/javascript") {
		t.Fatalf("live.js = %d %s", rec.Code, rec.Header().Get("Content-Type"))
	}
	rec = get(&f.viewer, "/")
	if !strings.Contains(rec.Body.String(), "Live</span> · version 1") {
		t.Fatalf("library card lacks the live badge:\n%s", rec.Body.String())
	}
}

type sseEvent struct {
	name, id string
	data     map[string]any
}

// readSSE parses events from a stream until it has n named events.
func readSSE(t *testing.T, r *bufio.Reader, n int) []sseEvent {
	t.Helper()
	var out []sseEvent
	var cur sseEvent
	for len(out) < n {
		line, err := r.ReadString('\n')
		if err != nil {
			t.Fatalf("stream ended after %d events: %v", len(out), err)
		}
		line = strings.TrimRight(line, "\n")
		switch {
		case line == "":
			if cur.name != "" {
				out = append(out, cur)
			}
			cur = sseEvent{}
		case strings.HasPrefix(line, "event: "):
			cur.name = strings.TrimPrefix(line, "event: ")
		case strings.HasPrefix(line, "id: "):
			cur.id = strings.TrimPrefix(line, "id: ")
		case strings.HasPrefix(line, "data: "):
			if err := json.Unmarshal([]byte(strings.TrimPrefix(line, "data: ")), &cur.data); err != nil {
				t.Fatalf("event data %q: %v", line, err)
			}
		}
	}
	return out
}

func TestLiveStreamAcrossReplicasIntegration(t *testing.T) {
	f := newLiveFixture(t)
	ctx, cancel := context.WithCancel(t.Context())
	// A second server on the same database stands in for another replica.
	other := &Server{db: f.db, blobs: f.s.blobs, log: f.s.log, mcp: http.NotFoundHandler(), cfg: f.s.cfg}
	go f.s.RunLive(ctx)
	go other.RunLive(ctx)
	doc := f.newDoc(f.owner, liveNewBlock{Text: "one"}, liveNewBlock{Text: "two"})

	web := httptest.NewServer(other.Handler())
	// Open streams end when ctx does; closing the server first would wait on them.
	defer func() {
		cancel()
		web.CloseClientConnections()
		web.Close()
	}()
	open := func(user store.User, query string, header http.Header) (*http.Response, *bufio.Reader) {
		t.Helper()
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, web.URL+"/api/v1/live/"+doc.ArtifactID+"/events"+query, nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Host = "rendercase.example"
		for k, v := range header {
			req.Header[k] = v
		}
		req.AddCookie(&http.Cookie{Name: sessionCookieName, Value: f.sessions[user.ID]})
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = resp.Body.Close() })
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("stream status %d", resp.StatusCode)
		}
		return resp, bufio.NewReader(resp.Body)
	}

	// Resume from 0 replays the two inserts, then presence.
	resp, stream := open(f.viewer, "?since=0", nil)
	if resp.Header.Get("Content-Type") != "text/event-stream" || resp.Header.Get("Cache-Control") != "no-store" {
		t.Fatalf("stream headers = %v", resp.Header)
	}
	events := readSSE(t, stream, 3)
	if events[0].name != "op" || events[0].id != "1" || events[1].id != "2" || events[2].name != "presence" {
		t.Fatalf("replay = %+v", events)
	}
	if events[0].data["block"].(map[string]any)["text"] != "one" || events[0].data["origin"] != "human" {
		t.Fatalf("first event = %v", events[0].data)
	}

	// Notifications only count once both listeners are attached.
	for deadline := time.Now().Add(10 * time.Second); !f.s.live().listening.Load() || !other.live().listening.Load(); {
		if time.Now().After(deadline) {
			t.Fatal("live listeners never attached")
		}
		time.Sleep(10 * time.Millisecond)
	}
	text := "written on the first replica"
	if _, _, err := f.s.applyLiveOps(ctx, f.owner, doc.ArtifactID, "client-0001", []store.LiveOp{{Kind: "insert", ID: "b_0000000000000042", Text: &text}}); err != nil {
		t.Fatal(err)
	}
	live := readSSE(t, stream, 1)[0]
	if live.name != "op" || live.id != "3" || live.data["block"].(map[string]any)["text"] != text {
		t.Fatalf("live event = %+v", live)
	}

	// Presence and state changes cross replicas too.
	if _, err := f.s.livePresence(ctx, f.owner, doc.ArtifactID, livePresenceInput{ClientID: "client-0001", BlockID: doc.Blocks[0].ID, Focus: true}); err != nil {
		t.Fatal(err)
	}
	for {
		e := readSSE(t, stream, 1)[0]
		if e.name != "presence" {
			continue
		}
		clients := e.data["clients"].([]any)
		if len(clients) == 1 && clients[0].(map[string]any)["block_id"] == doc.Blocks[0].ID && clients[0].(map[string]any)["leased"] == true {
			break
		}
	}
	if _, err := f.s.snapshotLiveDoc(ctx, f.owner, doc.ArtifactID, false, ""); err != nil {
		t.Fatal(err)
	}
	for {
		if e := readSSE(t, stream, 1)[0]; e.name == "state" {
			if e.data["latest_version"].(float64) != 1 || e.data["state"] != "live" {
				t.Fatalf("state = %v", e.data)
			}
			break
		}
	}

	// A position ahead of the doc, or one whose ops were pruned, resets.
	_, ahead := open(f.viewer, "?since=9999", nil)
	if e := readSSE(t, ahead, 1)[0]; e.name != "reset" || e.data["seq"].(float64) < 3 {
		t.Fatalf("ahead = %+v", e)
	}
	if _, err := f.db.Pool.Exec(ctx, `DELETE FROM live_ops WHERE artifact_id=$1 AND seq=1`, doc.ArtifactID); err != nil {
		t.Fatal(err)
	}
	_, pruned := open(f.viewer, "", http.Header{"Last-Event-Id": {"0"}})
	if e := readSSE(t, pruned, 1)[0]; e.name != "reset" {
		t.Fatalf("pruned = %+v", e)
	}

	// The per-user connection cap holds on one replica.
	for range liveMaxUserStreams {
		open(f.editor, "", nil)
	}
	code, out := func() (int, map[string]any) {
		req := httptest.NewRequest(http.MethodGet, "https://rendercase.example/api/v1/live/"+doc.ArtifactID+"/events", nil)
		req.AddCookie(&http.Cookie{Name: sessionCookieName, Value: f.sessions[f.editor.ID]})
		rec := httptest.NewRecorder()
		other.Handler().ServeHTTP(rec, req)
		return rec.Code, nil
	}()
	expectStatus(t, "sixth stream for one user", code, http.StatusTooManyRequests, out)
}

func TestLiveStreamHeartbeatAndRevokedAccessIntegration(t *testing.T) {
	f := newLiveFixture(t)
	heartbeat, recheck := liveHeartbeat, liveAccessRecheck
	liveHeartbeat, liveAccessRecheck = 30*time.Millisecond, 150*time.Millisecond
	defer func() { liveHeartbeat, liveAccessRecheck = heartbeat, recheck }()
	doc, err := f.s.createLiveDoc(t.Context(), f.owner, "Private notes", "", nil, "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.db.Pool.Exec(t.Context(), `INSERT INTO artifact_grants(artifact_id,user_id,role) VALUES($1,$2,'viewer')`, doc.ArtifactID, f.viewer.ID); err != nil {
		t.Fatal(err)
	}
	web := httptest.NewServer(f.s.Handler())
	defer web.Close()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, web.URL+"/api/v1/live/"+doc.ArtifactID+"/events", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Host = "rendercase.example"
	req.AddCookie(&http.Cookie{Name: sessionCookieName, Value: f.sessions[f.viewer.ID]})
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	stream := bufio.NewReader(resp.Body)
	if events := readSSE(t, stream, 3); events[0].name != "presence" || events[1].name != "ping" || events[2].name != "ping" {
		t.Fatalf("events = %+v", events)
	}
	// Losing access ends the stream at the next recheck.
	if _, err := f.db.Pool.Exec(t.Context(), `DELETE FROM artifact_grants WHERE artifact_id=$1 AND user_id=$2`, doc.ArtifactID, f.viewer.ID); err != nil {
		t.Fatal(err)
	}
	// The read ends with an error or EOF either way; only that it ends matters.
	ended := make(chan struct{})
	go func() {
		_, _ = io.Copy(io.Discard, stream)
		close(ended)
	}()
	select {
	case <-ended:
	case <-time.After(5 * time.Second):
		t.Fatal("the stream stayed open after access was revoked")
	}
}

// A gateway that calls without naming a person is an unattended workload: its
// writes are an agent's even though its identity is an ordinary OIDC client.
func TestLiveGatewayClientIsAnAgentIntegration(t *testing.T) {
	f := newLiveFixture(t)
	ctx := t.Context()
	gateway, err := f.db.UpsertUser(ctx, "client-gateway", "", "", "", false)
	if err != nil {
		t.Fatal(err)
	}
	f.s.cfg.AgentSubjects = map[string]struct{}{"client-gateway": {}}
	doc, err := f.s.createLiveDoc(ctx, gateway, "Agent notes", "authenticated", []liveNewBlock{{Text: "heard in the meeting"}}, "")
	if err != nil {
		t.Fatal(err)
	}
	block := doc.Blocks[0]
	if block.Origin != store.LiveOriginAgent || block.Protected || block.CreatedBy.DisplayName != "client-gateway" {
		t.Fatalf("gateway block = %+v", block)
	}
	// The gateway client is not a service user, so it can also write to a doc
	// a person created and shared with every account.
	personDoc := f.newDoc(f.owner, liveNewBlock{Text: "written by a person"})
	text := "added by the agent"
	events, _, err := f.s.applyLiveOps(ctx, gateway, personDoc.ArtifactID, "mcp:gateway", []store.LiveOp{{Kind: "insert", ID: "b_0000000000000077", Text: &text}})
	if err != nil || events[0].Origin != store.LiveOriginAgent || events[0].Block.Protected {
		t.Fatalf("agent insert into a person's doc = %+v, %v", events, err)
	}
	_, _, err = f.s.applyLiveOps(ctx, gateway, personDoc.ArtifactID, "mcp:gateway", []store.LiveOp{{Kind: "update", ID: personDoc.Blocks[0].ID, Text: &text}})
	var rejected *store.LiveOpError
	if !errors.As(err, &rejected) || rejected.Code != store.LiveCodeProtected {
		t.Fatalf("agent edit of a person's block: %v", err)
	}
	// A person's edit protects the agent's block, and anyone with access may
	// finish a doc an agent owns, but not one a person owns.
	edited := "corrected"
	if _, _, err := f.s.applyLiveOps(ctx, f.viewer, doc.ArtifactID, "client-0001", []store.LiveOp{{Kind: "update", ID: block.ID, Text: &edited}}); err != nil {
		t.Fatal(err)
	}
	if _, _, err = f.s.applyLiveOps(ctx, gateway, doc.ArtifactID, "mcp:gateway", []store.LiveOp{{Kind: "delete", ID: block.ID}}); !errors.As(err, &rejected) || (rejected.Code != store.LiveCodeProtected && rejected.Code != store.LiveCodeBusy) {
		t.Fatalf("agent delete of an edited block: %v", err)
	}
	if out, err := f.s.snapshotLiveDoc(ctx, f.viewer, doc.ArtifactID, true, ""); err != nil || out.State != "finished" {
		t.Fatalf("participant finishes an agent's doc = %+v, %v", out, err)
	}
	if _, err := f.s.snapshotLiveDoc(ctx, gateway, personDoc.ArtifactID, true, ""); !errors.Is(err, errLiveForbidden) {
		t.Fatalf("agent finishes a person's doc: %v", err)
	}
}
