// Package mcp exposes the hub to AI agents over the Model Context Protocol.
//
// It is hub infrastructure rather than a plugin: a plugin introduces
// accessories, while this is an interface to accessories the hub already
// owns, and it belongs behind the hub's own authentication on the one port the
// hub already serves. It is off unless the user turns it on.
package mcp

import (
	"log/slog"
	"net/http"
	"sync"
	"time"

	"github.com/doimus/backend/internal/automation"
	"github.com/doimus/backend/internal/plugin"
	"github.com/doimus/backend/internal/registry"
	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"
)

const (
	// configKeyEnabled is the hub_config key holding the on/off flag. An
	// absent row means off, so a fresh hub never exposes the endpoint.
	configKeyEnabled = "mcp_enabled"

	serverName = "doimus-hub"
)

// Deps are the hub components the MCP tools use.
type Deps struct {
	Store     *registry.Store
	Registry  *registry.Registry
	Engine    *automation.Engine
	Manager   *plugin.Manager
	Log       *slog.Logger
	StartTime time.Time
	Version   string
	// Broadcast pushes a hub WebSocket event; nil disables broadcasting.
	Broadcast func(event string, data any)
}

// Service owns the MCP endpoint's state and its SDK server.
type Service struct {
	store *registry.Store
	reg   *registry.Registry
	eng   *automation.Engine
	mgr   *plugin.Manager
	log   *slog.Logger

	startTime time.Time
	version   string
	broadcast func(event string, data any)

	mu      sync.RWMutex
	enabled bool

	server  *sdkmcp.Server
	handler *sdkmcp.StreamableHTTPHandler
}

// New builds the MCP service and loads its persisted on/off flag.
func New(d Deps) *Service {
	s := &Service{
		store:     d.Store,
		reg:       d.Registry,
		eng:       d.Engine,
		mgr:       d.Manager,
		log:       d.Log,
		startTime: d.StartTime,
		version:   d.Version,
		broadcast: d.Broadcast,
	}
	s.load()
	s.server = s.buildServer()
	s.handler = sdkmcp.NewStreamableHTTPHandler(
		func(*http.Request) *sdkmcp.Server { return s.server },
		&sdkmcp.StreamableHTTPOptions{Logger: d.Log},
	)
	return s
}

// load reads the persisted flag. A read failure leaves the endpoint off, which
// is the safe default.
func (s *Service) load() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.store == nil {
		s.enabled = false
		return
	}
	value, err := s.store.GetEncryptedConfig(configKeyEnabled)
	if err != nil {
		s.log.Warn("could not read the MCP setting, leaving it off", "error", err)
		s.enabled = false
		return
	}
	s.enabled = value == "true"
}

// Enabled reports whether the endpoint is served.
func (s *Service) Enabled() bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.enabled
}

// Configure persists and applies the on/off flag.
func (s *Service) Configure(enabled bool) error {
	value := "false"
	if enabled {
		value = "true"
	}
	if s.store != nil {
		if err := s.store.SetEncryptedConfig(configKeyEnabled, value); err != nil {
			return err
		}
	}
	s.mu.Lock()
	s.enabled = enabled
	s.mu.Unlock()
	s.log.Info("MCP endpoint reconfigured", "enabled", enabled)
	return nil
}

// Handler serves the MCP streamable-HTTP protocol.
func (s *Service) Handler() http.Handler {
	return s.handler
}

func (s *Service) buildServer() *sdkmcp.Server {
	server := sdkmcp.NewServer(&sdkmcp.Implementation{Name: serverName, Version: s.version}, nil)
	s.registerTools(server)
	return server
}
