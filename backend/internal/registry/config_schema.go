package registry

import (
	"encoding/json"
	"fmt"
	"os"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/doimus/backend/internal/coerce"
)

// ConfigField is one leaf of a plugin's config form, flattened to a dotted
// path with "[]" standing in for an array index — e.g. "options.local.subnet",
// "cameras[].password", "devices" (a scalar array).
//
// The paths must stay identical to the ones the mobile renderer derives from
// the same file (composeApp .../PluginConfigSheet.kt), or hub-side validation
// would reject values the app happily produced.
type ConfigField struct {
	Path      string
	Type      string
	ItemType  string // for scalar arrays: the element type
	Format    string
	Required  bool
	Advanced  bool
	Enum      []string
	Pattern   string
	Minimum   *float64
	Maximum   *float64
	MaxLength *int
	ShowWhen  *ShowWhen

	// Conditional marks a field carrying a legacy `condition.functionBody`
	// expression. The hub cannot evaluate a JS expression, so required is not
	// enforced for those fields — only the app knows whether they are visible.
	Conditional bool
}

// Secret reports whether a value must be masked in the app and redacted before
// it leaves the hub.
func (f *ConfigField) Secret() bool {
	return f.Format == "password" || f.Type == "secret"
}

// ShowWhen is the declarative visibility rule understood by both the app and
// the hub. It replaces the legacy `condition.functionBody` form, which only the
// app could evaluate.
type ShowWhen struct {
	Field     string `json:"field"`
	Equals    any    `json:"equals,omitempty"`
	NotEquals any    `json:"notEquals,omitempty"`
	In        []any  `json:"in,omitempty"`
	NotIn     []any  `json:"notIn,omitempty"`
}

// ConfigSchema is a parsed config.schema.json.
type ConfigSchema struct {
	Fields   []*ConfigField
	byPath   map[string]*ConfigField
	matchers []schemaMatcher
}

type schemaMatcher struct {
	field *ConfigField
	re    *regexp.Regexp
}

// ParseConfigSchema accepts both schema shapes plugins use:
//
//	{ "schema": { "type": "object", "properties": { "field": {...} } } }
//	{ "schema": { "field": {...} } }
func ParseConfigSchema(raw []byte) (*ConfigSchema, error) {
	var root map[string]any
	if err := json.Unmarshal(raw, &root); err != nil {
		return nil, fmt.Errorf("parse config schema: %w", err)
	}
	schemaObj, ok := root["schema"].(map[string]any)
	if !ok {
		return nil, fmt.Errorf("config schema has no 'schema' object")
	}
	top := schemaObj
	if props, ok := schemaObj["properties"].(map[string]any); ok {
		top = props
	}

	s := &ConfigSchema{byPath: make(map[string]*ConfigField)}

	// JSON-Schema also allows a top-level `required: ["a","b"]`. A couple of
	// plugins use that form, so honour it alongside the per-field boolean.
	requiredTop := map[string]bool{}
	if list, ok := schemaObj["required"].([]any); ok {
		for _, v := range list {
			if name, ok := v.(string); ok {
				requiredTop[name] = true
			}
		}
	}

	var visit func(path string, obj map[string]any, conditional bool)
	visit = func(path string, obj map[string]any, conditional bool) {
		typ, _ := obj["type"].(string)
		if typ == "" {
			typ = "string"
		}
		conditional = conditional || hasLegacyCondition(obj)

		field := &ConfigField{
			Path:        path,
			Type:        typ,
			Format:      stringOf(obj["format"]),
			Conditional: conditional,
			Advanced:    obj["advanced"] == true,
			Pattern:     stringOf(obj["pattern"]),
		}
		if req, ok := obj["required"].(bool); ok && req {
			field.Required = true
		}
		if sw, ok := obj["showWhen"].(map[string]any); ok {
			field.ShowWhen = parseShowWhen(sw)
		}
		field.Enum = collectEnum(obj)
		if min, ok := coerce.Float(obj["minimum"]); ok {
			field.Minimum = &min
		}
		if max, ok := coerce.Float(obj["maximum"]); ok {
			field.Maximum = &max
		}
		if maxLen, ok := coerce.Float(obj["maxLength"]); ok && maxLen >= 0 {
			n := int(maxLen)
			field.MaxLength = &n
		}

		switch typ {
		case "object":
			if props, ok := obj["properties"].(map[string]any); ok && len(props) > 0 {
				for key, child := range props {
					if childObj, ok := child.(map[string]any); ok {
						visit(childPath(path, key), childObj, conditional)
					}
				}
				return
			}
		case "array":
			items, _ := obj["items"].(map[string]any)
			if props, ok := items["properties"].(map[string]any); ok && len(props) > 0 {
				for key, child := range props {
					if childObj, ok := child.(map[string]any); ok {
						visit(path+"[]."+key, childObj, conditional)
					}
				}
				return
			}
			field.ItemType, _ = items["type"].(string)
			if field.ItemType == "" {
				field.ItemType = "string"
			}
		}

		s.Fields = append(s.Fields, field)
		s.byPath[field.Path] = field
	}

	for key, child := range top {
		obj, ok := child.(map[string]any)
		if !ok {
			continue
		}
		visit(key, obj, false)
	}

	// Apply the top-level required array to the fields it names.
	for name := range requiredTop {
		if f, ok := s.byPath[name]; ok {
			f.Required = true
		}
	}

	// Paths containing an array placeholder need a regex matcher, so a concrete
	// key like "cameras[0].password" can be resolved back to the schema field.
	for _, f := range s.Fields {
		if strings.Contains(f.Path, "[]") {
			s.matchers = append(s.matchers, schemaMatcher{field: f, re: pathRegex(f.Path)})
		}
	}

	return s, nil
}

// Field resolves a concrete config path (array indices expanded) to its schema
// field, or nil when the key is not declared. Scalar-array elements resolve to
// the array field itself.
func (s *ConfigSchema) Field(path string) *ConfigField {
	if s == nil {
		return nil
	}
	if f, ok := s.byPath[path]; ok {
		return f
	}
	for _, m := range s.matchers {
		if m.re.MatchString(path) {
			return m.field
		}
	}
	// devices[0] → devices, when devices is a scalar array.
	if idx := strings.LastIndex(path, "["); idx > 0 && strings.HasSuffix(path, "]") {
		if f, ok := s.byPath[path[:idx]]; ok && f.Type == "array" {
			return f
		}
	}
	return nil
}

func hasLegacyCondition(obj map[string]any) bool {
	cond, ok := obj["condition"].(map[string]any)
	if !ok {
		return false
	}
	body, _ := cond["functionBody"].(string)
	return strings.TrimSpace(body) != ""
}

func parseShowWhen(raw map[string]any) *ShowWhen {
	sw := &ShowWhen{Field: stringOf(raw["field"])}
	if sw.Field == "" {
		return nil
	}
	sw.Equals = raw["equals"]
	sw.NotEquals = raw["notEquals"]
	if list, ok := raw["in"].([]any); ok {
		sw.In = list
	}
	if list, ok := raw["notIn"].([]any); ok {
		sw.NotIn = list
	}
	return sw
}

func collectEnum(obj map[string]any) []string {
	var out []string
	add := func(v any, ok bool) {
		if !ok {
			return
		}
		if list, ok := v.([]any); ok {
			for _, item := range list {
				if s, ok := item.(string); ok && s != "" {
					out = append(out, s)
				}
			}
		}
	}
	add(obj["enum"], true)
	if oneOf, ok := obj["oneOf"].([]any); ok {
		for _, item := range oneOf {
			if obj, ok := item.(map[string]any); ok {
				add(obj["enum"], true)
			}
		}
	}
	return out
}

func childPath(parent, key string) string {
	if parent == "" {
		return key
	}
	return parent + "." + key
}

func pathRegex(schemaPath string) *regexp.Regexp {
	parts := strings.Split(schemaPath, "[]")
	for i, p := range parts {
		parts[i] = regexp.QuoteMeta(p)
	}
	return regexp.MustCompile(`^` + strings.Join(parts, `\[\d+\]`) + `$`)
}

func stringOf(v any) string {
	s, _ := v.(string)
	return s
}

type cachedSchema struct {
	modTime time.Time
	size    int64
	schema  *ConfigSchema
	err     error
}

var schemaCache sync.Map

// LoadConfigSchema reads and parses a config.schema.json, memoising the result
// until the file changes on disk (so a plugin update picks up the new schema
// without a hub restart).
func LoadConfigSchema(path string) (*ConfigSchema, error) {
	fi, err := os.Stat(path)
	if err != nil {
		return nil, err
	}
	if cached, ok := schemaCache.Load(path); ok {
		c := cached.(cachedSchema)
		if c.size == fi.Size() && c.modTime.Equal(fi.ModTime()) {
			return c.schema, c.err
		}
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read config schema: %w", err)
	}
	schema, perr := ParseConfigSchema(raw)
	schemaCache.Store(path, cachedSchema{modTime: fi.ModTime(), size: fi.Size(), schema: schema, err: perr})
	return schema, perr
}
