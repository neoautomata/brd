package metrics

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestNewBatteryClientValidation(t *testing.T) {
	if _, err := NewBatteryClient("", "brd", nil, nil); err == nil {
		t.Fatal("expected error for empty URL")
	}
	if _, err := NewBatteryClient("ftp://metrics.local", "brd", nil, nil); err == nil {
		t.Fatal("expected error for invalid scheme")
	}
}

func TestBatteryClientLatestBattery(t *testing.T) {
	fixedNow := time.Unix(1795500000, 0)

	cases := []struct {
		name       string
		statusCode int
		body       string
		want       BatteryReading
	}{
		{
			name:       "fresh battery reading",
			statusCode: http.StatusOK,
			body:       `{"status":"success","data":{"resultType":"vector","result":[{"metric":{"job":"brd"},"value":[1795500000,"87.4"]}]}}`,
			want:       BatteryReading{Percent: 87, Known: true},
		},
		{
			name:       "clamps over 100",
			statusCode: http.StatusOK,
			body:       `{"status":"success","data":{"resultType":"vector","result":[{"metric":{"job":"brd"},"value":[1795500000,"105"]}]}}`,
			want:       BatteryReading{Percent: 100, Known: true},
		},
		{
			name:       "clamps negative to 0",
			statusCode: http.StatusOK,
			body:       `{"status":"success","data":{"resultType":"vector","result":[{"metric":{"job":"brd"},"value":[1795500000,"-5"]}]}}`,
			want:       BatteryReading{Percent: 0, Known: true},
		},
		{
			name:       "stale over 24h returns empty result",
			statusCode: http.StatusOK,
			body:       `{"status":"success","data":{"resultType":"vector","result":[]}}`,
			want:       BatteryReading{Known: false},
		},
		{
			name:       "NaN value treated as unknown",
			statusCode: http.StatusOK,
			body:       `{"status":"success","data":{"resultType":"vector","result":[{"metric":{"job":"brd"},"value":[1795500000,"NaN"]}]}}`,
			want:       BatteryReading{Known: false},
		},
		{
			name:       "HTTP 500 treated as unknown",
			statusCode: http.StatusInternalServerError,
			body:       `internal error`,
			want:       BatteryReading{Known: false},
		},
		{
			name:       "malformed JSON treated as unknown",
			statusCode: http.StatusOK,
			body:       `{not-json`,
			want:       BatteryReading{Known: false},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var gotPath, gotQuery, gotTime string
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				gotPath = r.URL.Path
				gotQuery = r.URL.Query().Get("query")
				gotTime = r.URL.Query().Get("time")
				w.WriteHeader(tc.statusCode)
				_, _ = w.Write([]byte(tc.body))
			}))
			defer srv.Close()

			c, err := NewBatteryClient(srv.URL+"/", "brd", srv.Client(), func() time.Time { return fixedNow })
			if err != nil {
				t.Fatalf("NewBatteryClient: %v", err)
			}

			got := c.LatestBattery(context.Background())
			if got != tc.want {
				t.Fatalf("LatestBattery() = %+v, want %+v", got, tc.want)
			}
			if gotPath != "/api/v1/query" {
				t.Errorf("path = %q, want /api/v1/query", gotPath)
			}
			wantQuery := `last_over_time(battery_percent{job="brd"}[24h])`
			if gotQuery != wantQuery {
				t.Errorf("query = %q, want %q", gotQuery, wantQuery)
			}
			if gotTime != "1795500000" {
				t.Errorf("time = %q, want 1795500000", gotTime)
			}
		})
	}
}
