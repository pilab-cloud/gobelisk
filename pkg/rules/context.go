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

// ContextInput holds the raw per-message or call-event references used to
// construct a lazy Context without eager copying or map serialization.
type ContextInput struct {
	Msg     *sip.RawMessage
	Raw     []byte
	Addr    *net.UDPAddr
	Dialed  string
	Inbound bool
	State   StateReader
	Clock   func() time.Time

	// Response metadata (populated for on_response).
	Leg        string
	StatusCode int
	StatusDesc string

	// Call summary metadata (populated for on_call_end).
	CallID           string
	From             string
	Extension        string
	Trunk            string
	Queue            string
	Direction        string
	Answered         bool
	Canceled         bool
	Duration         time.Duration
	BillableDuration time.Duration
}

// Context is the thin, per-call evaluation environment passed to compiled
// expr-lang programs. Fields are derived lazily on first method call and
// cached for subsequent rules in the same hook chain.
//
// Always pass a *Context pointer to expr.Env and expr.Run so pointer-receiver
// methods remain in the method set.
type Context struct {
	msg     *sip.RawMessage
	raw     []byte
	addr    *net.UDPAddr
	state   StateReader
	clock   func() time.Time
	inbound bool

	dialed   string
	callerID string

	leg        string
	statusCode int
	statusDesc string

	callIDOverride string
	fromOverride   string
	extension      string
	queue          string
	direction      string
	answered       bool
	canceled       bool
	duration       time.Duration
	billable       time.Duration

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

// NewContext creates a lazy evaluation context for one SIP message or event.
func NewContext(in ContextInput) *Context {
	raw := in.Raw
	if len(raw) == 0 && in.Msg != nil {
		raw = in.Msg.Raw
	}
	c := &Context{
		msg:            in.Msg,
		raw:            raw,
		addr:           in.Addr,
		dialed:         in.Dialed,
		inbound:        in.Inbound,
		state:          in.State,
		clock:          in.Clock,
		leg:            in.Leg,
		statusCode:     in.StatusCode,
		statusDesc:     in.StatusDesc,
		callIDOverride: in.CallID,
		fromOverride:   in.From,
		extension:      in.Extension,
		queue:          in.Queue,
		direction:      in.Direction,
		answered:       in.Answered,
		canceled:       in.Canceled,
		duration:       in.Duration,
		billable:       in.BillableDuration,
	}
	if in.Trunk != "" {
		c.trunkName = in.Trunk
		c.trunkCached = true
	}
	return c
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
	if c.msg != nil {
		if v, ok := c.msg.Headers[name]; ok {
			return v
		}
		for k, v := range c.msg.Headers {
			if strings.EqualFold(k, name) {
				return v
			}
		}
	}
	if len(c.raw) > 0 {
		return sip.ScanHeader(c.raw, name)
	}
	return ""
}

// GetHeader is an alias for Header.
func (c *Context) GetHeader(name string) string { return c.Header(name) }

// Headers returns all values of header name (case-insensitive) in arrival
// order, preserving multi-valued headers such as Via or Route.
func (c *Context) Headers(name string) []string {
	if name == "" {
		return nil
	}
	if v, ok := c.setHeaders[name]; ok {
		return []string{v}
	}
	for k, v := range c.setHeaders {
		if strings.EqualFold(k, name) {
			return []string{v}
		}
	}
	if _, gone := c.removed[strings.ToLower(name)]; gone {
		return nil
	}
	if c.msg != nil {
		if vals := c.msg.HeaderValues(name); len(vals) > 0 {
			return vals
		}
	}
	if len(c.raw) > 0 {
		return sip.ScanHeaders(c.raw, name)
	}
	return nil
}

// HeaderAt returns the 0-based idx-th occurrence of header name, or "" when
// out of bounds.
func (c *Context) HeaderAt(name string, idx int) string {
	vals := c.Headers(name)
	if idx < 0 || idx >= len(vals) {
		return ""
	}
	return vals[idx]
}

// HasHeader reports whether header name is present and non-empty.
func (c *Context) HasHeader(name string) bool { return c.Header(name) != "" }

// From returns the raw From header value.
func (c *Context) From() string {
	if c.fromOverride != "" {
		return c.fromOverride
	}
	return c.Header("From")
}

// To returns the raw To header value.
func (c *Context) To() string { return c.Header("To") }

// CallID returns the Call-ID header value.
func (c *Context) CallID() string {
	if c.callIDOverride != "" {
		return c.callIDOverride
	}
	return c.Header("Call-ID")
}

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
		c.fromUser = uriUser(c.From())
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

// StatusCode returns the SIP response status code in on_response (0 otherwise).
func (c *Context) StatusCode() int {
	if c.statusCode != 0 {
		return c.statusCode
	}
	if c.msg != nil {
		return c.msg.StatusCode
	}
	return 0
}

// StatusDesc returns the SIP response reason phrase in on_response.
func (c *Context) StatusDesc() string {
	if c.statusDesc != "" {
		return c.statusDesc
	}
	if c.msg != nil {
		return c.msg.StatusDesc
	}
	return ""
}

// Leg returns the originating leg name ("caller" or "callee") in on_response.
func (c *Context) Leg() string { return c.leg }

// IsSuccess reports whether the SIP response code is 2xx.
func (c *Context) IsSuccess() bool {
	code := c.StatusCode()
	return code >= 200 && code < 300
}

// Answered reports whether the call was answered (on_call_end).
func (c *Context) Answered() bool { return c.answered }

// Canceled reports whether the call was canceled before answer (on_call_end).
func (c *Context) Canceled() bool { return c.canceled }

// Direction returns the call direction ("internal", "inbound", or "outbound")
// in on_call_end.
func (c *Context) Direction() string { return c.direction }

// DurationSeconds returns total call duration in seconds (on_call_end).
func (c *Context) DurationSeconds() float64 { return c.duration.Seconds() }

// BillableSeconds returns answered talk duration in seconds (on_call_end).
func (c *Context) BillableSeconds() float64 { return c.billable.Seconds() }

// Queue returns the queue name if the call entered a call queue.
func (c *Context) Queue() string { return c.queue }

// Extension returns the resolved callee extension/target for a finished call
// (on_call_end).
func (c *Context) Extension() string { return c.extension }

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
