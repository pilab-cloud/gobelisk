package tenant

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"

	"github.com/devopshaven/gobelisk/pkg/config"
)

// Severity classifies a validation issue.
type Severity string

const (
	SeverityError   Severity = "error"
	SeverityWarning Severity = "warning"
)

// Issue is one validation finding. Path is a dotted location such as
// "endpoints[2].number" so a UI can point at the offending field.
type Issue struct {
	Severity Severity `json:"severity" yaml:"severity"`
	Path     string   `json:"path" yaml:"path"`
	Message  string   `json:"message" yaml:"message"`
}

// ValidationError is returned when a configuration has error-level issues.
type ValidationError struct {
	Issues []Issue
}

func (e *ValidationError) Error() string {
	if e == nil || len(e.Issues) == 0 {
		return "invalid tenant configuration"
	}
	msgs := make([]string, 0, len(e.Issues))
	for _, is := range e.Issues {
		msgs = append(msgs, is.Path+": "+is.Message)
	}
	return "invalid tenant configuration: " + strings.Join(msgs, "; ")
}

// HasErrors reports whether any issue blocks applying the configuration.
func HasErrors(issues []Issue) bool {
	for _, is := range issues {
		if is.Severity == SeverityError {
			return true
		}
	}
	return false
}

var tenantIDPattern = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)

var ringStrategies = map[string]bool{
	"":             true, // simultaneous
	"simultaneous": true,
	"round-robin":  true,
	"least-recent": true,
	"random":       true,
}

// Validate checks a tenant configuration for errors and warnings. It never
// mutates the configuration.
func Validate(cfg *Config) []Issue {
	if cfg == nil {
		return []Issue{{Severity: SeverityError, Path: "tenant", Message: "configuration is nil"}}
	}

	var issues []Issue
	addErr := func(path, format string, args ...any) {
		issues = append(issues, Issue{Severity: SeverityError, Path: path, Message: fmt.Sprintf(format, args...)})
	}
	addWarn := func(path, format string, args ...any) {
		issues = append(issues, Issue{Severity: SeverityWarning, Path: path, Message: fmt.Sprintf(format, args...)})
	}

	t := &cfg.Tenant
	if !tenantIDPattern.MatchString(string(t.ID)) {
		addErr("tenant.id", "must be lowercase letters, digits or dashes (got %q)", t.ID)
	}
	if strings.TrimSpace(t.Name) == "" {
		addErr("tenant.name", "is required")
	}
	if t.Status != "" && !t.Status.ValidStatus() {
		addErr("tenant.status", "must be active or suspended (got %q)", t.Status)
	}
	domains := map[string]bool{}
	for i, d := range t.Domains {
		nd := NormalizeDomain(d)
		if nd == "" {
			addErr(fmt.Sprintf("tenant.domains[%d]", i), "is empty")
			continue
		}
		if domains[nd] {
			addErr(fmt.Sprintf("tenant.domains[%d]", i), "duplicate domain %q", nd)
		}
		domains[nd] = true
	}
	if t.Limits.MaxEndpoints < 0 {
		addErr("tenant.limits.max_endpoints", "must not be negative")
	}
	if t.Limits.MaxConcurrentCalls < 0 {
		addErr("tenant.limits.max_concurrent_calls", "must not be negative")
	}

	endpoints := validateEndpoints(cfg.Endpoints, addErr, addWarn)
	validateTrunks(cfg.Trunks, addErr)
	validateRoutes(cfg, addErr)
	validateQueues(cfg.Queues, endpoints, addErr, addWarn)
	validateDialplan(&cfg.Dialplan, endpoints, addErr, addWarn)
	validateSecurity(&cfg.Security, addErr)
	return issues
}

func validateEndpoints(eps []Endpoint, addErr, addWarn func(string, string, ...any)) map[string]bool {
	seen := map[string]bool{}
	for i, e := range eps {
		path := fmt.Sprintf("endpoints[%d]", i)
		num := strings.TrimSpace(e.Number)
		if num == "" {
			addErr(path+".number", "is required")
			continue
		}
		if seen[num] {
			addErr(path+".number", "duplicate endpoint %q", num)
		}
		seen[num] = true

		if e.Forward.NoAnswerSeconds < 0 {
			addErr(path+".forward.no_answer_seconds", "must not be negative")
		}
		for field, target := range map[string]string{
			"unconditional": e.Forward.Unconditional,
			"busy":          e.Forward.Busy,
			"no_answer":     e.Forward.NoAnswer,
		} {
			if target == num {
				addWarn(path+".forward."+field, "forwards to itself")
			}
		}
		if e.Voicemail.Enabled && e.Voicemail.PINRef == "" {
			addWarn(path+".voicemail.pin_ref", "voicemail is enabled without a PIN reference")
		}
	}
	return seen
}

func validateTrunks(trunks []config.TrunkConfig, addErr func(string, string, ...any)) {
	seen := map[string]bool{}
	for i, tc := range trunks {
		path := fmt.Sprintf("trunks[%d]", i)
		name := strings.TrimSpace(tc.Name)
		if name == "" {
			addErr(path+".name", "is required")
			continue
		}
		if seen[name] {
			addErr(path+".name", "duplicate trunk %q", name)
		}
		seen[name] = true
		if err := tc.Valid(); err != nil {
			addErr(path, "%v", err)
		}
	}
}

func validateRoutes(cfg *Config, addErr func(string, string, ...any)) {
	trunks := map[string]bool{}
	for _, tc := range cfg.Trunks {
		trunks[strings.TrimSpace(tc.Name)] = true
	}
	names := map[string]bool{}
	for i, r := range cfg.InboundRoutes {
		path := fmt.Sprintf("inbound_routes[%d]", i)
		if strings.TrimSpace(r.Name) == "" {
			addErr(path+".name", "is required")
		} else if names["in:"+r.Name] {
			addErr(path+".name", "duplicate inbound route %q", r.Name)
		}
		names["in:"+r.Name] = true
		if strings.TrimSpace(r.DID) == "" {
			addErr(path+".did", "is required")
		}
		if strings.TrimSpace(r.Destination) == "" {
			addErr(path+".destination", "is required")
		}
		if r.Trunk != "" && !trunks[r.Trunk] {
			addErr(path+".trunk", "unknown trunk %q", r.Trunk)
		}
		if r.CIDStrip < 0 {
			addErr(path+".cid_strip", "must not be negative")
		}
	}
	for i, r := range cfg.OutboundRoutes {
		path := fmt.Sprintf("outbound_routes[%d]", i)
		if strings.TrimSpace(r.Name) == "" {
			addErr(path+".name", "is required")
		} else if names["out:"+r.Name] {
			addErr(path+".name", "duplicate outbound route %q", r.Name)
		}
		names["out:"+r.Name] = true
		if strings.TrimSpace(r.Pattern) == "" {
			addErr(path+".pattern", "is required")
		}
		if r.Trunk == "" {
			addErr(path+".trunk", "is required")
		} else if !trunks[r.Trunk] {
			addErr(path+".trunk", "unknown trunk %q", r.Trunk)
		}
		if r.PrefixStrip < 0 {
			addErr(path+".prefix_strip", "must not be negative")
		}
	}
}

func validateQueues(queues []config.QueueConfig, endpoints map[string]bool, addErr, addWarn func(string, string, ...any)) {
	seen := map[string]bool{}
	for i, q := range queues {
		path := fmt.Sprintf("queues[%d]", i)
		name := strings.TrimSpace(q.Name)
		if name == "" {
			addErr(path+".name", "is required")
			continue
		}
		if seen[name] {
			addErr(path+".name", "duplicate queue %q", name)
		}
		seen[name] = true
		if len(q.Members) == 0 {
			addErr(path+".members", "at least one member is required")
		}
		if !ringStrategies[q.Strategy] {
			addErr(path+".strategy", "unknown strategy %q", q.Strategy)
		}
		if q.MaxWaitSeconds < 0 {
			addErr(path+".max_wait_seconds", "must not be negative")
		}
		for j, m := range q.Members {
			if !endpoints[m] {
				addWarn(fmt.Sprintf("%s.members[%d]", path, j), "agent %q is not a provisioned endpoint", m)
			}
		}
	}
}

func validateDialplan(dp *Dialplan, endpoints map[string]bool, addErr, addWarn func(string, string, ...any)) {
	ruleNames := map[string]bool{}
	for i, r := range dp.Rules {
		path := fmt.Sprintf("dialplan.rules[%d]", i)
		if strings.TrimSpace(r.Pattern) == "" {
			addErr(path+".pattern", "is required")
		}
		if strings.TrimSpace(r.Action) == "" {
			addErr(path+".action", "is required")
		}
		if r.Name != "" {
			if ruleNames[r.Name] {
				addErr(path+".name", "duplicate rule %q", r.Name)
			}
			ruleNames[r.Name] = true
		}
	}

	groupNames := map[string]bool{}
	for i, g := range dp.RingGroups {
		path := fmt.Sprintf("dialplan.ring_groups[%d]", i)
		name := strings.TrimSpace(g.Name)
		if name == "" {
			addErr(path+".name", "is required")
			continue
		}
		if groupNames[name] {
			addErr(path+".name", "duplicate ring group %q", name)
		}
		groupNames[name] = true
		if len(g.Members) == 0 {
			addErr(path+".members", "at least one member is required")
		}
		if !ringStrategies[g.Strategy] {
			addErr(path+".strategy", "unknown strategy %q", g.Strategy)
		}
		for j, m := range g.Members {
			if !endpoints[m] {
				addWarn(fmt.Sprintf("%s.members[%d]", path, j), "member %q is not a provisioned endpoint", m)
			}
		}
	}

	timeGroups := map[string]bool{}
	for i, tg := range dp.TimeGroups {
		path := fmt.Sprintf("dialplan.time_groups[%d]", i)
		name := strings.TrimSpace(tg.Name)
		if name == "" {
			addErr(path+".name", "is required")
			continue
		}
		if timeGroups[name] {
			addErr(path+".name", "duplicate time group %q", name)
		}
		timeGroups[name] = true
		if len(tg.Windows) == 0 {
			addErr(path+".windows", "at least one window is required")
		}
		for j, w := range tg.Windows {
			wpath := fmt.Sprintf("%s.windows[%d]", path, j)
			if err := validateDays(w.Days); err != nil {
				addErr(wpath+".days", "%v", err)
			}
			if _, err := clockMinutes(w.Start); err != nil {
				addErr(wpath+".start", "%v", err)
			}
			if _, err := clockMinutes(w.End); err != nil {
				addErr(wpath+".end", "%v", err)
			}
		}
	}

	condNames := map[string]bool{}
	for i, tc := range dp.TimeConditions {
		path := fmt.Sprintf("dialplan.time_conditions[%d]", i)
		name := strings.TrimSpace(tc.Name)
		if name == "" {
			addErr(path+".name", "is required")
			continue
		}
		if condNames[name] {
			addErr(path+".name", "duplicate time condition %q", name)
		}
		condNames[name] = true
		if !timeGroups[tc.Group] {
			addErr(path+".group", "unknown time group %q", tc.Group)
		}
		if strings.TrimSpace(tc.Destination) == "" && strings.TrimSpace(tc.Otherwise) == "" {
			addErr(path, "needs a destination or an otherwise destination")
		}
	}

	menuNames := map[string]bool{}
	for i, m := range dp.Menus {
		path := fmt.Sprintf("dialplan.menus[%d]", i)
		name := strings.TrimSpace(m.Name)
		if name == "" {
			addErr(path+".name", "is required")
			continue
		}
		if menuNames[name] {
			addErr(path+".name", "duplicate menu %q", name)
		}
		menuNames[name] = true
		for key, action := range m.Options {
			if strings.TrimSpace(key) == "" {
				addErr(path+".options", "empty digit key")
			}
			if strings.TrimSpace(action) == "" {
				addErr(path+".options."+key, "empty action")
			}
		}
	}
}

func validateSecurity(sec *config.SecurityConfig, addErr func(string, string, ...any)) {
	check := func(path string, nets []string) {
		if _, err := config.ParseNetworks(nets); err != nil {
			addErr(path, "%v", err)
		}
	}
	check("security.allowed_networks", sec.AllowedNetworks)
	for ext, nets := range sec.ExtensionNetworks {
		check("security.extension_networks."+ext, nets)
	}
	for trunk, nets := range sec.TrunkNetworks {
		check("security.trunk_networks."+trunk, nets)
	}
}

var weekdays = map[string]bool{
	"sun": true, "sunday": true,
	"mon": true, "monday": true,
	"tue": true, "tues": true, "tuesday": true,
	"wed": true, "wednesday": true,
	"thu": true, "thur": true, "thurs": true, "thursday": true,
	"fri": true, "friday": true,
	"sat": true, "saturday": true,
}

func validateDays(days []string) error {
	if len(days) == 0 {
		return fmt.Errorf("at least one day is required")
	}
	for _, d := range days {
		spec := strings.ToLower(strings.TrimSpace(d))
		switch spec {
		case "*", "all", "daily", "everyday", "weekdays", "weekend", "weekends":
			continue
		}
		for _, part := range strings.Split(spec, ",") {
			part = strings.TrimSpace(part)
			if part == "" {
				return fmt.Errorf("empty day in %q", d)
			}
			from, to, isRange := strings.Cut(part, "-")
			if isRange {
				if !weekdays[from] || !weekdays[to] {
					return fmt.Errorf("unknown weekday in %q", part)
				}
				continue
			}
			if !weekdays[part] {
				return fmt.Errorf("unknown weekday %q", part)
			}
		}
	}
	return nil
}

// clockMinutes parses HH:MM into minutes since midnight. 24:00 is allowed as
// an end-of-day marker.
func clockMinutes(s string) (int, error) {
	h, m, ok := strings.Cut(strings.TrimSpace(s), ":")
	if !ok {
		return 0, fmt.Errorf("time %q needs HH:MM", s)
	}
	hour, err := strconv.Atoi(h)
	if err != nil || hour < 0 || hour > 24 {
		return 0, fmt.Errorf("bad hour in %q", s)
	}
	min, err := strconv.Atoi(m)
	if err != nil || min < 0 || min > 59 {
		return 0, fmt.Errorf("bad minute in %q", s)
	}
	if hour == 24 && min != 0 {
		return 0, fmt.Errorf("24h must be 24:00, got %q", s)
	}
	return hour*60 + min, nil
}
