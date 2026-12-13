package pbx

import (
	"encoding/binary"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/devopshaven/gobelisk/pkg/config"
	"github.com/devopshaven/gobelisk/pkg/dialplan"
	"github.com/devopshaven/gobelisk/pkg/ivr"
	"github.com/devopshaven/gobelisk/pkg/media"
)

func waitRTPFrames(t *testing.T, ua *testUA, count int, timeout time.Duration) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	buf := make([]byte, 2048)
	seen := 0
	for seen < count {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %d RTP frames (got %d)", count, seen)
		}
		_ = ua.conn.SetReadDeadline(deadline)
		n, _, err := ua.conn.ReadFromUDP(buf)
		if err != nil {
			t.Fatalf("RTP read after %d/%d frames: %v", seen, count, err)
		}
		if _, ok := media.ParseRTP(buf[:n]); ok {
			seen++
		}
	}
}

func waitRTPBurstDone(t *testing.T, ua *testUA, quiet, maxWait time.Duration) {
	t.Helper()
	overall := time.Now().Add(maxWait)
	buf := make([]byte, 2048)
	gotFirst := false
	for time.Now().Before(overall) {
		dl := overall
		if gotFirst {
			if q := time.Now().Add(quiet); q.Before(dl) {
				dl = q
			}
		}
		_ = ua.conn.SetReadDeadline(dl)
		n, _, err := ua.conn.ReadFromUDP(buf)
		if err != nil {
			if ne, ok := err.(interface{ Timeout() bool }); ok && ne.Timeout() && gotFirst {
				_ = ua.conn.SetReadDeadline(time.Time{})
				return
			}
			_ = ua.conn.SetReadDeadline(time.Time{})
			t.Fatalf("waitRTPBurstDone: %v", err)
		}
		if _, ok := media.ParseRTP(buf[:n]); ok {
			gotFirst = true
		}
	}
	_ = ua.conn.SetReadDeadline(time.Time{})
}

func buildRTPDTMF(pt uint8, seq uint16, ts, ssrc uint32, code uint8) []byte {
	pkt := make([]byte, 16)
	pkt[0] = 0x80
	pkt[1] = pt | 0x80
	binary.BigEndian.PutUint16(pkt[2:4], seq)
	binary.BigEndian.PutUint32(pkt[4:8], ts)
	binary.BigEndian.PutUint32(pkt[8:12], ssrc)
	pkt[12] = code
	pkt[13] = 0x8a // E=1, volume=10
	binary.BigEndian.PutUint16(pkt[14:16], 800)
	return pkt
}

func sdpWithDTMF(host string, port int) string {
	return "v=0\r\n" +
		"o=- 1 1 IN IP4 " + host + "\r\n" +
		"s=-\r\n" +
		"c=IN IP4 " + host + "\r\n" +
		"t=0 0\r\n" +
		"m=audio " + itoa(port) + " RTP/AVP 0 101\r\n" +
		"a=rtpmap:0 PCMU/8000\r\n" +
		"a=rtpmap:101 telephone-event/8000\r\n" +
		"a=sendrecv\r\n"
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var b [20]byte
	i := len(b)
	for n > 0 {
		i--
		b[i] = byte('0' + n%10)
		n /= 10
	}
	return string(b[i:])
}

func TestAnnouncementPlaysRTPAndHangsUp(t *testing.T) {
	cfg := config.Default()
	cfg.Media.BindIP = "127.0.0.1"
	cfg.Media.PublicIP = "127.0.0.1"
	cfg.Announcements = []config.AnnouncementConfig{{
		Name: "welcome",
		Text: "Welcome to Gobelisk",
	}}

	dp := dialplan.New()
	if err := dialplan.ApplyConfig(dp, ivr.NewManager(), "route 400 -> announcement welcome\n"); err != nil {
		t.Fatalf("ApplyConfig: %v", err)
	}
	server := startServer(t, cfg, dp)

	caller := newTestUA(t)
	callerRTP := newTestUA(t)
	caller.send(inviteWithSDP("ann-1", "100", "400", caller.addr, server, sdpBody("127.0.0.1", callerRTP.addr.Port)), server)

	ok200 := caller.expect("SIP/2.0 200", 2*time.Second)
	if _, ok := media.AudioEndpoint(bodyOf(ok200)); !ok {
		t.Fatalf("announcement 200 OK missing SDP:\n%s", ok200)
	}
	// Caller receives RTP audio from announcement UAS and then BYE.
	pkt := callerRTP.recv(2 * time.Second)
	if p, ok := media.ParseRTP([]byte(pkt)); !ok || p.PayloadType != 0 {
		t.Fatalf("expected PCMU RTP packet from announcement, got ok=%v len=%d", ok, len(pkt))
	}
	caller.expect("BYE ", 2*time.Second)
}

func TestAnnouncementEarlyMediaContinuesToTarget(t *testing.T) {
	cfg := config.Default()
	cfg.Media.BindIP = "127.0.0.1"
	cfg.Media.PublicIP = "127.0.0.1"
	cfg.Announcements = []config.AnnouncementConfig{{
		Name:       "pre",
		EarlyMedia: true,
		Next:       "100",
	}}

	dp := dialplan.New()
	if err := dialplan.ApplyConfig(dp, ivr.NewManager(), "route 401 -> announcement pre\n"); err != nil {
		t.Fatalf("ApplyConfig: %v", err)
	}
	server := startServer(t, cfg, dp)

	callee := newTestUA(t)
	callee.register("100", server)

	caller := newTestUA(t)
	callerRTP := newTestUA(t)
	caller.send(inviteWithSDP("ann-early", "101", "401", caller.addr, server, sdpBody("127.0.0.1", callerRTP.addr.Port)), server)

	caller.expect("SIP/2.0 183 Session Progress", 2*time.Second)
	pkt := callerRTP.recv(2 * time.Second)
	if _, ok := media.ParseRTP([]byte(pkt)); !ok {
		t.Fatal("expected early-media RTP packet during 183")
	}

	inv := callee.expect("INVITE sip:100@", 2*time.Second)
	callee.send(respond(inv, 200, "OK", "100", callee), server)
	caller.expect("SIP/2.0 200", 2*time.Second)
}

func TestMOHOnHoldAndQueue(t *testing.T) {
	cfg := config.Default()
	cfg.Media.Relay = true
	cfg.Media.BindIP = "127.0.0.1"
	cfg.Media.PublicIP = "127.0.0.1"
	cfg.Features.MOH.Enabled = true
	cfg.Queues = []config.QueueConfig{{
		Name:           "support",
		Members:        []string{"102"},
		MaxWaitSeconds: 2,
		RetrySeconds:   1,
	}}

	dp := dialplan.New()
	if err := dialplan.ApplyConfig(dp, ivr.NewManager(), "route 700 -> queue support\n"); err != nil {
		t.Fatalf("ApplyConfig: %v", err)
	}
	server := startServer(t, cfg, dp)

	// 1. Queue MOH streams RTP during 183 Session Progress.
	qCaller := newTestUA(t)
	qRTP := newTestUA(t)
	qCaller.send(inviteWithSDP("qmoh-1", "100", "700", qCaller.addr, server, sdpBody("127.0.0.1", qRTP.addr.Port)), server)
	qCaller.expect("SIP/2.0 183 Session Progress", 2*time.Second)
	if p, ok := media.ParseRTP([]byte(qRTP.recv(2 * time.Second))); !ok || p.PayloadType != 0 {
		t.Fatalf("expected queue MOH RTP packet, got ok=%v", ok)
	}
	qCaller.send(ackOrBye("CANCEL", "qmoh-1", "100", "700", qCaller.addr, server, 1), server)

	// 2. Call-hold MOH streams RTP to held callee when caller sends a=sendonly.
	ua102 := newTestUA(t)
	ua102.register("102", server)
	caller := newTestUA(t)
	calleeRTP := newTestUA(t)
	callerRTP := newTestUA(t)

	caller.send(inviteWithSDP("hmoh-1", "100", "102", caller.addr, server, sdpBody("127.0.0.1", callerRTP.addr.Port)), server)
	inv := ua102.expect("INVITE", 2*time.Second)
	ua102.send(respondWithSDP(inv, 200, "102", ua102, sdpBody("127.0.0.1", calleeRTP.addr.Port)), server)
	caller.expect("SIP/2.0 200", 2*time.Second)

	// Drain any initial packet, then place callee on hold.
	caller.send(dialogReq("INVITE", "hmoh-1", "100", "from-hmoh-1", "102", "callee", 2, caller, server, strings.ReplaceAll(sdpFor("sendonly"), "4000", strconv.Itoa(callerRTP.addr.Port))), server)
	reinv := ua102.expect("INVITE", 2*time.Second)
	ua102.send(respondSDP(reinv, 200, "OK", "102", ua102, strings.ReplaceAll(sdpFor("recvonly"), "4000", strconv.Itoa(calleeRTP.addr.Port))), server)
	caller.expect("SIP/2.0 200", 2*time.Second)

	if p, ok := media.ParseRTP([]byte(calleeRTP.recv(2 * time.Second))); !ok || p.PayloadType != 0 {
		t.Fatalf("expected MOH RTP packet toward held callee, got ok=%v", ok)
	}

	caller.send(ackOrBye("BYE", "hmoh-1", "100", "102", caller.addr, server, 3), server)
	caller.expect("SIP/2.0 200", 2*time.Second)
}

func TestIVRNestedMenuRFC2833AndBridgeAndRecord(t *testing.T) {
	recDir := t.TempDir()
	cfg := config.Default()
	cfg.Media.BindIP = "127.0.0.1"
	cfg.Media.PublicIP = "127.0.0.1"

	dp := dialplan.New()
	ivrMgr := ivr.NewManager()
	err := dialplan.ApplyConfig(dp, ivrMgr, `
menu main {
  prompt "Welcome"
  1 -> menu sub
  2 -> record "`+recDir+`"
}
menu sub {
  prompt "Support"
  1 -> ext 100
}
route 900 -> menu main
`)
	if err != nil {
		t.Fatalf("ApplyConfig: %v", err)
	}
	_, server := startServerWith(t, cfg, dp, WithIVR(ivrMgr))

	callee := newTestUA(t)
	callee.register("100", server)

	// 1. Nested menu: main ('1') -> sub ('1') -> bridges to ext 100 with RFC 2833 DTMF!
	caller := newTestUA(t)
	callerRTP := newTestUA(t)
	caller.send(inviteWithSDP("ivr-1", "200", "900", caller.addr, server, sdpWithDTMF("127.0.0.1", callerRTP.addr.Port)), server)
	ok200 := caller.expect("SIP/2.0 200", 2*time.Second)
	ep, ok := media.AudioEndpoint(bodyOf(ok200))
	if !ok {
		t.Fatalf("IVR 200 OK missing SDP:\n%s", ok200)
	}

	// Send RFC 2833 '1' -> enters sub menu, then RFC 2833 '1' -> bridges to 100!
	if _, err := callerRTP.conn.WriteToUDP(buildRTPDTMF(101, 1, 1000, 777, 1), ep); err != nil {
		t.Fatal(err)
	}
	time.Sleep(50 * time.Millisecond)
	if _, err := callerRTP.conn.WriteToUDP(buildRTPDTMF(101, 2, 2000, 777, 1), ep); err != nil {
		t.Fatal(err)
	}

	inv := callee.expect("INVITE sip:100@", 2*time.Second)
	calleeRTP := newTestUA(t)
	callee.send(respondWithSDP(inv, 200, "100", callee, sdpBody("127.0.0.1", calleeRTP.addr.Port)), server)
	callee.expect("ACK sip:100@", 2*time.Second)

	// Audio flows end-to-end between caller and bridged callee!
	pcmPkt := make([]byte, 12+media.FrameSamples)
	pcmPkt[0] = 0x80
	pcmPkt[1] = 0
	binary.BigEndian.PutUint16(pcmPkt[2:4], 10)
	binary.BigEndian.PutUint32(pcmPkt[8:12], 888)
	if _, err := callerRTP.conn.WriteToUDP(pcmPkt, ep); err != nil {
		t.Fatal(err)
	}
	gotCallee := calleeRTP.recv(2 * time.Second)
	if p, ok := media.ParseRTP([]byte(gotCallee)); !ok || p.SSRC != 888 {
		t.Fatalf("callee did not receive bridged RTP after IVR, ok=%v", ok)
	}

	caller.send(ackOrBye("BYE", "ivr-1", "200", "900", caller.addr, server, 2), server)
	callee.expect("BYE ", 2*time.Second)

	// 2. IVR recording action ('2') saves WAV file on '#' termination.
	caller2 := newTestUA(t)
	c2RTP := newTestUA(t)
	caller2.send(inviteWithSDP("ivr-rec", "200", "900", caller2.addr, server, sdpWithDTMF("127.0.0.1", c2RTP.addr.Port)), server)
	ok2 := caller2.expect("SIP/2.0 200", 2*time.Second)
	ep2, _ := media.AudioEndpoint(bodyOf(ok2))
	waitRTPBurstDone(t, c2RTP, 80*time.Millisecond, 3*time.Second)        // main menu prompt
	_, _ = c2RTP.conn.WriteToUDP(buildRTPDTMF(101, 1, 1000, 555, 2), ep2) // choose '2' -> record
	waitRTPBurstDone(t, c2RTP, 80*time.Millisecond, 3*time.Second)        // confirmation beep
	for i := 0; i < 3; i++ {
		time.Sleep(25 * time.Millisecond)
		_, _ = c2RTP.conn.WriteToUDP(pcmPkt, ep2) // send audio frames
	}
	time.Sleep(25 * time.Millisecond)
	_, _ = c2RTP.conn.WriteToUDP(buildRTPDTMF(101, 2, 2000, 555, 11), ep2) // '#' finishes recording

	caller2.expect("BYE ", 2*time.Second)
	entries, err := os.ReadDir(recDir)
	if err != nil || len(entries) == 0 {
		t.Fatalf("expected WAV recording in %s, entries=%v err=%v", recDir, entries, err)
	}
	if !strings.HasSuffix(entries[0].Name(), ".wav") || filepath.Ext(entries[0].Name()) != ".wav" {
		t.Errorf("unexpected recording filename: %s", entries[0].Name())
	}
}

func TestPagingGroupAutoAnswerHeadersAndAudio(t *testing.T) {
	cfg := config.Default()
	cfg.Media.BindIP = "127.0.0.1"
	cfg.Media.PublicIP = "127.0.0.1"
	cfg.PagingGroups = []config.PagingConfig{{
		Name:    "all",
		Members: []string{"101", "102"},
	}}

	dp := dialplan.New()
	if err := dialplan.ApplyConfig(dp, ivr.NewManager(), "route 880 -> paging all\n"); err != nil {
		t.Fatalf("ApplyConfig: %v", err)
	}
	server := startServer(t, cfg, dp)

	ua101 := newTestUA(t)
	ua102 := newTestUA(t)
	ua101.register("101", server)
	ua102.register("102", server)

	caller := newTestUA(t)
	callerRTP := newTestUA(t)
	caller.send(inviteWithSDP("page-1", "100", "880", caller.addr, server, sdpBody("127.0.0.1", callerRTP.addr.Port)), server)
	ok200 := caller.expect("SIP/2.0 200", 2*time.Second)
	callerEp, _ := media.AudioEndpoint(bodyOf(ok200))

	inv1 := ua101.expect("INVITE sip:101@", 2*time.Second)
	inv2 := ua102.expect("INVITE sip:102@", 2*time.Second)
	if !strings.Contains(headerValue(inv1, "Call-Info"), "answer-after=0") {
		t.Errorf("missing auto-answer Call-Info: %s", headerValue(inv1, "Call-Info"))
	}

	rtp1 := newTestUA(t)
	rtp2 := newTestUA(t)
	ua101.send(respondWithSDP(inv1, 200, "101", ua101, sdpBody("127.0.0.1", rtp1.addr.Port)), server)
	ua102.send(respondWithSDP(inv2, 200, "102", ua102, sdpBody("127.0.0.1", rtp2.addr.Port)), server)
	ua101.expect("ACK sip:101@", 2*time.Second)
	ua102.expect("ACK sip:102@", 2*time.Second)

	// Caller speaks -> both paging members receive mixed RTP audio.
	pcmPkt := make([]byte, 12+media.FrameSamples)
	pcmPkt[0] = 0x80
	pcmPkt[1] = 0
	for i := 12; i < len(pcmPkt); i++ {
		pcmPkt[i] = 0x10
	}
	_, _ = callerRTP.conn.WriteToUDP(pcmPkt, callerEp)

	if p, ok := media.ParseRTP([]byte(rtp1.recv(2 * time.Second))); !ok || p.PayloadType != 0 {
		t.Fatalf("member 101 did not receive paged RTP, ok=%v", ok)
	}
	if p, ok := media.ParseRTP([]byte(rtp2.recv(2 * time.Second))); !ok || p.PayloadType != 0 {
		t.Fatalf("member 102 did not receive paged RTP, ok=%v", ok)
	}

	caller.send(ackOrBye("BYE", "page-1", "100", "880", caller.addr, server, 2), server)
	ua101.expect("BYE ", 2*time.Second)
	ua102.expect("BYE ", 2*time.Second)
}

func TestDISAAndCallback(t *testing.T) {
	cfg := config.Default()
	cfg.Media.BindIP = "127.0.0.1"
	cfg.Media.PublicIP = "127.0.0.1"
	cfg.Features.DISA = config.DISAConfig{
		Enabled:              true,
		PIN:                  "1234",
		CallerID:             "DISA-100",
		CallbackDelaySeconds: 0,
		CallbackDestination:  "disa",
	}

	dp := dialplan.New()
	if err := dialplan.ApplyConfig(dp, ivr.NewManager(), "route *90 -> disa\nroute *91 -> callback\n"); err != nil {
		t.Fatalf("ApplyConfig: %v", err)
	}
	server := startServer(t, cfg, dp)

	callee := newTestUA(t)
	callee.register("105", server)

	// 1. DISA via SIP INFO: enter PIN "1234#", then destination "105#", connects to 105!
	caller := newTestUA(t)
	caller.register("100", server)
	caller.send(invite("disa-1", "100", "*90", caller.addr, server), server)
	caller.expect("SIP/2.0 200", 2*time.Second)

	for _, d := range []string{"1", "2", "3", "4", "#", "1", "0", "5", "#"} {
		caller.send(dialogReq("INFO", "disa-1", "100", "from-disa-1", "*90", "uas", 2, caller, server, "Signal="+d+"\r\nDuration=100\r\n", map[string]string{
			"Content-Type": "application/dtmf-relay",
		}), server)
		caller.expect("SIP/2.0 200", 2*time.Second)
	}

	inv := callee.expect("INVITE sip:105@", 2*time.Second)
	if !strings.Contains(headerValue(inv, "From"), "sip:DISA-100@") {
		t.Errorf("DISA From = %q, want DISA-100", headerValue(inv, "From"))
	}
	callee.send(respond(inv, 200, "OK", "105", callee), server)
	callee.expect("ACK sip:105@", 2*time.Second)

	caller.send(ackOrBye("BYE", "disa-1", "100", "*90", caller.addr, server, 3), server)
	callee.expect("BYE ", 2*time.Second)

	// 2. Callback: registered caller dials *91 -> receives 200 OK then callback INVITE.
	caller.send(invite("cb-trig", "100", "*91", caller.addr, server), server)
	caller.expect("SIP/2.0 200", 2*time.Second)
	cbInv := caller.expect("INVITE sip:100@", 2*time.Second)
	if !strings.Contains(headerValue(cbInv, "From"), "sip:disa@") {
		t.Errorf("callback From = %q, want sip:disa@", headerValue(cbInv, "From"))
	}
}
