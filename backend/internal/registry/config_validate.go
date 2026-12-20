package registry

import (
	"fmt"
	"math"
	"regexp"
	"slices"
	"strings"

	"github.com/doimus/backend/internal/coerce"
)

// FieldError is one problem found in a submitted config. Path uses the same
// flattened form as ConfigField.Path so the app can attach it to the field it
// rendered (e.g. "cameras[0].password", "options.local.subnet").
type FieldError struct {
	Path    string `json:"path"`
	Code    string `json:"code"`
	Message string `json:"message"`
}

// ValidateMode decides how strict a validation pass is.
type ValidateMode int

const (
	// ValidateProvided checks only the keys actually present: types, enums,
	// ranges. Used on install, where the app deliberately sends an empty config
	// and configures the plugin afterwards.
	ValidateProvided ValidateMode = iota
	// ValidateFull additionally enforces `required` — used when the user saves
	// the config form.
	ValidateFull
)

// Validate checks a submitted config against the schema. Hard errors block the
// save; warnings (an undeclared key) are reported but allowed through, so a
// config saved by an older app or hand-edited through the advanced key/value
// editor can still be re-saved.
func (s *ConfigSchema) Validate(config map[string]any, mode ValidateMode) (errs []FieldError, warnings []FieldError) {
	if s == nil {
		return nil, nil
	}

	flat := map[string]any{}
	flattenConfig("", config, flat)

	for path, value := range flat {
		field := s.Field(path)
		if field == nil {
			warnings = append(warnings, FieldError{
				Path:    path,
				Code:    "unknown_key",
				Message: fmt.Sprintf("%q is not declared by this plugin's config schema", path),
			})
			continue
		}
		errs = append(errs, s.checkValue(field, path, value)...)
	}

	if mode == ValidateFull {
		errs = append(errs, s.checkRequired(flat)...)
	}

	return errs, warnings
}

// checkRequired enforces `required` on the fields the user can actually see.
//
// Two subtleties matter:
//   - a field whose visibility the hub cannot evaluate (a legacy
//     condition.functionBody) is never enforced here;
//   - **`required` is not enforced inside arrays.** An array row may be written
//     by the plugin rather than typed by the user — Tapo persists the cameras it
//     discovers, Tuya writes override rows carrying only the flags it changes —
//     so a row can legitimately omit fields the schema marks required for a
//     hand-entered one, and enforcing them rejected a save on an existing
//     install. The plugin validates its own rows; the hub still type-checks
//     every value it is given.
func (s *ConfigSchema) checkRequired(flat map[string]any) []FieldError {
	var errs []FieldError
	for _, field := range s.Fields {
		if !field.Required || field.Conditional || strings.Contains(field.Path, "[]") {
			continue
		}
		if !s.visible(field, flat) {
			continue
		}
		if _, present := flat[field.Path]; !present && !arrayHasElements(field, flat) {
			errs = append(errs, FieldError{Path: field.Path, Code: "required", Message: "this field is required"})
		}
	}
	return errs
}

// arrayHasElements reports whether a required array field is populated.
// flattenConfig keys array elements as "devices[0]", so the array's own path is
// absent even when it holds values.
func arrayHasElements(field *ConfigField, flat map[string]any) bool {
	if field.Type != "array" {
		return false
	}
	prefix := field.Path + "["
	for path := range flat {
		if strings.HasPrefix(path, prefix) {
			return true
		}
	}
	return false
}

// maxConfigStringLen bounds a single string config value. Credentials,
// certificates and URLs fit comfortably; an unbounded string is an easy way to
// grow the encrypted config row without limit.
const maxConfigStringLen = 64 << 10

// checkValue validates one submitted value against its field.
func (s *ConfigSchema) checkValue(field *ConfigField, path string, value any) []FieldError {
	if value == nil {
		return nil
	}
	// A scalar array element is validated against the element type, not the
	// array type.
	want := field.Type
	if path != field.Path && field.Type == "array" {
		want = field.ItemType
	}

	var out []FieldError
	fail := func(code, msg string) []FieldError {
		return append(out, FieldError{Path: path, Code: code, Message: msg})
	}

	if !typeMatches(want, value) {
		return fail("type", fmt.Sprintf("expected %s, got %s", want, describeType(value)))
	}

	switch v := value.(type) {
	case string:
		if field.MaxLength != nil && len(v) > *field.MaxLength {
			return fail("too_long", fmt.Sprintf("must be at most %d characters", *field.MaxLength))
		}
		if len(v) > maxConfigStringLen {
			return fail("too_long", fmt.Sprintf("must be at most %d characters", maxConfigStringLen))
		}
		if len(field.Enum) > 0 && !slices.Contains(field.Enum, v) {
			return fail("enum", fmt.Sprintf("must be one of: %s", strings.Join(field.Enum, ", ")))
		}
		if field.Pattern != "" {
			re, err := regexp.Compile(field.Pattern)
			if err == nil && !re.MatchString(v) {
				return fail("pattern", "does not match the expected format")
			}
		}
	case float64:
		if field.Minimum != nil && v < *field.Minimum {
			return fail("min", fmt.Sprintf("must be at least %v", *field.Minimum))
		}
		if field.Maximum != nil && v > *field.Maximum {
			return fail("max", fmt.Sprintf("must be at most %v", *field.Maximum))
		}
	}

	return out
}

// visible evaluates the declarative showWhen rule against the submitted values.
// The hub cannot evaluate the legacy JS `condition.functionBody`; those fields
// are skipped for required enforcement instead.
func (s *ConfigSchema) visible(field *ConfigField, flat map[string]any) bool {
	if field.ShowWhen == nil {
		return true
	}
	current, ok := flat[field.ShowWhen.Field]
	sw := field.ShowWhen

	if sw.Equals != nil {
		return ok && coerce.Equal(current, sw.Equals)
	}
	if sw.NotEquals != nil {
		return !ok || !coerce.Equal(current, sw.NotEquals)
	}
	if len(sw.In) > 0 {
		if !ok {
			return false
		}
		for _, candidate := range sw.In {
			if coerce.Equal(current, candidate) {
				return true
			}
		}
		return false
	}
	if len(sw.NotIn) > 0 {
		if !ok {
			return true
		}
		for _, candidate := range sw.NotIn {
			if coerce.Equal(current, candidate) {
				return false
			}
		}
		return true
	}
	return true
}

// flattenConfig turns a nested config into path → value, mirroring the app's
// own flattening: objects join with ".", arrays index with "[i]".
func flattenConfig(prefix string, value any, out map[string]any) {
	switch v := value.(type) {
	case map[string]any:
		if prefix == "" {
			for key, child := range v {
				flattenConfig(key, child, out)
			}
			return
		}
		for key, child := range v {
			flattenConfig(prefix+"."+key, child, out)
		}
	case []any:
		if len(v) == 0 {
			if prefix != "" {
				out[prefix] = v
			}
			return
		}
		for i, child := range v {
			flattenConfig(fmt.Sprintf("%s[%d]", prefix, i), child, out)
		}
	default:
		if prefix != "" {
			out[prefix] = value
		}
	}
}

func typeMatches(want string, value any) bool {
	switch want {
	case "boolean":
		_, ok := value.(bool)
		return ok
	case "integer":
		f, ok := coerce.Float(value)
		return ok && f == math.Trunc(f)
	case "number":
		_, ok := coerce.Float(value)
		return ok
	case "string", "secret", "oauth_url", "web_auth_capture", "web_login":
		_, ok := value.(string)
		return ok
	case "array":
		_, ok := value.([]any)
		return ok
	case "object":
		_, ok := value.(map[string]any)
		return ok
	}
	return true // an unrecognised type is not enforced
}

func describeType(value any) string {
	switch value.(type) {
	case bool:
		return "boolean"
	case float64, int, int64:
		return "number"
	case string:
		return "text"
	case []any:
		return "a list"
	case map[string]any:
		return "an object"
	}
	return "an unsupported value"
}
