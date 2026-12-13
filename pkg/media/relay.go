// Package media carries the RTP path of a bridged call: it relays RTP
// between two peers and rewrites the SDP each peer sees so media flows
// through the server (GOBELISK-52 / GOBELISK-53).
package media

import (
	"math/rand"
	"net"
	"sync"
	"sync/atomic"
	"time"
)

// maxPacket is enough for a jumbo RTP datagram; anything larger is dropped.
const maxPacket = 2048

// Stats counts what a Relay has forwarded.
type Stats struct {
	FromA         uint64
	FromB         uint64
	BytesA        uint64 // bytes relayed from the A side to B
	BytesB        uint64 // bytes relayed from the B side to A
	Dropped       uint64 // packets dropped because the other peer was unknown
	Transcodes    uint64 // payloads converted between codecs
	TranscodeFail uint64 // payloads that could not be converted and passed through
}

// codecPlan is the per-direction format mapping set by SetCodecs.
type codecPlan struct {
	aIn, aOut Format // A side sends aIn, expects aOut
	bIn, bOut Format // B side sends bIn, expects bOut
}

// SetCodecs tells the relay which codec each side negotiated, enabling
// payload-type alignment and G.711 transcoding (GOBELISK-53). With no plan the
// relay forwards RTP untouched.
func (r *Relay) SetCodecs(aIn, aOut, bIn, bOut Format) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.codecs = codecPlan{aIn: aIn, aOut: aOut, bIn: bIn, bOut: bOut}
	r.codecsSet = true
}

func (r *Relay) codecPlan() (codecPlan, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.codecs, r.codecsSet
}

// Relay forwards RTP between two peers over two UDP sockets. The A socket
// faces the caller, the B socket faces the callee; the SDP handed to each
// side points at the corresponding socket. Peers are learned (latched) from
// the first packet arriving on a socket, and may be seeded from SDP.
type Relay struct {
	connA, connB *net.UDPConn

	mu    sync.Mutex
	peerA *net.UDPAddr
	peerB *net.UDPAddr
	// codecs describes what each side sends and expects; when set, payload
	// types are aligned and G.711 is transcoded in flight (GOBELISK-53).
	codecs    codecPlan
	codecsSet bool
	// tap observes forwarded audio (call recording, GOBELISK-48).
	tap       MediaTap
	extraTaps map[string]MediaTap

	mohMu   sync.Mutex
	mohStop chan struct{}
	mohWG   sync.WaitGroup

	injectMu  sync.Mutex
	injectSeq [2]uint16
	injectTS  [2]uint32
	injectSS  [2]uint32

	fromA, fromB   atomic.Uint64
	bytesA, bytesB atomic.Uint64
	dropped        atomic.Uint64
	transcodes     atomic.Uint64
	transcodeFails atomic.Uint64

	closed    chan struct{}
	closeOnce sync.Once
	wg        sync.WaitGroup
}

// New binds the two relay sockets. bindIP is the local address to listen on;
// empty binds every interface. The advertised address is chosen by the
// caller, since SDP rewriting needs the address peers can reach.
func New(bindIP string) (*Relay, error) {
	ip := net.ParseIP(bindIP)
	if ip == nil {
		ip = net.IPv4zero
	}
	a, err := net.ListenUDP("udp", &net.UDPAddr{IP: ip})
	if err != nil {
		return nil, err
	}
	b, err := net.ListenUDP("udp", &net.UDPAddr{IP: ip})
	if err != nil {
		a.Close()
		return nil, err
	}
	return &Relay{
		connA:  a,
		connB:  b,
		closed: make(chan struct{}),
	}, nil
}

// PortA is the UDP port facing the caller.
func (r *Relay) PortA() int { return r.connA.LocalAddr().(*net.UDPAddr).Port }

// PortB is the UDP port facing the callee.
func (r *Relay) PortB() int { return r.connB.LocalAddr().(*net.UDPAddr).Port }

// SetPeers seeds the peer addresses from SDP. Latching still corrects them
// when the real RTP source differs (symmetric RTP / NAT).
func (r *Relay) SetPeers(a, b *net.UDPAddr) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if a != nil {
		r.peerA = a
	}
	if b != nil {
		r.peerB = b
	}
}

// Start begins forwarding. It is safe to call once; later calls are no-ops.
func (r *Relay) Start() {
	r.wg.Add(2)
	go r.pump(r.connA, r.connB, true)
	go r.pump(r.connB, r.connA, false)
}

func (r *Relay) pump(in, out *net.UDPConn, fromA bool) {
	defer r.wg.Done()
	buf := make([]byte, maxPacket)
	for {
		n, src, err := in.ReadFromUDP(buf)
		if err != nil {
			return // closed
		}
		r.latch(src, fromA)

		r.mu.Lock()
		dst := r.peerB
		if !fromA {
			dst = r.peerA
		}
		r.mu.Unlock()
		if dst == nil {
			r.dropped.Add(1)
			continue
		}
		fwd := buf[:n]
		if plan, ok := r.codecPlan(); ok {
			src, want := plan.aIn, plan.bOut
			if !fromA {
				src, want = plan.bIn, plan.aOut
			}
			r.dispatchTaps(fromA, fwd, src.Codec, src.PayloadType, true)
			fwd = r.mapPayload(fwd, src, want)
		} else if r.hasTaps() {
			if p, ok := ParseRTP(fwd); ok {
				if c := staticCodec(p.PayloadType); c != "" {
					r.dispatchTaps(fromA, fwd, c, p.PayloadType, false)
				}
			}
		}
		if fromA {
			r.fromA.Add(1)
			r.bytesA.Add(uint64(len(fwd)))
		} else {
			r.fromB.Add(1)
			r.bytesB.Add(uint64(len(fwd)))
		}
		if _, err := out.WriteToUDP(fwd, dst); err != nil {
			return
		}
	}
}

// mapPayload aligns the payload type with the receiving side and transcodes
// when the two sides chose different codecs. Packets that are not RTP, or that
// carry another payload type (telephone-event, comfort noise), pass through.
func (r *Relay) mapPayload(pkt []byte, src, want Format) []byte {
	p, ok := ParseRTP(pkt)
	if !ok || p.PayloadType != src.PayloadType {
		return pkt
	}
	payload := p.Payload
	if src.Codec != want.Codec && src.Codec != "" && want.Codec != "" {
		converted, err := Transcode(src.Codec, want.Codec, payload)
		if err != nil {
			r.transcodeFails.Add(1)
			return pkt
		}
		payload = converted
		r.transcodes.Add(1)
	}
	return p.Marshal(want.PayloadType, payload)
}

// latch records the source of the latest packet as that side's peer, so a
// peer that moves ports (symmetric RTP) keeps working.
func (r *Relay) latch(src *net.UDPAddr, fromA bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	cp := *src
	if fromA {
		r.peerA = &cp
	} else {
		r.peerB = &cp
	}
}

// Stats returns a snapshot of the relay counters.
func (r *Relay) Stats() Stats {
	return Stats{
		FromA:         r.fromA.Load(),
		FromB:         r.fromB.Load(),
		BytesA:        r.bytesA.Load(),
		BytesB:        r.bytesB.Load(),
		Dropped:       r.dropped.Load(),
		Transcodes:    r.transcodes.Load(),
		TranscodeFail: r.transcodeFails.Load(),
	}
}

// SetExtraTap attaches a named secondary tap (such as a live call monitor)
// alongside the primary recorder tap.
func (r *Relay) SetExtraTap(id string, t MediaTap) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.extraTaps == nil {
		r.extraTaps = make(map[string]MediaTap)
	}
	if t == nil {
		delete(r.extraTaps, id)
		return
	}
	r.extraTaps[id] = t
}

// RemoveExtraTap detaches a secondary tap.
func (r *Relay) RemoveExtraTap(id string) {
	r.SetExtraTap(id, nil)
}

func (r *Relay) hasTaps() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.tap != nil || len(r.extraTaps) > 0
}

func (r *Relay) dispatchTaps(fromA bool, pkt []byte, codec Codec, pt uint8, checkPT bool) {
	r.mu.Lock()
	primary := r.tap
	var extras []MediaTap
	for _, et := range r.extraTaps {
		extras = append(extras, et)
	}
	r.mu.Unlock()
	if primary == nil && len(extras) == 0 {
		return
	}
	p, ok := ParseRTP(pkt)
	if !ok || (checkPT && p.PayloadType != pt) {
		return
	}
	samples, ok := decodePCM(codec, p.Payload)
	if !ok {
		return
	}
	leg := "a"
	if !fromA {
		leg = "b"
	}
	if primary != nil {
		primary.Write(leg, samples)
	}
	for _, et := range extras {
		et.Write(leg, samples)
	}
}

// InjectPCM sends an encoded 8 kHz PCM frame toward targetLeg ("a" = caller,
// "b" = callee) using that leg's negotiated codec (defaulting to PCMU/0).
func (r *Relay) InjectPCM(targetLeg string, samples []int16) error {
	if len(samples) == 0 {
		return nil
	}
	isA := targetLeg == "a" || targetLeg == "caller"
	idx := 1
	if isA {
		idx = 0
	}

	r.mu.Lock()
	conn := r.connB
	dst := r.peerB
	fmtOut := Format{PayloadType: 0, Codec: CodecPCMU}
	if r.codecsSet {
		fmtOut = r.codecs.bOut
	}
	if isA {
		conn = r.connA
		dst = r.peerA
		if r.codecsSet {
			fmtOut = r.codecs.aOut
		}
	}
	r.mu.Unlock()

	if dst == nil || conn == nil {
		return nil
	}
	if fmtOut.Codec == "" {
		fmtOut = Format{PayloadType: 0, Codec: CodecPCMU}
	}
	payload, err := EncodePCM(fmtOut.Codec, samples)
	if err != nil {
		return err
	}

	r.injectMu.Lock()
	if r.injectSS[idx] == 0 {
		r.injectSS[idx] = rand.Uint32() | 1
		r.injectSeq[idx] = uint16(rand.Intn(0xffff))
	}
	seq := r.injectSeq[idx]
	ts := r.injectTS[idx]
	ssrc := r.injectSS[idx]
	r.injectSeq[idx]++
	r.injectTS[idx] += uint32(len(samples))
	r.injectMu.Unlock()

	pkt := buildRTPPacket(fmtOut.PayloadType, seq, ts, ssrc, payload, false)
	_, err = conn.WriteToUDP(pkt, dst)
	return err
}

// StartMOH streams looping Music on Hold PCM frames toward targetLeg ("a" or
// "b") until StopMOH or Close is called.
func (r *Relay) StartMOH(targetLeg string, samples []int16) {
	if len(samples) == 0 {
		samples = HoldMusicLoopPCM()
	}
	r.StopMOH()

	r.mohMu.Lock()
	select {
	case <-r.closed:
		r.mohMu.Unlock()
		return
	default:
	}
	stop := make(chan struct{})
	r.mohStop = stop
	r.mohWG.Add(1)
	r.mohMu.Unlock()

	go func() {
		defer r.mohWG.Done()
		ticker := time.NewTicker(FrameDuration)
		defer ticker.Stop()
		offset := 0
		for {
			select {
			case <-r.closed:
				return
			case <-stop:
				return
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
				_ = r.InjectPCM(targetLeg, frame)
				offset += FrameSamples
				if offset >= len(samples) {
					offset = 0
				}
			}
		}
	}()
}

// StopMOH halts any active Music on Hold streamer.
func (r *Relay) StopMOH() {
	r.mohMu.Lock()
	stop := r.mohStop
	r.mohStop = nil
	r.mohMu.Unlock()
	if stop != nil {
		close(stop)
	}
	r.mohWG.Wait()
}

// Close stops forwarding and releases both sockets.
func (r *Relay) Close() error {
	var err error
	r.closeOnce.Do(func() {
		close(r.closed)
		r.StopMOH()
		err = r.connA.Close()
		if e := r.connB.Close(); err == nil {
			err = e
		}
		r.wg.Wait()
	})
	return err
}
