package weather

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"math"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	// DefaultAPIURL is the Open-Meteo forecast endpoint (free, no API key required).
	DefaultAPIURL = "https://api.open-meteo.com/v1/forecast"

	defaultCacheDuration     = 15 * time.Minute
	defaultErrorBackoff      = 30 * time.Second
	defaultMaxStaleAge       = 2 * time.Hour
	defaultRequestTimeout    = 10 * time.Second
	maxResponseBytes         = 1 << 20 // 1 MiB
	pressureTrendThresholdPa = 1.0     // 1.0 hPa change over ~3 hours
)

// Condition identifies a weather icon category for display rendering.
type Condition string

const (
	CondClear        Condition = "clear"
	CondPartlyCloudy Condition = "partly_cloudy"
	CondCloudy       Condition = "cloudy"
	CondFog          Condition = "fog"
	CondDrizzle      Condition = "drizzle"
	CondRain         Condition = "rain"
	CondSnow         Condition = "snow"
	CondThunderstorm Condition = "thunderstorm"
)

// PressureTrend indicates barometric pressure movement over the past 3 hours.
type PressureTrend string

const (
	TrendSteady PressureTrend = "steady"
	TrendUp     PressureTrend = "up"
	TrendDown   PressureTrend = "down"
)

// DayWeather holds formatted weather values for one display date.
type DayWeather struct {
	Available      bool
	IsToday        bool
	CurrentTempC   int
	HighTempC      int
	LowTempC       int
	Condition      Condition
	ConditionLabel string
	PrecipChance   int
	HumidityPct    int
	PressureHPa    int
	PressureTrend  PressureTrend
}

// Options configures a weather Service.
type Options struct {
	Latitude      float64
	Longitude     float64
	Timezone      string
	APIURL        string
	CacheDuration time.Duration
	HTTPClient    *http.Client
	Now           func() time.Time
}

type forecastResponse struct {
	Current struct {
		Temperature2m      float64 `json:"temperature_2m"`
		RelativeHumidity2m float64 `json:"relative_humidity_2m"`
		PressureMSL        float64 `json:"pressure_msl"`
		WeatherCode        int     `json:"weather_code"`
	} `json:"current"`
	Hourly struct {
		Time        []string  `json:"time"`
		PressureMSL []float64 `json:"pressure_msl"`
	} `json:"hourly"`
	Daily struct {
		Time                        []string  `json:"time"`
		WeatherCode                 []int     `json:"weather_code"`
		Temperature2mMax            []float64 `json:"temperature_2m_max"`
		Temperature2mMin            []float64 `json:"temperature_2m_min"`
		PrecipitationProbabilityMax []float64 `json:"precipitation_probability_max"`
	} `json:"daily"`
}

// Service fetches and caches daily and current weather from Open-Meteo.
type Service struct {
	mu            sync.RWMutex
	fetchSem      chan struct{}
	endpoint      string
	cacheDuration time.Duration
	errorBackoff  time.Duration
	maxStaleAge   time.Duration
	httpClient    *http.Client
	nowFn         func() time.Time

	cached    *forecastResponse
	cachedAt  time.Time
	lastErrAt time.Time
	lastErr   error
}

// NewService creates a weather Service configured for the given coordinates.
func NewService(opts Options) (*Service, error) {
	if math.IsNaN(opts.Latitude) || math.IsInf(opts.Latitude, 0) || opts.Latitude < -90 || opts.Latitude > 90 {
		return nil, fmt.Errorf("invalid latitude %v", opts.Latitude)
	}
	if math.IsNaN(opts.Longitude) || math.IsInf(opts.Longitude, 0) || opts.Longitude < -180 || opts.Longitude > 180 {
		return nil, fmt.Errorf("invalid longitude %v", opts.Longitude)
	}

	rawURL := strings.TrimSpace(opts.APIURL)
	if rawURL == "" {
		rawURL = DefaultAPIURL
	}
	u, err := url.Parse(rawURL)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return nil, fmt.Errorf("invalid weather API URL %q", rawURL)
	}

	tz := strings.TrimSpace(opts.Timezone)
	if tz == "" {
		tz = "UTC"
	}

	q := u.Query()
	q.Set("latitude", strconv.FormatFloat(opts.Latitude, 'f', 4, 64))
	q.Set("longitude", strconv.FormatFloat(opts.Longitude, 'f', 4, 64))
	q.Set("current", "temperature_2m,relative_humidity_2m,pressure_msl,weather_code")
	q.Set("hourly", "pressure_msl")
	q.Set("daily", "weather_code,temperature_2m_max,temperature_2m_min,precipitation_probability_max")
	q.Set("past_hours", "4")
	q.Set("forecast_hours", "1")
	q.Set("forecast_days", "2")
	q.Set("timezone", tz)
	u.RawQuery = q.Encode()

	cacheDur := opts.CacheDuration
	if cacheDur <= 0 {
		cacheDur = defaultCacheDuration
	}
	client := opts.HTTPClient
	if client == nil {
		client = &http.Client{Timeout: defaultRequestTimeout}
	}
	nowFn := opts.Now
	if nowFn == nil {
		nowFn = time.Now
	}

	return &Service{
		fetchSem:      make(chan struct{}, 1),
		endpoint:      u.String(),
		cacheDuration: cacheDur,
		errorBackoff:  defaultErrorBackoff,
		maxStaleAge:   defaultMaxStaleAge,
		httpClient:    client,
		nowFn:         nowFn,
	}, nil
}

// ClassifyWMO maps a WMO weather interpretation code to an icon Condition and label.
func ClassifyWMO(code int) (Condition, string) {
	switch code {
	case 0:
		return CondClear, "Clear"
	case 1, 2:
		return CondPartlyCloudy, "Partly Cloudy"
	case 3:
		return CondCloudy, "Cloudy"
	case 45, 48:
		return CondFog, "Fog"
	case 51, 53, 55, 56, 57:
		return CondDrizzle, "Drizzle"
	case 61, 63, 65, 66, 67, 80, 81, 82:
		return CondRain, "Rain"
	case 71, 73, 75, 77, 85, 86:
		return CondSnow, "Snow"
	case 95, 96, 99:
		return CondThunderstorm, "Thunderstorm"
	default:
		return CondCloudy, "Cloudy"
	}
}

// ComputePressureTrend compares current pressure against the pressure reading ~3 hours earlier.
func ComputePressureTrend(current float64, hourly []float64) PressureTrend {
	if math.IsNaN(current) || math.IsInf(current, 0) || len(hourly) < 2 {
		return TrendSteady
	}
	refIdx := len(hourly) - 4
	if refIdx < 0 {
		refIdx = 0
	}
	ref := hourly[refIdx]
	if math.IsNaN(ref) || math.IsInf(ref, 0) {
		return TrendSteady
	}
	diff := current - ref
	if diff >= pressureTrendThresholdPa {
		return TrendUp
	}
	if diff <= -pressureTrendThresholdPa {
		return TrendDown
	}
	return TrendSteady
}

// ForDate returns weather data for dateStr (YYYY-MM-DD), using cached data when fresh.
func (s *Service) ForDate(ctx context.Context, dateStr string, now time.Time, loc *time.Location) DayWeather {
	if s == nil {
		return DayWeather{}
	}
	resp, err := s.fetch(ctx)
	if err != nil || resp == nil {
		return DayWeather{}
	}
	if loc == nil {
		loc = time.UTC
	}
	todayStr := now.In(loc).Format("2006-01-02")
	return buildDayWeather(resp, dateStr, todayStr)
}

func buildDayWeather(resp *forecastResponse, dateStr, todayStr string) DayWeather {
	dayIdx := -1
	for i, d := range resp.Daily.Time {
		if d == dateStr {
			dayIdx = i
			break
		}
	}
	if dayIdx < 0 {
		return DayWeather{}
	}
	if dayIdx >= len(resp.Daily.Temperature2mMax) ||
		dayIdx >= len(resp.Daily.Temperature2mMin) ||
		dayIdx >= len(resp.Daily.WeatherCode) {
		return DayWeather{}
	}

	cond, label := ClassifyWMO(resp.Daily.WeatherCode[dayIdx])
	precip := 0
	if dayIdx < len(resp.Daily.PrecipitationProbabilityMax) {
		precip = clampPercent(resp.Daily.PrecipitationProbabilityMax[dayIdx])
	}

	out := DayWeather{
		Available:      true,
		IsToday:        dateStr == todayStr,
		HighTempC:      int(math.Round(resp.Daily.Temperature2mMax[dayIdx])),
		LowTempC:       int(math.Round(resp.Daily.Temperature2mMin[dayIdx])),
		Condition:      cond,
		ConditionLabel: label,
		PrecipChance:   precip,
	}
	if out.IsToday {
		out.CurrentTempC = int(math.Round(resp.Current.Temperature2m))
		out.HumidityPct = clampPercent(resp.Current.RelativeHumidity2m)
		out.PressureHPa = int(math.Round(resp.Current.PressureMSL))
		out.PressureTrend = ComputePressureTrend(resp.Current.PressureMSL, resp.Hourly.PressureMSL)
	}
	return out
}

func clampPercent(v float64) int {
	if math.IsNaN(v) || math.IsInf(v, 0) || v < 0 {
		return 0
	}
	if v > 100 {
		return 100
	}
	return int(math.Round(v))
}

func (s *Service) fetch(ctx context.Context) (*forecastResponse, error) {
	now := s.nowFn()
	s.mu.RLock()
	if resp, err, ok := s.cachedOutcomeLocked(now); ok {
		s.mu.RUnlock()
		return resp, err
	}
	s.mu.RUnlock()

	if err := ctx.Err(); err != nil {
		return nil, err
	}

	select {
	case s.fetchSem <- struct{}{}:
		defer func() { <-s.fetchSem }()
	case <-ctx.Done():
		return nil, ctx.Err()
	}

	now = s.nowFn()
	s.mu.RLock()
	if resp, err, ok := s.cachedOutcomeLocked(now); ok {
		s.mu.RUnlock()
		return resp, err
	}
	stale := s.cached
	staleAt := s.cachedAt
	s.mu.RUnlock()

	fresh, err := fetchForecast(ctx, s.httpClient, s.endpoint)
	if err != nil {
		if errors.Is(err, context.Canceled) {
			return nil, err
		}
		errNow := s.nowFn()
		s.mu.Lock()
		s.lastErrAt = errNow
		s.lastErr = err
		s.mu.Unlock()
		if stale != nil && errNow.Sub(staleAt) <= s.maxStaleAge {
			log.Printf("Weather fetch failed. Using stale cache: %v", err)
			return stale, nil
		}
		log.Printf("Weather fetch failed: %v", err)
		return nil, err
	}

	s.mu.Lock()
	s.cached = fresh
	s.cachedAt = s.nowFn()
	s.lastErrAt = time.Time{}
	s.lastErr = nil
	s.mu.Unlock()

	return fresh, nil
}

func (s *Service) cachedOutcomeLocked(now time.Time) (*forecastResponse, error, bool) {
	if s.cached != nil && now.Sub(s.cachedAt) < s.cacheDuration {
		return s.cached, nil, true
	}
	if !s.lastErrAt.IsZero() && now.Sub(s.lastErrAt) < s.errorBackoff {
		if s.cached != nil && now.Sub(s.cachedAt) <= s.maxStaleAge {
			return s.cached, nil, true
		}
		if s.lastErr != nil {
			return nil, s.lastErr, true
		}
	}
	return nil, nil, false
}

func fetchForecast(ctx context.Context, client *http.Client, endpoint string) (*forecastResponse, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, fmt.Errorf("create weather request: %w", err)
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("request weather forecast: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("weather API returned HTTP %d", resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes))
	if err != nil {
		return nil, fmt.Errorf("read weather response: %w", err)
	}
	var parsed forecastResponse
	if err := json.Unmarshal(body, &parsed); err != nil {
		return nil, fmt.Errorf("decode weather response: %w", err)
	}
	return &parsed, nil
}
