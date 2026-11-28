package media

import (
	"bytes"
	"encoding/binary"
	"net"
	"testing"
	"time"
)

func TestG711SilenceAndSigns(t *testing.T) {
	if got := mulawToLinear(0xff); got != 0 {
		t.Errorf("mulawToLinear(0xff) = %d, want 0", got)
	}
	if got := linearToMulaw(0); got != 0xff {
		t.Errorf("linearToMulaw(0) = 0x%02x, want 0xff", got)
	}

	// A-law: zero encodes to 0xD5 and decodes back to the small quantisation
	// step, not to zero exactly.
	if got := linearToAlaw(0); got != 0xd5 {
		t.Errorf("linearToAlaw(0) = 0x%02x, want 0xd5", got)
	}
	if got := alawToLinear(0xd5); got != 8 {
		t.Errorf("alawToLinear(0xd5) = %d, want 8", got)
	}

	// Both codecs must preserve sign.
	for _, s := range []int16{-20000, -1000, 1000, 20000} {
		if got := mulawToLinear(linearToMulaw(s)); (got < 0) != (s < 0) {
			t.Errorf("mulaw sign lost for %d: got %d", s, got)
		}
		if got := alawToLinear(linearToAlaw(s)); (got < 0) != (s < 0) {
			t.Errorf("alaw sign lost for %d: got %d", s, got)
		}
	}
}

func TestG711RoundTripWithinQuantisationError(t *testing.T) {
	within := func(got, want, rel int16) bool {
		diff := int(got) - int(want)
		if diff < 0 {
			diff = -diff
		}
		limit := int(want)/int(rel) + 64
		if limit < 0 {
			limit = -limit
		}
		return diff <= limit
	}

	for s := int16(-32000); s < 32000; s += 997 {
		if got := mulawToLinear(linearToMulaw(s)); !within(got, s, 8) {
			t.Fatalf("µ-law round trip %d -> %d", s, got)
		}
		if got := alawToLinear(linearToAlaw(s)); !within(got, s, 8) {
			t.Fatalf("A-law round trip %d -> %d", s, got)
		}
	}
}

func TestTranscodePCMUToPCMA(t *testing.T) {
	in := []byte{0xff, 0x7f, 0x00} // silence, small positive, large negative
	out, err := Transcode(CodecPCMU, CodecPCMA, in)
	if err != nil {
		t.Fatalf("Transcode: %v", err)
	}
	if len(out) != len(in) {
		t.Fatalf("length = %d, want %d", len(out), len(in))
	}
	if out[0] != linearToAlaw(mulawToLinear(0xff)) {
		t.Errorf("first sample = 0x%02x", out[0])
	}

	back, err := Transcode(CodecPCMA, CodecPCMU, out)
	if err != nil {
		t.Fatalf("back: %v", err)
	}
	if len(back) != len(in) {
		t.Errorf("back length = %d", len(back))
	}

	if _, err := Transcode(CodecPCMU, Codec("OPUS"), in); err == nil {
		t.Error("Transcode to OPUS = nil error")
	}
	if got, err := Transcode(CodecPCMU, CodecPCMU, in); err != nil || !bytes.Equal(got, in) {
		t.Errorf("same-codec Transcode changed the payload: %v", err)
	}
}

func makeRTP(pt uint8, payload []byte, marker bool) []byte {
	h := make([]byte, 12)
	h[0] = 0x80
	h[1] = pt
	if marker {
		h[1] |= 0x80
	}
	binary.BigEndian.PutUint16(h[2:], 4242)
	binary.BigEndian.PutUint32(h[4:], 160)
	binary.BigEndian.PutUint32(h[8:], 0xdeadbeef)
	return append(h, payload...)
}

func TestParseRTP(t *testing.T) {
	pkt := makeRTP(0, []byte{1, 2, 3}, true)
	p, ok := ParseRTP(pkt)
	if !ok {
		t.Fatal("ParseRTP = false")
	}
	if p.PayloadType != 0 || p.Sequence != 4242 || p.Timestamp != 160 || p.SSRC != 0xdeadbeef {
		t.Errorf("header = %+v", p)
	}
	if !bytes.Equal(p.Payload, []byte{1, 2, 3}) {
		t.Errorf("payload = %v", p.Payload)
	}

	out := p.Marshal(8, []byte{9, 9})
	q, ok := ParseRTP(out)
	if !ok {
		t.Fatal("reparse = false")
	}
	if q.PayloadType != 8 || !bytes.Equal(q.Payload, []byte{9, 9}) {
		t.Errorf("marshalled packet = %+v", q)
	}
	if out[1]&0x80 == 0 {
		t.Error("marker bit was lost")
	}

	for _, bad := range [][]byte{
		nil,
		{0x80},
		{0x40, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0}, // version 1
	} {
		if _, ok := ParseRTP(bad); ok {
			t.Errorf("ParseRTP(%v) = true", bad)
		}
	}
}

func TestParseRTPHandlesPaddingAndCSRC(t *testing.T) {
	pkt := makeRTP(0, []byte{1, 2, 3, 0, 0}, false)
	pkt[0] = 0x80 | 0x0f // one CSRC
	hdr := make([]byte, 16)
	copy(hdr, pkt[:12])
	copy(hdr[12:], []byte{0, 0, 0, 7})
	body := append(hdr, []byte{1, 2, 3, 0, 0}...)
	// Add padding: two octets, the last one counts them.
	body[0] = 0x80 | 0x20 | 0x01
	body = append(body[:16], []byte{1, 2, 3, 0, 2}...)

	p, ok := ParseRTP(body)
	if !ok {
		t.Fatal("ParseRTP = false")
	}
	if len(p.Header) != 16 {
		t.Errorf("header length = %d, want 16", len(p.Header))
	}
	if !bytes.Equal(p.Payload, []byte{1, 2, 3}) {
		t.Errorf("payload = %v, want [1 2 3]", p.Payload)
	}
}

func TestRelayTranscodesBetweenCodecs(t *testing.T) {
	relay, err := New("127.0.0.1")
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer relay.Close()
	relay.Start()

	caller := newUDPPeer(t)
	callee := newUDPPeer(t)
	relay.SetPeers(caller.addr, callee.addr)
	// The caller speaks PCMU (PT 0) and expects PCMA (PT 8); the callee is
	// the opposite, as with a PCMU phone bridged to a PCMA-only peer.
	relay.SetCodecs(
		Format{PayloadType: 0, Codec: CodecPCMU}, Format{PayloadType: 0, Codec: CodecPCMU},
		Format{PayloadType: 8, Codec: CodecPCMA}, Format{PayloadType: 8, Codec: CodecPCMA},
	)

	payload := []byte{0xff, 0x7f, 0x00, 0x10}
	caller.send(string(makeRTP(0, payload, false)), &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: relay.PortA()})

	got := callee.recv(time.Second)
	if got == "" {
		t.Fatal("callee received nothing")
	}
	p, ok := ParseRTP([]byte(got))
	if !ok {
		t.Fatal("callee packet is not RTP")
	}
	if p.PayloadType != 8 {
		t.Errorf("payload type = %d, want 8", p.PayloadType)
	}
	want, _ := Transcode(CodecPCMU, CodecPCMA, payload)
	if !bytes.Equal(p.Payload, want) {
		t.Errorf("payload = %v, want %v", p.Payload, want)
	}
	if stats := relay.Stats(); stats.Transcodes != 1 {
		t.Errorf("transcodes = %d, want 1", stats.Transcodes)
	}

	// The reverse direction is transcoded too.
	callee.send(string(makeRTP(8, []byte{0xd5, 0x55}, false)), &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: relay.PortB()})
	back := caller.recv(time.Second)
	p, ok = ParseRTP([]byte(back))
	if !ok || p.PayloadType != 0 {
		t.Fatalf("caller packet = %q", back)
	}
	if stats := relay.Stats(); stats.Transcodes != 2 {
		t.Errorf("transcodes = %d, want 2", stats.Transcodes)
	}
}

func TestRelayAlignsPayloadTypeWithoutTranscoding(t *testing.T) {
	relay, err := New("127.0.0.1")
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer relay.Close()
	relay.Start()

	caller := newUDPPeer(t)
	callee := newUDPPeer(t)
	relay.SetPeers(caller.addr, callee.addr)
	// Same codec, different payload type numbers: only the number changes.
	relay.SetCodecs(
		Format{PayloadType: 96, Codec: CodecPCMU}, Format{PayloadType: 96, Codec: CodecPCMU},
		Format{PayloadType: 0, Codec: CodecPCMU}, Format{PayloadType: 0, Codec: CodecPCMU},
	)

	payload := []byte{1, 2, 3}
	caller.send(string(makeRTP(96, payload, false)), &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: relay.PortA()})
	p, ok := ParseRTP([]byte(callee.recv(time.Second)))
	if !ok || p.PayloadType != 0 {
		t.Fatalf("payload type = %d, want 0", p.PayloadType)
	}
	if !bytes.Equal(p.Payload, payload) {
		t.Errorf("payload changed: %v", p.Payload)
	}
	if stats := relay.Stats(); stats.Transcodes != 0 {
		t.Errorf("transcodes = %d, want 0", stats.Transcodes)
	}
}

func TestAudioFormatList(t *testing.T) {
	list := AudioFormatList(offerSDP)
	if len(list) != 3 {
		t.Fatalf("formats = %v", list)
	}
	if list[0].PayloadType != 0 || list[0].Codec != CodecPCMU {
		t.Errorf("first format = %+v", list[0])
	}
	if list[1].Codec != CodecPCMA {
		t.Errorf("second format = %+v", list[1])
	}
	if list[2].Codec != "TELEPHONE-EVENT" {
		t.Errorf("third format = %+v", list[2])
	}

	// Static payload types resolve without an rtpmap line.
	plain := "v=0\r\nc=IN IP4 1.2.3.4\r\nm=audio 4000 RTP/AVP 0 8\r\n"
	list = AudioFormatList(plain)
	if len(list) != 2 || list[0].Codec != CodecPCMU || list[1].Codec != CodecPCMA {
		t.Errorf("static formats = %v", list)
	}
}
