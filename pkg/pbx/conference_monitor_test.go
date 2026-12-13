package pbx

import (
	"encoding/binary"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/devopshaven/gobelisk/pkg/config"
	"github.com/devopshaven/gobelisk/pkg/dialplan"
	"github.com/devopshaven/gobelisk/pkg/ivr"
	"github.com/devopshaven/gobelisk/pkg/media"
)

func nonZeroPCMRTP(seq uint16, ssrc uint32) []byte {
	pkt := make([]byte, 12+media.FrameSamples)
	pkt[0] = 0x80
	binary.BigEndian.PutUint16(pkt[2:4], seq)
	binary.BigEndian.PutUint32(pkt[4:8], uint32(seq)*uint32(media.FrameSamples))
	binary.BigEndian.PutUint32(pkt[8:12], ssrc)
	for i := 12; i < len(pkt); i++ {
		pkt[i] = 0x2a
	}
	return pkt
}

func TestConferenceBridgeMixPINMuteLockAndRecord(t *testing.T) {
	recDir := t.TempDir()
	cfg := config.Default()
	cfg.Media.BindIP = "127.0.0.1"
	cfg.Media.PublicIP = "127.0.0.1"
	cfg.Conferences = []config.ConferenceConfig{{
		Name:            "team",
		PIN:             "1111",
		AdminPIN:        "9999",
		MaxParticipants: 2,
		Record:          true,
		RecordDir:       recDir,
	}}

	dp := dialplan.New()
	if err := dialplan.ApplyConfig(dp, ivr.NewManager(), "route 600 -> conference team\n"); err != nil {
		t.Fatal(err)
	}
	srv, server := startServerWith(t, cfg, dp)

	// Member 1 (participant PIN 1111).
	u1 := newTestUA(t)
	u1RTP := newTestUA(t)
	u1.send(inviteWithSDP("conf-1", "101", "600", u1.addr, server, sdpWithDTMF("127.0.0.1", u1RTP.addr.Port)), server)
	ep1, _ := media.AudioEndpoint(bodyOf(u1.expect("SIP/2.0 200", 2*time.Second)))
	waitRTPBurstDone(t, u1RTP, 80*time.Millisecond, 3*time.Second)
	for i, d := range []uint8{1, 1, 1, 1, 11} {
		_, _ = u1RTP.conn.WriteToUDP(buildRTPDTMF(101, uint16(i+1), uint32(i*160), 111, d), ep1)
		time.Sleep(10 * time.Millisecond)
	}
	waitRTPBurstDone(t, u1RTP, 80*time.Millisecond, 3*time.Second) // join chime

	// Member 2 (admin PIN 9999).
	u2 := newTestUA(t)
	u2RTP := newTestUA(t)
	u2.send(inviteWithSDP("conf-2", "102", "600", u2.addr, server, sdpWithDTMF("127.0.0.1", u2RTP.addr.Port)), server)
	ep2, _ := media.AudioEndpoint(bodyOf(u2.expect("SIP/2.0 200", 2*time.Second)))
	waitRTPBurstDone(t, u2RTP, 80*time.Millisecond, 3*time.Second)
	for i, d := range []uint8{9, 9, 9, 9, 11} {
		_, _ = u2RTP.conn.WriteToUDP(buildRTPDTMF(101, uint16(i+1), uint32(i*160), 222, d), ep2)
		time.Sleep(10 * time.Millisecond)
	}
	waitRTPBurstDone(t, u2RTP, 80*time.Millisecond, 3*time.Second) // join chime

	// 3rd caller rejected with 486 Conference Full.
	u3 := newTestUA(t)
	u3.send(inviteWithSDP("conf-3", "103", "600", u3.addr, server, sdpBody("127.0.0.1", 12345)), server)
	u3.expect("SIP/2.0 486", 2*time.Second)

	// Member 1 speaks -> Member 2 receives mixed RTP.
	_, _ = u1RTP.conn.WriteToUDP(nonZeroPCMRTP(10, 111), ep1)
	if p, ok := media.ParseRTP([]byte(u2RTP.recv(2 * time.Second))); !ok || p.PayloadType != 0 {
		t.Fatalf("expected mixed RTP packet at participant 2, ok=%v", ok)
	}

	// Admin presses '*3' -> room locked; ConferenceMute mutes ext 101.
	_, _ = u2RTP.conn.WriteToUDP(buildRTPDTMF(101, 20, 4000, 222, 10), ep2) // '*'
	time.Sleep(20 * time.Millisecond)
	_, _ = u2RTP.conn.WriteToUDP(buildRTPDTMF(101, 21, 4160, 222, 3), ep2) // '3'
	time.Sleep(60 * time.Millisecond)
	if !srv.rooms.IsLocked("team") {
		t.Error("expected admin *3 to lock room team")
	}
	if !srv.ConferenceMute("team", "101", true) {
		t.Error("expected ConferenceMute to match participant 101")
	}

	u1.send(ackOrBye("BYE", "conf-1", "101", "600", u1.addr, server, 2), server)
	u1.expect("SIP/2.0 200", 2*time.Second)
	u2.send(ackOrBye("BYE", "conf-2", "102", "600", u2.addr, server, 2), server)
	u2.expect("SIP/2.0 200", 2*time.Second)
	time.Sleep(60 * time.Millisecond)

	entries, err := os.ReadDir(recDir)
	if err != nil || len(entries) == 0 || filepath.Ext(entries[0].Name()) != ".wav" {
		t.Fatalf("expected conference WAV recording in %s, entries=%v err=%v", recDir, entries, err)
	}
}

func TestCallMonitorWhisperAndBarge(t *testing.T) {
	cfg := config.Default()
	cfg.Media.Relay = true
	cfg.Media.BindIP = "127.0.0.1"
	cfg.Media.PublicIP = "127.0.0.1"

	dp := dialplan.New()
	if err := dialplan.ApplyConfig(dp, ivr.NewManager(), `
route *55 -> monitor 102
route *56 -> whisper 102
route *57 -> barge 102
`); err != nil {
		t.Fatal(err)
	}
	server := startServer(t, cfg, dp)

	callee := newTestUA(t)
	callee.register("102", server)
	caller := newTestUA(t)
	callerRTP := newTestUA(t)
	calleeRTP := newTestUA(t)

	caller.send(inviteWithSDP("mon-call", "100", "102", caller.addr, server, sdpBody("127.0.0.1", callerRTP.addr.Port)), server)
	inv := callee.expect("INVITE sip:102@", 2*time.Second)
	callee.send(respondWithSDP(inv, 200, "102", callee, sdpBody("127.0.0.1", calleeRTP.addr.Port)), server)
	okCaller := caller.expect("SIP/2.0 200", 2*time.Second)
	caller.send(ackOrBye("ACK", "mon-call", "100", "102", caller.addr, server, 1), server)
	callerRelayEp, _ := media.AudioEndpoint(bodyOf(okCaller))
	callee.expect("ACK sip:102@", 2*time.Second)

	// 1. Monitor (*55): caller speaks -> supervisor receives live call audio.
	sup1 := newTestUA(t)
	sup1RTP := newTestUA(t)
	sup1.send(inviteWithSDP("sup-mon", "900", "*55", sup1.addr, server, sdpBody("127.0.0.1", sup1RTP.addr.Port)), server)
	sup1.expect("SIP/2.0 200", 2*time.Second)
	time.Sleep(30 * time.Millisecond)

	_, _ = callerRTP.conn.WriteToUDP(nonZeroPCMRTP(1, 501), callerRelayEp)
	if p, ok := media.ParseRTP([]byte(calleeRTP.recv(2 * time.Second))); !ok || p.PayloadType != 0 {
		t.Fatalf("callee missing relayed audio, ok=%v", ok)
	}
	if p, ok := media.ParseRTP([]byte(sup1RTP.recv(2 * time.Second))); !ok || p.PayloadType != 0 {
		t.Fatalf("monitor supervisor missing tapped audio, ok=%v", ok)
	}
	sup1.send(ackOrBye("BYE", "sup-mon", "900", "*55", sup1.addr, server, 2), server)
	sup1.expect("SIP/2.0 200", 2*time.Second)

	// 2. Whisper (*56): supervisor speaks -> only agent (callee 102) receives injected audio.
	sup2 := newTestUA(t)
	sup2RTP := newTestUA(t)
	sup2.send(inviteWithSDP("sup-wh", "900", "*56", sup2.addr, server, sdpBody("127.0.0.1", sup2RTP.addr.Port)), server)
	epWh, _ := media.AudioEndpoint(bodyOf(sup2.expect("SIP/2.0 200", 2*time.Second)))
	time.Sleep(30 * time.Millisecond)

	_, _ = sup2RTP.conn.WriteToUDP(nonZeroPCMRTP(2, 601), epWh)
	if p, ok := media.ParseRTP([]byte(calleeRTP.recv(2 * time.Second))); !ok || p.PayloadType != 0 {
		t.Fatalf("whisper did not reach agent leg, ok=%v", ok)
	}
	sup2.send(ackOrBye("BYE", "sup-wh", "900", "*56", sup2.addr, server, 2), server)
	sup2.expect("SIP/2.0 200", 2*time.Second)

	// 3. Barge (*57): supervisor speaks -> both agent AND caller receive injected audio.
	sup3 := newTestUA(t)
	sup3RTP := newTestUA(t)
	sup3.send(inviteWithSDP("sup-bg", "900", "*57", sup3.addr, server, sdpBody("127.0.0.1", sup3RTP.addr.Port)), server)
	epBg, _ := media.AudioEndpoint(bodyOf(sup3.expect("SIP/2.0 200", 2*time.Second)))
	time.Sleep(30 * time.Millisecond)

	_, _ = sup3RTP.conn.WriteToUDP(nonZeroPCMRTP(3, 701), epBg)
	if p, ok := media.ParseRTP([]byte(callerRTP.recv(2 * time.Second))); !ok || p.PayloadType != 0 {
		t.Fatalf("barge did not reach caller leg, ok=%v", ok)
	}
	if p, ok := media.ParseRTP([]byte(calleeRTP.recv(2 * time.Second))); !ok || p.PayloadType != 0 {
		t.Fatalf("barge did not reach agent leg, ok=%v", ok)
	}
	sup3.send(ackOrBye("BYE", "sup-bg", "900", "*57", sup3.addr, server, 2), server)
	sup3.expect("SIP/2.0 200", 2*time.Second)

	caller.send(ackOrBye("BYE", "mon-call", "100", "102", caller.addr, server, 2), server)
	callee.expect("BYE ", 2*time.Second)
}
