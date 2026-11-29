package pbx

import (
	"sync"
	"time"
)

// Agent availability for queues (GOBELISK-43 / 45). An extension is available
// unless it logged out or is in wrap-up; that keeps queues working without
// requiring every deployment to use login codes.

type agentRegistry struct {
	mu        sync.Mutex
	loggedOut map[string]bool
	wrapUntil map[string]time.Time
}

func newAgentRegistry() *agentRegistry {
	return &agentRegistry{
		loggedOut: make(map[string]bool),
		wrapUntil: make(map[string]time.Time),
	}
}

// login makes an extension available to queues.
func (a *agentRegistry) login(ext string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	delete(a.loggedOut, ext)
	delete(a.wrapUntil, ext)
}

// setAgentAvailable logs an extension in or out of queue rotation.
func (s *Server) setAgentAvailable(ext string, available bool) {
	if ext == "" {
		return
	}
	if available {
		s.agents.login(ext)
		return
	}
	s.agents.logout(ext)
}

// logout removes an extension from queue rotation.
func (a *agentRegistry) logout(ext string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.loggedOut[ext] = true
}

// isLoggedOut reports whether the extension explicitly logged out.
func (a *agentRegistry) isLoggedOut(ext string) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.loggedOut[ext]
}

// startWrapUp keeps the extension out of rotation for d.
func (a *agentRegistry) startWrapUp(ext string, d time.Duration) {
	if ext == "" || d <= 0 {
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	a.wrapUntil[ext] = time.Now().Add(d)
}

// available reports whether the extension may receive a queue call now.
func (a *agentRegistry) available(ext string) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.loggedOut[ext] {
		return false
	}
	if until, ok := a.wrapUntil[ext]; ok {
		if time.Now().After(until) {
			delete(a.wrapUntil, ext)
			return true
		}
		return false
	}
	return true
}

// stateOf returns "logged-out", "wrap-up" or "available" for reporting.
func (a *agentRegistry) stateOf(ext string) string {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.loggedOut[ext] {
		return "logged-out"
	}
	if until, ok := a.wrapUntil[ext]; ok && time.Now().Before(until) {
		return "wrap-up"
	}
	return "available"
}
