// Package coerce converts the loosely typed values that reach the hub — plugin
// states, client payloads, stored JSON — into the numbers and booleans the
// hub works with.
//
// Plugins disagree on the shape of the same value: a plugin reports occupancy
// as 1/0 while another reports true/false, a temperature arrives as a JSON
// number and the same number as a Go int. The hub therefore coerces at the
// edges instead of asking every caller to know every shape.
package coerce

import (
	"encoding/json"
	"reflect"
)

// Float converts a value to a float64 when it has a numeric shape. The second
// return reports whether the value had one.
func Float(v any) (float64, bool) {
	switch n := v.(type) {
	case float64:
		return n, true
	case float32:
		return float64(n), true
	case int:
		return float64(n), true
	case int32:
		return float64(n), true
	case int64:
		return float64(n), true
	case uint:
		return float64(n), true
	case uint32:
		return float64(n), true
	case uint64:
		return float64(n), true
	case json.Number:
		f, err := n.Float64()
		return f, err == nil
	}
	return 0, false
}

// Equal compares two values for equality, normalizing JSON numbers: a float64
// holding a whole number matches its integer forms, and json.Number decodes
// before comparing. Used wherever a config value, a rule threshold and a live
// device state meet.
func Equal(a, b any) bool {
	if af, ok := Float(a); ok {
		bf, ok := Float(b)
		return ok && af == bf
	}
	return reflect.DeepEqual(a, b)
}

// Bool converts a value to a bool when it has a boolean shape: a bool itself,
// a number (zero is false) or the strings "1" and "true". The second return
// reports whether the value had one.
func Bool(v any) (bool, bool) {
	switch x := v.(type) {
	case bool:
		return x, true
	case float64:
		return x != 0, true
	case float32:
		return x != 0, true
	case int:
		return x != 0, true
	case int32:
		return x != 0, true
	case int64:
		return x != 0, true
	case string:
		return x == "1" || x == "true", true
	}
	return false, false
}
