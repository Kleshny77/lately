package fooddatacentral

import (
	"errors"
	"net/http"
	"net/url"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"lately/internal/nutrition"
)

type budgetClock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *budgetClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *budgetClock) Advance(delay time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(delay)
}

func newBudgetClock() *budgetClock {
	return &budgetClock{now: time.Date(2026, 11, 27, 10, 0, 0, 0, time.UTC)}
}

func requireRetryDelay(t *testing.T, err error, want time.Duration) {
	t.Helper()
	var temporary *nutrition.TemporaryNutrientSourceError
	if !errors.As(err, &temporary) || temporary.RetryAfter != want {
		t.Fatalf("error = %v, want temporary error with remaining delay %s", err, want)
	}
}

func TestCooldownBlocksDifferentBarcodesAndEndpointsUntilExpiry(t *testing.T) {
	clock := newBudgetClock()
	var calls atomic.Int32
	client := clientForServer(t, func(w http.ResponseWriter, _ *http.Request) {
		if calls.Add(1) == 1 {
			w.Header().Set("Retry-After", "120")
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		writeJSON(t, w, testSearchPage())
	})
	client.now = clock.Now
	_, err := client.Lookup(t.Context(), testIdentity())
	requireRetryDelay(t, err, 120*time.Second)
	var initial *nutrition.TemporaryNutrientSourceError
	if !errors.As(err, &initial) || initial.Deferred {
		t.Fatal("actual upstream 429 was marked as a skipped attempt")
	}
	clock.Advance(30 * time.Second)
	another := testIdentity()
	another.GTIN = "4006381333931"
	_, err = client.Lookup(t.Context(), another)
	requireRetryDelay(t, err, 90*time.Second)
	var deferred *nutrition.TemporaryNutrientSourceError
	if !errors.As(err, &deferred) || !deferred.Deferred {
		t.Fatal("locally skipped request must preserve the caller retry budget")
	}
	var detail any
	_, err = client.get(t.Context(), "/fdc/v1/food/70002", url.Values{"format": {"full"}}, &detail)
	requireRetryDelay(t, err, 90*time.Second)
	if calls.Load() != 1 {
		t.Fatalf("cooldown made %d requests, want only the initial 429", calls.Load())
	}
	clock.Advance(90 * time.Second)
	result, err := client.Lookup(t.Context(), another)
	if err != nil || result.Status != "not_found" || calls.Load() != 2 {
		t.Fatalf("at expiry: %+v, %v, %d requests", result, err, calls.Load())
	}
}

func TestCooldownDoesNotBlockAnotherClientKey(t *testing.T) {
	var calls atomic.Int32
	client := clientForServer(t, func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.URL.Query().Get("api_key") == testAPIKey {
			w.Header().Set("Retry-After", "90")
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		writeJSON(t, w, testSearchPage())
	})
	_, err := client.Lookup(t.Context(), testIdentity())
	requireRetryDelay(t, err, 90*time.Second)
	other, err := New("another_test_key")
	if err != nil {
		t.Fatal(err)
	}
	other.origin = client.origin
	result, err := other.Lookup(t.Context(), testIdentity())
	if err != nil || result.Status != "not_found" || calls.Load() != 2 {
		t.Fatalf("other key: %+v, %v, %d requests", result, err, calls.Load())
	}
}

func TestCooldownRetainsLatestDeadlineFromConcurrent429Responses(t *testing.T) {
	for _, test := range []struct {
		name, laterHint string
		wantDelay       time.Duration
	}{
		{"shorter cannot reopen", "30", 110 * time.Second},
		{"longer extends", "240", 240 * time.Second},
	} {
		t.Run(test.name, func(t *testing.T) {
			clock := newBudgetClock()
			entered := make(chan string, 2)
			first, later := make(chan struct{}), make(chan struct{})
			client := clientForServer(t, func(w http.ResponseWriter, r *http.Request) {
				entered <- r.URL.Path
				hint := "120"
				gate := first
				if r.URL.Path != "/first" {
					gate = later
					hint = test.laterHint
				}
				select {
				case <-gate:
				case <-r.Context().Done():
					return
				}
				w.Header().Set("Retry-After", hint)
				w.WriteHeader(http.StatusTooManyRequests)
			})
			client.now = clock.Now
			out := make(chan error, 2)
			for _, path := range []string{"/first", "/later"} {
				go func() {
					var value any
					_, err := client.get(t.Context(), path, url.Values{}, &value)
					out <- err
				}()
			}
			<-entered
			<-entered
			close(first)
			requireRetryDelay(t, <-out, 120*time.Second)
			clock.Advance(10 * time.Second)
			close(later)
			requireRetryDelay(t, <-out, test.wantDelay)
			requireRetryDelay(t, client.cooldownError(), test.wantDelay)
		})
	}
}

func TestCooldownSupportsHTTPDateAndExistingDefaultDelay(t *testing.T) {
	for _, test := range []struct {
		name, header string
		want         time.Duration
	}{
		{"date", newBudgetClock().Now().Add(90 * time.Second).Format(http.TimeFormat), 90 * time.Second},
		{"missing", "", time.Hour},
		{"malformed", "tomorrow", time.Hour},
		{"expired", "Sun, 06 Nov 1994 08:49:37 GMT", time.Hour},
	} {
		t.Run(test.name, func(t *testing.T) {
			clock := newBudgetClock()
			client := clientForServer(t, func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Retry-After", test.header)
				w.WriteHeader(http.StatusTooManyRequests)
			})
			client.now = clock.Now
			_, err := client.Lookup(t.Context(), testIdentity())
			requireRetryDelay(t, err, test.want)
			clock.Advance(500 * time.Millisecond)
			requireRetryDelay(t, client.cooldownError(), test.want-500*time.Millisecond)
		})
	}
}

func TestOtherFailuresKeepPriorRetryBehaviorWithoutPausingKey(t *testing.T) {
	for _, test := range []struct {
		name, header string
		status       int
		temporary    bool
	}{
		{"503", "60", http.StatusServiceUnavailable, true},
		{"unrepresentable 429 delay", "9223372037", http.StatusTooManyRequests, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			var calls atomic.Int32
			client := clientForServer(t, func(w http.ResponseWriter, _ *http.Request) {
				if calls.Add(1) == 1 {
					w.Header().Set("Retry-After", test.header)
					w.WriteHeader(test.status)
					return
				}
				writeJSON(t, w, testSearchPage())
			})
			_, err := client.Lookup(t.Context(), testIdentity())
			var temporary *nutrition.TemporaryNutrientSourceError
			if err == nil || errors.As(err, &temporary) != test.temporary {
				t.Fatalf("initial error = %v", err)
			}
			result, err := client.Lookup(t.Context(), testIdentity())
			if err != nil || result.Status != "not_found" || calls.Load() != 2 {
				t.Fatalf("subsequent lookup = %+v, %v, %d requests", result, err, calls.Load())
			}
		})
	}
}
