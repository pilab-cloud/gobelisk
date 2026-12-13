package pbx

import (
	"fmt"
	"net"
	"strings"
	"sync"
	"time"

	"github.com/devopshaven/gobelisk/pkg/media"
	"github.com/devopshaven/gobelisk/pkg/sip"
)

// handlePagingInvite implements paging and intercom groups (GOBELISK-16):
// dials every registered group member with RFC 5373 / Polycom/Yealink
// auto-answer headers (Call-Info: ...;answer-after=0) and mixes/fans out audio
// using media.Mixer (one-way paging by default, or two-way when Duplex=true).
func (s *Server) handlePagingInvite(m sipMsg, name string) {
	req := m.msg
	callID := getHeader(req, "Call-ID")

	cfg := s.config()
	pg := cfg.PagingGroup(name)
	if pg == nil {
		m.respond(buildResponse(req, 404, "Not Found", nil, ""))
		return
	}

	var members []*Registration
	for _, ext := range pg.Members {
		if s.dndEnabled(ext) {
			continue
		}
		if reg := s.getReg(ext); reg != nil && reg.Addr != nil {
			members = append(members, reg)
		}
	}
	if len(members) == 0 {
		m.respond(buildResponse(req, 480, "Temporarily Unavailable", nil, ""))
		return
	}

	m.respond(buildResponse(req, 100, "Trying", nil, ""))

	call, um, err := s.startUASCall(m, "paging:"+name, false)
	if err != nil {
		m.respond(buildResponse(req, 500, "Internal Server Error", nil, ""))
		return
	}

	s.uasWG.Add(1)
	defer s.uasWG.Done()

	mixer := media.NewMixer()
	defer mixer.Close()

	if um.sess != nil {
		mixer.Join("caller", func(pcm []int16) error {
			if !pg.Duplex {
				return nil // one-way paging: caller speaks, members only listen
			}
			return um.sess.SendPCMFrame(pcm)
		})
		um.sess.SetAudioHandler(func(pcm []int16) {
			mixer.Push("caller", pcm)
		})
	}

	alertInfo := pg.AlertInfo
	if alertInfo == "" {
		alertInfo = "<http://127.0.0.1/intercom>;info=alert-autoanswer"
	}
	callInfo := fmt.Sprintf("<sip:%s:%d>;answer-after=0", s.host, s.port)

	type pageLeg struct {
		ext     string
		addr    *net.UDPAddr
		uri     string
		branch  string
		toHdr   string
		contact string
		sess    *media.Session
	}

	bindIP := ""
	if cfg != nil {
		bindIP = cfg.Media.BindIP
	}
	advIP := s.mediaAdvertiseIP()
	if bindIP == "" && advIP == "127.0.0.1" {
		bindIP = "127.0.0.1"
	}

	var (
		legsMu sync.Mutex
		legs   []*pageLeg
	)

	// Dial all paging members concurrently.
	var wg sync.WaitGroup
	for _, reg := range members {
		wg.Add(1)
		go func(reg *Registration) {
			defer wg.Done()

			var legSess *media.Session
			offerBody := ""
			if strings.TrimSpace(req.Body) != "" {
				var chosen media.Format
				var dtmfPT uint8
				_, chosen, dtmfPT = media.BuildAudioAnswerSDP(advIP, 0, req.Body, "sendrecv")
				sess, err := media.NewSession(bindIP, chosen, dtmfPT)
				if err != nil {
					return
				}
				legSess = sess
				dir := "sendonly"
				if pg.Duplex {
					dir = "sendrecv"
				}
				offerBody, _, _ = media.BuildAudioAnswerSDP(advIP, sess.Port(), req.Body, dir)
				sess.Start()
			}

			branch := newBranch()
			uri := fmt.Sprintf("sip:%s@%s", reg.Ext, reg.Addr.String())
			hdrs := map[string]string{
				"Via":        fmt.Sprintf("SIP/2.0/UDP %s:%d;branch=%s", s.host, s.port, branch),
				"Contact":    s.serverContact(),
				"Call-Info":  callInfo,
				"Alert-Info": alertInfo,
			}
			for k, v := range m.extraHeaders {
				if _, exists := hdrs[k]; !exists {
					hdrs[k] = v
				}
			}

			notify := make(chan *sip.RawMessage, 8)
			s.registerPending(branch, &pendingTx{
				key:     pendingKey(callID, "page-"+reg.Ext, cseqNumber(req), "INVITE"),
				call:    call,
				leg:     "caller",
				method:  "INVITE",
				orig:    req,
				respond: func(string) {},
				notify:  notify,
			})
			s.sendRaw(reg.Addr, buildRequest("INVITE", uri, req, hdrs, offerBody))

			timer := time.NewTimer(3 * time.Second)
			defer timer.Stop()
			for {
				select {
				case <-call.cancelCh:
					s.cancelForwardedInvite(uri, reg.Addr, branch, req, "")
					s.removePending(branch)
					if legSess != nil {
						_ = legSess.Close()
					}
					return
				case <-timer.C:
					s.cancelForwardedInvite(uri, reg.Addr, branch, req, "")
					s.removePending(branch)
					if legSess != nil {
						_ = legSess.Close()
					}
					return
				case resp := <-notify:
					if resp.StatusCode < 200 {
						continue
					}
					s.removePending(branch)
					if resp.StatusCode >= 300 {
						if legSess != nil {
							_ = legSess.Close()
						}
						return
					}
					if legSess != nil {
						if ep, ok := media.AudioEndpoint(resp.Body); ok {
							legSess.SetPeer(ep)
						}
						id := "mem-" + reg.Ext
						mixer.Join(id, func(pcm []int16) error {
							return legSess.SendPCMFrame(pcm)
						})
						if pg.Duplex {
							legSess.SetAudioHandler(func(pcm []int16) {
								mixer.Push(id, pcm)
							})
						}
					}
					ackOrig := *req
					ackOrig.Headers = map[string]string{
						"From":    getHeader(req, "From"),
						"To":      getHeader(resp, "To"),
						"Call-ID": callID,
						"CSeq":    getHeader(req, "CSeq"),
					}
					s.sendRaw(reg.Addr, buildRequest("ACK", uri, &ackOrig, map[string]string{
						"Via": fmt.Sprintf("SIP/2.0/UDP %s:%d;branch=%s", s.host, s.port, newBranch()),
					}, ""))

					legsMu.Lock()
					legs = append(legs, &pageLeg{
						ext:     reg.Ext,
						addr:    reg.Addr,
						uri:     uri,
						branch:  branch,
						toHdr:   getHeader(resp, "To"),
						contact: getHeader(resp, "Contact"),
						sess:    legSess,
					})
					legsMu.Unlock()
					return
				}
			}
		}(reg)
	}

	// Wait until caller hangs up or server closes.
	select {
	case <-call.cancelCh:
	case <-s.doneCh:
	}

	wg.Wait()
	legsMu.Lock()
	for _, l := range legs {
		if l.sess != nil {
			_ = l.sess.Close()
		}
		target := strings.Trim(l.contact, "<>")
		if target == "" {
			target = l.uri
		}
		bye := s.buildBYE(target, call.CallerTag, l.toHdr, callID, "2")
		s.sendRaw(l.addr, bye)
	}
	legsMu.Unlock()

	um.closeAll()
	s.removeCall(callID)
}
