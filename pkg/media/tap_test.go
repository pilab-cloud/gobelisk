package media

import (
	"net"
	"sync"
	"testing"
	"time"
)

type captureTap struct {
	mu      sync.Mutex
	legs    []string
	samples [][]int16
}

func (c *captureTap) Write(leg string, samples []int16) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.legs = append(c.legs, leg)
	c.samples = append(c.samples, append([]int16(nil), samples...))
}

func TestRelayFeedsTapDecodedPCM(t *testing.T) {
	relay, err := New("127.0.0.1")
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer relay.Close()

	caller := newUDPPeer(t)
	callee := newUDPPeer(t)
	relay.SetPeers(caller.addr, callee.addr)
	relay.SetCodecs(
		Format{PayloadType: 0, Codec: CodecPCMU}, Format{PayloadType: 0, Codec: CodecPCMU},
		Format{PayloadType: 0, Codec: CodecPCMU}, Format{PayloadType: 0, Codec: CodecPCMU},
	)
	tap := &captureTap{}
	relay.SetTap(tap)
	relay.Start()

	payload := []byte{0xff, 0x7f} // silence, small positive
	caller.send(string(makeRTP(0, payload, false)), &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: relay.PortA()})
	if got := callee.recv(time.Second); got == "" {
		t.Fatal("callee received nothing")
	}

	deadline := time.Now().Add(time.Second)
	for {
		tap.mu.Lock()
		n := len(tap.samples)
		tap.mu.Unlock()
		if n > 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("tap was not called")
		}
		time.Sleep(5 * time.Millisecond)
	}

	tap.mu.Lock()
	defer tap.mu.Unlock()
	if tap.legs[0] != "a" {
		t.Errorf("leg = %q, want a", tap.legs[0])
	}
	if len(tap.samples[0]) != 2 {
		t.Fatalf("samples = %v", tap.samples[0])
	}
	if tap.samples[0][0] != 0 {
		t.Errorf("first sample = %d, want 0 (µ-law silence)", tap.samples[0][0])
	}
}
