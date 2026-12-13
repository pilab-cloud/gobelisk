package pbx

import (
	"bytes"
	"context"
	"net"
	"net/http"
	"strings"

	"github.com/devopshaven/gobelisk/pkg/cdr"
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
		Raw:     m.raw,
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
	s.dispatchRuleEffects(res)
	if res.Replied {
		m.respond(buildResponse(m.msg, res.ReplyCode, res.ReplyReason, res.ReplyHeaders, ""))
		return res, true
	}
	applyRuleHeaders(m.msg, &m.extraHeaders, res)
	return res, false
}

// evalNamedRule evaluates a reusable named rule invoked from the dialplan.
func (s *Server) evalNamedRule(m *sipMsg, name, dialed string) (rules.Decision, bool, bool) {
	eng := s.ruleEngine()
	if eng == nil {
		return rules.Decision{}, false, false
	}
	res, found, err := eng.EvalNamed(name, s.ruleContext(*m, dialed, false))
	if !found {
		return rules.Decision{}, false, false
	}
	if err != nil {
		s.log.Warn().Err(err).Str("rule", name).Str("dialed", dialed).Msg("named rule evaluation error")
		return rules.Decision{}, true, false
	}
	s.dispatchRuleEffects(res)
	if res.Replied {
		m.respond(buildResponse(m.msg, res.ReplyCode, res.ReplyReason, res.ReplyHeaders, ""))
		return res, true, true
	}
	applyRuleHeaders(m.msg, &m.extraHeaders, res)
	return res, true, false
}

// evalResponseRule evaluates on_response rules for an outgoing SIP response.
// It returns extra headers to write, or a complete override SIP response when a
// rule returns Reply.
func (s *Server) evalResponseRule(resp, orig *sip.RawMessage, leg string) (extraHeaders map[string]string, override string) {
	eng := s.ruleEngine()
	if eng == nil || !eng.HasOnResponse() || resp == nil {
		return nil, ""
	}
	ctx := rules.NewContext(rules.ContextInput{
		Msg:        resp,
		Raw:        resp.Raw,
		Dialed:     userFromURI(getHeader(orig, "To")),
		Leg:        leg,
		StatusCode: resp.StatusCode,
		StatusDesc: resp.StatusDesc,
		State:      ruleState{s: s},
	})
	res, err := eng.EvalOnResponse(ctx)
	if err != nil {
		s.log.Warn().Err(err).Int("code", resp.StatusCode).Msg("on_response rule error")
		return nil, ""
	}
	s.dispatchRuleEffects(res)
	if res.Replied {
		return nil, buildResponse(orig, res.ReplyCode, res.ReplyReason, res.ReplyHeaders, "")
	}
	for _, h := range res.RemoveHeaders {
		deleteHeaderFold(resp.Headers, h)
	}
	if len(res.SetHeaders) > 0 {
		if resp.Headers == nil {
			resp.Headers = make(map[string]string, len(res.SetHeaders))
		}
		for k, v := range res.SetHeaders {
			deleteHeaderFold(resp.Headers, k)
			resp.Headers[k] = v
		}
	}
	return res.SetHeaders, ""
}

// evalCallEndRule runs on_call_end rules when a call finishes.
func (s *Server) evalCallEndRule(c *Call, rec cdr.Record) {
	eng := s.ruleEngine()
	if eng == nil || !eng.HasOnCallEnd() || c == nil {
		return
	}
	ctx := rules.NewContext(rules.ContextInput{
		CallID:           c.CallID,
		From:             c.From,
		Dialed:           c.To,
		Extension:        c.CalleeExt,
		Trunk:            c.Trunk,
		Queue:            c.Queue,
		Inbound:          c.Inbound,
		Direction:        string(rec.Direction),
		Answered:         c.Answered,
		Canceled:         c.wasCanceled(),
		Duration:         rec.Duration,
		BillableDuration: rec.BillableDuration,
		State:            ruleState{s: s},
	})
	res, err := eng.EvalOnCallEnd(ctx)
	if err != nil {
		s.log.Warn().Err(err).Str("callID", c.CallID).Msg("on_call_end rule error")
		return
	}
	s.dispatchRuleEffects(res)
}

func (s *Server) dispatchRuleEffects(res rules.Decision) {
	for _, msg := range res.LogMessages {
		s.log.Info().Strs("rules", res.MatchedRules).Msg(msg)
	}
	for _, wh := range res.Webhooks {
		s.enqueueWebhook(wh)
	}
}

func (s *Server) enqueueWebhook(wh rules.WebhookCall) {
	if s.webhookSem == nil {
		return
	}
	select {
	case s.webhookSem <- struct{}{}:
		s.webhookWG.Add(1)
		go func() {
			defer func() {
				<-s.webhookSem
				s.webhookWG.Done()
			}()
			ctx, cancel := context.WithTimeout(context.Background(), wh.Timeout)
			defer cancel()
			req, err := http.NewRequestWithContext(ctx, wh.Method, wh.URL, bytes.NewBufferString(wh.Body))
			if err != nil {
				s.log.Warn().Err(err).Str("url", wh.URL).Msg("invalid rule webhook request")
				return
			}
			for k, v := range wh.Headers {
				req.Header.Set(k, v)
			}
			if wh.Body != "" && req.Header.Get("Content-Type") == "" {
				req.Header.Set("Content-Type", "application/json")
			}
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				s.log.Warn().Err(err).Str("url", wh.URL).Msg("rule webhook failed")
				return
			}
			_ = resp.Body.Close()
		}()
	default:
		s.log.Warn().Str("url", wh.URL).Msg("rule webhook dropped: queue full")
	}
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

func getHeaderRawMap(m map[string]string, name string) string {
	for k, v := range m {
		if strings.EqualFold(k, name) {
			return v
		}
	}
	return ""
}
