package pbx

import (
	"fmt"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/devopshaven/gobelisk/pkg/config"
	"github.com/devopshaven/gobelisk/pkg/dialplan"
	"github.com/devopshaven/gobelisk/pkg/ivr"
	"github.com/devopshaven/gobelisk/pkg/media"
)

// TestMeetingRoutesToBridgePeer covers GOBELISK-53's SIP leg: a meeting is
// dialed into the configured bridge peer as sip:<meeting>@<peer>, with both
// directions of media flowing through the relay.
func TestMeetingRoutesToBridgePeer(t *testing.T) {
	bridge := newTestUA(t) // the bridge SIP peer, a plain UAS

	cfg := config.Default()
	cfg.MeetingBridgePeer = bridge.addr.String()
	cfg.Media.Relay = true
	cfg.Media.BindIP = "127.0.0.1"
	cfg.Media.PublicIP = "127.0.0.1"

	dp := dialplan.New()
	if err := dialplan.ApplyConfig(dp, ivr.NewManager(), "route 800 -> meeting room1\n"); err != nil {
		t.Fatalf("ApplyConfig: %v", err)
	}
	server := startServer(t, cfg, dp)

	caller := newTestUA(t)
	callerRTP := newTestUA(t)
	bridgeRTP := newTestUA(t)

	caller.send(inviteWithSDP("meeting-call", "100", "800", caller.addr, server, sdpBody("10.0.0.5", 4000)), server)
	caller.expect("100 Trying", 2*time.Second)

	inv := bridge.expect("INVITE", 2*time.Second)
	first := firstLine(inv)
	wantURI := fmt.Sprintf("INVITE sip:room1@%s SIP/2.0", bridge.addr.String())
	if !strings.Contains(first, wantURI) {
		t.Errorf("bridge INVITE request line = %q, want %q", first, wantURI)
	}

	// The bridge answers with its own RTP endpoint.
	answer := sdpBody(bridgeRTP.addr.IP.String(), bridgeRTP.addr.Port)
	bridge.send(respondWithSDP(inv, 200, "room1", bridge, answer), server)
	ok200 := caller.expect("SIP/2.0 200", 2*time.Second)

	// Both legs must be pointed at the relay.
	callerRelay, ok := media.AudioEndpoint(bodyOf(ok200))
	if !ok {
		t.Fatalf("caller got no relay SDP:\n%s", ok200)
	}
	bridgeRelay, ok := media.AudioEndpoint(bodyOf(inv))
	if !ok {
		t.Fatalf("bridge got no relay SDP:\n%s", inv)
	}

	callerRTP.send(string(rtpPacket(0, []byte{0xff, 0x7f})), &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: callerRelay.Port})
	if got := bridgeRTP.recv(time.Second); got == "" {
		t.Fatal("bridge received no audio from the caller")
	}
	bridgeRTP.send(string(rtpPacket(0, []byte{0x7f, 0xff})), &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: bridgeRelay.Port})
	if got := callerRTP.recv(time.Second); got == "" {
		t.Fatal("caller received no audio from the bridge")
	}
}
