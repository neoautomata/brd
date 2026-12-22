package metrics

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"math"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	defaultJobName     = "brd"
	defaultPushTimeout = 10 * time.Second
	shutdownPushTime   = 5 * time.Second
	maxErrorBodyBytes  = 512
)

type httpKey struct {
	listener string
	route    string
	status   int
}

// Registry stores server operational metrics in memory for Prometheus exposition.
// All recording methods are safe for concurrent use and tolerate a nil receiver.
type Registry struct {
	job string

	regenLastSuccessUnix atomic.Int64
	weatherTimeouts      atomic.Uint64
	calendarFetchErrors  atomic.Uint64
	calendarTokenExpiry  atomic.Int64
	transitStaleCache    atomic.Int32
	transitFetchErrors   atomic.Uint64

	mu             sync.RWMutex
	regenErrors    map[string]uint64
	regenDurations map[string]float64
	httpRequests   map[httpKey]uint64
}

// NewRegistry creates a Registry tagged with the given Prometheus job label.
func NewRegistry(job string) *Registry {
	trimmed := strings.TrimSpace(job)
	if trimmed == "" {
		trimmed = defaultJobName
	}
	return &Registry{
		job:            trimmed,
		regenErrors:    make(map[string]uint64),
		regenDurations: make(map[string]float64),
		httpRequests:   make(map[httpKey]uint64),
	}
}

// RecordRegen records the outcome and duration of an image regeneration attempt.
func (r *Registry) RecordRegen(dateSlot string, duration time.Duration, err error, now time.Time) {
	if r == nil {
		return
	}
	slot := normalizeDateSlot(dateSlot)
	secs := duration.Seconds()
	if math.IsNaN(secs) || math.IsInf(secs, 0) || secs < 0 {
		secs = 0
	}

	r.mu.Lock()
	r.regenDurations[slot] = secs
	if err != nil {
		r.regenErrors[slot]++
	}
	r.mu.Unlock()

	if err == nil && !now.IsZero() {
		r.regenLastSuccessUnix.Store(now.Unix())
	}
}

// RecordWeatherTimeout increments the weather widget readiness timeout counter.
func (r *Registry) RecordWeatherTimeout() {
	if r == nil {
		return
	}
	r.weatherTimeouts.Add(1)
}

// RecordCalendarFetchError increments the Google Calendar fetch error counter.
func (r *Registry) RecordCalendarFetchError() {
	if r == nil {
		return
	}
	r.calendarFetchErrors.Add(1)
}

// SetCalendarTokenExpiry records the Unix timestamp of the OAuth2 access token expiry.
func (r *Registry) SetCalendarTokenExpiry(expiry time.Time) {
	if r == nil {
		return
	}
	if expiry.IsZero() {
		r.calendarTokenExpiry.Store(0)
		return
	}
	r.calendarTokenExpiry.Store(expiry.Unix())
}

// RecordTransitFetchError increments the transit stationboard fetch error counter.
func (r *Registry) RecordTransitFetchError() {
	if r == nil {
		return
	}
	r.transitFetchErrors.Add(1)
}

// SetTransitStaleCache sets whether the transit service currently serves stale cached data.
func (r *Registry) SetTransitStaleCache(stale bool) {
	if r == nil {
		return
	}
	if stale {
		r.transitStaleCache.Store(1)
	} else {
		r.transitStaleCache.Store(0)
	}
}

// RecordHTTPRequest increments the HTTP request counter for a listener, route, and status code.
func (r *Registry) RecordHTTPRequest(listener, route string, status int) {
	if r == nil {
		return
	}
	key := httpKey{
		listener: normalizeListener(listener),
		route:    NormalizeRoute(route),
		status:   status,
	}
	r.mu.Lock()
	r.httpRequests[key]++
	r.mu.Unlock()
}

// NormalizeRoute maps a request path to a bounded label value.
func NormalizeRoute(path string) string {
	switch path {
	case "/", "/healthz", "/quill.js", "/quill.snow.css",
		"/img", "/img.sha",
		"/img2", "/img2.sha",
		"/screenshot", "/screenshot2", "/window_screenshot",
		"/edit", "/update",
		"/newtoken", "/savetoken":
		return path
	default:
		return "other"
	}
}

func normalizeDateSlot(slot string) string {
	switch slot {
	case "today", "tomorrow":
		return slot
	default:
		return "other"
	}
}

func normalizeListener(listener string) string {
	switch listener {
	case "local", "tailnet":
		return listener
	default:
		return "other"
	}
}

// EscapeLabel escapes backslash, double-quote, and newline characters for Prometheus labels.
func EscapeLabel(val string) string {
	var b strings.Builder
	b.Grow(len(val))
	for i := 0; i < len(val); i++ {
		switch val[i] {
		case '\\':
			b.WriteString(`\\`)
		case '"':
			b.WriteString(`\"`)
		case '\n':
			b.WriteString(`\n`)
		case '\r':
			continue
		default:
			b.WriteByte(val[i])
		}
	}
	return b.String()
}

// FormatPrometheus renders all metrics in Prometheus text exposition format.
func (r *Registry) FormatPrometheus() string {
	if r == nil {
		return ""
	}
	job := EscapeLabel(r.job)

	var b strings.Builder
	fmt.Fprintf(&b, "brd_regen_last_success_timestamp_seconds{job=%q} %d\n", job, r.regenLastSuccessUnix.Load())
	fmt.Fprintf(&b, "brd_weather_timeout_total{job=%q} %d\n", job, r.weatherTimeouts.Load())
	fmt.Fprintf(&b, "brd_calendar_fetch_errors_total{job=%q} %d\n", job, r.calendarFetchErrors.Load())
	fmt.Fprintf(&b, "brd_calendar_token_expiry_timestamp_seconds{job=%q} %d\n", job, r.calendarTokenExpiry.Load())
	fmt.Fprintf(&b, "brd_transit_stale_cache{job=%q} %d\n", job, r.transitStaleCache.Load())
	fmt.Fprintf(&b, "brd_transit_fetch_errors_total{job=%q} %d\n", job, r.transitFetchErrors.Load())

	r.mu.RLock()
	slots := make([]string, 0, len(r.regenDurations))
	for slot := range r.regenDurations {
		slots = append(slots, slot)
	}
	sort.Strings(slots)
	for _, slot := range slots {
		fmt.Fprintf(&b, "brd_regen_duration_seconds{job=%q,date_slot=%q} %.3f\n", job, slot, r.regenDurations[slot])
	}

	errSlots := make([]string, 0, len(r.regenErrors))
	for slot := range r.regenErrors {
		errSlots = append(errSlots, slot)
	}
	sort.Strings(errSlots)
	for _, slot := range errSlots {
		fmt.Fprintf(&b, "brd_regen_errors_total{job=%q,date_slot=%q} %d\n", job, slot, r.regenErrors[slot])
	}

	keys := make([]httpKey, 0, len(r.httpRequests))
	for k := range r.httpRequests {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool {
		if keys[i].listener != keys[j].listener {
			return keys[i].listener < keys[j].listener
		}
		if keys[i].route != keys[j].route {
			return keys[i].route < keys[j].route
		}
		return keys[i].status < keys[j].status
	})
	for _, k := range keys {
		fmt.Fprintf(&b, "brd_http_requests_total{job=%q,listener=%q,route=%q,status=%q} %d\n",
			job, k.listener, k.route, strconv.Itoa(k.status), r.httpRequests[k])
	}
	r.mu.RUnlock()

	return b.String()
}

// Pusher periodically pushes Prometheus metrics to a VictoriaMetrics endpoint.
type Pusher struct {
	endpoint string
	interval time.Duration
	reg      *Registry
	client   *http.Client
}

// NewPusher creates a Pusher targeting <baseURL>/api/v1/import/prometheus.
func NewPusher(baseURL string, interval time.Duration, reg *Registry, client *http.Client) (*Pusher, error) {
	trimmed := strings.TrimSpace(baseURL)
	u, err := url.Parse(trimmed)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return nil, fmt.Errorf("invalid VictoriaMetrics host %q", baseURL)
	}
	if interval <= 0 {
		return nil, fmt.Errorf("push interval must be positive, got %s", interval)
	}
	if reg == nil {
		return nil, errors.New("metrics registry must not be nil")
	}
	if client == nil {
		client = &http.Client{Timeout: defaultPushTimeout}
	}
	u.Path = strings.TrimRight(u.Path, "/") + "/api/v1/import/prometheus"
	return &Pusher{
		endpoint: u.String(),
		interval: interval,
		reg:      reg,
		client:   client,
	}, nil
}

// PushOnce sends the current Registry snapshot to VictoriaMetrics.
func (p *Pusher) PushOnce(ctx context.Context) error {
	payload := p.reg.FormatPrometheus()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, p.endpoint, strings.NewReader(payload))
	if err != nil {
		return fmt.Errorf("create metrics request: %w", err)
	}
	req.Header.Set("Content-Type", "text/plain; charset=utf-8")

	resp, err := p.client.Do(req)
	if err != nil {
		return fmt.Errorf("post metrics: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, maxErrorBodyBytes))
		return fmt.Errorf("metrics host returned HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	return nil
}

// Run pushes metrics on each tick until ctx finishes, then sends a final snapshot.
func (p *Pusher) Run(ctx context.Context) {
	ticker := time.NewTicker(p.interval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			finalCtx, cancel := context.WithTimeout(context.Background(), shutdownPushTime)
			defer cancel()
			if err := p.PushOnce(finalCtx); err != nil {
				log.Printf("Final metrics push failed: %v", err)
			}
			return
		case <-ticker.C:
			if err := p.PushOnce(ctx); err != nil && ctx.Err() == nil {
				log.Printf("Metrics push failed: %v", err)
			}
		}
	}
}
