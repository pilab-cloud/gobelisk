package pbx

import (
	"context"
	"fmt"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/devopshaven/gobelisk/gen/go/gobelisk/v1"
	"github.com/devopshaven/gobelisk/pkg/config"
	"github.com/devopshaven/gobelisk/pkg/dialplan"
	"github.com/devopshaven/gobelisk/pkg/ivr"
)

func registerMsg(ext string, ua *testUA, server string) string {
	return fmt.Sprintf("REGISTER sip:%s SIP/2.0\r\n"+
		"Via: SIP/2.0/UDP %s;branch=z9hG4bKreg-%s\r\n"+
		"From: <sip:%s@%s>;tag=reg-%s\r\n"+
		"To: <sip:%s@%s>\r\n"+
		"Call-ID: reg-%s\r\n"+
		"CSeq: 1 REGISTER\r\n"+
		"Contact: <sip:%s@%s>\r\n"+
		"Max-Forwards: 70\r\n"+
		"Content-Length: 0\r\n\r\n",
		ext, ua.addr, ext, ext, ua.addr, ext, ext, ua.addr, ext, ext, ua.addr)
}

func aclDialplan(t *testing.T) *dialplan.DialPlan {
	t.Helper()
	dp := dialplan.New()
	if err := dialplan.ApplyConfig(dp, ivr.NewManager(), ""); err != nil {
		t.Fatalf("ApplyConfig: %v", err)
	}
	return dp
}

func TestSourceACLRejectsRegistration(t *testing.T) {
	cfg := config.Default()
	cfg.Security.AllowedNetworks = []string{"10.0.0.0/8"} // loopback is outside

	server := startServer(t, cfg, aclDialplan(t))
	ua := newTestUA(t)
	ua.send(registerMsg("100", ua, "127.0.0.1"), server)
	ua.expect("SIP/2.0 403", 2*time.Second)
}

func TestSourceACLAllowsRegistrationInsideNetwork(t *testing.T) {
	cfg := config.Default()
	cfg.Security.AllowedNetworks = []string{"127.0.0.0/8"}

	server := startServer(t, cfg, aclDialplan(t))
	ua := newTestUA(t)
	ua.register("100", server) // expects 200
}

func TestSourceACLPerExtensionOverride(t *testing.T) {
	cfg := config.Default()
	cfg.Security.AllowedNetworks = []string{"127.0.0.0/8"}
	cfg.Security.ExtensionNetworks = map[string][]string{"100": {"10.0.0.0/8"}}

	server := startServer(t, cfg, aclDialplan(t))
	blocked := newTestUA(t)
	blocked.send(registerMsg("100", blocked, "127.0.0.1"), server)
	blocked.expect("SIP/2.0 403", 2*time.Second)

	allowed := newTestUA(t)
	allowed.register("101", server)
}

func TestSourceACLRejectsInvite(t *testing.T) {
	cfg := config.Default()
	cfg.Security.AllowedNetworks = []string{"127.0.0.0/8"}
	srv, server := startServerWith(t, cfg, aclDialplan(t))

	ua := newTestUA(t)
	ua.register("101", server)
	caller := newTestUA(t)

	// Tighten the ACL after registration via SetConfig: the INVITE must now be refused.
	if _, err := srv.SetConfig(context.Background(), connect.NewRequest(&gobeliskv1.SetConfigRequest{
		Yaml: "security:\n  allowed_networks:\n    - 10.0.0.0/8\n",
	})); err != nil {
		t.Fatalf("SetConfig: %v", err)
	}
	caller.send(invite("acl-call", "100", "101", caller.addr, server), server)
	caller.expect("SIP/2.0 403", 2*time.Second)
	ua.expectNone(200 * time.Millisecond)
}

func TestSourceACLLegacyEmptyAllowsEverything(t *testing.T) {
	cfg := config.Default() // no ACL configured
	server := startServer(t, cfg, aclDialplan(t))

	ua := newTestUA(t)
	ua.register("101", server)
	caller := newTestUA(t)
	caller.send(invite("open-call", "100", "101", caller.addr, server), server)
	caller.expect("100 Trying", 2*time.Second)
}
