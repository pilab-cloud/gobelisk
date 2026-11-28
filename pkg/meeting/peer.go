package meeting

import (
	"fmt"
	"net"
	"strconv"
	"strings"
)

// DefaultBridgePort is the SIP port used when a bridge peer does not name one.
const DefaultBridgePort = 5060

// BridgePeer is the SIP peer that carries meeting audio. Calls are sent to it
// as `sip:<target>@<host>:<port>`, where target comes from the meeting or the
// access code. The peer is a plain SIP UAS, so no registration is involved.
type BridgePeer struct {
	Host string
	Port int
}

// ParseBridgePeer accepts "host", "host:port", "sip:host:port" or a full
// "sip:user@host:port" URI; the user part, when present, is ignored because the
// meeting target always becomes the user part of the outgoing call.
func ParseBridgePeer(s string) (*BridgePeer, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return nil, fmt.Errorf("meeting bridge peer is empty")
	}

	// Strip a URI scheme and any parameters.
	lower := strings.ToLower(s)
	switch {
	case strings.Contains(s, "://"):
		s = s[strings.Index(s, "://")+3:]
	case strings.HasPrefix(lower, "sips:"):
		s = s[5:]
	case strings.HasPrefix(lower, "sip:"):
		s = s[4:]
	}
	if i := strings.IndexAny(s, ";?"); i >= 0 {
		s = s[:i]
	}
	// Drop the URI user part.
	if i := strings.LastIndex(s, "@"); i >= 0 {
		s = s[i+1:]
	}
	if s == "" {
		return nil, fmt.Errorf("meeting bridge peer has no host")
	}

	host, port := s, DefaultBridgePort
	if h, p, err := net.SplitHostPort(s); err == nil {
		host = h
		n, err := strconv.Atoi(p)
		if err != nil || n <= 0 || n > 65535 {
			return nil, fmt.Errorf("invalid meeting bridge port %q", p)
		}
		port = n
	} else if strings.Count(s, ":") == 1 {
		// host:port where SplitHostPort failed means a bad port.
		return nil, fmt.Errorf("invalid meeting bridge peer %q", s)
	}
	if host == "" {
		return nil, fmt.Errorf("meeting bridge peer has no host")
	}
	return &BridgePeer{Host: host, Port: port}, nil
}

// Addr returns the UDP address calls to this peer go to. The host must be an
// IP address or resolvable when the call is made; resolution happens lazily in
// the PBX.
func (p *BridgePeer) Addr() *net.UDPAddr {
	if p == nil {
		return nil
	}
	ip := net.ParseIP(p.Host)
	if ip == nil {
		if ips, err := net.LookupIP(p.Host); err == nil && len(ips) > 0 {
			ip = ips[0]
		}
	}
	if ip == nil {
		return nil
	}
	return &net.UDPAddr{IP: ip, Port: p.Port}
}

// CallURI builds the Request-URI for a meeting call: the target becomes the
// user part.
func (p *BridgePeer) CallURI(target string) string {
	if p == nil {
		return ""
	}
	target = strings.TrimSpace(target)
	return fmt.Sprintf("sip:%s@%s", target, net.JoinHostPort(p.Host, strconv.Itoa(p.Port)))
}

// String renders the peer for logs.
func (p *BridgePeer) String() string {
	if p == nil {
		return ""
	}
	return net.JoinHostPort(p.Host, strconv.Itoa(p.Port))
}
