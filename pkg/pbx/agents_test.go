package pbx

import (
	"context"
	"net"
	"testing"
	"time"

	"connectrpc.com/connect"

	"github.com/devopshaven/gobelisk/gen/go/gobelisk/v1"
	"github.com/devopshaven/gobelisk/pkg/config"
)

func queueCfg(members []string) *config.Config {
	cfg := config.Default()
	cfg.Features.RingTimeoutSeconds = 2
	cfg.Queues = []config.QueueConfig{{
		Name:           "support",
		Members:        members,
		Strategy:       "round-robin",
		MaxWaitSeconds: 1,
		RetrySeconds:   1,
	}}
	return cfg
}

// dialCode sends a feature-code INVITE from a registered extension and waits
// for its answer.
func dialCode(t *testing.T, ua *testUA, ext, code string, server *net.UDPAddr) {
	t.Helper()
	callID := "code-" + code + "-" + ext
	ua.send(invite(callID, ext, code, ua.addr, server), server)
	ua.expect("SIP/2.0 200", 2*time.Second)
}

func TestAgentLoginLogoutControlsQueueMembership(t *testing.T) {
	cfg := queueCfg([]string{"101"})
	server := startServer(t, cfg, queueDialplan(t))

	ua := newTestUA(t)
	ua.register("101", server)
	caller := newTestUA(t)

	// Available by default: the first call reaches the agent.
	caller.send(invite("agent-default", "100", "700", caller.addr, server), server)
	caller.expect("100 Trying", 2*time.Second)
	inv := ua.expect("INVITE", 2*time.Second)
	ua.send(respond(inv, 486, "Busy Here", "101", ua), server)
	caller.expect("480", 3*time.Second)

	// Log out: the queue can no longer reach the agent.
	dialCode(t, ua, "101", "*82", server)
	caller.send(invite("agent-loggedout", "100", "700", caller.addr, server), server)
	caller.expect("100 Trying", 2*time.Second)
	ua.expectNone(300 * time.Millisecond)
	caller.expect("480", 3*time.Second)

	// Log back in: calls flow again.
	dialCode(t, ua, "101", "*81", server)
	caller2 := newTestUA(t)
	caller2.send(invite("agent-loggedin", "100", "700", caller2.addr, server), server)
	caller2.expect("100 Trying", 2*time.Second)
	ua.expect("INVITE", 2*time.Second)
}

func TestAgentWrapUpKeepsAgentOutOfRotation(t *testing.T) {
	cfg := queueCfg([]string{"101"})
	cfg.Queues[0].WrapUpSeconds = 1
	cfg.Queues[0].MaxWaitSeconds = 3
	server := startServer(t, cfg, queueDialplan(t))

	ua := newTestUA(t)
	ua.register("101", server)

	caller := newTestUA(t)
	caller.send(invite("wrap-first", "100", "700", caller.addr, server), server)
	caller.expect("100 Trying", 2*time.Second)
	inv := ua.expect("INVITE", 2*time.Second)
	ua.send(respond(inv, 200, "OK", "101", ua), server)
	caller.expect("SIP/2.0 200", 2*time.Second)
	caller.send(ackOrBye("BYE", "wrap-first", "100", "101", caller.addr, server, 2), server)
	caller.expect("SIP/2.0 200", 2*time.Second)
	ua.expect("BYE", 2*time.Second)

	// Immediately after the call the agent is in wrap-up.
	caller2 := newTestUA(t)
	caller2.send(invite("wrap-second", "100", "700", caller2.addr, server), server)
	caller2.expect("100 Trying", 2*time.Second)
	ua.expectNone(300 * time.Millisecond)

	// After the wrap-up period the agent is reachable again.
	inv2 := ua.expect("INVITE", 3*time.Second)
	ua.send(respond(inv2, 200, "OK", "101", ua), server)
	caller2.expect("SIP/2.0 200", 3*time.Second)
}

func TestQueueStatsCountOutcomes(t *testing.T) {
	cfg := queueCfg([]string{"101"})
	srv, server := startServerWith(t, cfg, queueDialplan(t))

	ua := newTestUA(t)
	ua.register("101", server)

	// One answered call.
	caller := newTestUA(t)
	caller.send(invite("stats-answered", "100", "700", caller.addr, server), server)
	caller.expect("100 Trying", 2*time.Second)
	inv := ua.expect("INVITE", 2*time.Second)
	ua.send(respond(inv, 200, "OK", "101", ua), server)
	caller.expect("SIP/2.0 200", 2*time.Second)
	caller.send(ackOrBye("BYE", "stats-answered", "100", "101", caller.addr, server, 2), server)
	caller.expect("SIP/2.0 200", 2*time.Second)
	waitNoCall(t, srv, "stats-answered")

	// One abandoned call: the agent logs out so it never answers.
	dialCode(t, ua, "101", "*82", server)
	caller2 := newTestUA(t)
	caller2.send(invite("stats-abandoned", "100", "700", caller2.addr, server), server)
	caller2.expect("100 Trying", 2*time.Second)
	caller2.send(ackOrBye("CANCEL", "stats-abandoned", "100", "700", caller2.addr, server, 1), server)
	caller2.expect("SIP/2.0 200", 2*time.Second)
	waitNoCall(t, srv, "stats-abandoned")

	resp, err := srv.ListQueueStats(context.Background(), connect.NewRequest(&gobeliskv1.ListQueueStatsRequest{}))
	if err != nil {
		t.Fatalf("ListQueueStats: %v", err)
	}
	var stats *gobeliskv1.QueueStats
	for _, q := range resp.Msg.Queues {
		if q.Name == "support" {
			stats = q
		}
	}
	if stats == nil {
		t.Fatalf("support stats missing: %v", resp.Msg.Queues)
	}
	if stats.Offered != 2 {
		t.Errorf("offered = %d, want 2", stats.Offered)
	}
	if stats.Answered != 1 {
		t.Errorf("answered = %d, want 1", stats.Answered)
	}
	if stats.Abandoned != 1 {
		t.Errorf("abandoned = %d, want 1", stats.Abandoned)
	}
	if stats.ServiceLevel < 0.49 || stats.ServiceLevel > 0.51 {
		t.Errorf("service_level = %v, want 0.5", stats.ServiceLevel)
	}
}
