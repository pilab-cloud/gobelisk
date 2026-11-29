package pbx

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/devopshaven/gobelisk/gen/go/gobelisk/v1"
	"github.com/devopshaven/gobelisk/pkg/config"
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
