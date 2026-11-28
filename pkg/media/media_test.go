package media

import (
	"net"
	"strings"
	"testing"
	"time"

	"github.com/devopshaven/gobelisk/pkg/sip/sdp"
)

const offerSDP = "v=0\r\n" +
	"o=- 1 1 IN IP4 10.0.0.5\r\n" +
	"s=-\r\n" +
	"c=IN IP4 10.0.0.5\r\n" +
	"t=0 0\r\n" +
	"m=audio 4000 RTP/AVP 0 8 101\r\n" +
	"a=rtpmap:0 PCMU/8000\r\n" +
	"a=rtpmap:8 PCMA/8000\r\n" +
	"a=rtpmap:101 telephone-event/8000\r\n" +
	"a=rtcp:4001 IN IP4 10.0.0.5\r\n" +
	"m=video 5000 RTP/AVP 96\r\n" +
	"a=rtpmap:96 VP8/90000\r\n"

func TestRewriteAudioAddrPointsAudioAtRelay(t *testing.T) {
	out, err := RewriteAudioAddr(offerSDP, "192.0.2.10", 12000)
	if err != nil {
		t.Fatalf("RewriteAudioAddr: %v", err)
	}
	if !strings.Contains(out, "m=audio 12000 RTP/AVP 0 8 101") {
		t.Errorf("audio port not rewritten:\n%s", out)
	}
	if !strings.Contains(out, "c=IN IP4 192.0.2.10") {
		t.Errorf("connection not rewritten:\n%s", out)
	}
	if strings.Contains(out, "a=rtcp:") {
		t.Errorf("rtcp attribute should be dropped:\n%s", out)
	}
	// Video keeps its original destination even though the session-level
	// connection was rewritten.
	if !strings.Contains(out, "m=video 5000 RTP/AVP 96") {
		t.Errorf("video stream changed:\n%s", out)
	}
	desc, err := sdp.UnmarshalSDP(strings.ReplaceAll(out, "\r\n", "\n"))
	if err != nil {
		t.Fatalf("reparse: %v", err)
	}
	if len(desc.MediaDescriptions) != 2 {
		t.Fatalf("media descriptions = %d", len(desc.MediaDescriptions))
	}
	if desc.MediaDescriptions[1].Connection != "IN IP4 10.0.0.5" {
		t.Errorf("video connection = %q, want original address", desc.MediaDescriptions[1].Connection)
	}
	if !strings.Contains(out, "\r\n") {
		t.Error("CRLF line endings were not preserved")
	}
}

func TestAudioEndpoint(t *testing.T) {
	addr, ok := AudioEndpoint(offerSDP)
	if !ok {
		t.Fatal("AudioEndpoint = false")
	}
	if addr.Port != 4000 || !addr.IP.Equal(net.ParseIP("10.0.0.5")) {
		t.Errorf("AudioEndpoint = %v", addr)
	}
	if _, ok := AudioEndpoint("v=0\r\nm=video 5000 RTP/AVP 96\r\n"); ok {
		t.Error("AudioEndpoint found an audio stream in video-only SDP")
	}
	if _, ok := AudioEndpoint(""); ok {
		t.Error("AudioEndpoint on empty body = true")
	}
}

func TestNegotiateIntersectsPayloadTypes(t *testing.T) {
	answer := "v=0\r\nc=IN IP4 10.0.0.6\r\nm=audio 6000 RTP/AVP 8 0\r\n"
	common, err := Negotiate(offerSDP, answer)
	if err != nil {
		t.Fatalf("Negotiate: %v", err)
	}
	// Offer order wins.
	if len(common) != 2 || common[0] != 0 || common[1] != 8 {
		t.Errorf("common = %v, want [0 8]", common)
	}

	if _, err := Negotiate(offerSDP, "v=0\r\nc=IN IP4 1.2.3.4\r\nm=audio 6000 RTP/AVP 18\r\n"); err == nil {
		t.Error("Negotiate with no common codec = nil error")
	}
}

func TestNegotiateWithoutRtpmapUsesMediaLine(t *testing.T) {
	offer := "v=0\r\nc=IN IP4 10.0.0.5\r\nm=audio 4000 RTP/AVP 0 8\r\n"
	answer := "v=0\r\nc=IN IP4 10.0.0.6\r\nm=audio 6000 RTP/AVP 8\r\n"
	common, err := Negotiate(offer, answer)
	if err != nil {
		t.Fatalf("Negotiate: %v", err)
	}
	if len(common) != 1 || common[0] != 8 {
		t.Errorf("common = %v, want [8]", common)
	}
}

// udpPeer is a test RTP endpoint.
type udpPeer struct {
	t    *testing.T
	conn *net.UDPConn
	addr *net.UDPAddr
}

func newUDPPeer(t *testing.T) *udpPeer {
	t.Helper()
	conn, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	t.Cleanup(func() { conn.Close() })
	return &udpPeer{t: t, conn: conn, addr: conn.LocalAddr().(*net.UDPAddr)}
}

func (p *udpPeer) send(data string, to *net.UDPAddr) {
	p.t.Helper()
	if _, err := p.conn.WriteToUDP([]byte(data), to); err != nil {
		p.t.Fatalf("send: %v", err)
	}
}

func (p *udpPeer) recv(timeout time.Duration) string {
	p.t.Helper()
	buf := make([]byte, 2048)
	p.conn.SetReadDeadline(time.Now().Add(timeout))
	n, _, err := p.conn.ReadFromUDP(buf)
	if err != nil {
		return ""
	}
	return string(buf[:n])
}

func TestRelayForwardsBothWays(t *testing.T) {
	relay, err := New("127.0.0.1")
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer relay.Close()
	relay.Start()

	caller := newUDPPeer(t)
	callee := newUDPPeer(t)
	relay.SetPeers(caller.addr, callee.addr)

	caller.send("from-caller", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: relay.PortA()})
	if got := callee.recv(time.Second); got != "from-caller" {
		t.Errorf("callee got %q, want from-caller", got)
	}

	callee.send("from-callee", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: relay.PortB()})
	if got := caller.recv(time.Second); got != "from-callee" {
		t.Errorf("caller got %q, want from-callee", got)
	}

	stats := relay.Stats()
	if stats.FromA != 1 || stats.FromB != 1 {
		t.Errorf("stats = %+v, want one packet each way", stats)
	}
}

func TestRelayLatchesSourceAddress(t *testing.T) {
	relay, err := New("127.0.0.1")
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer relay.Close()
	relay.Start()

	// Only the caller's peer is seeded; the callee's is learned from its
	// first packet (symmetric RTP).
	caller := newUDPPeer(t)
	callee := newUDPPeer(t)
	relay.SetPeers(caller.addr, nil)

	caller.send("hello", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: relay.PortA()})
	// Nobody to forward to yet.
	if got := callee.recv(100 * time.Millisecond); got != "" {
		t.Fatalf("callee received %q before it sent anything", got)
	}

	callee.send("reply", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: relay.PortB()})
	if got := caller.recv(time.Second); got != "reply" {
		t.Errorf("caller got %q, want reply", got)
	}
	if stats := relay.Stats(); stats.Dropped != 1 {
		t.Errorf("dropped = %d, want 1", stats.Dropped)
	}
}

func TestRelayCloseIsIdempotent(t *testing.T) {
	relay, err := New("127.0.0.1")
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	relay.Start()
	if err := relay.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if err := relay.Close(); err != nil {
		t.Fatalf("second Close: %v", err)
	}
}
