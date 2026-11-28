package meeting

import "testing"

func TestParseBridgePeer(t *testing.T) {
	cases := []struct {
		in   string
		host string
		port int
	}{
		{"bridge.local", "bridge.local", 5060},
		{"10.0.0.50:5070", "10.0.0.50", 5070},
		{"sip:bridge.local", "bridge.local", 5060},
		{"sip:meet@10.0.0.50:5061", "10.0.0.50", 5061},
		{"sips:bridge.local;transport=tcp", "bridge.local", 5060},
		{"[2001:db8::1]:5080", "2001:db8::1", 5080},
	}
	for _, c := range cases {
		p, err := ParseBridgePeer(c.in)
		if err != nil {
			t.Errorf("ParseBridgePeer(%q): %v", c.in, err)
			continue
		}
		if p.Host != c.host || p.Port != c.port {
			t.Errorf("ParseBridgePeer(%q) = %s:%d, want %s:%d", c.in, p.Host, p.Port, c.host, c.port)
		}
	}

	for _, bad := range []string{"", "sip:", "host:notaport", "host:99999"} {
		if _, err := ParseBridgePeer(bad); err == nil {
			t.Errorf("ParseBridgePeer(%q) = nil error, want error", bad)
		}
	}
}

func TestBridgePeerCallURI(t *testing.T) {
	p, err := ParseBridgePeer("10.0.0.50:5070")
	if err != nil {
		t.Fatal(err)
	}
	if got, want := p.CallURI("room1"), "sip:room1@10.0.0.50:5070"; got != want {
		t.Errorf("CallURI = %q, want %q", got, want)
	}
	if got, want := p.String(), "10.0.0.50:5070"; got != want {
		t.Errorf("String = %q, want %q", got, want)
	}
	if addr := p.Addr(); addr == nil || addr.Port != 5070 || addr.IP.String() != "10.0.0.50" {
		t.Errorf("Addr = %v", addr)
	}
}
