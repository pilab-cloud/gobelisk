package media

// MediaTap observes the audio the relay forwards. Write is called on the
// relay's read goroutines, once per RTP packet, with the packet decoded to
// 16-bit linear PCM at 8 kHz. Implementations must not block: slow disk I/O
// belongs in a buffered writer. leg is "a" (caller side) or "b" (callee side).
type MediaTap interface {
	Write(leg string, samples []int16)
}

// SetTap attaches (or with nil detaches) a media tap such as a call recorder.
func (r *Relay) SetTap(t MediaTap) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.tap = t
}

func (r *Relay) mediaTap() MediaTap {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.tap
}

// decodePCM converts a G.711 payload to linear PCM. ok is false for codecs the
// relay cannot decode.
func decodePCM(codec Codec, payload []byte) ([]int16, bool) {
	switch codec {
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
	}
	return nil, false
}
