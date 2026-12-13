package pbx

import (
	"context"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/devopshaven/gobelisk/pkg/media"
	"github.com/devopshaven/gobelisk/pkg/sip"
)

// uasMedia holds the server-side RTP session (and optional relay when bridging
// to another SIP endpoint later is supported).
type uasMedia struct {
	mu     sync.Mutex
	playWG sync.WaitGroup
	relay  *media.Relay
	sess   *media.Session
	format media.Format
	dtmfPT uint8
	sdp    string
}

func (u *uasMedia) closeSession() {
	if u == nil {
		return
	}
	u.mu.Lock()
	sess := u.sess
	u.sess = nil
	u.mu.Unlock()
	if sess != nil {
		_ = sess.Close()
	}
	u.playWG.Wait()
}

func (u *uasMedia) closeAll() {
	u.closeSession()
	if u != nil && u.relay != nil {
		_ = u.relay.Close()
		u.relay = nil
	}
}

// startUASCall answers an incoming INVITE as a terminating UAS with RTP audio
// + RFC 2833 DTMF support, optionally behind a media.Relay so the call can
// later be bridged seamlessly to an extension or meeting peer without
// renegotiating the caller's SDP.
func (s *Server) startUASCall(m sipMsg, calleeExt string, bridgeable bool) (*Call, *uasMedia, error) {
	req := m.msg
	callID := getHeader(req, "Call-ID")
	fromHdr := getHeader(req, "From")
	tag := fmt.Sprintf("uas%x", time.Now().UnixNano())

	bindIP := ""
	if cfg := s.config(); cfg != nil {
		bindIP = cfg.Media.BindIP
	}
	advIP := s.mediaAdvertiseIP()
	if bindIP == "" && advIP == "127.0.0.1" {
		bindIP = "127.0.0.1"
	}

	var um uasMedia
	var answerSDP string
	if strings.TrimSpace(req.Body) != "" {
		var chosen media.Format
		var dtmfPT uint8
		answerSDP, chosen, dtmfPT = media.BuildAudioAnswerSDP(advIP, 0, req.Body, "sendrecv")
		sess, err := media.NewSession(bindIP, chosen, dtmfPT)
		if err != nil {
			return nil, nil, err
		}
		um.sess = sess
		um.format = chosen
		um.dtmfPT = dtmfPT

		if bridgeable {
			relay, err := media.New(bindIP)
			if err != nil {
				_ = sess.Close()
				return nil, nil, err
			}
			relay.Start()
			if ep, ok := media.AudioEndpoint(req.Body); ok {
				relay.SetPeers(ep, nil)
			}
			sessIP := "127.0.0.1"
			if bindIP != "" && bindIP != "0.0.0.0" {
				sessIP = bindIP
			}
			sessAddr := &net.UDPAddr{IP: net.ParseIP(sessIP), Port: sess.Port()}
			relayAddr := &net.UDPAddr{IP: net.ParseIP(sessIP), Port: relay.PortB()}
			relay.SetPeers(nil, sessAddr)
			sess.SetPeer(relayAddr)
			relay.SetCodecs(chosen, chosen, chosen, chosen)
			um.relay = relay
			answerSDP, _, _ = media.BuildAudioAnswerSDP(advIP, relay.PortA(), req.Body, "sendrecv")
		} else {
			if ep, ok := media.AudioEndpoint(req.Body); ok {
				sess.SetPeer(ep)
			}
			answerSDP, _, _ = media.BuildAudioAnswerSDP(advIP, sess.Port(), req.Body, "sendrecv")
		}
		um.sdp = answerSDP
		sess.Start()
	}

	call := &Call{
		CallID:        callID,
		CallerAddr:    m.addr,
		CalleeExt:     calleeExt,
		CalleeAddr:    m.addr,
		CallerExt:     userFromURI(fromHdr),
		CallerTag:     tagOf(fromHdr),
		CalleeTag:     tag,
		uasTag:        tag,
		CallerContact: getHeader(req, "Contact"),
		From:          fromHdr,
		To:            userFromURI(req.Target),
		StartTime:     time.Now(),
		AnswerTime:    time.Now(),
		Answered:      true,
		Virtual:       true,
		cancelCh:      make(chan struct{}),
		dtmfCh:        make(chan string, 32),
		mediaRelay:    um.relay,
		mediaHost:     advIP,
		mediaOffer:    req.Body,
	}
	if um.relay != nil {
		call.mediaPortA = um.relay.PortA()
		call.mediaPortB = um.relay.PortB()
	}

	s.callMu.Lock()
	s.calls[callID] = call
	s.callMu.Unlock()

	// Forward RFC 2833 DTMF digits from media.Session into call.dtmfCh.
	if um.sess != nil {
		dtmfSrc := um.sess.DTMF()
		go func() {
			for {
				select {
				case <-call.cancelCh:
					return
				case d, ok := <-dtmfSrc:
					if !ok {
						return
					}
					call.pushDTMF(d)
				}
			}
		}()
	}

	extra := map[string]string{
		"To":      withTag(getHeader(req, "To"), tag),
		"Contact": s.serverContact(),
	}
	m.respond(buildResponse(req, 200, "OK", extra, answerSDP))
	return call, &um, nil
}

func (c *Call) pushDTMF(digit string) {
	if c == nil || digit == "" || c.dtmfCh == nil {
		return
	}
	select {
	case c.dtmfCh <- digit:
	default:
	}
}

// readDigits collects DTMF digits from SIP INFO and RFC 2833 until maxDigits
// is reached, '#' is pressed, timeout expires, or the call hangs up.
func (s *Server) readDigits(call *Call, maxDigits int, timeout time.Duration) (string, bool) {
	if timeout <= 0 {
		timeout = 10 * time.Second
	}
	timer := time.NewTimer(timeout)
	defer timer.Stop()

	var buf strings.Builder
	for {
		select {
		case <-call.cancelCh:
			return buf.String(), false
		case <-s.doneCh:
			return buf.String(), false
		case <-timer.C:
			return buf.String(), buf.Len() > 0
		case d := <-call.dtmfCh:
			for _, ch := range d {
				if ch == '#' {
					return buf.String(), true
				}
				buf.WriteRune(ch)
				if maxDigits > 0 && buf.Len() >= maxDigits {
					return buf.String(), true
				}
			}
			// Reset inter-digit timeout once caller starts entering digits.
			if !timer.Stop() {
				select {
				case <-timer.C:
				default:
				}
			}
			timer.Reset(timeout)
		}
	}
}

// hangupUAS sends a server-initiated BYE to the caller on a UAS dialog and
// cleans up call state.
func (s *Server) hangupUAS(req *sip.RawMessage, call *Call) {
	if call == nil || call.CallerAddr == nil {
		return
	}
	tag := call.uasTag
	if tag == "" {
		tag = call.CalleeTag
	}
	if bye := s.dialogBYE(req, tag, call.CallerAddr); bye != "" {
		s.sendRaw(call.CallerAddr, bye)
	}
}

// loadPromptPCM loads audio from audioFile, or synthesizes text via the
// pluggable speech engine, falling back to a pleasant prompt tone.
func (s *Server) loadPromptPCM(audioFile, text, voice string) []int16 {
	if audioFile != "" {
		if samples, err := media.LoadWAV8kPCM(audioFile); err == nil && len(samples) > 0 {
			return samples
		} else if err != nil {
			s.log.Warn().Err(err).Str("file", audioFile).Msg("failed to load prompt WAV")
		}
	}
	if text != "" && s.speech != nil {
		tmp := filepath.Join(os.TempDir(), fmt.Sprintf("gobelisk-tts-%d.wav", time.Now().UnixNano()))
		defer os.Remove(tmp)
		if err := s.speech.Synthesize(text, tmp, voice); err == nil {
			if samples, err := media.LoadWAV8kPCM(tmp); err == nil && len(samples) > 0 {
				return samples
			}
		}
	}
	return media.TonePCM(523.25, 160*time.Millisecond, 0.25)
}

// playPromptAsync plays samples on um.sess in the background while ctx lives.
func playPromptAsync(ctx context.Context, um *uasMedia, samples []int16, loop bool) {
	if um == nil || len(samples) == 0 {
		return
	}
	um.mu.Lock()
	sess := um.sess
	if sess == nil {
		um.mu.Unlock()
		return
	}
	um.playWG.Add(1)
	um.mu.Unlock()
	go func() {
		defer um.playWG.Done()
		_ = sess.PlayPCM(ctx, samples, loop)
	}()
}

// bridgeUASCall hands off an already-answered UAS call (from IVR or DISA) to a
// dialable target ("100", "meeting room1", outbound number, etc.) reusing the
// existing caller-facing media.Relay port so the caller needs no re-INVITE.
func (s *Server) bridgeUASCall(m sipMsg, call *Call, um *uasMedia, target string) bool {
	req := m.msg
	hops := 0
	res, ok := s.resolveCallee(&m, target, &hops)
	if !ok || res == nil {
		return false
	}

	// Release the internal IVR/DISA media session so the relay B-side targets
	// the newly dialed callee leg.
	um.closeSession()

	var (
		addr     *net.UDPAddr
		reqURI   string
		calleeID string
	)
	switch {
	case res.peer != nil:
		addr = res.peer.Addr()
		reqURI = res.peer.CallURI(res.dialNumber)
		calleeID = "meeting:" + res.dialNumber
	case res.trunk != nil:
		addr = res.trunk.addr()
		reqURI = res.trunk.callURI(res.dialNumber)
		calleeID = res.trunk.cfg.Name
	case res.reg != nil:
		addr = res.reg.Addr
		reqURI = fmt.Sprintf("sip:%s@%s", res.calleeExt, res.reg.Addr.String())
		calleeID = res.calleeExt
	default:
		return false
	}
	if addr == nil {
		return false
	}

	offerBody := req.Body
	if um.relay != nil && offerBody != "" {
		if rewritten, err := media.RewriteAudioAddr(offerBody, s.mediaAdvertiseIP(), um.relay.PortB()); err == nil {
			offerBody = rewritten
		}
	}

	call.mu.Lock()
	call.CalleeExt = calleeID
	call.CalleeAddr = addr
	call.To = target
	if res.trunk != nil {
		call.Trunk = res.trunk.cfg.Name
	}
	if res.peer != nil {
		call.Peer = res.peer.String()
	}
	call.mu.Unlock()

	extraHeaders := map[string]string{
		"Contact": s.serverContact(),
	}
	if res.trunk != nil && res.callerID != "" {
		extraHeaders["From"] = setFromUser(call.From, res.callerID)
		call.calleeFrom = extraHeaders["From"]
	}

	notify := make(chan *sip.RawMessage, 16)
	key := pendingKey(call.CallID, "caller", cseqNumber(req), "INVITE")
	branch := ""
	sendBridgeInvite := func(auth string) {
		branch = newBranch()
		hdrs := make(map[string]string, len(extraHeaders)+2)
		for k, v := range extraHeaders {
			hdrs[k] = v
		}
		hdrs["Via"] = fmt.Sprintf("SIP/2.0/UDP %s:%d;branch=%s", s.host, s.port, branch)
		if auth != "" {
			hdrs["Authorization"] = auth
		}
		invMsg := buildRequest("INVITE", reqURI, req, hdrs, offerBody)
		s.registerPending(branch, &pendingTx{
			key:             key,
			call:            call,
			leg:             "caller",
			method:          "INVITE",
			orig:            req,
			respond:         func(string) {}, // caller already received UAS 200 OK
			notify:          notify,
			absorbChallenge: res.trunk != nil,
		})
		s.sendRaw(addr, invMsg)
	}
	sendBridgeInvite("")

	timer := time.NewTimer(s.ringTimeout())
	defer timer.Stop()
	authAttempts := 0

	for {
		select {
		case <-call.cancelCh:
			s.cancelForwardedInvite(reqURI, addr, branch, req, call.calleeFrom)
			s.removePending(branch)
			return false
		case <-s.doneCh:
			s.removePending(branch)
			return false
		case <-timer.C:
			s.cancelForwardedInvite(reqURI, addr, branch, req, call.calleeFrom)
			s.removePending(branch)
			return false
		case resp := <-notify:
			if res.trunk != nil && (resp.StatusCode == 401 || resp.StatusCode == 407) {
				if authAttempts == 0 {
					challenge := getHeader(resp, "WWW-Authenticate")
					if challenge == "" {
						challenge = getHeader(resp, "Proxy-Authenticate")
					}
					auth, err := digestAuth(challenge, "INVITE", reqURI, res.trunk.user(), res.trunk.cfg.Password)
					if err == nil {
						authAttempts++
						s.removePending(branch)
						sendBridgeInvite(auth)
						continue
					}
				}
				s.removePending(branch)
				return false
			}
			if resp.StatusCode < 200 {
				continue
			}
			if resp.StatusCode >= 300 {
				s.removePending(branch)
				return false
			}

			// Callee answered 200 OK: wire media relay peer + codecs, send ACK,
			// and transition Call from Virtual UAS to live B2BUA dialog.
			if um.relay != nil && resp.Body != "" {
				if ep, ok := media.AudioEndpoint(resp.Body); ok {
					um.relay.SetPeers(nil, ep)
				}
				s.configureMediaCodecs(call, resp.Body)
			}
			call.setCalleeIdentity(getHeader(resp, "To"), getHeader(resp, "Contact"))
			call.mu.Lock()
			call.Virtual = false
			call.mu.Unlock()

			ackURI := call.remoteTarget("callee")
			if ackURI == "" {
				ackURI = reqURI
			}
			ackHdrs := map[string]string{
				"Via": fmt.Sprintf("SIP/2.0/UDP %s:%d;branch=%s", s.host, s.port, newBranch()),
			}
			if call.calleeFrom != "" {
				ackHdrs["From"] = call.calleeFrom
			}
			// Build ACK carrying callee's To-tag.
			ackOrig := *req
			ackOrig.Headers = make(map[string]string, len(req.Headers)+1)
			for k, v := range req.Headers {
				ackOrig.Headers[k] = v
			}
			if to := getHeader(resp, "To"); to != "" {
				ackOrig.Headers["To"] = to
			}
			s.sendRaw(addr, buildRequest("ACK", ackURI, &ackOrig, ackHdrs, ""))
			s.removePending(branch)
			return true
		}
	}
}

func (s *Server) sendUASOptions(m sipMsg) {
	// placeholder helper if needed
	_ = strconv.Itoa(0)
}
