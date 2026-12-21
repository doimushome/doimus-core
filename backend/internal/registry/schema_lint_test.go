package registry

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"os"
	"sort"
	"testing"
)

const contractCorpusSHA256 = "aaa6f2c1309be9f59539171f5e6c6e2c63de2f671bf1eadfc24c61776c19375e"

func TestLintConfigSchemaRejectsUnsupportedShapes(t *testing.T) {
	tests := []struct {
		name     string
		raw      string
		want     string
		wantPath string
	}{
		{"missing wrapper", `{"type":"object"}`, "missing_schema", "$"},
		{"unknown type", `{"schema":{"type":"object","properties":{"x":{"type":"colour"}}}}`, "unknown_type", "$.schema.x"},
		{"unknown keyword", `{"schema":{"type":"object","properties":{"x":{"type":"string","widget":"slider"}}}}`, "unknown_keyword", "$.schema.x"},
		{"inert format", `{"schema":{"type":"object","properties":{"x":{"type":"string","format":"ipv4"}}}}`, "inert_format", "$.schema.x"},
		{"root anyOf", `{"schema":{"type":"object","anyOf":[{"required":["x"]}]}}`, "unsupported_keyword", "$.schema"},
		{"field anyOf", `{"schema":{"type":"object","properties":{"x":{"type":"string","anyOf":[]}}}}`, "unsupported_keyword", "$.schema.x"},
		{"empty enum", `{"schema":{"type":"object","properties":{"x":{"type":"string","enum":["a",""]}}}}`, "empty_enum", "$.schema.x"},
		{"legacy condition", `{"schema":{"type":"object","properties":{"x":{"type":"string","condition":{"functionBody":"return true"}}}}}`, "legacy_condition", "$.schema.x"},
		{"malformed properties", `{"schema":{"properties":"oops","host":{"type":"string"}}}`, "invalid_shape", "$.schema.properties"},
		{"empty enum in oneOf", `{"schema":{"type":"object","properties":{"x":{"type":"string","oneOf":[{"title":"A","enum":[""]}]}}}}`, "empty_enum", "$.schema.x.oneOf[0]"},
		{"bad type in oneOf", `{"schema":{"type":"object","properties":{"x":{"type":"string","oneOf":[{"title":"A","enum":["a"],"type":"colour"}]}}}}`, "unknown_type", "$.schema.x.oneOf[0]"},
		{"bad root type", `{"schema":{"type":"colour","properties":{}}}`, "invalid_shape", "$.schema.type"},
		{"numeric type", `{"schema":{"type":"object","properties":{"x":{"type":42}}}}`, "invalid_shape", "$.schema.x.type"},
		{"numeric format", `{"schema":{"type":"object","properties":{"x":{"type":"string","format":42}}}}`, "invalid_shape", "$.schema.x.format"},
		{"string required", `{"schema":{"type":"object","properties":{"x":{"type":"string","required":"true"}}}}`, "invalid_shape", "$.schema.x.required"},
		{"string enum", `{"schema":{"type":"object","properties":{"x":{"type":"string","enum":"abc"}}}}`, "invalid_shape", "$.schema.x.enum"},
		{"numeric enum value", `{"schema":{"type":"object","properties":{"x":{"type":"string","enum":[1,2]}}}}`, "invalid_shape", "$.schema.x.enum"},
		{"showWhen without field", `{"schema":{"type":"object","properties":{"x":{"type":"string","showWhen":{"equals":"a"}}}}}`, "invalid_shape", "$.schema.x.showWhen"},
		{"array items", `{"schema":{"type":"object","properties":{"x":{"type":"array","items":[]}}}}`, "invalid_shape", "$.schema.x.items"},
		{"bad groups", `{"schema":{"type":"object","groups":[],"properties":{}}}`, "invalid_shape", "$.schema.groups"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			issues, err := LintConfigSchema([]byte(tt.raw))
			if err != nil {
				t.Fatalf("lint: %v", err)
			}
			found := false
			for _, issue := range issues {
				if issue.Code == tt.want && issue.Path == tt.wantPath {
					found = true
				}
			}
			if !found {
				t.Fatalf("expected %q at %q, got %+v", tt.want, tt.wantPath, issues)
			}
		})
	}
}

func TestLintConfigSchemaAcceptsAppAuthAliases(t *testing.T) {
	raw := `{"schema":{"type":"object","properties":{"signIn":{"type":"web_auth_capture","webAuth":{"url":"https://example.com","script":"return null"},"script":"return null"}}}}`
	issues, err := LintConfigSchema([]byte(raw))
	if err != nil {
		t.Fatal(err)
	}
	if len(issues) != 0 {
		t.Fatalf("legacy aliases should stay accepted: %+v", issues)
	}
}

func loadContractCorpus(t *testing.T) []byte {
	t.Helper()
	raw, err := os.ReadFile("testdata/config_contract.json")
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func TestConfigContractCorpusMatchesMobileCopy(t *testing.T) {
	digest := fmt.Sprintf("%x", sha256.Sum256(loadContractCorpus(t)))
	if digest != contractCorpusSHA256 {
		t.Fatalf("contract corpus drifted: expected %s, got %s", contractCorpusSHA256, digest)
	}
}

func contractFixtures(t *testing.T, raw []byte) map[string]map[string]any {
	t.Helper()
	var corpus struct {
		Fixtures []struct {
			Name   string         `json:"name"`
			Schema map[string]any `json:"schema"`
		} `json:"fixtures"`
	}
	if err := json.Unmarshal(raw, &corpus); err != nil {
		t.Fatal(err)
	}
	if len(corpus.Fixtures) == 0 {
		t.Fatal("contract corpus is empty")
	}
	out := make(map[string]map[string]any, len(corpus.Fixtures))
	for _, fixture := range corpus.Fixtures {
		if _, exists := out[fixture.Name]; exists {
			t.Fatalf("duplicate fixture %q", fixture.Name)
		}
		out[fixture.Name] = fixture.Schema
	}
	return out
}

func TestConfigContractFixturesDeriveExpectedHubFields(t *testing.T) {
	fixtures := contractFixtures(t, loadContractCorpus(t))
	expected := map[string][]string{
		"flat-minimal":     {"host", "token"},
		"nested-guided":    {"ip", "mode", "poll"},
		"array-of-objects": {"cameras[].name", "cameras[].password"},
		"web-auth-capture": {"signIn", "token"},
		"oauth":            {"authenticate"},
	}
	if len(fixtures) != len(expected) {
		t.Fatalf("expected %d fixtures, got %d", len(expected), len(fixtures))
	}

	for name, schema := range fixtures {
		t.Run(name, func(t *testing.T) {
			raw, err := json.Marshal(schema)
			if err != nil {
				t.Fatal(err)
			}
			issues, err := LintConfigSchema(raw)
			if err != nil {
				t.Fatalf("lint: %v", err)
			}
			if len(issues) != 0 {
				t.Fatalf("lint issues: %+v", issues)
			}
			parsed, err := ParseConfigSchema(raw)
			if err != nil {
				t.Fatalf("parse: %v", err)
			}
			paths := make([]string, 0, len(parsed.Fields))
			for _, field := range parsed.Fields {
				paths = append(paths, field.Path)
			}
			sort.Strings(paths)
			want := append([]string(nil), expected[name]...)
			sort.Strings(want)
			if fmt.Sprint(paths) != fmt.Sprint(want) {
				t.Fatalf("hub paths: got %v, want %v", paths, want)
			}

			fields := map[string]*ConfigField{}
			for _, field := range parsed.Fields {
				fields[field.Path] = field
			}
			switch name {
			case "flat-minimal":
				if !fields["host"].Required || fields["host"].Type != "string" {
					t.Fatalf("host: %+v", fields["host"])
				}
				if !fields["token"].Secret() {
					t.Fatalf("token should be a secret: %+v", fields["token"])
				}
			case "nested-guided":
				if fields["mode"].Type != "string" || len(fields["mode"].Enum) != 2 {
					t.Fatalf("mode enum: %+v", fields["mode"])
				}
				if fields["ip"].ShowWhen == nil || fields["poll"].Type != "integer" || !fields["poll"].Advanced {
					t.Fatalf("metadata lost: ip=%+v poll=%+v", fields["ip"], fields["poll"])
				}
			case "array-of-objects":
				if !fields["cameras[].name"].Required || !fields["cameras[].password"].Secret() {
					t.Fatalf("array item fields lost: %+v", fields)
				}
			case "web-auth-capture":
				if fields["signIn"].Type != "web_auth_capture" || !fields["token"].Secret() {
					t.Fatalf("auth fields lost: %+v", fields)
				}
			case "oauth":
				if fields["authenticate"].Type != "oauth_url" {
					t.Fatalf("oauth type: %+v", fields["authenticate"])
				}
			}
		})
	}
}
