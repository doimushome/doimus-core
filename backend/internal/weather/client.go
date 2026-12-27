package weather

import (
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"time"
)

// OWMWeather is a WMO weather condition code with its text.
type OWMWeather struct {
	ID          int    `json:"id"`
	Main        string `json:"main"`
	Description string `json:"description"`
}

type OWMCurrent struct {
	Temp       float64            `json:"temp"`
	FeelsLike  float64            `json:"feels_like"`
	Pressure   int                `json:"pressure"`
	Humidity   int                `json:"humidity"`
	DewPoint   float64            `json:"dew_point"`
	UVI        float64            `json:"uvi"`
	Clouds     int                `json:"clouds"`
	Visibility int                `json:"visibility"`
	WindSpeed  float64            `json:"wind_speed"`
	WindDeg    int                `json:"wind_deg"`
	Sunrise    int64              `json:"sunrise"`
	Sunset     int64              `json:"sunset"`
	DT         int64              `json:"dt"`
	Weather    []OWMWeather       `json:"weather"`
	Rain       map[string]float64 `json:"rain,omitempty"`
	Snow       map[string]float64 `json:"snow,omitempty"`
}

type OWMDaily struct {
	DT      int64 `json:"dt"`
	Sunrise int64 `json:"sunrise"`
	Sunset  int64 `json:"sunset"`
	Temp    struct {
		Min float64 `json:"min"`
		Max float64 `json:"max"`
		Day float64 `json:"day"`
	} `json:"temp"`
	FeelsLike struct {
		Day float64 `json:"day"`
	} `json:"feels_like"`
	Pressure   int          `json:"pressure"`
	Humidity   int          `json:"humidity"`
	DewPoint   float64      `json:"dew_point"`
	WindSpeed  float64      `json:"wind_speed"`
	WindDeg    int          `json:"wind_deg"`
	Clouds     int          `json:"clouds"`
	UVI        float64      `json:"uvi"`
	Pop        float64      `json:"pop"`
	Rain       float64      `json:"rain,omitempty"`
	Snow       float64      `json:"snow,omitempty"`
	Visibility int          `json:"visibility"`
	Weather    []OWMWeather `json:"weather"`
}

type OWMOneCallResponse struct {
	Lat      float64    `json:"lat"`
	Lon      float64    `json:"lon"`
	Timezone string     `json:"timezone"`
	Current  OWMCurrent `json:"current"`
	Daily    []OWMDaily `json:"daily"`
}

// owmHTTPClient is shared by every OWMClient so the underlying Transport keeps
// its connection pool. NewOWMClient is called on each poll (5 min by default),
// and building an http.Client per call means a new Transport, hence a fresh
// DNS + TCP + TLS handshake to api.openweathermap.org every time — paid on
// hardware where that handshake is measurable CPU.
var owmHTTPClient = &http.Client{Timeout: 10 * time.Second}

type OWMClient struct {
	apiKey     string
	language   string
	lat        float64
	lon        float64
	httpClient *http.Client
}

func NewOWMClient(apiKey string, lat, lon float64, language string) *OWMClient {
	if language == "" {
		language = "en"
	}
	return &OWMClient{
		apiKey:     apiKey,
		language:   language,
		lat:        lat,
		lon:        lon,
		httpClient: owmHTTPClient,
	}
}

// Free-tier response types. The One Call API is not an option here: 3.0
// requires the paid "One Call by Call" plan and 2.5 was retired for
// free keys (both answer 401). Current Weather Data, the 5-day/3-hour
// forecast, and the UV index endpoint are free and cover every reading
// the service exposes.

type owmCurrentResponse struct {
	Coord struct {
		Lat float64 `json:"lat"`
		Lon float64 `json:"lon"`
	} `json:"coord"`
	Weather []OWMWeather `json:"weather"`
	Main    struct {
		Temp      float64 `json:"temp"`
		FeelsLike float64 `json:"feels_like"`
		Pressure  int     `json:"pressure"`
		Humidity  int     `json:"humidity"`
	} `json:"main"`
	Clouds     struct{ All int } `json:"clouds"`
	Visibility int               `json:"visibility"`
	Wind       struct {
		Speed float64 `json:"speed"`
		Deg   int     `json:"deg"`
	} `json:"wind"`
	Rain map[string]float64 `json:"rain,omitempty"`
	Snow map[string]float64 `json:"snow,omitempty"`
	Sys  struct {
		Sunrise int64 `json:"sunrise"`
		Sunset  int64 `json:"sunset"`
	} `json:"sys"`
	DT int64 `json:"dt"`
}

type owmUVResponse struct {
	Value float64 `json:"value"`
}

type owmForecastEntry struct {
	DT   int64 `json:"dt"`
	Main struct {
		Temp      float64 `json:"temp"`
		FeelsLike float64 `json:"feels_like"`
		TempMin   float64 `json:"temp_min"`
		TempMax   float64 `json:"temp_max"`
		Pressure  int     `json:"pressure"`
		Humidity  int     `json:"humidity"`
		DewPoint  float64 `json:"dew_point"`
	} `json:"main"`
	Weather []OWMWeather      `json:"weather"`
	Clouds  struct{ All int } `json:"clouds"`
	Wind    struct {
		Speed float64 `json:"speed"`
		Deg   int     `json:"deg"`
	} `json:"wind"`
	Visibility int                `json:"visibility"`
	Pop        float64            `json:"pop"`
	Rain       map[string]float64 `json:"rain,omitempty"`
	Snow       map[string]float64 `json:"snow,omitempty"`
}

type owmForecastResponse struct {
	List []owmForecastEntry `json:"list"`
}

// FetchAll pulls current conditions, the UV index and the 3-hour
// forecast, and folds them into the One Call response shape the
// service consumes. UV and forecast are best-effort: a failure
// leaves the UV at 0 and the daily list empty, but current
// conditions (the card itself) still get through.
func (c *OWMClient) FetchAll() (*OWMOneCallResponse, error) {
	params := url.Values{}
	params.Set("lat", fmt.Sprintf("%.4f", c.lat))
	params.Set("lon", fmt.Sprintf("%.4f", c.lon))
	params.Set("appid", c.apiKey)
	// Always metric: the hub stores temperatures in Celsius, and the app
	// converts to the user's scale for display.
	params.Set("units", "metric")
	params.Set("lang", c.language)

	var currentResp owmCurrentResponse
	if err := c.get("https://api.openweathermap.org/data/2.5/weather", params, &currentResp); err != nil {
		return nil, err
	}
	if len(currentResp.Weather) == 0 {
		return nil, fmt.Errorf("owm weather: no weather data in response")
	}

	current := mapCurrent(&currentResp)

	uvParams := url.Values{}
	uvParams.Set("lat", fmt.Sprintf("%.4f", c.lat))
	uvParams.Set("lon", fmt.Sprintf("%.4f", c.lon))
	uvParams.Set("appid", c.apiKey)
	var uvResp owmUVResponse
	if err := c.get("https://api.openweathermap.org/data/2.5/uvi", uvParams, &uvResp); err == nil {
		current.UVI = uvResp.Value
	}

	var forecastResp owmForecastResponse
	if err := c.get("https://api.openweathermap.org/data/2.5/forecast", params, &forecastResp); err == nil && len(forecastResp.List) > 0 {
		current.DewPoint = dewPointNow(forecastResp.List, currentResp.DT)
		return &OWMOneCallResponse{
			Lat:     currentResp.Coord.Lat,
			Lon:     currentResp.Coord.Lon,
			Current: current,
			Daily:   aggregateDaily(forecastResp.List, currentResp.Sys.Sunrise, currentResp.Sys.Sunset),
		}, nil
	}

	return &OWMOneCallResponse{
		Lat:     currentResp.Coord.Lat,
		Lon:     currentResp.Coord.Lon,
		Current: current,
	}, nil
}

func (c *OWMClient) get(endpoint string, params url.Values, out any) error {
	u := endpoint + "?" + params.Encode()

	resp, err := c.httpClient.Get(u)
	if err != nil {
		return fmt.Errorf("owm request: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		return fmt.Errorf("owm status %d: %s", resp.StatusCode, string(body))
	}

	if err := json.NewDecoder(resp.Body).Decode(out); err != nil {
		return fmt.Errorf("owm decode: %w", err)
	}
	return nil
}

// mapCurrent converts the Current Weather Data response into the
// OWMCurrent shape the service consumes. Dew point and UV index are
// not part of this endpoint; FetchAll fills them from the forecast's
// nearest entry and the /uvi endpoint.
func mapCurrent(w *owmCurrentResponse) OWMCurrent {
	return OWMCurrent{
		Temp:       w.Main.Temp,
		FeelsLike:  w.Main.FeelsLike,
		Pressure:   w.Main.Pressure,
		Humidity:   w.Main.Humidity,
		Clouds:     w.Clouds.All,
		Visibility: w.Visibility,
		WindSpeed:  w.Wind.Speed,
		WindDeg:    w.Wind.Deg,
		Sunrise:    w.Sys.Sunrise,
		Sunset:     w.Sys.Sunset,
		DT:         w.DT,
		Weather:    w.Weather,
		Rain:       w.Rain,
		Snow:       w.Snow,
	}
}

// dewPointNow approximates the current dew point from the forecast
// entry nearest to now — the free /weather endpoint has no dew point.
func dewPointNow(list []owmForecastEntry, now int64) float64 {
	if len(list) == 0 {
		return 0
	}
	best := list[0]
	bestDist := tsDist(list[0].DT, now)
	for _, e := range list[1:] {
		if d := tsDist(e.DT, now); d < bestDist {
			best = e
			bestDist = d
		}
	}
	return best.Main.DewPoint
}

func tsDist(a, b int64) int64 {
	d := a - b
	return max(d, -d)
}

// aggregateDaily groups 3-hour forecast entries into per-UTC-day
// summaries. Temperatures are the day's real min/max; humidity,
// pressure, dew point and cloud cover are day averages; wind,
// visibility and the weather condition come from the midday entry,
// the most representative hour of the day.
func aggregateDaily(list []owmForecastEntry, sunrise, sunset int64) []OWMDaily {
	type dayBucket struct {
		daily                    OWMDaily
		count                    int
		humSum, pressSum, dewSum float64
		cloudSum                 float64
		repIdx                   int
		repDist                  int64
	}

	order := map[string]*dayBucket{}
	var days []string

	for i, e := range list {
		key := time.Unix(e.DT, 0).UTC().Format("2006-01-02")
		b, ok := order[key]
		if !ok {
			b = &dayBucket{repDist: 1 << 62}
			b.daily.Temp.Min = e.Main.TempMin
			b.daily.Temp.Max = e.Main.TempMax
			b.daily.Sunrise = sunrise
			b.daily.Sunset = sunset
			order[key] = b
			days = append(days, key)
		}
		if e.Main.TempMin < b.daily.Temp.Min {
			b.daily.Temp.Min = e.Main.TempMin
		}
		if e.Main.TempMax > b.daily.Temp.Max {
			b.daily.Temp.Max = e.Main.TempMax
		}
		b.count++
		b.humSum += float64(e.Main.Humidity)
		b.pressSum += float64(e.Main.Pressure)
		b.dewSum += e.Main.DewPoint
		b.cloudSum += float64(e.Clouds.All)
		if e.Pop > b.daily.Pop {
			b.daily.Pop = e.Pop
		}
		b.daily.Rain += e.Rain["3h"]
		b.daily.Snow += e.Snow["3h"]
		h := time.Unix(e.DT, 0).UTC().Hour()
		if dist := tsDist(int64(h), 12); dist < b.repDist {
			b.repDist = dist
			b.repIdx = i
		}
	}

	out := make([]OWMDaily, 0, len(days))
	for _, key := range days {
		b := order[key]
		rep := list[b.repIdx]
		d := b.daily
		d.DT = rep.DT
		d.Temp.Day = rep.Main.Temp
		d.FeelsLike.Day = rep.Main.FeelsLike
		d.Pressure = int(math.Round(b.pressSum / float64(b.count)))
		d.Humidity = int(math.Round(b.humSum / float64(b.count)))
		d.DewPoint = b.dewSum / float64(b.count)
		d.WindSpeed = rep.Wind.Speed
		d.WindDeg = rep.Wind.Deg
		d.Clouds = int(math.Round(b.cloudSum / float64(b.count)))
		d.Visibility = rep.Visibility
		d.Weather = rep.Weather
		out = append(out, d)
	}
	return out
}
