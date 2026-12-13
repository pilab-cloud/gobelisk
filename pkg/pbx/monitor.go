package pbx

import (
	"strings"
	"time"

	"github.com/devopshaven/gobelisk/pkg/media"
)

type relayTapFunc func(leg string, samples []int16)

func (f relayTapFunc) Write(leg string, samples []int16) { f(leg, samples) }

func (s *Server) findActiveCallForExt(ext string) (*Call, string) {
	s.callMu.Lock()
	defer s.callMu.Unlock()
	for _, c := range s.calls {
		if c.Virtual || c.mediaRelay == nil {
			continue
		}
		if c.CalleeExt == ext {
			return c, "b"
		}
		if c.CallerExt == ext {
			return c, "a"
		}
	}
	return nil, ""
}

// handleMonitorInvite attaches a supervisor to an active bridged call in
// listen-only ("monitor"), coach-to-agent ("whisper"), or full three-way
// ("barge") mode using Relay extra taps + InjectPCM (GOBELISK-51).
func (s *Server) handleMonitorInvite(m sipMsg, mode, targetExt string) {
	req := m.msg
	callID := getHeader(req, "Call-ID")
	mode = strings.ToLower(strings.TrimSpace(mode))
	targetExt = strings.TrimSpace(targetExt)
	if mode == "" {
		mode = "monitor"
	}
	if targetExt == "" {
		m.respond(buildResponse(req, 404, "Not Found", nil, ""))
		return
	}

	targetCall, agentLeg := s.findActiveCallForExt(targetExt)
	if targetCall == nil || targetCall.mediaRelay == nil {
		m.respond(buildResponse(req, 404, "No Active Call", nil, ""))
		return
	}

	call, um, err := s.startUASCall(m, mode+":"+targetExt, false)
	if err != nil {
		s.log.Warn().Err(err).Str("mode", mode).Str("target", targetExt).Msg("cannot start monitor UAS")
		m.respond(buildResponse(req, 500, "Internal Server Error", nil, ""))
		return
	}
	s.uasWG.Add(1)
	defer s.uasWG.Done()

	// Mix both relayed call legs ("a" and "b") onto a single 20 ms tick toward
	// the supervisor so RTP pacing stays strictly 8 kHz even when both sides talk.
	monMix := media.NewMixer()
	monMix.Join("a", nil)
	monMix.Join("b", nil)
	if um.sess != nil {
		monMix.Join("sup", um.sess.SendPCMFrame)
		monMix.SetMuted("sup", true)
	}

	relay := targetCall.mediaRelay
	tapID := "mon-" + callID
	relay.SetExtraTap(tapID, relayTapFunc(func(leg string, samples []int16) {
		monMix.Push(leg, samples)
	}))

	if um.sess != nil && (mode == "whisper" || mode == "barge") {
		um.sess.SetAudioHandler(func(pcm []int16) {
			if mode == "whisper" {
				_ = relay.InjectPCM(agentLeg, pcm)
				return
			}
			_ = relay.InjectPCM("a", pcm)
			_ = relay.InjectPCM("b", pcm)
		})
	}

	s.log.Info().Str("mode", mode).Str("target", targetExt).Str("callID", callID).Msg("call monitor started")

	ticker := time.NewTicker(100 * time.Millisecond)
	defer ticker.Stop()

loop:
	for {
		select {
		case <-call.cancelCh:
			break loop
		case <-targetCall.cancelCh:
			break loop
		case <-s.doneCh:
			break loop
		case <-ticker.C:
			if s.getCall(targetCall.CallID) == nil {
				break loop
			}
		}
	}

	relay.RemoveExtraTap(tapID)
	monMix.Close()
	um.closeAll()
	if !call.canceled() {
		s.hangupUAS(req, call)
	}
	s.removeCall(callID)
}
