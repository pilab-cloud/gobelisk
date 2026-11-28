package media

import (
	"fmt"
	"net"
	"strconv"
	"strings"

	"github.com/devopshaven/gobelisk/pkg/sip/sdp"
)

// RewriteAudioAddr rewrites an SDP body so the audio stream points at addr:port.
// The connection line may be session-level or media-level; both are handled.
// Non-audio streams keep their original destination (the session-level
// connection they inherited is copied down to them before it is rewritten),
// because the relay only carries audio. A body with no audio description is
// returned unchanged.
func RewriteAudioAddr(body, addr string, port int) (string, error) {
	if strings.TrimSpace(body) == "" {
		return body, nil
	}
	crlf := strings.Contains(body, "\r\n")
	desc, err := sdp.UnmarshalSDP(strings.ReplaceAll(body, "\r\n", "\n"))
	if err != nil {
		return body, err
	}
	if len(desc.MediaDescriptions) == 0 {
		return body, nil
	}

	audio := -1
	for i := range desc.MediaDescriptions {
		if isAudio(desc.MediaDescriptions[i].MediaName) {
			audio = i
			break
		}
	}
	if audio < 0 {
		return body, nil
	}

	sessionConn := desc.Connection
	if sessionConn == "" {
		sessionConn = "IN IP4 0.0.0.0"
	}

	for i := range desc.MediaDescriptions {
		md := &desc.MediaDescriptions[i]
		if i == audio {
			name, err := withPort(md.MediaName, port)
			if err != nil {
				return body, err
			}
			md.MediaName = name
			md.Connection = rewriteConn(sessionConn, addr)
			// The RTCP port attribute would point away from the relay;
			// drop it so RTCP follows the RTP port convention.
			md.Attributes = dropAttr(md.Attributes, "rtcp:")
			continue
		}
		if md.Connection == "" {
			md.Connection = sessionConn
		}
	}
	desc.Connection = rewriteConn(sessionConn, addr)

	out := sdp.MarshalSDP(desc)
	if crlf {
		out = strings.ReplaceAll(out, "\n", "\r\n")
	}
	return out, nil
}

// AudioEndpoint returns the address and port of the first audio stream in an
// SDP body, if it has one.
func AudioEndpoint(body string) (*net.UDPAddr, bool) {
	if strings.TrimSpace(body) == "" {
		return nil, false
	}
	desc, err := sdp.UnmarshalSDP(body)
	if err != nil {
		return nil, false
	}
	for _, md := range desc.MediaDescriptions {
		if !isAudio(md.MediaName) {
			continue
		}
		fields := strings.Fields(md.MediaName)
		if len(fields) < 2 {
			return nil, false
		}
		port, err := strconv.Atoi(fields[1])
		if err != nil {
			return nil, false
		}
		conn := md.Connection
		if conn == "" {
			conn = desc.Connection
		}
		host := connHost(conn)
		ip := net.ParseIP(host)
		if ip == nil {
			// A hostname: resolve it, but never block the call on DNS.
			if ips, err := net.LookupIP(host); err == nil && len(ips) > 0 {
				ip = ips[0]
			}
		}
		if ip == nil {
			return nil, false
		}
		return &net.UDPAddr{IP: ip, Port: port}, true
	}
	return nil, false
}

// Negotiate returns the audio payload types present in both the offer and the
// answer, in the offer's preference order. An empty result means the two
// sides cannot talk without transcoding.
func Negotiate(offer, answer string) ([]uint8, error) {
	offered := audioPayloads(offer)
	answered := audioPayloads(answer)
	if len(offered) == 0 || len(answered) == 0 {
		return nil, fmt.Errorf("no audio streams to negotiate")
	}
	var common []uint8
	for _, pt := range offered {
		for _, apt := range answered {
			if pt == apt {
				common = append(common, pt)
				break
			}
		}
	}
	if len(common) == 0 {
		return nil, fmt.Errorf("no common audio payload types")
	}
	return common, nil
}

func audioPayloads(body string) []uint8 {
	desc, err := sdp.UnmarshalSDP(body)
	if err != nil {
		return nil
	}
	var out []uint8
	for _, md := range desc.MediaDescriptions {
		if !isAudio(md.MediaName) {
			continue
		}
		fields := strings.Fields(md.MediaName)
		if len(fields) < 4 {
			continue
		}
		for _, f := range fields[3:] {
			if pt, err := strconv.ParseUint(f, 10, 8); err == nil {
				out = append(out, uint8(pt))
			}
		}
	}
	return out
}

func isAudio(mediaName string) bool {
	return strings.HasPrefix(strings.ToLower(mediaName), "audio ")
}

// AudioFormatList returns the payload types of the first audio stream, in
// preference order, with rtpmap codec names resolved. Payload types without a
// usable rtpmap are reported with an empty Codec.
func AudioFormatList(body string) []Format {
	desc, err := sdp.UnmarshalSDP(strings.ReplaceAll(body, "\r\n", "\n"))
	if err != nil {
		return nil
	}
	for _, md := range desc.MediaDescriptions {
		if !isAudio(md.MediaName) {
			continue
		}
		names := make(map[uint8]Codec)
		for _, a := range md.Attributes {
			value := strings.TrimSpace(a)
			if !strings.HasPrefix(value, "rtpmap:") {
				continue
			}
			value = strings.TrimPrefix(value, "rtpmap:")
			fields := strings.Fields(value)
			if len(fields) < 2 {
				continue
			}
			pt, err := strconv.ParseUint(fields[0], 10, 8)
			if err != nil {
				continue
			}
			name := strings.ToUpper(strings.SplitN(fields[1], "/", 2)[0])
			names[uint8(pt)] = Codec(name)
		}
		fields := strings.Fields(md.MediaName)
		var out []Format
		for _, f := range fields[3:] {
			pt, err := strconv.ParseUint(f, 10, 8)
			if err != nil {
				continue
			}
			codec, ok := names[uint8(pt)]
			if !ok {
				codec = staticCodec(uint8(pt))
			}
			out = append(out, Format{PayloadType: uint8(pt), Codec: codec})
		}
		return out
	}
	return nil
}

// PreferredAudio is the first audio payload type of the stream: the codec a
// well-behaved endpoint uses for both directions.
func PreferredAudio(body string) (Format, bool) {
	list := AudioFormatList(body)
	if len(list) == 0 {
		return Format{}, false
	}
	return list[0], true
}

// staticCodec maps the RTP/AVP static payload types Gobelisk understands.
func staticCodec(pt uint8) Codec {
	switch pt {
	case 0:
		return CodecPCMU
	case 8:
		return CodecPCMA
	}
	return ""
}

// withPort replaces the port of an "m=<type> <port> ..." line.
func withPort(mediaName string, port int) (string, error) {
	fields := strings.Fields(mediaName)
	if len(fields) < 2 {
		return "", fmt.Errorf("bad media line %q", mediaName)
	}
	fields[1] = strconv.Itoa(port)
	return strings.Join(fields, " "), nil
}

// rewriteConn sets the address of a "c=IN IP4 <addr>" line, switching to IP6
// for an IPv6 address.
func rewriteConn(conn, addr string) string {
	fields := strings.Fields(conn)
	netType := "IN"
	addrType := "IP4"
	if strings.Contains(addr, ":") {
		addrType = "IP6"
	}
	if len(fields) >= 2 {
		netType = fields[0]
		// Keep an explicit IP6 type when the caller asked for it and the
		// address really is IPv6.
		if strings.EqualFold(fields[1], "IP6") && addrType == "IP6" {
			addrType = "IP6"
		}
	}
	return fmt.Sprintf("%s %s %s", netType, addrType, addr)
}

func connHost(conn string) string {
	fields := strings.Fields(conn)
	if len(fields) >= 3 {
		return fields[2]
	}
	return ""
}

func dropAttr(attrs []string, prefix string) []string {
	out := attrs[:0]
	for _, a := range attrs {
		if strings.HasPrefix(a, prefix) {
			continue
		}
		out = append(out, a)
	}
	return out
}
