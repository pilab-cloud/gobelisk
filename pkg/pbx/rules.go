package pbx

import (
	"net"
	"strings"

	"github.com/devopshaven/gobelisk/pkg/rules"
	"github.com/devopshaven/gobelisk/pkg/sip"
)

// WithRuleEngine injects a precompiled SIP rule engine into the server.
func WithRuleEngine(e *rules.Engine) ServerOpts {
	return func(s *Server) {
		s.rules.Store(e)
	}
}

// ruleState adapts *Server for lazy read-only lookups from rules.Context.
type ruleState struct {
	s *Server
}

func (r ruleState) IsRegistered(ext string) bool { return r.s.getReg(ext) != nil }
func (r ruleState) IsBusy(ext string) bool       { return r.s.extBusy(ext) }
func (r ruleState) IsDND(ext string) bool        { return r.s.dndEnabled(ext) }
func (r ruleState) TrunkByAddr(addr *net.UDPAddr) string {
	if tr := r.s.trunkByAddr(addr); tr != nil {
		return tr.cfg.Name
	}
	return ""
}

func (s *Server) ruleEngine() *rules.Engine {
	return s.rules.Load()
}

func (s *Server) ruleContext(m sipMsg, dialed string, inbound bool) *rules.Context {
	return rules.NewContext(rules.ContextInput{
		Msg:     m.msg,
		Addr:    m.addr,
		Dialed:  dialed,
		Inbound: inbound,
		State:   ruleState{s: s},
	})
}

// evalRuleHook runs the named hook's rule chain, sending an immediate SIP reply
// when a rule returns Reply (replied=true) or applying header mutations in
// place for downstream hooks and forwarded requests.
func (s *Server) evalRuleHook(m *sipMsg, hook rules.Hook, dialed string, inbound bool) (rules.Decision, bool) {
	eng := s.ruleEngine()
	if eng == nil {
		return rules.Decision{}, false
	}
	var (
		res rules.Decision
		err error
	)
	switch hook {
	case rules.HookOnRequest:
		if !eng.HasOnRequest() {
			return rules.Decision{}, false
		}
		res, err = eng.EvalOnRequest(s.ruleContext(*m, dialed, inbound))
	case rules.HookOnRegister:
		if !eng.HasOnRegister() {
			return rules.Decision{}, false
		}
		res, err = eng.EvalOnRegister(s.ruleContext(*m, dialed, inbound))
	case rules.HookOnRoute:
		if !eng.HasOnRoute() {
			return rules.Decision{}, false
		}
		res, err = eng.EvalOnRoute(s.ruleContext(*m, dialed, inbound))
	default:
		return rules.Decision{}, false
	}
	if err != nil {
		s.log.Warn().Err(err).Str("hook", string(hook)).Str("method", m.msg.Method).Msg("rule evaluation error")
		return rules.Decision{}, false
	}
	if res.Replied {
		m.respond(buildResponse(m.msg, res.ReplyCode, res.ReplyReason, res.ReplyHeaders, ""))
		return res, true
	}
	applyRuleHeaders(m.msg, &m.extraHeaders, res)
	return res, false
}

// applyRuleHeaders updates both the incoming RawMessage (so downstream hooks
// and lookups see mutated headers) and extra (so forwarded outbound requests
// carry rule-added headers).
func applyRuleHeaders(req *sip.RawMessage, extra *map[string]string, res rules.Decision) {
	if len(res.RemoveHeaders) == 0 && len(res.SetHeaders) == 0 {
		return
	}
	for _, h := range res.RemoveHeaders {
		deleteHeaderFold(req.Headers, h)
		deleteHeaderFold(*extra, h)
	}
	if len(res.SetHeaders) > 0 {
		if req.Headers == nil {
			req.Headers = make(map[string]string, len(res.SetHeaders))
		}
		if *extra == nil {
			*extra = make(map[string]string, len(res.SetHeaders))
		}
		for k, v := range res.SetHeaders {
			deleteHeaderFold(req.Headers, k)
			req.Headers[k] = v
			deleteHeaderFold(*extra, k)
			(*extra)[k] = v
		}
	}
}

func deleteHeaderFold(m map[string]string, name string) {
	if len(m) == 0 || name == "" {
		return
	}
	for k := range m {
		if strings.EqualFold(k, name) {
			delete(m, k)
		}
	}
}
