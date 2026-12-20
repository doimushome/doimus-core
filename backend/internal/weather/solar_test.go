package weather

import (
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/doimus/backend/internal/registry"
)

const solarFixture = `{
  "utc_offset_seconds": 3600,
  "hourly": {
    "time": ["2026-12-20T00:00", "2026-12-20T10:00", "2026-12-20T11:00", "2026-12-21T10:00"],
    "shortwave_radiation": [0, 500, 250.5, 300]
  },
  "daily": {
    "time": ["2026-12-20", "2026-12-21"],
    "shortwave_radiation_sum": [7.2, 3.6]
  }
}`

func withOpenMeteo(t *testing.T, handler http.HandlerFunc) {
	t.Helper()
	srv := httptest.NewServer(handler)
	oldURL, oldClient := openMeteoBaseURL, openMeteoHTTPClient
	openMeteoBaseURL = srv.URL
	openMeteoHTTPClient = srv.Client()
	t.Cleanup(func() {
		openMeteoBaseURL, openMeteoHTTPClient = oldURL, oldClient
		srv.Close()
	})
}

func TestFetchSolarForecast_Parsing(t *testing.T) {
	withOpenMeteo(t, func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		if q.Get("latitude") != "45.0000" || q.Get("longitude") != "9.0000" {
			t.Errorf("coords = %q/%q", q.Get("latitude"), q.Get("longitude"))
		}
		if q.Get("daily") != "shortwave_radiation_sum" || q.Get("hourly") != "shortwave_radiation" {
			t.Errorf("params = %v", q)
		}
		if q.Get("timezone") != "auto" || q.Get("forecast_days") != "2" {
			t.Errorf("params = %v", q)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(solarFixture))
	})

	forecast, err := FetchSolarForecast(45, 9)
	if err != nil {
		t.Fatalf("FetchSolarForecast: %v", err)
	}
	if forecast.TodayKwhM2 != 2 || forecast.TomorrowKwhM2 != 1 {
		t.Fatalf("daily = %v / %v, want 2 / 1", forecast.TodayKwhM2, forecast.TomorrowKwhM2)
	}
	if forecast.PeakWm2 != 500 {
		t.Fatalf("peak = %v, want 500", forecast.PeakWm2)
	}
	if len(forecast.Hourly) != 4 {
		t.Fatalf("hourly len = %d", len(forecast.Hourly))
	}
	wantEpoch := time.Date(2026, 12, 20, 10, 0, 0, 0, time.FixedZone("", 3600)).Unix()
	if forecast.Hourly[1] != (SolarHour{Time: "2026-12-20T10:00", Epoch: wantEpoch, Wm2: 500, WhPerKwp: 400}) {
		t.Fatalf("hourly[1] = %+v", forecast.Hourly[1])
	}
	if forecast.Hourly[2].WhPerKwp != 200.4 {
		t.Fatalf("hourly[2] wh_per_kwp = %v, want 200.4", forecast.Hourly[2].WhPerKwp)
	}

	state := forecast.State()
	if state["solar_today_kwh_m2"] != 2.0 || state["solar_tomorrow_kwh_m2"] != 1.0 {
		t.Fatalf("state daily = %v / %v", state["solar_today_kwh_m2"], state["solar_tomorrow_kwh_m2"])
	}
	if state["solar_today_kwh_per_kwp"] != 1.6 || state["solar_tomorrow_kwh_per_kwp"] != 0.8 {
		t.Fatalf("state per kwp = %v / %v", state["solar_today_kwh_per_kwp"], state["solar_tomorrow_kwh_per_kwp"])
	}
	if state["solar_peak_w_m2"] != 500.0 || state["solar_utc_offset_seconds"] != 3600 {
		t.Fatalf("state peak/offset = %v / %v", state["solar_peak_w_m2"], state["solar_utc_offset_seconds"])
	}
	if hourly, ok := state["solar_hourly"].([]SolarHour); !ok || len(hourly) != 4 {
		t.Fatalf("state hourly = %#v", state["solar_hourly"])
	}
	if state["solar_updated_at"] == "" {
		t.Fatal("missing solar_updated_at")
	}
}

func TestFetchSolarForecast_HTTPError(t *testing.T) {
	withOpenMeteo(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte("boom"))
	})
	if _, err := FetchSolarForecast(45, 9); err == nil {
		t.Fatal("expected error on HTTP 500")
	}
}

func TestFetchSolarForecast_MissingDailyData(t *testing.T) {
	withOpenMeteo(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"hourly":{"time":[],"shortwave_radiation":[]},"daily":{"time":[],"shortwave_radiation_sum":[]}}`))
	})
	if _, err := FetchSolarForecast(45, 9); err == nil {
		t.Fatal("expected error without daily data")
	}
}

func newSolarTestService(t *testing.T, setCoords bool) (*Service, *registry.Registry) {
	t.Helper()
	store, err := registry.NewStore(":memory:", "test-secret")
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	if setCoords {
		if err := store.SetHubCoordinates(45.0, 9.0); err != nil {
			t.Fatalf("SetHubCoordinates: %v", err)
		}
	}
	reg, err := registry.NewRegistry(store)
	if err != nil {
		t.Fatalf("NewRegistry: %v", err)
	}
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	return &Service{store: store, reg: reg, log: log}, reg
}

func TestUpdateSolar_RegistersHiddenSensor(t *testing.T) {
	withOpenMeteo(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(solarFixture))
	})
	svc, reg := newSolarTestService(t, true)

	svc.updateSolar()

	device, err := reg.GetByID(solarDeviceID)
	if err != nil {
		t.Fatalf("solar device not registered: %v", err)
	}
	if device.Name != solarDeviceName || device.Metadata["hidden"] != true {
		t.Fatalf("device = %+v", device)
	}
	if device.State["solar_today_kwh_m2"] != 2.0 {
		t.Fatalf("state = %+v", device.State)
	}
	for _, key := range solarCapabilities {
		if _, ok := device.State[key]; !ok {
			t.Errorf("state missing capability key %q", key)
		}
	}
}

func TestUpdateSolar_WithoutCoordinatesDoesNothing(t *testing.T) {
	svc, reg := newSolarTestService(t, false)
	svc.updateSolar()
	if len(reg.GetAll()) != 0 {
		t.Fatalf("expected no device without coordinates, got %d", len(reg.GetAll()))
	}
}

func TestUpdateSolar_FetchFailureLeavesExistingSensor(t *testing.T) {
	withOpenMeteo(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadGateway)
	})
	svc, reg := newSolarTestService(t, true)
	svc.updateSolar()
	if len(reg.GetAll()) != 0 {
		t.Fatalf("expected no device on fetch failure, got %d", len(reg.GetAll()))
	}
}
