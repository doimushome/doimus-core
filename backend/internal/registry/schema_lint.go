package registry

import (
	"encoding/json"
	"fmt"
	"sort"
)

type SchemaIssue struct {
	Path    string
	Code    string
	Message string
}

var schemaRootKeys = map[string]bool{
	"type": true, "title": true, "description": true, "properties": true,
	"required": true, "groups": true, "anyOf": true,
}

var schemaFieldKeys = map[string]bool{
	"type": true, "title": true, "description": true, "required": true,
	"default": true, "placeholder": true, "format": true, "enum": true,
	"oneOf": true, "anyOf": true, "minimum": true, "maximum": true,
	"minLength": true, "maxLength": true, "pattern": true, "items": true,
	"properties": true, "advanced": true, "showWhen": true, "discover": true,
	"add": true, "group": true, "groups": true, "helpUrl": true,
	"buttonLabel": true, "doneLabel": true, "url": true,
	"successUrlContains": true, "extractScript": true, "capture": true,
	"webAuth": true, "script": true, "condition": true,
	// oauth_url provider key (plugin with several OAuth providers)
	"provider": true,
	// web_login declaration keys (sibling of web_auth_capture):
	// the field names the plugin actions the hub setup page may drive.
	"action": true, "codeAction": true, "statusAction": true,
	"fields": true, "submitLabel": true,
}

var schemaTypes = map[string]bool{
	"string": true, "integer": true, "number": true, "boolean": true,
	"array": true, "object": true, "secret": true,
	"oauth_url": true, "web_auth_capture": true, "web_login": true,
}

var showWhenKeys = map[string]bool{
	"field": true, "equals": true, "notEquals": true, "in": true, "notIn": true,
}

var webLoginFieldKeys = map[string]bool{
	"name": true, "label": true, "type": true, "placeholder": true, "autocomplete": true,
}

var discoverKeys = map[string]bool{
	"action": true, "params": true, "valueKey": true, "labelKey": true, "hint": true,
}

func LintConfigSchema(raw []byte) ([]SchemaIssue, error) {
	var root map[string]any
	if err := json.Unmarshal(raw, &root); err != nil {
		return nil, fmt.Errorf("parse config schema: %w", err)
	}
	schemaObj, ok := root["schema"].(map[string]any)
	if !ok {
		return []SchemaIssue{{Path: "$", Code: "missing_schema", Message: "config schema has no 'schema' object"}}, nil
	}

	issues := []SchemaIssue{}
	path := "$.schema"
	expectKind(path, schemaObj, "type", "string", &issues)
	if typ := stringOf(schemaObj["type"]); typ != "" && typ != "object" {
		issues = append(issues, SchemaIssue{Path: path + ".type", Code: "invalid_shape", Message: fmt.Sprintf("schema type must be 'object', got %q", typ)})
	}
	expectKind(path, schemaObj, "title", "string", &issues)
	expectKind(path, schemaObj, "description", "string", &issues)
	expectKind(path, schemaObj, "required", "string_array", &issues)
	lintGroups(path+".groups", schemaObj["groups"], &issues)

	if _, ok := schemaObj["anyOf"]; ok {
		issues = append(issues, SchemaIssue{Path: path, Code: "unsupported_keyword", Message: "anyOf is not evaluated by the hub or the app; use oneOf or describe the choice"})
	}

	props, hasProps := schemaObj["properties"]
	if hasProps {
		propMap, ok := props.(map[string]any)
		if !ok {
			issues = append(issues, SchemaIssue{Path: path + ".properties", Code: "invalid_shape", Message: "properties must be an object"})
		} else {
			for key := range schemaObj {
				if !schemaRootKeys[key] {
					issues = append(issues, SchemaIssue{Path: path, Code: "unknown_keyword", Message: fmt.Sprintf("unknown schema keyword %q", key)})
				}
			}
			for name, child := range propMap {
				lintSchemaField(path+"."+name, child, &issues)
			}
		}
	} else {
		for name, child := range schemaObj {
			if schemaRootKeys[name] {
				continue
			}
			lintSchemaField(path+"."+name, child, &issues)
		}
	}

	sort.Slice(issues, func(i, j int) bool {
		if issues[i].Path != issues[j].Path {
			return issues[i].Path < issues[j].Path
		}
		return issues[i].Code < issues[j].Code
	})
	return issues, nil
}

func lintGroups(path string, value any, issues *[]SchemaIssue) {
	if value == nil {
		return
	}
	groups, ok := value.(map[string]any)
	if !ok {
		*issues = append(*issues, SchemaIssue{Path: path, Code: "invalid_shape", Message: "groups must be an object"})
		return
	}
	for key, group := range groups {
		obj, ok := group.(map[string]any)
		if !ok {
			*issues = append(*issues, SchemaIssue{Path: path + "." + key, Code: "invalid_shape", Message: "each group must be an object"})
			continue
		}
		expectKind(path+"."+key, obj, "title", "string", issues)
		expectKind(path+"."+key, obj, "description", "string", issues)
	}
}

func lintSchemaField(path string, value any, issues *[]SchemaIssue) {
	obj, ok := value.(map[string]any)
	if !ok {
		*issues = append(*issues, SchemaIssue{Path: path, Code: "invalid_field", Message: "field must be an object"})
		return
	}

	for key := range obj {
		if !schemaFieldKeys[key] {
			*issues = append(*issues, SchemaIssue{Path: path, Code: "unknown_keyword", Message: fmt.Sprintf("unknown field keyword %q", key)})
			continue
		}
		if key == "anyOf" {
			*issues = append(*issues, SchemaIssue{Path: path, Code: "unsupported_keyword", Message: "anyOf is not evaluated by the hub or the app"})
		}
	}
	if cond, exists := obj["condition"]; exists {
		if _, ok := cond.(map[string]any); !ok && cond != nil {
			*issues = append(*issues, SchemaIssue{Path: path + ".condition", Code: "invalid_shape", Message: "condition must be an object"})
		}
	}
	if hasLegacyCondition(obj) {
		*issues = append(*issues, SchemaIssue{Path: path, Code: "legacy_condition", Message: "condition.functionBody is only understood by the app; use showWhen"})
	}

	expectKind(path, obj, "type", "string", issues)
	typ := stringOf(obj["type"])
	if typ == "" {
		typ = "string"
	}
	if !schemaTypes[typ] {
		*issues = append(*issues, SchemaIssue{Path: path, Code: "unknown_type", Message: fmt.Sprintf("unknown field type %q", typ)})
	}

	expectKind(path, obj, "format", "string", issues)
	if format := stringOf(obj["format"]); format != "" && format != "password" {
		*issues = append(*issues, SchemaIssue{Path: path, Code: "inert_format", Message: fmt.Sprintf("format %q has no effect; only 'password' is supported", format)})
	}

	for _, key := range []string{"title", "description", "placeholder", "helpUrl", "group", "add", "pattern", "buttonLabel", "doneLabel", "url", "successUrlContains", "extractScript", "script", "action", "codeAction", "statusAction", "submitLabel"} {
		expectKind(path, obj, key, "string", issues)
	}
	expectRequired(path, obj, issues)
	expectKind(path, obj, "advanced", "boolean", issues)
	expectKind(path, obj, "minimum", "number", issues)
	expectKind(path, obj, "maximum", "number", issues)
	expectKind(path, obj, "minLength", "number", issues)
	expectKind(path, obj, "maxLength", "number", issues)

	lintEnum(path, obj["enum"], issues)
	if oneOf, exists := obj["oneOf"]; exists {
		list, ok := oneOf.([]any)
		if !ok {
			*issues = append(*issues, SchemaIssue{Path: path + ".oneOf", Code: "invalid_shape", Message: "oneOf must be an array"})
		} else {
			for i, option := range list {
				lintSchemaField(fmt.Sprintf("%s.oneOf[%d]", path, i), option, issues)
			}
		}
	}

	if props, exists := obj["properties"]; exists {
		propMap, ok := props.(map[string]any)
		if !ok {
			*issues = append(*issues, SchemaIssue{Path: path + ".properties", Code: "invalid_shape", Message: "properties must be an object"})
		} else {
			for name, child := range propMap {
				lintSchemaField(path+"."+name, child, issues)
			}
		}
	}
	if items, exists := obj["items"]; exists {
		itemObj, ok := items.(map[string]any)
		if !ok && items != nil {
			*issues = append(*issues, SchemaIssue{Path: path + ".items", Code: "invalid_shape", Message: "items must be an object"})
		} else if ok {
			lintSchemaField(path+"[]", itemObj, issues)
		}
	}
	lintGroups(path+".groups", obj["groups"], issues)

	if sw, exists := obj["showWhen"]; exists {
		swObj, ok := sw.(map[string]any)
		if !ok || sw == nil {
			*issues = append(*issues, SchemaIssue{Path: path + ".showWhen", Code: "invalid_shape", Message: "showWhen must be an object"})
		} else {
			expectKind(path+".showWhen", swObj, "field", "string", issues)
			if stringOf(swObj["field"]) == "" {
				*issues = append(*issues, SchemaIssue{Path: path + ".showWhen", Code: "invalid_shape", Message: "showWhen needs a field"})
			}
			for key := range swObj {
				if !showWhenKeys[key] {
					*issues = append(*issues, SchemaIssue{Path: path + ".showWhen", Code: "unknown_keyword", Message: fmt.Sprintf("unknown showWhen operator %q", key)})
				}
			}
			expectKind(path+".showWhen", swObj, "in", "array", issues)
			expectKind(path+".showWhen", swObj, "notIn", "array", issues)
		}
	}

	if discover, exists := obj["discover"]; exists {
		discObj, ok := discover.(map[string]any)
		if !ok || discover == nil {
			*issues = append(*issues, SchemaIssue{Path: path + ".discover", Code: "invalid_shape", Message: "discover must be an object"})
		} else {
			for key := range discObj {
				if !discoverKeys[key] {
					*issues = append(*issues, SchemaIssue{Path: path + ".discover", Code: "unknown_keyword", Message: fmt.Sprintf("unknown discover key %q", key)})
				}
			}
			expectKind(path+".discover", discObj, "action", "string", issues)
			expectKind(path+".discover", discObj, "valueKey", "string", issues)
			expectKind(path+".discover", discObj, "labelKey", "string", issues)
			if params, ok := discObj["params"]; ok {
				if _, ok := params.(map[string]any); !ok && params != nil {
					*issues = append(*issues, SchemaIssue{Path: path + ".discover.params", Code: "invalid_shape", Message: "discover params must be an object"})
				}
			}
		}
	}

	if fields, exists := obj["fields"]; exists {
		list, ok := fields.([]any)
		if !ok || fields == nil {
			*issues = append(*issues, SchemaIssue{Path: path + ".fields", Code: "invalid_shape", Message: "fields must be an array"})
		} else {
			for i, item := range list {
				fp := fmt.Sprintf("%s.fields[%d]", path, i)
				fobj, ok := item.(map[string]any)
				if !ok {
					*issues = append(*issues, SchemaIssue{Path: fp, Code: "invalid_shape", Message: "each field must be an object"})
					continue
				}
				for key := range fobj {
					if !webLoginFieldKeys[key] {
						*issues = append(*issues, SchemaIssue{Path: fp, Code: "unknown_keyword", Message: fmt.Sprintf("unknown web_login field key %q", key)})
					}
				}
				if stringOf(fobj["name"]) == "" {
					*issues = append(*issues, SchemaIssue{Path: fp, Code: "invalid_shape", Message: "web_login field needs a name"})
				}
				for _, subKey := range []string{"name", "label", "type", "placeholder", "autocomplete"} {
					expectKind(fp, fobj, subKey, "string", issues)
				}
			}
		}
	}

	for _, key := range []string{"capture", "webAuth"} {
		if nested, exists := obj[key]; exists {
			nestedObj, ok := nested.(map[string]any)
			if !ok || nested == nil {
				*issues = append(*issues, SchemaIssue{Path: path + "." + key, Code: "invalid_shape", Message: key + " must be an object"})
				continue
			}
			for _, subKey := range []string{"url", "extractScript", "script", "successUrlContains", "buttonLabel", "doneLabel"} {
				expectKind(path+"."+key, nestedObj, subKey, "string", issues)
			}
		}
	}
}

func lintEnum(path string, value any, issues *[]SchemaIssue) {
	if value == nil {
		return
	}
	list, ok := value.([]any)
	if !ok {
		*issues = append(*issues, SchemaIssue{Path: path + ".enum", Code: "invalid_shape", Message: "enum must be an array"})
		return
	}
	for _, item := range list {
		s, ok := item.(string)
		if !ok {
			*issues = append(*issues, SchemaIssue{Path: path + ".enum", Code: "invalid_shape", Message: "enum values must be strings"})
			continue
		}
		if s == "" {
			*issues = append(*issues, SchemaIssue{Path: path, Code: "empty_enum", Message: "an empty enum value is silently dropped by both the hub and the app"})
		}
	}
}

func expectKind(path string, obj map[string]any, key, kind string, issues *[]SchemaIssue) {
	value, exists := obj[key]
	if !exists || value == nil {
		return
	}
	ok := false
	switch kind {
	case "string":
		_, ok = value.(string)
	case "boolean":
		_, ok = value.(bool)
	case "number":
		_, ok = value.(float64)
	case "array":
		_, ok = value.([]any)
	case "string_array":
		list, isList := value.([]any)
		if isList {
			ok = true
			for _, item := range list {
				if _, isString := item.(string); !isString {
					ok = false
					break
				}
			}
		}
	}
	if !ok {
		*issues = append(*issues, SchemaIssue{Path: path + "." + key, Code: "invalid_shape", Message: fmt.Sprintf("%s has the wrong shape (want %s)", key, kind)})
	}
}

func expectRequired(path string, obj map[string]any, issues *[]SchemaIssue) {
	value, exists := obj["required"]
	if !exists || value == nil {
		return
	}
	if list, ok := value.([]any); ok {
		for _, item := range list {
			if _, ok := item.(string); !ok {
				*issues = append(*issues, SchemaIssue{Path: path + ".required", Code: "invalid_shape", Message: "required arrays must contain strings"})
				return
			}
		}
		return
	}
	if _, ok := value.(bool); !ok {
		*issues = append(*issues, SchemaIssue{Path: path + ".required", Code: "invalid_shape", Message: "required must be a boolean or an array of strings"})
	}
}
