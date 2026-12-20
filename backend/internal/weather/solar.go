package weather

import (
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// Open-Meteo needs no API key. The free forecast endpoint returns daily
// shortwave radiation sums (MJ/m²) and hourly radiation (W/m²); the service
// turns those into a hidden Solar Forecast sensor that automations and the
// charge planner can read.
var openMeteoBaseURL = "https://api.open-meteo.com/v1/forecast"

var openMeteoHTTPClient = &http.Client{Timeout: 10 * time.Second}

const (
	solarDeviceID   = "weather-core-solar"
	solarDeviceName = "Solar Forecast"
	// Standard performance ratio used to turn irradiation into a specific
	// yield estimate (kWh per kWp installed).
	solarPerformanceRatio = 0.8
)

var solarCapabilities = []string{
	"solar_today_kwh_m2", "solar_tomorrow_kwh_m2",
	"solar_today_kwh_per_kwp", "solar_tomorrow_kwh_per_kwp",
	"solar_peak_w_m2", "solar_hourly", "solar_utc_offset_seconds", "solar_updated_at",
}

// SolarHour is one hourly forecast slot.
type SolarHour struct {
	Time     string  `json:"time"`
	Epoch    int64   `json:"epoch"`
	Wm2      float64 `json:"w_m2"`
	WhPerKwp float64 `json:"wh_per_kwp"`
}

// SolarForecast is the parsed Open-Meteo response.
type SolarForecast struct {
	TodayKwhM2       float64
	TomorrowKwhM2    float64
	PeakWm2          float64
	UTCOffsetSeconds int
	Hourly           []SolarHour
	UpdatedAt        time.Time
}

// State maps the forecast to the virtual sensor's state keys.
func (f *SolarForecast) State() map[string]any {
	round2 := func(v float64) float64 { return math.Round(v*100) / 100 }
	round1 := func(v float64) float64 { return math.Round(v*10) / 10 }
	hourly := f.Hourly
	if hourly == nil {
		hourly = []SolarHour{}
	}
	return map[string]any{
		"solar_today_kwh_m2":         round2(f.TodayKwhM2),
		"solar_tomorrow_kwh_m2":      round2(f.TomorrowKwhM2),
		"solar_today_kwh_per_kwp":    round2(f.TodayKwhM2 * solarPerformanceRatio),
		"solar_tomorrow_kwh_per_kwp": round2(f.TomorrowKwhM2 * solarPerformanceRatio),
		"solar_peak_w_m2":            round1(f.PeakWm2),
		"solar_hourly":               hourly,
		"solar_utc_offset_seconds":   f.UTCOffsetSeconds,
		"solar_updated_at":           f.UpdatedAt.UTC().Format(time.RFC3339),
	}
}

type openMeteoSolarResponse struct {
	UTCOffsetSeconds int `json:"utc_offset_seconds"`
	Hourly           struct {
		Time               []string  `json:"time"`
		ShortwaveRadiation []float64 `json:"shortwave_radiation"`
	} `json:"hourly"`
	Daily struct {
		Time                  []string  `json:"time"`
		ShortwaveRadiationSum []float64 `json:"shortwave_radiation_sum"`
	} `json:"daily"`
}

// FetchSolarForecast reads the two-day solar forecast for the coordinates.
func FetchSolarForecast(lat, lon float64) (*SolarForecast, error) {
	params := url.Values{}
	params.Set("latitude", fmt.Sprintf("%.4f", lat))
	params.Set("longitude", fmt.Sprintf("%.4f", lon))
	params.Set("daily", "shortwave_radiation_sum")
	params.Set("hourly", "shortwave_radiation")
	params.Set("timezone", "auto")
	params.Set("forecast_days", "2")

	req, err := http.NewRequest(http.MethodGet, openMeteoBaseURL+"?"+params.Encode(), nil)
	if err != nil {
		return nil, fmt.Errorf("open-meteo request: %w", err)
	}
	req.Header.Set("User-Agent", "doimus-weather/1.0")

	resp, err := openMeteoHTTPClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("open-meteo request: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		return nil, fmt.Errorf("open-meteo status %d: %s", resp.StatusCode, string(body))
	}

	var raw openMeteoSolarResponse
	if err := json.NewDecoder(resp.Body).Decode(&raw); err != nil {
		return nil, fmt.Errorf("open-meteo decode: %w", err)
	}
	if len(raw.Daily.Time) == 0 || len(raw.Daily.ShortwaveRadiationSum) == 0 {
		return nil, fmt.Errorf("open-meteo solar: no daily radiation data")
	}

	forecast := &SolarForecast{
		TodayKwhM2:       raw.Daily.ShortwaveRadiationSum[0] / 3.6,
		UTCOffsetSeconds: raw.UTCOffsetSeconds,
		UpdatedAt:        time.Now(),
		Hourly:           []SolarHour{},
	}
	zone := time.FixedZone("forecast", raw.UTCOffsetSeconds)
	if len(raw.Daily.ShortwaveRadiationSum) > 1 {
		forecast.TomorrowKwhM2 = raw.Daily.ShortwaveRadiationSum[1] / 3.6
	}

	today := raw.Daily.Time[0]
	for i, at := range raw.Hourly.Time {
		if i >= len(raw.Hourly.ShortwaveRadiation) {
			break
		}
		w := raw.Hourly.ShortwaveRadiation[i]
		if w < 0 {
			w = 0
		}
		if strings.HasPrefix(at, today) && w > forecast.PeakWm2 {
			forecast.PeakWm2 = w
		}
		var epoch int64
		if parsed, err := time.ParseInLocation("2006-01-02T15:04", at, zone); err == nil {
			epoch = parsed.Unix()
		}
		forecast.Hourly = append(forecast.Hourly, SolarHour{
			Time:     at,
			Epoch:    epoch,
			Wm2:      math.Round(w*10) / 10,
			WhPerKwp: math.Round(w*solarPerformanceRatio*10) / 10,
		})
	}
	return forecast, nil
}

// updateSolar refreshes the hidden solar forecast sensor when the hub has
// coordinates. Best-effort: an error is logged and the weather path continues.
func (s *Service) updateSolar() {
	lat, lon, ok := s.store.GetHubCoordinates()
	if !ok {
		return
	}
	forecast, err := FetchSolarForecast(lat, lon)
	if err != nil {
		if s.log != nil {
			s.log.Warn("solar forecast fetch failed", "error", err)
		}
		return
	}
	if err := s.upsertSensor(solarDeviceID, solarDeviceName, forecast.State(), solarCapabilities, true); err != nil {
		if s.log != nil {
			s.log.Warn("solar forecast update failed", "error", err)
		}
	}
}
