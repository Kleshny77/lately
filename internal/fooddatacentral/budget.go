package fooddatacentral

import (
	"fmt"
	"net/http"
	"sync"
	"time"

	"lately/internal/nutrition"
)

type requestBudget struct {
	mu           sync.Mutex
	blockedUntil time.Time
}

func (b *requestBudget) remaining(now time.Time) time.Duration {
	b.mu.Lock()
	defer b.mu.Unlock()
	return max(0, b.blockedUntil.Sub(now))
}

func (b *requestBudget) pause(now time.Time, delay time.Duration) time.Duration {
	b.mu.Lock()
	defer b.mu.Unlock()
	// Responses already in flight can arrive out of order. A shorter hint
	// must not reopen the key before the longest observed deadline.
	if until := now.Add(delay); until.After(b.blockedUntil) {
		b.blockedUntil = until
	}
	return b.blockedUntil.Sub(now)
}

func (c *Client) cooldownError() error {
	if delay := c.budget.remaining(c.now()); delay > 0 {
		return &nutrition.TemporaryNutrientSourceError{
			Err:        fmt.Errorf("USDA FoodData Central HTTP status %d", http.StatusTooManyRequests),
			RetryAfter: delay,
			Deferred:   true,
		}
	}
	return nil
}
