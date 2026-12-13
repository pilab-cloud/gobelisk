// Package apps defines the lightweight pluggable PBX application registry.
package apps

import (
	"fmt"
	"sort"
	"sync"
)

// Context describes an invocation of a PBX application handler.
type Context struct {
	CallID   string
	Caller   string
	Callee   string
	Args     []string
	Metadata map[string]string
}

// Handler is implemented by custom PBX applications.
type Handler interface {
	Name() string
	Description() string
	Run(ctx Context) error
}

// FuncHandler wraps a plain function as a Handler.
type FuncHandler struct {
	AppName string
	Desc    string
	Fn      func(Context) error
}

// Name implements Handler.
func (f FuncHandler) Name() string { return f.AppName }

// Description implements Handler.
func (f FuncHandler) Description() string { return f.Desc }

// Run implements Handler.
func (f FuncHandler) Run(ctx Context) error {
	if f.Fn == nil {
		return fmt.Errorf("app %q has nil handler", f.AppName)
	}
	return f.Fn(ctx)
}

// Registry stores named application handlers safely across goroutines.
type Registry struct {
	mu       sync.RWMutex
	handlers map[string]Handler
}

// NewRegistry creates an empty application registry.
func NewRegistry() *Registry {
	return &Registry{handlers: make(map[string]Handler)}
}

// Register registers h by its Name().
func (r *Registry) Register(h Handler) {
	if h == nil || h.Name() == "" {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.handlers[h.Name()] = h
}

// Get looks up a registered application handler by name.
func (r *Registry) Get(name string) (Handler, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	h, ok := r.handlers[name]
	return h, ok
}

// List returns registered application names sorted lexicographically.
func (r *Registry) List() []string {
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make([]string, 0, len(r.handlers))
	for k := range r.handlers {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// Invoke runs the named application with ctx.
func (r *Registry) Invoke(name string, ctx Context) error {
	h, ok := r.Get(name)
	if !ok {
		return fmt.Errorf("unknown app %q", name)
	}
	return h.Run(ctx)
}
