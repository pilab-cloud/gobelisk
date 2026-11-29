package tenant

import (
	"testing"

	"github.com/devopshaven/gobelisk/pkg/config"
)

func sampleConfig() *Config {
	return &Config{
		Tenant: Tenant{
			ID:      "acme",
			Name:    "ACME Ltd.",
			Domains: []string{"acme.example.com"},
			Status:  StatusActive,
		},
		Endpoints: []Endpoint{
			{Number: "100", DisplayName: "Alice", Auth: EndpointAuth{Username: "100", PasswordRef: "acme/100"}},
			{Number: "200", DisplayName: "Bob"},
		},
		Trunks: []config.TrunkConfig{
			{Name: "uplink", Type: "sip", Host: "sip.example.com"},
		},
		InboundRoutes: []config.InboundRoute{
			{Name: "main", DID: "3612345*", Trunk: "uplink", Destination: "queue support"},
		},
		OutboundRoutes: []config.OutboundRoute{
			{Name: "national", Pattern: "06*", Trunk: "uplink", Cost: 10},
		},
		Dialplan: Dialplan{
			Rules: []RouteRule{{Name: "sales", Pattern: "7*", Action: "ringgroup sales"}},
			RingGroups: []RingGroup{
				{Name: "sales", Members: []string{"100", "200"}, Strategy: "round-robin"},
			},
			TimeGroups: []TimeGroup{
				{Name: "office", Windows: []TimeWindow{{Days: []string{"mon", "tue", "wed"}, Start: "09:00", End: "17:00"}}},
			},
			TimeConditions: []TimeCondition{
				{Name: "business", Group: "office", Destination: "sales", Otherwise: "500"},
			},
			Menus: []Menu{
				{Name: "main", Options: map[string]string{"1": "sales"}},
			},
		},
		Queues: []config.QueueConfig{
			{Name: "support", Members: []string{"100", "200"}, Strategy: "least-recent"},
		},
		Security: config.SecurityConfig{
			AllowedNetworks: []string{"10.0.0.0/8"},
		},
	}
}

func TestValidateAcceptsCompleteConfig(t *testing.T) {
	issues := Validate(sampleConfig())
	if HasErrors(issues) {
		t.Fatalf("unexpected errors: %+v", issues)
	}
	for _, is := range issues {
		if is.Severity == SeverityWarning {
			t.Logf("warning: %s: %s", is.Path, is.Message)
		}
	}
}

func TestValidateRejectsBrokenConfigs(t *testing.T) {
	mutations := map[string]func(*Config){
		"bad id":                func(c *Config) { c.Tenant.ID = "ACME Corp" },
		"no name":               func(c *Config) { c.Tenant.Name = "" },
		"bad status":            func(c *Config) { c.Tenant.Status = "paused" },
		"duplicate domain":      func(c *Config) { c.Tenant.Domains = []string{"a.example", "A.example."} },
		"negative limit":        func(c *Config) { c.Tenant.Limits.MaxEndpoints = -1 },
		"duplicate endpoint":    func(c *Config) { c.Endpoints = append(c.Endpoints, c.Endpoints[0]) },
		"empty endpoint":        func(c *Config) { c.Endpoints[0].Number = "" },
		"duplicate trunk":       func(c *Config) { c.Trunks = append(c.Trunks, c.Trunks[0]) },
		"invalid trunk":         func(c *Config) { c.Trunks[0].Host = "" },
		"unknown route trunk":   func(c *Config) { c.OutboundRoutes[0].Trunk = "missing" },
		"empty route pattern":   func(c *Config) { c.OutboundRoutes[0].Pattern = "" },
		"inbound unknown trunk": func(c *Config) { c.InboundRoutes[0].Trunk = "missing" },
		"empty inbound dest":    func(c *Config) { c.InboundRoutes[0].Destination = "" },
		"duplicate queue":       func(c *Config) { c.Queues = append(c.Queues, c.Queues[0]) },
		"queue without members": func(c *Config) { c.Queues[0].Members = nil },
		"bad queue strategy":    func(c *Config) { c.Queues[0].Strategy = "fastest" },
		"duplicate ring group":  func(c *Config) { c.Dialplan.RingGroups = append(c.Dialplan.RingGroups, c.Dialplan.RingGroups[0]) },
		"bad ring strategy":     func(c *Config) { c.Dialplan.RingGroups[0].Strategy = "nope" },
		"unknown time group":    func(c *Config) { c.Dialplan.TimeConditions[0].Group = "missing" },
		"empty time windows":    func(c *Config) { c.Dialplan.TimeGroups[0].Windows = nil },
		"bad weekdays":          func(c *Config) { c.Dialplan.TimeGroups[0].Windows[0].Days = []string{"funday"} },
		"bad clock":             func(c *Config) { c.Dialplan.TimeGroups[0].Windows[0].Start = "9am" },
		"condition without dest": func(c *Config) {
			c.Dialplan.TimeConditions[0].Destination = ""
			c.Dialplan.TimeConditions[0].Otherwise = ""
		},
		"duplicate menu": func(c *Config) { c.Dialplan.Menus = append(c.Dialplan.Menus, c.Dialplan.Menus[0]) },
		"bad cidr":       func(c *Config) { c.Security.AllowedNetworks = []string{"10.0.0.0/33"} },
		"empty rule":     func(c *Config) { c.Dialplan.Rules[0].Pattern = "" },
	}

	for name, mutate := range mutations {
		t.Run(name, func(t *testing.T) {
			cfg := sampleConfig()
			mutate(cfg)
			if !HasErrors(Validate(cfg)) {
				t.Errorf("Validate accepted a broken config")
			}
		})
	}
}

func TestValidateWarnsAboutUnknownMembers(t *testing.T) {
	cfg := sampleConfig()
	cfg.Queues[0].Members = append(cfg.Queues[0].Members, "999")

	issues := Validate(cfg)
	if HasErrors(issues) {
		t.Fatalf("unknown member must be a warning, got errors: %+v", issues)
	}
	found := false
	for _, is := range issues {
		if is.Severity == SeverityWarning && is.Path == "queues[0].members[2]" {
			found = true
		}
	}
	if !found {
		t.Errorf("missing warning for unknown member: %+v", issues)
	}
}

func TestValidationErrorMessage(t *testing.T) {
	err := &ValidationError{Issues: []Issue{
		{Severity: SeverityError, Path: "endpoints[0].number", Message: "is required"},
	}}
	if got := err.Error(); got == "" {
		t.Error("empty error message")
	}
}

func TestTenantHelpers(t *testing.T) {
	tr := Tenant{Domains: []string{"SIP.Example.COM."}}
	if !tr.HasDomain("sip.example.com") {
		t.Error("HasDomain did not normalize")
	}
	if tr.HasDomain("other.example") {
		t.Error("HasDomain matched a foreign domain")
	}
	if NormalizeDomain(" A.Example. ") != "a.example" {
		t.Error("NormalizeDomain")
	}
}
