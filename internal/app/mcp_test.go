package app

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"testing"

	"github.com/kilo666mj/rendercase/internal/config"
	"github.com/kilo666mj/rendercase/internal/store"
	"go.michaelspost.com/mcpkit/mcpkittest"
)

func TestMCPInitializeThroughLoopbackProxy(t *testing.T) {
	s := &Server{cfg: config.Config{
		PublicURL:  &url.URL{Scheme: "https", Host: "rendercase.example"},
		ContentURL: &url.URL{Scheme: "https", Host: "content.example"},
	}}
	handler, err := s.mcpHandler()
	if err != nil {
		t.Fatal(err)
	}
	// Authentication normally supplies this identity before the MCP handler.
	s.mcp = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		handler.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), userContextKey{}, store.User{ID: "user"})))
	})
	server := httptest.NewServer(s.Handler())
	defer server.Close()
	for _, test := range []struct {
		name, host, origin string
		wantStatus         int
	}{
		{name: "canonical host", host: "rendercase.example", wantStatus: http.StatusOK},
		{name: "unknown host", host: "attacker.example", wantStatus: http.StatusMisdirectedRequest},
		{name: "content host", host: "content.example", wantStatus: http.StatusNotFound},
		{name: "cross origin", host: "rendercase.example", origin: "https://attacker.example", wantStatus: http.StatusForbidden},
	} {
		t.Run(test.name, func(t *testing.T) {
			body := `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-03-26","capabilities":{},"clientInfo":{"name":"proxy-test","version":"1"}}}`
			request, err := http.NewRequest(http.MethodPost, server.URL+"/mcp", strings.NewReader(body))
			if err != nil {
				t.Fatal(err)
			}
			request.Host = test.host
			request.Header.Set("Content-Type", "application/json")
			request.Header.Set("Accept", "application/json, text/event-stream")
			if test.origin != "" {
				request.Header.Set("Origin", test.origin)
			}
			response, err := server.Client().Do(request)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = response.Body.Close() }()
			if response.StatusCode != test.wantStatus {
				t.Fatalf("status = %d, want %d", response.StatusCode, test.wantStatus)
			}
			if response.StatusCode == http.StatusOK {
				var result struct {
					Result json.RawMessage `json:"result"`
					Error  json.RawMessage `json:"error"`
				}
				if err := json.NewDecoder(response.Body).Decode(&result); err != nil {
					t.Fatal(err)
				}
				if len(result.Result) == 0 || len(result.Error) != 0 {
					t.Fatalf("initialize response = %+v", result)
				}
			}
		})
	}
}

func TestMCPTransportBoundsRequestsAndRejectsCrossOrigin(t *testing.T) {
	s := &Server{cfg: config.Config{MaxBundleBytes: 8}}
	handler, err := s.mcpHandler()
	if err != nil {
		t.Fatal(err)
	}
	limit := ((s.cfg.MaxBundleBytes + 2) / 3 * 4) + (1 << 20)
	request := httptest.NewRequest(http.MethodPost, "https://rendercase.example/mcp", strings.NewReader(strings.Repeat("x", int(limit+1))))
	request = request.WithContext(context.WithValue(request.Context(), userContextKey{}, store.User{ID: "user"}))
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Accept", "application/json, text/event-stream")
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	if response.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("oversized request status = %d, want 413; body=%q", response.Code, response.Body.String())
	}

	request = httptest.NewRequest(http.MethodPost, "https://rendercase.example/mcp", strings.NewReader(`{}`))
	request.Header.Set("Origin", "https://attacker.example")
	response = httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	if response.Code != http.StatusForbidden {
		t.Fatalf("cross-origin request status = %d, want 403", response.Code)
	}
}

func TestAdminMCPToolsAreVisibleOnlyToAdministrators(t *testing.T) {
	for _, test := range []struct {
		name  string
		admin bool
	}{
		{name: "ordinary user", admin: false},
		{name: "administrator", admin: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			server := (&Server{}).newMCPServer(store.User{ID: "user", Admin: test.admin})
			clientSession := mcpkittest.Connect(t, server)
			result, err := clientSession.ListTools(t.Context(), nil)
			if err != nil {
				t.Fatal(err)
			}
			want := []string{
				"rendercase_commit_upload", "rendercase_create_upload", "rendercase_get",
				"rendercase_get_branding", "rendercase_list", "rendercase_list_comments",
				"rendercase_live_append", "rendercase_live_create", "rendercase_live_delete", "rendercase_live_finish", "rendercase_live_get", "rendercase_live_update", "rendercase_publish", "rendercase_reply_comment", "rendercase_resolve_comment_thread", "rendercase_revoke_share", "rendercase_set_visibility", "rendercase_share",
			}
			if test.admin {
				want = append(want, "rendercase_admin_activate_branding_theme", "rendercase_admin_delete_artifact", "rendercase_admin_delete_branding_theme", "rendercase_admin_get_branding", "rendercase_admin_list", "rendercase_admin_revoke_share", "rendercase_admin_update_branding")
			}
			slices.Sort(want)
			got := make([]string, 0, len(result.Tools))
			seenAdmin := false
			for _, tool := range result.Tools {
				got = append(got, tool.Name)
				if slices.Contains([]string{"rendercase_create_upload", "rendercase_publish"}, tool.Name) && !strings.Contains(tool.Description, "rendercase_get_branding") {
					t.Errorf("tool %q does not direct authors to branding", tool.Name)
				}
				if strings.HasPrefix(tool.Name, "rendercase_admin_") {
					seenAdmin = true
				}
				if tool.Annotations == nil {
					t.Errorf("tool %q has no safety annotations", tool.Name)
					continue
				}
				readOnly := slices.Contains([]string{"rendercase_admin_get_branding", "rendercase_admin_list", "rendercase_get", "rendercase_get_branding", "rendercase_list", "rendercase_list_comments", "rendercase_live_get"}, tool.Name)
				destructive := slices.Contains([]string{"rendercase_admin_delete_artifact", "rendercase_admin_delete_branding_theme", "rendercase_admin_revoke_share", "rendercase_live_delete", "rendercase_revoke_share"}, tool.Name)
				if tool.Annotations.ReadOnlyHint != readOnly || *tool.Annotations.DestructiveHint != destructive || *tool.Annotations.OpenWorldHint {
					t.Errorf("tool %q annotations = %+v", tool.Name, tool.Annotations)
				}
			}
			slices.Sort(got)
			if !slices.Equal(got, want) {
				t.Fatalf("tool names = %v, want %v", got, want)
			}
			if seenAdmin != test.admin {
				t.Fatalf("admin tools visible = %v, want %v", seenAdmin, test.admin)
			}
		})
	}
}

func TestAudienceAllowed(t *testing.T) {
	allowed := []string{"https://rendercase.example/mcp", "http://127.0.0.1:18101/mcp"}
	for _, test := range []struct {
		name      string
		audiences []string
		permitted bool
	}{
		{"public", []string{"https://rendercase.example/mcp"}, true},
		{"loopback", []string{"http://127.0.0.1:18101/mcp"}, true},
		{"one matching", []string{"unrelated", "https://rendercase.example/mcp"}, true},
		{"unrelated", []string{"https://other.example/mcp"}, false},
		{"empty", nil, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			if got := audienceAllowed(test.audiences, allowed); got != test.permitted {
				t.Fatalf("audienceAllowed() = %v, want %v", got, test.permitted)
			}
		})
	}
}

func TestResolveMCPSubjectDelegatesOnlyFromTrustedSwitchboard(t *testing.T) {
	if subject, delegated, err := resolveMCPSubject("subject-alice", "client-switchboard", nil); err != nil || delegated || subject != "subject-alice" {
		t.Fatalf("direct subject = %q delegated=%v err=%v", subject, delegated, err)
	}
	if subject, delegated, err := resolveMCPSubject("client-switchboard", "client-switchboard", []string{"subject-alice"}); err != nil || !delegated || subject != "subject-alice" {
		t.Fatalf("delegated subject = %q delegated=%v err=%v", subject, delegated, err)
	}
	for name, test := range map[string]struct {
		authenticated string
		trusted       string
		values        []string
	}{
		"disabled":          {"client-switchboard", "", []string{"subject-alice"}},
		"untrusted bearer":  {"ordinary-user", "client-switchboard", []string{"subject-alice"}},
		"ambiguous headers": {"client-switchboard", "client-switchboard", []string{"subject-a", "subject-b"}},
		"blank subject":     {"client-switchboard", "client-switchboard", []string{" "}},
	} {
		t.Run(name, func(t *testing.T) {
			if _, _, err := resolveMCPSubject(test.authenticated, test.trusted, test.values); err == nil {
				t.Fatal("unsafe delegated subject was accepted")
			}
		})
	}
}

func TestVersionForMCPUsesObjectManifest(t *testing.T) {
	v, err := versionForMCP(store.Version{
		ArtifactID: "a_test",
		Version:    1,
		Manifest:   json.RawMessage(`{"schema":"rendercase/v1","files":[]}`),
	})
	if err != nil {
		t.Fatal(err)
	}
	if got := v.Manifest["schema"]; got != "rendercase/v1" {
		t.Fatalf("manifest schema = %v", got)
	}
}
