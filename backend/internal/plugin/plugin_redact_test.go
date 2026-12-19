package plugin

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/doimus/backend/internal/registry"
)

// The redaction is installed on Plugin's JSON form precisely so that no call
// site can forget it. This pins that guarantee: whatever serialises a plugin —
// REST response or WebSocket payload — the secret does not come out.
func TestPluginMarshalJSONRedactsSecretConfig(t *testing.T) {
	dir := t.TempDir()
	schemaPath := filepath.Join(dir, "config.schema.json")
	schema := `{
	  "schema": {
	    "apiKey": { "type": "string", "format": "password" },
	    "host": { "type": "string" }
	  }
	}`
	if err := os.WriteFile(schemaPath, []byte(schema), 0o600); err != nil {
		t.Fatalf("write schema: %v", err)
	}

	p := &Plugin{
		ID:          "plugin-1",
		DisplayName: "Hue",
		Config: map[string]any{
			"apiKey": "super-secret-key",
			"host":   "192.168.1.2",
		},
		schemaPath: schemaPath,
	}

	encoded, err := json.Marshal(p)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if strings.Contains(string(encoded), "super-secret-key") {
		t.Fatalf("secret leaked through Plugin JSON: %s", encoded)
	}
	if !strings.Contains(string(encoded), registry.SecretSentinel) {
		t.Fatalf("expected the sentinel in place of the secret: %s", encoded)
	}

	var decoded struct {
		Config map[string]any `json:"config"`
	}
	if err := json.Unmarshal(encoded, &decoded); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if decoded.Config["host"] != "192.168.1.2" {
		t.Errorf("non-secret setting should survive, got %v", decoded.Config["host"])
	}

	// The live config the plugin runs with must be untouched.
	if p.Config["apiKey"] != "super-secret-key" {
		t.Errorf("marshalling mutated the live config: %v", p.Config["apiKey"])
	}
}

func TestPluginMarshalJSONWithoutSchemaLeavesConfigAlone(t *testing.T) {
	p := &Plugin{ID: "plugin-2", Config: map[string]any{"apiKey": "still-here"}}

	encoded, err := json.Marshal(p)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	// No schema means no way to tell a secret from a setting; behaviour must be
	// unchanged rather than guessed at.
	if !strings.Contains(string(encoded), "still-here") {
		t.Fatalf("a plugin without a schema should serialise as before: %s", encoded)
	}
}

func TestPluginMarshalJSONMissingSchemaFileLeavesConfigAlone(t *testing.T) {
	p := &Plugin{
		ID:         "plugin-3",
		Config:     map[string]any{"apiKey": "still-here"},
		schemaPath: filepath.Join(t.TempDir(), "nope.json"),
	}

	encoded, err := json.Marshal(p)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if !strings.Contains(string(encoded), "still-here") {
		t.Fatalf("an unreadable schema should not change the payload: %s", encoded)
	}
}
