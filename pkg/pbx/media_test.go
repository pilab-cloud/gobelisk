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

func sdpBody(host string, port int) string {
	return fmt.Sprintf("v=0\r\n"+
		"o=- 1 1 IN IP4 %s\r\n"+
		"s=-\r\n"+
		"c=IN IP4 %s\r\n"+
		"t=0 0\r\n"+
		"m=audio %d RTP/AVP 0 8\r\n"+
		"a=rtpmap:0 PCMU/8000\r\n"+
		"a=rtpmap:8 PCMA/8000\r\n"+
		"a=sendrecv\r\n", host, host, port)
}

func inviteWithSDP(callID, fromExt, toExt string, caller *net.UDPAddr, server *net.UDPAddr, body string) string {
	return fmt.Sprintf("INVITE sip:%s@%s SIP/2.0\r\n"+
		"Via: SIP/2.0/UDP %s;branch=z9hG4bK-%s\r\n"+
		"From: <sip:%s@%s>;tag=from-%s\r\n"+
		"To: <sip:%s@%s>\r\n"+
		"Call-ID: %s\r\n"+
		"CSeq: 1 INVITE\r\n"+
		"Contact: <sip:%s@%s>\r\n"+
		"Content-Type: application/sdp\r\n"+
		"Max-Forwards: 70\r\n"+
		"Content-Length: %d\r\n\r\n%s",
		toExt, server, caller, callID, fromExt, caller, callID, toExt, server, callID,
		fromExt, caller, len(body), body)
}

func respondWithSDP(req string, code int, ext string, ua *testUA, body string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "SIP/2.0 %d OK\r\n", code)
	fmt.Fprintf(&b, "Via: %s\r\n", headerValue(req, "Via"))
	fmt.Fprintf(&b, "From: %s\r\n", headerValue(req, "From"))
	to := headerValue(req, "To")
	if !strings.Contains(to, "tag=") {
		to += ";tag=callee"
	}
	fmt.Fprintf(&b, "To: %s\r\n", to)
	fmt.Fprintf(&b, "Call-ID: %s\r\n", headerValue(req, "Call-ID"))
	fmt.Fprintf(&b, "CSeq: %s\r\n", headerValue(req, "CSeq"))
	fmt.Fprintf(&b, "Contact: <sip:%s@%s>\r\n", ext, ua.addr)
	b.WriteString("Content-Type: application/sdp\r\n")
	fmt.Fprintf(&b, "Content-Length: %d\r\n\r\n", len(body))
	b.WriteString(body)
	return b.String()
}

// TestMediaRelayRewritesSDPAndRelaysRTP proves the SIP-to-SFU media path:
// both legs are told to send RTP to the relay, and packets are forwarded
// both ways (GOBELISK-52).
func TestMediaRelayRewritesSDPAndRelaysRTP(t *testing.T) {
	cfg := config.Default()
	cfg.Media.Relay = true
	cfg.Media.BindIP = "127.0.0.1"
	cfg.Media.PublicIP = "127.0.0.1"
	cfg.Features.RingTimeoutSeconds = 2

	dp := dialplan.New()
	if err := dialplan.ApplyConfig(dp, ivr.NewManager(), ""); err != nil {
		t.Fatalf("ApplyConfig: %v", err)
	}
	server := startServer(t, cfg, dp)

	ua102 := newTestUA(t)
	ua102.register("102", server)
	caller := newTestUA(t)

	// The callee owns an RTP socket whose address it puts in its answer.
	calleeRTP := newTestUA(t)
	callerRTP := newTestUA(t)

	caller.send(inviteWithSDP("relay-call", "100", "102", caller.addr, server, sdpBody("10.0.0.5", 4000)), server)
	caller.expect("100 Trying", 2*time.Second)
	inv := ua102.expect("INVITE", 2*time.Second)

	// The callee's SDP must now point at the relay, not at the caller.
	relayForCallee, ok := media.AudioEndpoint(bodyOf(inv))
	if !ok {
		t.Fatalf("INVITE has no audio SDP:\n%s", inv)
	}
	if !relayForCallee.IP.Equal(net.IPv4(127, 0, 0, 1)) {
		t.Errorf("callee SDP address = %v, want the relay", relayForCallee.IP)
	}
	if relayForCallee.Port == 4000 {
		t.Errorf("callee SDP still carries the caller's RTP port")
	}

	// The callee answers with its own media endpoint.
	ua102.send(respondWithSDP(inv, 200, "102", ua102, sdpBody(calleeRTP.addr.IP.String(), calleeRTP.addr.Port)), server)
	ok200 := caller.expect("SIP/2.0 200", 2*time.Second)

	relayForCaller, ok := media.AudioEndpoint(bodyOf(ok200))
	if !ok {
		t.Fatalf("200 OK has no audio SDP:\n%s", ok200)
	}
	if !relayForCaller.IP.Equal(net.IPv4(127, 0, 0, 1)) {
		t.Errorf("caller SDP address = %v, want the relay", relayForCaller.IP)
	}
	if relayForCaller.Port == calleeRTP.addr.Port || relayForCaller.Port == relayForCallee.Port {
		t.Errorf("caller SDP port = %d, want its own relay port", relayForCaller.Port)
	}

	// RTP from the caller reaches the callee's RTP socket.
	callerRTP.send("rtp-from-caller", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: relayForCaller.Port})
	if got := calleeRTP.recv(time.Second); got != "rtp-from-caller" {
		t.Errorf("callee received %q, want rtp-from-caller", got)
	}

	// And the other way.
	calleeRTP.send("rtp-from-callee", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: relayForCallee.Port})
	if got := callerRTP.recv(time.Second); got != "rtp-from-callee" {
		t.Errorf("caller received %q, want rtp-from-callee", got)
	}
}

func bodyOf(msg string) string {
	if i := strings.Index(msg, "\r\n\r\n"); i >= 0 {
		return msg[i+4:]
	}
	return ""
}
