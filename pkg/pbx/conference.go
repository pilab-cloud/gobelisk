package pbx

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/devopshaven/gobelisk/pkg/media"
	"github.com/devopshaven/gobelisk/pkg/recording"
)

type confMember struct {
	callID string
	call   *Call
	um     *uasMedia
	admin  bool
	kickCh chan struct{}
}

type conferenceBridge struct {
	name    string
	mixer   *media.Mixer
	mu      sync.Mutex
	members map[string]*confMember
	rec     *recording.Writer
}

func (s *Server) getOrCreateConference(roomName string, recordDir string, doRecord bool) *conferenceBridge {
	s.confMu.Lock()
	defer s.confMu.Unlock()
	if s.confs == nil {
		s.confs = make(map[string]*conferenceBridge)
	}
	if b := s.confs[roomName]; b != nil {
		return b
	}
	b := &conferenceBridge{
		name:    roomName,
		mixer:   media.NewMixer(),
		members: make(map[string]*confMember),
	}
	if doRecord {
		if recordDir == "" {
			recordDir = "recordings/conferences"
		}
		path := filepath.Join(recordDir, fmt.Sprintf("conf-%s-%d.wav", sanitizeFilename(roomName), time.Now().UnixNano()))
		if w, err := recording.Create(path); err == nil {
			b.rec = w
			b.mixer.Join("__recorder", w.Write)
			b.mixer.SetMuted("__recorder", true)
		} else {
			s.log.Warn().Err(err).Str("room", roomName).Str("path", path).Msg("failed to start conference recording")
		}
	}
	s.confs[roomName] = b
	return b
}

func (s *Server) removeFromConference(roomName, callID string) {
	s.rooms.Leave(roomName, callID)

	s.confMu.Lock()
	b := s.confs[roomName]
	var empty bool
	if b != nil {
		b.mu.Lock()
		delete(b.members, callID)
		b.mixer.Leave(callID)
		empty = len(b.members) == 0
		b.mu.Unlock()
		if empty {
			delete(s.confs, roomName)
		}
	}
	s.confMu.Unlock()

	if b != nil && empty {
		b.close()
	}
}

func (b *conferenceBridge) close() {
	b.mixer.Close()
	b.mu.Lock()
	if b.rec != nil {
		_ = b.rec.Close()
		b.rec = nil
	}
	b.mu.Unlock()
}

func (s *Server) closeAllConferences() {
	s.confMu.Lock()
	all := make([]*conferenceBridge, 0, len(s.confs))
	for name, b := range s.confs {
		all = append(all, b)
		delete(s.confs, name)
	}
	s.confMu.Unlock()
	for _, b := range all {
		b.mu.Lock()
		for _, mem := range b.members {
			select {
			case <-mem.kickCh:
			default:
				close(mem.kickCh)
			}
		}
		b.mu.Unlock()
		b.close()
	}
}

// ConferenceMute mutes or unmutes a live conference participant by call ID or extension.
func (s *Server) ConferenceMute(roomName, participant string, muted bool) bool {
	s.confMu.Lock()
	b := s.confs[roomName]
	s.confMu.Unlock()
	if b == nil {
		return false
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	matched := false
	for id, mem := range b.members {
		if id == participant || mem.call.CallerExt == participant {
			b.mixer.SetMuted(id, muted)
			s.rooms.SetMuted(roomName, id, muted)
			matched = true
		}
	}
	return matched
}

// ConferenceKick disconnects a participant from a live conference.
func (s *Server) ConferenceKick(roomName, participant string) bool {
	s.confMu.Lock()
	b := s.confs[roomName]
	s.confMu.Unlock()
	if b == nil {
		return false
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	matched := false
	for id, mem := range b.members {
		if id == participant || mem.call.CallerExt == participant {
			select {
			case <-mem.kickCh:
			default:
				close(mem.kickCh)
			}
			s.rooms.Kick(roomName, id)
			matched = true
		}
	}
	return matched
}

// ConferenceLock locks or unlocks a conference room against new participants.
func (s *Server) ConferenceLock(roomName string, locked bool) {
	s.rooms.SetLocked(roomName, locked)
}

// handleConferenceInvite answers an incoming conference INVITE, validates room
// lock / max participants / PIN (and AdminPIN), joins the caller into an 8 kHz
// mix-minus audio bridge, optionally records the mix to WAV, and handles
// live DTMF moderation commands (*1 mute self, *2 mute/unmute all, *3 lock room)
// (GOBELISK-37 .. GOBELISK-41).
func (s *Server) handleConferenceInvite(m sipMsg, roomName string) {
	req := m.msg
	callID := getHeader(req, "Call-ID")
	roomName = strings.TrimSpace(roomName)
	if roomName == "" {
		roomName = "default"
	}

	cfg := s.config()
	confCfg := cfg.Conference(roomName)

	// Reject immediately if locked and no admin PIN exists for admin bypass.
	if s.rooms.IsLocked(roomName) && (confCfg == nil || confCfg.AdminPIN == "") {
		m.respond(buildResponse(req, 486, "Room Locked", nil, ""))
		return
	}
	if confCfg != nil && confCfg.MaxParticipants > 0 && len(s.rooms.Participants(roomName)) >= confCfg.MaxParticipants {
		m.respond(buildResponse(req, 486, "Conference Full", nil, ""))
		return
	}

	call, um, err := s.startUASCall(m, "conf:"+roomName, false)
	if err != nil {
		s.log.Warn().Err(err).Str("room", roomName).Msg("cannot start conference UAS")
		m.respond(buildResponse(req, 500, "Internal Server Error", nil, ""))
		return
	}
	s.uasWG.Add(1)
	defer s.uasWG.Done()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		select {
		case <-call.cancelCh:
			cancel()
		case <-s.doneCh:
			cancel()
		case <-ctx.Done():
		}
	}()

	isAdmin := false
	if confCfg != nil && (confCfg.PIN != "" || confCfg.AdminPIN != "") {
		if um.sess != nil {
			_ = um.sess.PlayPCM(ctx, s.loadPromptPCM("", "Please enter the conference PIN followed by pound.", ""), false)
		}
		digits, ok := s.readDigits(call, 16, 10*time.Second)
		if !ok {
			um.closeAll()
			if !call.canceled() {
				s.hangupUAS(req, call)
			}
			s.removeCall(callID)
			return
		}
		switch {
		case confCfg.AdminPIN != "" && digits == confCfg.AdminPIN:
			isAdmin = true
		case confCfg.PIN != "" && digits == confCfg.PIN:
		default:
			um.closeAll()
			if !call.canceled() {
				s.hangupUAS(req, call)
			}
			s.removeCall(callID)
			return
		}
	}

	if s.rooms.IsLocked(roomName) && !isAdmin {
		um.closeAll()
		if !call.canceled() {
			s.hangupUAS(req, call)
		}
		s.removeCall(callID)
		return
	}

	var doRecord bool
	var recDir string
	mutedOnJoin := false
	if confCfg != nil {
		doRecord = confCfg.Record
		recDir = confCfg.RecordDir
		mutedOnJoin = confCfg.MutedOnJoin && !isAdmin
	}

	bridge := s.getOrCreateConference(roomName, recDir, doRecord)
	mem := &confMember{
		callID: callID,
		call:   call,
		um:     um,
		admin:  isAdmin,
		kickCh: make(chan struct{}),
	}
	bridge.mu.Lock()
	bridge.members[callID] = mem
	if um.sess != nil {
		bridge.mixer.Join(callID, um.sess.SendPCMFrame)
		bridge.mixer.SetMuted(callID, mutedOnJoin)
		um.sess.SetAudioHandler(func(pcm []int16) {
			bridge.mixer.Push(callID, pcm)
		})
	}
	bridge.mu.Unlock()
	s.rooms.JoinParticipant(roomName, callID, call.CallerExt, isAdmin, mutedOnJoin)
	s.log.Info().Str("room", roomName).Str("ext", call.CallerExt).Bool("admin", isAdmin).Msg("joined conference")

	if um.sess != nil {
		_ = um.sess.PlayPCM(ctx, media.TonePCM(880, 120*time.Millisecond, 0.2), false)
	}

	// Conference event + DTMF moderation loop (*1 self-mute, *2 admin mute-all, *3 admin lock).
	starPending := false
	allMuted := false
loop:
	for {
		select {
		case <-call.cancelCh:
			break loop
		case <-mem.kickCh:
			break loop
		case <-s.doneCh:
			break loop
		case d := <-call.dtmfCh:
			for _, ch := range d {
				if ch == '*' {
					starPending = true
					continue
				}
				if !starPending {
					continue
				}
				starPending = false
				switch ch {
				case '1':
					next := !s.rooms.IsMuted(roomName, callID)
					bridge.mixer.SetMuted(callID, next)
					s.rooms.SetMuted(roomName, callID, next)
				case '2':
					if isAdmin {
						allMuted = !allMuted
						for _, id := range s.rooms.MuteAll(roomName, allMuted, true) {
							bridge.mixer.SetMuted(id, allMuted)
						}
					}
				case '3':
					if isAdmin {
						s.rooms.SetLocked(roomName, !s.rooms.IsLocked(roomName))
					}
				}
			}
		}
	}

	s.removeFromConference(roomName, callID)
	um.closeAll()
	if !call.canceled() {
		s.hangupUAS(req, call)
	}
	s.removeCall(callID)
}
