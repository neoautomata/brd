package metrics

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"math"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

const (
	defaultBatteryQueryTimeout = 3 * time.Second
	maxBatteryResponseBytes    = 1 << 20 // 1 MiB
)

// BatteryReading holds the latest battery percentage fetched from VictoriaMetrics.
type BatteryReading struct {
	Percent int
	Known   bool
}

// BatteryClient queries VictoriaMetrics for the latest non-stale battery percentage.
type BatteryClient struct {
	endpoint string
	job      string
	client   *http.Client
	nowFn    func() time.Time
}

// NewBatteryClient creates a BatteryClient targeting <baseURL>/api/v1/query.
func NewBatteryClient(baseURL, job string, client *http.Client, nowFn func() time.Time) (*BatteryClient, error) {
	trimmed := strings.TrimSpace(baseURL)
	u, err := url.Parse(trimmed)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return nil, fmt.Errorf("invalid VictoriaMetrics host %q", baseURL)
	}
	trimmedJob := strings.TrimSpace(job)
	if trimmedJob == "" {
		trimmedJob = defaultJobName
	}
	if client == nil {
		client = &http.Client{Timeout: defaultBatteryQueryTimeout}
	}
	if nowFn == nil {
		nowFn = time.Now
	}
	u.Path = strings.TrimRight(u.Path, "/") + "/api/v1/query"
	return &BatteryClient{
		endpoint: u.String(),
		job:      trimmedJob,
		client:   client,
		nowFn:    nowFn,
	}, nil
}

type promQueryResponse struct {
	Status string `json:"status"`
	Data   struct {
		Result []struct {
			Value []any `json:"value"`
		} `json:"result"`
	} `json:"data"`
}

// LatestBattery fetches the latest battery_percent sample within the past 24 hours.
// It returns Known=false when the sample is older than 24 hours, missing, or unreachable.
func (c *BatteryClient) LatestBattery(ctx context.Context) BatteryReading {
	if c == nil {
		return BatteryReading{}
	}

	u, err := url.Parse(c.endpoint)
	if err != nil {
		return BatteryReading{}
	}
	q := u.Query()
	q.Set("query", fmt.Sprintf(`last_over_time(battery_percent{job="%s"}[24h])`, EscapeLabel(c.job)))
	q.Set("time", strconv.FormatInt(c.nowFn().Unix(), 10))
	u.RawQuery = q.Encode()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		log.Printf("Create battery query request failed: %v", err)
		return BatteryReading{}
	}

	resp, err := c.client.Do(req)
	if err != nil {
		if ctx.Err() == nil {
			log.Printf("Query battery metric failed: %v", err)
		}
		return BatteryReading{}
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, maxErrorBodyBytes))
		log.Printf("Battery query returned HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
		return BatteryReading{}
	}

	body, err := io.ReadAll(io.LimitReader(resp.Body, maxBatteryResponseBytes))
	if err != nil {
		log.Printf("Read battery query response failed: %v", err)
		return BatteryReading{}
	}

	return parseBatteryQueryResponse(body)
}

func parseBatteryQueryResponse(body []byte) BatteryReading {
	var parsed promQueryResponse
	if err := json.Unmarshal(body, &parsed); err != nil {
		log.Printf("Decode battery query response failed: %v", err)
		return BatteryReading{}
	}
	if parsed.Status != "success" || len(parsed.Data.Result) == 0 {
		return BatteryReading{}
	}
	vals := parsed.Data.Result[0].Value
	if len(vals) != 2 {
		return BatteryReading{}
	}
	rawStr, ok := vals[1].(string)
	if !ok {
		return BatteryReading{}
	}
	f, err := strconv.ParseFloat(strings.TrimSpace(rawStr), 64)
	if err != nil || math.IsNaN(f) || math.IsInf(f, 0) {
		return BatteryReading{}
	}
	if f < 0 {
		f = 0
	} else if f > 100 {
		f = 100
	}
	return BatteryReading{
		Percent: int(math.Round(f)),
		Known:   true,
	}
}
