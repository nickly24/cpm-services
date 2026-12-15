package ratings

import (
	"context"
	"sync"
)

// Bound the memory used by immutable, already serialized publications. Only
// one cold build at a time; other divisions can still read warm entries.
const reportCacheBytes = 24 << 20
const reportCacheEntries = 16

type reportKey struct {
	organization, division int64
	job                    string
	revision               int64
}
type reportEntry struct {
	key  reportKey
	body []byte
}
type reportCache struct {
	mu       sync.Mutex
	recent   []reportEntry
	size     int
	building chan struct{}
}

func (c *reportCache) get(ctx context.Context, key reportKey, build func() ([]byte, error)) ([]byte, error) {
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		c.mu.Lock()
		for i, item := range c.recent {
			if item.key == key {
				copy(c.recent[1:i+1], c.recent[:i])
				c.recent[0] = item
				c.mu.Unlock()
				return item.body, nil
			}
		}
		if done := c.building; done != nil {
			c.mu.Unlock()
			select {
			case <-done:
				continue
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
		c.building = make(chan struct{})
		c.mu.Unlock()
		break
	}
	defer func() {
		c.mu.Lock()
		close(c.building)
		c.building = nil
		c.mu.Unlock()
	}()
	body, err := build()
	if err == nil && len(body) <= reportCacheBytes {
		c.mu.Lock()
		for len(c.recent) >= reportCacheEntries || c.size+len(body) > reportCacheBytes {
			last := len(c.recent) - 1
			c.size -= len(c.recent[last].body)
			c.recent[last] = reportEntry{}
			c.recent = c.recent[:last]
		}
		c.recent = append([]reportEntry{{key, body}}, c.recent...)
		c.size += len(body)
		c.mu.Unlock()
	}
	return body, err
}
