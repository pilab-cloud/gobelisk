package pbx

import (
	"encoding/binary"
	"fmt"
	"net"
	"os"
	"path/filepath"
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

// TestMediaRelayTranscodesCallerCodec covers GOBELISK-53: when the callee
// answers with a different G.711 codec than the caller keeps sending, the
// relay transcodes instead of passing a codec the far end cannot decode.
func TestMediaRelayTranscodesCallerCodec(t *testing.T) {
	cfg := config.Default()
	cfg.Media.Relay = true
	cfg.Media.BindIP = "127.0.0.1"
	cfg.Media.PublicIP = "127.0.0.1"

	dp := dialplan.New()
	if err := dialplan.ApplyConfig(dp, ivr.NewManager(), ""); err != nil {
		t.Fatalf("ApplyConfig: %v", err)
	}
	server := startServer(t, cfg, dp)

	ua102 := newTestUA(t)
	ua102.register("102", server)
	caller := newTestUA(t)
	calleeRTP := newTestUA(t)

	caller.send(inviteWithSDP("transcode-call", "100", "102", caller.addr, server, sdpBody("10.0.0.5", 4000)), server)
	caller.expect("100 Trying", 2*time.Second)
	inv := ua102.expect("INVITE", 2*time.Second)

	// The callee only speaks PCMA (payload type 8).
	answer := fmt.Sprintf("v=0\r\nc=IN IP4 %s\r\nm=audio %d RTP/AVP 8\r\na=rtpmap:8 PCMA/8000\r\n",
		calleeRTP.addr.IP.String(), calleeRTP.addr.Port)
	ua102.send(respondWithSDP(inv, 200, "102", ua102, answer), server)
	ok200 := caller.expect("SIP/2.0 200", 2*time.Second)

	callerRelay, ok := media.AudioEndpoint(bodyOf(ok200))
	if !ok {
		t.Fatalf("no relay SDP for caller:\n%s", ok200)
	}
	calleeRelay, ok := media.AudioEndpoint(bodyOf(inv))
	if !ok {
		t.Fatalf("no relay SDP for callee:\n%s", inv)
	}

	// The caller keeps sending PCMU (its first offered codec).
	callerRTP := newTestUA(t)
	payload := []byte{0xff, 0x7f, 0x00}
	callerRTP.send(string(rtpPacket(0, payload)), &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: callerRelay.Port})
	got := calleeRTP.recv(time.Second)
	if got == "" {
		t.Fatal("callee received nothing")
	}
	p, ok := media.ParseRTP([]byte(got))
	if !ok {
		t.Fatal("callee packet is not RTP")
	}
	if p.PayloadType != 8 {
		t.Errorf("payload type = %d, want 8", p.PayloadType)
	}
	want, _ := media.Transcode(media.CodecPCMU, media.CodecPCMA, payload)
	if string(p.Payload) != string(want) {
		t.Errorf("payload = %v, want %v", p.Payload, want)
	}
	_ = calleeRelay
}

func rtpPacket(pt uint8, payload []byte) []byte {
	h := make([]byte, 12)
	h[0] = 0x80
	h[1] = pt
	binary.BigEndian.PutUint16(h[2:], 1)
	binary.BigEndian.PutUint32(h[4:], 160)
	binary.BigEndian.PutUint32(h[8:], 0x11223344)
	return append(h, payload...)
}

// TestMediaRelayRecordsCallAudio covers GOBELISK-48: with recording on, a
// relayed call leaves a WAV per direction, finalised when the call ends.
func TestMediaRelayRecordsCallAudio(t *testing.T) {
	dir := t.TempDir()
	cfg := config.Default()
	cfg.Media.Relay = true
	cfg.Media.BindIP = "127.0.0.1"
	cfg.Media.PublicIP = "127.0.0.1"
	cfg.Recording.Enabled = true
	cfg.Recording.Dir = dir

	dp := dialplan.New()
	if err := dialplan.ApplyConfig(dp, ivr.NewManager(), ""); err != nil {
		t.Fatalf("ApplyConfig: %v", err)
	}
	server := startServer(t, cfg, dp)

	ua102 := newTestUA(t)
	ua102.register("102", server)
	caller := newTestUA(t)
	callerRTP := newTestUA(t)
	calleeRTP := newTestUA(t)

	caller.send(inviteWithSDP("rec-call", "100", "102", caller.addr, server, sdpBody("10.0.0.5", 4000)), server)
	caller.expect("100 Trying", 2*time.Second)
	inv := ua102.expect("INVITE", 2*time.Second)

	answer := sdpBody(calleeRTP.addr.IP.String(), calleeRTP.addr.Port)
	ua102.send(respondWithSDP(inv, 200, "102", ua102, answer), server)
	ok200 := caller.expect("SIP/2.0 200", 2*time.Second)

	callerRelay, ok := media.AudioEndpoint(bodyOf(ok200))
	if !ok {
		t.Fatalf("no relay SDP for caller:\n%s", ok200)
	}
	calleeRelay, ok := media.AudioEndpoint(bodyOf(inv))
	if !ok {
		t.Fatalf("no relay SDP for callee:\n%s", inv)
	}

	// A little audio in both directions (20 ms of speech-ish samples).
	callerRTP.send(string(rtpPacket(0, make([]byte, 160))), &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: callerRelay.Port})
	calleeRTP.recv(time.Second)
	calleeRTP.send(string(rtpPacket(0, make([]byte, 160))), &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: calleeRelay.Port})
	callerRTP.recv(time.Second)

	// Hang up so the recorder is closed and the WAV headers are patched.
	caller.send(ackOrBye("BYE", "rec-call", "100", "102", caller.addr, server, 2), server)
	caller.expect("SIP/2.0 200", 2*time.Second)
	ua102.expect("BYE", 2*time.Second)

	// Wait until the recorder is closed: the header's data size is only
	// patched then.
	aPath := filepath.Join(dir, "rec-call-a.wav")
	var data []byte
	deadline := time.Now().Add(3 * time.Second)
	for {
		raw, err := os.ReadFile(aPath)
		if err == nil && len(raw) > 44 && binary.LittleEndian.Uint32(raw[40:]) == uint32(len(raw)-44) {
			data = raw
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("recording file was not finalised")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if got := binary.LittleEndian.Uint32(data[40:]); got != uint32(len(data)-44) {
		t.Errorf("data size = %d, want %d", got, len(data)-44)
	}
	if got := binary.LittleEndian.Uint32(data[40:]) / 2; got < 160 {
		t.Errorf("recorded samples = %d, want at least 160", got)
	}
}
