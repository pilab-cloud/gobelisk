package pbx

import (
	"net"

	"github.com/devopshaven/gobelisk/pkg/media"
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
	c.mediaRelay = nil
	c.mu.Unlock()
	if r != nil {
		_ = r.Close()
	}
}

// mediaRelayEnabled reports whether SDP rewriting is configured.
func (s *Server) mediaRelayEnabled() bool {
	return s.cfg != nil && s.cfg.Media.Relay
}

// mediaAdvertiseIP is the address peers are told to send RTP to.
func (s *Server) mediaAdvertiseIP() string {
	if s.cfg != nil && s.cfg.Media.PublicIP != "" {
		return s.cfg.Media.PublicIP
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
	if s.cfg != nil {
		bind = s.cfg.Media.BindIP
	}
	relay, err := media.New(bind)
	if err != nil {
		s.log.Warn().Err(err).Str("callID", call.CallID).Msg("cannot allocate media relay")
		return callerSDP
	}
	relay.Start()
	call.setMediaRelay(relay, s.mediaAdvertiseIP())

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
