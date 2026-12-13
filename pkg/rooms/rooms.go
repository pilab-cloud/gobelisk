// Package rooms tracks audio conference rooms, participant roles/mute states,
// and room locks (GOBELISK-37 .. GOBELISK-41).
package rooms

import (
	"sync"
	"time"
)

// ParticipantState holds per-member conference state.
type ParticipantState struct {
	ID       string    `json:"id"`
	Ext      string    `json:"ext"`
	Admin    bool      `json:"admin"`
	Muted    bool      `json:"muted"`
	JoinedAt time.Time `json:"joined_at"`
}

// Room represents a conference room.
type Room struct {
	Name         string
	Participants map[string]bool
	Members      map[string]*ParticipantState
	Locked       bool
}

// Manager tracks conference rooms safely across concurrent goroutines.
type Manager struct {
	m     sync.Mutex
	rooms map[string]*Room
}

// NewManager creates an empty room manager.
func NewManager() *Manager {
	return &Manager{rooms: make(map[string]*Room)}
}

func (m *Manager) ensureLocked(name string) *Room {
	r := m.rooms[name]
	if r == nil {
		r = &Room{
			Name:         name,
			Participants: make(map[string]bool),
			Members:      make(map[string]*ParticipantState),
		}
		m.rooms[name] = r
	}
	return r
}

// Join adds a participant using an identifier (backward-compatible helper).
func (m *Manager) Join(name, participant string) {
	m.JoinParticipant(name, participant, participant, false, false)
}

// JoinParticipant records a participant with role and initial mute state.
func (m *Manager) JoinParticipant(name, id, ext string, admin, muted bool) {
	m.m.Lock()
	defer m.m.Unlock()
	r := m.ensureLocked(name)
	r.Participants[id] = true
	r.Members[id] = &ParticipantState{
		ID:       id,
		Ext:      ext,
		Admin:    admin,
		Muted:    muted,
		JoinedAt: time.Now().UTC(),
	}
}

// Leave removes a participant from a room.
func (m *Manager) Leave(name, participant string) {
	m.m.Lock()
	defer m.m.Unlock()
	if r := m.rooms[name]; r != nil {
		delete(r.Participants, participant)
		delete(r.Members, participant)
	}
}

// SetMuted sets the mute state of a participant in a room.
func (m *Manager) SetMuted(name, id string, muted bool) bool {
	m.m.Lock()
	defer m.m.Unlock()
	r := m.rooms[name]
	if r == nil {
		return false
	}
	ps, ok := r.Members[id]
	if !ok {
		return false
	}
	ps.Muted = muted
	return true
}

// IsMuted reports whether participant id is muted in room name.
func (m *Manager) IsMuted(name, id string) bool {
	m.m.Lock()
	defer m.m.Unlock()
	if r := m.rooms[name]; r != nil {
		if ps := r.Members[id]; ps != nil {
			return ps.Muted
		}
	}
	return false
}

// MuteAll toggles mute for participants (optionally sparing admins) and
// returns affected member IDs.
func (m *Manager) MuteAll(name string, muted, excludeAdmins bool) []string {
	m.m.Lock()
	defer m.m.Unlock()
	r := m.rooms[name]
	if r == nil {
		return nil
	}
	var ids []string
	for id, ps := range r.Members {
		if excludeAdmins && ps.Admin {
			continue
		}
		ps.Muted = muted
		ids = append(ids, id)
	}
	return ids
}

// SetLocked locks or unlocks a room against new joins.
func (m *Manager) SetLocked(name string, locked bool) {
	m.m.Lock()
	defer m.m.Unlock()
	r := m.ensureLocked(name)
	r.Locked = locked
}

// IsLocked reports whether room name is locked.
func (m *Manager) IsLocked(name string) bool {
	m.m.Lock()
	defer m.m.Unlock()
	if r := m.rooms[name]; r != nil {
		return r.Locked
	}
	return false
}

// Kick removes participant id from room name and reports whether present.
func (m *Manager) Kick(name, id string) bool {
	m.m.Lock()
	defer m.m.Unlock()
	r := m.rooms[name]
	if r == nil {
		return false
	}
	_, exists := r.Participants[id]
	delete(r.Participants, id)
	delete(r.Members, id)
	return exists
}

// List returns room names.
func (m *Manager) List() []string {
	m.m.Lock()
	defer m.m.Unlock()
	out := make([]string, 0, len(m.rooms))
	for name := range m.rooms {
		out = append(out, name)
	}
	return out
}

// Remove deletes a room completely.
func (m *Manager) Remove(name string) {
	m.m.Lock()
	defer m.m.Unlock()
	delete(m.rooms, name)
}

// Participants returns participant IDs in room name.
func (m *Manager) Participants(name string) []string {
	m.m.Lock()
	defer m.m.Unlock()
	r := m.rooms[name]
	if r == nil {
		return nil
	}
	out := make([]string, 0, len(r.Participants))
	for p := range r.Participants {
		out = append(out, p)
	}
	return out
}

// MemberStates returns snapshots of every participant's moderation state.
func (m *Manager) MemberStates(name string) []*ParticipantState {
	m.m.Lock()
	defer m.m.Unlock()
	r := m.rooms[name]
	if r == nil {
		return nil
	}
	out := make([]*ParticipantState, 0, len(r.Members))
	for _, ps := range r.Members {
		cp := *ps
		out = append(out, &cp)
	}
	return out
}
