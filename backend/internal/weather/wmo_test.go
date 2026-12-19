package weather

import "testing"

func TestWMOCategory(t *testing.T) {
	tests := []struct {
		code int
		want ConditionCategory
	}{
		// Thunderstorm group (200-299)
		{200, Rain},
		{201, Rain},
		{202, Severe},
		{210, Rain},
		{212, Severe},
		{221, Severe},
		{230, Rain},
		{232, Severe},

		// Drizzle (300-399)
		{300, Drizzle},
		{301, Drizzle},
		{310, Drizzle},
		{321, Drizzle},

		// Rain (500-599)
		{500, Rain},
		{501, Rain},
		{504, Severe},
		{520, Rain},
		{531, Severe},

		// Snow (600-699)
		{600, Snow},
		{601, Snow},
		{602, Snow},
		{511, Rain}, // Freezing rain is in the rain group (500-599)
		{611, Snow},
		{621, Snow},

		// Atmosphere/Fog (700-799)
		{700, Fog},
		{711, Fog},
		{741, Fog},
		{781, Fog},

		// Clear (800)
		{800, Clear},

		// Clouds (801-804)
		{801, FewClouds},
		{802, BrokenClouds},
		{803, BrokenClouds},
		{804, Overcast},

		// Unknown / edge cases
		{0, Clear},
		{999, Clear},
		{-1, Clear},
	}
	for _, tc := range tests {
		got := WMOCategory(tc.code)
		if got != tc.want {
			t.Errorf("WMOCategory(%d) = %d; want %d", tc.code, got, tc.want)
		}
	}
}

func TestIsRaining(t *testing.T) {
	tests := []struct {
		cat  ConditionCategory
		want bool
	}{
		{Rain, true},
		{Severe, true},
		{Drizzle, true},
		{Clear, false},
		{FewClouds, false},
		{Snow, false},
		{Hail, false},
	}
	for _, tc := range tests {
		got := IsRaining(tc.cat)
		if got != tc.want {
			t.Errorf("IsRaining(%d) = %v; want %v", tc.cat, got, tc.want)
		}
	}
}

func TestIsSnowing(t *testing.T) {
	tests := []struct {
		cat  ConditionCategory
		want bool
	}{
		{Snow, true},
		{Hail, true},
		{Rain, false},
		{Drizzle, false},
		{Clear, false},
		{Severe, false},
	}
	for _, tc := range tests {
		got := IsSnowing(tc.cat)
		if got != tc.want {
			t.Errorf("IsSnowing(%d) = %v; want %v", tc.cat, got, tc.want)
		}
	}
}
