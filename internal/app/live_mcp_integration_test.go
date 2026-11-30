package app

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"go.michaelspost.com/mcpkit/mcpkittest"

	"github.com/kilo666mj/rendercase/internal/store"
)

func TestLiveMCPToolsIntegration(t *testing.T) {
	f := newLiveFixture(t)
	ctx := t.Context()
	call := func(session *mcp.ClientSession, name string, args map[string]any) (string, map[string]any) {
		t.Helper()
		result, err := session.CallTool(ctx, &mcp.CallToolParams{Name: name, Arguments: args})
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if result.IsError {
			text := ""
			for _, c := range result.Content {
				if tc, ok := c.(*mcp.TextContent); ok {
					text += tc.Text
				}
			}
			return text, nil
		}
		raw, err := json.Marshal(result.StructuredContent)
		if err != nil {
			t.Fatal(err)
		}
		out := map[string]any{}
		if err := json.Unmarshal(raw, &out); err != nil {
			t.Fatal(err)
		}
		return "", out
	}
	agent := mcpkittest.Connect(t, f.s.newMCPServer(f.agent))
	person := mcpkittest.Connect(t, f.s.newMCPServer(f.viewer))

	tools, err := agent.ListTools(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	listed := map[string]bool{}
	for _, tool := range tools.Tools {
		listed[tool.Name] = true
	}
	for _, name := range []string{"rendercase_live_create", "rendercase_live_get", "rendercase_live_append", "rendercase_live_update", "rendercase_live_delete", "rendercase_live_finish"} {
		if !listed[name] {
			t.Fatalf("tool %s is not listed", name)
		}
	}

	failure, out := call(agent, "rendercase_live_create", map[string]any{"title": "Weekly sync", "visibility": "authenticated",
		"blocks": []any{map[string]any{"type": "heading", "text": "Decisions", "attrs": map[string]any{"level": 2}}, map[string]any{"type": "heading", "text": "Notes", "attrs": map[string]any{"level": 2}}}})
	if failure != "" || out["state"] != "live" || len(out["blocks"].([]any)) != 2 || !strings.HasSuffix(out["url"].(string), "/a/"+out["artifact_id"].(string)) {
		t.Fatalf("create = %q %v", failure, out)
	}
	artifactID := out["artifact_id"].(string)
	decisions := out["blocks"].([]any)[0].(map[string]any)
	if decisions["origin"] != "agent" || decisions["protected"] != false || decisions["attrs"].(map[string]any)["level"].(float64) != 2 {
		t.Fatalf("created block = %v", decisions)
	}

	// Append at the end, splitting lines, and under a heading.
	failure, out = call(agent, "rendercase_live_append", map[string]any{"artifact_id": artifactID, "client_op_id": "append-1",
		"blocks": []any{map[string]any{"type": "bullet", "text": "Budget approved\nHiring paused"}}})
	if failure != "" || len(out["blocks"].([]any)) != 2 {
		t.Fatalf("append = %q %v", failure, out)
	}
	budget := out["blocks"].([]any)[0].(map[string]any)["id"].(string)
	hiring := out["blocks"].([]any)[1].(map[string]any)["id"].(string)
	seqAfterAppend := out["seq"].(float64)
	// A retried call is not applied twice.
	if failure, out = call(agent, "rendercase_live_append", map[string]any{"artifact_id": artifactID, "client_op_id": "append-1",
		"blocks": []any{map[string]any{"type": "bullet", "text": "Budget approved\nHiring paused"}}}); failure != "" || out["seq"].(float64) != seqAfterAppend {
		t.Fatalf("retried append = %q %v", failure, out)
	}
	failure, _ = call(agent, "rendercase_live_append", map[string]any{"artifact_id": artifactID, "client_op_id": "append-2", "after_block_id": decisions["id"],
		"blocks": []any{map[string]any{"type": "todo", "text": "Send the budget"}}})
	if failure != "" {
		t.Fatalf("append after = %q", failure)
	}
	if failure, _ = call(agent, "rendercase_live_append", map[string]any{"artifact_id": artifactID, "blocks": []any{map[string]any{"text": "no op id"}}}); !strings.Contains(failure, "client_op_id") {
		t.Fatalf("append without client_op_id = %q", failure)
	}
	_, out = call(agent, "rendercase_live_get", map[string]any{"artifact_id": artifactID})
	var order []string
	for _, b := range out["blocks"].([]any) {
		order = append(order, b.(map[string]any)["text"].(string))
	}
	if got := strings.Join(order, "|"); got != "Decisions|Send the budget|Notes|Budget approved|Hiring paused" || out["partial"] != false {
		t.Fatalf("order = %s", got)
	}
	seq := out["seq"].(float64)

	// A person, through the same tools, is a human: the edit protects the block.
	if failure, out = call(person, "rendercase_live_update", map[string]any{"artifact_id": artifactID, "block_id": budget, "text": "Budget approved for Q1 only", "client_op_id": "fix-1"}); failure != "" || out["blocks"].([]any)[0].(map[string]any)["protected"] != true {
		t.Fatalf("person update = %q %v", failure, out)
	}
	if _, err := f.db.Pool.Exec(ctx, `UPDATE live_blocks SET lease_until=NULL WHERE artifact_id=$1`, artifactID); err != nil {
		t.Fatal(err)
	}
	failure, out = call(agent, "rendercase_live_get", map[string]any{"artifact_id": artifactID, "since_seq": seq})
	if failure != "" || out["partial"] != true || len(out["blocks"].([]any)) != 1 {
		t.Fatalf("changes = %q %v", failure, out)
	}
	if changed := out["blocks"].([]any)[0].(map[string]any); changed["id"] != budget || changed["protected"] != true || changed["updated_by"] != "Viewer" {
		t.Fatalf("changed block = %v", changed)
	}
	for _, tool := range []string{"rendercase_live_update", "rendercase_live_delete"} {
		args := map[string]any{"artifact_id": artifactID, "block_id": budget, "client_op_id": tool}
		if tool == "rendercase_live_update" {
			args["text"] = "agent overwrite"
		}
		if failure, _ = call(agent, tool, args); !strings.HasPrefix(failure, store.LiveCodeProtected) {
			t.Fatalf("%s on a protected block = %q", tool, failure)
		}
	}
	if failure, _ = call(agent, "rendercase_live_update", map[string]any{"artifact_id": artifactID, "block_id": hiring, "text": "Hiring paused until March", "client_op_id": "revise-1"}); failure != "" {
		t.Fatalf("agent revises its own block = %q", failure)
	}
	if failure, _ = call(agent, "rendercase_live_delete", map[string]any{"artifact_id": artifactID, "block_id": hiring, "client_op_id": "delete-1"}); failure != "" {
		t.Fatalf("agent deletes its own block = %q", failure)
	}
	failure, out = call(agent, "rendercase_live_get", map[string]any{"artifact_id": artifactID, "since_seq": seq})
	if failure != "" || len(out["deleted"].([]any)) != 1 || out["deleted"].([]any)[0] != hiring {
		t.Fatalf("changes after delete = %q %v", failure, out)
	}

	// Finish: a stranger cannot, a participant can because a service owns the doc.
	private, err := f.s.createLiveDoc(ctx, f.owner, "Private", "", nil, "")
	if err != nil {
		t.Fatal(err)
	}
	if failure, _ = call(person, "rendercase_live_finish", map[string]any{"artifact_id": private.ArtifactID}); failure == "" {
		t.Fatal("a person finished a doc they cannot see")
	}
	failure, out = call(person, "rendercase_live_finish", map[string]any{"artifact_id": artifactID, "keep_open": true})
	if failure != "" || out["version"].(float64) != 1 || out["state"] != "live" {
		t.Fatalf("checkpoint = %q %v", failure, out)
	}
	// A partial read reports the published version too.
	if failure, out = call(agent, "rendercase_live_get", map[string]any{"artifact_id": artifactID, "since_seq": seq}); failure != "" || out["partial"] != true || out["latest_version"].(float64) != 1 {
		t.Fatalf("partial read after checkpoint = %q %v", failure, out)
	}
	failure, out = call(agent, "rendercase_live_finish", map[string]any{"artifact_id": artifactID})
	if failure != "" || out["version"].(float64) != 1 || out["state"] != "finished" {
		t.Fatalf("finish = %q %v", failure, out)
	}
	if failure, _ = call(agent, "rendercase_live_append", map[string]any{"artifact_id": artifactID, "client_op_id": "late", "blocks": []any{map[string]any{"text": "late"}}}); !strings.HasPrefix(failure, store.LiveCodeFinished) {
		t.Fatalf("append to a finished doc = %q", failure)
	}

	// The finished doc reads as an ordinary artifact, and listings flag it.
	if failure, out = call(agent, "rendercase_get", map[string]any{"artifact_id": artifactID}); failure != "" || out["artifact"].(map[string]any)["live"] != "finished" {
		t.Fatalf("get = %q %v", failure, out)
	}
	if failure, _ = call(person, "rendercase_get", map[string]any{"artifact_id": private.ArtifactID}); failure == "" {
		t.Fatal("rendercase_get returned a version for a doc with no snapshot")
	}
	owner := mcpkittest.Connect(t, f.s.newMCPServer(f.owner))
	if failure, _ = call(owner, "rendercase_get", map[string]any{"artifact_id": private.ArtifactID}); !strings.Contains(failure, "no published version") {
		t.Fatalf("get before a snapshot = %q", failure)
	}
	if failure, _ = call(owner, "rendercase_share", map[string]any{"artifact_id": private.ArtifactID}); !strings.Contains(failure, "no published version") {
		t.Fatalf("share before a snapshot = %q", failure)
	}
}
