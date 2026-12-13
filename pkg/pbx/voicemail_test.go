package pbx

import (
	"bufio"
	"encoding/binary"
	"net"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/devopshaven/gobelisk/pkg/config"
	"github.com/devopshaven/gobelisk/pkg/dialplan"
	"github.com/devopshaven/gobelisk/pkg/ivr"
	"github.com/devopshaven/gobelisk/pkg/media"
	"github.com/devopshaven/gobelisk/pkg/voicemail"
)

type stubSpeech struct {
	transcript string
}

func (s stubSpeech) Transcribe(string) (string, error)       { return s.transcript, nil }
func (s stubSpeech) Synthesize(string, string, string) error { return nil }

func startMockSMTP(t *testing.T) (host, port string, gotCh <-chan string) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ch := make(chan string, 4)
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				r := bufio.NewReader(c)
				write := func(s string) { _, _ = c.Write([]byte(s + "\r\n")) }
				write("220 localhost ESMTP")
				var data strings.Builder
				inData := false
				for {
					line, err := r.ReadString('\n')
					if err != nil {
						return
					}
					trimmed := strings.TrimRight(line, "\r\n")
					if inData {
						if trimmed == "." {
							inData = false
							ch <- data.String()
							write("250 OK")
							continue
						}
						data.WriteString(line)
						continue
					}
					up := strings.ToUpper(trimmed)
					switch {
					case strings.HasPrefix(up, "EHLO"), strings.HasPrefix(up, "HELO"):
						write("250-localhost")
						write("250 OK")
					case strings.HasPrefix(up, "MAIL "), strings.HasPrefix(up, "RCPT "):
						write("250 OK")
					case up == "DATA":
						inData = true
						write("354 End data with <CR><LF>.<CR><LF>")
					case up == "QUIT":
						write("221 Bye")
						return
					default:
						write("250 OK")
					}
				}
			}(conn)
		}
	}()
	t.Cleanup(func() {
		_ = ln.Close()
		wg.Wait()
	})
	h, p, _ := net.SplitHostPort(ln.Addr().String())
	return h, p, ch
}

func TestVoicemailDepositMWIAndEmailAndRetrieval(t *testing.T) {
	vmDir := t.TempDir()
	smtpHost, smtpPort, mailCh := startMockSMTP(t)

	cfg := config.Default()
	cfg.Media.BindIP = "127.0.0.1"
	cfg.Media.PublicIP = "127.0.0.1"
	cfg.Auth.Users = map[string]string{"101": "secret"}
	cfg.Voicemail = config.VoicemailConfig{
		Enabled:       true,
		Dir:           vmDir,
		MaxSeconds:    10,
		SMTPHost:      smtpHost,
		SMTPPort:      smtpPort,
		FromEmail:     "pbx@test.local",
		MailboxEmails: map[string]string{"101": "alice@test.local"},
		MailboxPINs:   map[string]string{"101": "4321"},
	}

	dp := dialplan.New()
	if err := dialplan.ApplyConfig(dp, ivr.NewManager(), "route 800 -> voicemail 101\n"); err != nil {
		t.Fatal(err)
	}
	_, server := startServerWith(t, cfg, dp, WithSpeechEngine(stubSpeech{transcript: "Call me back please"}))

	// 1. Offline extension 101 dialed directly falls back to voicemail; explicit 800 also works.
	caller := newTestUA(t)
	callerRTP := newTestUA(t)
	caller.send(inviteWithSDP("vm-dep-1", "102", "101", caller.addr, server, sdpWithDTMF("127.0.0.1", callerRTP.addr.Port)), server)
	ok200 := caller.expect("SIP/2.0 200", 2*time.Second)
	ep, _ := media.AudioEndpoint(bodyOf(ok200))

	// Wait for greeting + beep RTP stream to finish, send voice RTP stream, then terminate with '#'.
	waitRTPBurstDone(t, callerRTP, 80*time.Millisecond, 3*time.Second)
	pcmPkt := make([]byte, 12+media.FrameSamples)
	pcmPkt[0] = 0x80
	for i := 12; i < len(pcmPkt); i++ {
		pcmPkt[i] = 0x2a
	}
	for seq := 1; seq <= 3; seq++ {
		binary.BigEndian.PutUint16(pcmPkt[2:4], uint16(seq))
		time.Sleep(25 * time.Millisecond)
		_, _ = callerRTP.conn.WriteToUDP(pcmPkt, ep)
	}
	time.Sleep(25 * time.Millisecond)
	_, _ = callerRTP.conn.WriteToUDP(buildRTPDTMF(101, 10, 1600, 333, 11), ep) // '#'
	caller.expect("BYE ", 3*time.Second)

	// Verify WAV + metadata + transcript stored on disk.
	store := voicemail.NewStore(vmDir)
	msgs, err := store.List("101")
	if err != nil || len(msgs) != 1 {
		t.Fatalf("expected 1 voicemail, got len=%d err=%v", len(msgs), err)
	}
	if msgs[0].From != "102" || msgs[0].Transcript != "Call me back please" {
		t.Errorf("unexpected voicemail metadata: %+v", msgs[0])
	}
	if _, err := os.Stat(msgs[0].AudioPath); err != nil {
		t.Errorf("expected audio file %s: %v", msgs[0].AudioPath, err)
	}

	// Verify email notification with WAV attachment arrived at mock SMTP server.
	select {
	case rawMail := <-mailCh:
		if !strings.Contains(rawMail, "Call me back please") || !strings.Contains(rawMail, "audio/wav") {
			t.Errorf("unexpected SMTP payload:\n%s", rawMail)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for voicemail email")
	}

	// 2. Mailbox owner 101 registers -> receives MWI NOTIFY showing 1/0 waiting.
	owner := newTestUA(t)
	owner.register("101", server)
	mwi1 := owner.expect("NOTIFY ", 2*time.Second)
	if !strings.Contains(mwi1, "Messages-Waiting: yes") || !strings.Contains(mwi1, "Voice-Message: 1/0") {
		t.Errorf("unexpected MWI NOTIFY after register:\n%s", mwi1)
	}

	// 3. Owner dials *97 -> enters PIN -> presses '1' (plays message & marks read) -> MWI flips to "no".
	ownerRTP := newTestUA(t)
	owner.send(inviteWithSDP("vm-chk-1", "101", "*97", owner.addr, server, sdpWithDTMF("127.0.0.1", ownerRTP.addr.Port)), server)
	chk200 := owner.expect("SIP/2.0 200", 2*time.Second)
	chkEp, _ := media.AudioEndpoint(bodyOf(chk200))

	waitRTPBurstDone(t, ownerRTP, 80*time.Millisecond, 3*time.Second) // PIN prompt
	for seq, digit := range []uint8{4, 3, 2, 1, 11} {                 // "4321#"
		_, _ = ownerRTP.conn.WriteToUDP(buildRTPDTMF(101, uint16(seq+1), uint32((seq+1)*160), 444, digit), chkEp)
		time.Sleep(15 * time.Millisecond)
	}
	waitRTPBurstDone(t, ownerRTP, 80*time.Millisecond, 3*time.Second)           // summary prompt
	_, _ = ownerRTP.conn.WriteToUDP(buildRTPDTMF(101, 10, 2000, 444, 1), chkEp) // '1' = play message

	mwi2 := owner.expect("Messages-Waiting: no", 3*time.Second)
	if !strings.Contains(mwi2, "Voice-Message: 0/1") {
		t.Errorf("expected MWI 0/1 after listening, got:\n%s", mwi2)
	}
	// Drain playback + summary RTP before triggering '5' greeting recording.
	waitRTPBurstDone(t, ownerRTP, 80*time.Millisecond, 3*time.Second)

	// Press '5' to record a personal greeting, send audio + '#'.
	_, _ = ownerRTP.conn.WriteToUDP(buildRTPDTMF(101, 11, 2200, 444, 5), chkEp)
	waitRTPBurstDone(t, ownerRTP, 80*time.Millisecond, 3*time.Second) // confirmation beep
	for seq := 1; seq <= 3; seq++ {
		binary.BigEndian.PutUint16(pcmPkt[2:4], uint16(seq))
		time.Sleep(25 * time.Millisecond)
		_, _ = ownerRTP.conn.WriteToUDP(pcmPkt, chkEp)
	}
	time.Sleep(25 * time.Millisecond)
	_, _ = ownerRTP.conn.WriteToUDP(buildRTPDTMF(101, 12, 2400, 444, 11), chkEp) // '#'
	deadline := time.Now().Add(2 * time.Second)
	for store.GreetingPath("101") == "" {
		if time.Now().After(deadline) {
			t.Fatal("expected recorded personal greeting file for 101")
		}
		time.Sleep(20 * time.Millisecond)
	}

	// Drain post-greeting summary prompt before sending '3' delete.
	waitRTPBurstDone(t, ownerRTP, 80*time.Millisecond, 3*time.Second)
	_, _ = ownerRTP.conn.WriteToUDP(buildRTPDTMF(101, 13, 2600, 444, 3), chkEp)
	mwi3 := owner.expect("Voice-Message: 0/0", 2*time.Second)
	if !strings.Contains(mwi3, "Messages-Waiting: no") {
		t.Errorf("expected MWI after delete, got:\n%s", mwi3)
	}

	owner.send(ackOrBye("BYE", "vm-chk-1", "101", "*97", owner.addr, server, 2), server)
	owner.expect("SIP/2.0 200", 2*time.Second)
}
