package auth

// Kind distinguishes a human user from an automation principal.
type Kind string

const (
	KindUser    Kind = "user"
	KindService Kind = "service"
)

// Principal is an authenticated caller of the management API.
type Principal struct {
	// ID is stable: the OIDC subject or the API token's principal name.
	ID   string `json:"id" yaml:"id"`
	Kind Kind   `json:"kind" yaml:"kind"`
	// Name is a human display name when the IdP provides one.
	Name string `json:"name,omitempty" yaml:"name,omitempty"`
	// Groups come from the IdP and can be targeted by role bindings.
	Groups []string `json:"groups,omitempty" yaml:"groups,omitempty"`
	// Tenant, when set by the IdP, restricts the principal to that tenant.
	Tenant string `json:"tenant,omitempty" yaml:"tenant,omitempty"`
	// TokenID is set for API-token principals.
	TokenID string `json:"token_id,omitempty" yaml:"token_id,omitempty"`
}

// InGroup reports whether the principal belongs to the named group.
func (p *Principal) InGroup(name string) bool {
	if p == nil {
		return false
	}
	for _, g := range p.Groups {
		if g == name {
			return true
		}
	}
	return false
}
