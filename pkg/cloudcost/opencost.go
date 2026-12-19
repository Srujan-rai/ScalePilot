package cloudcost

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// OpenCostConfig configures the OpenCost adapter.
type OpenCostConfig struct {
	// Endpoint is the OpenCost API base URL, e.g.
	// http://opencost.opencost.svc.cluster.local:9003
	Endpoint string
	// HTTPClient is optional; defaults to a client with a 30s timeout.
	HTTPClient *http.Client
	// Now is optional; defaults to time.Now. Overridable in tests.
	Now func() time.Time
}

// openCostQuerier implements CostQuerier using the OpenCost allocation API.
//
// Unlike cloud billing APIs, OpenCost computes per-namespace cost from pod
// resource requests/usage and node prices, so shared nodes are attributed
// correctly and data is near real time instead of lagging a day.
type openCostQuerier struct {
	endpoint string
	client   *http.Client
	now      func() time.Time
}

// NewOpenCostQuerier creates a CostQuerier backed by OpenCost.
func NewOpenCostQuerier(cfg OpenCostConfig) (CostQuerier, error) {
	u, err := url.Parse(cfg.Endpoint)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return nil, fmt.Errorf("invalid OpenCost endpoint %q: must be an http(s) URL", cfg.Endpoint)
	}
	c := cfg.HTTPClient
	if c == nil {
		c = &http.Client{Timeout: 30 * time.Second}
	}
	now := cfg.Now
	if now == nil {
		now = time.Now
	}
	return &openCostQuerier{endpoint: strings.TrimRight(cfg.Endpoint, "/"), client: c, now: now}, nil
}

func (q *openCostQuerier) Provider() string { return "OpenCost" }

// openCostResponse is the subset of /allocation/compute we use.
// data is a list of allocation sets (one per step); each maps an aggregate
// name (here: namespace) to its allocation.
type openCostResponse struct {
	Code    int                                   `json:"code"`
	Message string                                `json:"message"`
	Data    []map[string]openCostAllocationResult `json:"data"`
}

type openCostAllocationResult struct {
	Name      string   `json:"name"`
	TotalCost *float64 `json:"totalCost"`
}

// GetCurrentCost returns the namespace's cost from the start of the current
// calendar month (UTC) until now, and a linear end-of-month projection.
func (q *openCostQuerier) GetCurrentCost(ctx context.Context, namespace string) (*CostData, error) {
	now := q.now().UTC()
	start := time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, time.UTC)
	end := start.AddDate(0, 1, 0)

	params := url.Values{}
	// RFC3339 window pair is supported by all OpenCost versions.
	params.Set("window", start.Format(time.RFC3339)+","+now.Format(time.RFC3339))
	params.Set("aggregate", "namespace")
	params.Set("accumulate", "true")
	reqURL := q.endpoint + "/allocation/compute?" + params.Encode()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, reqURL, nil)
	if err != nil {
		return nil, fmt.Errorf("building OpenCost request: %w", err)
	}
	resp, err := q.client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("querying OpenCost: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	body, err := io.ReadAll(io.LimitReader(resp.Body, 10<<20))
	if err != nil {
		return nil, fmt.Errorf("reading OpenCost response: %w", err)
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("OpenCost returned HTTP %d: %s", resp.StatusCode, truncate(string(body), 200))
	}

	var parsed openCostResponse
	if err := json.Unmarshal(body, &parsed); err != nil {
		return nil, fmt.Errorf("decoding OpenCost response: %w", err)
	}
	if parsed.Code != 0 && parsed.Code != http.StatusOK {
		return nil, fmt.Errorf("OpenCost error %d: %s", parsed.Code, parsed.Message)
	}

	if parsed.Data == nil {
		return nil, fmt.Errorf("OpenCost response missing allocation data")
	}

	// A namespace with no allocations in the window simply has zero cost.
	var total float64
	for _, set := range parsed.Data {
		if a, ok := set[namespace]; ok {
			if a.TotalCost == nil {
				return nil, fmt.Errorf("OpenCost missing totalCost for namespace %s", namespace)
			}
			total += *a.TotalCost
		}
	}

	if total < 0 || math.IsNaN(total) || math.IsInf(total, 0) {
		return nil, fmt.Errorf("OpenCost returned invalid cost %v for namespace %s", total, namespace)
	}
	spend := dollarsToMillidollars(total)
	return &CostData{
		CurrentSpendMillidollars: spend,
		ForecastMillidollars:     ProjectLinear(spend, start, end, now),
		PeriodStart:              start,
		PeriodEnd:                end,
		Currency:                 "USD",
		FetchedAt:                now,
	}, nil
}

// ProjectLinear extrapolates spend-so-far to the end of the period at the
// average burn rate observed so far. Returns spend unchanged when the elapsed
// time is too short to extrapolate meaningfully (under one hour).
func ProjectLinear(spendMillidollars int64, periodStart, periodEnd, now time.Time) int64 {
	elapsed := now.Sub(periodStart)
	total := periodEnd.Sub(periodStart)
	if elapsed < time.Hour || total <= 0 || now.After(periodEnd) {
		return spendMillidollars
	}
	return int64(math.Round(float64(spendMillidollars) * float64(total) / float64(elapsed)))
}

// ProjectBreachTime returns when spend reaches ceiling at the average burn
// rate observed since periodStart, if that happens before periodEnd. It
// returns false when already at/over the ceiling, when there is no spend or
// too little elapsed time to estimate a rate, or when the period is unknown.
func ProjectBreachTime(spendMillidollars, ceilingMillidollars int64, periodStart, periodEnd, now time.Time) (time.Time, bool) {
	if periodStart.IsZero() || periodEnd.IsZero() || spendMillidollars <= 0 ||
		spendMillidollars >= ceilingMillidollars || now.After(periodEnd) {
		return time.Time{}, false
	}
	elapsed := now.Sub(periodStart)
	if elapsed < time.Hour {
		return time.Time{}, false
	}
	ratePerNs := float64(spendMillidollars) / float64(elapsed)
	at := periodStart.Add(time.Duration(float64(ceilingMillidollars) / ratePerNs))
	if !at.Before(periodEnd) {
		return time.Time{}, false
	}
	return at, true
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "..."
}
