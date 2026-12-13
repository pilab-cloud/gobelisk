package pbx

import (
	"context"
	"strings"
	"time"

	"github.com/devopshaven/gobelisk/pkg/media"
)

// handleAnnouncementInvite plays an audio announcement (WAV, TTS, or fallback
// prompt tone) to the caller (GOBELISK-57). Supports early-media playback
// before routing to `next`, or full UAS playback followed by BYE (or bridging
// to `next` when configured).
func (s *Server) handleAnnouncementInvite(m sipMsg, name string) {
	req := m.msg
	callID := getHeader(req, "Call-ID")

	cfg := s.config()
	ann := cfg.Announcement(name)
	if ann == nil {
		m.respond(buildResponse(req, 404, "Not Found", nil, ""))
		return
	}

	samples := s.loadPromptPCM(ann.AudioFile, ann.Text, ann.Voice)

	// Early-media mode: send 183 Session Progress, play announcement, then
	// continue normal routing to ann.Next.
	if ann.EarlyMedia && ann.Next != "" && strings.TrimSpace(req.Body) != "" {
		bindIP := ""
		if cfg != nil {
			bindIP = cfg.Media.BindIP
		}
		advIP := s.mediaAdvertiseIP()
		if bindIP == "" && advIP == "127.0.0.1" {
			bindIP = "127.0.0.1"
		}
		_, chosen, dtmfPT := media.BuildAudioAnswerSDP(advIP, 0, req.Body, "sendonly")
		if sess, err := media.NewSession(bindIP, chosen, dtmfPT); err == nil {
			sdp, _, _ := media.BuildAudioAnswerSDP(advIP, sess.Port(), req.Body, "sendonly")
			if ep, ok := media.AudioEndpoint(req.Body); ok {
				sess.SetPeer(ep)
			}
			sess.Start()
			m.respond(buildResponse(req, 183, "Session Progress", map[string]string{
				"To":      withTag(getHeader(req, "To"), "ann"),
				"Contact": s.serverContact(),
			}, sdp))
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			_ = sess.PlayPCM(ctx, samples, false)
			cancel()
			_ = sess.Close()
		}
		s.continueInviteTo(m, ann.Next)
		return
	}

	call, um, err := s.startUASCall(m, "announcement:"+name, ann.Next != "")
	if err != nil {
		s.log.Warn().Err(err).Str("announcement", name).Msg("cannot start announcement media")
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

	if um.sess != nil {
		_ = um.sess.PlayPCM(ctx, samples, false)
	}

	if call.canceled() {
		um.closeAll()
		s.removeCall(callID)
		return
	}

	if ann.Next != "" && s.bridgeUASCall(m, call, um, ann.Next) {
		return
	}

	um.closeAll()
	s.hangupUAS(req, call)
	s.removeCall(callID)
}

func (s *Server) continueInviteTo(m sipMsg, target string) {
	req := m.msg
	reqCopy := *req
	reqCopy.Target = "sip:" + target + "@" + s.host
	reqCopy.URI = reqCopy.Target
	m.msg = &reqCopy
	s.handleInvite(m)
}
