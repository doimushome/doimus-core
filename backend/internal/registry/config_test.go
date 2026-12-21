package registry

import (
	"encoding/json"
	"strings"
	"testing"
)

const tapoLikeSchema = `{
  "schema": {
    "type": "object",
    "properties": {
      "hubs": {
        "type": "object",
        "properties": {
          "email": { "type": "string", "title": "Account email" },
          "password": { "type": "string", "format": "password", "title": "Account password" },
          "devices": { "type": "array", "items": { "type": "string" } }
        }
      },
      "cloud": {
        "type": "object",
        "properties": {
          "subnet": {
            "type": "string",
            "pattern": "^\\d{1,3}\\.\\d{1,3}\\.\\d{1,3}\\.\\d{1,3}/\\d{1,2}$",
            "showWhen": { "field": "hubs.email", "notEquals": "" }
          }
        }
      },
      "cameras": {
        "type": "array",
        "items": {
          "type": "object",
          "properties": {
            "name": { "type": "string", "required": true },
            "ipAddress": { "type": "string", "required": true },
            "password": { "type": "string", "format": "password", "required": true }
          }
        }
      },
      "pollInterval": { "type": "integer", "default": 60, "minimum": 5, "maximum": 3600, "advanced": true },
      "mode": { "type": "string", "enum": ["local", "cloud"] }
    }
  }
}`

const flatSchema = `{
  "schema": {
    "bridgeIp": {
      "type": "string",
      "format": "ipv4",
      "required": true,
      "description": "Leave empty for auto-discovery"
    },
    "apiKey": { "type": "string", "format": "password" }
  }
}`

func mustParse(t *testing.T, raw string) *ConfigSchema {
	t.Helper()
	schema, err := ParseConfigSchema([]byte(raw))
	if err != nil {
		t.Fatalf("ParseConfigSchema: %v", err)
	}
	return schema
}

func TestParseConfigSchemaFlattensPaths(t *testing.T) {
	schema := mustParse(t, tapoLikeSchema)

	for _, path := range []string{
		"hubs.email", "hubs.password", "hubs.devices",
		"cloud.subnet", "cameras[].name", "cameras[].password",
		"pollInterval", "mode",
	} {
		if schema.Field(path) == nil {
			t.Errorf("expected field %q to be parsed", path)
		}
	}

	// Containers with children are not emitted as fields of their own.
	if schema.Field("hubs") != nil {
		t.Error("nested object with properties should not emit its own field")
	}
	if schema.Field("cameras") != nil {
		t.Error("array of objects should not emit its own field")
	}

	secret := schema.Field("cameras[0].password")
	if secret == nil || !secret.Secret() {
		t.Fatalf("cameras[].password should resolve as a secret, got %+v", secret)
	}
	if nested := schema.Field("hubs.password"); nested == nil || !nested.Secret() {
		t.Fatal("hubs.password should resolve as a secret")
	}
	if !schema.Field("pollInterval").Advanced {
		t.Error("pollInterval should be marked advanced")
	}
	if schema.Field("hubs.devices").ItemType != "string" {
		t.Errorf("scalar array item type should be string, got %q", schema.Field("hubs.devices").ItemType)
	}
	if sw := schema.Field("cloud.subnet").ShowWhen; sw == nil || sw.Field != "hubs.email" {
		t.Errorf("showWhen not parsed: %+v", sw)
	}
}

func TestParseConfigSchemaFlatShape(t *testing.T) {
	schema := mustParse(t, flatSchema)
	if f := schema.Field("bridgeIp"); f == nil || !f.Required || f.Format != "ipv4" {
		t.Fatalf("flat schema field not parsed: %+v", f)
	}
	if f := schema.Field("apiKey"); f == nil || !f.Secret() {
		t.Fatal("flat password field should be a secret")
	}
}

func TestParseConfigSchemaHonoursConditionAndTopLevelRequired(t *testing.T) {
	schema := mustParse(t, `{
	  "schema": {
	    "type": "object",
	    "required": ["apiKey"],
	    "properties": {
	      "apiKey": { "type": "string" },
	      "local": {
	        "type": "string",
	        "condition": { "functionBody": "return model.options.mode === 'local';" }
	      }
	    }
	  }
	}`)

	if !schema.Field("apiKey").Required {
		t.Error("top-level required array should mark apiKey required")
	}
	if !schema.Field("local").Conditional {
		t.Error("legacy condition.functionBody should mark the field conditional")
	}
}

func TestValidateEnforcesMaxLength(t *testing.T) {
	raw := `{"schema":{"type":"object","properties":{"name":{"type":"string","maxLength":5}}}}`
	schema, err := ParseConfigSchema([]byte(raw))
	if err != nil {
		t.Fatalf("ParseConfigSchema: %v", err)
	}
	errs, _ := schema.Validate(map[string]any{"name": "123456"}, ValidateFull)
	if len(errs) != 1 || errs[0].Code != "too_long" {
		t.Fatalf("errs = %+v; want one too_long error", errs)
	}
	if errs, _ := schema.Validate(map[string]any{"name": "12345"}, ValidateFull); len(errs) != 0 {
		t.Fatalf("value at the limit rejected: %+v", errs)
	}
}

func TestValidateProvidedOnlySkipsRequired(t *testing.T) {
	schema := mustParse(t, tapoLikeSchema)

	errs, warns := schema.Validate(map[string]any{}, ValidateProvided)
	if len(errs) != 0 || len(warns) != 0 {
		t.Fatalf("empty config on install should be accepted, got errs=%v warns=%v", errs, warns)
	}
}

func TestValidateFullIgnoresOptionalArraysLeftEmpty(t *testing.T) {
	schema := mustParse(t, tapoLikeSchema)

	// "cameras" is optional: its item fields are required only for rows that
	// exist, so an absent array must not block the save.
	errs, _ := schema.Validate(map[string]any{"mode": "local"}, ValidateFull)
	if len(errs) != 0 {
		t.Fatalf("an absent optional array should add no errors, got %v", errs)
	}
}

// Regression, found live: Tapo persists the cameras it discovers and Tuya writes
// override rows carrying only the flags it changes. Neither can satisfy a
// per-item `required`, so enforcing it inside arrays rejected the save on an
// existing install.
func TestValidateFullDoesNotRequireFieldsInsideArrays(t *testing.T) {
	schema := mustParse(t, tapoLikeSchema)

	// A camera row as the plugin writes it: toggles and tuning only, no name,
	// no address, no password.
	pluginWritten := []any{
		map[string]any{
			"batteryPowered": true,
			"pullInterval":   float64(60000),
			"username":       "admin",
		},
	}
	errs, _ := schema.Validate(map[string]any{"cameras": pluginWritten}, ValidateFull)
	if len(errs) != 0 {
		t.Fatalf("a plugin-written array row must not be rejected, got %v", errs)
	}

	// Values inside array rows are still type-checked.
	bad := []any{map[string]any{"ipAddress": float64(42)}}
	errs, _ = schema.Validate(map[string]any{"cameras": bad}, ValidateFull)
	if !hasCode(errs, "cameras[0].ipAddress", "type") {
		t.Fatalf("a badly typed array value must still be caught, got %v", errs)
	}
}

func TestValidateFullRequiredArrayCountsItsElements(t *testing.T) {
	schema := mustParse(t, `{
	  "schema": {
	    "type": "object",
	    "properties": {
	      "devices": { "type": "array", "required": true, "items": { "type": "string" } }
	    }
	  }
	}`)

	// Elements are keyed "devices[0]", so the array's own path is absent even
	// when it is populated.
	errs, _ := schema.Validate(map[string]any{"devices": []any{"192.168.1.9"}}, ValidateFull)
	if hasCode(errs, "devices", "required") {
		t.Fatalf("a populated required array must count as present, got %v", errs)
	}

	errs, _ = schema.Validate(map[string]any{}, ValidateFull)
	if !hasCode(errs, "devices", "required") {
		t.Fatalf("an absent required array must be reported, got %v", errs)
	}
}

func TestValidateFullStillRequiresNestedObjectFields(t *testing.T) {
	schema := mustParse(t, `{
	  "schema": {
	    "type": "object",
	    "properties": {
	      "hubs": {
	        "type": "object",
	        "properties": {
	          "email": { "type": "string", "required": true },
	          "label": { "type": "string" }
	        }
	      }
	    }
	  }
	}`)

	errs, _ := schema.Validate(map[string]any{"hubs": map[string]any{"label": "home"}}, ValidateFull)
	if !hasCode(errs, "hubs.email", "required") {
		t.Fatalf("a required field in a nested object must still be enforced, got %v", errs)
	}
}

func TestValidateSkipsRequiredForHiddenAndConditionalFields(t *testing.T) {
	schema := mustParse(t, `{
	  "schema": {
	    "type": "object",
	    "properties": {
	      "mode": { "type": "string", "enum": ["local", "cloud"] },
	      "cloudToken": {
	        "type": "string",
	        "required": true,
	        "showWhen": { "field": "mode", "equals": "cloud" }
	      },
	      "legacy": {
	        "type": "string",
	        "required": true,
	        "condition": { "functionBody": "return model.options.mode === 'nope';" }
	      }
	    }
	  }
	}`)

	// mode=local: the cloud-only field is hidden, so it is not required.
	errs, _ := schema.Validate(map[string]any{"mode": "local"}, ValidateFull)
	if hasCode(errs, "cloudToken", "required") {
		t.Errorf("hidden field should not be required: %v", errs)
	}
	if hasCode(errs, "legacy", "required") {
		t.Errorf("legacy conditional field cannot be checked server-side: %v", errs)
	}

	// mode=cloud: now it is.
	errs, _ = schema.Validate(map[string]any{"mode": "cloud"}, ValidateFull)
	if !hasCode(errs, "cloudToken", "required") {
		t.Errorf("visible field should be required: %v", errs)
	}
}

func TestValidateChecksTypesRangesEnumsAndPatterns(t *testing.T) {
	schema := mustParse(t, tapoLikeSchema)

	cases := []struct {
		name    string
		config  map[string]any
		path    string
		code    string
		wantErr bool
	}{
		{"non-numeric interval", map[string]any{"pollInterval": "abc"}, "pollInterval", "type", true},
		{"below minimum", map[string]any{"pollInterval": float64(1)}, "pollInterval", "min", true},
		{"above maximum", map[string]any{"pollInterval": float64(9999)}, "pollInterval", "max", true},
		{"unknown enum value", map[string]any{"mode": "wat"}, "mode", "enum", true},
		{"bad subnet pattern", map[string]any{"cloud": map[string]any{"subnet": "not-a-cidr"}}, "cloud.subnet", "pattern", true},
		{"valid subnet", map[string]any{"cloud": map[string]any{"subnet": "192.168.1.0/24"}}, "", "", false},
		{"integer array element", map[string]any{"hubs": map[string]any{"devices": []any{float64(3)}}}, "hubs.devices[0]", "type", true},
		{"string array element", map[string]any{"hubs": map[string]any{"devices": []any{"192.168.1.9"}}}, "", "", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			errs, _ := schema.Validate(tc.config, ValidateProvided)
			if tc.wantErr && !hasCode(errs, tc.path, tc.code) {
				t.Fatalf("want %s/%s, got %v", tc.path, tc.code, errs)
			}
			if !tc.wantErr && len(errs) != 0 {
				t.Fatalf("expected no errors, got %v", errs)
			}
		})
	}
}

func TestValidateReportsUnknownKeysAsWarningsOnly(t *testing.T) {
	schema := mustParse(t, flatSchema)

	config := map[string]any{"bridgeIp": "192.168.1.10", "handEditedKey": "keep me"}
	errs, warns := schema.Validate(config, ValidateFull)
	if len(errs) != 0 {
		t.Fatalf("a hand-edited key must not block the save, got %v", errs)
	}
	if !hasCode(warns, "handEditedKey", "unknown_key") {
		t.Fatalf("expected an unknown_key warning, got %v", warns)
	}
}

func TestRedactSecretsCoversNestedAndArrayFields(t *testing.T) {
	schema := mustParse(t, tapoLikeSchema)

	config := map[string]any{
		"hubs": map[string]any{"email": "me@example.com", "password": "hunter2"},
		"cameras": []any{
			map[string]any{"name": "Door", "ipAddress": "192.168.1.20", "password": "cam-pass"},
		},
		"mode": "local",
	}

	redacted := schema.RedactSecrets(config)

	if got := redacted["hubs"].(map[string]any)["password"]; got != SecretSentinel {
		t.Errorf("hubs.password should be redacted, got %v", got)
	}
	cam := redacted["cameras"].([]any)[0].(map[string]any)
	if cam["password"] != SecretSentinel {
		t.Errorf("cameras[0].password should be redacted, got %v", cam["password"])
	}
	if cam["name"] != "Door" || cam["ipAddress"] != "192.168.1.20" {
		t.Error("non-secret values must survive redaction")
	}
	if redacted["hubs"].(map[string]any)["email"] != "me@example.com" {
		t.Error("non-secret fields must survive redaction")
	}

	// The original must not be mutated — it is the live plugin config.
	if config["hubs"].(map[string]any)["password"] != "hunter2" {
		t.Error("RedactSecrets mutated the live config")
	}
}

// A credential the schema no longer declares (a legacy key left behind after a
// plugin moved to a sign-in flow) must still be redacted on the way out, and
// restored when the client echoes the sentinel back.
func TestRedactSecretsCoversUndeclaredLegacyKeys(t *testing.T) {
	schema := mustParse(t, flatSchema)
	config := map[string]any{
		"bridgeIp": "192.168.1.10",
		"email":    "me@example.com",
		"password": "hunter2",
		"nested":   map[string]any{"accessToken": "tok", "count": 2},
		"tokens":   []any{"a", "b"},
	}

	redacted := schema.RedactSecrets(config)
	if redacted["password"] != SecretSentinel {
		t.Errorf("undeclared password should be redacted, got %v", redacted["password"])
	}
	if redacted["nested"].(map[string]any)["accessToken"] != SecretSentinel {
		t.Errorf("undeclared accessToken should be redacted, got %v", redacted["nested"])
	}
	if redacted["tokens"] != SecretSentinel {
		t.Errorf("undeclared tokens array should be redacted, got %v", redacted["tokens"])
	}
	if redacted["email"] != "me@example.com" || redacted["bridgeIp"] != "192.168.1.10" {
		t.Errorf("non-secret values must survive: %v", redacted)
	}
	if config["password"] != "hunter2" {
		t.Error("RedactSecrets mutated the live config")
	}

	restored := RestoreConfigSecrets(config, redacted)
	if restored["password"] != "hunter2" {
		t.Errorf("echoed sentinel must restore the stored password, got %v", restored["password"])
	}
	if restored["nested"].(map[string]any)["accessToken"] != "tok" {
		t.Errorf("echoed sentinel must restore nested token, got %v", restored["nested"])
	}

	// Without a schema the key-name fallback still redacts credentials.
	var nilSchema *ConfigSchema
	if got := nilSchema.RedactSecrets(config)["password"]; got != SecretSentinel {
		t.Errorf("nil schema should still redact password, got %v", got)
	}
}

func TestRestoreConfigSecretsKeepsStoredValue(t *testing.T) {
	stored := map[string]any{
		"hubs": map[string]any{"email": "me@example.com", "password": "hunter2"},
		"cameras": []any{
			map[string]any{"name": "Door", "password": "cam-pass"},
		},
	}
	submitted := map[string]any{
		"hubs": map[string]any{"email": "me@example.com", "password": SecretSentinel},
		"cameras": []any{
			map[string]any{"name": "Door renamed", "password": SecretSentinel},
		},
	}

	restored := RestoreConfigSecrets(stored, submitted)
	if got := restored["hubs"].(map[string]any)["password"]; got != "hunter2" {
		t.Errorf("stored secret should be restored, got %v", got)
	}
	if got := restored["cameras"].([]any)[0].(map[string]any)["password"]; got != "cam-pass" {
		t.Errorf("stored array secret should be restored, got %v", got)
	}
	if got := restored["cameras"].([]any)[0].(map[string]any)["name"]; got != "Door renamed" {
		t.Errorf("edited value should be kept, got %v", got)
	}
}

func TestRestoreConfigSecretsDropsSentinelWithNothingStored(t *testing.T) {
	restored := RestoreConfigSecrets(nil, map[string]any{"apiKey": SecretSentinel, "other": "x"})
	if _, ok := restored["apiKey"]; ok {
		t.Error("a sentinel with no stored value must be dropped, not persisted verbatim")
	}
	if restored["other"] != "x" {
		t.Error("unrelated values must be kept")
	}
}

func TestRedactSecretRoundTripThroughJSON(t *testing.T) {
	schema := mustParse(t, flatSchema)
	config := map[string]any{"bridgeIp": "192.168.1.10", "apiKey": "a-real-key"}

	// What the app receives.
	wire, err := json.Marshal(schema.RedactSecrets(config))
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if strings.Contains(string(wire), "a-real-key") {
		t.Fatalf("secret leaked over the wire: %s", wire)
	}

	// What the app sends back unchanged.
	var received map[string]any
	if err := json.Unmarshal(wire, &received); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	restored := RestoreConfigSecrets(config, received)
	if restored["apiKey"] != "a-real-key" {
		t.Fatalf("round trip lost the secret: %v", restored["apiKey"])
	}
}

func hasCode(errs []FieldError, path, code string) bool {
	for _, e := range errs {
		if e.Path == path && (code == "" || e.Code == code) {
			return true
		}
	}
	return false
}
