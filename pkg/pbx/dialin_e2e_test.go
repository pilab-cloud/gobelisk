package pbx

// End-to-end dial-in coverage (GOBELISK-55): real SIP over UDP against an
// in-process server, a fake meeting bridge peer and real RTP, from INVITE to
// hangup, asserting the media, CDR and recording side effects.

import (
	"encoding/binary"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/devopshaven/gobelisk/pkg/cdr"
	"github.com/devopshaven/gobelisk/pkg/config"
	"github.com/devopshaven/gobelisk/pkg/dialplan"
	"github.com/devopshaven/gobelisk/pkg/ivr"
	"github.com/devopshaven/gobelisk/pkg/media"
)

func pcmaSDP(host string, port int) string {
	return fmt.Sprintf("v=0\r\n"+
		"c=IN IP4 %s\r\n"+
		"m=audio %d RTP/AVP 8\r\n"+
		"a=rtpmap:8 PCMA/8000\r\n", host, port)
}

// dialInServer wires the common meeting test setup: a bridge peer, the relay,
// optional recording and a CSV CDR exporter.
func dialInServer(t *testing.T, bridge *testUA, recDir string) (*Server, *net.UDPAddr, string) {
	t.Helper()

	cfg := config.Default()
	cfg.MeetingBridgePeer = bridge.addr.String()
	cfg.Media.Relay = true
	cfg.Media.BindIP = "127.0.0.1"
	cfg.Media.PublicIP = "127.0.0.1"
	if recDir != "" {
		cfg.Recording.Enabled = true
		cfg.Recording.Dir = recDir
	}

	dp := dialplan.New()
	if err := dialplan.ApplyConfig(dp, ivr.NewManager(), "route 800 -> meeting room1\n"); err != nil {
		t.Fatalf("ApplyConfig: %v", err)
	}

	cdrPath := filepath.Join(t.TempDir(), "cdr.csv")
	f, err := os.Create(cdrPath)
	if err != nil {
		t.Fatalf("create cdr: %v", err)
	}
	t.Cleanup(func() { f.Close() })

	server, addr := startServerWith(t, cfg, dp, WithCDRExporter(cdr.NewCSVExporter(f)))
	return server, addr, cdrPath
}

// waitNoCall waits until the call has been removed, so a follow-up Close does
// not race the handler that is exporting its CDR.
func waitNoCall(t *testing.T, server *Server, id string) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for server.getCall(id) != nil {
		if time.Now().After(deadline) {
			t.Fatalf("call %s was not removed", id)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// waitCDR closes the server (flushing the exporter) and returns the CSV rows.
func waitCDR(t *testing.T, server *Server, path string) []string {
	t.Helper()
	if err := server.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	deadline := time.Now().Add(2 * time.Second)
	for {
		data, err := os.ReadFile(path)
		if err == nil {
			lines := strings.Split(strings.TrimSpace(string(data)), "\n")
			if len(lines) >= 2 {
				return lines
			}
		}
		if time.Now().After(deadline) {
			raw, _ := os.ReadFile(path)
			t.Fatalf("no CDR written to %s (content %q)", path, string(raw))
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestDialInEndToEnd(t *testing.T) {
	recDir := t.TempDir()
	bridge := newTestUA(t)
	server, addr, cdrPath := dialInServer(t, bridge, recDir)

	caller := newTestUA(t)
	callerRTP := newTestUA(t)
	bridgeRTP := newTestUA(t)

	caller.send(inviteWithSDP("dialin-e2e", "100", "800", caller.addr, addr, sdpBody("10.0.0.5", 4000)), addr)
	caller.expect("100 Trying", 2*time.Second)

	inv := bridge.expect("INVITE", 2*time.Second)
	if got := firstLine(inv); !strings.Contains(got, "sip:room1@") {
		t.Fatalf("bridge request line = %q", got)
	}
	bridge.send(respondWithSDP(inv, 200, "room1", bridge, sdpBody(bridgeRTP.addr.IP.String(), bridgeRTP.addr.Port)), addr)
	ok200 := caller.expect("SIP/2.0 200", 2*time.Second)

	callerRelay, ok := media.AudioEndpoint(bodyOf(ok200))
	if !ok {
		t.Fatalf("no caller relay SDP:\n%s", ok200)
	}
	bridgeRelay, ok := media.AudioEndpoint(bodyOf(inv))
	if !ok {
		t.Fatalf("no bridge relay SDP:\n%s", inv)
	}

	callerRTP.send(string(rtpPacket(0, make([]byte, 160))), &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: callerRelay.Port})
	if got := bridgeRTP.recv(time.Second); got == "" {
		t.Fatal("bridge heard nothing")
	}
	bridgeRTP.send(string(rtpPacket(0, make([]byte, 160))), &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: bridgeRelay.Port})
	if got := callerRTP.recv(time.Second); got == "" {
		t.Fatal("caller heard nothing")
	}

	caller.send(ackOrBye("BYE", "dialin-e2e", "100", "800", caller.addr, addr, 2), addr)
	caller.expect("SIP/2.0 200", 2*time.Second)
	bridge.expect("BYE", 2*time.Second)
	waitNoCall(t, server, "dialin-e2e")

	rows := waitCDR(t, server, cdrPath)
	row := rows[1]
	for _, want := range []string{"dialin-e2e", "answered", "meeting:room1"} {
		if !strings.Contains(row, want) {
			t.Errorf("CDR row missing %q: %s", want, row)
		}
	}

	// The recording was finalised on hangup.
	aPath := filepath.Join(recDir, "dialin-e2e-a.wav")
	raw, err := os.ReadFile(aPath)
	if err != nil {
		t.Fatalf("recording: %v", err)
	}
	if got := binary.LittleEndian.Uint32(raw[40:]); got == 0 {
		t.Error("recording has no audio")
	}
}

func TestDialInCodecMismatch(t *testing.T) {
	bridge := newTestUA(t)
	server, addr, _ := dialInServer(t, bridge, "")
	_ = server

	caller := newTestUA(t)
	bridgeRTP := newTestUA(t)

	caller.send(inviteWithSDP("dialin-codec", "100", "800", caller.addr, addr, sdpBody("10.0.0.5", 4000)), addr)
	caller.expect("100 Trying", 2*time.Second)
	inv := bridge.expect("INVITE", 2*time.Second)

	// The bridge only speaks PCMA.
	bridge.send(respondWithSDP(inv, 200, "room1", bridge, pcmaSDP(bridgeRTP.addr.IP.String(), bridgeRTP.addr.Port)), addr)
	ok200 := caller.expect("SIP/2.0 200", 2*time.Second)
	callerRelay, ok := media.AudioEndpoint(bodyOf(ok200))
	if !ok {
		t.Fatalf("no relay SDP:\n%s", ok200)
	}

	// The caller keeps sending PCMU; the relay must transcode to PCMA.
	payload := []byte{0xff, 0x7f, 0x00}
	callerRTP := newTestUA(t)
	callerRTP.send(string(rtpPacket(0, payload)), &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: callerRelay.Port})

	got := bridgeRTP.recv(time.Second)
	if got == "" {
		t.Fatal("bridge heard nothing")
	}
	p, ok := media.ParseRTP([]byte(got))
	if !ok {
		t.Fatal("bridge packet is not RTP")
	}
	if p.PayloadType != 8 {
		t.Errorf("payload type = %d, want 8 (PCMA)", p.PayloadType)
	}
	want, _ := media.Transcode(media.CodecPCMU, media.CodecPCMA, payload)
	if string(p.Payload) != string(want) {
		t.Errorf("payload = %v, want %v", p.Payload, want)
	}
}

func TestDialInBridgeRejects(t *testing.T) {
	bridge := newTestUA(t)
	server, addr, cdrPath := dialInServer(t, bridge, "")

	caller := newTestUA(t)
	caller.send(inviteWithSDP("dialin-reject", "100", "800", caller.addr, addr, sdpBody("10.0.0.5", 4000)), addr)
	caller.expect("100 Trying", 2*time.Second)
	inv := bridge.expect("INVITE", 2*time.Second)
	bridge.send(respond(inv, 486, "Busy Here", "room1", bridge), addr)
	caller.expect("486", 2*time.Second)
	waitNoCall(t, server, "dialin-reject")

	rows := waitCDR(t, server, cdrPath)
	if !strings.Contains(rows[1], "no_answer") {
		t.Errorf("CDR row = %s, want no_answer", rows[1])
	}
}

func TestDialInCallerCancels(t *testing.T) {
	bridge := newTestUA(t)
	server, addr, cdrPath := dialInServer(t, bridge, "")

	caller := newTestUA(t)
	caller.send(inviteWithSDP("dialin-cancel", "100", "800", caller.addr, addr, sdpBody("10.0.0.5", 4000)), addr)
	caller.expect("100 Trying", 2*time.Second)
	bridge.expect("INVITE", 2*time.Second)

	caller.send(ackOrBye("CANCEL", "dialin-cancel", "100", "800", caller.addr, addr, 1), addr)
	caller.expect("SIP/2.0 200", 2*time.Second)
	bridge.expect("CANCEL", 2*time.Second)
	waitNoCall(t, server, "dialin-cancel")

	rows := waitCDR(t, server, cdrPath)
	if !strings.Contains(rows[1], "canceled") {
		t.Errorf("CDR row = %s, want canceled", rows[1])
	}
}
