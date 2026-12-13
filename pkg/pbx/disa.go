package pbx

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/devopshaven/gobelisk/pkg/media"
)

// handleDISAInvite implements Direct Inward System Access (GOBELISK-17):
// answers the caller, collects a PIN if configured, collects a destination
// number (terminated with '#'), and bridges the caller to that target.
func (s *Server) handleDISAInvite(m sipMsg) {
	req := m.msg
	callID := getHeader(req, "Call-ID")

	cfg := s.config()
	if cfg == nil || !cfg.Features.DISA.Enabled {
		m.respond(buildResponse(req, 403, "Forbidden", nil, ""))
		return
	}
	disa := cfg.Features.DISA

	call, um, err := s.startUASCall(m, "disa", true)
	if err != nil {
		m.respond(buildResponse(req, 500, "Internal Server Error", nil, ""))
		return
	}

	s.uasWG.Add(1)
	defer s.uasWG.Done()

	if um.sess != nil {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		_ = um.sess.PlayPCM(ctx, media.BeepPCM(), false)
		cancel()
	}

	if disa.PIN != "" {
		entered, ok := s.readDigits(call, 16, 15*time.Second)
		if !ok || entered != disa.PIN {
			um.closeAll()
			s.hangupUAS(req, call)
			s.removeCall(callID)
			return
		}
		if um.sess != nil {
			ctx, cancel := context.WithTimeout(context.Background(), time.Second)
			_ = um.sess.PlayPCM(ctx, media.BeepPCM(), false)
			cancel()
		}
	}

	maxDigits := disa.MaxDigits
	if maxDigits <= 0 {
		maxDigits = 20
	}
	dest, ok := s.readDigits(call, maxDigits, 20*time.Second)
	if !ok || dest == "" || call.canceled() {
		um.closeAll()
		s.hangupUAS(req, call)
		s.removeCall(callID)
		return
	}

	if disa.CallerID != "" {
		// Override From user presented on the bridged leg.
		mCopy := m
		reqCopy := *req
		reqCopy.Headers = make(map[string]string, len(req.Headers))
		for k, v := range req.Headers {
			reqCopy.Headers[k] = v
		}
		reqCopy.Headers["From"] = setFromUser(getHeader(req, "From"), disa.CallerID)
		mCopy.msg = &reqCopy
		call.From = reqCopy.Headers["From"]
		if s.bridgeUASCall(mCopy, call, um, dest) {
			return
		}
	} else if s.bridgeUASCall(m, call, um, dest) {
		return
	}

	um.closeAll()
	s.hangupUAS(req, call)
	s.removeCall(callID)
}

// handleCallbackInvite implements callback (GOBELISK-17): accepts the caller's
// trigger call, hangs up, waits briefly, and originates a return call to the
// caller's registered extension/address.
func (s *Server) handleCallbackInvite(m sipMsg, destOverride string) {
	req := m.msg
	callerExt := userFromURI(getHeader(req, "From"))
	if callerExt == "" || s.getReg(callerExt) == nil {
		m.respond(buildResponse(req, 403, "Forbidden", nil, ""))
		return
	}

	cfg := s.config()
	if cfg == nil || !cfg.Features.DISA.Enabled {
		m.respond(buildResponse(req, 403, "Forbidden", nil, ""))
		return
	}

	dest := strings.TrimSpace(destOverride)
	if dest == "" {
		dest = cfg.Features.DISA.CallbackDestination
	}
	if dest == "" {
		dest = "disa"
	}
	delay := time.Duration(cfg.Features.DISA.CallbackDelaySeconds) * time.Second
	if delay <= 0 {
		delay = 200 * time.Millisecond
	}

	// Answer briefly and hang up, then call back asynchronously.
	s.answerFeature(m)

	s.uasWG.Add(1)
	go func() {
		defer s.uasWG.Done()
		timer := time.NewTimer(delay)
		defer timer.Stop()
		select {
		case <-s.doneCh:
			return
		case <-timer.C:
		}
		reg := s.getReg(callerExt)
		if reg == nil || reg.Addr == nil {
			return
		}
		uri := fmt.Sprintf("sip:%s@%s", callerExt, reg.Addr.String())
		cbCallID := fmt.Sprintf("cb-%d", time.Now().UnixNano())
		cbMsg := fmt.Sprintf("INVITE %s SIP/2.0\r\n"+
			"Via: SIP/2.0/UDP %s:%d;branch=%s\r\n"+
			"From: <sip:%s@%s:%d>;tag=cb-%d\r\n"+
			"To: <sip:%s@%s>\r\n"+
			"Call-ID: %s\r\n"+
			"CSeq: 1 INVITE\r\n"+
			"Contact: %s\r\n"+
			"Max-Forwards: 70\r\n"+
			"Content-Length: 0\r\n\r\n",
			uri, s.host, s.port, newBranch(),
			dest, s.host, s.port, time.Now().UnixNano(),
			callerExt, reg.Addr.String(),
			cbCallID, s.serverContact())
		s.sendRaw(reg.Addr, cbMsg)
	}()
}
