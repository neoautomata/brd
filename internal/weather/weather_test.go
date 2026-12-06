package weather

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

func TestClassifyWMO(t *testing.T) {
	cases := []struct {
		code int
		want Condition
	}{
		{0, CondClear},
		{1, CondPartlyCloudy},
		{2, CondPartlyCloudy},
		{3, CondCloudy},
		{45, CondFog},
		{53, CondDrizzle},
		{61, CondRain},
		{80, CondRain},
		{71, CondSnow},
		{86, CondSnow},
		{95, CondThunderstorm},
		{999, CondCloudy},
	}
	for _, tc := range cases {
		got, label := ClassifyWMO(tc.code)
		if got != tc.want || label == "" {
			t.Errorf("ClassifyWMO(%d) = (%q, %q), want %q", tc.code, got, label, tc.want)
		}
	}
}

func TestComputePressureTrend(t *testing.T) {
	cases := []struct {
		name    string
		current float64
		hourly  []float64
		want    PressureTrend
	}{
		{"rising", 1016.5, []float64{1014.0, 1015.0, 1015.5, 1016.0, 1016.2}, TrendUp},
		{"falling", 1012.0, []float64{1014.0, 1013.8, 1013.2, 1012.5, 1012.2}, TrendDown},
		{"steady", 1014.4, []float64{1014.0, 1014.1, 1014.2, 1014.3, 1014.4}, TrendSteady},
		{"short slice", 1014.0, []float64{1014.0}, TrendSteady},
		{"empty slice", 1014.0, nil, TrendSteady},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := ComputePressureTrend(tc.current, tc.hourly); got != tc.want {
				t.Errorf("ComputePressureTrend = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestServiceForDateCachingAndStaleFallback(t *testing.T) {
	const sampleJSON = `{
		"current": {"time": "2026-06-15T11:15", "temperature_2m": 11.6, "relative_humidity_2m": 78, "pressure_msl": 1020.4, "weather_code": 2},
		"hourly": {
			"time": ["2026-06-15T07:00","2026-06-15T08:00","2026-06-15T09:00","2026-06-15T10:00","2026-06-15T11:00"],
			"temperature_2m": [8.0, 10.0, 12.0, 15.0, 18.0],
			"precipitation_probability": [0, 20, 50, 80, 0],
			"pressure_msl": [1018.0, 1018.5, 1019.0, 1019.8, 1020.2]
		},
		"daily": {
			"time": ["2026-06-15", "2026-06-16"],
			"weather_code": [61, 0],
			"temperature_2m_max": [18.4, 22.1],
			"temperature_2m_min": [7.2, 9.8],
			"precipitation_probability_max": [65, 10]
		}
	}`

	var hits atomic.Int32
	var fail atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		if fail.Load() {
			http.Error(w, "upstream down", http.StatusBadGateway)
			return
		}
		_, _ = w.Write([]byte(sampleJSON))
	}))
	defer srv.Close()

	now := time.Date(2026, 6, 15, 11, 15, 0, 0, time.UTC)
	svc, err := NewService(Options{
		Latitude:      47.3769,
		Longitude:     8.5417,
		Timezone:      "UTC",
		APIURL:        srv.URL,
		CacheDuration: 15 * time.Minute,
		HTTPClient:    srv.Client(),
		Now:           func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}

	// Today's weather populates current, high/low, icon, precip, humidity, pressure, and trend.
	today := svc.ForDate(context.Background(), "2026-06-15", now, time.UTC)
	if !today.Available || !today.IsToday {
		t.Fatalf("expected available today weather, got %+v", today)
	}
	if today.CurrentTempC != 12 || today.HighTempC != 18 || today.LowTempC != 7 {
		t.Errorf("unexpected temps: %+v", today)
	}
	if today.Condition != CondRain || today.PrecipChance != 65 || today.HumidityPct != 78 || today.PressureHPa != 1020 || today.PressureTrend != TrendUp {
		t.Errorf("unexpected conditions: %+v", today)
	}
	if !today.HasHourly || today.TempPoints == "" || today.TempMaxLabel != "18°" || today.TempMinLabel != "8°" {
		t.Errorf("unexpected hourly temp chart: %+v", today)
	}
	if len(today.PrecipBars) != 3 {
		t.Errorf("expected 3 non-zero precip bars, got %d", len(today.PrecipBars))
	}

	// Tomorrow's weather uses the same cache without another HTTP request.
	tomorrow := svc.ForDate(context.Background(), "2026-06-16", now, time.UTC)
	if !tomorrow.Available || tomorrow.IsToday {
		t.Fatalf("expected available tomorrow weather, got %+v", tomorrow)
	}
	if tomorrow.Condition != CondClear || tomorrow.HighTempC != 22 || tomorrow.LowTempC != 10 || tomorrow.PrecipChance != 10 {
		t.Errorf("unexpected tomorrow weather: %+v", tomorrow)
	}
	if hits.Load() != 1 {
		t.Errorf("expected 1 HTTP fetch (cached), got %d", hits.Load())
	}

	// Unlisted date returns Available=false.
	far := svc.ForDate(context.Background(), "2026-06-25", now, time.UTC)
	if far.Available {
		t.Errorf("expected Available=false for unlisted date, got %+v", far)
	}

	// After cache expiry, transient upstream error falls back to stale cache.
	now = now.Add(20 * time.Minute)
	fail.Store(true)
	staleToday := svc.ForDate(context.Background(), "2026-06-15", now, time.UTC)
	if !staleToday.Available || staleToday.CurrentTempC != 12 {
		t.Errorf("expected stale cache fallback, got %+v", staleToday)
	}
	if hits.Load() != 2 {
		t.Errorf("expected 2 HTTP fetches, got %d", hits.Load())
	}
}

func TestRollingWindowLast6Next18Hours(t *testing.T) {
	// Build 72 hourly entries: 2026-06-14 00:00 through 2026-06-16 23:00.
	resp := &forecastResponse{}
	resp.Daily.Time = []string{"2026-06-14", "2026-06-15", "2026-06-16"}
	resp.Daily.WeatherCode = []int{0, 2, 61}
	resp.Daily.Temperature2mMax = []float64{20, 22, 18}
	resp.Daily.Temperature2mMin = []float64{10, 11, 9}
	resp.Daily.PrecipitationProbabilityMax = []float64{0, 40, 70}
	resp.Current.Time = "2026-06-15T13:15"
	resp.Current.Temperature2m = 19.0
	resp.Current.RelativeHumidity2m = 60
	resp.Current.PressureMSL = 1015.0

	base := time.Date(2026, 6, 14, 0, 0, 0, 0, time.UTC)
	for i := 0; i < 72; i++ {
		ts := base.Add(time.Duration(i) * time.Hour)
		resp.Hourly.Time = append(resp.Hourly.Time, ts.Format("2006-01-02T15:04"))
		resp.Hourly.Temperature2m = append(resp.Hourly.Temperature2m, float64(10+i%12))
		resp.Hourly.PrecipitationProbability = append(resp.Hourly.PrecipitationProbability, float64((i%5)*20))
		resp.Hourly.PressureMSL = append(resp.Hourly.PressureMSL, 1015.0)
	}

	got := buildDayWeather(resp, "2026-06-15", "2026-06-15", 13)
	if !got.HasHourly || !got.ShowNowDot {
		t.Fatalf("expected hourly charts with now dot, got %+v", got)
	}
	wantLabels := [5]string{"7", "13", "19", "1", "7"}
	if got.AxisLabels != wantLabels {
		t.Errorf("AxisLabels = %v, want %v", got.AxisLabels, wantLabels)
	}
	// Now dot at index 6 of 24 intervals = 25% of plot width (28 + 0.25 * 218 = 82.5).
	if got.TempNowX != "82.5" {
		t.Errorf("TempNowX = %q, want 82.5", got.TempNowX)
	}
}
