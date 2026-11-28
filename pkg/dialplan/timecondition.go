package dialplan

import (
	"fmt"
	"strconv"
	"strings"
	"time"
)

// DayBits is a weekday set. Bit 0 is Sunday, matching time.Weekday, so a zero
// value means "every day".
type DayBits uint8

const allDays DayBits = 0x7f

// Has reports whether the set contains w. A zero set contains every day.
func (d DayBits) Has(w time.Weekday) bool {
	if d == 0 {
		return true
	}
	return d&(1<<uint(w)) != 0
}

// TimeRule is one clock window: a weekday set plus a start/end time. End
// earlier than or equal to Start wraps past midnight (for example 22:00-06:00
// is the night shift).
type TimeRule struct {
	Days       DayBits
	Start, End int // minutes since midnight, 0..1440
}

// Matches reports whether now falls inside the window.
func (r TimeRule) Matches(now time.Time) bool {
	m := now.Hour()*60 + now.Minute()
	switch {
	case r.Start == r.End:
		// A zero-length window is a full day, so "00:00-00:00" is 24h.
		return r.Days.Has(now.Weekday())
	case r.Start < r.End:
		return r.Days.Has(now.Weekday()) && m >= r.Start && m < r.End
	case m >= r.Start:
		// The evening part of an overnight window belongs to the day the
		// window starts on.
		return r.Days.Has(now.Weekday())
	case m < r.End:
		// The after-midnight part belongs to the previous day's window.
		return r.Days.Has(now.AddDate(0, 0, -1).Weekday())
	}
	return false
}

// String renders the rule for logs and readback.
func (r TimeRule) String() string {
	return fmt.Sprintf("%s %02d:%02d-%02d:%02d",
		r.Days, r.Start/60, r.Start%60, r.End/60, r.End%60)
}

func (d DayBits) String() string {
	if d == 0 || d == allDays {
		return "daily"
	}
	names := [...]string{"sun", "mon", "tue", "wed", "thu", "fri", "sat"}
	var out []string
	for i, n := range names {
		if d&(1<<uint(i)) != 0 {
			out = append(out, n)
		}
	}
	return strings.Join(out, ",")
}

// TimeGroup is a named set of clock windows: the group matches when any of
// its rules matches.
type TimeGroup struct {
	Name  string
	Rules []TimeRule
}

// Matches reports whether now falls inside any rule of the group. An unknown
// or empty group never matches.
func (g *TimeGroup) Matches(now time.Time) bool {
	if g == nil {
		return false
	}
	for _, r := range g.Rules {
		if r.Matches(now) {
			return true
		}
	}
	return false
}

// TimeCondition routes a dialed name to one of two destinations depending on
// a time group (GOBELISK-19). Invert flips the decision, like FreePBX's
// "invert" option.
type TimeCondition struct {
	Name        string
	Group       string
	Destination string // dialed when the group matches
	Otherwise   string // dialed when it does not; empty means "no route"
	Invert      bool
}

// Matches reports whether the condition's in-window destination applies now.
func (c *TimeCondition) Matches(groups map[string]*TimeGroup, now time.Time) bool {
	if c == nil {
		return false
	}
	in := groups[c.Group].Matches(now)
	return in != c.Invert
}

// ResolveTimeCondition returns the destination a time condition routes to at
// now. ok is false when the condition does not exist or the applicable
// destination is empty.
func (d *DialPlan) ResolveTimeCondition(name string, now time.Time) (string, bool) {
	c, ok := d.TimeConditions[name]
	if !ok || c == nil {
		return "", false
	}
	dest := c.Otherwise
	if c.Matches(d.TimeGroups, now) {
		dest = c.Destination
	}
	dest = strings.TrimSpace(dest)
	if dest == "" {
		return "", false
	}
	return dest, true
}

// ApplyTimeConfig replaces the dial plan's time groups and conditions. It is
// used by config-driven reloads; the decision-language config calls it too.
func (d *DialPlan) ApplyTimeConfig(groups map[string]*TimeGroup, conditions map[string]*TimeCondition) {
	if groups == nil {
		groups = make(map[string]*TimeGroup)
	}
	if conditions == nil {
		conditions = make(map[string]*TimeCondition)
	}
	d.TimeGroups = groups
	d.TimeConditions = conditions
}

// resetTimeConfig clears the time configuration before a reload.
func (d *DialPlan) resetTimeConfig() {
	d.TimeGroups = make(map[string]*TimeGroup)
	d.TimeConditions = make(map[string]*TimeCondition)
}

// parseTimeGroup parses a "timegroup" line:
//
//	timegroup office mon-fri 09:00-17:00
//	timegroup office mon,tue 08:00-12:00 13:00-17:00
//	timegroup night * 22:00-06:00
//
// The line may carry several windows; each becomes a rule of the same group.
func parseTimeGroup(line string) (*TimeGroup, error) {
	fields := strings.Fields(line)
	if len(fields) < 4 {
		return nil, fmt.Errorf("timegroup needs a name, days and a time window: %s", line)
	}
	name := fields[1]
	days, err := parseDays(fields[2])
	if err != nil {
		return nil, fmt.Errorf("timegroup %s: %w", name, err)
	}
	group := &TimeGroup{Name: name}
	for _, spec := range fields[3:] {
		rule, err := parseWindow(spec, days)
		if err != nil {
			return nil, fmt.Errorf("timegroup %s: %w", name, err)
		}
		group.Rules = append(group.Rules, rule)
	}
	return group, nil
}

// parseTimeCondition parses a "timecondition" line:
//
//	timecondition business-hours group office -> 100 else 500
//	timecondition after-hours group office invert -> 500 else 100
//
// The "else" clause is optional; without it the condition simply does not
// route outside its window.
func parseTimeCondition(line string) (*TimeCondition, error) {
	fields := strings.Fields(line)
	if len(fields) < 5 {
		return nil, fmt.Errorf("timecondition needs a name, group and -> destination: %s", line)
	}
	c := &TimeCondition{Name: fields[1]}

	arrow := -1
	for i, f := range fields {
		if f == "->" {
			arrow = i
			break
		}
	}
	if arrow < 0 || arrow+1 >= len(fields) {
		return nil, fmt.Errorf("timecondition %s is missing '-> destination'", c.Name)
	}

	head := fields[2:arrow]
	switch len(head) {
	case 0:
		return nil, fmt.Errorf("timecondition %s is missing 'group <name>'", c.Name)
	case 2:
		if head[0] != "group" {
			return nil, fmt.Errorf("timecondition %s: expected 'group <name>', got %q", c.Name, head[0])
		}
		c.Group = head[1]
	case 3:
		// invert may precede or follow the group clause.
		var groupAt int
		switch {
		case head[0] == "invert":
			c.Invert = true
			groupAt = 1
		case head[2] == "invert":
			c.Invert = true
			groupAt = 0
		default:
			return nil, fmt.Errorf("timecondition %s: unexpected %q", c.Name, strings.Join(head, " "))
		}
		if head[groupAt] != "group" {
			return nil, fmt.Errorf("timecondition %s: expected 'group <name>'", c.Name)
		}
		c.Group = head[groupAt+1]
	default:
		return nil, fmt.Errorf("timecondition %s: malformed group clause", c.Name)
	}

	c.Destination = fields[arrow+1]
	if arrow+2 < len(fields) {
		if fields[arrow+2] != "else" || arrow+3 >= len(fields) {
			return nil, fmt.Errorf("timecondition %s: expected 'else <destination>'", c.Name)
		}
		c.Otherwise = fields[arrow+3]
	}
	return c, nil
}

func parseDays(spec string) (DayBits, error) {
	spec = strings.ToLower(strings.TrimSpace(spec))
	switch spec {
	case "*", "all", "daily", "everyday":
		return 0, nil
	case "weekdays":
		return dayBits("mon", "tue", "wed", "thu", "fri"), nil
	case "weekend", "weekends":
		return dayBits("sat", "sun"), nil
	}

	var days DayBits
	for _, part := range strings.Split(spec, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		if from, to, ok := strings.Cut(part, "-"); ok {
			lo, err := weekday(from)
			if err != nil {
				return 0, err
			}
			hi, err := weekday(to)
			if err != nil {
				return 0, err
			}
			for d := int(lo); d != (int(hi)+1)%7; d = (d + 1) % 7 {
				days |= 1 << uint(d)
			}
			continue
		}
		d, err := weekday(part)
		if err != nil {
			return 0, err
		}
		days |= 1 << uint(d)
	}
	if days == 0 {
		return 0, fmt.Errorf("no weekdays in %q", spec)
	}
	return days, nil
}

func dayBits(names ...string) DayBits {
	var b DayBits
	for _, n := range names {
		d, _ := weekday(n)
		b |= 1 << uint(d)
	}
	return b
}

func weekday(name string) (time.Weekday, error) {
	switch strings.ToLower(strings.TrimSpace(name)) {
	case "sun", "sunday":
		return time.Sunday, nil
	case "mon", "monday":
		return time.Monday, nil
	case "tue", "tues", "tuesday":
		return time.Tuesday, nil
	case "wed", "wednesday":
		return time.Wednesday, nil
	case "thu", "thur", "thurs", "thursday":
		return time.Thursday, nil
	case "fri", "friday":
		return time.Friday, nil
	case "sat", "saturday":
		return time.Saturday, nil
	}
	return 0, fmt.Errorf("unknown weekday %q", name)
}

func parseWindow(spec string, days DayBits) (TimeRule, error) {
	from, to, ok := strings.Cut(spec, "-")
	if !ok {
		return TimeRule{}, fmt.Errorf("time window %q needs HH:MM-HH:MM", spec)
	}
	start, err := parseClock(from)
	if err != nil {
		return TimeRule{}, err
	}
	end, err := parseClock(to)
	if err != nil {
		return TimeRule{}, err
	}
	return TimeRule{Days: days, Start: start, End: end}, nil
}

func parseClock(s string) (int, error) {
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
		return 0, fmt.Errorf("24h end must be 24:00, got %q", s)
	}
	return hour*60 + min, nil
}
