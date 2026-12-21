package cloudcost

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func fixedNow() time.Time { return time.Date(2026, 12, 11, 0, 0, 0, 0, time.UTC) } // 10 days into a 31-day month

func newTestOpenCost(t *testing.T, handler http.HandlerFunc) CostQuerier {
	t.Helper()
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	q, err := NewOpenCostQuerier(OpenCostConfig{Endpoint: srv.URL + "/", Now: fixedNow})
	if err != nil {
		t.Fatal(err)
	}
	return q
}

func TestOpenCost_SumsNamespaceAcrossSetsAndProjects(t *testing.T) {
	var gotQuery string
	q := newTestOpenCost(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/allocation/compute" {
			t.Errorf("path = %s", r.URL.Path)
		}
		gotQuery = r.URL.RawQuery
		_, _ = w.Write([]byte(`{"code":200,"data":[
			{"production":{"name":"production","totalCost":40.5},"dev":{"name":"dev","totalCost":9}},
			{"production":{"name":"production","totalCost":9.5}}
		]}`))
	})

	cd, err := q.GetCurrentCost(context.Background(), "production")
	if err != nil {
		t.Fatal(err)
	}
	if cd.CurrentSpendMillidollars != 50000 {
		t.Errorf("spend = %d, want 50000", cd.CurrentSpendMillidollars)
	}
	// $50 over 10 of 31 days → $155 projected.
	if cd.ForecastMillidollars != 155000 {
		t.Errorf("forecast = %d, want 155000", cd.ForecastMillidollars)
	}
	for _, want := range []string{"aggregate=namespace", "accumulate=true", "window=2026-12-01T00%3A00%3A00Z%2C2026-12-11T00%3A00%3A00Z"} {
		if !strings.Contains(gotQuery, want) {
			t.Errorf("query %q missing %q", gotQuery, want)
		}
	}
	if !cd.PeriodStart.Equal(time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)) ||
		!cd.PeriodEnd.Equal(time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)) {
		t.Errorf("period = %v..%v", cd.PeriodStart, cd.PeriodEnd)
	}
}

func TestOpenCost_UnknownNamespaceIsZero(t *testing.T) {
	q := newTestOpenCost(t, func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"code":200,"data":[{"dev":{"name":"dev","totalCost":9}}]}`))
	})
	cd, err := q.GetCurrentCost(context.Background(), "production")
	if err != nil || cd.CurrentSpendMillidollars != 0 {
		t.Errorf("got %+v, %v; want zero spend", cd, err)
	}
}

func TestOpenCost_Errors(t *testing.T) {
	cases := map[string]http.HandlerFunc{
		"http 500": func(w http.ResponseWriter, _ *http.Request) {
			http.Error(w, "boom", http.StatusInternalServerError)
		},
		"api error code": func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte(`{"code":400,"message":"bad window"}`))
		},
		"bad json": func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte(`{nope`))
		},
		"missing allocations": func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte(`{"code":200}`))
		},
		"missing cost": func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte(`{"code":200,"data":[{"production":{}}]}`))
		},
		"negative cost": func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte(`{"code":200,"data":[{"production":{"totalCost":-5}}]}`))
		},
	}
	for name, h := range cases {
		t.Run(name, func(t *testing.T) {
			q := newTestOpenCost(t, h)
			if _, err := q.GetCurrentCost(context.Background(), "production"); err == nil {
				t.Error("expected error")
			}
		})
	}
}

func TestOpenCost_InvalidEndpoint(t *testing.T) {
	for _, ep := range []string{"", "opencost:9003", "ftp://x", "http://"} {
		if _, err := NewOpenCostQuerier(OpenCostConfig{Endpoint: ep}); err == nil {
			t.Errorf("endpoint %q: expected error", ep)
		}
	}
}

func TestProjectLinear(t *testing.T) {
	start := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	end := start.AddDate(0, 1, 0)
	if got := ProjectLinear(1000, start, end, start.Add(30*time.Minute)); got != 1000 {
		t.Errorf("under an hour should not extrapolate, got %d", got)
	}
	if got := ProjectLinear(1000, start, end, end.Add(time.Hour)); got != 1000 {
		t.Errorf("after period end should not extrapolate, got %d", got)
	}
	mid := start.Add(end.Sub(start) / 2)
	if got := ProjectLinear(1000, start, end, mid); got != 2000 {
		t.Errorf("halfway should double, got %d", got)
	}
}

func TestProjectBreachTime(t *testing.T) {
	start := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	end := start.AddDate(0, 1, 0)
	now := start.AddDate(0, 0, 10) // day 10

	// $50 in 10 days, $100 ceiling → $5/day → breach on day 20.
	at, ok := ProjectBreachTime(50000, 100000, start, end, now)
	if !ok || !at.Equal(start.AddDate(0, 0, 20)) {
		t.Errorf("got %v, %v; want day 20", at, ok)
	}

	cases := map[string]struct {
		spend, ceiling int64
		start, end     time.Time
		now            time.Time
	}{
		"already breached":      {100000, 100000, start, end, now},
		"no spend":              {0, 100000, start, end, now},
		"breach after period":   {10000, 100000, start, end, now},
		"under an hour elapsed": {50000, 100000, start, end, start.Add(30 * time.Minute)},
		"unknown period":        {50000, 100000, time.Time{}, time.Time{}, now},
		"after period end":      {50000, 100000, start, end, end.Add(time.Hour)},
	}
	for name, tc := range cases {
		if _, ok := ProjectBreachTime(tc.spend, tc.ceiling, tc.start, tc.end, tc.now); ok {
			t.Errorf("%s: expected no projected breach", name)
		}
	}
}
