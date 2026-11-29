package pbx

import (
	"sync"
	"time"
)

// queueCounters are the service-level counters of one queue (GOBELISK-46).
// Wait is measured from queue entry to the moment the call left the queue,
// whether it was answered, abandoned or overflowed.
type queueCounters struct {
	Offered     uint64 `json:"offered"`
	Answered    uint64 `json:"answered"`
	Abandoned   uint64 `json:"abandoned"`
	Overflowed  uint64 `json:"overflowed"`
	TotalWaitMS uint64 `json:"total_wait_ms"`
	MaxWaitMS   uint64 `json:"max_wait_ms"`
}

// serviceLevel returns the share of offered calls that were answered, 0..1.
func (c queueCounters) serviceLevel() float64 {
	if c.Offered == 0 {
		return 0
	}
	return float64(c.Answered) / float64(c.Offered)
}

type queueStatsRegistry struct {
	mu sync.Mutex
	m  map[string]*queueCounters
}

func newQueueStatsRegistry() *queueStatsRegistry {
	return &queueStatsRegistry{m: make(map[string]*queueCounters)}
}

func (r *queueStatsRegistry) counters(name string) *queueCounters {
	c := r.m[name]
	if c == nil {
		c = &queueCounters{}
		r.m[name] = c
	}
	return c
}

func (r *queueStatsRegistry) offer(name string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.counters(name).Offered++
}

func (r *queueStatsRegistry) answered(name string, wait time.Duration) {
	r.mu.Lock()
	defer r.mu.Unlock()
	c := r.counters(name)
	c.Answered++
	c.addWait(wait)
}

func (r *queueStatsRegistry) abandoned(name string, wait time.Duration) {
	r.mu.Lock()
	defer r.mu.Unlock()
	c := r.counters(name)
	c.Abandoned++
	c.addWait(wait)
}

func (r *queueStatsRegistry) overflowed(name string, wait time.Duration) {
	r.mu.Lock()
	defer r.mu.Unlock()
	c := r.counters(name)
	c.Overflowed++
	c.addWait(wait)
}

func (c *queueCounters) addWait(d time.Duration) {
	ms := uint64(d.Milliseconds())
	if ms < 0 {
		return
	}
	c.TotalWaitMS += ms
	if ms > c.MaxWaitMS {
		c.MaxWaitMS = ms
	}
}

// snapshot copies the counters for a read-only report.
func (r *queueStatsRegistry) snapshot() map[string]queueCounters {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make(map[string]queueCounters, len(r.m))
	for name, c := range r.m {
		out[name] = *c
	}
	return out
}
