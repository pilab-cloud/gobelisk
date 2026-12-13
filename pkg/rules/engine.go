package rules

import (
	"fmt"
	"net/url"
	"reflect"
	"sort"
	"strings"
	"time"

	"github.com/devopshaven/gobelisk/pkg/config"
	"github.com/expr-lang/expr"
	"github.com/expr-lang/expr/vm"
)

// Hook identifies the point in the SIP lifecycle where a rule list executes.
type Hook string

const (
	HookOnRequest  Hook = "on_request"
	HookOnRegister Hook = "on_register"
	HookOnRoute    Hook = "on_route"
	HookOnResponse Hook = "on_response"
	HookOnCallEnd  Hook = "on_call_end"
	HookNamed      Hook = "named"
)

// WebhookCall represents an HTTP request queued by a matched rule.
type WebhookCall struct {
	URL     string
	Method  string
	Headers map[string]string
	Body    string
	Timeout time.Duration
}

// Decision is the net result of evaluating a rule chain for a single request.
type Decision struct {
	Replied       bool
	ReplyCode     int
	ReplyReason   string
	ReplyHeaders  map[string]string
	Destination   string
	CallerID      string
	SetHeaders    map[string]string
	RemoveHeaders []string
	LogMessages   []string
	Webhooks      []WebhookCall
	MatchedRules  []string
}

type headerExpr struct {
	name string
	prog *vm.Program
}

type compiledWebhook struct {
	url      string
	method   string
	headers  map[string]string
	bodyProg *vm.Program
	timeout  time.Duration
}

type compiledRule struct {
	name            string
	when            *vm.Program
	reply           *config.RuleReply
	destination     string
	destinationProg *vm.Program
	callerID        string
	callerIDProg    *vm.Program
	setHeaders      map[string]string
	setHeaderProgs  []headerExpr
	removeHeaders   []string
	logProg         *vm.Program
	webhook         *compiledWebhook
	stop            bool
}

// Option configures Engine compilation or evaluation defaults.
type Option func(*Engine)

// WithClock overrides the wall clock used by Hour(), Minute(), Weekday(), and
// TimeHHMM() when ContextInput.Clock is nil. Primarily useful in tests.
func WithClock(fn func() time.Time) Option {
	return func(e *Engine) {
		e.clock = fn
	}
}

// Engine evaluates compiled expr-lang SIP rules. A compiled Engine is
// immutable and completely safe for concurrent use across goroutines without
// locks or VM pooling.
type Engine struct {
	onRequest  []compiledRule
	onRegister []compiledRule
	onRoute    []compiledRule
	onResponse []compiledRule
	onCallEnd  []compiledRule
	named      map[string]compiledRule
	clock      func() time.Time
}

// Compile validates and compiles all enabled rules in cfg into an immutable,
// goroutine-safe Engine.
func Compile(cfg config.RulesConfig, opts ...Option) (*Engine, error) {
	onReq, err := compileHook(HookOnRequest, cfg.OnRequest)
	if err != nil {
		return nil, err
	}
	onReg, err := compileHook(HookOnRegister, cfg.OnRegister)
	if err != nil {
		return nil, err
	}
	onRoute, err := compileHook(HookOnRoute, cfg.OnRoute)
	if err != nil {
		return nil, err
	}
	onResp, err := compileHook(HookOnResponse, cfg.OnResponse)
	if err != nil {
		return nil, err
	}
	onEnd, err := compileHook(HookOnCallEnd, cfg.OnCallEnd)
	if err != nil {
		return nil, err
	}

	var named map[string]compiledRule
	if len(cfg.Named) > 0 {
		named = make(map[string]compiledRule, len(cfg.Named))
		names := make([]string, 0, len(cfg.Named))
		for name := range cfg.Named {
			names = append(names, name)
		}
		sort.Strings(names)
		for _, name := range names {
			r := cfg.Named[name]
			if !r.IsEnabled() {
				continue
			}
			if r.Name == "" {
				r.Name = name
			}
			compiled, err := compileHook(HookNamed, []config.RuleConfig{r})
			if err != nil {
				return nil, fmt.Errorf("rules.named[%s]: %w", name, err)
			}
			if len(compiled) > 0 {
				named[name] = compiled[0]
			}
		}
	}

	e := &Engine{
		onRequest:  onReq,
		onRegister: onReg,
		onRoute:    onRoute,
		onResponse: onResp,
		onCallEnd:  onEnd,
		named:      named,
	}
	for _, opt := range opts {
		if opt != nil {
			opt(e)
		}
	}
	return e, nil
}

func compileHook(hook Hook, raw []config.RuleConfig) ([]compiledRule, error) {
	if len(raw) == 0 {
		return nil, nil
	}
	out := make([]compiledRule, 0, len(raw))
	env := &Context{}
	allowsRouting := hook == HookOnRoute || hook == HookNamed

	for idx, r := range raw {
		if !r.IsEnabled() {
			continue
		}
		label := r.Name
		if label == "" {
			label = fmt.Sprintf("#%d", idx)
		}

		if r.Destination != "" && r.DestinationExpr != "" {
			return nil, fmt.Errorf("rules.%s[%s]: destination and destination_expr are mutually exclusive", hook, label)
		}
		if r.CallerID != "" && r.CallerIDExpr != "" {
			return nil, fmt.Errorf("rules.%s[%s]: caller_id and caller_id_expr are mutually exclusive", hook, label)
		}
		if !allowsRouting && (r.Destination != "" || r.DestinationExpr != "" || r.CallerID != "" || r.CallerIDExpr != "") {
			return nil, fmt.Errorf("rules.%s[%s]: destination and caller_id actions are only supported in on_route and named rules", hook, label)
		}
		if hook == HookOnCallEnd && r.Reply != nil {
			return nil, fmt.Errorf("rules.%s[%s]: reply action is not supported in on_call_end", hook, label)
		}

		for k := range r.SetHeaderExprs {
			for staticK := range r.SetHeaders {
				if strings.EqualFold(k, staticK) {
					return nil, fmt.Errorf("rules.%s[%s]: header %q appears in both set_headers and set_header_exprs", hook, label, k)
				}
			}
		}

		cr := compiledRule{
			name:        label,
			destination: r.Destination,
			callerID:    r.CallerID,
			stop:        r.ShouldStop(),
		}

		if r.Reply != nil {
			if r.Reply.Code < 100 || r.Reply.Code > 699 {
				return nil, fmt.Errorf("rules.%s[%s]: invalid SIP reply code %d", hook, label, r.Reply.Code)
			}
			replyCopy := *r.Reply
			if replyCopy.Reason == "" {
				replyCopy.Reason = defaultSIPReason(replyCopy.Code)
			}
			if len(r.Reply.Headers) > 0 {
				replyCopy.Headers = make(map[string]string, len(r.Reply.Headers))
				for k, v := range r.Reply.Headers {
					replyCopy.Headers[k] = v
				}
			}
			cr.reply = &replyCopy
		}

		if len(r.SetHeaders) > 0 {
			cr.setHeaders = make(map[string]string, len(r.SetHeaders))
			for k, v := range r.SetHeaders {
				cr.setHeaders[k] = v
			}
		}
		if len(r.RemoveHeaders) > 0 {
			cr.removeHeaders = append([]string(nil), r.RemoveHeaders...)
		}

		if strings.TrimSpace(r.When) != "" {
			prog, err := expr.Compile(r.When, expr.Env(env), expr.AsBool())
			if err != nil {
				return nil, fmt.Errorf("rules.%s[%s].when: %w", hook, label, err)
			}
			cr.when = prog
		}
		if strings.TrimSpace(r.DestinationExpr) != "" {
			prog, err := expr.Compile(r.DestinationExpr, expr.Env(env), expr.AsKind(reflect.String))
			if err != nil {
				return nil, fmt.Errorf("rules.%s[%s].destination_expr: %w", hook, label, err)
			}
			cr.destinationProg = prog
		}
		if strings.TrimSpace(r.CallerIDExpr) != "" {
			prog, err := expr.Compile(r.CallerIDExpr, expr.Env(env), expr.AsKind(reflect.String))
			if err != nil {
				return nil, fmt.Errorf("rules.%s[%s].caller_id_expr: %w", hook, label, err)
			}
			cr.callerIDProg = prog
		}
		if strings.TrimSpace(r.Log) != "" {
			prog, err := expr.Compile(r.Log, expr.Env(env), expr.AsKind(reflect.String))
			if err != nil {
				return nil, fmt.Errorf("rules.%s[%s].log: %w", hook, label, err)
			}
			cr.logProg = prog
		}
		if r.Webhook != nil {
			u, err := url.ParseRequestURI(strings.TrimSpace(r.Webhook.URL))
			if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
				return nil, fmt.Errorf("rules.%s[%s].webhook.url: invalid http/https URL %q", hook, label, r.Webhook.URL)
			}
			method := strings.ToUpper(strings.TrimSpace(r.Webhook.Method))
			if method == "" {
				method = "POST"
			}
			timeout := 5 * time.Second
			if r.Webhook.TimeoutSeconds > 0 {
				timeout = time.Duration(r.Webhook.TimeoutSeconds) * time.Second
			}
			cw := &compiledWebhook{
				url:     u.String(),
				method:  method,
				timeout: timeout,
			}
			if len(r.Webhook.Headers) > 0 {
				cw.headers = make(map[string]string, len(r.Webhook.Headers))
				for k, v := range r.Webhook.Headers {
					cw.headers[k] = v
				}
			}
			if strings.TrimSpace(r.Webhook.BodyExpr) != "" {
				prog, err := expr.Compile(r.Webhook.BodyExpr, expr.Env(env), expr.AsKind(reflect.String))
				if err != nil {
					return nil, fmt.Errorf("rules.%s[%s].webhook.body_expr: %w", hook, label, err)
				}
				cw.bodyProg = prog
			}
			cr.webhook = cw
		}

		if len(r.SetHeaderExprs) > 0 {
			keys := make([]string, 0, len(r.SetHeaderExprs))
			for k := range r.SetHeaderExprs {
				keys = append(keys, k)
			}
			sort.Strings(keys)
			cr.setHeaderProgs = make([]headerExpr, 0, len(keys))
			for _, k := range keys {
				prog, err := expr.Compile(r.SetHeaderExprs[k], expr.Env(env), expr.AsKind(reflect.String))
				if err != nil {
					return nil, fmt.Errorf("rules.%s[%s].set_header_exprs[%s]: %w", hook, label, k, err)
				}
				cr.setHeaderProgs = append(cr.setHeaderProgs, headerExpr{name: k, prog: prog})
			}
		}

		out = append(out, cr)
	}

	return out, nil
}

// HasOnRequest reports whether at least one on_request rule is active.
func (e *Engine) HasOnRequest() bool { return e != nil && len(e.onRequest) > 0 }

// HasOnRegister reports whether at least one on_register rule is active.
func (e *Engine) HasOnRegister() bool { return e != nil && len(e.onRegister) > 0 }

// HasOnRoute reports whether at least one on_route rule is active.
func (e *Engine) HasOnRoute() bool { return e != nil && len(e.onRoute) > 0 }

// HasOnResponse reports whether at least one on_response rule is active.
func (e *Engine) HasOnResponse() bool { return e != nil && len(e.onResponse) > 0 }

// HasOnCallEnd reports whether at least one on_call_end rule is active.
func (e *Engine) HasOnCallEnd() bool { return e != nil && len(e.onCallEnd) > 0 }

// HasNamed reports whether a named rule exists and is active.
func (e *Engine) HasNamed(name string) bool {
	if e == nil {
		return false
	}
	_, ok := e.named[name]
	return ok
}

// EvalOnRequest evaluates the on_request rule chain against ctx.
func (e *Engine) EvalOnRequest(ctx *Context) (Decision, error) {
	if e == nil || len(e.onRequest) == 0 {
		return Decision{}, nil
	}
	return e.evalChain(e.onRequest, ctx)
}

// EvalOnRegister evaluates the on_register rule chain against ctx.
func (e *Engine) EvalOnRegister(ctx *Context) (Decision, error) {
	if e == nil || len(e.onRegister) == 0 {
		return Decision{}, nil
	}
	return e.evalChain(e.onRegister, ctx)
}

// EvalOnRoute evaluates the on_route rule chain against ctx.
func (e *Engine) EvalOnRoute(ctx *Context) (Decision, error) {
	if e == nil || len(e.onRoute) == 0 {
		return Decision{}, nil
	}
	return e.evalChain(e.onRoute, ctx)
}

// EvalOnResponse evaluates the on_response rule chain against ctx.
func (e *Engine) EvalOnResponse(ctx *Context) (Decision, error) {
	if e == nil || len(e.onResponse) == 0 {
		return Decision{}, nil
	}
	return e.evalChain(e.onResponse, ctx)
}

// EvalOnCallEnd evaluates the on_call_end rule chain against ctx.
func (e *Engine) EvalOnCallEnd(ctx *Context) (Decision, error) {
	if e == nil || len(e.onCallEnd) == 0 {
		return Decision{}, nil
	}
	return e.evalChain(e.onCallEnd, ctx)
}

// EvalNamed evaluates a single named rule from rules.named against ctx.
func (e *Engine) EvalNamed(name string, ctx *Context) (Decision, bool, error) {
	if e == nil {
		return Decision{}, false, nil
	}
	cr, ok := e.named[name]
	if !ok {
		return Decision{}, false, nil
	}
	dec, err := e.evalChain([]compiledRule{cr}, ctx)
	return dec, true, err
}

func (e *Engine) evalChain(chain []compiledRule, ctx *Context) (Decision, error) {
	if ctx == nil {
		ctx = NewContext(ContextInput{})
	}
	if ctx.clock == nil && e.clock != nil {
		ctx.clock = e.clock
	}
	var dec Decision

	for i := range chain {
		r := &chain[i]
		if r.when != nil {
			out, err := expr.Run(r.when, ctx)
			if err != nil {
				return dec, fmt.Errorf("rule %s when: %w", r.name, err)
			}
			matched, ok := out.(bool)
			if !ok || !matched {
				continue
			}
		}

		dec.MatchedRules = append(dec.MatchedRules, r.name)

		if r.logProg != nil {
			msg, err := evalString(r.logProg, ctx)
			if err != nil {
				return dec, fmt.Errorf("rule %s log: %w", r.name, err)
			}
			if msg != "" {
				dec.LogMessages = append(dec.LogMessages, msg)
			}
		}

		if r.webhook != nil {
			body := ""
			if r.webhook.bodyProg != nil {
				var err error
				body, err = evalString(r.webhook.bodyProg, ctx)
				if err != nil {
					return dec, fmt.Errorf("rule %s webhook.body_expr: %w", r.name, err)
				}
			}
			var hdrs map[string]string
			if len(r.webhook.headers) > 0 {
				hdrs = make(map[string]string, len(r.webhook.headers))
				for k, v := range r.webhook.headers {
					hdrs[k] = v
				}
			}
			dec.Webhooks = append(dec.Webhooks, WebhookCall{
				URL:     r.webhook.url,
				Method:  r.webhook.method,
				Headers: hdrs,
				Body:    body,
				Timeout: r.webhook.timeout,
			})
		}

		if r.reply != nil {
			dec.Replied = true
			dec.ReplyCode = r.reply.Code
			dec.ReplyReason = r.reply.Reason
			if len(r.reply.Headers) > 0 {
				dec.ReplyHeaders = make(map[string]string, len(r.reply.Headers))
				for k, v := range r.reply.Headers {
					dec.ReplyHeaders[k] = v
				}
			}
			return dec, nil
		}

		for _, h := range r.removeHeaders {
			ctx.removeHeaderOverride(h)
		}
		for k, v := range r.setHeaders {
			ctx.setHeaderOverride(k, v)
		}
		for _, he := range r.setHeaderProgs {
			val, err := evalString(he.prog, ctx)
			if err != nil {
				return dec, fmt.Errorf("rule %s header %s: %w", r.name, he.name, err)
			}
			ctx.setHeaderOverride(he.name, val)
		}

		dest := r.destination
		if r.destinationProg != nil {
			var err error
			dest, err = evalString(r.destinationProg, ctx)
			if err != nil {
				return dec, fmt.Errorf("rule %s destination_expr: %w", r.name, err)
			}
		}
		if dest != "" {
			ctx.dialed = dest
			dec.Destination = dest
		}

		cid := r.callerID
		if r.callerIDProg != nil {
			var err error
			cid, err = evalString(r.callerIDProg, ctx)
			if err != nil {
				return dec, fmt.Errorf("rule %s caller_id_expr: %w", r.name, err)
			}
		}
		if cid != "" {
			ctx.callerID = cid
			dec.CallerID = cid
		}

		if r.stop {
			break
		}
	}

	if len(ctx.setHeaders) > 0 {
		dec.SetHeaders = ctx.setHeaders
	}
	if len(ctx.removed) > 0 {
		dec.RemoveHeaders = make([]string, 0, len(ctx.removed))
		for k := range ctx.removed {
			dec.RemoveHeaders = append(dec.RemoveHeaders, k)
		}
		sort.Strings(dec.RemoveHeaders)
	}
	return dec, nil
}

func evalString(prog *vm.Program, ctx *Context) (string, error) {
	out, err := expr.Run(prog, ctx)
	if err != nil {
		return "", err
	}
	s, ok := out.(string)
	if !ok {
		return "", fmt.Errorf("expected string, got %T", out)
	}
	return s, nil
}

func defaultSIPReason(code int) string {
	switch code {
	case 100:
		return "Trying"
	case 180:
		return "Ringing"
	case 183:
		return "Session Progress"
	case 200:
		return "OK"
	case 202:
		return "Accepted"
	case 301:
		return "Moved Permanently"
	case 302:
		return "Moved Temporarily"
	case 400:
		return "Bad Request"
	case 401:
		return "Unauthorized"
	case 403:
		return "Forbidden"
	case 404:
		return "Not Found"
	case 405:
		return "Method Not Allowed"
	case 407:
		return "Proxy Authentication Required"
	case 408:
		return "Request Timeout"
	case 480:
		return "Temporarily Unavailable"
	case 481:
		return "Call/Transaction Does Not Exist"
	case 482:
		return "Loop Detected"
	case 486:
		return "Busy Here"
	case 487:
		return "Request Terminated"
	case 488:
		return "Not Acceptable Here"
	case 500:
		return "Internal Server Error"
	case 503:
		return "Service Unavailable"
	case 600:
		return "Busy Everywhere"
	case 603:
		return "Declined"
	case 604:
		return "Does Not Exist Anywhere"
	case 606:
		return "Not Acceptable"
	default:
		return "Error"
	}
}
