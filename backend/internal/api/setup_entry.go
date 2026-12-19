package api

import (
	"html/template"
	"strings"

	"github.com/doimus/backend/config"
	"github.com/gofiber/fiber/v2"
)

// The setup entry page is the "other screen" path. A user whose app opened the
// setup page on their phone cannot scan a QR shown on that same phone, so the
// session also carries a short code: they open the hub on a computer, type the
// code, and the QR appears on a screen the phone can point at.
//
// This mirrors how the flow is delivered elsewhere: Home Assistant renders the
// QR in a desktop browser, tuya-cli prints it in a terminal, and Tuya's own
// QR-login SDK is documented for TVs, tablets and central control panels —
// always a second screen.

func randomSetupCode() (string, error) {
	return config.GeneratePIN()
}

// setupEntryHandler serves the code prompt, and resolves a supplied code by
// redirecting to that session's page.
//
// GET /setup?code=123456
func setupEntryHandler(tokens *setupTokens) fiber.Handler {
	return func(c *fiber.Ctx) error {
		code := strings.ReplaceAll(strings.TrimSpace(c.Query("code")), " ", "")
		if code == "" {
			return renderSetupEntry(c, "", "")
		}
		token, ok := tokens.lookupByCode(code)
		if !ok {
			return renderSetupEntry(c, code, "That code has expired. Get a new one on your phone.")
		}
		return c.Redirect("/api/v1/auth/setup/"+token, fiber.StatusSeeOther)
	}
}

func renderSetupEntry(c *fiber.Ctx, value, errMsg string) error {
	data := struct {
		Value string
		Error string
	}{Value: value, Error: errMsg}
	var buf strings.Builder
	if err := setupEntryTmpl.Execute(&buf, data); err != nil {
		return err
	}
	c.Set(fiber.HeaderContentType, fiber.MIMETextHTMLCharsetUTF8)
	return c.SendString(buf.String())
}

var setupEntryTmpl = template.Must(template.New("setup-entry").Parse(`<!doctype html>
<html lang="en">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1">
<title>Doimus setup</title>
<style>
  :root { color-scheme: dark; }
  * { box-sizing: border-box; }
  body { margin:0; min-height:100vh; display:flex; align-items:center; justify-content:center;
         background:#0b0b0f; color:#f5f5f7; padding:24px 0;
         font:17px/1.55 -apple-system,BlinkMacSystemFont,"Segoe UI",Roboto,sans-serif; }
  main { width:min(92vw,360px); text-align:center; }
  h1 { font-size:24px; margin:0 0 10px; }
  p { color:#a1a1aa; margin:0 0 16px; font-size:15px; }
  input { width:100%; font-size:28px; letter-spacing:.28em; text-align:center; min-height:60px;
          padding:14px; border-radius:14px; border:1px solid #2a2a33; background:#141419;
          color:#f5f5f7; margin-bottom:12px; }
  button { width:100%; font-size:17px; font-weight:600; min-height:56px; padding:16px;
           border-radius:14px; border:0; background:#e11d74; color:#fff; cursor:pointer; }
  .error { color:#ff6b6b; font-size:14px; min-height:18px; }
</style>
</head>
<body>
<main>
  <h1>Continue setup</h1>
  <p>Type the 6-digit code shown on your phone, then scan the code with the Smart Life app.</p>
  <form method="get" action="/setup">
    <input name="code" inputmode="numeric" autocomplete="one-time-code" autofocus placeholder="000000" value="{{.Value}}">
    <button type="submit">Continue</button>
  </form>
  <p class="error">{{.Error}}</p>
</main>
</body>
</html>
`))
