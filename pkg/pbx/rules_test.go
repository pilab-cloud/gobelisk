package pbx

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/devopshaven/gobelisk/gen/go/gobelisk/v1"
	"github.com/devopshaven/gobelisk/pkg/config"
	"github.com/devopshaven/gobelisk/pkg/dialplan"
	"github.com/devopshaven/gobelisk/pkg/ivr"
)

func inviteWithHeaders(callID, fromExt, toExt string, caller, server fmt.Stringer, headers map[string]string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "INVITE sip:%s@%s SIP/2.0\r\n", toExt, server)
	fmt.Fprintf(&b, "Via: SIP/2.0/UDP %s;branch=z9hG4bK-%s\r\n", caller, callID)
	fmt.Fprintf(&b, "From: <sip:%s@%s>;tag=from-%s\r\n", fromExt, caller, callID)
	fmt.Fprintf(&b, "To: <sip:%s@%s>\r\n", toExt, server)
	fmt.Fprintf(&b, "Call-ID: %s\r\n", callID)
	fmt.Fprintf(&b, "CSeq: 1 INVITE\r\n")
	fmt.Fprintf(&b, "Contact: <sip:%s@%s>\r\n", fromExt, caller)
	for k, v := range headers {
		fmt.Fprintf(&b, "%s: %s\r\n", k, v)
	}
	b.WriteString("Max-Forwards: 70\r\n")
	b.WriteString("Content-Length: 0\r\n\r\n")
	return b.String()
}

func TestRulesOnRequestBlocksScanner(t *testing.T) {
	cfg := config.Default()
	cfg.Rules.OnRequest = []config.RuleConfig{{
		Name: "block-scanner",
		When: `Header("User-Agent") contains "friendly-scanner"`,
		Reply: &config.RuleReply{
			Code:   403,
			Reason: "Forbidden",
		},
	}}

	server := startServer(t, cfg, aclDialplan(t))
	callee := newTestUA(t)
	callee.register("100", server)

	scanner := newTestUA(t)
	scanner.send(inviteWithHeaders("scan-1", "999", "100", scanner.addr, server, map[string]string{
		"User-Agent": "friendly-scanner",
	}), server)

	scanner.expect("SIP/2.0 403 Forbidden", 2*time.Second)
	callee.expectNone(200 * time.Millisecond)
}

func TestRulesOnRegisterPolicy(t *testing.T) {
	cfg := config.Default()
	cfg.Rules.OnRegister = []config.RuleConfig{{
		Name: "block-ext-999",
		When: `Dialed() == "999"`,
		Reply: &config.RuleReply{
			Code:   403,
			Reason: "Forbidden",
		},
	}}

	server := startServer(t, cfg, aclDialplan(t))

	blocked := newTestUA(t)
	blocked.send(registerMsg("999", blocked, "127.0.0.1"), server)
	blocked.expect("SIP/2.0 403 Forbidden", 2*time.Second)

	allowed := newTestUA(t)
	allowed.register("100", server)
}

func TestRulesOnRouteRewriteHeadersCallerIDAndDestination(t *testing.T) {
	cfg := config.Default()
	cfg.Rules.OnRequest = []config.RuleConfig{{
		Name:       "tag-edge",
		When:       `Method() == "INVITE"`,
		SetHeaders: map[string]string{"X-Edge": "bud1"},
	}}
	cfg.Rules.OnRoute = []config.RuleConfig{{
		Name:           "vip-override",
		When:           `Dialed() == "500" && Header("X-Edge") == "bud1" && Header("X-VIP") == "true"`,
		CallerIDExpr:   `"VIP-" + FromUser()`,
		Destination:    "100",
		SetHeaders:     map[string]string{"Alert-Info": "<http://pbx.local/vip.wav>"},
		SetHeaderExprs: map[string]string{"X-Orig-Dialed": `TargetUser()`},
		RemoveHeaders:  []string{"X-VIP"},
	}}

	server := startServer(t, cfg, aclDialplan(t))
	callee := newTestUA(t)
	callee.register("100", server)

	caller := newTestUA(t)
	caller.send(inviteWithHeaders("vip-1", "300", "500", caller.addr, server, map[string]string{
		"X-VIP": "true",
	}), server)

	caller.expect("100 Trying", 2*time.Second)
	inv := callee.expect("INVITE sip:100@", 2*time.Second)

	if from := headerValue(inv, "From"); !strings.Contains(from, "sip:VIP-300@") {
		t.Errorf("From = %q, want VIP-300", from)
	}
	if ai := headerValue(inv, "Alert-Info"); ai != "<http://pbx.local/vip.wav>" {
		t.Errorf("Alert-Info = %q", ai)
	}
	if edge := headerValue(inv, "X-Edge"); edge != "bud1" {
		t.Errorf("X-Edge = %q, want bud1", edge)
	}
	if orig := headerValue(inv, "X-Orig-Dialed"); orig != "500" {
		t.Errorf("X-Orig-Dialed = %q, want 500", orig)
	}
	if vip := headerValue(inv, "X-VIP"); vip != "" {
		t.Errorf("X-VIP should have been removed, got %q", vip)
	}

	callee.send(respond(inv, 200, "OK", "100", callee), server)
	caller.expect("SIP/2.0 200", 2*time.Second)
}

func TestRulesOnRouteRedirectAndStateChecks(t *testing.T) {
	cfg := config.Default()
	cfg.Features.DNDExtensions = []string{"200"}
	cfg.Rules.OnRoute = []config.RuleConfig{{
		Name: "dnd-redirect",
		When: `Dialed() == "200" && IsDND("200")`,
		Reply: &config.RuleReply{
			Code:    302,
			Reason:  "Moved Temporarily",
			Headers: map[string]string{"Contact": "<sip:voicemail@127.0.0.1>"},
		},
	}}

	server := startServer(t, cfg, aclDialplan(t))
	caller := newTestUA(t)
	caller.send(invite("redir-1", "100", "200", caller.addr, server), server)

	resp := caller.expect("SIP/2.0 302 Moved Temporarily", 2*time.Second)
	if c := headerValue(resp, "Contact"); c != "<sip:voicemail@127.0.0.1>" {
		t.Errorf("302 Contact = %q, want voicemail contact", c)
	}
}

func TestRulesPropagateHeadersToRingGroup(t *testing.T) {
	cfg := config.Default()
	cfg.Rules.OnRoute = []config.RuleConfig{{
		Name:       "tag-sales",
		When:       `Dialed() == "700"`,
		SetHeaders: map[string]string{"X-Department": "sales"},
	}}

	dp := ringGroupDialplan(t, "ringgroup 700 -> 100\n")
	server := startServer(t, cfg, dp)

	member := newTestUA(t)
	member.register("100", server)

	caller := newTestUA(t)
	caller.send(invite("rg-rule-1", "300", "700", caller.addr, server), server)

	inv := member.expect("INVITE sip:100@", 2*time.Second)
	if dept := headerValue(inv, "X-Department"); dept != "sales" {
		t.Errorf("ring group INVITE X-Department = %q, want sales", dept)
	}
}

func TestRulesHotReloadViaSetConfig(t *testing.T) {
	cfg := config.Default()
	dp := aclDialplan(t)
	srv, serverAddr := startServerWith(t, cfg, dp)

	caller := newTestUA(t)
	callee := newTestUA(t)
	callee.register("100", serverAddr)

	// Invalid rule config must be rejected without clobbering the running server.
	_, err := srv.SetConfig(context.Background(), connect.NewRequest(&gobeliskv1.SetConfigRequest{
		Yaml: "rules:\n  on_request:\n    - name: bad\n      when: 'UnknownFunc()'\n",
	}))
	if err == nil {
		t.Fatal("SetConfig with invalid rule succeeded, want error")
	}

	// Valid rule config activates immediately without restart.
	_, err = srv.SetConfig(context.Background(), connect.NewRequest(&gobeliskv1.SetConfigRequest{
		Yaml: "rules:\n  on_request:\n    - name: block-ua\n      when: 'Header(\"User-Agent\") == \"bad-bot\"'\n      reply:\n        code: 403\n",
	}))
	if err != nil {
		t.Fatalf("SetConfig valid: %v", err)
	}

	caller.send(inviteWithHeaders("reload-1", "101", "100", caller.addr, serverAddr, map[string]string{
		"User-Agent": "bad-bot",
	}), serverAddr)
	caller.expect("SIP/2.0 403 Forbidden", 2*time.Second)
	callee.expectNone(200 * time.Millisecond)
}

func TestRulesOnResponseAndOnCallEndWebhookAndNamedDialplan(t *testing.T) {
	hookCh := make(chan string, 1)
	hookSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		hookCh <- string(b)
		w.WriteHeader(http.StatusOK)
	}))
	defer hookSrv.Close()

	cfg := config.Default()
	cfg.Rules.Named = map[string]config.RuleConfig{
		"vip_check": {
			When:         `FromUser() == "300"`,
			CallerID:     "VIP-300",
			SetHeaders:   map[string]string{"X-Named": "yes"},
			Destination:  "100",
		},
	}
	cfg.Rules.OnResponse = []config.RuleConfig{
		{
			Name:       "tag-200",
			When:       `IsSuccess() && StatusCode() == 200`,
			SetHeaders: map[string]string{"X-Relayed-By": "gobelisk"},
		},
		{
			Name: "mask-503",
			When: `StatusCode() == 503`,
			Reply: &config.RuleReply{
				Code:   480,
				Reason: "Temporarily Unavailable",
			},
		},
	}
	cfg.Rules.OnCallEnd = []config.RuleConfig{{
		Name: "cdr-webhook",
		When: `Answered()`,
		Webhook: &config.RuleWebhook{
			URL:      hookSrv.URL,
			BodyExpr: `CallID() + ":" + FromUser() + ":" + Dialed() + "->" + Extension()`,
		},
	}}

	dp := dialplan.New()
	if err := dialplan.ApplyConfig(dp, ivr.NewManager(), "route 800 -> rule vip_check\n"); err != nil {
		t.Fatalf("ApplyConfig: %v", err)
	}

	server := startServer(t, cfg, dp)
	callee := newTestUA(t)
	callee.register("100", server)
	calleeBusy := newTestUA(t)
	calleeBusy.register("102", server)

	// 1. Named dialplan rule routes 800 -> 100, rewrites From, sets X-Named,
	//    on_response tags 200 OK with X-Relayed-By, and BYE fires webhook.
	caller := newTestUA(t)
	caller.send(invite("named-1", "300", "800", caller.addr, server), server)
	caller.expect("100 Trying", 2*time.Second)

	inv := callee.expect("INVITE sip:100@", 2*time.Second)
	if headerValue(inv, "X-Named") != "yes" {
		t.Errorf("X-Named = %q, want yes", headerValue(inv, "X-Named"))
	}
	if !strings.Contains(headerValue(inv, "From"), "sip:VIP-300@") {
		t.Errorf("From = %q, want VIP-300", headerValue(inv, "From"))
	}

	callee.send(respond(inv, 200, "OK", "100", callee), server)
	okResp := caller.expect("SIP/2.0 200", 2*time.Second)
	if headerValue(okResp, "X-Relayed-By") != "gobelisk" {
		t.Errorf("200 X-Relayed-By = %q, want gobelisk", headerValue(okResp, "X-Relayed-By"))
	}

	caller.send(ackOrBye("BYE", "named-1", "300", "100", caller.addr, server, 2), server)
	caller.expect("SIP/2.0 200", 2*time.Second)

	select {
	case body := <-hookCh:
		if body != "named-1:300:800->100" {
			t.Errorf("webhook body = %q, want named-1:300:800->100", body)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("on_call_end webhook did not arrive")
	}

	// 2. on_response rewrites callee 503 into 480.
	caller2 := newTestUA(t)
	caller2.send(invite("mask-1", "301", "102", caller2.addr, server), server)
	inv2 := calleeBusy.expect("INVITE sip:102@", 2*time.Second)
	calleeBusy.send(respond(inv2, 503, "Service Unavailable", "102", calleeBusy), server)
	caller2.expect("SIP/2.0 480 Temporarily Unavailable", 2*time.Second)
}
