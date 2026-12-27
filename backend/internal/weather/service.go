package weather

import (
	"fmt"
"log/slog"
	"math"
	"strconv"
	"sync"
	"time"

	"github.com/doimus/backend/internal/registry"
)

// Service provides weather data and solar position as virtual sensor devices.
type Service struct {
	store     *registry.Store
	reg       *registry.Registry
	log       *slog.Logger
	broadcast func(event string, data any)
	deviceID  string
	wg        sync.WaitGroup
	stopCh    chan struct{}
	stopOnce  sync.Once
}

const defaultPollInterval = 300 // 5 minutes

// The weather device is a hub-owned virtual sensor, not a room
// probe: the name carries no coordinates so it reads as what it
// is on the dashboard.
const weatherDeviceName = "Weather"

func forecastDeviceName(day int) string {
	return fmt.Sprintf("Forecast Day %d", day)
}

// New creates a new weather service. Call Start() to begin polling.
// broadcast, when set, receives a device_updated event after every
// successful poll so connected apps see the weather card appear and
// stay fresh — the same live-update path the plugin manager gives
// plugin devices.
func New(store *registry.Store, reg *registry.Registry, log *slog.Logger, broadcast func(event string, data any)) *Service {
	return &Service{
		store:     store,
		reg:       reg,
		log:       log.With("component", "weather"),
		broadcast: broadcast,
		deviceID:  "weather-core",
		stopCh:    make(chan struct{}),
	}
}

// weatherConfig holds runtime config loaded from the encrypted store.
type weatherConfig struct {
	apiKey   string
	lat, lon float64
	pollSec  int
	language string
}

// loadConfig reads weather settings from the encrypted store.
// Returns nil if the API key is not configured (service disabled).
func (s *Service) loadConfig() (*weatherConfig, error) {
	apiKey, err := s.store.GetEncryptedConfig("weather_api_key")
	if err != nil {
		return nil, fmt.Errorf("read api key: %w", err)
	}
	if apiKey == "" {
		return nil, nil
	}

	cfg := &weatherConfig{
		apiKey:   apiKey,
		language: "en",
		pollSec:  defaultPollInterval,
	}

	// Hub coordinates first, legacy weather keys as fallback — the weather
	// screen is where users set the position today, and the value is shared
	// with sun position, sunrise/sunset triggers and adaptive lighting.
	if lat, lon, ok := s.store.GetHubCoordinates(); ok {
		cfg.lat, cfg.lon = lat, lon
	}
	// Weather is always fetched in metric (Celsius) and stored in Celsius:
	// every intelligence service compares against Celsius thresholds and the
	// app converts to Fahrenheit for display only. A legacy weather_units
	// value is deliberately ignored.
	if v, err := s.store.GetEncryptedConfig("weather_language"); err == nil && v != "" {
		cfg.language = v
	}
	if v, err := s.store.GetEncryptedConfig("weather_poll_seconds"); err == nil && v != "" {
		if ps, err2 := strconv.Atoi(v); err2 == nil && ps > 0 {
			cfg.pollSec = ps
		}
	}

	return cfg, nil
}

// Start begins polling weather data and registering the virtual sensor.
// The poll loop runs even before an API key is configured: it reloads
// the config each tick, so a key saved at runtime (PUT /system/config/weather)
// takes effect without a hub restart.
func (s *Service) Start() error {
	cfg, err := s.loadConfig()
	if err != nil {
		return err
	}
	if cfg == nil {
		s.log.Info("weather service waiting for API key configuration")
	} else if err := s.update(cfg); err != nil {
		s.log.Warn("initial weather fetch failed, will retry", "error", err)
	}
	s.updateSolar()

	// Periodic polling
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		interval := defaultPollInterval
		if cfg != nil {
			interval = cfg.pollSec
		}
		ticker := time.NewTicker(time.Duration(interval) * time.Second)
		defer ticker.Stop()
		configured := cfg != nil
		for {
			select {
			case <-ticker.C:
				// Reload config each tick so API key changes take effect without restart.
				currentCfg, loadErr := s.loadConfig()
				if loadErr != nil {
					s.log.Error("reload weather config", "error", loadErr)
				} else if currentCfg == nil {
					if configured {
						s.log.Info("weather config removed, waiting for it to be set again")
						configured = false
					}
				} else {
					if !configured {
						s.log.Info("weather config found, starting polling")
						configured = true
					}
					if currentCfg.pollSec != interval {
						interval = currentCfg.pollSec
						ticker.Reset(time.Duration(interval) * time.Second)
					}
					if err := s.update(currentCfg); err != nil {
						s.log.Error("weather poll failed", "error", err)
					}
				}
				s.updateSolar()
			case <-s.stopCh:
				return
			}
		}
	}()

	return nil
}

// Stop stops the weather polling goroutine. Safe to call multiple times.
func (s *Service) Stop() {
	s.stopOnce.Do(func() {
		close(s.stopCh)
	})
	s.wg.Wait()
}

func (s *Service) update(cfg *weatherConfig) error {
	client := NewOWMClient(cfg.apiKey, cfg.lat, cfg.lon, cfg.language)

	data, err := client.FetchAll()
	if err != nil {
		return fmt.Errorf("fetch weather: %w", err)
	}

	c := data.Current
	conditionCode := 0
	conditionDesc := ""
	if len(c.Weather) > 0 {
		conditionCode = c.Weather[0].ID
		conditionDesc = c.Weather[0].Description
	}
	cat := WMOCategory(conditionCode)

	now := time.Now()
	sun := CalcSunPosition(now, cfg.lat, cfg.lon)

	state := map[string]any{
		"temperature":        c.Temp,
		"humidity":           float64(c.Humidity),
		"pressure":           float64(c.Pressure),
		"wind_speed":         c.WindSpeed,
		"wind_direction":     windDirName(c.WindDeg),
		"wind_deg":           float64(c.WindDeg),
		"condition":          conditionDesc,
		"condition_category": int(cat),
		"condition_code":     conditionCode,
		"cloud_cover":        float64(c.Clouds),
		"dew_point":          c.DewPoint,
		"uv_index":           c.UVI,
		"visibility":         float64(c.Visibility),
		"feels_like":         c.FeelsLike,
		"rain_1h":            rain1h(c.Rain),
		"is_raining":         IsRaining(cat),
		"is_snowing":         IsSnowing(cat),
		"sunrise":            time.Unix(c.Sunrise, 0).UTC().Format(time.RFC3339),
		"sunset":             time.Unix(c.Sunset, 0).UTC().Format(time.RFC3339),
		"observation_time":   time.Unix(c.DT, 0).UTC().Format(time.RFC3339),
		"sun_altitude":       math.Round(sun.Altitude*100) / 100,
		"sun_azimuth":        math.Round(sun.Azimuth*100) / 100,
		"is_daytime":         sun.IsDaytime,
	}

	if err := s.upsertSensor(s.deviceID, weatherDeviceName, state, weatherCapabilities, false); err != nil {
		return err
	}

	// Daily forecast: one sensor device per day (max 7), mirroring the retired doimus-weather plugin.
	// Forecast devices carry hidden=true metadata: they are consolidated
	// into the weather device's detail sheet rather than flooding the
	// dashboard grid with seven extra cards.
	for i, d := range data.Daily {
		if i >= 7 {
			break
		}
		fDeviceID := fmt.Sprintf("%s-forecast-%d", s.deviceID, i)
		fState := forecastState(d)
		if err := s.upsertSensor(fDeviceID, forecastDeviceName(i+1), fState, forecastCapabilities, true); err != nil {
			return err
		}
	}

	return nil
}

// upsertSensor registers the sensor device when it is missing and refreshes
// its state otherwise.
//
// hidden marks a forecast sensor: it is consolidated into the weather
// device's detail sheet rather than the dashboard grid. Devices registered
// before the hidden flag and before the coordinates were dropped from the
// name are backfilled in the same write.
func (s *Service) upsertSensor(id, name string, state map[string]any, caps []string, hidden bool) error {
	if _, err := s.reg.GetByID(id); err != nil {
		device := &registry.Device{
			ID:           id,
			Name:         name,
			Type:         registry.TypeSensor,
			State:        state,
			Capabilities: caps,
		}
		if hidden {
			device.Metadata = map[string]any{"hidden": true}
		}
		if err := s.reg.Save(device); err != nil {
			return fmt.Errorf("register sensor %s: %w", id, err)
		}
		s.log.Info("registered sensor", "id", id)
		return nil
	}

	updated, err := s.reg.UpdateState(id, state)
	if err != nil {
		return fmt.Errorf("update sensor %s: %w", id, err)
	}

	backfill := false
	if hidden && updated.Metadata["hidden"] != true {
		if updated.Metadata == nil {
			updated.Metadata = map[string]any{}
		}
		updated.Metadata["hidden"] = true
		backfill = true
	}
	if updated.Name != name {
		updated.Name = name
		backfill = true
	}
	if backfill {
		if err := s.reg.Save(updated); err != nil {
			return fmt.Errorf("update sensor %s: %w", id, err)
		}
	}

	s.broadcastDevice(updated)
	return nil
}

// broadcastDevice pushes a device_updated event to connected
// apps, so the weather card appears and refreshes live without
// an app restart — the plugin manager does the same for
// plugin-owned devices.
func (s *Service) broadcastDevice(d *registry.Device) {
	if s.broadcast != nil {
		s.broadcast("device_updated", d.SyncJSON())
	}
}

// weatherCapabilities lists the state keys exposed by the weather sensor.
var weatherCapabilities = []string{
	"temperature", "humidity", "pressure", "wind_speed", "wind_direction", "wind_deg",
	"condition", "condition_category", "condition_code", "cloud_cover", "dew_point",
	"uv_index", "visibility", "feels_like", "rain_1h", "is_raining", "is_snowing",
	"sunrise", "sunset", "observation_time",
	"sun_altitude", "sun_azimuth", "is_daytime",
}

// forecastCapabilities lists the state keys exposed by each daily forecast sensor.
var forecastCapabilities = []string{
	"day", "temperature_min", "temperature_max", "humidity", "pressure",
	"wind_speed", "wind_direction", "wind_deg", "condition", "condition_category", "condition_code",
	"cloud_cover", "dew_point", "uv_index", "feels_like", "rain_day", "rain_chance",
	"is_raining", "is_snowing", "sunrise", "sunset",
}

// forecastState maps a daily OWM entry to sensor state values.
func forecastState(d OWMDaily) map[string]any {
	conditionCode := 0
	conditionDesc := ""
	if len(d.Weather) > 0 {
		conditionCode = d.Weather[0].ID
		conditionDesc = d.Weather[0].Description
	}
	cat := WMOCategory(conditionCode)

	return map[string]any{
		"day":                time.Unix(d.DT, 0).UTC().Format("Monday"),
		"temperature_min":    d.Temp.Min,
		"temperature_max":    d.Temp.Max,
		"humidity":           float64(d.Humidity),
		"pressure":           float64(d.Pressure),
		"wind_speed":         d.WindSpeed,
		"wind_direction":     windDirName(d.WindDeg),
		"wind_deg":           float64(d.WindDeg),
		"condition":          conditionDesc,
		"condition_category": int(cat),
		"condition_code":     conditionCode,
		"cloud_cover":        float64(d.Clouds),
		"dew_point":          d.DewPoint,
		"uv_index":           d.UVI,
		"feels_like":         d.FeelsLike.Day,
		"rain_day":           d.Rain + d.Snow,
		"rain_chance":        d.Pop * 100,
		"is_raining":         IsRaining(cat),
		"is_snowing":         IsSnowing(cat),
		"sunrise":            time.Unix(d.Sunrise, 0).UTC().Format(time.RFC3339),
		"sunset":             time.Unix(d.Sunset, 0).UTC().Format(time.RFC3339),
	}
}

func windDirName(deg int) string {
	dirs := []string{"N", "NNE", "NE", "ENE", "E", "ESE", "SE", "SSE", "S", "SSW", "SW", "WSW", "W", "WNW", "NW", "NNW"}
	d := deg % 360
	if d < 0 {
		d += 360
	}
	return dirs[((d+11)*16/360)%16]
}

func rain1h(rain map[string]float64) float64 {
	if rain == nil {
		return 0
	}
	if v, ok := rain["1h"]; ok {
		return v
	}
	return 0
}
