// Package progress tracks per-download byte counters in a concurrency-safe
// map, used by the SSE endpoint to report live download progress.
package progress

import (
	"sync"
	"time"
)

// Entry records the state of one in-flight download.
type Entry struct {
	Total     int64
	Sent      int64
	Done      bool
	UpdatedAt time.Time
}

// Map is a concurrency-safe collection of download entries.
type Map struct {
	mu      sync.Mutex
	entries map[string]*Entry
}

// New returns a ready Map and starts a background goroutine that removes
// entries that have been complete or inactive for longer than ttl.
func New(ttl time.Duration) *Map {
	m := &Map{entries: make(map[string]*Entry)}
	go func() {
		t := time.NewTicker(ttl / 2)
		defer t.Stop()
		for range t.C {
			m.reap(ttl)
		}
	}()
	return m
}

// Create registers a new download entry and returns false if the id already
// exists (guards against duplicate IDs from one client).
func (m *Map) Create(id string, total int64) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.entries[id]; ok {
		return false
	}
	m.entries[id] = &Entry{Total: total, UpdatedAt: time.Now()}
	return true
}

// Add increments the bytes-sent counter for id.
func (m *Map) Add(id string, n int64) {
	m.mu.Lock()
	if e, ok := m.entries[id]; ok {
		e.Sent += n
		e.UpdatedAt = time.Now()
	}
	m.mu.Unlock()
}

// Finish marks a download as complete.
func (m *Map) Finish(id string) {
	m.mu.Lock()
	if e, ok := m.entries[id]; ok {
		e.Done = true
		e.UpdatedAt = time.Now()
	}
	m.mu.Unlock()
}

// Get returns a copy of the entry and whether it exists.
func (m *Map) Get(id string) (Entry, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	e, ok := m.entries[id]
	if !ok {
		return Entry{}, false
	}
	return *e, true
}

// Delete removes an entry.
func (m *Map) Delete(id string) {
	m.mu.Lock()
	delete(m.entries, id)
	m.mu.Unlock()
}

// Len returns the number of live entries, used for rate-limiting.
func (m *Map) Len() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.entries)
}

func (m *Map) reap(ttl time.Duration) {
	cutoff := time.Now().Add(-ttl)
	m.mu.Lock()
	for id, e := range m.entries {
		if e.UpdatedAt.Before(cutoff) {
			delete(m.entries, id)
		}
	}
	m.mu.Unlock()
}
