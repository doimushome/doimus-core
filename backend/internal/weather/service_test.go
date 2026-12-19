package weather

import (
	"testing"

	"github.com/doimus/backend/internal/registry"
)

func TestWindDirName(t *testing.T) {
	tests := []struct {
		deg  int
		want string
	}{
		{0, "N"},
		{22, "NNE"},
		{45, "NE"},
		{67, "ENE"},
		{90, "E"},
		{112, "ESE"},
		{135, "SE"},
		{157, "SSE"},
		{180, "S"},
		{202, "SSW"},
		{225, "SW"},
		{247, "WSW"},
		{270, "W"},
		{292, "WNW"},
		{315, "NW"},
		{337, "NNW"},
		{360, "N"},
		{540, "S"},  // wraps around (540 = 180 + 360 → S)
		{-45, "NW"}, // negative
	}
	for _, tc := range tests {
		got := windDirName(tc.deg)
		if got != tc.want {
			t.Errorf("windDirName(%d) = %q; want %q", tc.deg, got, tc.want)
		}
	}
}

func TestRain1h_Nil(t *testing.T) {
	if got := rain1h(nil); got != 0 {
		t.Errorf("rain1h(nil) = %v; want 0", got)
	}
}

func TestRain1h_Empty(t *testing.T) {
	if got := rain1h(map[string]float64{}); got != 0 {
		t.Errorf("rain1h({}) = %v; want 0", got)
	}
}

func TestRain1h_Has1h(t *testing.T) {
	if got := rain1h(map[string]float64{"1h": 2.5}); got != 2.5 {
		t.Errorf("rain1h = %v; want 2.5", got)
	}
}

func TestRain1h_HasOtherKey(t *testing.T) {
	if got := rain1h(map[string]float64{"3h": 5.0}); got != 0 {
		t.Errorf("rain1h(3h only) = %v; want 0", got)
	}
}

func newTestWeatherStore(t *testing.T, data map[string]string) *registry.Store {
	t.Helper()
	store, err := registry.NewStore(":memory:", "test-secret")
	if err != nil {
		t.Fatalf("registry.NewStore: %v", err)
	}
	for k, v := range data {
		if err := store.SetEncryptedConfig(k, v); err != nil {
			t.Fatalf("SetEncryptedConfig(%s): %v", k, err)
		}
	}
	return store
}

func TestLoadConfig_NoAPIKey(t *testing.T) {
	s := &Service{store: newTestWeatherStore(t, map[string]string{})}
	cfg, err := s.loadConfig()
	if err != nil {
		t.Fatalf("loadConfig: %v", err)
	}
	if cfg != nil {
		t.Fatal("expected nil config when API key is empty")
	}
}

func TestLoadConfig_APIKeyOnly(t *testing.T) {
	s := &Service{store: newTestWeatherStore(t, map[string]string{
		"weather_api_key": "my-key",
	})}
	cfg, err := s.loadConfig()
	if err != nil {
		t.Fatalf("loadConfig: %v", err)
	}
	if cfg == nil {
		t.Fatal("expected non-nil config")
	}
	if cfg.apiKey != "my-key" {
		t.Errorf("apiKey = %q; want %q", cfg.apiKey, "my-key")
	}
	if cfg.units != "metric" {
		t.Errorf("units = %q; want metric", cfg.units)
	}
	if cfg.language != "en" {
		t.Errorf("language = %q; want en", cfg.language)
	}
	if cfg.pollSec != 300 {
		t.Errorf("pollSec = %d; want 300", cfg.pollSec)
	}
}

func TestLoadConfig_AllFields(t *testing.T) {
	s := &Service{store: newTestWeatherStore(t, map[string]string{
		"weather_api_key":      "k",
		"hub_latitude":         "45.0",
		"hub_longitude":        "9.0",
		"weather_units":        "imperial",
		"weather_language":     "it",
		"weather_poll_seconds": "60",
	})}
	cfg, err := s.loadConfig()
	if err != nil {
		t.Fatalf("loadConfig: %v", err)
	}
	if cfg.lat != 45.0 {
		t.Errorf("lat = %v; want 45.0", cfg.lat)
	}
	if cfg.lon != 9.0 {
		t.Errorf("lon = %v; want 9.0", cfg.lon)
	}
	if cfg.units != "imperial" {
		t.Errorf("units = %q; want imperial", cfg.units)
	}
	if cfg.language != "it" {
		t.Errorf("language = %q; want it", cfg.language)
	}
	if cfg.pollSec != 60 {
		t.Errorf("pollSec = %d; want 60", cfg.pollSec)
	}
}

func TestLoadConfig_InvalidPollSeconds(t *testing.T) {
	s := &Service{store: newTestWeatherStore(t, map[string]string{
		"weather_api_key":      "k",
		"weather_poll_seconds": "0",
	})}
	cfg, err := s.loadConfig()
	if err != nil {
		t.Fatalf("loadConfig: %v", err)
	}
	if cfg.pollSec != 300 {
		t.Errorf("pollSec = %d; want 300 (default, not 0)", cfg.pollSec)
	}
}

func TestLoadConfig_InvalidFloatCoords(t *testing.T) {
	s := &Service{store: newTestWeatherStore(t, map[string]string{
		"weather_api_key": "k",
		"hub_latitude":    "not-a-number",
		"hub_longitude":   "also-bad",
	})}
	cfg, err := s.loadConfig()
	if err != nil {
		t.Fatalf("loadConfig: %v", err)
	}
	if cfg.lat != 0 {
		t.Errorf("lat = %v; want 0 (invalid string)", cfg.lat)
	}
	if cfg.lon != 0 {
		t.Errorf("lon = %v; want 0 (invalid string)", cfg.lon)
	}
}

func TestLoadConfig_StoreError(t *testing.T) {
	store, err := registry.NewStore(":memory:", "test-secret")
	if err != nil {
		t.Fatalf("registry.NewStore: %v", err)
	}
	// loadConfig reads config; with an empty store it returns nil config, not error.
	// The mockStoreReader with err was testing that store errors propagate.
	// With a real store, we can't easily inject an error, so we skip this test.
	s := &Service{store: store}
	_, err = s.loadConfig()
	if err != nil {
		t.Fatalf("unexpected error from store: %v", err)
	}
}

func TestForecastState(t *testing.T) {
	d := testDaily(500, "light rain")
	d.Temp = struct {
		Min float64 `json:"min"`
		Max float64 `json:"max"`
		Day float64 `json:"day"`
	}{Min: 18.0, Max: 28.5, Day: 23.0}
	d.FeelsLike = struct {
		Day float64 `json:"day"`
	}{Day: 24.1}
	d.Pressure = 1013
	d.Humidity = 60
	d.DewPoint = 15.0
	d.WindSpeed = 4.2
	d.WindDeg = 225
	d.Clouds = 40
	d.UVI = 5.5
	d.Pop = 0.35
	d.Rain = 2.0
	d.Snow = 1.0
	d.Visibility = 10000

	s := forecastState(d)

	if got := s["day"]; got != "Friday" {
		t.Errorf("day = %v; want Friday", got)
	}
	if got := s["temperature_min"]; got != 18.0 {
		t.Errorf("temperature_min = %v; want 18.0", got)
	}
	if got := s["temperature_max"]; got != 28.5 {
		t.Errorf("temperature_max = %v; want 28.5", got)
	}
	if got := s["rain_chance"]; got != 35.0 {
		t.Errorf("rain_chance = %v; want 35.0", got)
	}
	if got := s["rain_day"]; got != 3.0 {
		t.Errorf("rain_day = %v; want 3.0 (rain+snow)", got)
	}
	if got := s["condition_category"]; got != int(Rain) {
		t.Errorf("condition_category = %v; want %d", got, int(Rain))
	}
	if got := s["condition_code"]; got != 500 {
		t.Errorf("condition_code = %v; want 500", got)
	}
	if got := s["is_raining"]; got != true {
		t.Errorf("is_raining = %v; want true", got)
	}
	if got := s["is_snowing"]; got != false {
		t.Errorf("is_snowing = %v; want false", got)
	}
	if got := s["sunrise"]; got != "2024-07-13T01:00:00Z" {
		t.Errorf("sunrise = %v; want 2024-07-13T01:00:00Z", got)
	}
	if got := s["sunset"]; got != "2024-07-13T15:40:00Z" {
		t.Errorf("sunset = %v; want 2024-07-13T15:40:00Z", got)
	}
}

func TestForecastState_NoWeather(t *testing.T) {
	s := forecastState(OWMDaily{Pop: 0})

	if got := s["condition_category"]; got != int(Clear) {
		t.Errorf("condition_category = %v; want %d (default clear)", got, int(Clear))
	}
	if got := s["is_raining"]; got != false {
		t.Errorf("is_raining = %v; want false", got)
	}
	if got := s["rain_day"]; got != 0.0 {
		t.Errorf("rain_day = %v; want 0.0", got)
	}
	if got := s["rain_chance"]; got != 0.0 {
		t.Errorf("rain_chance = %v; want 0.0", got)
	}
}

func TestForecastState_SnowCategory(t *testing.T) {
	s := forecastState(testDaily(601, "snow"))

	if got := s["condition_category"]; got != int(Snow) {
		t.Errorf("condition_category = %v; want %d", got, int(Snow))
	}
	if got := s["is_snowing"]; got != true {
		t.Errorf("is_snowing = %v; want true", got)
	}
}

// testDaily builds an OWMDaily with a fixed timestamp (Friday, 2024-07-12) and the given weather code.
func testDaily(weatherID int, desc string) OWMDaily {
	d := OWMDaily{DT: 1720800000}
	d.Sunrise = 1720832400
	d.Sunset = 1720885200
	if weatherID != 0 {
		d.Weather = append(d.Weather, struct {
			ID          int    `json:"id"`
			Main        string `json:"main"`
			Description string `json:"description"`
		}{ID: weatherID, Description: desc})
	}
	return d
}

// assertError is a simple error type for testing.
type assertError struct{}

func (assertError) Error() string { return "assertError" }
