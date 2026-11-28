package pbx

import (
	"strings"
	"testing"
	"time"

	"github.com/devopshaven/gobelisk/pkg/config"
	"github.com/devopshaven/gobelisk/pkg/dialplan"
	"github.com/devopshaven/gobelisk/pkg/ivr"
)

func queueDialplan(t *testing.T) *dialplan.DialPlan {
	t.Helper()
	dp := dialplan.New()
	if err := dialplan.ApplyConfig(dp, ivr.NewManager(), "route 700 -> queue support\n"); err != nil {
		t.Fatalf("ApplyConfig: %v", err)
	}
	return dp
}

func TestQueueRingsAvailableAgent(t *testing.T) {
	cfg := config.Default()
	cfg.Features.RingTimeoutSeconds = 2
	cfg.Queues = []config.QueueConfig{{
		Name:     "support",
		Members:  []string{"101", "102"},
		Strategy: "round-robin",
	}}

	server := startServer(t, cfg, queueDialplan(t))
	ua101 := newTestUA(t)
	ua101.register("101", server)
	ua102 := newTestUA(t)
	ua102.register("102", server)

	caller := newTestUA(t)
	caller.send(invite("queue-call", "100", "700", caller.addr, server), server)
	caller.expect("100 Trying", 2*time.Second)

	// Round-robin rings one agent at a time.
	inv := ua101.expect("INVITE", 2*time.Second)
	ua102.expectNone(200 * time.Millisecond)
	ua101.send(respond(inv, 200, "OK", "101", ua101), server)
	caller.expect("SIP/2.0 200", 2*time.Second)

	caller.send(ackOrBye("BYE", "queue-call", "100", "101", caller.addr, server, 2), server)
	caller.expect("SIP/2.0 200", 2*time.Second)
}

func TestQueueRingsNextAgentAfterNoAnswer(t *testing.T) {
	cfg := config.Default()
	cfg.Features.RingTimeoutSeconds = 1
	cfg.Queues = []config.QueueConfig{{
		Name:     "support",
		Members:  []string{"101", "102"},
		Strategy: "round-robin",
	}}

	server := startServer(t, cfg, queueDialplan(t))
	ua101 := newTestUA(t)
	ua101.register("101", server)
	ua102 := newTestUA(t)
	ua102.register("102", server)

	caller := newTestUA(t)
	caller.send(invite("queue-noanswer", "100", "700", caller.addr, server), server)
	caller.expect("100 Trying", 2*time.Second)

	inv101 := ua101.expect("INVITE", 2*time.Second)
	ua101.send(respond(inv101, 486, "Busy Here", "101", ua101), server)

	inv102 := ua102.expect("INVITE", 3*time.Second)
	ua102.send(respond(inv102, 200, "OK", "102", ua102), server)
	caller.expect("SIP/2.0 200", 3*time.Second)
}

func TestQueueOverflowsWhenWaitExpires(t *testing.T) {
	cfg := config.Default()
	cfg.Features.RingTimeoutSeconds = 1
	cfg.Queues = []config.QueueConfig{{
		Name:           "support",
		Members:        []string{"101"},
		Strategy:       "round-robin",
		MaxWaitSeconds: 1,
		RetrySeconds:   1,
		Overflow:       "500",
	}}

	server := startServer(t, cfg, queueDialplan(t))
	caller := newTestUA(t)
	caller.send(invite("queue-overflow", "100", "700", caller.addr, server), server)
	caller.expect("100 Trying", 2*time.Second)

	msg := caller.expect("SIP/2.0 302", 4*time.Second)
	if !strings.Contains(msg, "Contact: <sip:500@") {
		t.Errorf("302 has no overflow Contact:\n%s", msg)
	}
}

func TestQueueWithoutOverflowRejects(t *testing.T) {
	cfg := config.Default()
	cfg.Queues = []config.QueueConfig{{
		Name:           "support",
		Members:        []string{"101"},
		MaxWaitSeconds: 1,
		RetrySeconds:   1,
	}}

	server := startServer(t, cfg, queueDialplan(t))
	caller := newTestUA(t)
	caller.send(invite("queue-reject", "100", "700", caller.addr, server), server)
	caller.expect("100 Trying", 2*time.Second)
	caller.expect("480", 4*time.Second)
}

func TestQueueUnknownIsNotFound(t *testing.T) {
	cfg := config.Default() // no queues configured
	server := startServer(t, cfg, queueDialplan(t))
	caller := newTestUA(t)
	caller.send(invite("queue-missing", "100", "700", caller.addr, server), server)
	caller.expect("404", 2*time.Second)
}
