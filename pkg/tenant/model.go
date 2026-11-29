// Package tenant defines the tenant-scoped configuration of a Gobelisk node.
//
// Core/node settings (listen addresses, TLS, logging, storage) live in
// pkg/config. Everything that belongs to one customer - endpoints, trunks,
// routes, dialplan resources, queues, feature and security policy - lives here
// and is persisted per tenant by pkg/store.
package tenant

import (
	"fmt"
	"strings"

	"github.com/devopshaven/gobelisk/pkg/config"
)

// ID identifies a tenant. It is stable, lowercase and safe in a path.
type ID string

// Status controls whether a tenant may register or place calls.
type Status string

const (
	StatusActive    Status = "active"
	StatusSuspended Status = "suspended"
)

// Limits caps a tenant's resources. Zero means "no limit".
type Limits struct {
	MaxEndpoints       int `yaml:"max_endpoints"`
	MaxConcurrentCalls int `yaml:"max_concurrent_calls"`
}

// Tenant is the identity and policy metadata of a tenant.
type Tenant struct {
	ID      ID       `yaml:"id"`
	Name    string   `yaml:"name"`
	Domains []string `yaml:"domains"`
	Status  Status   `yaml:"status"`
	Limits  Limits   `yaml:"limits"`
}

// Config is the complete, self-contained configuration of one tenant. The
// store persists it as an immutable revision.
type Config struct {
	Tenant Tenant `yaml:"tenant"`

	Endpoints      []Endpoint             `yaml:"endpoints"`
	Trunks         []config.TrunkConfig   `yaml:"trunks"`
	InboundRoutes  []config.InboundRoute  `yaml:"inbound_routes"`
	OutboundRoutes []config.OutboundRoute `yaml:"outbound_routes"`
	Dialplan       Dialplan               `yaml:"dialplan"`
	Queues         []config.QueueConfig   `yaml:"queues"`
	Features       config.FeatureConfig   `yaml:"features"`
	Security       config.SecurityConfig  `yaml:"security"`
	Media          config.MediaConfig     `yaml:"media"`
	Recording      config.RecordingConfig `yaml:"recording"`
}

// Endpoint is a provisioned SIP extension. It is distinct from a runtime
// registration: the endpoint is the durable definition, the registration is
// where it currently is.
type Endpoint struct {
	Number      string       `yaml:"number"`
	DisplayName string       `yaml:"display_name"`
	Enabled     *bool        `yaml:"enabled"`
	Auth        EndpointAuth `yaml:"auth"`
	Voicemail   Voicemail    `yaml:"voicemail"`
	Forward     Forward      `yaml:"forward"`
	DND         bool         `yaml:"dnd"`
	// CallWaiting nil means "use the tenant feature default".
	CallWaiting *bool `yaml:"call_waiting"`
}

// EnabledOrDefault reports whether the endpoint is active (default true).
func (e Endpoint) EnabledOrDefault() bool { return e.Enabled == nil || *e.Enabled }

// EndpointAuth points at a credential, never at a plaintext password.
type EndpointAuth struct {
	Username    string `yaml:"username"`
	PasswordRef string `yaml:"password_ref"`
}

// Voicemail is the mailbox policy of an endpoint.
type Voicemail struct {
	Enabled bool   `yaml:"enabled"`
	PINRef  string `yaml:"pin_ref"`
}

// Forward holds the endpoint's call-forwarding targets.
type Forward struct {
	Unconditional   string `yaml:"unconditional"`
	Busy            string `yaml:"busy"`
	NoAnswer        string `yaml:"no_answer"`
	NoAnswerSeconds int    `yaml:"no_answer_seconds"`
}

// Dialplan is the structured source of truth for routing decisions. The text
// dialplan format is an import/export representation only.
type Dialplan struct {
	Rules          []RouteRule     `yaml:"rules"`
	RingGroups     []RingGroup     `yaml:"ring_groups"`
	TimeGroups     []TimeGroup     `yaml:"time_groups"`
	TimeConditions []TimeCondition `yaml:"time_conditions"`
	Menus          []Menu          `yaml:"menus"`
}

// RouteRule sends a dialed pattern to an action ("queue support", "ext 100").
type RouteRule struct {
	Name    string `yaml:"name"`
	Pattern string `yaml:"pattern"`
	Action  string `yaml:"action"`
}

// RingGroup is a named set of extensions dialed as one number.
type RingGroup struct {
	Name     string   `yaml:"name"`
	Members  []string `yaml:"members"`
	Strategy string   `yaml:"strategy"`
}

// TimeGroup is a named set of clock windows.
type TimeGroup struct {
	Name    string       `yaml:"name"`
	Windows []TimeWindow `yaml:"windows"`
}

// TimeWindow is one clock range on a weekday set.
type TimeWindow struct {
	Days  []string `yaml:"days"` // mon..sun, ranges, "*", weekdays, weekends
	Start string   `yaml:"start"`
	End   string   `yaml:"end"`
}

// TimeCondition routes according to a TimeGroup.
type TimeCondition struct {
	Name        string `yaml:"name"`
	Group       string `yaml:"group"`
	Destination string `yaml:"destination"`
	Otherwise   string `yaml:"otherwise"`
	Invert      bool   `yaml:"invert"`
}

// Menu is an IVR menu.
type Menu struct {
	Name    string            `yaml:"name"`
	Prompt  string            `yaml:"prompt"`
	Options map[string]string `yaml:"options"`
}

// ValidStatus reports whether s is a known tenant status.
func (s Status) ValidStatus() bool {
	return s == StatusActive || s == StatusSuspended
}

// NormalizeDomain lowercases a SIP domain and drops a trailing dot.
func NormalizeDomain(d string) string {
	return strings.TrimSuffix(strings.ToLower(strings.TrimSpace(d)), ".")
}

// HasDomain reports whether the tenant claims the SIP domain.
func (t Tenant) HasDomain(domain string) bool {
	domain = NormalizeDomain(domain)
	for _, d := range t.Domains {
		if NormalizeDomain(d) == domain {
			return true
		}
	}
	return false
}

// String renders the tenant for logs.
func (t Tenant) String() string { return fmt.Sprintf("%s (%s)", t.ID, t.Name) }
