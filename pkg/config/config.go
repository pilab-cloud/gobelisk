package config

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

type ServerConfig struct {
	Host    string `yaml:"host"`
	UDPPort int    `yaml:"udp_port"`
	TCPPort int    `yaml:"tcp_port"`
	TLSPort int    `yaml:"tls_port"`

	// GRPCPort is the management API port: Connect, gRPC, gRPC-Web and the
	// recording download endpoint all share it.
	GRPCPort int `yaml:"grpc_port"`
	// GRPCTLSCert/GRPCTLSKey enable TLS on the management API; GRPCCACert
	// turns it into mutual TLS. GRPCBearerToken guards every call.
	GRPCTLSCert     string `yaml:"grpc_tls_cert"`
	GRPCTLSKey      string `yaml:"grpc_tls_key"`
	GRPCCACert      string `yaml:"grpc_ca_cert"`
	GRPCBearerToken string `yaml:"grpc_bearer_token"`
}

type AuthConfig struct {
	Type  string            `yaml:"type"`
	Realm string            `yaml:"realm"`
	Users map[string]string `yaml:"users"`
}

// FeatureConfig holds call-feature toggles.
type FeatureConfig struct {
	// CallWaiting allows a second call to be delivered to an extension that is
	// already in an established call, instead of answering 486 Busy Here.
	CallWaiting bool `yaml:"call_waiting"`
	// CallWaitingExtensions overrides CallWaiting per extension.
	CallWaitingExtensions map[string]bool `yaml:"call_waiting_extensions"`
	// RingTimeoutSeconds is how long a ring group member rings before the
	// next member is tried (sequential strategies) or the call gives up
	// (simultaneous). Defaults to 20.
	RingTimeoutSeconds int `yaml:"ring_timeout_seconds"`
	// Hold is the hold/resume policy (GOBELISK-10).
	Hold HoldConfig `yaml:"hold"`
	// DNDExtensions lists extensions with Do Not Disturb enabled; incoming
	// calls to them are rejected with 603 Declined (GOBELISK-14).
	DNDExtensions []string `yaml:"dnd_extensions"`
	// CallForward holds per-extension forwarding rules (GOBELISK-15).
	CallForward map[string]ForwardConfig `yaml:"call_forward"`
	// FeatureCodes are the dialable feature codes (GOBELISK-18).
	FeatureCodes FeatureCodeConfig `yaml:"feature_codes"`
	// Park is the call-park orbit (GOBELISK-12).
	Park ParkConfig `yaml:"park"`
	// MOH controls Music on Hold (GOBELISK-56).
	MOH MOHConfig `yaml:"moh"`
	// DISA controls Direct Inward System Access & Callback (GOBELISK-17).
	DISA DISAConfig `yaml:"disa"`
}

// TrunkConfig is one provisioned trunk (GOBELISK-24). The config file is the
// durable store; management-RPC edits apply until the next reload.
type TrunkConfig struct {
	// Name uniquely identifies the trunk.
	Name string `yaml:"name"`
	// Type is "sip" (default), "pstn" or "iax". sip and pstn register over
	// SIP identically (pstn reaches the public network through a gateway);
	// iax is provisioned but its protocol is not implemented yet.
	Type string `yaml:"type"`
	// Host is the registrar / outbound proxy; Port defaults to 5060.
	Host string `yaml:"host"`
	Port int    `yaml:"port"`
	// Transport: "udp" (default) is the only one registered so far.
	Transport string `yaml:"transport"`
	// Username/Password authenticate the outbound REGISTER (digest).
	Username string `yaml:"username"`
	Password string `yaml:"password"`
	// FromDomain is the domain in From/To/Request-URI; defaults to Host.
	FromDomain string `yaml:"from_domain"`
	// CallerID overrides the From user part of outbound calls when set
	// (GOBELISK-23); an outbound route may set its own to win over this.
	CallerID string `yaml:"callerid"`
	// Enabled (default true) turns registration on or off.
	Enabled *bool `yaml:"enabled"`
	// RegisterExpires is the requested registration expiry (default 3600).
	RegisterExpires int `yaml:"register_expires"`
	// Context is the inbound destination for calls arriving on this trunk
	// (used by inbound routes, GOBELISK-20).
	Context string `yaml:"context"`
	// RetrySeconds is the delay between failed register attempts
	// (default 30).
	RetrySeconds int `yaml:"retry_seconds"`
	// HealthIntervalSeconds is how often an OPTIONS probe runs while
	// registered (default 60).
	HealthIntervalSeconds int `yaml:"health_interval_seconds"`
	// HealthTimeoutSeconds is the per-probe timeout (default 3).
	HealthTimeoutSeconds int `yaml:"health_timeout_seconds"`
}

// TrunkType returns the normalised trunk type (default "sip").
func (t TrunkConfig) TrunkType() string {
	switch strings.ToLower(strings.TrimSpace(t.Type)) {
	case "", "sip":
		return "sip"
	case "pstn":
		return "pstn"
	case "iax":
		return "iax"
	default:
		return strings.ToLower(strings.TrimSpace(t.Type))
	}
}

// Valid reports whether the trunk has the fields a registration needs.
func (t TrunkConfig) Valid() error {
	switch t.TrunkType() {
	case "sip", "pstn", "iax":
	default:
		return fmt.Errorf("unknown trunk type %q (want sip, pstn or iax)", t.Type)
	}
	if t.Name == "" {
		return fmt.Errorf("trunk name is required")
	}
	if t.TrunkType() != "iax" && t.Host == "" {
		return fmt.Errorf("trunk host is required")
	}
	return nil
}

// RegisterEnabled reports whether the trunk should register (default true).
func (t TrunkConfig) RegisterEnabled() bool { return t.Enabled == nil || *t.Enabled }

// PortOrDefault returns the SIP port (default 5060).
func (t TrunkConfig) PortOrDefault() int {
	if t.Port <= 0 {
		return 5060
	}
	return t.Port
}

// ExpiresOrDefault returns the requested expiry (default 3600, floor 2 so
// short lab values work).
func (t TrunkConfig) ExpiresOrDefault() int {
	if t.RegisterExpires <= 0 {
		return 3600
	}
	if t.RegisterExpires < 2 {
		return 2
	}
	return t.RegisterExpires
}

// RetryOrDefault returns the failed-attempt delay (default 30).
func (t TrunkConfig) RetryOrDefault() time.Duration {
	if t.RetrySeconds <= 0 {
		return 30 * time.Second
	}
	return time.Duration(t.RetrySeconds) * time.Second
}

// HealthIntervalOrDefault returns the OPTIONS probe interval (default 60).
func (t TrunkConfig) HealthIntervalOrDefault() time.Duration {
	if t.HealthIntervalSeconds <= 0 {
		return 60 * time.Second
	}
	return time.Duration(t.HealthIntervalSeconds) * time.Second
}

// HealthTimeoutOrDefault returns the per-probe timeout (default 3).
func (t TrunkConfig) HealthTimeoutOrDefault() time.Duration {
	if t.HealthTimeoutSeconds <= 0 {
		return 3 * time.Second
	}
	return time.Duration(t.HealthTimeoutSeconds) * time.Second
}

// FeatureCodeConfig lists the codes dialed as a number (GOBELISK-18).
type FeatureCodeConfig struct {
	// Enabled toggles feature-code interception; nil means on.
	Enabled *bool `yaml:"enabled"`
	// DNDOn / DNDOff toggle Do Not Disturb for the calling extension.
	DNDOn  string `yaml:"dnd_on"`
	DNDOff string `yaml:"dnd_off"`
	// Park parks the calling party in the next free orbit slot.
	Park string `yaml:"park"`
	// AgentLogin / AgentLogout toggle queue agent availability
	// (GOBELISK-43).
	AgentLogin  string `yaml:"agent_login"`
	AgentLogout string `yaml:"agent_logout"`
	// VoicemailCheck dials into the caller's own mailbox (e.g. *97).
	VoicemailCheck string `yaml:"voicemail_check"`
}

// enabled returns the effective master switch (default: on).
func (f FeatureCodeConfig) enabled() bool { return f.Enabled == nil || *f.Enabled }

// ParkConfig is the call-park orbit (GOBELISK-12): slots are plain numbers
// OrbitStart .. OrbitStart+OrbitSize-1. OrbitSize 0 disables parking.
type ParkConfig struct {
	OrbitStart     int `yaml:"orbit_start"`
	OrbitSize      int `yaml:"orbit_size"`
	TimeoutSeconds int `yaml:"timeout_seconds"`
}

// ForwardConfig is call forwarding for one extension: all three targets are
// optional dialable numbers (extensions or dialplan destinations).
type ForwardConfig struct {
	// Unconditional (CFU): every call goes straight to the target; the
	// extension is never rung, registered or not.
	Unconditional string `yaml:"unconditional"`
	// Busy (CFB): used instead of 486 when the extension is in a call and
	// call waiting is off.
	Busy string `yaml:"busy"`
	// NoAnswer (CFNA): used when the extension does not pick up within
	// NoAnswerSeconds; the ringing leg is cancelled first.
	NoAnswer string `yaml:"no_answer"`
	// NoAnswerSeconds is the ring time before the no-answer forward.
	// 0 (default) disables the no-answer target.
	NoAnswerSeconds int `yaml:"no_answer_seconds"`
}

// NoAnswerTimer returns how long the extension may ring before the
// no-answer forward kicks in, or 0 when it is not configured.
func (f ForwardConfig) NoAnswerTimer() time.Duration {
	if f.NoAnswer == "" || f.NoAnswerSeconds <= 0 {
		return 0
	}
	return time.Duration(f.NoAnswerSeconds) * time.Second
}

// HoldConfig is the hold/resume policy. A nil Enabled means "default on", so
// a zero-value config (or a YAML file without a hold section) keeps hold
// working.
type HoldConfig struct {
	// Enabled is the master switch. When false, a re-INVITE or UPDATE that
	// offers a held media stream (a=sendonly / a=recvonly / a=inactive) is
	// rejected with 403 Forbidden. Session refreshes and codec renegotiation
	// are unaffected.
	Enabled *bool `yaml:"enabled"`
	// PerExtension overrides Enabled for single extensions, keyed by
	// extension number. The extension placing the call on hold decides.
	PerExtension map[string]bool `yaml:"per_extension"`
}

// Bool returns a pointer to v, for building config values in Go.
func Bool(v bool) *bool { return &v }

// enabled returns the effective master switch (default: on).
func (h HoldConfig) enabled() bool { return h.Enabled == nil || *h.Enabled }

type Config struct {
	Server            ServerConfig  `yaml:"server"`
	Auth              AuthConfig    `yaml:"auth"`
	Features          FeatureConfig `yaml:"features"`
	DialPlan          string        `yaml:"dialplan"`
	MeetingServiceURL string        `yaml:"meeting_service_url"`
	MeetingBridgeExt  string        `yaml:"meeting_bridge_ext"`
	// MeetingBridgePeer is the SIP peer that carries meeting audio. A call to
	// a meeting is sent to sip:<meeting>@<peer>. Empty disables direct
	// meeting-peer routing (GOBELISK-52/53).
	MeetingBridgePeer string       `yaml:"meeting_bridge_peer"`
	Speech            SpeechConfig `yaml:"speech"`
	// Trunks are the provisioned SIP/PSTN/IAX trunks (GOBELISK-24). The
	// config file is the durable store; management-RPC edits apply until
	// the next reload.
	Trunks []TrunkConfig `yaml:"trunks"`
	// OutboundRoutes send matching dialed numbers to a trunk
	// (GOBELISK-21 / GOBELISK-22).
	OutboundRoutes []OutboundRoute `yaml:"outbound_routes"`
	// InboundRoutes map DIDs arriving on a trunk to a destination
	// (GOBELISK-20).
	InboundRoutes []InboundRoute `yaml:"inbound_routes"`
	// Media controls the RTP path of bridged calls (GOBELISK-52).
	Media MediaConfig `yaml:"media"`
	// Recording captures relayed call audio (GOBELISK-48).
	Recording RecordingConfig `yaml:"recording"`
	// Security holds source ACLs (GOBELISK-62).
	Security SecurityConfig `yaml:"security"`
	// CDR configures call detail record persistence (GOBELISK-49).
	CDR CDRConfig `yaml:"cdr"`
	// Queues are call queues (ACD) entered from the dialplan (GOBELISK-42).
	Queues []QueueConfig `yaml:"queues"`
	// Announcements defines audio announcements (GOBELISK-57).
	Announcements []AnnouncementConfig `yaml:"announcements"`
	// PagingGroups defines intercom/paging groups (GOBELISK-16).
	PagingGroups []PagingConfig `yaml:"paging_groups"`
	// Voicemail configures per-extension voicemail boxes and MWI (GOBELISK-31..36).
	Voicemail VoicemailConfig `yaml:"voicemail"`
	// Conferences configures moderated conference rooms (GOBELISK-37..41).
	Conferences []ConferenceConfig `yaml:"conferences"`
	// ExtensionTemplates & BulkExtensions handle bulk extension provisioning (GOBELISK-26).
	ExtensionTemplates []ExtensionTemplate  `yaml:"extension_templates"`
	BulkExtensions     []BulkExtensionRange `yaml:"bulk_extensions"`
	// Provisioning serves XML device provisioning over HTTP (GOBELISK-27).
	Provisioning ProvisioningConfig `yaml:"provisioning"`
	// Rules configures programmable SIP rules (expr-lang).
	Rules RulesConfig `yaml:"rules"`
}

// QueueConfig is one call queue: calls wait for an available member and are
// retried until MaxWaitSeconds, then overflowed (GOBELISK-42).
type QueueConfig struct {
	Name string `yaml:"name"`
	// Members are the agent extensions.
	Members []string `yaml:"members"`
	// Strategy is simultaneous, round-robin, least-recent or random
	// (default round-robin).
	Strategy string `yaml:"strategy"`
	// RingTimeoutSeconds is how long one member rings before the next is
	// tried (default: features.ring_timeout_seconds).
	RingTimeoutSeconds int `yaml:"ring_timeout_seconds"`
	// MaxWaitSeconds is how long a caller may wait in the queue (default 120).
	MaxWaitSeconds int `yaml:"max_wait_seconds"`
	// RetrySeconds is the pause between attempts when no member is
	// available (default 10).
	RetrySeconds int `yaml:"retry_seconds"`
	// Overflow is a dialable destination the caller is redirected to when
	// the wait expires; empty answers 480.
	Overflow string `yaml:"overflow"`
	// WrapUpSeconds keeps an agent unavailable for this long after a queue
	// call ends (GOBELISK-45); 0 disables wrap-up.
	WrapUpSeconds int `yaml:"wrap_up_seconds"`
}

// WrapUp is how long an agent stays unavailable after a queue call.
func (q QueueConfig) WrapUp() time.Duration {
	if q.WrapUpSeconds > 0 {
		return time.Duration(q.WrapUpSeconds) * time.Second
	}
	return 0
}

// Queue returns the queue with the given name, or nil.
func (c *Config) Queue(name string) *QueueConfig {
	if c == nil {
		return nil
	}
	for i := range c.Queues {
		if c.Queues[i].Name == name {
			return &c.Queues[i]
		}
	}
	return nil
}

// QueueStrategy maps the configured strategy to a ring strategy, defaulting to
// round-robin.
func (q QueueConfig) QueueStrategy() string {
	switch q.Strategy {
	case "simultaneous", "round-robin", "least-recent", "random":
		return q.Strategy
	default:
		return "round-robin"
	}
}

// QueueRingTimeout is how long one agent rings.
func (q QueueConfig) QueueRingTimeout(fallback time.Duration) time.Duration {
	if q.RingTimeoutSeconds > 0 {
		return time.Duration(q.RingTimeoutSeconds) * time.Second
	}
	return fallback
}

// QueueMaxWait is how long a caller may wait in the queue.
func (q QueueConfig) QueueMaxWait() time.Duration {
	if q.MaxWaitSeconds > 0 {
		return time.Duration(q.MaxWaitSeconds) * time.Second
	}
	return 120 * time.Second
}

// QueueRetry is the pause before another attempt when nobody is available.
func (q QueueConfig) QueueRetry() time.Duration {
	if q.RetrySeconds > 0 {
		return time.Duration(q.RetrySeconds) * time.Second
	}
	return 10 * time.Second
}

// CDRConfig selects where call detail records go. The default (noop) discards
// them; csv and xml append to a file; sql needs an injected database handle.
type CDRConfig struct {
	// Exporter is "noop" (default), "csv" or "xml".
	Exporter string `yaml:"exporter"`
	// Path is the output file for csv/xml exporters.
	Path string `yaml:"path"`
}

// SecurityConfig restricts which sources may register or call. Every list is
// empty by default, which leaves the PBX open exactly as before; once a list
// is set, addresses outside it are rejected with 403.
type SecurityConfig struct {
	// AllowedNetworks is the global default ACL (CIDRs, or bare addresses).
	AllowedNetworks []string `yaml:"allowed_networks"`
	// ExtensionNetworks overrides the global ACL per extension.
	ExtensionNetworks map[string][]string `yaml:"extension_networks"`
	// TrunkNetworks restricts calls arriving on a provisioned trunk.
	TrunkNetworks map[string][]string `yaml:"trunk_networks"`
	// BruteForce enables rate-limiting on failed SIP registrations/auth (GOBELISK-62).
	BruteForce BruteForceConfig `yaml:"brute_force"`
	// EnforceSRTP rejects plain RTP/AVP offers lacking crypto/SAVP (GOBELISK-62).
	EnforceSRTP bool `yaml:"enforce_srtp"`
	// AuditLogPath appends JSON security audit events when set (GOBELISK-62).
	AuditLogPath string `yaml:"audit_log_path"`
}

// RecordingConfig controls call recording. Recording needs the media relay
// (media.relay), because only relayed audio can be captured.
type RecordingConfig struct {
	// Enabled turns recording on for every relayed direct call.
	Enabled bool `yaml:"enabled"`
	// Dir is where the WAV files are written (default "recordings").
	Dir string `yaml:"dir"`
}

// MediaConfig controls RTP relay (GOBELISK-52). With Relay on, the server
// rewrites each leg's SDP to point at a relay socket, so media flows through
// the PBX instead of directly between the endpoints. That is what lets a SIP
// caller be bridged to an SFU peer that cannot reach the caller directly.
type MediaConfig struct {
	// Relay turns SDP rewriting and RTP relaying on.
	Relay bool `yaml:"relay"`
	// BindIP is the local address the relay sockets bind to (default: all
	// interfaces).
	BindIP string `yaml:"bind_ip"`
	// PublicIP is the address advertised in the rewritten SDP when the
	// server is behind NAT; empty advertises the server's local IP.
	PublicIP string `yaml:"public_ip"`
}

// MatchPattern matches a dialed number against a route pattern: a trailing
// "*" makes it a prefix match ("0*" matches 0630...), otherwise the pattern
// must match exactly; "*" alone matches everything.
func MatchPattern(pattern, value string) bool {
	if strings.HasSuffix(pattern, "*") {
		return strings.HasPrefix(value, strings.TrimSuffix(pattern, "*"))
	}
	return pattern == value
}

// OutboundRoute sends matching dialed numbers to a trunk (GOBELISK-21).
type OutboundRoute struct {
	Name string `yaml:"name"`
	// Pattern: exact digits or a trailing-* prefix pattern.
	Pattern string `yaml:"pattern"`
	// Trunk is the trunk name to dial out on.
	Trunk string `yaml:"trunk"`
	// PrefixStrip removes leading digits before dialing (e.g. strip the
	// "0" trunk access code).
	PrefixStrip int `yaml:"prefix_strip"`
	// Cost ranks routes for least-cost routing: lower wins, ties keep the
	// config order (GOBELISK-22).
	Cost int `yaml:"cost"`
	// CallerID overrides the From user part presented to the trunk when
	// set (GOBELISK-23); empty falls back to the trunk's callerid, then
	// to the original caller.
	CallerID string `yaml:"callerid"`
}

// Match reports whether dialed goes out on this route.
func (r OutboundRoute) Match(dialed string) bool { return MatchPattern(r.Pattern, dialed) }

// InboundRoute maps a DID arriving on a trunk to a destination
// (GOBELISK-20).
type InboundRoute struct {
	Name string `yaml:"name"`
	// DID: exact digits or a trailing-* prefix pattern.
	DID string `yaml:"did"`
	// Trunk restricts the route to one trunk; empty matches any trunk.
	Trunk string `yaml:"trunk"`
	// Destination is a dialable target: extension, ring group, IVR menu...
	Destination string `yaml:"destination"`
	// CIDStrip removes that many leading digits from the caller's number
	// and CIDPrefix is prepended afterwards, so the destination sees the
	// rewritten caller ID (GOBELISK-23). Both zero = no rewrite.
	CIDStrip  int    `yaml:"cid_strip"`
	CIDPrefix string `yaml:"cid_prefix"`
}

// Match reports whether this DID belongs to the route.
func (r InboundRoute) Match(did string) bool { return MatchPattern(r.DID, did) }

// RingTimeout returns the configured ring timeout, falling back to the default.
func (c *Config) RingTimeout() time.Duration {
	secs := c.Features.RingTimeoutSeconds
	if secs <= 0 {
		secs = 20
	}
	return time.Duration(secs) * time.Second
}

// CallWaitingEnabled reports whether call waiting is enabled for an extension.
func (c *Config) CallWaitingEnabled(ext string) bool {
	if c == nil {
		return false
	}
	if v, ok := c.Features.CallWaitingExtensions[ext]; ok {
		return v
	}
	return c.Features.CallWaiting
}

// HoldEnabled reports whether an extension may place a call on hold
// (GOBELISK-10). Defaults to true.
func (c *Config) HoldEnabled(ext string) bool {
	if c == nil {
		return true
	}
	if v, ok := c.Features.Hold.PerExtension[ext]; ok {
		return v
	}
	return c.Features.Hold.enabled()
}

// DNDEnabled reports whether an extension has Do Not Disturb on (GOBELISK-14).
func (c *Config) DNDEnabled(ext string) bool {
	if c == nil {
		return false
	}
	for _, e := range c.Features.DNDExtensions {
		if e == ext {
			return true
		}
	}
	return false
}

// Forward returns the call-forwarding rules of an extension (GOBELISK-15).
func (c *Config) Forward(ext string) ForwardConfig {
	if c == nil {
		return ForwardConfig{}
	}
	return c.Features.CallForward[ext]
}

// FeatureCodesEnabled reports whether feature codes are intercepted (GOBELISK-18).
func (c *Config) FeatureCodesEnabled() bool {
	return c == nil || c.Features.FeatureCodes.enabled()
}

// ParkSlot maps a dialed number to a zero-based orbit slot, if it is inside
// the park orbit (GOBELISK-12).
func (c *Config) ParkSlot(ext string) (int, bool) {
	if c == nil || c.Features.Park.OrbitSize <= 0 {
		return 0, false
	}
	n, err := strconv.Atoi(ext)
	if err != nil {
		return 0, false
	}
	slot := n - c.Features.Park.OrbitStart
	if slot < 0 || slot >= c.Features.Park.OrbitSize {
		return 0, false
	}
	return slot, true
}

// ParkNumber returns the dialable number of an orbit slot.
func (c *Config) ParkNumber(slot int) string {
	if c == nil {
		return strconv.Itoa(slot)
	}
	return strconv.Itoa(c.Features.Park.OrbitStart + slot)
}

// ParkTimeout is how long a call may wait parked before it is hung up.
func (c *Config) ParkTimeout() time.Duration {
	if c == nil || c.Features.Park.TimeoutSeconds <= 0 {
		return 300 * time.Second
	}
	return time.Duration(c.Features.Park.TimeoutSeconds) * time.Second
}

func Default() *Config {
	return &Config{
		Server: ServerConfig{
			Host:    "0.0.0.0",
			UDPPort: 15060,
			TCPPort: 15060,
			TLSPort: 15061,

			GRPCPort: 9090,
		},
		Auth: AuthConfig{
			Type:  "none",
			Realm: "gobelisk",
			Users: map[string]string{},
		},
		Features: FeatureConfig{
			CallWaiting:           true,
			CallWaitingExtensions: map[string]bool{},
			RingTimeoutSeconds:    20,
			Hold: HoldConfig{
				Enabled:      Bool(true),
				PerExtension: map[string]bool{},
			},
			DNDExtensions: []string{},
			CallForward:   map[string]ForwardConfig{},
			FeatureCodes: FeatureCodeConfig{
				Enabled:        Bool(true),
				DNDOn:          "*78",
				DNDOff:         "*79",
				Park:           "*70",
				AgentLogin:     "*81",
				AgentLogout:    "*82",
				VoicemailCheck: "*97",
			},
			Park: ParkConfig{
				OrbitStart:     701,
				OrbitSize:      10,
				TimeoutSeconds: 300,
			},
		},
		Recording: RecordingConfig{Dir: "recordings"},
	}
}

func Load(path string) (*Config, error) {
	cfg := Default()
	if path == "" {
		if envPath := os.Getenv("GOBELISK_CONFIG"); envPath != "" {
			path = envPath
		} else {
			homeDir, _ := os.UserHomeDir()
			candidates := []string{
				"gobelisk.yaml",
				"config.yaml",
				filepath.Join(homeDir, ".gobelisk", "config.yaml"),
			}
			for _, cand := range candidates {
				if _, err := os.Stat(cand); err == nil {
					path = cand
					break
				}
			}
		}
	}
	if path == "" {
		return cfg, nil
	}
	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return cfg, nil
		}
		return nil, err
	}
	if err := yaml.Unmarshal(data, cfg); err != nil {
		return nil, fmt.Errorf("parse config: %w", err)
	}
	if cfg.Server.UDPPort == 0 {
		cfg.Server.UDPPort = 15060
	}
	if cfg.Server.TCPPort == 0 {
		cfg.Server.TCPPort = cfg.Server.UDPPort
	}
	if cfg.Server.TLSPort == 0 {
		cfg.Server.TLSPort = 15061
	}
	if err := cfg.ExpandExtensionTemplates(); err != nil {
		return nil, err
	}
	if err := cfg.ValidateSecurity(); err != nil {
		return nil, err
	}
	return cfg, nil
}
