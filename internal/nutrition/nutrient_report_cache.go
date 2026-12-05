package nutrition

import (
	"container/list"
	"sync"
	"time"
)

const (
	nutrientReportCacheEntries = 128
	nutrientReportCacheBytes   = 4 * 1024 * 1024
	nutrientReportCacheTTL     = 5 * time.Minute
)

type nutrientReportCacheKey struct {
	account string
	date    string
	days    int
	cursor  int64
}

type nutrientReportCacheEntry struct {
	key       nutrientReportCacheKey
	data      string
	expiresAt time.Time
}

type nutrientReportCache struct {
	mu      sync.Mutex
	entries map[nutrientReportCacheKey]*list.Element
	recent  list.List
	bytes   int
}

func (c *nutrientReportCache) get(key nutrientReportCacheKey, now time.Time) (string, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	element, found := c.entries[key]
	if !found {
		return "", false
	}
	entry := element.Value.(nutrientReportCacheEntry)
	if !now.Before(entry.expiresAt) {
		c.remove(element)
		return "", false
	}
	c.recent.MoveToFront(element)
	return entry.data, true
}

func (c *nutrientReportCache) put(key nutrientReportCacheKey, data string, now time.Time) {
	if len(data) > nutrientReportCacheBytes {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.entries == nil {
		c.entries = make(map[nutrientReportCacheKey]*list.Element)
	}
	if previous, found := c.entries[key]; found {
		c.remove(previous)
	}
	for len(c.entries) >= nutrientReportCacheEntries || c.bytes+len(data) > nutrientReportCacheBytes {
		c.remove(c.recent.Back())
	}
	entry := nutrientReportCacheEntry{key: key, data: data, expiresAt: now.Add(nutrientReportCacheTTL)}
	c.entries[key] = c.recent.PushFront(entry)
	c.bytes += len(data)
}

func (c *nutrientReportCache) remove(element *list.Element) {
	entry := element.Value.(nutrientReportCacheEntry)
	delete(c.entries, entry.key)
	c.recent.Remove(element)
	c.bytes -= len(entry.data)
}
