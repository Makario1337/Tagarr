package providers

import (
	"sort"
	"sync"
)

// Entry is a configured provider.
type Entry struct {
	Provider Provider
	Enabled  bool
	Priority int // lower = higher priority
}

// Registry holds the configured providers. It is safe for concurrent use and can be swapped at runtime
// (settings changes).
type Registry struct {
	mu      sync.RWMutex
	entries []Entry
}

func NewRegistry(entries ...Entry) *Registry {
	r := &Registry{}
	r.Set(entries)
	return r
}

// Set replaces the configuration.
func (r *Registry) Set(entries []Entry) {
	cp := append([]Entry(nil), entries...)
	sort.SliceStable(cp, func(i, j int) bool { return cp[i].Priority < cp[j].Priority })
	r.mu.Lock()
	r.entries = cp
	r.mu.Unlock()
}

// All returns every configured provider by priority.
func (r *Registry) All() []Entry {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return append([]Entry(nil), r.entries...)
}

// Enabled returns enabled providers by priority.
func (r *Registry) Enabled() []Provider {
	r.mu.RLock()
	defer r.mu.RUnlock()
	var out []Provider
	for _, e := range r.entries {
		if e.Enabled {
			out = append(out, e.Provider)
		}
	}
	return out
}

// Get returns a provider by name and whether it is enabled.
func (r *Registry) Get(name string) (Provider, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	for _, e := range r.entries {
		if e.Provider.Name() == name {
			return e.Provider, e.Enabled
		}
	}
	return nil, false
}

// Order returns provider names for merging: enabled ones by priority, then disabled ones (their cached data is
// only used when no enabled provider has a record, so toggling a provider never makes data vanish).
func (r *Registry) Order() []string {
	r.mu.RLock()
	defer r.mu.RUnlock()
	var en, dis []string
	for _, e := range r.entries {
		if e.Enabled {
			en = append(en, e.Provider.Name())
		} else {
			dis = append(dis, e.Provider.Name())
		}
	}
	return append(en, dis...)
}

// IsEnabled reports whether the named provider is enabled.
func (r *Registry) IsEnabled(name string) bool {
	_, en := r.Get(name)
	return en
}
