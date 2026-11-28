package media

import "encoding/binary"

// rtpMinHeader is the fixed RTP header size (RFC 3550 §5.1).
const rtpMinHeader = 12

// RTPPacket is the part of an RTP packet the relay cares about: the header it
// must preserve and the payload it forwards or transcodes.
type RTPPacket struct {
	Header      []byte // full header, including CSRCs and extensions
	PayloadType uint8
	Sequence    uint16
	Timestamp   uint32
	SSRC        uint32
	Payload     []byte
}

// ParseRTP validates and splits an RTP packet. ok is false for anything that
// is not a version-2 RTP datagram.
func ParseRTP(b []byte) (RTPPacket, bool) {
	if len(b) < rtpMinHeader || b[0]>>6 != 2 {
		return RTPPacket{}, false
	}
	cc := int(b[0] & 0x0f)
	headerLen := rtpMinHeader + 4*cc
	if len(b) < headerLen {
		return RTPPacket{}, false
	}
	if b[0]&0x10 != 0 { // header extension
		if len(b) < headerLen+4 {
			return RTPPacket{}, false
		}
		extLen := 4 * int(binary.BigEndian.Uint16(b[headerLen+2:]))
		headerLen += 4 + extLen
		if len(b) < headerLen {
			return RTPPacket{}, false
		}
	}

	end := len(b)
	if b[0]&0x20 != 0 { // padding: the last byte counts the padding octets
		pad := int(b[len(b)-1])
		if pad == 0 || pad > len(b)-headerLen {
			return RTPPacket{}, false
		}
		end -= pad
	}

	return RTPPacket{
		Header:      b[:headerLen],
		PayloadType: b[1] & 0x7f,
		Sequence:    binary.BigEndian.Uint16(b[2:]),
		Timestamp:   binary.BigEndian.Uint32(b[4:]),
		SSRC:        binary.BigEndian.Uint32(b[8:]),
		Payload:     b[headerLen:end],
	}, true
}

// Marshal rebuilds the packet with a new payload type and payload. The marker
// bit, sequence number, timestamp, SSRC, CSRCs and extensions are preserved;
// padding is dropped because the payload was already stripped of it.
func (p RTPPacket) Marshal(payloadType uint8, payload []byte) []byte {
	out := make([]byte, len(p.Header)+len(payload))
	copy(out, p.Header)
	out[0] &^= 0x20 // no padding in the rebuilt packet
	out[1] = (p.Header[1] & 0x80) | (payloadType & 0x7f)
	copy(out[len(p.Header):], payload)
	return out
}
