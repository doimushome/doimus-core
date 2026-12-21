package api

import (
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/doimus/backend/internal/plugin"
	ws "github.com/fasthttp/websocket"
	"github.com/gofiber/fiber/v2"
)

func webTestTarget(port int, err error) webTargetFunc {
	return func(packageName string) (int, error) {
		if packageName != "doimus-demo" {
			return 0, plugin.ErrPluginWebNotConfigured
		}
		return port, err
	}
}

func serverPort(t *testing.T, rawURL string) int {
	t.Helper()
	u, err := url.Parse(rawURL)
	if err != nil {
		t.Fatalf("parse upstream URL: %v", err)
	}
	port, err := strconv.Atoi(u.Port())
	if err != nil {
		t.Fatalf("parse upstream port: %v", err)
	}
	return port
}

func TestPluginWebProxyHTTP(t *testing.T) {
	log := slog.New(slog.DiscardHandler)
	var gotHost, gotCookie, gotPrefix, gotAuth, gotProto, gotPath, gotQuery string
	var gotBody string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotHost = r.Host
		gotCookie = r.Header.Get("Cookie")
		gotPrefix = r.Header.Get("X-Forwarded-Prefix")
		gotAuth = r.Header.Get("Authorization")
		gotProto = r.Header.Get("X-Forwarded-Proto")
		gotPath = r.URL.Path
		gotQuery = r.URL.RawQuery
		b, _ := io.ReadAll(r.Body)
		gotBody = string(b)
		w.Header().Set("Set-Cookie", "dm_session=abc; Path=/web/doimus-demo")
		w.Header().Set("X-Plugin-Reply", "yes")
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer upstream.Close()
	target := webTestTarget(serverPort(t, upstream.URL), nil)

	app := fiber.New()
	app.Get("/web/:package", pluginWebRedirectHandler(target))
	app.All("/web/:package/*", pluginWebProxyHandler(target, log))

	req := httptest.NewRequest(http.MethodPost, "/web/doimus-demo/api/echo?x=1", strings.NewReader(`{"a":1}`))
	req.Host = "hub.local:8765"
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Origin", "http://hub.local:8765")
	req.Header.Set("Cookie", "dm_session=abc")
	req.Header.Set("Authorization", "Bearer secret")
	resp, err := app.Test(req, 5000)
	if err != nil {
		t.Fatalf("app.Test: %v", err)
	}
	defer resp.Body.Close()
	body := respBody(t, resp)
	if resp.StatusCode != http.StatusOK || body != `{"ok":true}` {
		t.Fatalf("response = %d %q", resp.StatusCode, body)
	}
	if gotPath != "/api/echo" || gotQuery != "x=1" {
		t.Fatalf("upstream path/query = %q ? %q", gotPath, gotQuery)
	}
	if gotHost != "hub.local:8765" {
		t.Fatalf("upstream Host = %q", gotHost)
	}
	if gotCookie != "dm_session=abc" {
		t.Fatalf("upstream Cookie = %q", gotCookie)
	}
	if gotPrefix != "/web/doimus-demo" {
		t.Fatalf("X-Forwarded-Prefix = %q", gotPrefix)
	}
	if gotProto != "http" {
		t.Fatalf("X-Forwarded-Proto = %q", gotProto)
	}
	if gotBody != `{"a":1}` {
		t.Fatalf("upstream body = %q", gotBody)
	}
	if gotAuth != "" {
		t.Fatalf("Authorization must not be forwarded, got %q", gotAuth)
	}
	if resp.Header.Get("X-Plugin-Reply") != "yes" {
		t.Fatalf("upstream header not copied: %v", resp.Header)
	}
	if got := resp.Header.Get("Set-Cookie"); !strings.Contains(got, "dm_session=abc") || !strings.Contains(got, "Path=/web/doimus-demo") {
		t.Fatalf("Set-Cookie = %q", got)
	}

	req = httptest.NewRequest(http.MethodGet, "/web/doimus-demo", nil)
	req.Host = "hub.local:8765"
	resp, err = app.Test(req, 5000)
	if err != nil {
		t.Fatalf("redirect app.Test: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusPermanentRedirect || resp.Header.Get("Location") != "/web/doimus-demo/" {
		t.Fatalf("redirect = %d %q", resp.StatusCode, resp.Header.Get("Location"))
	}

	req = httptest.NewRequest(http.MethodGet, "/web/other/", nil)
	resp, err = app.Test(req, 5000)
	if err != nil {
		t.Fatalf("missing app.Test: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("missing plugin = %d, want 404", resp.StatusCode)
	}

	notRunning := pluginWebProxyHandler(webTestTarget(serverPort(t, upstream.URL), plugin.ErrPluginWebUnavailable), log)
	app2 := fiber.New()
	app2.All("/web/:package/*", notRunning)
	req = httptest.NewRequest(http.MethodGet, "/web/doimus-demo/", nil)
	resp, err = app2.Test(req, 5000)
	if err != nil {
		t.Fatalf("unavailable app.Test: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("stopped plugin = %d, want 503", resp.StatusCode)
	}
}

func TestPluginWebProxyStreamsChunkedResponses(t *testing.T) {
	log := slog.New(slog.DiscardHandler)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "multipart/x-mixed-replace; boundary=frame")
		w.WriteHeader(http.StatusOK)
		flusher, _ := w.(http.Flusher)
		_, _ = w.Write([]byte("frame-one"))
		if flusher != nil {
			flusher.Flush()
		}
		_, _ = w.Write([]byte("frame-two"))
		if flusher != nil {
			flusher.Flush()
		}
	}))
	defer upstream.Close()
	app := fiber.New()
	app.All("/web/:package/*", pluginWebProxyHandler(webTestTarget(serverPort(t, upstream.URL), nil), log))
	req := httptest.NewRequest(http.MethodGet, "/web/doimus-demo/stream", nil)
	resp, err := app.Test(req, 5000)
	if err != nil {
		t.Fatalf("app.Test: %v", err)
	}
	defer resp.Body.Close()
	body := respBody(t, resp)
	if resp.StatusCode != http.StatusOK || body != "frame-oneframe-two" {
		t.Fatalf("stream response = %d %q", resp.StatusCode, body)
	}
	if ct := resp.Header.Get("Content-Type"); !strings.HasPrefix(ct, "multipart/x-mixed-replace") {
		t.Fatalf("content-type = %q", ct)
	}
}

func TestPluginWebProxyWebSocket(t *testing.T) {
	log := slog.New(slog.DiscardHandler)
	upgrader := ws.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
	var gotCookie string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/ws" {
			http.NotFound(w, r)
			return
		}
		gotCookie = r.Header.Get("Cookie")
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()
		for {
			mt, data, err := conn.ReadMessage()
			if err != nil {
				return
			}
			if err := conn.WriteMessage(mt, append([]byte("echo:"), data...)); err != nil {
				return
			}
		}
	}))
	defer upstream.Close()
	port := serverPort(t, upstream.URL)
	target := func(packageName string) (int, error) {
		if packageName != "doimus-demo" {
			return 0, plugin.ErrPluginWebNotConfigured
		}
		return port, nil
	}

	app := fiber.New()
	app.Get("/web/:package", pluginWebRedirectHandler(target))
	app.Get("/web/:package/ws", pluginWebWSHandler(target, log))
	app.All("/web/:package/*", pluginWebProxyHandler(target, log))
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	go func() { _ = app.Listener(ln) }()
	defer func() { _ = app.Shutdown() }()

	header := http.Header{}
	header.Set("Cookie", "dm_session=abc")
	conn, _, err := ws.DefaultDialer.Dial("ws://"+ln.Addr().String()+"/web/doimus-demo/ws", header)
	if err != nil {
		t.Fatalf("dial proxy ws: %v", err)
	}
	defer conn.Close()
	if err := conn.WriteMessage(ws.TextMessage, []byte("hello")); err != nil {
		t.Fatalf("write: %v", err)
	}
	_ = conn.SetReadDeadline(time.Now().Add(3 * time.Second))
	mt, data, err := conn.ReadMessage()
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	if mt != ws.TextMessage || string(data) != "echo:hello" {
		t.Fatalf("relayed message = %d %q", mt, string(data))
	}
	if gotCookie != "dm_session=abc" {
		t.Fatalf("upstream websocket Cookie = %q", gotCookie)
	}

	bad, _, err := ws.DefaultDialer.Dial("ws://"+ln.Addr().String()+"/web/other/ws", nil)
	if err == nil {
		bad.Close()
		t.Fatal("unknown plugin websocket should be rejected")
	}
}
