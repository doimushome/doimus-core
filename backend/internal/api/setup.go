package api

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"html/template"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/doimus/backend/internal/plugin"
	"github.com/gofiber/fiber/v2"
	"github.com/skip2/go-qrcode"
)

// setupTokenTTL is how long a setup link stays valid. Long enough to find the
// phone and scan, short enough that a leaked URL is not a standing grant.
const setupTokenTTL = 15 * time.Minute

// setupTokens issues short-lived tokens for the hub's setup page.
//
// The page is opened by the system browser from the mobile app, so it cannot
// carry the app's JWT. A setup token authorises exactly two actions
// (start + status) on one plugin, and nothing else.
type setupTokens struct {
	mu     sync.Mutex
	tokens map[string]setupToken
}

type setupToken struct {
	pluginID  string
	expiresAt time.Time
	// code is a short, human-typable version of the token so a user who opened
	// the page on their phone can continue on a computer (where the QR can be
	// scanned) without transferring a URL.
	code string
	// The (start, status) pair this token drives. The setup page binds
	// them when it loads: the plugin's declared setup flow by default,
	// or the named action flow the app asked for with ?action=. The
	// action proxy and the QR renderer honour the bound pair, so one
	// token still authorises exactly two actions.
	startAction  string
	statusAction string
	// extraActions are additional actions this token may drive (form-mode
	// code step). Empty for the classic QR flow.
	extraActions []string
}

func newSetupTokens() *setupTokens {
	return &setupTokens{tokens: make(map[string]setupToken)}
}

func (s *setupTokens) issue(pluginID string) (string, error) {
	// Callers pass Fiber values that point into the reusable request buffer;
	// the store outlives the request, so own a copy.
	pluginID = strings.Clone(pluginID)
	buf := make([]byte, 24)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	token := hex.EncodeToString(buf)

	code, err := randomSetupCode()
	if err != nil {
		return "", err
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now()
	for k, v := range s.tokens { // opportunistic sweep
		if now.After(v.expiresAt) {
			delete(s.tokens, k)
		}
	}
	// Keep the short code unique among live sessions, or typing it would be
	// ambiguous.
	for attempts := 0; attempts < 10 && s.codeTaken(code); attempts++ {
		code, err = randomSetupCode()
		if err != nil {
			return "", err
		}
	}
	s.tokens[token] = setupToken{pluginID: pluginID, expiresAt: now.Add(setupTokenTTL), code: code}
	return token, nil
}

// codeTaken reports whether a live session already uses this short code.
// Callers must hold s.mu.
func (s *setupTokens) codeTaken(code string) bool {
	for _, v := range s.tokens {
		if v.code == code && time.Now().Before(v.expiresAt) {
			return true
		}
	}
	return false
}

// codeFor returns the short code for a live session, for display on the page.
func (s *setupTokens) codeFor(token string) (string, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	t, ok := s.tokens[token]
	if !ok || time.Now().After(t.expiresAt) {
		return "", false
	}
	return t.code, true
}

// lookupByCode resolves the short code a user typed on another device.
func (s *setupTokens) lookupByCode(code string) (string, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for token, v := range s.tokens {
		if v.code == code && time.Now().Before(v.expiresAt) {
			return token, true
		}
	}
	return "", false
}

func (s *setupTokens) lookup(token string) (string, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	t, ok := s.tokens[token]
	if !ok || time.Now().After(t.expiresAt) {
		return "", false
	}
	return t.pluginID, true
}

// bindFlow records which (start, status) pair a token drives, and
// flowFor reads it back. The setup page binds the pair when it
// loads, so one token still authorises exactly two actions — the
// ones for the flow the user actually started.
func (s *setupTokens) bindFlow(token, startAction, statusAction string) bool {
	// Copy before taking the lock: these strings can point into Fiber's
	// reusable request buffer, and storing them (re-keying the map with token)
	// would let the next request silently rewrite the entry.
	token = strings.Clone(token)
	startAction = strings.Clone(startAction)
	statusAction = strings.Clone(statusAction)
	s.mu.Lock()
	defer s.mu.Unlock()
	t, ok := s.tokens[token]
	if !ok || time.Now().After(t.expiresAt) {
		return false
	}
	t.startAction = startAction
	t.statusAction = statusAction
	s.tokens[token] = t
	return true
}

// flowFor reads the (start, status) pair a token drives, or
// empty strings when no flow has been bound yet.
func (s *setupTokens) flowFor(token string) (string, string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	t, ok := s.tokens[token]
	if !ok || time.Now().After(t.expiresAt) {
		return "", ""
	}
	return t.startAction, t.statusAction
}

// bindExtra records additional actions (a form mode's code step) the token
// may drive, alongside its bound (start, status) pair.
func (s *setupTokens) bindExtra(token string, actions []string) bool {
	// Own copies: see bindFlow.
	token = strings.Clone(token)
	actions = slices.Clone(actions)
	for i := range actions {
		actions[i] = strings.Clone(actions[i])
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	t, ok := s.tokens[token]
	if !ok || time.Now().After(t.expiresAt) {
		return false
	}
	t.extraActions = append([]string(nil), actions...)
	s.tokens[token] = t
	return true
}

// extraFor reads the extra actions a token may drive.
func (s *setupTokens) extraFor(token string) []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	t, ok := s.tokens[token]
	if !ok || time.Now().After(t.expiresAt) {
		return nil
	}
	return append([]string(nil), t.extraActions...)
}

// SetupURL builds the URL the app should open for a plugin with a setup flow.
func SetupURL(tokens *setupTokens, pluginID, host string) (string, error) {
	token, err := tokens.issue(pluginID)
	if err != nil {
		return "", err
	}
	return "http://" + host + "/api/v1/auth/setup/" + token, nil
}

// actionErrorResponse maps a plugin action failure onto HTTP: a plugin that
// refused (bad input, unknown action) is a 502 carrying its message, and a
// plugin that never answered is a 504.
func actionErrorResponse(c *fiber.Ctx, log *slog.Logger, err error) error {
	var actionErr *plugin.ActionError
	if errors.As(err, &actionErr) {
		return c.Status(fiber.StatusBadGateway).JSON(apiResponse{Error: &actionErr.Message})
	}
	if errors.Is(err, plugin.ErrActionTimeout) {
		msg := "plugin did not answer the action"
		return c.Status(fiber.StatusGatewayTimeout).JSON(apiResponse{Error: &msg})
	}
	return serverError(c, log, err)
}

// requestedFlow resolves a `?action=` request against the actions a
// plugin declares in its manifest. The status action follows the
// manifest's own naming convention — every link action is
// "<base>.start" and its poll is "<base>.status"
// (tuya.applink.start/tuya.applink.status, tuya.sharing.start/
// tuya.sharing.status) — so the pair is derived rather than declared
// twice. ok is false when the plugin declares no such action, which
// keeps a token from being bound to a flow that does not exist.
func requestedFlow(mgr *plugin.Manager, pluginID, action string) (string, string, bool) {
	if action == "" {
		return "", "", false
	}
	actions, err := mgr.GetPluginManifestActions(pluginID)
	if err != nil {
		return "", "", false
	}
	for _, a := range actions {
		if a.Name == action {
			return action, strings.TrimSuffix(action, ".start") + ".status", true
		}
	}
	return "", "", false
}

// resolvePluginSetup returns a plugin's setup flow: the manifest's doimus.setup
// block, or the reusable web_login schema field when the manifest declares none.
func resolvePluginSetup(mgr *plugin.Manager, pluginID string) (*plugin.PluginSetup, error) {
	setup, err := mgr.GetPluginSetup(pluginID)
	if err == nil {
		return setup, nil
	}
	if flow, ferr := mgr.WebLoginFlow(pluginID); ferr == nil && flow != nil {
		return flow, nil
	}
	return nil, err
}

// setupPageHandler serves the setup page itself.
// GET /api/v1/auth/setup/:token[?action=<name>]
func setupPageHandler(tokens *setupTokens, mgr *plugin.Manager, log *slog.Logger) fiber.Handler {
	return func(c *fiber.Ctx) error {
		token := c.Params("token")
		pluginID, ok := tokens.lookup(token)
		if !ok {
			return c.Status(fiber.StatusUnauthorized).
				SendString("This setup link has expired. Open the plugin in the app and try again.")
		}

		setup, err := resolvePluginSetup(mgr, pluginID)
		if err != nil {
			return c.Status(fiber.StatusNotFound).
				SendString("This plugin has no setup flow. Configure it in the app instead.")
		}

		// The app can ask for a specific flow with ?action= — e.g. the
		// renewable sharing link rather than the manifest's default
		// setup flow. The pair is bound to the token here, so the
		// action proxy and the QR renderer below honour it too: one
		// token still authorises exactly two actions, the ones for the
		// flow the user actually started.
		startAction, statusAction := setup.StartAction, setup.StatusAction
		if action := strings.TrimSpace(c.Query("action")); action != "" {
			start, status, valid := requestedFlow(mgr, pluginID, action)
			if !valid {
				return c.Status(fiber.StatusBadRequest).
					SendString("This plugin declares no setup action \"" + action + "\".")
			}
			// A flow that declares its own pair (a web_login field's action and
			// statusAction) keeps it when the app names that same action. The
			// "<base>.start" / "<base>.status" convention only fits the link
			// flows, and deriving it here would point the page at an action
			// the plugin does not have (e.g. "roborock.login.status").
			if action == setup.StartAction {
				status = setup.StatusAction
			}
			startAction, statusAction = start, status
			tokens.bindFlow(token, startAction, statusAction)
		}

		title := pluginID
		if p, err := mgr.GetByID(pluginID); err == nil && p.DisplayName != "" {
			title = p.DisplayName
		}

		// Form mode: the page also drives the code action, so bind it as an
		// extra action the token may call.
		if setup.CodeAction != "" {
			tokens.bindExtra(token, []string{setup.CodeAction})
		}

		code, _ := tokens.codeFor(token)
		data := setupPageData{
			Title:        title,
			Prompt:       setup.Prompt,
			Param:        setup.Param,
			ParamLabel:   setup.ParamLabel,
			Token:        token,
			StartAction:  startAction,
			StatusAction: statusAction,
			AppName:      setup.AppName,
			AppSchemes:   setup.AppSchemes,
			Steps:        setup.Steps,
			Fields:       setup.Fields,
			CodeAction:   setup.CodeAction,
			SubmitLabel:  setup.SubmitLabel,
		}
		data.Code = code
		data.Host = c.Hostname()
		page, err := renderSetupPage(data)
		if err != nil {
			log.Error("render setup page", "error", err)
			return serverError(c, log, err)
		}
		c.Set(fiber.HeaderContentType, fiber.MIMETextHTMLCharsetUTF8)
		return c.SendString(page)
	}
}

// setupActionHandler proxies the two actions the setup flow declared.
// POST /api/v1/auth/setup/:token/action  {"action":"...","params":{...}}
func setupActionHandler(tokens *setupTokens, mgr *plugin.Manager, log *slog.Logger) fiber.Handler {
	return func(c *fiber.Ctx) error {
		token := c.Params("token")
		pluginID, valid := tokens.lookup(token)
		if !valid {
			return c.Status(fiber.StatusUnauthorized).JSON(fiber.Map{"error": "setup link expired"})
		}

		setup, err := resolvePluginSetup(mgr, pluginID)
		if err != nil {
			return notFound(c, "plugin has no setup flow")
		}

		var req struct {
			Action string         `json:"action"`
			Params map[string]any `json:"params"`
		}
		if err := c.BodyParser(&req); err != nil {
			return badRequest(c, "invalid request body")
		}
		// The token is deliberately not a general plugin-RPC grant. It
		// authorises the pair bound when the page loaded (?action=), or
		// the manifest's default pair when it was never bound.
		startAction, statusAction := tokens.flowFor(token)
		if startAction == "" {
			startAction, statusAction = setup.StartAction, setup.StatusAction
		}
		allowed := req.Action == startAction || req.Action == statusAction
		if !allowed {
			for _, extra := range tokens.extraFor(token) {
				if req.Action == extra {
					allowed = true
					break
				}
			}
		}
		if !allowed {
			return c.Status(fiber.StatusForbidden).JSON(fiber.Map{
				"error": "action not allowed for this setup flow",
			})
		}

		result, err := mgr.Action(pluginID, req.Action, req.Params)
		if err != nil {
			return actionErrorResponse(c, log, err)
		}
		if len(result) == 0 {
			return ok(c, fiber.Map{})
		}
		return ok(c, fiber.Map{"result": json.RawMessage(result)})
	}
}

// setupQRHandler renders whatever QR payload the status action is currently
// reporting. The hub owns rendering so the browser needs no QR library and
// nothing is fetched from a third party.
// GET /api/v1/auth/setup/:token/qr.png
func setupQRHandler(tokens *setupTokens, mgr *plugin.Manager, log *slog.Logger) fiber.Handler {
	return func(c *fiber.Ctx) error {
		token := c.Params("token")
		pluginID, ok := tokens.lookup(token)
		if !ok {
			return c.Status(fiber.StatusUnauthorized).SendString("setup link expired")
		}

		setup, err := resolvePluginSetup(mgr, pluginID)
		if err != nil {
			return notFound(c, "plugin has no setup flow")
		}

		// The QR belongs to the flow the page bound (?action=); the
		// manifest's default status action only until then.
		statusAction, _ := tokens.flowFor(token)
		if statusAction == "" {
			statusAction = setup.StatusAction
		}
		raw, err := mgr.Action(pluginID, statusAction, nil)
		if err != nil {
			return actionErrorResponse(c, log, err)
		}

		var status struct {
			QR string `json:"qr"`
		}
		if err := json.Unmarshal(raw, &status); err != nil {
			return badRequest(c, "plugin returned an unreadable status")
		}
		if status.QR == "" {
			return c.Status(fiber.StatusNotFound).SendString("there is no code to show right now")
		}

		png, err := qrcode.Encode(status.QR, qrcode.Medium, 320)
		if err != nil {
			return serverError(c, log, err)
		}
		c.Set(fiber.HeaderContentType, "image/png")
		c.Set(fiber.HeaderCacheControl, "no-store")
		return c.Send(png)
	}
}

type setupPageData struct {
	Title        string
	Prompt       string
	Param        string
	ParamLabel   string
	Token        string
	StartAction  string
	StatusAction string
	AppName      string
	AppSchemes   []string
	Steps        []string
	// Form mode (Fields non-empty): a credential form posts to StartAction;
	// a needsCode result reveals the code field posting to CodeAction.
	Fields      []plugin.SetupField
	CodeAction  string
	SubmitLabel string
	// Host + Code let a phone-only user continue on a computer: open
	// http://<Host>/setup and type Code.
	Host string
	Code string
	// Derived in renderSetupPage.
	NeedsParam bool   // true when the start action needs a value first
	Heading    string // "Connect your <App> account"
	AppPhrase  string // "the <App> app" (or "the app")
}

// renderSetupPage derives the presentation fields and executes the template.
// A setup flow that declares no Param needs no input, so the page skips the
// form and starts the link on its own.
func renderSetupPage(data setupPageData) (string, error) {
	if name := strings.TrimSpace(data.AppName); name != "" {
		data.Heading = "Connect your " + name + " account"
		data.AppPhrase = "the " + name + " app"
	} else {
		data.Heading = "Connect your account"
		data.AppPhrase = "the app"
	}
	data.NeedsParam = strings.TrimSpace(data.Param) != ""
	if data.NeedsParam && data.ParamLabel == "" {
		data.ParamLabel = "Code"
	}
	var buf strings.Builder
	if err := setupPageTmpl.Execute(&buf, data); err != nil {
		return "", err
	}
	return buf.String(), nil
}

var setupPageTmpl = template.Must(template.New("setup").Parse(`<!doctype html>
<html lang="en">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1">
<title>{{.Title}} — Doimus setup</title>
<style>
  :root { color-scheme: dark; }
  * { box-sizing: border-box; }
  body { margin:0; min-height:100vh; display:flex; align-items:center; justify-content:center;
         background:#0b0b0f; color:#f5f5f7; padding:24px 0;
         font:17px/1.55 -apple-system,BlinkMacSystemFont,"Segoe UI",Roboto,sans-serif; }
  main { width:min(92vw,360px); text-align:center; }
  h1 { font-size:24px; line-height:1.3; margin:0 0 10px; }
  h2 { font-size:20px; line-height:1.3; margin:0 0 12px; }
  #blurb { color:#a1a1aa; font-size:15px; margin:0 0 22px; }
  button { width:100%; font-size:17px; font-weight:600; padding:16px; min-height:56px;
           border-radius:14px; border:0; background:#e11d74; color:#fff; cursor:pointer; }
  button:disabled { opacity:.55; }
  .btn-spinner { display:inline-block; width:18px; height:18px; margin-right:10px; vertical-align:-3px;
                 border-radius:50%; border:2.5px solid rgba(255,255,255,.35); border-top-color:#fff;
                 animation:spin .9s linear infinite; }
  #codeForm { margin-top:28px; }
  input { width:100%; font-size:18px; padding:15px; border-radius:14px;
          border:1px solid #2a2a33; background:#141419; color:#f5f5f7; margin-bottom:12px; }
  .quiet { margin:18px 0 0; font-size:15px; }
  .quiet a { color:#e11d74; cursor:pointer; text-decoration:underline; }
  #addressRow { margin:14px 0 0; }
  #addressLink { color:#e11d74; word-break:break-all; }
  .hint { color:#a1a1aa; font-size:15px; line-height:1.5; margin:12px 0 0; }
  .hint strong { color:#f5f5f7; font-weight:600; }
  #qrimg { width:min(78vw,300px); height:auto; aspect-ratio:1; background:#fff;
           border-radius:16px; padding:12px; margin:18px auto 0; display:block; }
  ol { text-align:left; margin:18px 0 0; padding-left:22px; }
  ol li { margin:0 0 10px; color:#f5f5f7; }
  .codebox { margin:20px 0 0; padding:16px; border-radius:14px; background:#141419;
             border:1px solid #2a2a33; text-align:left; }
  .code { font-size:32px; letter-spacing:.3em; font-weight:600; color:#fff; margin:6px 0 0; text-align:center; }
  .spinner { width:34px; height:34px; margin:6px auto 0; border-radius:50%;
             border:3px solid #2a2a33; border-top-color:#e11d74; animation:spin 1s linear infinite; }
  @keyframes spin { to { transform:rotate(360deg); } }
  @media (prefers-reduced-motion: reduce) { .spinner, .btn-spinner { animation:none; } }
  .check { font-size:44px; line-height:1; color:#3ddc97; margin:4px 0 10px; }
  .muted { color:#a1a1aa; font-size:15px; margin:14px 0 0; }
</style>
</head>
<body>
<main>
  <h1>{{.Heading}}</h1>
  <p id="blurb">{{.Prompt}}</p>

  <section id="start">
{{if .Fields}}
    <form id="loginForm">
{{range .Fields}}      <label for="f-{{.Name}}">{{if .Label}}{{.Label}}{{else}}{{.Name}}{{end}}</label>
      <input id="f-{{.Name}}" name="{{.Name}}" type="{{if eq .Type "password"}}password{{else}}text{{end}}" autocapitalize="none" autocorrect="off" spellcheck="false"{{if .Autocomplete}} autocomplete="{{.Autocomplete}}"{{end}}{{if .Placeholder}} placeholder="{{.Placeholder}}"{{end}}>
{{end}}      <button id="loginGo" type="submit">{{if .SubmitLabel}}{{.SubmitLabel}}{{else}}Sign in{{end}}</button>
    </form>
    <form id="codeForm" hidden>
      <label for="f-code">Two-step code</label>
      <input id="f-code" name="code" type="text" inputmode="numeric" autocomplete="one-time-code" autocapitalize="none" autocorrect="off" spellcheck="false">
      <button id="codeGo" type="submit">{{if .SubmitLabel}}{{.SubmitLabel}}{{else}}Sign in{{end}}</button>
    </form>
    <p id="loginHint" class="hint"></p>
    <p class="muted">Your password is used only to sign in and is never saved on this hub.</p>
{{else if .NeedsParam}}
    <form id="form">
      <input id="code" autocomplete="off" autocapitalize="none" autocorrect="off" spellcheck="false" placeholder="{{.ParamLabel}}">
      <button id="go" type="submit">Continue</button>
    </form>
{{else}}
    <button id="open" type="button" disabled>Open {{.AppPhrase}}</button>
{{end}}
{{if not .Fields}}    <p class="quiet"><a id="toQr">Or use a QR code instead</a></p>{{end}}
  </section>

  <section id="waiting" hidden>
    <div class="spinner"></div>
    <p class="hint" style="text-align:center">Waiting for you in {{.AppPhrase}}</p>
    <p class="hint" style="text-align:center">Finish the steps there. Keep this page open.</p>
    <p id="addressRow" class="hint" style="text-align:center" hidden>
      <span>Open this address to finish signing in:</span>
      <a id="addressLink" target="_blank" rel="noopener"></a>
    </p>
    <div id="stuck" hidden>
      <p class="hint" style="text-align:center">Nothing happened?</p>
      <button id="openAgain" type="button">Open {{.AppPhrase}} again</button>
      <p class="quiet"><a id="toQr2">Or use a QR code instead</a></p>
    </div>
  </section>

  <section id="qr" hidden>
    <h2>Scan this code in {{.AppPhrase}}</h2>
{{if .Steps}}
    <ol>
{{range .Steps}}      <li>{{.}}</li>
{{end}}    </ol>
{{end}}
    <img id="qrimg" alt="Code to scan">
    <p class="hint">Use the app's scanner, not your phone camera.</p>
    <div class="codebox">
      <p class="hint" style="margin:0"><strong>Reading this on your phone?</strong></p>
      <p class="hint">You cannot scan your own screen. Open this on a computer instead, then type the code below.</p>
      <p class="hint">Open: http://{{.Host}}/setup</p>
      <p class="hint" style="margin-bottom:0">Type this code:</p>
      <p class="code">{{.Code}}</p>
    </div>
    <p class="quiet"><a id="toOpen">Open {{.AppPhrase}} instead</a></p>
  </section>

  <section id="done" hidden>
    <div class="check">&#10003;</div>
    <h2 id="doneTitle">All set</h2>
    <p id="doneBody" class="hint" style="text-align:center"></p>
    <p class="muted">You can close this page.</p>
  </section>

  <section id="failed" hidden>
    <h2 id="failTitle">Something went wrong</h2>
    <p id="failBody" class="hint" style="text-align:center"></p>
    <button id="tryAgain" type="button" style="margin-top:18px">Try again</button>
  </section>
</main>
<script>
const TOKEN = {{.Token}};
const START = {{.StartAction}};
const STATUS = {{.StatusAction}};
const PARAM = {{.Param}};
const NEEDS_PARAM = {{.NeedsParam}};
const CODE_ACTION = {{.CodeAction}};
const HAS_FIELDS = {{if .Fields}}true{{else}}false{{end}};
const SCHEMES = {{.AppSchemes}} || [];
const QR_SRC = '/api/v1/auth/setup/' + TOKEN + '/qr.png';

const sections = {
  start: document.getElementById('start'),
  waiting: document.getElementById('waiting'),
  qr: document.getElementById('qr'),
  done: document.getElementById('done'),
  failed: document.getElementById('failed')
};
const blurb = document.getElementById('blurb');
const openBtn = document.getElementById('open');
const openAgain = document.getElementById('openAgain');
const form = document.getElementById('form');
const codeEl = document.getElementById('code');
const goBtn = document.getElementById('go');
const qrImg = document.getElementById('qrimg');
const stuck = document.getElementById('stuck');
const doneBody = document.getElementById('doneBody');
const failTitle = document.getElementById('failTitle');
const failBody = document.getElementById('failBody');
const addressRow = document.getElementById('addressRow');
const addressLink = document.getElementById('addressLink');

let poll = null;
let pollInFlight = false;
let payload = null;
let stuckTimer = null;
let qrLoaded = false;

function show(name) {
  Object.keys(sections).forEach(function (k) { sections[k].hidden = (k !== name); });
  blurb.hidden = (name !== 'start');
}

function stopTimers() {
  if (poll) { clearInterval(poll); poll = null; }
  if (stuckTimer) { clearTimeout(stuckTimer); stuckTimer = null; }
}

async function call(action, params) {
  const res = await fetch('/api/v1/auth/setup/' + TOKEN + '/action', {
    method: 'POST',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify({ action: action, params: params || {} }),
  });
  const body = await res.json().catch(function () { return {}; });
  if (!res.ok) {
    const err = new Error(body.error || ('HTTP ' + res.status));
    err.status = res.status;
    throw err;
  }
  return body.data && body.data.result;
}

// The payload is "<scheme>--<path>" (e.g. "tuyaSmart--qrLogin?token=...");
// each configured scheme turns it into "<scheme>://<path>".
function deepUrl(scheme) {
  if (!payload) return null;
  const i = payload.indexOf('--');
  const path = i >= 0 ? payload.slice(i + 2) : payload;
  return scheme + '://' + path;
}

// Hand the code straight to the vendor app; the QR below stays as the fallback
// in case the app never opens.
function openApp() {
  if (!payload || !SCHEMES.length) return;
  show('waiting');
  if (stuckTimer) clearTimeout(stuckTimer);
  stuckTimer = setTimeout(function () { stuck.hidden = false; }, 20000);
  location.href = deepUrl(SCHEMES[0]);
  if (SCHEMES.length > 1) {
    setTimeout(function () { location.href = deepUrl(SCHEMES[1]); }, 1200);
  }
}

function showQr() {
  if (!qrLoaded) { qrImg.src = QR_SRC + '?_=' + Date.now(); qrLoaded = true; }
  show('qr');
}

function isHttpUrl(value) {
  return typeof value === 'string' && /^https?:\/\//i.test(value);
}

function clearAddressLink() {
  if (!addressRow || !addressLink) return;
  addressRow.hidden = true;
  addressLink.removeAttribute('href');
  addressLink.textContent = '';
}

function showAddressLink(url) {
  if (!addressRow || !addressLink) return;
  addressLink.href = url;
  addressLink.textContent = url;
  addressRow.hidden = false;
}

function showStart() {
  show('start');
  if (openBtn) openBtn.disabled = false;
}

function showDone(count) {
  stopTimers();
  if (count > 1) doneBody.textContent = 'We found ' + count + ' devices.';
  else if (count === 1) doneBody.textContent = 'We found 1 device.';
  else doneBody.textContent = 'We did not find any devices yet. Check the Doimus app, or try again.';
  show('done');
}

function showFailed(title, body) {
  stopTimers();
  failTitle.textContent = title;
  failBody.textContent = body;
  show('failed');
}

async function pollStatus() {
  if (pollInFlight) return;
  pollInFlight = true;
  let st;
  try {
    st = await call(STATUS, {});
  } catch (e) {
    pollInFlight = false;
    if (e && e.status >= 400 && e.status < 500 && e.status !== 429) {
      showFailed(e.status === 401 ? 'Setup link expired' : 'Could not check setup',
        e.message || 'Open the plugin in the app and try again.');
    }
    return;
  }
  pollInFlight = false;
  if (!st) return;
  if (st.qr) payload = st.qr;
  // A device/browser authorization flow hands the user a URL (e.g. tado's
  // device page) rather than waiting in a vendor app. Show it as a tappable
  // link on the waiting screen; link-app QR payloads ("<scheme>--<path>") are
  // not URLs and keep the existing QR path.
  if (isHttpUrl(st.qr)) showAddressLink(st.qr);
  if (st.state === 'linked') { showDone(st.deviceCount || 0); return; }
  if (st.state === 'timeout') {
    showFailed('This code has timed out', 'Nothing changed in your account. Please try again.');
    return;
  }
  if (st.state === 'error') {
    showFailed('Something went wrong', st.error || 'Nothing changed in your account.');
  }
}

async function start(params, onSuccess) {
  payload = null;
  qrLoaded = false;
  clearAddressLink();
  if (qrImg) qrImg.removeAttribute('src');
  try {
    const res = await call(START, params);
    if (res && res.qr) payload = res.qr;
    if (!poll) poll = setInterval(pollStatus, 2000);
    onSuccess();
  } catch (e) {
    showFailed('Could not start setup',
      e && e.message ? e.message : 'Please try again.');
  }
}

openBtn && openBtn.addEventListener('click', openApp);
openAgain.addEventListener('click', openApp);
var toQrEl = document.getElementById('toQr');
if (toQrEl) toQrEl.addEventListener('click', showQr);
var toQr2El = document.getElementById('toQr2');
if (toQr2El) toQr2El.addEventListener('click', showQr);
var toOpenEl = document.getElementById('toOpen');
if (toOpenEl) toOpenEl.addEventListener('click', openApp);

document.getElementById('tryAgain').addEventListener('click', function () {
  stuck.hidden = true;
  if (NEEDS_PARAM) {
    show('start');
    if (goBtn) goBtn.disabled = false;
    return;
  }
  start({}, showStart);
});

if (form) {
  form.addEventListener('submit', function (ev) {
    ev.preventDefault();
    goBtn.disabled = true;
    const params = {};
    params[PARAM] = codeEl.value.trim();
    start(params, showQr);
  });
}

// Form mode: credential form -> StartAction; needsCode -> reveal code form
// -> CodeAction; success -> the status poll shows done.
function formValues(formEl) {
  var out = {};
  var spec = {{.Fields}};
  (spec || []).forEach(function (f) {
    var el = document.getElementById('f-' + f.name);
    if (el) out[f.name] = el.value;
  });
  return out;
}
function loginDone() {
  show('waiting');
  if (!poll) poll = setInterval(pollStatus, 2000);
  pollStatus();
}
// Show an in-button spinner while the sign-in request is in flight.
function setBusy(btn, busy) {
  if (!btn) return;
  btn.disabled = busy;
  var sp = btn.querySelector('.btn-spinner');
  if (busy && !sp) {
    sp = document.createElement('span');
    sp.className = 'btn-spinner';
    sp.setAttribute('aria-hidden', 'true');
    btn.insertBefore(sp, btn.firstChild);
  } else if (!busy && sp) {
    sp.remove();
  }
}
var loginForm = document.getElementById('loginForm');
if (loginForm) {
  loginForm.addEventListener('submit', async function (ev) {
    ev.preventDefault();
    var btn = document.getElementById('loginGo');
    var hint = document.getElementById('loginHint');
    setBusy(btn, true);
    hint.textContent = '';
    try {
      var res = await call(START, formValues(loginForm));
      if (res && res.needsCode) {
        hint.textContent = res.message || 'Enter the two-step code Ring sent you.';
        document.getElementById('codeForm').hidden = false;
        document.getElementById('f-code').focus();
      } else if (res && res.ok === false) {
        hint.textContent = res.message || 'Sign-in failed. Please try again.';
      } else {
        loginDone();
      }
    } catch (e) {
      hint.textContent = e && e.message ? e.message : 'Could not sign in. Please try again.';
    }
    setBusy(btn, false);
  });
}
var codeForm = document.getElementById('codeForm');
if (codeForm) {
  codeForm.addEventListener('submit', async function (ev) {
    ev.preventDefault();
    var btn = document.getElementById('codeGo');
    var hint = document.getElementById('loginHint');
    setBusy(btn, true);
    hint.textContent = '';
    try {
      var res = await call(CODE_ACTION, { code: document.getElementById('f-code').value.trim() });
      if (res && res.needsCode) {
        hint.textContent = res.message || 'Invalid code. Please try again.';
      } else if (res && res.ok === false) {
        hint.textContent = res.message || 'Sign-in failed. Please try again.';
      } else {
        loginDone();
      }
    } catch (e) {
      hint.textContent = e && e.message ? e.message : 'Could not sign in. Please try again.';
    }
    setBusy(btn, false);
  });
}

// The user leaves this tab for the vendor app, which throttles timers; poll
// immediately when they come back so a finished link is picked up at once.
document.addEventListener('visibilitychange', function () {
  if (!document.hidden && poll) pollStatus();
});

if (HAS_FIELDS || NEEDS_PARAM) {
  show('start');
} else {
  start({}, showStart);
}
</script>
</body>
</html>
`))
