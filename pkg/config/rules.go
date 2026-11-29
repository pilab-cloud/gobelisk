package config

// RulesConfig configures programmable SIP rules evaluated by the expr-lang
// rule engine. Each hook list runs in order until a rule stops evaluation or
// replies immediately.
type RulesConfig struct {
	// OnRequest runs for every incoming SIP request before method dispatch.
	OnRequest []RuleConfig `yaml:"on_request"`
	// OnRegister runs for REGISTER requests after authentication and source ACLs.
	OnRegister []RuleConfig `yaml:"on_register"`
	// OnRoute runs for initial INVITE requests after inbound DID matching and
	// before dialplan/callee resolution.
	OnRoute []RuleConfig `yaml:"on_route"`
}

// RuleConfig defines a single condition-action SIP rule.
type RuleConfig struct {
	// Name identifies the rule in logs and compilation errors.
	Name string `yaml:"name"`
	// Enabled toggles the rule (nil defaults to true).
	Enabled *bool `yaml:"enabled"`
	// When is an expr-lang boolean expression evaluated against the lazy
	// request/call context. Empty means the rule always matches.
	When string `yaml:"when"`
	// Reply immediately terminates request handling with a SIP response.
	Reply *RuleReply `yaml:"reply"`
	// Destination overrides the dialed target (e.g. "100", "queue support",
	// "ringgroup sales"). Mutually exclusive with DestinationExpr.
	Destination string `yaml:"destination"`
	// DestinationExpr is an expr-lang string expression evaluated to produce
	// the dialed target when the rule matches.
	DestinationExpr string `yaml:"destination_expr"`
	// CallerID overrides the caller user presented to the callee leg.
	// Mutually exclusive with CallerIDExpr.
	CallerID string `yaml:"caller_id"`
	// CallerIDExpr is an expr-lang string expression evaluated to produce the
	// caller ID user when the rule matches.
	CallerIDExpr string `yaml:"caller_id_expr"`
	// SetHeaders adds or overrides SIP headers on forwarded requests and for
	// subsequent rules in the chain.
	SetHeaders map[string]string `yaml:"set_headers"`
	// SetHeaderExprs evaluates expr-lang string expressions for dynamic header
	// values. Keys are applied after SetHeaders.
	SetHeaderExprs map[string]string `yaml:"set_header_exprs"`
	// RemoveHeaders deletes SIP headers by name (case-insensitive).
	RemoveHeaders []string `yaml:"remove_headers"`
	// Stop halts evaluation of later rules in the same hook when this rule
	// matches. Nil defaults to true when Reply, Destination, or
	// DestinationExpr is set, and false otherwise.
	Stop *bool `yaml:"stop"`
}

// IsEnabled reports whether the rule is active (default true).
func (r RuleConfig) IsEnabled() bool {
	return r.Enabled == nil || *r.Enabled
}

// ShouldStop reports whether matching this rule stops evaluation of later rules
// in the same hook.
func (r RuleConfig) ShouldStop() bool {
	if r.Reply != nil {
		return true
	}
	if r.Stop != nil {
		return *r.Stop
	}
	return r.Destination != "" || r.DestinationExpr != ""
}

// RuleReply describes an immediate SIP response returned by a rule.
type RuleReply struct {
	Code    int               `yaml:"code"`
	Reason  string            `yaml:"reason"`
	Headers map[string]string `yaml:"headers"`
}
