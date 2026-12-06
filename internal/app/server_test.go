package app

import (
	"bytes"
	"context"
	"html/template"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/kilo666mj/rendercase/internal/blob"
	"github.com/kilo666mj/rendercase/internal/config"
	"github.com/kilo666mj/rendercase/internal/store"
)

func TestClientAddressTrustsHeadersOnlyFromConfiguredProxy(t *testing.T) {
	s := &Server{cfg: config.Config{TrustProxyCIDRs: []netip.Prefix{netip.MustParsePrefix("192.0.2.10/32")}}}

	trusted := httptest.NewRequest("GET", "https://rendercase.example/", nil)
	trusted.RemoteAddr = "192.0.2.10:1234"
	trusted.Header.Set("CF-Connecting-IP", "203.0.113.8")
	if got := s.clientAddress(trusted); got != netip.MustParseAddr("203.0.113.8") {
		t.Fatalf("trusted client address = %v", got)
	}

	untrusted := httptest.NewRequest("GET", "https://rendercase.example/", nil)
	untrusted.RemoteAddr = "192.0.2.99:1234"
	untrusted.Header.Set("CF-Connecting-IP", "203.0.113.8")
	if got := s.clientAddress(untrusted); got != netip.MustParseAddr("192.0.2.99") {
		t.Fatalf("untrusted client address = %v", got)
	}
}

func TestViewerShowsSharingControlsOnlyToOwner(t *testing.T) {
	tpl, err := template.ParseFS(webFS, "web/*.html")
	if err != nil {
		t.Fatal(err)
	}
	data := map[string]any{
		"User":          &store.User{DisplayName: "Owner"},
		"Version":       store.Version{ArtifactID: "a_example", Version: 3, Title: "Example"},
		"Artifact":      store.Artifact{Visibility: "authenticated"},
		"ContentSource": "https://content.example/t/ticket/a_example/3/index.html",
		"CanShare":      true,
	}
	var rendered bytes.Buffer
	if err := tpl.ExecuteTemplate(&rendered, "viewer", data); err != nil {
		t.Fatal(err)
	}
	for _, wanted := range []string{`stroke="currentColor"`, `fill="var(--accent)"`, `id="share-open"`, `id="share-dialog"`, `data-artifact="a_example"`, `Manage sharing`, `Who can open this artifact?`, `Private — only you`, `All accounts — anyone signed in`, `value="authenticated" selected`, `Anyone with the link can open it without signing in.`, `src="/static/viewer.js"`, `src="/static/nav.js"`, `Create a public link`, `Create public link for version 3`} {
		if !strings.Contains(rendered.String(), wanted) {
			t.Errorf("owner viewer missing %q", wanted)
		}
	}

	data["CanShare"] = false
	rendered.Reset()
	if err := tpl.ExecuteTemplate(&rendered, "viewer", data); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(rendered.String(), `id="share-open"`) || strings.Contains(rendered.String(), `id="share-dialog"`) {
		t.Fatal("sharing controls rendered for a non-owner")
	}
}

func TestViewerFrameSandboxBlocksEscapes(t *testing.T) {
	tpl, err := template.ParseFS(webFS, "web/*.html")
	if err != nil {
		t.Fatal(err)
	}
	var rendered bytes.Buffer
	if err := tpl.ExecuteTemplate(&rendered, "viewer", map[string]any{"Version": store.Version{ArtifactID: "a_example", Version: 1}, "Artifact": store.Artifact{}, "ContentSource": "https://content.example/t/ticket/a_example/1/index.html"}); err != nil {
		t.Fatal(err)
	}
	// No allow-top-navigation*, allow-popups* or allow-same-origin: the frame cannot move the viewer, open windows, or reach the content origin's storage.
	if !strings.Contains(rendered.String(), `sandbox="allow-scripts allow-forms allow-downloads" referrerpolicy="no-referrer"`) {
		t.Fatalf("viewer iframe sandbox changed:\n%s", rendered.String())
	}
}

func TestContentRefusesTopLevelDocumentLoads(t *testing.T) {
	s := &Server{cfg: config.Config{
		PublicURL:  mustParseURL(t, "https://rendercase.example/"),
		ContentURL: mustParseURL(t, "https://content.rendercase.example/"),
	}, mcp: http.NotFoundHandler()}
	req := httptest.NewRequest(http.MethodGet, "https://content.rendercase.example/t/ticket/a_example/1/index.html", nil)
	req.Header.Set("Sec-Fetch-Dest", "document")
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden || rec.Header().Get("Vary") != "Sec-Fetch-Dest" {
		t.Fatalf("top-level content load: %d vary=%q", rec.Code, rec.Header().Get("Vary"))
	}
}

func TestTemplatesIncludeFavicon(t *testing.T) {
	tpl, err := template.ParseFS(webFS, "web/*.html")
	if err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		name string
		data map[string]any
	}{
		{name: "index", data: map[string]any{"User": &store.User{}}},
		{name: "login", data: map[string]any{}},
		{name: "viewer", data: map[string]any{"Version": store.Version{}}},
		{name: "admin", data: map[string]any{"User": &store.User{Admin: true}}},
	} {
		var rendered bytes.Buffer
		if err := tpl.ExecuteTemplate(&rendered, test.name, test.data); err != nil {
			t.Fatalf("render %s: %v", test.name, err)
		}
		if !strings.Contains(rendered.String(), `<link rel="icon" href="/static/favicon.svg"`) {
			t.Errorf("%s template does not include the favicon", test.name)
		}
	}
}

func TestValidateBranding(t *testing.T) {
	valid := store.Branding{ThemeName: "Acme dark", SiteName: "Acme", BackgroundColor: "#101010", PanelColor: "#202020", TextColor: "#ffffff", MutedColor: "#aaaaaa", PrimaryColor: "#00ffaa", AccentColor: "#ff00aa"}
	if err := validateBranding(valid); err != nil {
		t.Fatalf("valid branding: %v", err)
	}
	valid.PrimaryColor = "red; background:url(https://example.invalid)"
	if err := validateBranding(valid); err == nil {
		t.Fatal("unsafe CSS color accepted")
	}
}

func TestRequireAdminRejectsOrdinaryUsers(t *testing.T) {
	s := &Server{}
	handler := s.requireAdmin(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) }))

	request := httptest.NewRequest(http.MethodGet, "https://rendercase.example/admin", nil)
	request = request.WithContext(context.WithValue(request.Context(), userContextKey{}, store.User{ID: "ordinary"}))
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	if response.Code != http.StatusForbidden {
		t.Fatalf("ordinary user status = %d", response.Code)
	}

	request = httptest.NewRequest(http.MethodGet, "https://rendercase.example/admin", nil)
	request = request.WithContext(context.WithValue(request.Context(), userContextKey{}, store.User{ID: "admin", Admin: true}))
	response = httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	if response.Code != http.StatusNoContent {
		t.Fatalf("administrator status = %d", response.Code)
	}
}

func TestAdminTemplateContainsOnlyAdministrativeRemovalControls(t *testing.T) {
	tpl, err := template.ParseFS(webFS, "web/*.html")
	if err != nil {
		t.Fatal(err)
	}
	data := map[string]any{"User": &store.User{Admin: true}, "Artifacts": []store.AdminArtifact{{
		Artifact: store.Artifact{ID: "a_example", Title: "Example", LatestVersion: 2}, OwnerEmail: "owner@example.com",
		Shares: []store.Share{{ID: "s_example", ArtifactID: "a_example"}},
	}}}
	var rendered bytes.Buffer
	if err := tpl.ExecuteTemplate(&rendered, "admin", data); err != nil {
		t.Fatal(err)
	}
	for _, wanted := range []string{`data-delete-artifact="a_example"`, `data-revoke-share="s_example"`, "owner@example.com", "Administrative actions are audited"} {
		if !strings.Contains(rendered.String(), wanted) {
			t.Errorf("admin template missing %q", wanted)
		}
	}
	for _, forbidden := range []string{"Publish version", "Edit artifact"} {
		if strings.Contains(rendered.String(), forbidden) {
			t.Errorf("admin template unexpectedly grants %q", forbidden)
		}
	}
}

func TestFavicon(t *testing.T) {
	response := httptest.NewRecorder()
	(&Server{}).favicon(response, httptest.NewRequest(http.MethodGet, "/static/favicon.svg", nil))
	if response.Code != http.StatusOK {
		t.Fatalf("status = %d", response.Code)
	}
	if got := response.Header().Get("Content-Type"); got != "image/svg+xml" {
		t.Fatalf("Content-Type = %q", got)
	}
	if got := response.Header().Get("X-Content-Type-Options"); got != "nosniff" {
		t.Fatalf("X-Content-Type-Options = %q", got)
	}
	for _, wanted := range []string{`stroke="#67e8f9"`, `fill="#2dd4bf"`, `fill="#a78bfa"`} {
		if !strings.Contains(response.Body.String(), wanted) {
			t.Errorf("favicon missing %q", wanted)
		}
	}
}

func TestPrimaryButtonUsesBrandingTokens(t *testing.T) {
	css, err := webFS.ReadFile("web/style.css")
	if err != nil {
		t.Fatal(err)
	}
	style := string(css)
	for _, wanted := range []string{".button{display:inline-block;background:var(--accent)", "color:var(--panel)", ".button:hover{background:color-mix(in srgb,var(--accent)"} {
		if !strings.Contains(style, wanted) {
			t.Errorf("button style missing %q", wanted)
		}
	}
	// Colors that ignore the instance theme, and decorative gradients or glows, stay out of the shell.
	for _, unwanted := range []string{"gradient(", "rgba(139,92,246", "text-shadow", ".button:hover{background:var(--violet)"} {
		if strings.Contains(style, unwanted) {
			t.Errorf("style contains decoration %q", unwanted)
		}
	}
}

func TestHeroOmitsEmptyBrandingText(t *testing.T) {
	tpl := template.Must(template.ParseFS(webFS, "web/*.html"))
	render := func(b store.Branding) string {
		t.Helper()
		var rendered bytes.Buffer
		if err := tpl.ExecuteTemplate(&rendered, "login", map[string]any{"Branding": b}); err != nil {
			t.Fatal(err)
		}
		return rendered.String()
	}
	plain := render(store.Branding{SiteName: "Rendercase", HeroDescription: "A self-hosted place to publish and review interactive web artifacts."})
	for _, unwanted := range []string{"<h1>", "<small>", `class="eyebrow"`} {
		if strings.Contains(plain, unwanted) {
			t.Errorf("login with empty hero text renders %q", unwanted)
		}
	}
	if !strings.Contains(plain, "<p>A self-hosted place to publish and review interactive web artifacts.</p>") {
		t.Error("login missing hero description")
	}
	custom := render(store.Branding{SiteName: "Acme", Tagline: "Team artifacts", HeroTitle: "Make it tangible.", HeroHighlight: "Keep it yours."})
	for _, wanted := range []string{"<small>Team artifacts</small>", "<h1>Make it tangible. <span>Keep it yours.</span></h1>"} {
		if !strings.Contains(custom, wanted) {
			t.Errorf("login missing configured branding %q", wanted)
		}
	}
	if strings.Contains(custom, "<p></p>") || strings.Count(custom, "Team artifacts") != 1 {
		t.Error("login renders an empty description or repeats the tagline")
	}
}

func TestAdminTemplateOffersSeparateFavicon(t *testing.T) {
	tpl := template.Must(template.New("root").ParseFS(webFS, "web/*.html"))
	var rendered bytes.Buffer
	err := tpl.ExecuteTemplate(&rendered, "admin", map[string]any{"Branding": store.Branding{ThemeName: "Default", SiteName: "Rendercase", FaviconMIME: "image/png", FaviconData: []byte("favicon")}, "Themes": []string{"Default"}})
	if err != nil {
		t.Fatal(err)
	}
	for _, wanted := range []string{`id="brand-favicon-input"`, `id="remove-favicon"`, `favicon_data_url`, `remove_favicon`} {
		if !strings.Contains(rendered.String(), wanted) {
			t.Errorf("admin template missing %q", wanted)
		}
	}
}

func TestUploadTokenIgnoresQueryString(t *testing.T) {
	request := httptest.NewRequest(http.MethodPut, "https://rendercase.example/upload?token=logged-secret", nil)
	if got := uploadToken(request); got != "" {
		t.Fatalf("query-string upload token accepted: %q", got)
	}
	request.Header.Set("X-Rendercase-Upload-Token", "header-secret")
	if got := uploadToken(request); got != "header-secret" {
		t.Fatalf("header upload token = %q", got)
	}
}

func TestUploadURLUsesDedicatedCapabilityPath(t *testing.T) {
	s := &Server{cfg: config.Config{PublicURL: mustParseURL(t, "https://rendercase.example/base/")}}
	if got, want := s.uploadURL("u_example"), "https://rendercase.example/base/upload/u_example"; got != want {
		t.Fatalf("upload URL = %q, want %q", got, want)
	}
}

func TestUploadSizeLimitReturnsRequestEntityTooLarge(t *testing.T) {
	response := httptest.NewRecorder()
	request := httptest.NewRequest(http.MethodPut, "/upload/u_example", nil)
	(&Server{}).writeUploadStageError(response, request, &blob.SizeLimitError{Limit: 1024})
	if response.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("oversized upload status = %d, want %d", response.Code, http.StatusRequestEntityTooLarge)
	}
}

func TestUploadCapabilityPathAcceptsOnlyPUT(t *testing.T) {
	s := &Server{cfg: config.Config{
		PublicURL:  mustParseURL(t, "https://rendercase.example/"),
		ContentURL: mustParseURL(t, "https://content.rendercase.example/"),
	}, mcp: http.NotFoundHandler()}
	for _, method := range []string{http.MethodGet, http.MethodPost, http.MethodDelete} {
		response := httptest.NewRecorder()
		s.Handler().ServeHTTP(response, httptest.NewRequest(method, "https://rendercase.example/upload/u_example", nil))
		if response.Code != http.StatusMethodNotAllowed {
			t.Fatalf("%s /upload status = %d", method, response.Code)
		}
	}
}

func TestViewerRoutesSeparateUserAndShareAuthentication(t *testing.T) {
	s := &Server{cfg: config.Config{
		AuthMode:   config.AuthModeOIDC,
		PublicURL:  mustParseURL(t, "https://rendercase.example/"),
		ContentURL: mustParseURL(t, "https://content.rendercase.example/"),
	}, mcp: http.NotFoundHandler()}

	response := httptest.NewRecorder()
	privateRequest := httptest.NewRequest(http.MethodGet, "https://rendercase.example/a/a_example", nil)
	privateRequest.AddCookie(&http.Cookie{Name: shareCookieName, Value: "share-session"})
	s.Handler().ServeHTTP(response, privateRequest)
	if response.Code != http.StatusFound || response.Header().Get("Location") != "/auth/login?return=%2Fa%2Fa_example" {
		t.Fatalf("private viewer response = %d, location %q", response.Code, response.Header().Get("Location"))
	}

	response = httptest.NewRecorder()
	sharedRequest := httptest.NewRequest(http.MethodGet, "https://rendercase.example/shared/a_example", nil)
	sharedRequest.AddCookie(&http.Cookie{Name: sessionCookieName, Value: "user-session"})
	s.Handler().ServeHTTP(response, sharedRequest)
	if response.Code != http.StatusNotFound || response.Header().Get("Location") != "" {
		t.Fatalf("shared viewer response = %d, location %q", response.Code, response.Header().Get("Location"))
	}

	if got, want := sharedArtifactPath("a_example"), "/shared/a_example"; got != want {
		t.Fatalf("shared artifact path = %q, want %q", got, want)
	}
}

func mustParseURL(t *testing.T, value string) *url.URL {
	t.Helper()
	parsed, err := url.Parse(value)
	if err != nil {
		t.Fatal(err)
	}
	return parsed
}

func TestSecurityCookiesUseHostPrefix(t *testing.T) {
	for _, name := range []string{sessionCookieName, shareCookieName} {
		response := httptest.NewRecorder()
		setCookie(response, name, "secret", time.Now().Add(time.Hour), true)
		cookies := response.Result().Cookies()
		if len(cookies) != 1 {
			t.Fatalf("%s: got %d cookies", name, len(cookies))
		}
		cookie := cookies[0]
		if !strings.HasPrefix(cookie.Name, "__Host-") || cookie.Path != "/" || cookie.Domain != "" || !cookie.Secure {
			t.Fatalf("insecure cookie attributes: %+v", cookie)
		}
	}
}

func TestShareListBuildsDynamicContentWithDOMAPIs(t *testing.T) {
	source, err := webFS.ReadFile("web/viewer.js")
	if err != nil {
		t.Fatal(err)
	}
	text := string(source)
	for _, forbidden := range []string{"function esc(", "list.innerHTML", `data-revoke="'+`} {
		if strings.Contains(text, forbidden) {
			t.Errorf("share list retains unsafe HTML construction %q", forbidden)
		}
	}
	for _, required := range []string{"id.textContent=String(s.ID)", "description.textContent=summary(s)", "button.dataset.revoke=String(s.ID)"} {
		if !strings.Contains(text, required) {
			t.Errorf("share list missing DOM assignment %q", required)
		}
	}
}

func TestManagementTemplatesAvoidInlineScriptAndStyle(t *testing.T) {
	for _, name := range []string{"web/index.html", "web/viewer.html", "web/admin.html", "web/login.html"} {
		source, err := webFS.ReadFile(name)
		if err != nil {
			t.Fatal(err)
		}
		text := string(source)
		for _, forbidden := range []string{"<style", "style=", "onchange=", "<script>", "<script>("} {
			if strings.Contains(text, forbidden) {
				t.Errorf("%s contains inline executable content %q", name, forbidden)
			}
		}
	}
}

func TestManagementHostSetsStrictSecurityHeaders(t *testing.T) {
	s := &Server{cfg: config.Config{
		PublicURL:  mustParseURL(t, "https://rendercase.example/"),
		ContentURL: mustParseURL(t, "https://content.rendercase.example/"),
	}, mcp: http.NotFoundHandler()}
	response := httptest.NewRecorder()
	s.Handler().ServeHTTP(response, httptest.NewRequest(http.MethodGet, "https://rendercase.example/healthz", nil))
	csp := response.Header().Get("Content-Security-Policy")
	// frame-src must name only the content origin: it is what blocks an artifact navigating its frame to another host.
	var frameSrc []string
	for _, directive := range strings.Split(csp, ";") {
		if fields := strings.Fields(directive); len(fields) > 0 && fields[0] == "frame-src" {
			frameSrc = append(frameSrc, strings.Join(fields[1:], " "))
		}
	}
	if len(frameSrc) != 1 || frameSrc[0] != "https://content.rendercase.example" {
		t.Errorf("management CSP %q: frame-src = %q, want exactly the content origin", csp, frameSrc)
	}
	for _, wanted := range []string{"script-src 'self'", "style-src 'self'"} {
		if !strings.Contains(csp, wanted) {
			t.Errorf("management CSP %q missing %q", csp, wanted)
		}
	}
	if strings.Contains(csp, "unsafe-inline") || strings.Contains(csp, "unsafe-eval") {
		t.Fatalf("management CSP permits unsafe execution: %q", csp)
	}
	if got := response.Header().Get("Strict-Transport-Security"); got != "max-age=31536000" {
		t.Fatalf("HSTS = %q", got)
	}
}

func TestSafeReturnRejectsExternalURLForms(t *testing.T) {
	for _, value := range []string{"", "https://evil.example", "//evil.example", "/\\evil.example", "/path\r\nLocation: https://evil.example"} {
		if got := safeReturn(value); got != "/" {
			t.Errorf("safeReturn(%q) = %q", value, got)
		}
	}
	if got := safeReturn("/a/artifact?version=2"); got != "/a/artifact?version=2" {
		t.Fatalf("safe internal return changed to %q", got)
	}
}

func TestNormalizeTitle(t *testing.T) {
	if got, err := normalizeTitle("  Example  "); err != nil || got != "Example" {
		t.Fatalf("normalizeTitle = %q, %v", got, err)
	}
	if _, err := normalizeTitle("   "); err == nil {
		t.Fatal("blank title accepted")
	}
	if _, err := normalizeTitle(strings.Repeat("x", maxTitleBytes+1)); err == nil {
		t.Fatal("oversized title accepted")
	}
}

func TestValidateShareOptions(t *testing.T) {
	now := time.Now()
	validVersion, validLimit, invalidLimit := 2, 3, -1
	future, past := now.Add(time.Hour), now.Add(-time.Hour)
	if err := validateShareOptions(&validVersion, &future, &validLimit, 2, now); err != nil {
		t.Fatalf("valid options rejected: %v", err)
	}
	for _, test := range []struct {
		version *int
		expires *time.Time
		limit   *int
	}{
		{nil, &future, &validLimit},
		{&validVersion, &past, &validLimit},
		{&validVersion, &future, &invalidLimit},
	} {
		if err := validateShareOptions(test.version, test.expires, test.limit, 2, now); err == nil {
			t.Fatalf("invalid options accepted: %+v", test)
		}
	}
}

func TestViewerShowsCommentsOnlyToSignedInViewers(t *testing.T) {
	tpl, err := template.ParseFS(webFS, "web/*.html")
	if err != nil {
		t.Fatal(err)
	}
	data := map[string]any{
		"User":          &store.User{DisplayName: "Viewer"},
		"Version":       store.Version{ArtifactID: "a_example", Version: 3, Title: "Example"},
		"Artifact":      store.Artifact{Visibility: "private"},
		"ContentSource": "https://content.example/t/ticket/a_example/3/index.html",
		"ContentOrigin": "https://content.example",
		"CanShare":      false,
		"Comments":      true,
	}
	var rendered bytes.Buffer
	if err := tpl.ExecuteTemplate(&rendered, "viewer", data); err != nil {
		t.Fatal(err)
	}
	for _, wanted := range []string{`id="comments-open"`, `id="comments-panel"`, `data-artifact="a_example"`, `data-version="3"`, `data-content-origin="https://content.example"`, `src="/static/comments.js"`, `id="comment-pick"`, `Comment on whole version`} {
		if !strings.Contains(rendered.String(), wanted) {
			t.Errorf("signed-in viewer missing %q", wanted)
		}
	}
	if strings.Contains(rendered.String(), `id="share-open"`) {
		t.Error("sharing controls rendered for a non-owner")
	}
	data["Comments"] = false
	data["User"] = nil
	rendered.Reset()
	if err := tpl.ExecuteTemplate(&rendered, "viewer", data); err != nil {
		t.Fatal(err)
	}
	for _, unwanted := range []string{`comments-panel`, `comments.js`, `comments-open`} {
		if strings.Contains(rendered.String(), unwanted) {
			t.Errorf("share viewer contains %q", unwanted)
		}
	}
}

func TestCommentsScriptBuildsDOMSafely(t *testing.T) {
	source, err := webFS.ReadFile("web/comments.js")
	if err != nil {
		t.Fatal(err)
	}
	text := string(source)
	for _, forbidden := range []string{"innerHTML", "insertAdjacentHTML", "document.write", "eval("} {
		if strings.Contains(text, forbidden) {
			t.Errorf("comments.js contains %q", forbidden)
		}
	}
	for _, required := range []string{"e.source===frame.contentWindow", "e.origin==='null'", "n.textContent=text"} {
		if !strings.Contains(text, required) {
			t.Errorf("comments.js missing %q", required)
		}
	}
}

func TestCommentsScriptRoute(t *testing.T) {
	s := &Server{cfg: config.Config{
		PublicURL:  mustParseURL(t, "https://rendercase.example/"),
		ContentURL: mustParseURL(t, "https://content.rendercase.example/"),
	}, mcp: http.NotFoundHandler()}
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "https://rendercase.example/static/comments.js", nil))
	if rec.Code != http.StatusOK || rec.Header().Get("Content-Type") != "text/javascript; charset=utf-8" {
		t.Fatalf("comments.js: %d %q", rec.Code, rec.Header().Get("Content-Type"))
	}
}

func TestNavScriptOnlyOpensArtifactsFromItsFrame(t *testing.T) {
	source, err := webFS.ReadFile("web/nav.js")
	if err != nil {
		t.Fatal(err)
	}
	text := string(source)
	for _, forbidden := range []string{"innerHTML", "eval(", "window.open", "location.href=m", "assign(m."} {
		if strings.Contains(text, forbidden) {
			t.Errorf("nav.js contains %q", forbidden)
		}
	}
	for _, required := range []string{"e.source!==frame.contentWindow", "e.origin!=='null'&&e.origin!==contentOrigin", "!navigator.userActivation.isActive", "/^a_[a-z0-9]{1,64}$/.test(m.artifact)", "location.assign('/a/'+m.artifact)"} {
		if !strings.Contains(text, required) {
			t.Errorf("nav.js missing %q", required)
		}
	}
	s := &Server{cfg: config.Config{
		PublicURL:  mustParseURL(t, "https://rendercase.example/"),
		ContentURL: mustParseURL(t, "https://content.rendercase.example/"),
	}, mcp: http.NotFoundHandler()}
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "https://rendercase.example/static/nav.js", nil))
	if rec.Code != http.StatusOK || rec.Header().Get("Content-Type") != "text/javascript; charset=utf-8" {
		t.Fatalf("nav.js: %d %q", rec.Code, rec.Header().Get("Content-Type"))
	}
}
