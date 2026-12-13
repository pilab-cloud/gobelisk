package media

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"io"
	"math"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/devopshaven/gobelisk/pkg/sip/sdp"
)

const (
	// SampleRate is the 8 kHz clock rate used by G.711 telephony audio.
	SampleRate = 8000
	// FrameSamples is one 20 ms G.711 audio frame at 8 kHz.
	FrameSamples = 160
	// FrameDuration is the RTP packetization interval (20 ms).
	FrameDuration = 20 * time.Millisecond
)

// TonePCM synthesizes a sine wave at 8 kHz mono 16-bit PCM.
func TonePCM(freqHz float64, dur time.Duration, amplitude float64) []int16 {
	n := int(dur.Seconds() * SampleRate)
	if n <= 0 {
		return nil
	}
	if amplitude <= 0 {
		amplitude = 0.25
	}
	if amplitude > 1 {
		amplitude = 1
	}
	out := make([]int16, n)
	scale := amplitude * 32767
	fade := SampleRate / 100 // 10ms fade-in/out to avoid clicks
	for i := 0; i < n; i++ {
		env := 1.0
		if fade > 0 {
			if i < fade {
				env = float64(i) / float64(fade)
			} else if n-1-i < fade {
				env = float64(n-1-i) / float64(fade)
			}
		}
		s := math.Sin(2*math.Pi*freqHz*float64(i)/SampleRate) * scale * env
		out[i] = int16(s)
	}
	return out
}

// BeepPCM returns a short 440 Hz confirmation/voicemail beep.
func BeepPCM() []int16 {
	return TonePCM(440, 250*time.Millisecond, 0.3)
}

// HoldMusicLoopPCM synthesizes a gentle multi-tone hold loop (2 seconds) for
// Music on Hold when no external WAV file is configured.
func HoldMusicLoopPCM() []int16 {
	notes := []float64{261.63, 329.63, 392.00, 523.25} // C4-E4-G4-C5
	var out []int16
	for _, f := range notes {
		out = append(out, TonePCM(f, 350*time.Millisecond, 0.18)...)
		out = append(out, make([]int16, FrameSamples*7)...) // 140ms pause
	}
	return out
}

// LoadWAV8kPCM reads a RIFF/WAVE file (16-bit linear PCM or 8-bit G.711
// PCMU/PCMA, mono or stereo) and returns 8 kHz mono 16-bit PCM samples.
func LoadWAV8kPCM(path string) ([]int16, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	return DecodeWAV8kPCM(data)
}

// DecodeWAV8kPCM parses raw WAV bytes into 8 kHz mono 16-bit PCM samples.
func DecodeWAV8kPCM(data []byte) ([]int16, error) {
	if len(data) < 44 || string(data[0:4]) != "RIFF" || string(data[8:12]) != "WAVE" {
		return nil, fmt.Errorf("invalid WAV header")
	}

	var (
		audioFormat   uint16
		channels      uint16
		sampleRate    uint32
		bitsPerSample uint16
		rawAudio      []byte
	)

	r := bytes.NewReader(data[12:])
	for {
		var hdr [8]byte
		if _, err := io.ReadFull(r, hdr[:]); err != nil {
			if err == io.EOF || err == io.ErrUnexpectedEOF {
				break
			}
			return nil, err
		}
		chunkID := string(hdr[0:4])
		chunkSize := binary.LittleEndian.Uint32(hdr[4:8])
		payload := make([]byte, chunkSize)
		if _, err := io.ReadFull(r, payload); err != nil {
			return nil, fmt.Errorf("truncated WAV chunk %q: %w", chunkID, err)
		}
		if chunkSize%2 == 1 {
			_, _ = r.Seek(1, io.SeekCurrent)
		}

		switch chunkID {
		case "fmt ":
			if len(payload) < 16 {
				return nil, fmt.Errorf("short fmt chunk")
			}
			audioFormat = binary.LittleEndian.Uint16(payload[0:2])
			channels = binary.LittleEndian.Uint16(payload[2:4])
			sampleRate = binary.LittleEndian.Uint32(payload[4:8])
			bitsPerSample = binary.LittleEndian.Uint16(payload[14:16])
		case "data":
			rawAudio = payload
		}
	}

	if len(rawAudio) == 0 || channels == 0 || sampleRate == 0 {
		return nil, fmt.Errorf("WAV missing fmt or data chunk")
	}

	var mono []int16
	switch {
	case audioFormat == 1 && bitsPerSample == 16:
		frameBytes := int(channels) * 2
		count := len(rawAudio) / frameBytes
		mono = make([]int16, count)
		for i := 0; i < count; i++ {
			var sum int32
			for ch := 0; ch < int(channels); ch++ {
				off := i*frameBytes + ch*2
				sum += int32(int16(binary.LittleEndian.Uint16(rawAudio[off : off+2])))
			}
			mono[i] = int16(sum / int32(channels))
		}
	case audioFormat == 6 && bitsPerSample == 8:
		decoded, _ := DecodePCM(CodecPCMA, rawAudio)
		mono = collapseChannels(decoded, int(channels))
	case audioFormat == 7 && bitsPerSample == 8:
		decoded, _ := DecodePCM(CodecPCMU, rawAudio)
		mono = collapseChannels(decoded, int(channels))
	default:
		return nil, fmt.Errorf("unsupported WAV format=%d bits=%d", audioFormat, bitsPerSample)
	}

	if sampleRate == SampleRate {
		return mono, nil
	}
	return resampleLinear(mono, int(sampleRate), SampleRate), nil
}

func collapseChannels(samples []int16, channels int) []int16 {
	if channels <= 1 {
		return samples
	}
	count := len(samples) / channels
	out := make([]int16, count)
	for i := 0; i < count; i++ {
		var sum int32
		for ch := 0; ch < channels; ch++ {
			sum += int32(samples[i*channels+ch])
		}
		out[i] = int16(sum / int32(channels))
	}
	return out
}

func resampleLinear(in []int16, srcRate, dstRate int) []int16 {
	if len(in) == 0 || srcRate == dstRate || srcRate <= 0 || dstRate <= 0 {
		return in
	}
	outLen := int(int64(len(in)) * int64(dstRate) / int64(srcRate))
	if outLen <= 0 {
		return nil
	}
	out := make([]int16, outLen)
	ratio := float64(srcRate) / float64(dstRate)
	for i := 0; i < outLen; i++ {
		pos := float64(i) * ratio
		idx := int(pos)
		if idx >= len(in)-1 {
			out[i] = in[len(in)-1]
			continue
		}
		frac := pos - float64(idx)
		s := float64(in[idx])*(1-frac) + float64(in[idx+1])*frac
		out[i] = int16(s)
	}
	return out
}

// MixPCM mixes multiple 16-bit PCM slices with saturation clipping.
func MixPCM(inputs ...[]int16) []int16 {
	maxLen := 0
	for _, in := range inputs {
		if len(in) > maxLen {
			maxLen = len(in)
		}
	}
	if maxLen == 0 {
		return nil
	}
	out := make([]int16, maxLen)
	for i := 0; i < maxLen; i++ {
		var sum int32
		for _, in := range inputs {
			if i < len(in) {
				sum += int32(in[i])
			}
		}
		if sum > 32767 {
			sum = 32767
		} else if sum < -32768 {
			sum = -32768
		}
		out[i] = int16(sum)
	}
	return out
}

// BuildAudioAnswerSDP builds a G.711 SDP answer matching the first supported
// audio format (PCMU or PCMA) from offer, preserving telephone-event PT if
// present. Returns the SDP body, chosen Format, and DTMF payload type (0 if none).
func BuildAudioAnswerSDP(ip string, port int, offer, dir string) (string, Format, uint8) {
	if ip == "" {
		ip = "127.0.0.1"
	}
	if dir == "" {
		dir = "sendrecv"
	}
	chosen := Format{PayloadType: 0, Codec: CodecPCMU}
	formats := AudioFormatList(offer)
	for _, f := range formats {
		if f.Codec == CodecPCMU || f.Codec == CodecPCMA {
			chosen = f
			break
		}
	}
	dtmfPT := detectTelephoneEventPT(offer)

	var b strings.Builder
	fmt.Fprintf(&b, "v=0\r\n")
	fmt.Fprintf(&b, "o=- 1 1 IN IP4 %s\r\n", ip)
	fmt.Fprintf(&b, "s=-\r\n")
	fmt.Fprintf(&b, "c=IN IP4 %s\r\n", ip)
	fmt.Fprintf(&b, "t=0 0\r\n")
	if dtmfPT > 0 {
		fmt.Fprintf(&b, "m=audio %d RTP/AVP %d %d\r\n", port, chosen.PayloadType, dtmfPT)
	} else {
		fmt.Fprintf(&b, "m=audio %d RTP/AVP %d\r\n", port, chosen.PayloadType)
	}
	fmt.Fprintf(&b, "a=rtpmap:%d %s/8000\r\n", chosen.PayloadType, chosen.Codec)
	if dtmfPT > 0 {
		fmt.Fprintf(&b, "a=rtpmap:%d telephone-event/8000\r\n", dtmfPT)
		fmt.Fprintf(&b, "a=fmtp:%d 0-16\r\n", dtmfPT)
	}
	fmt.Fprintf(&b, "a=%s\r\n", dir)
	return b.String(), chosen, dtmfPT
}

func detectTelephoneEventPT(body string) uint8 {
	if strings.TrimSpace(body) == "" {
		return 0
	}
	desc, err := sdp.UnmarshalSDP(strings.ReplaceAll(body, "\r\n", "\n"))
	if err != nil {
		return 0
	}
	for _, md := range desc.MediaDescriptions {
		if !isAudio(md.MediaName) {
			continue
		}
		for _, a := range md.Attributes {
			val := strings.TrimSpace(a)
			if !strings.HasPrefix(val, "rtpmap:") {
				continue
			}
			fields := strings.Fields(strings.TrimPrefix(val, "rtpmap:"))
			if len(fields) >= 2 && strings.Contains(strings.ToLower(fields[1]), "telephone-event") {
				if pt, err := strconv.ParseUint(fields[0], 10, 8); err == nil {
					return uint8(pt)
				}
			}
		}
	}
	return 0
}
