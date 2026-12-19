package cloudcost

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"
)

// mockQuerier is a CostQuerier for testing.
type mockQuerier struct {
	mu        sync.Mutex
	callCount int
	data      *CostData
	err       error
}

func (m *mockQuerier) GetCurrentCost(_ context.Context, _ string) (*CostData, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.callCount++
	return m.data, m.err
}

func (m *mockQuerier) Provider() string { return "mock" }

func (m *mockQuerier) getCallCount() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.callCount
}

func TestCachedQuerier_CachesResults(t *testing.T) {
	inner := &mockQuerier{
		data: &CostData{
			CurrentSpendMillidollars: 50000,
			Currency:                 "USD",
			FetchedAt:                time.Now(),
		},
	}

	cached := NewCachedQuerier(inner, 5*time.Minute)

	// First call should hit the inner querier.
	data1, err := cached.GetCurrentCost(context.Background(), "production")
	if err != nil {
		t.Fatalf("first call error: %v", err)
	}
	if data1.CurrentSpendMillidollars != 50000 {
		t.Errorf("expected 50000, got %d", data1.CurrentSpendMillidollars)
	}
	if inner.getCallCount() != 1 {
		t.Errorf("expected 1 inner call, got %d", inner.getCallCount())
	}

	// Second call should return cached data.
	data2, err := cached.GetCurrentCost(context.Background(), "production")
	if err != nil {
		t.Fatalf("second call error: %v", err)
	}
	if data2.CurrentSpendMillidollars != 50000 {
		t.Errorf("expected 50000, got %d", data2.CurrentSpendMillidollars)
	}
	if inner.getCallCount() != 1 {
		t.Errorf("expected still 1 inner call after cache hit, got %d", inner.getCallCount())
	}
}

func TestCachedQuerier_DifferentNamespaces(t *testing.T) {
	inner := &mockQuerier{
		data: &CostData{CurrentSpendMillidollars: 10000},
	}

	cached := NewCachedQuerier(inner, 5*time.Minute)

	_, _ = cached.GetCurrentCost(context.Background(), "ns-a")
	_, _ = cached.GetCurrentCost(context.Background(), "ns-b")

	if inner.getCallCount() != 2 {
		t.Errorf("expected 2 inner calls for different namespaces, got %d", inner.getCallCount())
	}
}

func TestCachedQuerier_Invalidate(t *testing.T) {
	inner := &mockQuerier{
		data: &CostData{CurrentSpendMillidollars: 10000},
	}

	cached := NewCachedQuerier(inner, 5*time.Minute)

	_, _ = cached.GetCurrentCost(context.Background(), "prod")
	cached.Invalidate("prod")
	_, _ = cached.GetCurrentCost(context.Background(), "prod")

	if inner.getCallCount() != 2 {
		t.Errorf("expected 2 inner calls after invalidation, got %d", inner.getCallCount())
	}
}

func TestCachedQuerier_PropagatesErrors(t *testing.T) {
	inner := &mockQuerier{
		err: fmt.Errorf("API rate limited"),
	}

	cached := NewCachedQuerier(inner, 5*time.Minute)

	_, err := cached.GetCurrentCost(context.Background(), "prod")
	if err == nil {
		t.Error("expected error to be propagated")
	}
}

func TestCachedQuerier_DefaultTTL(t *testing.T) {
	inner := &mockQuerier{
		data: &CostData{CurrentSpendMillidollars: 1000},
	}

	cached := NewCachedQuerier(inner, 0)
	if cached.ttl != 5*time.Minute {
		t.Errorf("expected default TTL of 5m, got %v", cached.ttl)
	}
}

func TestCachedQuerier_Provider(t *testing.T) {
	inner := &mockQuerier{}
	cached := NewCachedQuerier(inner, time.Minute)
	if cached.Provider() != "mock" {
		t.Errorf("expected provider 'mock', got %q", cached.Provider())
	}
}

func TestCachedQuerier_ConcurrentAccess(t *testing.T) {
	inner := &mockQuerier{
		data: &CostData{CurrentSpendMillidollars: 5000},
	}

	cached := NewCachedQuerier(inner, 5*time.Minute)

	var wg sync.WaitGroup
	for i := 0; i < 50; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, _ = cached.GetCurrentCost(context.Background(), "prod")
		}()
	}
	wg.Wait()

	// At least 1 inner call, no data races, and subsequent calls are cached.
	if inner.getCallCount() < 1 {
		t.Error("expected at least 1 inner call")
	}
}

func TestCachedQuerier_ConcurrentInvalidation(t *testing.T) {
	inner := &mockQuerier{
		data: &CostData{CurrentSpendMillidollars: 9999},
	}
	cached := NewCachedQuerier(inner, 5*time.Minute)

	// Pre-warm the cache.
	_, _ = cached.GetCurrentCost(context.Background(), "prod")

	var wg sync.WaitGroup
	// 30 readers + 20 invalidators running simultaneously — must not panic or race.
	for i := 0; i < 30; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, _ = cached.GetCurrentCost(context.Background(), "prod")
		}()
	}
	for i := 0; i < 20; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			cached.Invalidate("prod")
		}()
	}
	wg.Wait()
}

func TestCachedQuerier_NoDuplicateFetchOnConcurrentExpiry(t *testing.T) {
	inner := &mockQuerier{
		data: &CostData{CurrentSpendMillidollars: 1000},
	}
	cached := NewCachedQuerier(inner, time.Minute)
	_, _ = cached.GetCurrentCost(context.Background(), "prod")
	cached.cache["prod"].expiresAt = time.Now().Add(-time.Second)

	// 20 goroutines all see the cache miss simultaneously.
	var wg sync.WaitGroup
	for i := 0; i < 20; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, _ = cached.GetCurrentCost(context.Background(), "prod")
		}()
	}
	wg.Wait()

	if got := inner.getCallCount(); got != 2 {
		t.Errorf("expected initial fetch and one refresh, got %d calls", got)
	}
}

type delayedQuerier struct {
	started chan struct{}
	release chan struct{}
}

func (q delayedQuerier) Provider() string { return "delayed" }

func (q delayedQuerier) GetCurrentCost(context.Context, string) (*CostData, error) {
	select {
	case <-q.started:
		return &CostData{CurrentSpendMillidollars: 200}, nil
	default:
		close(q.started)
		<-q.release
		return &CostData{CurrentSpendMillidollars: 100}, nil
	}
}

func TestCachedQuerier_InvalidatedFetchCannotOverwriteRefresh(t *testing.T) {
	q := delayedQuerier{started: make(chan struct{}), release: make(chan struct{})}
	cache := NewCachedQuerier(q, time.Minute)
	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _ = cache.GetCurrentCost(context.Background(), "prod")
	}()
	<-q.started
	cache.Invalidate("prod")
	fresh, err := cache.GetCurrentCost(context.Background(), "prod")
	close(q.release)
	<-done
	if err != nil || fresh.CurrentSpendMillidollars != 200 {
		t.Fatalf("refresh returned %v, %v", fresh, err)
	}
	got, err := cache.GetCurrentCost(context.Background(), "prod")
	if err != nil || got.CurrentSpendMillidollars != 200 {
		t.Fatalf("after stale fetch completed, cache returned %v, %v", got, err)
	}
}
