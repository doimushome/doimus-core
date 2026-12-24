package api

import (
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"
	"unsafe"

	"github.com/doimus/backend/internal/plugin"
	"github.com/gofiber/fiber/v2"
)

// respBody reads the whole response body as a string.
func respBody(t *testing.T, resp *http.Response) string {
	t.Helper()
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read response body: %v", err)
	}
	return string(b)
}

func TestSetupTokensIssueAndLookup(t *testing.T) {
	tokens := newSetupTokens()

	token, err := tokens.issue("plugin-a")
	if err != nil {
		t.Fatalf("issue: %v", err)
	}
	if len(token) != 48 { // 24 random bytes, hex
		t.Fatalf("token length = %d; want 48", len(token))
	}

	pluginID, ok := tokens.lookup(token)
	if !ok || pluginID != "plugin-a" {
		t.Fatalf("lookup = (%q, %v); want (plugin-a, true)", pluginID, ok)
	}
	if _, ok := tokens.lookup("not-a-token"); ok {
		t.Fatal("an unknown token must not resolve")
	}
}

func TestSetupTokensExpire(t *testing.T) {
	tokens := newSetupTokens()
	token, _ := tokens.issue("plugin-a")

	// Same package: age the entry rather than waiting out the TTL.
	tokens.mu.Lock()
	entry := tokens.tokens[token]
	entry.expiresAt = time.Now().Add(-time.Second)
	tokens.tokens[token] = entry
	tokens.mu.Unlock()

	if _, ok := tokens.lookup(token); ok {
		t.Fatal("an expired token must not resolve")
	}
}

func TestSetupShortCodeResolves(t *testing.T) {
	tokens := newSetupTokens()
	token, err := tokens.issue("plugin-a")
	if err != nil {
		t.Fatalf("issue: %v", err)
	}

	code, ok := tokens.codeFor(token)
	if !ok || len(code) != 6 {
		t.Fatalf("code = (%q, %v); want a 6-digit code", code, ok)
	}
	if code == "000000" {
		t.Fatal("code should not be the zero value")
	}

	got, ok := tokens.lookupByCode(code)
	if !ok || got != token {
		t.Fatalf("lookupByCode = (%q, %v); want (%q, true)", got, ok, token)
	}
	if _, ok := tokens.lookupByCode("999999"); ok {
		t.Fatal("an unknown code must not resolve")
	}
}

func TestSetupURL(t *testing.T) {
	tokens := newSetupTokens()
	url, err := SetupURL(tokens, "plugin-a", "192.168.1.55:8765")
	if err != nil {
		t.Fatalf("SetupURL: %v", err)
	}
	if !strings.HasPrefix(url, "http://192.168.1.55:8765/api/v1/auth/setup/") {
		t.Fatalf("unexpected setup URL: %s", url)
	}
	if _, ok := tokens.lookup(strings.TrimPrefix(url, "http://192.168.1.55:8765/api/v1/auth/setup/")); !ok {
		t.Fatal("the URL must carry a token that resolves")
	}
}

// All three setup routes are token-gated; the token is the only credential.
func TestSetupRoutesRejectUnknownToken(t *testing.T) {
	tokens := newSetupTokens()
	app := fiber.New()
	app.Get("/api/v1/auth/setup/:token", setupPageHandler(tokens, nil, slog.New(slog.DiscardHandler)))
	app.Get("/api/v1/auth/setup/:token/qr.png", setupQRHandler(tokens, nil, slog.New(slog.DiscardHandler)))
	app.Post("/api/v1/auth/setup/:token/action", setupActionHandler(tokens, nil, slog.New(slog.DiscardHandler)))

	cases := []struct {
		method, path string
	}{
		{http.MethodGet, "/api/v1/auth/setup/nope"},
		{http.MethodGet, "/api/v1/auth/setup/nope/qr.png"},
		{http.MethodPost, "/api/v1/auth/setup/nope/action"},
	}
	for _, c := range cases {
		resp := doRequest(t, app, c.method, c.path, map[string]any{"action": "x"})
		if resp.StatusCode != http.StatusUnauthorized {
			t.Errorf("%s %s: got %d want 401", c.method, c.path, resp.StatusCode)
		}
	}
}

// A plugin without a declared setup flow must not get a page.
func TestSetupPageWithoutSetupFlow(t *testing.T) {
	mgr := newTestManager(t)
	tokens := newSetupTokens()
	token, err := tokens.issue("plugin-a")
	if err != nil {
		t.Fatalf("issue: %v", err)
	}

	app := fiber.New()
	app.Get("/api/v1/auth/setup/:token", setupPageHandler(tokens, mgr, slog.New(slog.DiscardHandler)))

	resp := doRequest(t, app, http.MethodGet, "/api/v1/auth/setup/"+token, nil)
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("status: got %d want 404 (no setup flow declared)", resp.StatusCode)
	}
}

// Fiber's c.Params / c.Query return strings backed by the reusable request
// buffer: the next request can overwrite them. The token store outlives a
// request, so it must own copies of everything it keeps — the plugin id, the
// token key re-used by bindFlow/bindExtra, and the bound action names.
func TestSetupTokensOwnRequestBackedStrings(t *testing.T) {
	tokens := newSetupTokens()

	pluginBuf := []byte("plugin-1234567890")
	pluginID := unsafe.String(&pluginBuf[0], len(pluginBuf))
	token, err := tokens.issue(pluginID)
	if err != nil {
		t.Fatalf("issue: %v", err)
	}

	tokenBuf := []byte(token)
	aliasedToken := unsafe.String(&tokenBuf[0], len(tokenBuf))
	startBuf := []byte("test.sharing.start")
	aliasedStart := unsafe.String(&startBuf[0], len(startBuf))
	tokens.bindFlow(aliasedToken, aliasedStart, "test.sharing.status")
	tokens.bindExtra(aliasedToken, []string{"test.code"})

	// The next request reuses the buffer those strings pointed into.
	for i := range pluginBuf {
		pluginBuf[i] = 'X'
	}
	for i := range tokenBuf {
		tokenBuf[i] = '0'
	}
	for i := range startBuf {
		startBuf[i] = 'Y'
	}

	gotPlugin, ok := tokens.lookup(token)
	if !ok {
		t.Fatal("the token must still resolve after the request buffer was reused")
	}
	if gotPlugin != "plugin-1234567890" {
		t.Fatalf("plugin id = %q; want it copied at issue time", gotPlugin)
	}
	start, status := tokens.flowFor(token)
	if start != "test.sharing.start" || status != "test.sharing.status" {
		t.Fatalf("flow = (%q, %q); want the bound pair copied", start, status)
	}
	if extra := tokens.extraFor(token); len(extra) != 1 || extra[0] != "test.code" {
		t.Fatalf("extra actions = %v; want [test.code]", extra)
	}
}

// registerWebLoginPlugin installs a local plugin whose setup flow is a
// web_login schema field (the reusable credential sign-in), alongside the
// manifest action the app's action card runs. Returns the plugin id.
func registerWebLoginPlugin(t *testing.T, mgr *plugin.Manager) string {
	t.Helper()
	root := t.TempDir()
	pluginDir := filepath.Join(root, "test-weblogin")
	if err := os.MkdirAll(pluginDir, 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	manifest := `{"version":"1.0.0","doimus":{"type":"native",` +
		`"actions":[{"name":"test.login","label":"Sign in","scope":"plugin"}]}}`
	if err := os.WriteFile(filepath.Join(pluginDir, "package.json"), []byte(manifest), 0o644); err != nil {
		t.Fatalf("write package.json: %v", err)
	}
	schema := `{"schema":{"signIn":{"type":"web_login","title":"Sign in",` +
		`"action":"test.login","codeAction":"test.loginCode","statusAction":"test.status",` +
		`"fields":[{"name":"email","label":"E-mail","type":"text"}]}}}`
	if err := os.WriteFile(filepath.Join(pluginDir, "config.schema.json"), []byte(schema), 0o644); err != nil {
		t.Fatalf("write config.schema.json: %v", err)
	}
	registered, err := mgr.RegisterLocalPlugins(root)
	if err != nil {
		t.Fatalf("RegisterLocalPlugins: %v", err)
	}
	if registered != 1 {
		t.Fatalf("registered %d plugins; want 1", registered)
	}
	plugins := mgr.GetAll()
	if len(plugins) != 1 {
		t.Fatalf("manager holds %d plugins; want 1", len(plugins))
	}
	return plugins[0].ID
}

// When the app names the web_login flow's own action (?action=test.login), the
// page keeps the flow's declared status action instead of deriving
// "test.login.status" from the link-flow convention.
func TestSetupPageKeepsWebLoginPairWhenActionNamed(t *testing.T) {
	mgr := newTestManager(t)
	pluginID := registerWebLoginPlugin(t, mgr)
	tokens := newSetupTokens()
	token, err := tokens.issue(pluginID)
	if err != nil {
		t.Fatalf("issue: %v", err)
	}

	app := fiber.New()
	app.Get("/api/v1/auth/setup/:token", setupPageHandler(tokens, mgr, slog.New(slog.DiscardHandler)))

	resp := doRequest(t, app, http.MethodGet,
		"/api/v1/auth/setup/"+token+"?action=test.login", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status: got %d want 200", resp.StatusCode)
	}
	body := respBody(t, resp)
	for _, want := range []string{
		`const START = "test.login"`,
		`const STATUS = "test.status"`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("page must keep the web_login pair; missing %s", want)
		}
	}
	if strings.Contains(body, "test.login.status") {
		t.Error("page must not derive a status action the plugin does not declare")
	}
	if start, status := tokens.flowFor(token); start != "test.login" || status != "test.status" {
		t.Errorf("bound flow = (%q, %q); want (test.login, test.status)", start, status)
	}
}

// A setup flow that declares no Param needs no input: the page must skip the
// form and start the link on its own, and must render the app hand-off.
func TestRenderSetupPageAutoStartsWithoutParam(t *testing.T) {
	page, err := renderSetupPage(setupPageData{
		Title:        "Tuya",
		Prompt:       "It takes about a minute.",
		Token:        "tok",
		StartAction:  "tuya.applink.start",
		StatusAction: "tuya.applink.status",
		AppName:      "Smart Life",
		AppSchemes:   []string{"smartlife", "tuyaSmart"},
		Steps:        []string{"Open the Smart Life app.", "Scan the code below."},
		Host:         "192.168.1.5",
		Code:         "123456",
	})
	if err != nil {
		t.Fatalf("render: %v", err)
	}
	if strings.Contains(page, "<input") {
		t.Error("a no-param setup must not render an input field")
	}
	if !strings.Contains(page, "Connect your Smart Life account") {
		t.Error("heading should name the vendor app")
	}
	if !strings.Contains(page, "Open the Smart Life app") {
		t.Error("missing the one-tap hand-off button")
	}
	if !strings.Contains(page, "Scan the code below.") {
		t.Error("missing the plugin-provided step copy")
	}
	if !regexp.MustCompile(`const NEEDS_PARAM\s*=\s*false`).MatchString(page) {
		t.Error("page should start the link on its own")
	}
}

// A setup flow that declares a Param renders the single input, not auto-start.
func TestRenderSetupPageWithParamRendersForm(t *testing.T) {
	page, err := renderSetupPage(setupPageData{
		Title:        "X",
		Token:        "tok",
		StartAction:  "s",
		StatusAction: "st",
		Param:        "code",
		ParamLabel:   "User Code",
	})
	if err != nil {
		t.Fatalf("render: %v", err)
	}
	if !strings.Contains(page, `placeholder="User Code"`) {
		t.Error("a param setup must render the input")
	}
	if !regexp.MustCompile(`const NEEDS_PARAM\s*=\s*true`).MatchString(page) {
		t.Error("expected NEEDS_PARAM true")
	}
}

// Without an app_name the page falls back to generic wording, never a blank.
func TestRenderSetupPageDefaultsAppName(t *testing.T) {
	page, err := renderSetupPage(setupPageData{
		Title:        "X",
		Token:        "tok",
		StartAction:  "s",
		StatusAction: "st",
	})
	if err != nil {
		t.Fatalf("render: %v", err)
	}
	if !strings.Contains(page, "Connect your account") {
		t.Error("expected the generic heading")
	}
	if strings.Contains(page, "Connect your  account") {
		t.Error("a blank app name must not leave a double space")
	}
	if !strings.Contains(page, "Open the app") {
		t.Error("expected the generic button copy")
	}
}

func TestRenderSetupPageRecoversFromExpiredLinkAndRefreshesRetryQR(t *testing.T) {
	page, err := renderSetupPage(setupPageData{
		Title:        "X",
		Token:        "tok",
		StartAction:  "s",
		StatusAction: "st",
		Param:        "code",
	})
	if err != nil {
		t.Fatalf("render: %v", err)
	}
	for _, want := range []string{
		"err.status = res.status",
		"e.status === 401 ? 'Setup link expired'",
		"if (pollInFlight) return",
		"qrLoaded = false",
	} {
		if !strings.Contains(page, want) {
			t.Errorf("setup page is missing recovery behavior %q", want)
		}
	}
}

// The credential form shows an in-button spinner while the sign-in request is
// in flight, and the two-step code step is spaced away from the button above.
func TestRenderSetupPageButtonSpinnerAndCodeSpacing(t *testing.T) {
	page, err := renderSetupPage(setupPageData{
		Title:        "X",
		Token:        "tok",
		StartAction:  "s",
		StatusAction: "st",
		Fields:       []plugin.SetupField{{Name: "email", Type: "text"}},
		CodeAction:   "c",
	})
	if err != nil {
		t.Fatalf("render: %v", err)
	}
	for _, want := range []string{
		".btn-spinner",
		`setBusy(btn, true)`,
		`setBusy(btn, false)`,
		`#codeForm { margin-top:`,
	} {
		if !strings.Contains(page, want) {
			t.Errorf("setup page is missing %q", want)
		}
	}
}

// ─── ?action= flow binding ───────────────────────────────────────────

// A credential form whose flow finishes on a browser page (an OAuth
// device-authorization page, for example) must show the user a tappable link
// while it waits — not leave them on the form with no way to continue.
func TestRenderSetupPageShowsDeviceLinkInFormWait(t *testing.T) {
	page, err := renderSetupPage(setupPageData{
		Title:        "tado",
		Token:        "tok",
		StartAction:  "tado.login",
		StatusAction: "tado.status",
		Fields:       []plugin.SetupField{{Name: "email", Type: "text"}},
	})
	if err != nil {
		t.Fatalf("render: %v", err)
	}
	for _, want := range []string{
		`id="addressRow"`,
		`id="addressLink"`,
		`target="_blank"`,
		`function isHttpUrl(value)`,
		`function showAddressLink(url)`,
		`clearAddressLink()`,
		`if (isHttpUrl(st.qr)) showAddressLink(st.qr);`,
		"function loginDone() {\n  show('waiting');",
	} {
		if !strings.Contains(page, want) {
			t.Errorf("setup page is missing form-flow device link behaviour %q", want)
		}
	}
}

// registerLinkPlugin installs a local plugin the way the tuya one
// declares itself: two manifest link actions and a setup block whose
// default pair is the app-link flow. Returns the registered plugin id.
func registerLinkPlugin(t *testing.T, mgr *plugin.Manager) string {
	t.Helper()
	root := t.TempDir()
	pluginDir := filepath.Join(root, "test-links")
	if err := os.MkdirAll(pluginDir, 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	manifest := `{"version":"1.0.0","doimus":{"type":"native",` +
		`"actions":[{"name":"test.applink.start","label":"Refresh link","scope":"plugin"},` +
		`{"name":"test.sharing.start","label":"Link renewable account","scope":"plugin"}],` +
		`"setup":{"start_action":"test.applink.start","status_action":"test.applink.status",` +
		`"prompt":"It takes about a minute.","app_name":"Vendor","app_schemes":["vendor"],` +
		`"steps":["Open the Vendor app.","Scan the code below."]}}}`
	if err := os.WriteFile(filepath.Join(pluginDir, "package.json"), []byte(manifest), 0o644); err != nil {
		t.Fatalf("write package.json: %v", err)
	}
	registered, err := mgr.RegisterLocalPlugins(root)
	if err != nil {
		t.Fatalf("RegisterLocalPlugins: %v", err)
	}
	if registered != 1 {
		t.Fatalf("registered %d plugins; want 1", registered)
	}
	plugins := mgr.GetAll()
	if len(plugins) != 1 {
		t.Fatalf("manager holds %d plugins; want 1", len(plugins))
	}
	return plugins[0].ID
}

// The authorize URL carries the requested flow, so the page the app
// opens renders that flow's QR — not the manifest's default one.
func TestAuthorizeURLCarriesRequestedAction(t *testing.T) {
	mgr := newTestManager(t)
	pluginID := registerLinkPlugin(t, mgr)

	app := fiber.New()
	app.Get("/auth/authorize-url", authorizeURLHandler(newOAuthState(), newSetupTokens(), mgr, slog.New(slog.DiscardHandler)))

	resp := doRequest(t, app, http.MethodGet,
		"/auth/authorize-url?plugin_id="+pluginID+"&action=test.sharing.start", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status: got %d want 200 (%v)", resp.StatusCode, decodeBody(t, resp))
	}
	data, ok := decodeBody(t, resp)["data"].(map[string]any)
	if !ok {
		t.Fatalf("unexpected response shape")
	}
	rawURL, _ := data["url"].(string)
	if !strings.Contains(rawURL, "?action=test.sharing.start") {
		t.Fatalf("setup URL must carry the requested action: %s", rawURL)
	}
}

// An action the plugin never declared must not mint a setup URL.
func TestAuthorizeURLRejectsUnknownAction(t *testing.T) {
	mgr := newTestManager(t)
	pluginID := registerLinkPlugin(t, mgr)

	app := fiber.New()
	app.Get("/auth/authorize-url", authorizeURLHandler(newOAuthState(), newSetupTokens(), mgr, slog.New(slog.DiscardHandler)))

	resp := doRequest(t, app, http.MethodGet,
		"/auth/authorize-url?plugin_id="+pluginID+"&action=test.ghost.start", nil)
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("status: got %d want 400 for an undeclared action", resp.StatusCode)
	}
}

// The page binds the requested flow to the token: its START/STATUS
// constants name the requested pair, derived by the manifest's own
// <base>.start / <base>.status convention.
func TestSetupPageBindsRequestedAction(t *testing.T) {
	mgr := newTestManager(t)
	pluginID := registerLinkPlugin(t, mgr)
	tokens := newSetupTokens()
	token, err := tokens.issue(pluginID)
	if err != nil {
		t.Fatalf("issue: %v", err)
	}

	app := fiber.New()
	app.Get("/api/v1/auth/setup/:token", setupPageHandler(tokens, mgr, slog.New(slog.DiscardHandler)))

	resp := doRequest(t, app, http.MethodGet,
		"/api/v1/auth/setup/"+token+"?action=test.sharing.start", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status: got %d want 200", resp.StatusCode)
	}
	body := respBody(t, resp)
	for _, want := range []string{
		`const START = "test.sharing.start"`,
		`const STATUS = "test.sharing.status"`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("page must bind the requested flow; missing %s", want)
		}
	}
}

// Without ?action= the page renders the manifest's default pair.
func TestSetupPageDefaultsToManifestPair(t *testing.T) {
	mgr := newTestManager(t)
	pluginID := registerLinkPlugin(t, mgr)
	tokens := newSetupTokens()
	token, err := tokens.issue(pluginID)
	if err != nil {
		t.Fatalf("issue: %v", err)
	}

	app := fiber.New()
	app.Get("/api/v1/auth/setup/:token", setupPageHandler(tokens, mgr, slog.New(slog.DiscardHandler)))

	resp := doRequest(t, app, http.MethodGet, "/api/v1/auth/setup/"+token, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status: got %d want 200", resp.StatusCode)
	}
	body := respBody(t, resp)
	for _, want := range []string{
		`const START = "test.applink.start"`,
		`const STATUS = "test.applink.status"`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("page must render the manifest default pair; missing %s", want)
		}
	}
}

// A token bound to one flow authorises exactly that pair. The proxy
// must refuse the manifest's default flow for a sharing-bound token —
// the token is not a general plugin-RPC grant. (The allowed path is
// not exercised: it would run the plugin, which a fixture cannot do.)
func TestSetupActionRejectsUnboundPair(t *testing.T) {
	mgr := newTestManager(t)
	pluginID := registerLinkPlugin(t, mgr)
	tokens := newSetupTokens()
	token, err := tokens.issue(pluginID)
	if err != nil {
		t.Fatalf("issue: %v", err)
	}
	tokens.bindFlow(token, "test.sharing.start", "test.sharing.status")

	app := fiber.New()
	app.Post("/api/v1/auth/setup/:token/action", setupActionHandler(tokens, mgr, slog.New(slog.DiscardHandler)))

	resp := doRequest(t, app, http.MethodPost, "/api/v1/auth/setup/"+token+"/action",
		map[string]any{"action": "test.applink.start", "params": map[string]any{}})
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("status: got %d want 403 (action outside the bound pair)", resp.StatusCode)
	}
}
