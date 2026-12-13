package pbx

import (
	"net"
	"strconv"
	"strings"
	"time"

	"github.com/devopshaven/gobelisk/pkg/config"
	"github.com/devopshaven/gobelisk/pkg/dialplan"
	"github.com/devopshaven/gobelisk/pkg/sip"
)

// Call queues (ACD, GOBELISK-42): a caller waits until a member is free,
// agents are rung one round after another, and the call overflows (or is
// rejected) when the maximum wait expires.

// queueMembers returns the members that can be rung right now, in the queue's
// strategy order.
func (s *Server) queueMembers(q config.QueueConfig) []*Registration {
	var members []*Registration
	for _, ext := range q.Members {
		if s.dndEnabled(ext) || s.extBusy(ext) || !s.agents.available(ext) {
			continue
		}
		if reg := s.getReg(ext); reg != nil && reg.Addr != nil {
			members = append(members, reg)
		}
	}
	if len(members) == 0 {
		return nil
	}

	strategy := dialplan.RingStrategy(q.QueueStrategy())
	order := s.ringState.Order("queue:"+q.Name, strategy, registrationExts(members))
	byExt := make(map[string]*Registration, len(members))
	for _, reg := range members {
		byExt[reg.Ext] = reg
	}
	ordered := make([]*Registration, 0, len(order))
	for _, ext := range order {
		if reg := byExt[ext]; reg != nil {
			ordered = append(ordered, reg)
		}
	}
	return ordered
}

// handleQueueInvite queues an incoming call until an agent answers, the wait
// expires, or the caller gives up.
func (s *Server) handleQueueInvite(m sipMsg, name, calleeFrom string) {
	req := m.msg
	callID := getHeader(req, "Call-ID")

	var q *config.QueueConfig
	if cfg := s.config(); cfg != nil {
		q = cfg.Queue(name)
	}
	if q == nil {
		m.respond(buildResponse(req, 404, "Not Found", nil, ""))
		return
	}

	call := &Call{
		CallID:        callID,
		CallerAddr:    m.addr,
		Group:         "queue:" + name,
		Queue:         name,
		CallerExt:     userFromURI(getHeader(req, "From")),
		CallerTag:     tagOf(getHeader(req, "From")),
		CallerContact: getHeader(req, "Contact"),
		calleeFrom:    calleeFrom,
		extraHeaders:  m.extraHeaders,
		From:          getHeader(req, "From"),
		To:            name,
		StartTime:     time.Now(),
		ringCh:        make(chan ringBranchResp, 256),
		cancelCh:      make(chan struct{}),
	}
	s.callMu.Lock()
	s.calls[callID] = call
	s.callMu.Unlock()
	s.queueStats.offer(name)

	answered := false
	defer func() {
		if !answered {
			s.removeCall(callID)
		}
	}()

	m.respond(buildResponse(req, 100, "Trying", nil, ""))
	// The caller is queued: stream Music on Hold when configured with SDP,
	// otherwise ringback until an agent picks up (GOBELISK-56).
	stopMOH := s.startQueueMOH(m, call)
	defer stopMOH()
	if !s.mohEnabled() || strings.TrimSpace(req.Body) == "" {
		m.respond(buildResponse(req, 180, "Ringing", nil, ""))
	}

	strategy := dialplan.RingStrategy(q.QueueStrategy())
	ringTimeout := q.QueueRingTimeout(s.ringTimeout())
	deadline := time.After(q.QueueMaxWait())
	retry := q.QueueRetry()

	// Ring a round of available agents; repeat while the caller may wait.
	for {
		members := s.queueMembers(*q)
		if len(members) > 0 {
			var winner *ringBranch
			var winnerResp *sip.RawMessage
			switch strategy {
			case dialplan.StrategySimultaneous:
				winner, winnerResp = s.ringSimultaneousFor(m, call, members, ringTimeout)
			default:
				winner, winnerResp = s.ringSequentialFor(m, call, members, ringTimeout)
			}
			if winner != nil {
				stopMOH()
				s.cancelRingBranches(req, call, winner)
				call.clearBranches()
				answered = true
				s.queueStats.answered(name, time.Since(call.StartTime))
				s.bridgeRingWinner(call, winner)
				s.ringState.MarkAnswered("queue:"+name, winner.Ext)
				s.log.Info().
					Str("callID", callID).
					Str("queue", name).
					Str("callee", winner.Ext).
					Msg("queue call answered")
				call.setCalleeIdentity(getHeader(winnerResp, "To"), getHeader(winnerResp, "Contact"))
				m.respond(s.relayedResponse(winnerResp, req))
				return
			}
			// Nobody answered this round: stop any late ringing branches.
			s.cancelRingBranches(req, call, nil)
			call.clearBranches()
		}

		if call.canceled() {
			return
		}

		select {
		case <-call.cancelCh:
			return
		case <-s.doneCh:
			return
		case <-deadline:
			call.mu.Lock()
			call.Overflowed = true
			call.mu.Unlock()
			s.queueStats.overflowed(name, time.Since(call.StartTime))
			s.overflowQueue(m, q, callID)
			return
		case <-time.After(retry):
		}
	}
}

// overflowQueue ends a queue call that waited too long: the caller is
// redirected to the overflow destination (302), or rejected with 480.
func (s *Server) overflowQueue(m sipMsg, q *config.QueueConfig, callID string) {
	req := m.msg
	if q != nil && q.Overflow != "" {
		contact := s.overflowTarget(q.Overflow)
		s.log.Info().
			Str("callID", callID).
			Str("queue", q.Name).
			Str("overflow", q.Overflow).
			Msg("queue wait expired, redirecting")
		m.respond(buildResponse(req, 302, "Moved Temporarily", map[string]string{
			"Contact": "<" + contact + ">",
		}, ""))
		return
	}
	s.log.Info().Str("callID", callID).Msg("queue wait expired")
	m.respond(buildResponse(req, 480, "Temporarily Unavailable", nil, ""))
}

// overflowTarget builds a SIP URI for a dialable overflow destination.
func (s *Server) overflowTarget(dest string) string {
	reg := s.getReg(dest)
	host := s.host
	port := s.port
	if reg != nil && reg.Addr != nil {
		if hostname, p, err := net.SplitHostPort(reg.Addr.String()); err == nil {
			host = hostname
			if n, err := strconv.Atoi(p); err == nil {
				port = n
			}
		}
	}
	return "sip:" + dest + "@" + net.JoinHostPort(host, strconv.Itoa(port))
}
