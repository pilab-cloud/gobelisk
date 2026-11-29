package pbx

import (
	"net"
	"strings"

	"github.com/devopshaven/gobelisk/pkg/media"
	"github.com/devopshaven/gobelisk/pkg/meeting"
	"github.com/devopshaven/gobelisk/pkg/recording"
)

// This file wires the RTP relay into call setup (GOBELISK-52). A relay is
// allocated per direct call when media.relay is on; the SDP each leg sees is
// rewritten so both sides send RTP to the server, which forwards it on.

// setMediaRelay records the relay and the address advertised in SDP.
func (c *Call) setMediaRelay(r *media.Relay, host string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.mediaRelay = r
	c.mediaHost = host
	c.mediaPortA = r.PortA()
	c.mediaPortB = r.PortB()
}

// setMediaOffer remembers the caller's SDP so the codec used in each
// direction can be derived when the answer arrives.
func (c *Call) setMediaOffer(offer string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.mediaOffer = offer
}

// mediaOfferSnapshot returns the caller's SDP.
func (c *Call) mediaOfferSnapshot() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.mediaOffer
}

// mediaRelayPtr returns the call's relay, for codec configuration.
func (c *Call) mediaRelayPtr() *media.Relay {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.mediaRelay
}

// mediaInfo returns the relay address and ports. ok is false when the call
// has no relay.
func (c *Call) mediaInfo() (host string, portA, portB int, ok bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.mediaRelay == nil {
		return "", 0, 0, false
	}
	return c.mediaHost, c.mediaPortA, c.mediaPortB, true
}

// seedMediaPeer records an SDP-derived peer for one leg. Latching corrects it
// when the real RTP source differs.
func (c *Call) seedMediaPeer(leg string, addr *net.UDPAddr) {
	if addr == nil {
		return
	}
	c.mu.Lock()
	r := c.mediaRelay
	c.mu.Unlock()
	if r == nil {
		return
	}
	if leg == "caller" {
		r.SetPeers(addr, nil)
	} else {
		r.SetPeers(nil, addr)
	}
}

// closeMediaRelay stops forwarding for the call, if a relay was allocated.
func (c *Call) closeMediaRelay() {
	c.mu.Lock()
	r := c.mediaRelay
	rec := c.recorder
	c.mediaRelay = nil
	c.recorder = nil
	c.mu.Unlock()
	if r != nil {
		_ = r.Close()
	}
	if rec != nil {
		_ = rec.Close()
	}
}

// startRecording attaches a recorder to the relay when recording is enabled
// (GOBELISK-48).
func (s *Server) startRecording(call *Call, relay *media.Relay) {
	cfg := s.config()
	if cfg == nil || !cfg.Recording.Enabled {
		return
	}
	rec, err := recording.New(cfg.Recording.Dir, call.CallID)
	if err != nil {
		s.log.Warn().Err(err).Str("callID", call.CallID).Msg("cannot start call recording")
		return
	}
	relay.SetTap(rec)
	c := call
	c.mu.Lock()
	c.recorder = rec
	c.mu.Unlock()
	a, b := rec.Paths()
	s.log.Info().Str("callID", call.CallID).Str("a", a).Str("b", b).Msg("call recording started")
}

// mediaRelayEnabled reports whether SDP rewriting is configured.
func (s *Server) mediaRelayEnabled() bool {
	cfg := s.config()
	return cfg != nil && cfg.Media.Relay
}

// mediaAdvertiseIP is the address peers are told to send RTP to.
func (s *Server) mediaAdvertiseIP() string {
	if cfg := s.config(); cfg != nil && cfg.Media.PublicIP != "" {
		return cfg.Media.PublicIP
	}
	return localIP()
}

// startMediaRelay allocates the call's relay and returns the caller's SDP
// rewritten for the callee-facing port. SDP without an audio stream, or a
// body that is not SDP, passes through unchanged.
func (s *Server) startMediaRelay(call *Call, callerSDP string) string {
	if !s.mediaRelayEnabled() || callerSDP == "" {
		return callerSDP
	}
	if host, _, portB, ok := call.mediaInfo(); ok {
		// A forwarding hop reuses the relay: the caller already points at it.
		out, err := media.RewriteAudioAddr(callerSDP, host, portB)
		if err != nil {
			return callerSDP
		}
		return out
	}

	bind := ""
	if cfg := s.config(); cfg != nil {
		bind = cfg.Media.BindIP
	}
	relay, err := media.New(bind)
	if err != nil {
		s.log.Warn().Err(err).Str("callID", call.CallID).Msg("cannot allocate media relay")
		return callerSDP
	}
	relay.Start()
	call.setMediaRelay(relay, s.mediaAdvertiseIP())
	call.setMediaOffer(callerSDP)
	s.startRecording(call, relay)

	if peer, ok := media.AudioEndpoint(callerSDP); ok {
		call.seedMediaPeer("caller", peer)
	}

	out, err := media.RewriteAudioAddr(callerSDP, s.mediaAdvertiseIP(), relay.PortB())
	if err != nil {
		s.log.Warn().Err(err).Str("callID", call.CallID).Msg("cannot rewrite caller SDP")
		return callerSDP
	}
	s.log.Info().
		Str("callID", call.CallID).
		Int("callerPort", relay.PortA()).
		Int("calleePort", relay.PortB()).
		Msg("media relay allocated")
	return out
}

// meetingBridgePeer returns the configured meeting bridge SIP peer, or nil
// when meeting calls should route through the dialplan instead (GOBELISK-53).
func (s *Server) meetingBridgePeer() *meeting.BridgePeer {
	cfg := s.config()
	if cfg == nil || strings.TrimSpace(cfg.MeetingBridgePeer) == "" {
		return nil
	}
	peer, err := meeting.ParseBridgePeer(cfg.MeetingBridgePeer)
	if err != nil {
		s.log.Warn().Err(err).Str("peer", cfg.MeetingBridgePeer).Msg("invalid meeting bridge peer")
		return nil
	}
	return peer
}

// configureMediaCodecs derives the per-direction codec mapping from the
// caller's offer and the callee's answer (GOBELISK-53). A phone that keeps
// sending its offered codec even though the answer selected another one is
// transcoded by the relay instead of producing silence at the far end.
func (s *Server) configureMediaCodecs(call *Call, answer string) {
	if call == nil || answer == "" {
		return
	}
	relay := call.mediaRelayPtr()
	if relay == nil {
		return
	}
	aIn, okA := media.PreferredAudio(call.mediaOfferSnapshot())
	bFormat, okB := media.PreferredAudio(answer)
	if !okA || !okB {
		return
	}
	// The answer's format is what the callee sends and what the caller
	// expects to receive; the caller's offer is what it is likely to send.
	relay.SetCodecs(aIn, bFormat, bFormat, bFormat)
	s.log.Info().
		Str("callID", call.CallID).
		Str("callerCodec", string(aIn.Codec)).
		Str("answerCodec", string(bFormat.Codec)).
		Msg("media codecs configured")
}

// rewriteMediaForLeg rewrites an SDP body so the given leg's peer sends media
// to the relay port that leg owns.
func (s *Server) rewriteMediaForLeg(call *Call, leg, body string) string {
	if call == nil || body == "" {
		return body
	}
	host, portA, portB, ok := call.mediaInfo()
	if !ok {
		return body
	}
	port := portA
	if leg == "callee" {
		port = portB
	}
	out, err := media.RewriteAudioAddr(body, host, port)
	if err != nil {
		s.log.Warn().Err(err).Str("callID", call.CallID).Msg("cannot rewrite SDP for relay")
		return body
	}
	return out
}
