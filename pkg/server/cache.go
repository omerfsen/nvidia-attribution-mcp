// Copyright (c) 2026, Omer Sen.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package server

import (
	"sync"
	"time"

	"github.com/omerfsen/nvidia-attribution-mcp/pkg/verdict"
)

// Cache limits (design B6).
const (
	CacheTTL          = 30 * time.Minute
	MaxCachedViewSize = 8 << 20
)

// Diagnosis is one projected verdict and what produced it. It is what the cache holds,
// never the Service's raw reply.
type Diagnosis struct {
	At      time.Time
	View    *verdict.View
	Job     string
	Sources []string
	Session SessionOut
	Size    int64
}

type cacheEntry struct {
	diagnosis *Diagnosis
	key       string
}

// cache holds projected views in memory, under a byte budget, for CacheTTL. A budget of 0
// turns it off: nothing is stored, so every diagnosis runs and no chain is available.
type cache struct {
	now     func() time.Time
	entries map[string]*cacheEntry
	newest  map[string]string // job -> key of its newest diagnosis
	order   []string          // keys, oldest first
	budget  int64
	bytes   int64
	mu      sync.Mutex
}

func newCache(budget int64, now func() time.Time) *cache {
	return &cache{budget: budget, now: now, entries: map[string]*cacheEntry{}, newest: map[string]string{}}
}

// put stores a diagnosis under key. It reports false when the cache is off or the view is
// over MaxCachedViewSize.
func (c *cache) put(key string, d *Diagnosis) bool {
	if c.budget <= 0 || d.Size > MaxCachedViewSize || d.Size > c.budget {
		return false
	}

	c.mu.Lock()
	defer c.mu.Unlock()

	c.expire()
	c.remove(key)

	for c.bytes+d.Size > c.budget && len(c.order) > 0 {
		c.remove(c.order[0])
	}

	c.entries[key] = &cacheEntry{key: key, diagnosis: d}
	c.order = append(c.order, key)
	c.bytes += d.Size
	c.newest[d.Job] = key

	return true
}

// get returns the diagnosis cached under key, if it is fresh.
func (c *cache) get(key string) (*Diagnosis, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()

	c.expire()

	entry, ok := c.entries[key]
	if !ok {
		return nil, false
	}

	return entry.diagnosis, true
}

// latest returns the newest fresh diagnosis of a job.
func (c *cache) latest(job string) (*Diagnosis, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()

	c.expire()

	key, ok := c.newest[job]
	if !ok {
		return nil, false
	}

	entry, ok := c.entries[key]
	if !ok {
		return nil, false
	}

	return entry.diagnosis, true
}

func (c *cache) stats() (entries int, bytes int64) {
	c.mu.Lock()
	defer c.mu.Unlock()

	c.expire()

	return len(c.entries), c.bytes
}

// expire drops entries older than CacheTTL. The caller holds mu.
func (c *cache) expire() {
	now := c.now()

	for len(c.order) > 0 {
		entry := c.entries[c.order[0]]
		if entry != nil && now.Sub(entry.diagnosis.At) < CacheTTL {
			return
		}

		c.remove(c.order[0])
	}
}

// remove drops one key. The caller holds mu.
func (c *cache) remove(key string) {
	entry, ok := c.entries[key]
	if ok {
		delete(c.entries, key)
		c.bytes -= entry.diagnosis.Size

		if c.newest[entry.diagnosis.Job] == key {
			delete(c.newest, entry.diagnosis.Job)
		}
	}

	for i, k := range c.order {
		if k == key {
			c.order = append(c.order[:i], c.order[i+1:]...)
			break
		}
	}
}
