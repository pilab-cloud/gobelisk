package media

import (
	"sync"
	"time"
)

// MixerMember represents one audio participant attached to a Mixer.
type MixerMember struct {
	ID    string
	Muted bool
	Send  func([]int16) error

	mu    sync.Mutex
	queue [][]int16
}

func (m *MixerMember) push(samples []int16) {
	if len(samples) == 0 {
		return
	}
	cp := append([]int16(nil), samples...)
	m.mu.Lock()
	// Keep buffer bounded (~400ms max) so slow senders don't build unbounded lag.
	if len(m.queue) >= 20 {
		m.queue = m.queue[1:]
	}
	m.queue = append(m.queue, cp)
	m.mu.Unlock()
}

func (m *MixerMember) popFrame() []int16 {
	m.mu.Lock()
	defer m.mu.Unlock()
	if len(m.queue) == 0 {
		return nil
	}
	f := m.queue[0]
	m.queue = m.queue[1:]
	return f
}

// Mixer performs 8 kHz N-way mix-minus audio bridging for moderated
// conferences and multi-party intercoms.
type Mixer struct {
	mu      sync.Mutex
	members map[string]*MixerMember

	closed    chan struct{}
	closeOnce sync.Once
	wg        sync.WaitGroup
}

// NewMixer starts an 8 kHz, 20 ms tick conference mixer.
func NewMixer() *Mixer {
	m := &Mixer{
		members: make(map[string]*MixerMember),
		closed:  make(chan struct{}),
	}
	m.wg.Add(1)
	go m.loop()
	return m
}

// Join registers a participant in the mixer.
func (m *Mixer) Join(id string, send func([]int16) error) *MixerMember {
	m.mu.Lock()
	defer m.mu.Unlock()
	mem := &MixerMember{ID: id, Send: send}
	m.members[id] = mem
	return mem
}

// Leave removes a participant from the mixer.
func (m *Mixer) Leave(id string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.members, id)
}

// SetMuted mutes or unmutes a participant's microphone contribution.
func (m *Mixer) SetMuted(id string, muted bool) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	mem, ok := m.members[id]
	if !ok {
		return false
	}
	mem.mu.Lock()
	mem.Muted = muted
	mem.mu.Unlock()
	return true
}

// Push submits decoded PCM audio from participant id into the mix.
func (m *Mixer) Push(id string, samples []int16) {
	m.mu.Lock()
	mem := m.members[id]
	m.mu.Unlock()
	if mem == nil {
		return
	}
	mem.mu.Lock()
	muted := mem.Muted
	mem.mu.Unlock()
	if muted {
		return
	}
	mem.push(samples)
}

func (m *Mixer) loop() {
	defer m.wg.Done()
	ticker := time.NewTicker(FrameDuration)
	defer ticker.Stop()

	for {
		select {
		case <-m.closed:
			return
		case <-ticker.C:
			m.mixTick()
		}
	}
}

func (m *Mixer) mixTick() {
	m.mu.Lock()
	snap := make([]*MixerMember, 0, len(m.members))
	for _, mem := range m.members {
		snap = append(snap, mem)
	}
	m.mu.Unlock()

	if len(snap) == 0 {
		return
	}

	frames := make([][]int16, len(snap))
	var total [FrameSamples]int32
	active := false

	for i, mem := range snap {
		mem.mu.Lock()
		muted := mem.Muted
		mem.mu.Unlock()
		if muted {
			continue
		}
		f := mem.popFrame()
		if len(f) == 0 {
			continue
		}
		active = true
		frames[i] = f
		limit := len(f)
		if limit > FrameSamples {
			limit = FrameSamples
		}
		for s := 0; s < limit; s++ {
			total[s] += int32(f[s])
		}
	}

	if !active {
		return
	}

	for i, mem := range snap {
		if mem.Send == nil {
			continue
		}
		out := make([]int16, FrameSamples)
		own := frames[i]
		hasOther := false
		for s := 0; s < FrameSamples; s++ {
			val := total[s]
			if s < len(own) {
				val -= int32(own[s])
			}
			if val != 0 {
				hasOther = true
			}
			if val > 32767 {
				val = 32767
			} else if val < -32768 {
				val = -32768
			}
			out[s] = int16(val)
		}
		if hasOther {
			_ = mem.Send(out)
		}
	}
}

// Close stops the mixer loop and releases participants.
func (m *Mixer) Close() {
	m.closeOnce.Do(func() {
		close(m.closed)
		m.wg.Wait()
	})
}
