package plugin

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"

	"github.com/doimus/backend/internal/registry"
)

// schemaFile is the on-disk path of a plugin's config.schema.json.
func (m *Manager) schemaFile(packageName string) string {
	return filepath.Join(m.installDir, packageName, "config.schema.json")
}

// MarshalJSON replaces secret config values with a sentinel on the way out.
//
// Redacting here, rather than at every call site, is deliberate: a plugin's
// JSON form is produced by the REST handlers *and* by the WebSocket broadcasts,
// and a secret must not leak because one of them forgot to call a helper. The
// sentinel is posted back unchanged by the app, which is how an edited config
// keeps the secrets it did not touch.
func (p *Plugin) MarshalJSON() ([]byte, error) {
	type plain Plugin
	out := plain(*p)
	if p.schemaPath != "" {
		if schema, err := registry.LoadConfigSchema(p.schemaPath); err == nil && schema != nil {
			out.Config = schema.RedactSecrets(p.Config)
		}
	}
	return json.Marshal(out)
}

// ParsedSchema returns a plugin's parsed config schema, or an error when the
// plugin has none. It takes the manager lock, so it is for request handling —
// MarshalJSON reads the schema directly instead.
func (m *Manager) ParsedSchema(id string) (*registry.ConfigSchema, error) {
	m.mu.RLock()
	p, ok := m.plugins[id]
	m.mu.RUnlock()
	if !ok || p == nil {
		return nil, fmt.Errorf("plugin %q not found", id)
	}
	if p.schemaPath == "" {
		return nil, fmt.Errorf("plugin %q has no config schema", id)
	}
	return registry.LoadConfigSchema(p.schemaPath)
}

// WebLoginFlow resolves a plugin's `web_login` schema field (the reusable
// sibling of web_auth_capture) into the setup flow the hub page renders.
// The field declares its own actions/fields, so no manifest setup block is
// needed for credential sign-ins. Returns (nil, nil) when the plugin
// declares no web_login field.
func (m *Manager) WebLoginFlow(pluginID string) (*PluginSetup, error) {
	m.mu.RLock()
	p, ok := m.plugins[pluginID]
	m.mu.RUnlock()
	if !ok || p == nil {
		return nil, fmt.Errorf("plugin %q not found", pluginID)
	}
	if p.schemaPath == "" {
		return nil, nil
	}
	raw, err := os.ReadFile(p.schemaPath)
	if err != nil {
		return nil, nil
	}
	var root struct {
		Schema map[string]any `json:"schema"`
	}
	if err := json.Unmarshal(raw, &root); err != nil || root.Schema == nil {
		return nil, nil
	}
	props := root.Schema
	if inner, ok := root.Schema["properties"].(map[string]any); ok {
		props = inner
	}
	for _, v := range props {
		obj, ok := v.(map[string]any)
		if !ok {
			continue
		}
		if typ, _ := obj["type"].(string); typ != "web_login" {
			continue
		}
		str := func(key string) string {
			s, _ := obj[key].(string)
			return s
		}
		flow := &PluginSetup{
			StartAction:  str("action"),
			StatusAction: str("statusAction"),
			CodeAction:   str("codeAction"),
			Prompt:       str("description"),
			SubmitLabel:  str("submitLabel"),
		}
		if list, ok := obj["fields"].([]any); ok {
			for _, item := range list {
				fobj, ok := item.(map[string]any)
				if !ok {
					continue
				}
				fs := func(key string) string {
					s, _ := fobj[key].(string)
					return s
				}
				flow.Fields = append(flow.Fields, SetupField{
					Name:         fs("name"),
					Label:        fs("label"),
					Type:         fs("type"),
					Placeholder:  fs("placeholder"),
					Autocomplete: fs("autocomplete"),
				})
			}
		}
		if flow.StartAction == "" || flow.StatusAction == "" || len(flow.Fields) == 0 {
			return nil, fmt.Errorf("plugin %q declares an incomplete web_login field", pluginID)
		}
		return flow, nil
	}
	return nil, nil
}

// TestAction returns the action a plugin declares for verifying its own config
// (the `doimus.test_action` manifest key). An empty string means the plugin
// offers no connection test.
func (m *Manager) TestAction(pluginID string) (string, error) {
	m.mu.RLock()
	p, ok := m.plugins[pluginID]
	m.mu.RUnlock()
	if !ok || p == nil {
		return "", fmt.Errorf("plugin %q not found", pluginID)
	}
	pkg, err := m.readPackageJSON(p.PackageName)
	if err != nil {
		return "", err
	}
	if pkg.Doimus == nil {
		return "", nil
	}
	return pkg.Doimus.TestAction, nil
}
