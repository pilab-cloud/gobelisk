package media

import "fmt"

// Codec is an audio codec the relay can carry. Only the G.711 family can be
// transcoded in-process; other codecs pass through untouched.
type Codec string

const (
	// CodecPCMU is G.711 µ-law, the classic RTP/AVP 0.
	CodecPCMU Codec = "PCMU"
	// CodecPCMA is G.711 A-law, RTP/AVP 8.
	CodecPCMA Codec = "PCMA"
)

// Format is one direction of a leg: the payload type on the wire and the codec
// it carries.
type Format struct {
	PayloadType uint8
	Codec       Codec
}

// EncodePCM encodes 16-bit linear PCM samples into the target G.711 codec.
func EncodePCM(to Codec, samples []int16) ([]byte, error) {
	out := make([]byte, len(samples))
	switch to {
	case CodecPCMU:
		for i, s := range samples {
			out[i] = linearToMulaw(s)
		}
		return out, nil
	case CodecPCMA:
		for i, s := range samples {
			out[i] = linearToAlaw(s)
		}
		return out, nil
	default:
		return nil, fmt.Errorf("unsupported PCM encoding codec %q", to)
	}
}

// DecodePCM decodes a G.711 RTP payload into 16-bit linear PCM samples.
func DecodePCM(from Codec, payload []byte) ([]int16, bool) {
	switch from {
	case CodecPCMU:
		out := make([]int16, len(payload))
		for i, b := range payload {
			out[i] = mulawToLinear(b)
		}
		return out, true
	case CodecPCMA:
		out := make([]int16, len(payload))
		for i, b := range payload {
			out[i] = alawToLinear(b)
		}
		return out, true
	default:
		return nil, false
	}
}

// Transcode converts an audio payload from one codec to another. The payload
// length is preserved; PCMU and PCMA are both 8 kHz, 8-bit G.711, so no
// resampling is involved.
func Transcode(from, to Codec, payload []byte) ([]byte, error) {
	if from == to {
		return payload, nil
	}
	switch {
	case from == CodecPCMU && to == CodecPCMA:
		out := make([]byte, len(payload))
		for i, b := range payload {
			out[i] = linearToAlaw(mulawToLinear(b))
		}
		return out, nil
	case from == CodecPCMA && to == CodecPCMU:
		out := make([]byte, len(payload))
		for i, b := range payload {
			out[i] = linearToMulaw(alawToLinear(b))
		}
		return out, nil
	}
	return nil, fmt.Errorf("no transcoder from %s to %s", from, to)
}

// mulawToLinear decodes a µ-law byte to 16-bit linear PCM.
func mulawToLinear(u uint8) int16 {
	u = ^u
	t := (int32(u&0x0f) << 3) + 0x84
	t <<= (u & 0x70) >> 4
	if u&0x80 != 0 {
		return int16(0x84 - t)
	}
	return int16(t - 0x84)
}

// linearToMulaw encodes 16-bit linear PCM as a µ-law byte.
func linearToMulaw(sample int16) uint8 {
	const bias = 0x84
	const clip = 32635

	sign := uint8(0)
	v := int32(sample)
	if v < 0 {
		v = -v
		sign = 0x80
	}
	if v > clip {
		v = clip
	}
	v += bias

	exponent := uint8(7)
	for mask := int32(0x4000); exponent > 0 && v&mask == 0; mask >>= 1 {
		exponent--
	}
	mantissa := uint8((v >> (exponent + 3)) & 0x0f)
	return ^(sign | (exponent << 4) | mantissa)
}

// alawToLinear decodes an A-law byte to 16-bit linear PCM.
func alawToLinear(a uint8) int16 {
	a ^= 0x55
	t := int32(a&0x0f) << 4
	seg := int32((a & 0x70) >> 4)
	switch seg {
	case 0:
		t += 8
	case 1:
		t += 0x108
	default:
		t += 0x108
		t <<= seg - 1
	}
	if a&0x80 != 0 {
		return int16(t)
	}
	return int16(-t)
}

// linearToAlaw encodes 16-bit linear PCM as an A-law byte.
func linearToAlaw(sample int16) uint8 {
	segEnd := [...]int32{0xff, 0x1ff, 0x3ff, 0x7ff, 0xfff, 0x1fff, 0x3fff, 0x7fff}

	pcm := int32(sample)
	mask := uint8(0xd5) // positive
	if pcm < 0 {
		pcm = -pcm
		mask = 0x55 // negative
	}
	if pcm > 32767 {
		pcm = 32767
	}

	seg := 0
	for ; seg < len(segEnd); seg++ {
		if pcm <= segEnd[seg] {
			break
		}
	}
	if seg >= len(segEnd) {
		return 0x7f ^ mask
	}

	aval := uint8(seg << 4)
	if seg < 2 {
		aval |= uint8((pcm >> 4) & 0x0f)
	} else {
		aval |= uint8((pcm >> (seg + 3)) & 0x0f)
	}
	return aval ^ mask
}
