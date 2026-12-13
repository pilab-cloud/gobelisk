package dialplan

import (
	"strings"
	"time"
)

// TargetType describes where a dialed string routes.
type TargetType string

const (
	TargetExtension TargetType = "extension"
	TargetRoom      TargetType = "room"
	TargetMenu      TargetType = "menu"
	TargetMeeting   TargetType = "meeting"
	TargetRingGroup TargetType = "ringgroup"
	// TargetQueue is a call queue (ACD): the call waits for an agent
	// (GOBELISK-42).
	TargetQueue TargetType = "queue"
	// TargetTimeCondition routes according to a time condition: the caller
	// is sent to the condition's in-window destination, or to its
	// Otherwise destination outside the window (GOBELISK-19).
	TargetTimeCondition TargetType = "timecondition"
	// TargetRule invokes a named expr-lang rule defined under rules.named.
	TargetRule         TargetType = "rule"
	TargetAnnouncement TargetType = "announcement"
	TargetPaging       TargetType = "paging"
	TargetDISA         TargetType = "disa"
	TargetCallback     TargetType = "callback"
	TargetVoicemail    TargetType = "voicemail"
	TargetConference   TargetType = "conference"
	TargetMonitor      TargetType = "monitor"
	TargetService      TargetType = "service"
	TargetUnknown      TargetType = "unknown"
)

// RingStrategy selects how a ring group distributes an incoming call.
type RingStrategy string

const (
	// StrategySimultaneous rings every available member at once.
	StrategySimultaneous RingStrategy = "simultaneous"
	// StrategyRoundRobin rings one member at a time, starting after the last
	// member that answered.
	StrategyRoundRobin RingStrategy = "round-robin"
	// StrategyLeastRecent rings members in order of how long ago they last
	// answered, least recent first.
	StrategyLeastRecent RingStrategy = "least-recent"
	// StrategyRandom rings the members in a fresh random order every call.
	StrategyRandom RingStrategy = "random"
)

// RingGroup is a named set of extensions dialed as one number.
type RingGroup struct {
	Name     string
	Members  []string
	Strategy RingStrategy
}

// Target is the resolved destination of a dialed string.
type Target struct {
	Type     TargetType
	Value    string // extension number / room name / menu name
	Original string
}

// RouteRule is a single decision-language route.
type RouteRule struct {
	Pattern string
	Action  string // e.g. "ext 100", "room lobby", "menu main", "hangup", "repeat"
}

// DialPlan maps dialed strings to targets.
type DialPlan struct {
	// Extensions maps a dialed number to an endpoint extension.
	Extensions map[string]string
	// Rooms maps a room name to an endpoint extension that hosts it.
	Rooms map[string]string
	// Menus maps a menu name to an endpoint extension (IVR agent).
	Menus map[string]string
	// Meetings maps a meeting name to an endpoint extension (meeting gateway).
	Meetings map[string]string
	// RingGroups maps a ring group number/name to its members and strategy.
	RingGroups map[string]*RingGroup
	// TimeGroups are named sets of clock windows (GOBELISK-19).
	TimeGroups map[string]*TimeGroup
	// TimeConditions route a dialed name according to a time group
	// (GOBELISK-19).
	TimeConditions map[string]*TimeCondition
	// Now is the clock time conditions are evaluated against. Nil means
	// time.Now, so tests can pin the clock.
	Now func() time.Time
	// Rules are ordered decision-language routes.
	Rules []RouteRule
}

// Now returns the clock used to evaluate time conditions.
func (d *DialPlan) Clock() time.Time {
	if d.Now != nil {
		return d.Now()
	}
	return time.Now()
}

// New returns a DialPlan with sensible defaults.
func New() *DialPlan {
	return &DialPlan{
		Extensions:     make(map[string]string),
		Rooms:          make(map[string]string),
		Menus:          make(map[string]string),
		Meetings:       make(map[string]string),
		RingGroups:     make(map[string]*RingGroup),
		TimeGroups:     make(map[string]*TimeGroup),
		TimeConditions: make(map[string]*TimeCondition),
		Rules:          []RouteRule{},
	}
}

// Parse resolves a dialed string into a Target.
func (d *DialPlan) Parse(input string) Target {
	input = strings.TrimSpace(input)
	t := Target{Original: input}

	// Decision-language rules (first match wins)
	for _, r := range d.Rules {
		if matchPattern(r.Pattern, input) {
			// Action like "ext 100"
			fields := strings.Fields(r.Action)
			if len(fields) > 0 {
				switch fields[0] {
				case "ext":
					t.Type = TargetExtension
					if len(fields) > 1 {
						t.Value = fields[1]
					}
					return t
				case "room":
					t.Type = TargetRoom
					if len(fields) > 1 {
						t.Value = fields[1]
					}
					return t
				case "menu":
					t.Type = TargetMenu
					if len(fields) > 1 {
						t.Value = fields[1]
					}
					return t
				case "meeting":
					t.Type = TargetMeeting
					if len(fields) > 1 {
						t.Value = fields[1]
					}
					return t
				case "ringgroup":
					t.Type = TargetRingGroup
					if len(fields) > 1 {
						t.Value = fields[1]
					}
					return t
				case "queue":
					t.Type = TargetQueue
					if len(fields) > 1 {
						t.Value = fields[1]
					}
					return t
				case "timecondition", "tc":
					t.Type = TargetTimeCondition
					if len(fields) > 1 {
						t.Value = fields[1]
					}
					return t
				case "rule":
					t.Type = TargetRule
					if len(fields) > 1 {
						t.Value = fields[1]
					}
					return t
				case "announcement", "announce":
					t.Type = TargetAnnouncement
					if len(fields) > 1 {
						t.Value = fields[1]
					}
					return t
				case "paging", "page":
					t.Type = TargetPaging
					if len(fields) > 1 {
						t.Value = fields[1]
					}
					return t
				case "disa":
					t.Type = TargetDISA
					if len(fields) > 1 {
						t.Value = fields[1]
					}
					return t
				case "callback":
					t.Type = TargetCallback
					if len(fields) > 1 {
						t.Value = fields[1]
					}
					return t
				case "voicemail", "vm":
					t.Type = TargetVoicemail
					if len(fields) > 1 {
						t.Value = fields[1]
					}
					return t
				case "conference", "conf":
					t.Type = TargetConference
					if len(fields) > 1 {
						t.Value = fields[1]
					}
					return t
				case "monitor", "whisper", "barge":
					t.Type = TargetMonitor
					mode := fields[0]
					if len(fields) > 1 {
						t.Value = mode + ":" + fields[1]
					} else {
						t.Value = mode
					}
					return t
				case "hangup":
					t.Type = TargetService
					t.Value = "hangup"
					return t
				case "repeat":
					t.Type = TargetService
					t.Value = "repeat"
					return t
				}
			}
		}
	}

	// A time condition may be dialed by name; it routes to its in-window or
	// otherwise destination (GOBELISK-19).
	if _, ok := d.TimeConditions[input]; ok {
		t.Type = TargetTimeCondition
		t.Value = input
		return t
	}

	// A ring group may be dialed directly by its number or name.
	if g, ok := d.RingGroups[input]; ok {
		t.Type = TargetRingGroup
		t.Value = g.Name
		return t
	}

	// PIN entry: *<digits># or *<digits>
	if strings.HasPrefix(input, "*") {
		digits := strings.TrimLeft(input, "*")
		digits = strings.TrimRight(digits, "#")
		if digits != "" && isDigits(digits) {
			t.Type = TargetService
			t.Value = "pin:" + digits
			return t
		}
		t.Type = TargetService
		t.Value = "star"
		return t
	}

	if input == "#" {
		t.Type = TargetService
		t.Value = "hash"
		return t
	}

	switch {
	case strings.HasPrefix(input, "room:"):
		name := strings.TrimPrefix(input, "room:")
		t.Type = TargetRoom
		t.Value = name
		return t
	case strings.HasPrefix(input, "menu:"):
		name := strings.TrimPrefix(input, "menu:")
		t.Type = TargetMenu
		t.Value = name
		return t
	case strings.HasPrefix(input, "service:"):
		name := strings.TrimPrefix(input, "service:")
		t.Type = TargetService
		t.Value = name
		return t
	case strings.HasPrefix(input, "rule:"):
		name := strings.TrimPrefix(input, "rule:")
		t.Type = TargetRule
		t.Value = name
		return t
	case strings.HasPrefix(input, "announcement:"):
		t.Type = TargetAnnouncement
		t.Value = strings.TrimPrefix(input, "announcement:")
		return t
	case strings.HasPrefix(input, "paging:"):
		t.Type = TargetPaging
		t.Value = strings.TrimPrefix(input, "paging:")
		return t
	case strings.HasPrefix(input, "voicemail:"):
		t.Type = TargetVoicemail
		t.Value = strings.TrimPrefix(input, "voicemail:")
		return t
	case strings.HasPrefix(input, "conference:"):
		t.Type = TargetConference
		t.Value = strings.TrimPrefix(input, "conference:")
		return t
	}

	// Numeric handling
	if isDigits(input) {
		switch {
		case strings.HasPrefix(input, "8"):
			// 8xxx -> room shortcut
			t.Type = TargetRoom
			t.Value = input
		case strings.HasPrefix(input, "9"):
			// 9xxx -> menu shortcut
			t.Type = TargetMenu
			t.Value = input
		default:
			t.Type = TargetExtension
			t.Value = input
		}
		return t
	}

	t.Type = TargetUnknown
	t.Value = input
	return t
}

// ResolveExtension returns the endpoint extension for a target, if mapped.
func (d *DialPlan) ResolveExtension(t Target) (string, bool) {
	switch t.Type {
	case TargetExtension:
		if v, ok := d.Extensions[t.Value]; ok {
			return v, true
		}
		return t.Value, true
	case TargetRoom:
		if v, ok := d.Rooms[t.Value]; ok {
			return v, true
		}
		// try numeric room mapping
		if v, ok := d.Rooms["room:"+t.Value]; ok {
			return v, true
		}
	case TargetMenu:
		if v, ok := d.Menus[t.Value]; ok {
			return v, true
		}
		if v, ok := d.Menus["menu:"+t.Value]; ok {
			return v, true
		}
	case TargetMeeting:
		if v, ok := d.Meetings[t.Value]; ok {
			return v, true
		}
		if v, ok := d.Meetings["meeting:"+t.Value]; ok {
			return v, true
		}
	}
	return "", false
}

// matchPattern supports exact match and trailing "*" wildcard.
func matchPattern(pattern, input string) bool {
	if strings.HasSuffix(pattern, "*") {
		prefix := strings.TrimSuffix(pattern, "*")
		return strings.HasPrefix(input, prefix)
	}
	return pattern == input
}

func isDigits(s string) bool {
	if s == "" {
		return false
	}
	for _, r := range s {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}
