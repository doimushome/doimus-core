package coerce

import (
	"encoding/json"
	"math"
	"testing"
)

func TestFloat(t *testing.T) {
	tests := []struct {
		input any
		want  float64
		ok    bool
	}{
		{float64(3.14), 3.14, true},
		{float64(-1.5), -1.5, true},
		{float32(2.5), 2.5, true},
		{int(42), 42, true},
		{int64(100), 100, true},
		{int32(50), 50, true},
		{uint(10), 10, true},
		{uint64(99), 99, true},
		{uint32(33), 33, true},
		{json.Number("7.5"), 7.5, true},
		{json.Number("nope"), 0, false},
		{true, 0, false},
		{"42", 0, false},
		{nil, 0, false},
	}
	for _, tc := range tests {
		got, ok := Float(tc.input)
		if ok != tc.ok {
			t.Errorf("Float(%#v) ok = %v; want %v", tc.input, ok, tc.ok)
			continue
		}
		if ok && math.Abs(got-tc.want) > 0.001 {
			t.Errorf("Float(%#v) = %v; want %v", tc.input, got, tc.want)
		}
	}
}

func TestBool(t *testing.T) {
	tests := []struct {
		input any
		want  bool
		ok    bool
	}{
		{true, true, true},
		{false, false, true},
		{float64(1), true, true},
		{float64(0), false, true},
		{float32(1), true, true},
		{int(1), true, true},
		{int(0), false, true},
		{int64(1), true, true},
		{"1", true, true},
		{"true", true, true},
		{"0", false, true},
		{"false", false, true},
		{nil, false, false},
	}
	for _, tc := range tests {
		got, ok := Bool(tc.input)
		if ok != tc.ok {
			t.Errorf("Bool(%#v) ok = %v; want %v", tc.input, ok, tc.ok)
			continue
		}
		if got != tc.want {
			t.Errorf("Bool(%#v) = %v; want %v", tc.input, got, tc.want)
		}
	}
}
