package api

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/doimus/backend/internal/plugin"
	ws "github.com/fasthttp/websocket"
	"github.com/gofiber/fiber/v2"
	fiberws "github.com/gofiber/websocket/v2"
)

type webTargetFunc func(packageName string) (int, error)

var pluginWebTransport = &http.Transport{
	Proxy:                 nil,
	DialContext:           (&net.Dialer{Timeout: 5 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
	ResponseHeaderTimeout: 15 * time.Second,
	DisableCompression:    true,
	MaxIdleConnsPerHost:   4,
}

var pluginWebClient = &http.Client{
	Transport: pluginWebTransport,
	CheckRedirect: func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	},
}

func registerPluginWebRoutes(app *fiber.App, mgr *plugin.Manager, log *slog.Logger) {
	target := func(packageName string) (int, error) { return mgr.WebTarget(packageName) }
	proxy := pluginWebProxyHandler(target, log)
	redirect := pluginWebRedirectHandler(target)
	// Fiber's default non-strict routing matches /web/:package for both the
	// slashless and trailing-slash forms; only the slashless one redirects.
	app.Get("/web/:package", func(c *fiber.Ctx) error {
		if strings.HasSuffix(c.Path(), "/") {
			return proxy(c)
		}
		return redirect(c)
	})
	app.Get("/web/:package/ws", pluginWebWSHandler(target, log))
	app.All("/web/:package/*", proxy)
}

func webTargetError(c *fiber.Ctx, err error) error {
	status := fiber.StatusBadGateway
	message := "plugin web UI unavailable"
	switch {
	case errors.Is(err, plugin.ErrInvalidPackageName), errors.Is(err, plugin.ErrPluginWebNotConfigured):
		status = fiber.StatusNotFound
		message = "plugin web UI not found"
	case errors.Is(err, plugin.ErrPluginWebUnavailable):
		status = fiber.StatusServiceUnavailable
		message = "plugin web UI is not running"
	}
	return c.Status(status).JSON(apiResponse{Error: &message})
}

func pluginWebRedirectHandler(target webTargetFunc) fiber.Handler {
	return func(c *fiber.Ctx) error {
		pkg := c.Params("package")
		if _, err := target(pkg); err != nil {
			return webTargetError(c, err)
		}
		dest := "/web/" + pkg + "/"
		if q := string(c.Request().URI().QueryString()); q != "" {
			dest += "?" + q
		}
		return c.Redirect(dest, fiber.StatusPermanentRedirect)
	}
}

func isHopByHopWebHeader(key string) bool {
	switch key {
	case "connection", "keep-alive", "proxy-authenticate", "proxy-authorization",
		"te", "trailer", "transfer-encoding", "upgrade", "content-length", "date":
		return true
	}
	return false
}

func pluginWebProxyHandler(target webTargetFunc, log *slog.Logger) fiber.Handler {
	return func(c *fiber.Ctx) error {
		pkg := c.Params("package")
		port, err := target(pkg)
		if err != nil {
			return webTargetError(c, err)
		}
		prefix := "/web/" + pkg
		parsed, err := url.ParseRequestURI(string(c.Request().URI().RequestURI()))
		if err != nil {
			msg := "invalid request path"
			return c.Status(fiber.StatusBadRequest).JSON(apiResponse{Error: &msg})
		}
		rest := strings.TrimPrefix(parsed.Path, prefix)
		if rest == "" {
			rest = "/"
		} else if !strings.HasPrefix(rest, "/") {
			rest = "/" + rest
		}
		upstreamURL := &url.URL{
			Scheme:   "http",
			Host:     net.JoinHostPort("127.0.0.1", strconv.Itoa(port)),
			Path:     rest,
			RawQuery: parsed.RawQuery,
		}

		method := strings.ToUpper(c.Method())
		var body io.Reader
		if raw := c.Body(); len(raw) > 0 {
			body = bytes.NewReader(raw)
		}
		req, err := http.NewRequestWithContext(c.UserContext(), method, upstreamURL.String(), body)
		if err != nil {
			msg := "plugin web UI unavailable"
			return c.Status(fiber.StatusBadGateway).JSON(apiResponse{Error: &msg})
		}
		req.Host = string(c.Request().Host())
		skipRequest := map[string]bool{
			"connection": true, "keep-alive": true, "proxy-authenticate": true,
			"proxy-authorization": true, "te": true, "trailer": true,
			"transfer-encoding": true, "upgrade": true, "host": true,
			"authorization": true, "accept-encoding": true, "content-length": true,
		}
		c.Request().Header.VisitAll(func(key, value []byte) {
			name := http.CanonicalHeaderKey(string(key))
			if skipRequest[strings.ToLower(name)] {
				return
			}
			req.Header.Add(name, string(value))
		})
		req.Header.Set("X-Forwarded-Prefix", prefix)
		if req.Host != "" {
			req.Header.Set("X-Forwarded-Host", req.Host)
		}
		req.Header.Set("X-Forwarded-Proto", c.Protocol())

		resp, err := pluginWebClient.Do(req)
		if err != nil {
			log.Debug("plugin web proxy failed", "package", pkg, "error", err)
			msg := "plugin web UI is not reachable"
			return c.Status(fiber.StatusBadGateway).JSON(apiResponse{Error: &msg})
		}

		for key, values := range resp.Header {
			lower := strings.ToLower(key)
			if isHopByHopWebHeader(lower) {
				continue
			}
			if lower == "set-cookie" {
				for _, value := range values {
					c.Response().Header.Add(key, value)
				}
				continue
			}
			if len(values) > 0 {
				c.Response().Header.Set(key, values[len(values)-1])
			}
		}
		c.Status(resp.StatusCode)

		if method == http.MethodHead || resp.StatusCode == fiber.StatusNoContent || resp.StatusCode == fiber.StatusNotModified {
			_ = resp.Body.Close()
			return nil
		}
		if resp.ContentLength >= 0 {
			data, readErr := io.ReadAll(resp.Body)
			_ = resp.Body.Close()
			if readErr != nil {
				msg := "plugin web UI response failed"
				return c.Status(fiber.StatusBadGateway).JSON(apiResponse{Error: &msg})
			}
			c.Response().SetBody(data)
			return nil
		}

		c.Context().SetBodyStreamWriter(func(w *bufio.Writer) {
			defer resp.Body.Close()
			buf := make([]byte, 32*1024)
			for {
				n, readErr := resp.Body.Read(buf)
				if n > 0 {
					if _, writeErr := w.Write(buf[:n]); writeErr != nil {
						return
					}
					if flushErr := w.Flush(); flushErr != nil {
						return
					}
				}
				if readErr != nil {
					return
				}
			}
		})
		return nil
	}
}

func pluginWebWSHandler(target webTargetFunc, log *slog.Logger) fiber.Handler {
	relay := fiberws.New(func(c *fiberws.Conn) {
		pkg := c.Params("package")
		port, ok := c.Locals("web_port").(int)
		if !ok || port < 1 {
			_ = c.WriteControl(fiberws.CloseMessage, fiberws.FormatCloseMessage(fiberws.CloseInternalServerErr, "plugin web UI unavailable"), time.Now().Add(time.Second))
			_ = c.Close()
			return
		}
		header := http.Header{}
		if cookie := c.Headers("Cookie"); cookie != "" {
			header.Set("Cookie", cookie)
		}
		upstream, _, err := ws.DefaultDialer.Dial(fmt.Sprintf("ws://127.0.0.1:%d/ws", port), header)
		if err != nil {
			log.Debug("plugin web ws dial failed", "package", pkg, "error", err)
			_ = c.WriteControl(fiberws.CloseMessage, fiberws.FormatCloseMessage(fiberws.CloseInternalServerErr, "plugin web UI unavailable"), time.Now().Add(time.Second))
			_ = c.Close()
			return
		}
		done := make(chan struct{}, 2)
		go func() {
			defer func() { done <- struct{}{} }()
			for {
				mt, data, readErr := c.ReadMessage()
				if readErr != nil {
					return
				}
				if writeErr := upstream.WriteMessage(mt, data); writeErr != nil {
					return
				}
			}
		}()
		go func() {
			defer func() { done <- struct{}{} }()
			for {
				mt, data, readErr := upstream.ReadMessage()
				if readErr != nil {
					return
				}
				if writeErr := c.WriteMessage(mt, data); writeErr != nil {
					return
				}
			}
		}()
		<-done
		_ = upstream.Close()
		_ = c.Close()
		<-done
	})
	return func(c *fiber.Ctx) error {
		pkg := c.Params("package")
		port, err := target(pkg)
		if err != nil {
			return webTargetError(c, err)
		}
		if !fiberws.IsWebSocketUpgrade(c) {
			msg := "websocket upgrade required"
			return c.Status(fiber.StatusUpgradeRequired).JSON(apiResponse{Error: &msg})
		}
		c.Locals("web_port", port)
		return relay(c)
	}
}
