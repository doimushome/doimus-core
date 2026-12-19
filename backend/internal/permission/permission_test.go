package permission

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"
)

func TestValid_DedupesAndPreservesOrder(t *testing.T) {
	got, err := Valid([]string{"voice", "camera", "voice", " camera "})
	if err != nil {
		t.Fatalf("Valid: %v", err)
	}
	if want := []string{"voice", "camera"}; !reflect.DeepEqual(got, want) {
		t.Errorf("Valid = %v; want %v", got, want)
	}
}

func TestValid_RejectsUnknownKey(t *testing.T) {
	_, err := Valid([]string{"voice", "teleport"})
	if err == nil {
		t.Fatal("Valid accepted an unknown permission")
	}
	if !strings.Contains(err.Error(), "teleport") {
		t.Errorf("error should name the offending key, got: %v", err)
	}
}

// Valid must return an empty slice rather than nil so callers that persist or
// encode the result never produce a JSON null.
func TestValid_EmptyInputIsEmptySlice(t *testing.T) {
	got, err := Valid(nil)
	if err != nil {
		t.Fatalf("Valid(nil): %v", err)
	}
	if got == nil {
		t.Fatal("Valid(nil) returned nil; want empty slice")
	}
	if len(got) != 0 {
		t.Errorf("Valid(nil) = %v; want empty", got)
	}
}

// The whole point of Resolve: an empty set must encode as [] and never null,
// because clients decode every plugin at once and a null aborts the lot.
func TestResolve_EmptyMarshalsAsArray(t *testing.T) {
	for _, in := range [][]string{nil, {}} {
		got := Resolve(in)
		if got == nil {
			t.Fatal("Resolve returned nil; want empty slice")
		}
		b, err := json.Marshal(got)
		if err != nil {
			t.Fatalf("marshal: %v", err)
		}
		if string(b) != "[]" {
			t.Errorf("Resolve(%v) marshalled to %s; want []", in, b)
		}
	}
}

func TestResolve_CarriesMetadata(t *testing.T) {
	got := Resolve([]string{"camera"})
	if len(got) != 1 {
		t.Fatalf("Resolve len = %d; want 1", len(got))
	}
	p := got[0]
	if p.Key != "camera" {
		t.Errorf("Key = %q; want camera", p.Key)
	}
	if p.Label == "" || p.Description == "" {
		t.Errorf("expected label and description to be populated, got %+v", p)
	}
	if p.OSPermission == "" {
		t.Errorf("expected an os_permission hint, got %+v", p)
	}
}

// Unknown keys survive so unexpected data stays visible instead of vanishing.
func TestResolve_PassesThroughUnknownKey(t *testing.T) {
	got := Resolve([]string{"teleport"})
	if len(got) != 1 {
		t.Fatalf("Resolve len = %d; want 1", len(got))
	}
	if got[0].Key != "teleport" || got[0].Label == "" {
		t.Errorf("unknown key should be preserved with a usable label, got %+v", got[0])
	}
}

// The API field must be snake_case to match PluginPermission in the mobile app.
func TestResolve_JSONFieldNames(t *testing.T) {
	b, err := json.Marshal(Resolve([]string{"voice"}))
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	for _, want := range []string{`"key"`, `"label"`, `"description"`, `"required"`, `"os_permission"`} {
		if !strings.Contains(string(b), want) {
			t.Errorf("marshalled permission %s is missing %s", b, want)
		}
	}
}

func TestKeys_DedupesAndDropsEmpty(t *testing.T) {
	got := Keys([]Permission{{Key: "voice"}, {Key: ""}, {Key: "voice"}, {Key: "camera"}})
	if want := []string{"voice", "camera"}; !reflect.DeepEqual(got, want) {
		t.Errorf("Keys = %v; want %v", got, want)
	}
	if Keys(nil) == nil {
		t.Error("Keys(nil) returned nil; want empty slice")
	}
}

// KeysFromJSON reads the persisted column, which has held three shapes over
// time: empty, the literal "null", and a key array.
func TestKeysFromJSON_TolerantOfLegacyValues(t *testing.T) {
	cases := []struct {
		name string
		raw  string
		want []string
	}{
		{"empty", "", []string{}},
		{"null literal", "null", []string{}},
		{"key array", `["voice","camera"]`, []string{"voice", "camera"}},
		{"object array", `[{"key":"voice"}]`, []string{"voice"}},
		{"unparseable", "{not json", []string{}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := KeysFromJSON(tc.raw)
			if got == nil {
				t.Fatal("returned nil; want empty slice")
			}
			if !reflect.DeepEqual(got, tc.want) {
				t.Errorf("KeysFromJSON(%q) = %v; want %v", tc.raw, got, tc.want)
			}
		})
	}
}

// Every allowlisted key must resolve to metadata, otherwise a plugin could
// declare a permission the app cannot render.
func TestCatalog_EveryKeyResolves(t *testing.T) {
	for _, key := range SortedKeys() {
		p, ok := Catalog[key]
		if !ok {
			t.Fatalf("SortedKeys listed %q but Catalog has no entry", key)
		}
		if p.Key != key {
			t.Errorf("Catalog[%q].Key = %q; want %q", key, p.Key, key)
		}
		if p.Label == "" || p.Description == "" {
			t.Errorf("Catalog[%q] is missing label/description", key)
		}
	}
}
