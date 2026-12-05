package nutrition

import (
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestNutrientReportCacheEvictsLeastRecentlyUsed(t *testing.T) {
	var cache nutrientReportCache
	now := time.Date(2026, 12, 4, 0, 0, 0, 0, time.UTC)
	key := nutrientReportCacheKey{account: "test", date: "2026-12-03", days: 7}
	for index := range nutrientReportCacheEntries {
		key.cursor = int64(index)
		cache.put(key, "{}", now)
	}
	key.cursor = 0
	if _, hit := cache.get(key, now); !hit {
		t.Fatal("first entry was evicted before the count limit")
	}
	key.cursor = int64(nutrientReportCacheEntries)
	cache.put(key, "{}", now)
	key.cursor = 0
	if _, hit := cache.get(key, now); !hit {
		t.Fatal("recently read entry was evicted")
	}
	key.cursor = 1
	if _, hit := cache.get(key, now); hit {
		t.Fatal("least recently used entry stayed over the count limit")
	}
}

func TestNutrientReportCacheLimitsPayloadBytes(t *testing.T) {
	var cache nutrientReportCache
	now := time.Date(2026, 12, 4, 0, 0, 0, 0, time.UTC)
	first := nutrientReportCacheKey{account: "test", date: "2026-12-03", days: 7, cursor: 1}
	second := first
	second.days = 30
	large := strings.Repeat("a", nutrientReportCacheBytes/2+1)
	cache.put(first, large, now)
	cache.put(second, large, now)
	if _, hit := cache.get(first, now); hit {
		t.Fatal("entry stayed over the payload budget")
	}
	cache.put(first, strings.Repeat("b", nutrientReportCacheBytes+1), now)
	if _, hit := cache.get(first, now); hit {
		t.Fatal("oversized response populated the cache")
	}
	if got, hit := cache.get(second, now); !hit || got != large {
		t.Fatal("skipping an oversized response affected another entry")
	}
}

func TestNutrientReportCacheExpiresFromInsertion(t *testing.T) {
	var cache nutrientReportCache
	now := time.Date(2026, 12, 4, 0, 0, 0, 0, time.UTC)
	key := nutrientReportCacheKey{account: "test", date: "2026-12-03", days: 7, cursor: 1}
	cache.put(key, "{}", now)
	deadline := now.Add(nutrientReportCacheTTL)
	if _, hit := cache.get(key, deadline.Add(-time.Nanosecond)); !hit {
		t.Fatal("entry expired before its deadline")
	}
	if _, hit := cache.get(key, deadline); hit || cache.bytes != 0 {
		t.Fatal("reading an entry extended its lifetime or kept its payload")
	}
}

func TestNutrientReportCacheDoesNotReplaceNewerCursor(t *testing.T) {
	var cache nutrientReportCache
	now := time.Date(2026, 12, 4, 0, 0, 0, 0, time.UTC)
	current := nutrientReportCacheKey{account: "test", date: "2026-12-03", days: 7, cursor: 6}
	previous := current
	previous.cursor--
	cache.put(current, "current", now)
	cache.put(previous, "previous", now)
	if got, hit := cache.get(current, now); !hit || got != "current" {
		t.Fatal("late computation replaced the current cursor's result")
	}
}

func TestNutrientReportCacheConcurrentReadsAndWrites(t *testing.T) {
	var cache nutrientReportCache
	now := time.Date(2026, 12, 4, 0, 0, 0, 0, time.UTC)
	var workers sync.WaitGroup
	for index := range 12 {
		workers.Go(func() {
			account := "test-" + strconv.Itoa(index)
			key := nutrientReportCacheKey{account: account, date: "2026-12-03", days: 7, cursor: 1}
			for range 30 {
				cache.put(key, account, now)
				if result, hit := cache.get(key, now); !hit || result != account {
					t.Errorf("unexpected cache value for %s: %q, hit %v", account, result, hit)
				}
			}
		})
	}
	workers.Wait()
}
