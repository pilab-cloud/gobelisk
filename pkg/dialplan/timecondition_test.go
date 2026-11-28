package dialplan

import (
	"testing"
	"time"

	"github.com/devopshaven/gobelisk/pkg/ivr"
)

func at(t *testing.T, s string) time.Time {
	t.Helper()
	now, err := time.Parse("2006-01-02 15:04", s)
	if err != nil {
		t.Fatalf("parse time: %v", err)
	}
	return now
}

func TestApplyConfigTimeGroupsAndConditions(t *testing.T) {
	dp := applyTestConfig(t, `
timegroup office mon-fri 09:00-17:00
timegroup office sat 10:00-12:00
timegroup night * 22:00-06:00
timecondition business-hours group office -> 100 else 500
timecondition after-hours group night invert -> 500 else 100
route 300 -> timecondition business-hours
`)

	if got, want := len(dp.TimeGroups["office"].Rules), 2; got != want {
		t.Fatalf("office rules = %d, want %d", got, want)
	}
	if got, want := len(dp.TimeGroups["night"].Rules), 1; got != want {
		t.Fatalf("night rules = %d, want %d", got, want)
	}

	cond := dp.TimeConditions["business-hours"]
	if cond == nil {
		t.Fatal("business-hours condition missing")
	}
	if cond.Group != "office" || cond.Destination != "100" || cond.Otherwise != "500" {
		t.Errorf("business-hours = %+v", cond)
	}
	if !dp.TimeConditions["after-hours"].Invert {
		t.Error("after-hours should be inverted")
	}

	// Dialing a condition by name and by route both resolve to it.
	if got := dp.Parse("business-hours"); got.Type != TargetTimeCondition || got.Value != "business-hours" {
		t.Errorf("Parse(business-hours) = %+v", got)
	}
	if got := dp.Parse("300"); got.Type != TargetTimeCondition || got.Value != "business-hours" {
		t.Errorf("Parse(300) = %+v", got)
	}
}

func TestTimeConditionResolvesByClock(t *testing.T) {
	dp := applyTestConfig(t, `
timegroup office mon-fri 09:00-17:00
timecondition business-hours group office -> 100 else 500
timecondition night group office invert -> 500 else 100
`)

	cases := []struct {
		name, now string
		want      string
	}{
		{"weekday inside", "2026-11-25 10:30", "100"},
		{"weekday before open", "2026-11-25 08:59", "500"},
		{"weekday after close", "2026-11-25 17:00", "500"},
		{"weekend", "2026-11-28 10:30", "500"},
		{"friday noon", "2026-11-27 12:00", "100"},
	}
	for _, c := range cases {
		dp.Now = func() time.Time { return at(t, c.now) }
		got, ok := dp.ResolveTimeCondition("business-hours", dp.Clock())
		if !ok || got != c.want {
			t.Errorf("%s: ResolveTimeCondition = %q,%v, want %q", c.name, got, ok, c.want)
		}
	}

	// The inverted condition flips both branches: with
	// "-> 500 else 100", outside office hours routes to 500.
	dp.Now = func() time.Time { return at(t, "2026-11-25 10:30") }
	if got, _ := dp.ResolveTimeCondition("night", dp.Clock()); got != "100" {
		t.Errorf("night (inside office) = %q, want 100", got)
	}
	dp.Now = func() time.Time { return at(t, "2026-11-28 10:30") }
	if got, _ := dp.ResolveTimeCondition("night", dp.Clock()); got != "500" {
		t.Errorf("night (weekend) = %q, want 500", got)
	}
}

func TestTimeRuleOvernightWrapsPastMidnight(t *testing.T) {
	dp := applyTestConfig(t, "timegroup night fri 22:00-06:00\n")

	cases := []struct {
		now  string
		want bool
	}{
		{"2026-11-27 21:59", false}, // Friday before the window
		{"2026-11-27 22:00", true},  // Friday night
		{"2026-11-28 02:00", true},  // Saturday early, started Friday
		{"2026-11-28 06:00", false}, // window ended
		{"2026-11-26 02:00", false}, // Thursday early: window started Wednesday
	}
	for _, c := range cases {
		if got := dp.TimeGroups["night"].Matches(at(t, c.now)); got != c.want {
			t.Errorf("%s: Matches = %v, want %v", c.now, got, c.want)
		}
	}
}

func TestTimeConditionWithoutOtherwiseDoesNotRoute(t *testing.T) {
	dp := applyTestConfig(t, `
timegroup office mon-fri 09:00-17:00
timecondition business-hours group office -> 100
`)

	dp.Now = func() time.Time { return at(t, "2026-11-28 10:30") }
	if dest, ok := dp.ResolveTimeCondition("business-hours", dp.Clock()); ok {
		t.Errorf("outside window ResolveTimeCondition = %q,%v, want no route", dest, ok)
	}
}

func TestTimeConfigInvalidLines(t *testing.T) {
	for _, line := range []string{
		"timegroup office",
		"timegroup office xyz 09:00-17:00",
		"timegroup office mon-fri 25:00-17:00",
		"timegroup office mon-fri 09:00",
		"timecondition bad -> 100",
		"timecondition bad group -> 100",
		"timecondition bad group office 100",
		"timecondition bad group office -> 100 else",
	} {
		dp := New()
		if err := ApplyConfig(dp, ivr.NewManager(), line); err == nil {
			t.Errorf("ApplyConfig(%q) = nil error, want error", line)
		}
	}
}
