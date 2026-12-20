package capability

import (
	"strings"
	"testing"
)

func TestCatalogIsSortedAndHasCoreKeys(t *testing.T) {
	all := All()
	if len(all) < 10 {
		t.Fatalf("catalog too small: %d entries", len(all))
	}
	for i := 1; i < len(all); i++ {
		if all[i-1].Key >= all[i].Key {
			t.Fatalf("catalog not sorted: %q before %q", all[i-1].Key, all[i].Key)
		}
	}
	for _, key := range []string{"on", "brightness", "temperature", "power", "battery", "position"} {
		if _, ok := Lookup(key); !ok {
			t.Errorf("missing core capability %q", key)
		}
	}
}

func TestValidate(t *testing.T) {
	cases := []struct {
		key   string
		value any
		ok    bool
	}{
		{"on", true, true},
		{"on", "true", false},
		{"brightness", float64(50), true},
		{"brightness", "50", false},
		{"mode", "eco", true},
		{"mode", 1, false},
		{"custom_plugin_key", map[string]any{"anything": true}, true}, // unknown keys allowed
	}
	for _, tc := range cases {
		err := Validate(tc.key, tc.value)
		if tc.ok && err != nil {
			t.Errorf("Validate(%q, %v) = %v; want nil", tc.key, tc.value, err)
		}
		if !tc.ok && (err == nil || !strings.Contains(err.Error(), tc.key)) {
			t.Errorf("Validate(%q, %v) = %v; want error naming %q", tc.key, tc.value, err, tc.key)
		}
	}
}
