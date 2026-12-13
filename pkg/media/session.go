package media

import (
	"context"
	"encoding/binary"
	"math/rand"
	"net"
	"sync"
	"time"
)

// Session is a server-terminated RTP endpoint used for announcements, MOH,
// terminating IVR, voicemail recording, and conference legs.
type Session struct {
	conn *net.UDPConn

	mu        sync.Mutex
	peer      *net.UDPAddr
	format    Format
	dtmfPT    uint8
	onAudio   func([]int16)
	lastEvTS  uint32
	hasEvTS   bool
	seq       uint16
	timestamp uint32
	ssrc      uint32

	dtmfCh    chan string
	closed    chan struct{}
	closeOnce sync.Once
	wg        sync.WaitGroup
}

// NewSession binds an RTP UDP socket on bindIP (or all interfaces if empty).
func NewSession(bindIP string, format Format, dtmfPT uint8) (*Session, error) {
	ip := net.ParseIP(bindIP)
	if ip == nil {
		ip = net.IPv4zero
	}
	conn, err := net.ListenUDP("udp", &net.UDPAddr{IP: ip})
	if err != nil {
		return nil, err
	}
	if format.Codec == "" {
		format = Format{PayloadType: 0, Codec: CodecPCMU}
	}
	return &Session{
		conn:   conn,
		format: format,
		dtmfPT: dtmfPT,
		seq:    uint16(rand.Intn(0xffff)),
		ssrc:   rand.Uint32(),
		dtmfCh: make(chan string, 32),
		closed: make(chan struct{}),
	}, nil
}

// Port returns the local UDP port bound by this media session.
func (s *Session) Port() int {
	return s.conn.LocalAddr().(*net.UDPAddr).Port
}

// SetPeer sets or updates the remote RTP destination address.
func (s *Session) SetPeer(addr *net.UDPAddr) {
	if addr == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	cp := *addr
	s.peer = &cp
}

// SetAudioHandler registers a callback invoked with decoded 8 kHz PCM for
// incoming G.711 audio packets.
func (s *Session) SetAudioHandler(fn func([]int16)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.onAudio = fn
}

// DTMF returns the channel receiving decoded RFC 2833 DTMF digits.
func (s *Session) DTMF() <-chan string { return s.dtmfCh }

// Start begins reading incoming RTP packets (latching peer, decoding audio and
// RFC 2833 telephone-event digits).
func (s *Session) Start() {
	s.wg.Add(1)
	go s.readLoop()
}

func (s *Session) readLoop() {
	defer s.wg.Done()
	buf := make([]byte, maxPacket)
	for {
		n, src, err := s.conn.ReadFromUDP(buf)
		if err != nil {
			return
		}
		s.SetPeer(src)

		p, ok := ParseRTP(buf[:n])
		if !ok {
			continue
		}

		s.mu.Lock()
		dtmfPT := s.dtmfPT
		format := s.format
		onAudio := s.onAudio
		s.mu.Unlock()

		// RFC 2833 / 4733 telephone-event packet: 4-byte payload
		// [event(1)] [E|R|volume(1)] [duration(2)]. Emit on end-of-event (E=1)
		// deduplicated by RTP timestamp.
		if dtmfPT > 0 && p.PayloadType == dtmfPT && len(p.Payload) >= 4 {
			eventCode := p.Payload[0]
			endBit := p.Payload[1]&0x80 != 0
			if endBit {
				s.mu.Lock()
				dup := s.hasEvTS && s.lastEvTS == p.Timestamp
				s.lastEvTS = p.Timestamp
				s.hasEvTS = true
				s.mu.Unlock()
				if !dup {
					if digit := rfc2833Digit(eventCode); digit != "" {
						select {
						case s.dtmfCh <- digit:
						default:
						}
					}
				}
			}
			continue
		}

		if onAudio != nil && p.PayloadType == format.PayloadType {
			if samples, ok := DecodePCM(format.Codec, p.Payload); ok {
				onAudio(samples)
			}
		}
	}
}

func rfc2833Digit(code uint8) string {
	switch {
	case code <= 9:
		return string(rune('0' + code))
	case code == 10:
		return "*"
	case code == 11:
		return "#"
	case code == 12:
		return "A"
	case code == 13:
		return "B"
	case code == 14:
		return "C"
	case code == 15:
		return "D"
	default:
		return ""
	}
}

// SendPCMFrame encodes and sends one RTP audio packet to the peer.
func (s *Session) SendPCMFrame(samples []int16) error {
	if len(samples) == 0 {
		return nil
	}
	s.mu.Lock()
	peer := s.peer
	format := s.format
	seq := s.seq
	ts := s.timestamp
	ssrc := s.ssrc
	s.seq++
	s.timestamp += uint32(len(samples))
	s.mu.Unlock()

	if peer == nil {
		return nil
	}
	payload, err := EncodePCM(format.Codec, samples)
	if err != nil {
		return err
	}
	pkt := buildRTPPacket(format.PayloadType, seq, ts, ssrc, payload, false)
	_, err = s.conn.WriteToUDP(pkt, peer)
	return err
}

// PlayPCM streams 8 kHz PCM samples paced in 20 ms RTP frames until completion,
// ctx cancellation, or Session close. When loop is true, it repeats endlessly
// until canceled.
func (s *Session) PlayPCM(ctx context.Context, samples []int16, loop bool) error {
	if len(samples) == 0 {
		return nil
	}
	ticker := time.NewTicker(FrameDuration)
	defer ticker.Stop()

	offset := 0
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-s.closed:
			return nil
		case <-ticker.C:
			end := offset + FrameSamples
			if end > len(samples) {
				end = len(samples)
			}
			frame := samples[offset:end]
			if len(frame) < FrameSamples {
				padded := make([]int16, FrameSamples)
				copy(padded, frame)
				frame = padded
			}
			_ = s.SendPCMFrame(frame)
			offset += FrameSamples
			if offset >= len(samples) {
				if !loop {
					return nil
				}
				offset = 0
			}
		}
	}
}

// Record captures incoming decoded PCM audio up to maxDur (or until stopCh or
// ctx fires).
func (s *Session) Record(ctx context.Context, maxDur time.Duration, stopCh <-chan struct{}) []int16 {
	var (
		mu  sync.Mutex
		buf []int16
	)
	s.SetAudioHandler(func(samples []int16) {
		mu.Lock()
		buf = append(buf, samples...)
		mu.Unlock()
	})
	defer s.SetAudioHandler(nil)

	timer := time.NewTimer(maxDur)
	defer timer.Stop()

	select {
	case <-ctx.Done():
	case <-s.closed:
	case <-stopCh:
	case <-timer.C:
	}

	mu.Lock()
	out := append([]int16(nil), buf...)
	mu.Unlock()
	return out
}

// Close closes the RTP socket and stops the read loop.
func (s *Session) Close() error {
	var err error
	s.closeOnce.Do(func() {
		close(s.closed)
		err = s.conn.Close()
		s.wg.Wait()
	})
	return err
}

func buildRTPPacket(pt uint8, seq uint16, ts, ssrc uint32, payload []byte, marker bool) []byte {
	pkt := make([]byte, rtpMinHeader+len(payload))
	pkt[0] = 0x80 // V=2
	pkt[1] = pt & 0x7f
	if marker {
		pkt[1] |= 0x80
	}
	binary.BigEndian.PutUint16(pkt[2:4], seq)
	binary.BigEndian.PutUint32(pkt[4:8], ts)
	binary.BigEndian.PutUint32(pkt[8:12], ssrc)
	copy(pkt[rtpMinHeader:], payload)
	return pkt
}
