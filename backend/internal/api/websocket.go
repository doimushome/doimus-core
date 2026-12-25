package api

import (
	"encoding/json"
"log/slog"
	"runtime"
	"sync"
	"time"

	"github.com/doimus/backend/internal/automation"
	"github.com/doimus/backend/internal/diagnostics"
	"github.com/doimus/backend/internal/plugin"
	"github.com/doimus/backend/internal/registry"
	"github.com/gofiber/fiber/v2"
	fiberws "github.com/gofiber/websocket/v2"
)

// WSEvent is the envelope sent to WebSocket clients.
type WSEvent struct {
	Event string `json:"event"`
	Data  any    `json:"data"`
}

// client represents a connected WebSocket client with its own write channel.
type client struct {
	conn fiberws.Conn
	ch   chan []byte
}

const (
	// perClientBuf is the number of messages buffered per client before drops.
	perClientBuf = 64
	// writeTimeout is the max time to wait for a single write.
	writeTimeout = 5 * time.Second
)

// Hub manages WebSocket client connections and broadcasts events.
type Hub struct {
	mu      sync.RWMutex
	clients map[*client]struct{}
	log     *slog.Logger
}

// NewHub creates an initialized Hub.
func NewHub(log *slog.Logger) *Hub {
	return &Hub{
		clients: make(map[*client]struct{}),
		log:     log,
	}
}

// Broadcast sends an event to all connected WebSocket clients (SC-P1-13).
// It marshals the message once and pushes to each client's buffered channel.
// Slow clients that overflow their channel have messages dropped.
func (h *Hub) Broadcast(event string, data any) {
	h.mu.RLock()
	n := len(h.clients)
	h.mu.RUnlock()
	if n == 0 {
		return
	}

	msg, err := json.Marshal(WSEvent{Event: event, Data: data})
	if err != nil {
		h.log.Error("ws marshal error", "error", err)
		return
	}

	h.mu.RLock()
	clients := make([]*client, 0, len(h.clients))
	for c := range h.clients {
		clients = append(clients, c)
	}
	h.mu.RUnlock()

	for _, c := range clients {
		// sendTo no-ops for a client that has already left and drops for a slow
		// one, so a concurrent disconnect can never panic the broadcast.
		if !h.sendTo(c, msg) {
			h.log.Debug("ws client channel full or disconnected — dropping message")
		}
	}
}

// add registers a client and starts its write pump goroutine.
func (h *Hub) add(c *client) {
	h.mu.Lock()
	h.clients[c] = struct{}{}
	h.mu.Unlock()
}

// remove unregisters a client and closes its channel.
//
// Idempotent on purpose: both the read loop's defer and writePump call this after
// a write failure, so a client disconnecting mid-write ran close twice and panicked
// with "close of closed channel" — which killed the entire hub (observed:
// Process Exit with Code: 2, taking every plugin and the app's connection with it).
// Only the caller that actually removed the client closes the channel.
func (h *Hub) remove(c *client) {
	h.mu.Lock()
	_, present := h.clients[c]
	delete(h.clients, c)
	h.mu.Unlock()
	if present {
		close(c.ch)
	}
}

// sendTo queues a message for one client without blocking: a full buffer drops
// the message. It returns false when the client is no longer connected or its
// buffer is full. The send runs under the read lock, so it cannot race the close
// in remove — an unguarded send to a client that just disconnected panics the
// hub with "send on closed channel", the mirror of the double-close below.
func (h *Hub) sendTo(c *client, msg []byte) bool {
	h.mu.RLock()
	defer h.mu.RUnlock()
	if _, ok := h.clients[c]; !ok {
		return false
	}
	select {
	case c.ch <- msg:
		return true
	default:
		return false
	}
}

// writePump drains the client's channel and writes messages to the connection.
// It runs in its own goroutine and exits when the channel is closed.
func (h *Hub) writePump(c *client) {
	for msg := range c.ch {
		_ = c.conn.SetWriteDeadline(time.Now().Add(writeTimeout))
		if err := c.conn.WriteMessage(1, msg); err != nil {
			h.log.Debug("ws write error — removing client", "error", err)
			_ = c.conn.SetWriteDeadline(time.Time{})
			_ = c.conn.Close()
			h.remove(c)
			// Drain remaining messages from channel to prevent goroutine leak.
			for range c.ch {
			}
			return
		}
		_ = c.conn.SetWriteDeadline(time.Time{})
	}
}

// WSHandler returns the Fiber handler for the /ws endpoint.
// Authentication (JWT token query param) must be validated in the Upgrade middleware.
// On connect, a sync event is immediately sent with the full current state.
func WSHandler(hub *Hub, reg *registry.Registry, eng *automation.Engine, mgr *plugin.Manager, store *registry.Store, log *slog.Logger, startTime time.Time, dataDir string) fiber.Handler {
	return fiberws.New(func(c *fiberws.Conn) {
		// SC-P3-01: limit incoming messages to 1MB to prevent abuse.
		c.Conn.SetReadLimit(1024 * 1024)

		cl := &client{
			conn: *c,
			ch:   make(chan []byte, perClientBuf),
		}
		hub.add(cl)
		log.Debug("ws client connected", "addr", c.RemoteAddr().String())

		// Start the write pump for this client.
		go hub.writePump(cl)

		defer func() {
			hub.remove(cl)
			log.Info("ws client disconnected", "addr", c.RemoteAddr().String())
		}()

		// Send initial sync event so reconnecting clients get full state immediately.
		// SEC-50: Filter Extra fields to allowlist only.
		deviceMaps := reg.GetAllSyncJSON()
		if deviceMaps == nil {
			deviceMaps = []map[string]any{}
		}
		automations := eng.GetAll()
		if automations == nil {
			automations = []*automation.AutomationRule{}
		}
		plugins := mgr.GetAll()
		if plugins == nil {
			plugins = []*plugin.Plugin{}
		}

		var ms runtime.MemStats
		runtime.ReadMemStats(&ms)
		memMB := float64(ms.Alloc) / 1024 / 1024
		rssMB := rssMb()
		disk := DiskUsage(dataDir)
		report := diagnostics.Run(store, reg, mgr)
		issues := diagnosticsHealthIssues(report)
		if disk.TotalMB > 0 && disk.UsedPercent() >= 90 {
			issues = append(issues, "Low disk space")
		}
		healthStatus, healthIssues := buildHealthSummary(
			mgr, memMB, float64(LastCpuPercent.Load())/100, issues...,
		)

		syncMsg, err := json.Marshal(WSEvent{
			Event: "sync",
			Data: map[string]any{
				"devices":     deviceMaps,
				"automations": automations,
				"plugins":     plugins,
				"system_info": fiber.Map{
					"version":        Version,
					"uptime_seconds": int(time.Since(startTime).Seconds()),
					"rss_mb":         rssMB,
					"memory_mb":      memMB,
					"cpu_percent":    float64(LastCpuPercent.Load()) / 100,
					"disk_total_mb":  disk.TotalMB,
					"disk_used_mb":   disk.UsedMB,
					"disk_free_mb":   disk.FreeMB,
					"device_count":   len(deviceMaps),
					"plugin_count":   mgr.Len(),
					"health_status":  healthStatus,
					"health_issues":  healthIssues,
				},
			},
		})
		if err == nil {
			// Push sync message through the channel so the write pump sends it.
			if !hub.sendTo(cl, syncMsg) {
				log.Debug("ws sync message dropped — client channel full or disconnected")
			}
		} else {
			log.Error("ws sync marshal error", "error", err)
		}

		// Keep the connection alive; we only push from the server side.
		for {
			_, msgBytes, err := c.ReadMessage()
			if err != nil {
				break
			}

			// Handle incoming WebRTC signaling from mobile app → plugin.
			var wsMsg struct {
				Type     string         `json:"type"`
				DeviceID string         `json:"device_id,omitempty"`
				Data     map[string]any `json:"data,omitempty"`
			}
			if json.Unmarshal(msgBytes, &wsMsg) == nil && wsMsg.Type == "webrtc_signaling" && wsMsg.DeviceID != "" {
				log.Debug("ws webrtc_signaling received",
					"device_id", wsMsg.DeviceID,
					"data", wsMsg.Data,
				)
				if err := mgr.SendWebrtcCommandToPlugin(wsMsg.DeviceID, wsMsg.Data); err != nil {
					log.Warn("webrtc command relay failed", "device_id", wsMsg.DeviceID, "error", err)
				} else {
					log.Debug("webrtc command relayed to plugin", "device_id", wsMsg.DeviceID)
				}
			}
		}
	})
}
