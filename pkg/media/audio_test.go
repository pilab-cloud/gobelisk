package media

import (
	"context"
	"encoding/binary"
	"net"
	"testing"
	"time"
)

func buildTestWAV16(sampleRate uint32, channels uint16, samples []int16) []byte {
	dataBytes := len(samples) * 2
	buf := make([]byte, 44+dataBytes)
	copy(buf[0:4], "RIFF")
	binary.LittleEndian.PutUint32(buf[4:8], uint32(36+dataBytes))
	copy(buf[8:12], "WAVE")
	copy(buf[12:16], "fmt ")
	binary.LittleEndian.PutUint32(buf[16:20], 16)
	binary.LittleEndian.PutUint16(buf[20:22], 1)
	binary.LittleEndian.PutUint16(buf[22:24], channels)
	binary.LittleEndian.PutUint32(buf[24:28], sampleRate)
	binary.LittleEndian.PutUint32(buf[28:32], sampleRate*uint32(channels)*2)
	binary.LittleEndian.PutUint16(buf[32:34], channels*2)
	binary.LittleEndian.PutUint16(buf[34:36], 16)
	copy(buf[36:40], "data")
	binary.LittleEndian.PutUint32(buf[40:44], uint32(dataBytes))
	for i, s := range samples {
		binary.LittleEndian.PutUint16(buf[44+i*2:], uint16(s))
	}
	return buf
}

func TestWAVDecodeAndResample(t *testing.T) {
	// 16 kHz stereo -> downmixed and resampled to 8 kHz mono (half sample pairs).
	in := make([]int16, 320*2)
	for i := 0; i < 320; i++ {
		in[i*2] = 1000
		in[i*2+1] = 3000
	}
	wav := buildTestWAV16(16000, 2, in)
	pcm, err := DecodeWAV8kPCM(wav)
	if err != nil {
		t.Fatalf("DecodeWAV8kPCM: %v", err)
	}
	if len(pcm) != 160 {
		t.Fatalf("resampled len = %d, want 160", len(pcm))
	}
	if pcm[10] != 2000 {
		t.Fatalf("downmixed sample = %d, want 2000", pcm[10])
	}
}

func TestSessionPlayDTMFAndRecord(t *testing.T) {
	sess, err := NewSession("127.0.0.1", Format{PayloadType: 0, Codec: CodecPCMU}, 101)
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	defer sess.Close()
	sess.Start()

	peer := newUDPPeer(t)
	sessAddr := &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: sess.Port()}
	sess.SetPeer(peer.addr)

	// Stream 160 samples of tone and verify peer receives valid PCMU RTP.
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	go func() {
		_ = sess.PlayPCM(ctx, TonePCM(440, 40*time.Millisecond, 0.4), false)
	}()

	pkt := peer.recv(2 * time.Second)
	if len(pkt) == 0 {
		t.Fatal("expected RTP packet from Session.PlayPCM")
	}
	parsed, ok := ParseRTP([]byte(pkt))
	if !ok || parsed.PayloadType != 0 || len(parsed.Payload) != FrameSamples {
		t.Fatalf("unexpected RTP packet: ok=%v pt=%d len=%d", ok, parsed.PayloadType, len(parsed.Payload))
	}

	// Send RFC 2833 digit '5' (repeated end packets with same timestamp deduplicate).
	dtmfPkt := buildRTPPacket(101, 1, 1600, 999, []byte{5, 0x8a, 0x03, 0x20}, true)
	if _, err := peer.conn.WriteToUDP(dtmfPkt, sessAddr); err != nil {
		t.Fatal(err)
	}
	if _, err := peer.conn.WriteToUDP(dtmfPkt, sessAddr); err != nil {
		t.Fatal(err)
	}

	select {
	case d := <-sess.DTMF():
		if d != "5" {
			t.Fatalf("got DTMF %q, want 5", d)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for RFC 2833 DTMF")
	}
	select {
	case extra := <-sess.DTMF():
		t.Fatalf("unexpected duplicate DTMF %q", extra)
	case <-time.After(60 * time.Millisecond):
	}
}

func TestMixerMixMinusAndMute(t *testing.T) {
	mixer := NewMixer()
	defer mixer.Close()

	gotA := make(chan []int16, 4)
	gotB := make(chan []int16, 4)
	gotC := make(chan []int16, 4)

	mixer.Join("a", func(s []int16) error { gotA <- s; return nil })
	mixer.Join("b", func(s []int16) error { gotB <- s; return nil })
	mixer.Join("c", func(s []int16) error { gotC <- s; return nil })

	frameA := make([]int16, FrameSamples)
	frameB := make([]int16, FrameSamples)
	frameC := make([]int16, FrameSamples)
	for i := 0; i < FrameSamples; i++ {
		frameA[i] = 100
		frameB[i] = 250
		frameC[i] = 500
	}

	mixer.SetMuted("c", true)
	mixer.Push("a", frameA)
	mixer.Push("b", frameB)
	mixer.Push("c", frameC) // muted, ignored

	select {
	case outA := <-gotA:
		if outA[0] != 250 {
			t.Fatalf("A heard %d, want 250 (B only, muted C excluded)", outA[0])
		}
	case <-time.After(time.Second):
		t.Fatal("A received no mixed frame")
	}
	select {
	case outB := <-gotB:
		if outB[0] != 100 {
			t.Fatalf("B heard %d, want 100 (A only)", outB[0])
		}
	case <-time.After(time.Second):
		t.Fatal("B received no mixed frame")
	}
	select {
	case outC := <-gotC:
		if outC[0] != 350 {
			t.Fatalf("C heard %d, want 350 (A+B)", outC[0])
		}
	case <-time.After(time.Second):
		t.Fatal("C received no mixed frame")
	}
}

func TestRelayMOHAndExtraTap(t *testing.T) {
	r, err := New("127.0.0.1")
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	r.SetCodecs(
		Format{PayloadType: 0, Codec: CodecPCMU},
		Format{PayloadType: 0, Codec: CodecPCMU},
		Format{PayloadType: 8, Codec: CodecPCMA},
		Format{PayloadType: 8, Codec: CodecPCMA},
	)
	r.Start()

	peerB := newUDPPeer(t)
	r.SetPeers(nil, peerB.addr)

	r.StartMOH("b", TonePCM(440, 60*time.Millisecond, 0.3))
	pkt := peerB.recv(time.Second)
	r.StopMOH()
	p, ok := ParseRTP([]byte(pkt))
	if !ok || p.PayloadType != 8 {
		t.Fatalf("MOH packet ok=%v pt=%d, want PCMA pt=8", ok, p.PayloadType)
	}
}
