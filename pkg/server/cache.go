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

// Cache limits.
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
	newest  map[string]string // job -> key of the diagnosis attribution_diagnose_job last returned
	// uncached holds jobs whose last returned diagnosis could not be kept (the cache is off, or
	// the view was too large), so the chain tool says why there is no graph.
	uncached map[string]bool
	order    []string // keys, oldest first
	budget   int64
	bytes    int64
	mu       sync.Mutex
}

func newCache(budget int64, now func() time.Time) *cache {
	return &cache{
		budget: budget, now: now, entries: map[string]*cacheEntry{}, newest: map[string]string{},
		uncached: map[string]bool{},
	}
}

// put stores a diagnosis under key and makes it the job's newest. It reports false when the
// cache is off or the view is over MaxCachedViewSize; the job then has no newest, so the
// chain tool never shows an older diagnosis than the one just returned.
func (c *cache) put(key string, d *Diagnosis) bool {
	c.mu.Lock()
	defer c.mu.Unlock()

	if c.budget <= 0 || d.Size > MaxCachedViewSize || d.Size > c.budget {
		delete(c.newest, d.Job)
		c.uncached[d.Job] = true

		return false
	}

	delete(c.uncached, d.Job)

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

// serve returns the diagnosis cached under key when it is fresh and usable says it may be
// served. Only then does it become the job's newest: a hit that is not served (a lossy
// verdict, rerun and then refused or failed) leaves the chain and cached_verdict on the
// diagnosis attribution_diagnose_job last returned.
func (c *cache) serve(key string, usable func(*Diagnosis) bool) (*Diagnosis, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()

	c.expire()

	entry, ok := c.entries[key]
	if !ok || !usable(entry.diagnosis) {
		return nil, false
	}

	c.newest[entry.diagnosis.Job] = key
	delete(c.uncached, entry.diagnosis.Job)

	return entry.diagnosis, true
}

// latest returns the fresh diagnosis attribution_diagnose_job last returned for a job.
// uncached is true when that diagnosis was returned but could not be kept.
func (c *cache) latest(job string) (d *Diagnosis, ok, uncached bool) {
	c.mu.Lock()
	defer c.mu.Unlock()

	c.expire()

	if c.uncached[job] {
		return nil, false, true
	}

	key, ok := c.newest[job]
	if !ok {
		return nil, false, false
	}

	entry, ok := c.entries[key]
	if !ok {
		return nil, false, false
	}

	return entry.diagnosis, true, false
}

// off reports a cache that keeps nothing.
func (c *cache) off() bool { return c.budget <= 0 }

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
