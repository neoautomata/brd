package metrics

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestRegistryNilSafety(t *testing.T) {
	var r *Registry
	r.RecordRegen("today", time.Second, nil, time.Now())
	r.RecordWeatherTimeout()
	r.RecordCalendarFetchError()
	r.SetCalendarTokenExpiry(time.Now())
	r.RecordTransitFetchError()
	r.SetTransitStaleCache(true)
	r.RecordHTTPRequest("local", "/img", http.StatusOK)
	if got := r.FormatPrometheus(); got != "" {
		t.Fatalf("expected empty string for nil registry, got %q", got)
	}
}

func TestRegistryFormatPrometheus(t *testing.T) {
	r := NewRegistry("brd")
	now := time.Unix(1795500000, 0)
	expiry := time.Unix(1795503600, 0)

	r.RecordRegen("today", 1250*time.Millisecond, nil, now)
	r.RecordRegen("tomorrow", 500*time.Millisecond, errors.New("boom"), now)
	r.RecordRegen("custom", -1*time.Second, nil, time.Time{})
	r.RecordWeatherTimeout()
	r.RecordCalendarFetchError()
	r.RecordCalendarFetchError()
	r.SetCalendarTokenExpiry(expiry)
	r.RecordTransitFetchError()
	r.SetTransitStaleCache(true)
	r.RecordHTTPRequest("local", "/img", http.StatusOK)
	r.RecordHTTPRequest("local", "/img", http.StatusOK)
	r.RecordHTTPRequest("tailnet", "/edit", http.StatusForbidden)
	r.RecordHTTPRequest("tailnet", "/nonexistent", http.StatusNotFound)

	out := r.FormatPrometheus()
	wantLines := []string{
		`brd_regen_last_success_timestamp_seconds{job="brd"} 1795500000`,
		`brd_weather_timeout_total{job="brd"} 1`,
		`brd_calendar_fetch_errors_total{job="brd"} 2`,
		`brd_calendar_token_expiry_timestamp_seconds{job="brd"} 1795503600`,
		`brd_transit_stale_cache{job="brd"} 1`,
		`brd_transit_fetch_errors_total{job="brd"} 1`,
		`brd_regen_duration_seconds{job="brd",date_slot="other"} 0.000`,
		`brd_regen_duration_seconds{job="brd",date_slot="today"} 1.250`,
		`brd_regen_duration_seconds{job="brd",date_slot="tomorrow"} 0.500`,
		`brd_regen_errors_total{job="brd",date_slot="tomorrow"} 1`,
		`brd_http_requests_total{job="brd",listener="local",route="/img",status="200"} 2`,
		`brd_http_requests_total{job="brd",listener="tailnet",route="/edit",status="403"} 1`,
		`brd_http_requests_total{job="brd",listener="tailnet",route="other",status="404"} 1`,
	}
	for _, line := range wantLines {
		if !strings.Contains(out, line+"\n") {
			t.Errorf("missing line %q in output:\n%s", line, out)
		}
	}

	// Clearing stale cache and token expiry updates gauges cleanly.
	r.SetTransitStaleCache(false)
	r.SetCalendarTokenExpiry(time.Time{})
	out2 := r.FormatPrometheus()
	if !strings.Contains(out2, `brd_transit_stale_cache{job="brd"} 0`+"\n") {
		t.Errorf("expected transit_stale_cache=0, got:\n%s", out2)
	}
	if !strings.Contains(out2, `brd_calendar_token_expiry_timestamp_seconds{job="brd"} 0`+"\n") {
		t.Errorf("expected token expiry=0, got:\n%s", out2)
	}
}

func TestNormalizeRouteAndEscapeLabel(t *testing.T) {
	routeCases := []struct {
		in   string
		want string
	}{
		{"/", "/"},
		{"/img", "/img"},
		{"/img.sha", "/img.sha"},
		{"/img2", "/img2"},
		{"/img2.sha", "/img2.sha"},
		{"/edit", "/edit"},
		{"/update", "/update"},
		{"/newtoken", "/newtoken"},
		{"/savetoken", "/savetoken"},
		{"/wp-login.php", "other"},
		{"", "other"},
	}
	for _, tc := range routeCases {
		if got := NormalizeRoute(tc.in); got != tc.want {
			t.Errorf("NormalizeRoute(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}

	if got := EscapeLabel("brd\"a\\b\nc\r"); got != `brd\"a\\b\nc` {
		t.Errorf("EscapeLabel got %q", got)
	}
}

func TestRegistryConcurrency(t *testing.T) {
	r := NewRegistry("")
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 100; j++ {
				r.RecordRegen("today", time.Millisecond, nil, time.Now())
				r.RecordWeatherTimeout()
				r.RecordCalendarFetchError()
				r.SetCalendarTokenExpiry(time.Now())
				r.RecordTransitFetchError()
				r.SetTransitStaleCache(j%2 == 0)
				r.RecordHTTPRequest("local", "/img", http.StatusOK)
				_ = r.FormatPrometheus()
			}
		}()
	}
	wg.Wait()
}

func TestNewPusherValidation(t *testing.T) {
	reg := NewRegistry("brd")
	if _, err := NewPusher("", time.Second, reg, nil); err == nil {
		t.Fatal("expected error for empty URL")
	}
	if _, err := NewPusher("ftp://example.com", time.Second, reg, nil); err == nil {
		t.Fatal("expected error for non-HTTP URL")
	}
	if _, err := NewPusher("http://127.0.0.1:8428", 0, reg, nil); err == nil {
		t.Fatal("expected error for zero interval")
	}
	if _, err := NewPusher("http://127.0.0.1:8428", time.Second, nil, nil); err == nil {
		t.Fatal("expected error for nil registry")
	}
}

func TestPusherPushOnceAndRun(t *testing.T) {
	var hits atomic.Int32
	var lastPath string
	var lastBody string
	var mu sync.Mutex

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		lastPath = r.URL.Path
		lastBody = string(body)
		mu.Unlock()
		hits.Add(1)
		w.WriteHeader(http.StatusNoContent)
	}))
	defer srv.Close()

	reg := NewRegistry("brd-test")
	reg.RecordWeatherTimeout()

	p, err := NewPusher(srv.URL+"/", 20*time.Millisecond, reg, srv.Client())
	if err != nil {
		t.Fatalf("NewPusher: %v", err)
	}

	if err := p.PushOnce(context.Background()); err != nil {
		t.Fatalf("PushOnce: %v", err)
	}

	mu.Lock()
	if lastPath != "/api/v1/import/prometheus" {
		t.Errorf("path = %q, want /api/v1/import/prometheus", lastPath)
	}
	if !strings.Contains(lastBody, `brd_weather_timeout_total{job="brd-test"} 1`) {
		t.Errorf("unexpected body:\n%s", lastBody)
	}
	mu.Unlock()

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		p.Run(ctx)
		close(done)
	}()

	time.Sleep(55 * time.Millisecond)
	cancel()
	<-done

	if hits.Load() < 3 {
		t.Errorf("expected at least 3 pushes (1 manual + >=1 tick + 1 shutdown), got %d", hits.Load())
	}
}

func TestPusherPushOnceHTTPError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "bad payload", http.StatusBadRequest)
	}))
	defer srv.Close()

	p, err := NewPusher(srv.URL, time.Second, NewRegistry("brd"), srv.Client())
	if err != nil {
		t.Fatalf("NewPusher: %v", err)
	}
	err = p.PushOnce(context.Background())
	if err == nil || !strings.Contains(err.Error(), "HTTP 400") {
		t.Fatalf("expected HTTP 400 error, got %v", err)
	}
}
