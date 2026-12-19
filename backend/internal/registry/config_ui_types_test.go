package registry

import "testing"

func TestUIFieldTypesValidateAsString(t *testing.T) {
	raw := []byte(`{"schema":{"type":"object","properties":{"token":{"type":"secret"},"auth":{"type":"oauth_url"},"capture":{"type":"web_auth_capture"}}}}`)
	parsed, err := ParseConfigSchema(raw)
	if err != nil {
		t.Fatal(err)
	}

	for path, typ := range map[string]string{"token": "secret", "auth": "oauth_url", "capture": "web_auth_capture"} {
		t.Run(typ, func(t *testing.T) {
			errs, _ := parsed.Validate(map[string]any{path: "text"}, ValidateProvided)
			if len(errs) != 0 {
				t.Fatalf("string value rejected: %+v", errs)
			}
			errs, _ = parsed.Validate(map[string]any{path: 42.0}, ValidateProvided)
			if len(errs) != 1 || errs[0].Code != "type" {
				t.Fatalf("non-string value accepted: %+v", errs)
			}
		})
	}
}
