package auth

import (
	"fmt"
	"os"
	"sort"
	"strings"
	"sync"

	"gopkg.in/yaml.v3"
)

// Permission names one action on one management domain:
// "<resource>:<action>", e.g. "endpoints:write" or "calls:control".
type Permission string

const (
	PermAll Permission = "*"

	// Node and tenant administration.
	PermNodeRead    Permission = "node:read"
	PermNodeWrite   Permission = "node:write"
	PermTenantRead  Permission = "tenants:read"
	PermTenantWrite Permission = "tenants:write"

	// Tenant resources.
	PermEndpointRead  Permission = "endpoints:read"
	PermEndpointWrite Permission = "endpoints:write"
	PermTrunkRead     Permission = "trunks:read"
	PermTrunkWrite    Permission = "trunks:write"
	PermRoutingRead   Permission = "routing:read"
	PermRoutingWrite  Permission = "routing:write"
	PermDialplanRead  Permission = "dialplan:read"
	PermDialplanWrite Permission = "dialplan:write"
	PermQueueRead     Permission = "queues:read"
	PermQueueWrite    Permission = "queues:write"
	PermAgentRead     Permission = "agents:read"
	PermAgentWrite    Permission = "agents:write"
	PermRoomRead      Permission = "rooms:read"
	PermRoomWrite     Permission = "rooms:write"
	PermMeetingRead   Permission = "meetings:read"
	PermMeetingWrite  Permission = "meetings:write"

	// Runtime.
	PermCallRead    Permission = "calls:read"
	PermCallControl Permission = "calls:control"
	PermTrace       Permission = "diagnostics:trace"
	PermEvents      Permission = "diagnostics:events"

	// History and artefacts.
	PermRecordingRead  Permission = "recordings:read"
	PermRecordingWrite Permission = "recordings:write"
	PermCDRRead        Permission = "cdr:read"

	// Security, users and voice tools.
	PermSecurityRead  Permission = "security:read"
	PermSecurityWrite Permission = "security:write"
	PermUserRead      Permission = "users:read"
	PermUserWrite     Permission = "users:write"
	PermAuditRead     Permission = "audit:read"
	PermVoiceUse      Permission = "voice:use"
)

// Role is a named permission set.
type Role struct {
	Name        string       `json:"name" yaml:"name"`
	Permissions []Permission `json:"permissions" yaml:"permissions"`
}

// Binding grants a role to a principal within a tenant ("*" = all tenants).
//
// Principal selectors:
//
//	"alice"          exact principal id
//	"group:acme-ops" any principal in that IdP group
//	"token:tok_1234" a specific API token
//	"*"              any authenticated principal
type Binding struct {
	Principal string `json:"principal" yaml:"principal"`
	Role      string `json:"role" yaml:"role"`
	Tenant    string `json:"tenant" yaml:"tenant"`
}

// BuiltinRoles returns the default role catalogue. Bindings reference these by
// name; custom roles can be added later.
func BuiltinRoles() map[string]Role {
	return map[string]Role{
		"platform-admin": {Name: "platform-admin", Permissions: []Permission{PermAll}},
		"tenant-admin": {Name: "tenant-admin", Permissions: []Permission{
			PermNodeRead, PermTenantRead,
			PermEndpointRead, PermEndpointWrite,
			PermTrunkRead, PermTrunkWrite,
			PermRoutingRead, PermRoutingWrite,
			PermDialplanRead, PermDialplanWrite,
			PermQueueRead, PermQueueWrite,
			PermAgentRead, PermAgentWrite,
			PermRoomRead, PermRoomWrite,
			PermMeetingRead, PermMeetingWrite,
			PermCallRead, PermCallControl,
			PermTrace, PermEvents,
			PermRecordingRead, PermRecordingWrite, PermCDRRead,
			PermSecurityRead, PermSecurityWrite,
			PermUserRead, PermUserWrite, PermVoiceUse,
		}},
		"operator": {Name: "operator", Permissions: []Permission{
			PermNodeRead, PermTenantRead,
			PermEndpointRead, PermTrunkRead, PermRoutingRead,
			PermDialplanRead, PermQueueRead, PermAgentRead,
			PermRoomRead, PermMeetingRead,
			PermCallRead, PermCallControl, PermTrace, PermEvents,
			PermRecordingRead, PermCDRRead, PermVoiceUse,
		}},
		"viewer": {Name: "viewer", Permissions: []Permission{
			PermNodeRead, PermTenantRead,
			PermEndpointRead, PermTrunkRead, PermRoutingRead,
			PermDialplanRead, PermQueueRead, PermAgentRead,
			PermRoomRead, PermMeetingRead, PermCallRead,
			PermRecordingRead, PermCDRRead,
		}},
		"auditor": {Name: "auditor", Permissions: []Permission{
			PermNodeRead, PermTenantRead, PermAuditRead, PermCDRRead, PermCallRead,
		}},
	}
}

// Policy evaluates bindings against principals.
type Policy struct {
	mu       sync.RWMutex
	roles    map[string]Role
	bindings []Binding
}

// NewPolicy creates a policy with the built-in roles and the given bindings.
func NewPolicy(bindings []Binding) (*Policy, error) {
	p := &Policy{roles: BuiltinRoles()}
	if err := p.SetBindings(bindings); err != nil {
		return nil, err
	}
	return p, nil
}

// SetBindings replaces the bindings after validating that every role exists.
func (p *Policy) SetBindings(bindings []Binding) error {
	roles := p.roles
	for i, b := range bindings {
		if strings.TrimSpace(b.Principal) == "" {
			return fmt.Errorf("binding %d: principal is required", i)
		}
		if b.Tenant == "" {
			return fmt.Errorf("binding %d: tenant is required (use * for all)", i)
		}
		if _, ok := roles[b.Role]; !ok {
			return fmt.Errorf("binding %d: unknown role %q", i, b.Role)
		}
	}
	p.mu.Lock()
	p.bindings = append([]Binding(nil), bindings...)
	p.mu.Unlock()
	return nil
}

// Bindings returns a copy of the configured bindings.
func (p *Policy) Bindings() []Binding {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return append([]Binding(nil), p.bindings...)
}

// Allow reports whether the principal holds perm for tenant.
func (p *Policy) Allow(pr *Principal, tenant string, perm Permission) bool {
	if pr == nil {
		return false
	}
	if pr.Tenant != "" && tenant != "" && pr.Tenant != tenant {
		return false
	}
	p.mu.RLock()
	defer p.mu.RUnlock()

	for _, b := range p.bindings {
		if b.Tenant != "*" && b.Tenant != tenant {
			continue
		}
		if !bindingMatches(b.Principal, pr) {
			continue
		}
		role, ok := p.roles[b.Role]
		if !ok {
			continue
		}
		for _, granted := range role.Permissions {
			if permissionMatches(granted, perm) {
				return true
			}
		}
	}
	return false
}

func bindingMatches(selector string, pr *Principal) bool {
	switch {
	case selector == "*":
		return true
	case strings.HasPrefix(selector, "group:"):
		return pr.InGroup(strings.TrimPrefix(selector, "group:"))
	case strings.HasPrefix(selector, "token:"):
		return pr.TokenID != "" && pr.TokenID == strings.TrimPrefix(selector, "token:")
	default:
		return pr.ID == selector
	}
}

// permissionMatches supports exact, "<resource>:*" and "*" grants.
func permissionMatches(granted, want Permission) bool {
	if granted == PermAll || want == "" {
		return granted == PermAll || granted == want
	}
	if granted == want {
		return true
	}
	if strings.HasSuffix(string(granted), ":*") {
		prefix := strings.TrimSuffix(string(granted), "*")
		return strings.HasPrefix(string(want), prefix)
	}
	return false
}

// policyFile is the on-disk shape of bindings.
type policyFile struct {
	Bindings []Binding `yaml:"bindings"`
}

// LoadBindings reads a bindings file. A missing file yields no bindings.
func LoadBindings(path string) ([]Binding, error) {
	if path == "" {
		return nil, nil
	}
	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	var f policyFile
	if err := yaml.Unmarshal(data, &f); err != nil {
		return nil, err
	}
	return f.Bindings, nil
}

// SaveBindings writes the bindings with 0600 permissions and an atomic rename.
func SaveBindings(path string, bindings []Binding) error {
	if path == "" {
		return fmt.Errorf("bindings path is required")
	}
	sort.SliceStable(bindings, func(i, j int) bool {
		if bindings[i].Tenant != bindings[j].Tenant {
			return bindings[i].Tenant < bindings[j].Tenant
		}
		if bindings[i].Principal != bindings[j].Principal {
			return bindings[i].Principal < bindings[j].Principal
		}
		return bindings[i].Role < bindings[j].Role
	})
	data, err := yaml.Marshal(policyFile{Bindings: bindings})
	if err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}
