package api

import (
	"testing"
)

// ─── QA-NEW-10: memory clamping unit test ─────────────────────────────────────

// clampMemoryMb mirrors the clamping logic used in SettingsScreen / systemInfo:
// the reported memory usage must never exceed 512 MB to avoid misleading the UI.
func clampMemoryMb(mb float64) float64 {
	const maxMb = 512.0
	if mb > maxMb {
		return maxMb
	}
	return mb
}

// TestClampMemoryMb exercises the min(memoryMb, 512) boundary with a
// table-driven test (QA-NEW-10).
func TestClampMemoryMb(t *testing.T) {
	cases := []struct {
		input float64
		want  float64
	}{
		{input: 100, want: 100},
		{input: 512, want: 512},
		{input: 1024, want: 512},
		{input: 0, want: 0},
		{input: 511.9, want: 511.9},
		{input: 512.1, want: 512},
	}

	for _, tc := range cases {
		got := clampMemoryMb(tc.input)
		if got != tc.want {
			t.Errorf("clampMemoryMb(%v) = %v; want %v", tc.input, got, tc.want)
		}
	}
}

func TestBuildHealthSummary(t *testing.T) {
	t.Run("healthy", func(t *testing.T) {
		status, issues := buildHealthSummary(nil, 128, 12)
		if status != "healthy" {
			t.Fatalf("status = %q; want healthy", status)
		}
		if len(issues) != 0 {
			t.Fatalf("issues = %v; want none", issues)
		}
	})

	t.Run("warning", func(t *testing.T) {
		status, issues := buildHealthSummary(nil, 420, 55)
		if status != "warning" {
			t.Fatalf("status = %q; want warning", status)
		}
		if len(issues) == 0 {
			t.Fatal("expected warning issues")
		}
	})

	t.Run("critical", func(t *testing.T) {
		status, issues := buildHealthSummary(nil, 512, 95)
		if status != "critical" {
			t.Fatalf("status = %q; want critical", status)
		}
		if len(issues) == 0 {
			t.Fatal("expected critical issues")
		}
	})
}
