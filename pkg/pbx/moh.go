package pbx

import (
	"context"
	"net"
	"strings"

	"github.com/devopshaven/gobelisk/pkg/media"
)

// mohEnabled reports whether Music on Hold is enabled in config (GOBELISK-56).
func (s *Server) mohEnabled() bool {
	cfg := s.config()
	return cfg != nil && cfg.Features.MOH.Enabled
}

// mohPCM returns the configured MOH WAV audio, or the built-in hold music
// loop if no file is configured.
func (s *Server) mohPCM() []int16 {
	cfg := s.config()
	if cfg != nil && cfg.Features.MOH.AudioFile != "" {
		if pcm, err := media.LoadWAV8kPCM(cfg.Features.MOH.AudioFile); err == nil && len(pcm) > 0 {
			return pcm
		} else if err != nil {
			s.log.Warn().Err(err).Str("file", cfg.Features.MOH.AudioFile).Msg("failed to load MOH audio file")
		}
	}
	return media.HoldMusicLoopPCM()
}

// syncHoldMOH starts or stops Music on Hold on a relayed call when a hold or
// resume offer completes (GOBELISK-56).
func (s *Server) syncHoldMOH(call *Call) {
	if call == nil || !s.mohEnabled() {
		return
	}
	relay := call.mediaRelayPtr()
	if relay == nil {
		return
	}
	switch call.HoldState() {
	case "held-by-caller":
		relay.StartMOH("b", s.mohPCM())
	case "held-by-callee":
		relay.StartMOH("a", s.mohPCM())
	default:
		relay.StopMOH()
	}
}

// startQueueMOH begins early-media (183 Session Progress) hold music toward a
// caller waiting in an ACD queue when MOH is enabled and the INVITE carries an
// SDP offer. Returns a stop function the caller must invoke once an agent
// answers or the queue exits.
func (s *Server) startQueueMOH(m sipMsg, call *Call) func() {
	req := m.msg
	if !s.mohEnabled() || strings.TrimSpace(req.Body) == "" {
		return func() {}
	}
	bindIP := ""
	if cfg := s.config(); cfg != nil {
		bindIP = cfg.Media.BindIP
	}
	advIP := s.mediaAdvertiseIP()
	if bindIP == "" && advIP == "127.0.0.1" {
		bindIP = "127.0.0.1"
	}

	sdp, chosen, dtmfPT := media.BuildAudioAnswerSDP(advIP, 0, req.Body, "sendonly")
	sess, err := media.NewSession(bindIP, chosen, dtmfPT)
	if err != nil {
		s.log.Warn().Err(err).Str("callID", call.CallID).Msg("cannot allocate queue MOH session")
		return func() {}
	}
	sdp, _, _ = media.BuildAudioAnswerSDP(advIP, sess.Port(), req.Body, "sendonly")
	if ep, ok := media.AudioEndpoint(req.Body); ok {
		sess.SetPeer(ep)
	}
	sess.Start()

	tag := call.uasTag
	if tag == "" {
		tag = "qmoh"
	}
	m.respond(buildResponse(req, 183, "Session Progress", map[string]string{
		"To":      withTag(getHeader(req, "To"), tag),
		"Contact": s.serverContact(),
	}, sdp))

	ctx, cancel := context.WithCancel(context.Background())
	samples := s.mohPCM()
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = sess.PlayPCM(ctx, samples, true)
	}()

	return func() {
		cancel()
		_ = sess.Close()
		<-done
	}
}

var _ = (*net.UDPAddr)(nil)
