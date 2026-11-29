package rules

import (
	"net"
	"strings"
	"time"

	"github.com/devopshaven/gobelisk/pkg/sip"
)

// StateReader exposes read-only PBX state for lazy evaluation by rule
// expressions. Implementations must be safe for concurrent calls from SIP
// worker goroutines.
type StateReader interface {
	IsRegistered(ext string) bool
	IsBusy(ext string) bool
	IsDND(ext string) bool
	TrunkByAddr(addr *net.UDPAddr) string
}

// ContextInput holds the raw per-message references used to construct a lazy
// Context without eager copying or map serialization.
type ContextInput struct {
	Msg     *sip.RawMessage
	Addr    *net.UDPAddr
	Dialed  string
	Inbound bool
	State   StateReader
	Clock   func() time.Time
}

// Context is the thin, per-call evaluation environment passed to compiled
// expr-lang programs. Fields are derived lazily on first method call and
// cached for subsequent rules in the same hook chain.
//
// Always pass a *Context pointer to expr.Env and expr.Run so pointer-receiver
// methods remain in the method set.
type Context struct {
	msg     *sip.RawMessage
	addr    *net.UDPAddr
	state   StateReader
	clock   func() time.Time
	inbound bool

	dialed   string
	callerID string

	// Lazily populated caches to avoid duplicate URI/IP parsing across rules.
	fromCached   bool
	fromUser     string
	toCached     bool
	toUser       string
	targetCached bool
	targetUser   string
	ipCached     bool
	sourceIP     string
	trunkCached  bool
	trunkName    string
	nowCached    bool
	now          time.Time

	// Pending header mutations (nil unless a rule modifies headers).
	setHeaders map[string]string
	removed    map[string]struct{}
}

// NewContext creates a lazy evaluation context for one SIP message.
func NewContext(in ContextInput) *Context {
	return &Context{
		msg:     in.Msg,
		addr:    in.Addr,
		dialed:  in.Dialed,
		inbound: in.Inbound,
		state:   in.State,
		clock:   in.Clock,
	}
}

// Method returns the SIP request method (for example "INVITE" or "REGISTER").
func (c *Context) Method() string {
	if c.msg == nil {
		return ""
	}
	return c.msg.Method
}

// RequestURI returns the raw Request-URI from the SIP start line.
func (c *Context) RequestURI() string {
	if c.msg == nil {
		return ""
	}
	return c.msg.Target
}

// Header returns the value of header name (case-insensitive), reflecting any
// prior set_headers or remove_headers mutations applied during this evaluation.
func (c *Context) Header(name string) string {
	if name == "" {
		return ""
	}
	if v, ok := c.setHeaders[name]; ok {
		return v
	}
	for k, v := range c.setHeaders {
		if strings.EqualFold(k, name) {
			return v
		}
	}
	if _, gone := c.removed[strings.ToLower(name)]; gone {
		return ""
	}
	if c.msg == nil {
		return ""
	}
	if v, ok := c.msg.Headers[name]; ok {
		return v
	}
	for k, v := range c.msg.Headers {
		if strings.EqualFold(k, name) {
			return v
		}
	}
	return ""
}

// GetHeader is an alias for Header.
func (c *Context) GetHeader(name string) string { return c.Header(name) }

// HasHeader reports whether header name is present and non-empty.
func (c *Context) HasHeader(name string) bool { return c.Header(name) != "" }

// From returns the raw From header value.
func (c *Context) From() string { return c.Header("From") }

// To returns the raw To header value.
func (c *Context) To() string { return c.Header("To") }

// CallID returns the Call-ID header value.
func (c *Context) CallID() string { return c.Header("Call-ID") }

// Body returns the raw SIP message body (for example SDP).
func (c *Context) Body() string {
	if c.msg == nil {
		return ""
	}
	return c.msg.Body
}

// FromUser lazily extracts and caches the user part of the From URI.
func (c *Context) FromUser() string {
	if !c.fromCached {
		c.fromUser = uriUser(c.Header("From"))
		c.fromCached = true
	}
	return c.fromUser
}

// ToUser lazily extracts and caches the user part of the To URI.
func (c *Context) ToUser() string {
	if !c.toCached {
		c.toUser = uriUser(c.Header("To"))
		c.toCached = true
	}
	return c.toUser
}

// TargetUser lazily extracts and caches the user part of the Request-URI.
func (c *Context) TargetUser() string {
	if !c.targetCached {
		if c.msg != nil {
			c.targetUser = uriUser(c.msg.Target)
		}
		c.targetCached = true
	}
	return c.targetUser
}

// Dialed returns the current destination target being routed (or TargetUser
// when no explicit dialed target was provided).
func (c *Context) Dialed() string {
	if c.dialed != "" {
		return c.dialed
	}
	return c.TargetUser()
}

// CallerID returns the effective caller user (overridden value if a prior
// rule set caller_id, otherwise FromUser).
func (c *Context) CallerID() string {
	if c.callerID != "" {
		return c.callerID
	}
	return c.FromUser()
}

// Inbound reports whether the call arrived on a provisioned trunk and matched
// an inbound route.
func (c *Context) Inbound() bool { return c.inbound }

// SourceIP lazily formats and caches the peer IP address.
func (c *Context) SourceIP() string {
	if !c.ipCached {
		if c.addr != nil && c.addr.IP != nil {
			c.sourceIP = c.addr.IP.String()
		}
		c.ipCached = true
	}
	return c.sourceIP
}

// SourcePort returns the peer UDP/TCP port, or 0 when unavailable.
func (c *Context) SourcePort() int {
	if c.addr == nil {
		return 0
	}
	return c.addr.Port
}

// InCIDR reports whether the peer IP falls inside cidr (which may be a CIDR
// block like "10.0.0.0/8" or a single IP address like "192.168.1.10").
func (c *Context) InCIDR(cidr string) bool {
	if c.addr == nil || c.addr.IP == nil {
		return false
	}
	cidr = strings.TrimSpace(cidr)
	if cidr == "" {
		return false
	}
	ip := c.addr.IP
	if v4 := ip.To4(); v4 != nil {
		ip = v4
	}
	if !strings.Contains(cidr, "/") {
		target := net.ParseIP(cidr)
		return target != nil && ip.Equal(target)
	}
	_, network, err := net.ParseCIDR(cidr)
	if err != nil {
		return false
	}
	return network.Contains(ip)
}

// Trunk lazily looks up and caches the matched trunk name for the source
// address, returning "" when the request did not arrive from a trunk.
func (c *Context) Trunk() string {
	if !c.trunkCached {
		if c.state != nil && c.addr != nil {
			c.trunkName = c.state.TrunkByAddr(c.addr)
		}
		c.trunkCached = true
	}
	return c.trunkName
}

// IsTrunk reports whether the request arrived from a provisioned trunk.
func (c *Context) IsTrunk() bool { return c.Trunk() != "" }

// IsRegistered reports whether ext currently has an active registration.
func (c *Context) IsRegistered(ext string) bool {
	return c.state != nil && c.state.IsRegistered(ext)
}

// IsBusy reports whether ext currently has an active call.
func (c *Context) IsBusy(ext string) bool {
	return c.state != nil && c.state.IsBusy(ext)
}

// IsDND reports whether ext currently has Do Not Disturb enabled.
func (c *Context) IsDND(ext string) bool {
	return c.state != nil && c.state.IsDND(ext)
}

// Hour returns the current local hour (0..23).
func (c *Context) Hour() int { return c.nowTime().Hour() }

// Minute returns the current minute within the hour (0..59).
func (c *Context) Minute() int { return c.nowTime().Minute() }

// Weekday returns the lowercase three-letter weekday ("sun".."sat").
func (c *Context) Weekday() string {
	names := [...]string{"sun", "mon", "tue", "wed", "thu", "fri", "sat"}
	return names[c.nowTime().Weekday()]
}

// TimeHHMM returns the current 24-hour clock time formatted as "HH:MM".
func (c *Context) TimeHHMM() string { return c.nowTime().Format("15:04") }

func (c *Context) nowTime() time.Time {
	if !c.nowCached {
		if c.clock != nil {
			c.now = c.clock()
		} else {
			c.now = time.Now()
		}
		c.nowCached = true
	}
	return c.now
}

func (c *Context) setHeaderOverride(name, value string) {
	if name == "" {
		return
	}
	if c.removed != nil {
		delete(c.removed, strings.ToLower(name))
	}
	if c.setHeaders == nil {
		c.setHeaders = make(map[string]string)
	}
	for k := range c.setHeaders {
		if strings.EqualFold(k, name) && k != name {
			delete(c.setHeaders, k)
		}
	}
	c.setHeaders[name] = value
}

func (c *Context) removeHeaderOverride(name string) {
	if name == "" {
		return
	}
	for k := range c.setHeaders {
		if strings.EqualFold(k, name) {
			delete(c.setHeaders, k)
		}
	}
	if c.removed == nil {
		c.removed = make(map[string]struct{})
	}
	c.removed[strings.ToLower(name)] = struct{}{}
}

func uriUser(uri string) string {
	uri = strings.TrimSpace(uri)
	uri = strings.Trim(uri, "<>")
	if !strings.Contains(uri, "@") {
		return ""
	}
	lower := strings.ToLower(uri)
	if i := strings.Index(lower, "sips:"); i >= 0 {
		uri = uri[i+5:]
	} else if i := strings.Index(lower, "sip:"); i >= 0 {
		uri = uri[i+4:]
	}
	if i := strings.Index(uri, "@"); i >= 0 {
		uri = uri[:i]
	}
	if i := strings.Index(uri, ";"); i >= 0 {
		uri = uri[:i]
	}
	if i := strings.Index(uri, ">"); i >= 0 {
		uri = uri[:i]
	}
	return strings.TrimSpace(uri)
}
