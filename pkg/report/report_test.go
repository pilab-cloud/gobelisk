package report

import (
	"testing"
	"time"

	"github.com/devopshaven/gobelisk/pkg/cdr"
)

func rec(id, ext, trunk string, dir cdr.Direction, status cdr.Status, dur, ring time.Duration, queue string) cdr.Record {
	r := cdr.Record{
		CallID:       id,
		Extension:    ext,
		Trunk:        trunk,
		Direction:    dir,
		Status:       status,
		Duration:     dur,
		RingDuration: ring,
		StartTime:    time.Date(2026, 11, 29, 10, 0, 0, 0, time.UTC),
	}
	if queue != "" {
		r.Metadata = map[string]string{"queue": queue}
	}
	return r
}

func TestAggregateTotalsAndBreakdowns(t *testing.T) {
	records := []cdr.Record{
		rec("1", "100", "", cdr.DirectionInternal, cdr.StatusAnswered, time.Minute, 5*time.Second, ""),
		rec("2", "100", "", cdr.DirectionInternal, cdr.StatusNoAnswer, 20*time.Second, 0, ""),
		rec("3", "101", "uplink", cdr.DirectionOutbound, cdr.StatusAnswered, 2*time.Minute, 10*time.Second, "support"),
		rec("4", "102", "uplink", cdr.DirectionOutbound, cdr.StatusAnswered, 40*time.Second, 0, "support"),
	}

	s := Aggregate(records, time.Time{}, time.Time{})
	if s.Total != 4 || s.Answered != 3 || s.Missed != 1 {
		t.Fatalf("totals = %+v", s)
	}
	if s.AnswerRate != 0.75 {
		t.Errorf("answer rate = %v, want 0.75", s.AnswerRate)
	}
	// (60+20+120+40)/4 = 60s
	if s.AvgDuration != time.Minute {
		t.Errorf("avg duration = %v, want 1m", s.AvgDuration)
	}
	// wait only over answered: (5+10+0)/3 = 5s
	if s.AvgWait != 5*time.Second {
		t.Errorf("avg wait = %v, want 5s", s.AvgWait)
	}

	if b := s.ByExtension["100"]; b.Total != 2 || b.Answered != 1 || b.Missed != 1 {
		t.Errorf("extension 100 = %+v", b)
	}
	if b := s.ByTrunk["uplink"]; b.Total != 2 || b.Answered != 2 {
		t.Errorf("trunk uplink = %+v", b)
	}
	if b := s.ByQueue["support"]; b.Total != 2 || b.Answered != 2 {
		t.Errorf("queue support = %+v", b)
	}
	if b := s.ByDirection[string(cdr.DirectionOutbound)]; b.Total != 2 {
		t.Errorf("outbound = %+v", b)
	}
	if s.First.IsZero() || s.Last.IsZero() {
		t.Errorf("range = %v .. %v", s.First, s.Last)
	}
}

func TestAggregateWindow(t *testing.T) {
	r1 := rec("1", "100", "", cdr.DirectionInternal, cdr.StatusAnswered, time.Minute, 0, "")
	r1.StartTime = time.Date(2026, 11, 28, 10, 0, 0, 0, time.UTC)
	r2 := rec("2", "100", "", cdr.DirectionInternal, cdr.StatusAnswered, time.Minute, 0, "")
	r2.StartTime = time.Date(2026, 11, 29, 10, 0, 0, 0, time.UTC)

	from := time.Date(2026, 11, 29, 0, 0, 0, 0, time.UTC)
	s := Aggregate([]cdr.Record{r1, r2}, from, time.Time{})
	if s.Total != 1 {
		t.Errorf("total in window = %d, want 1", s.Total)
	}

	to := time.Date(2026, 11, 28, 23, 59, 0, 0, time.UTC)
	s = Aggregate([]cdr.Record{r1, r2}, time.Time{}, to)
	if s.Total != 1 || s.AnswerRate != 1 {
		t.Errorf("total before window end = %+v", s)
	}
}

func TestAggregateEmpty(t *testing.T) {
	s := Aggregate(nil, time.Time{}, time.Time{})
	if s.Total != 0 || s.AnswerRate != 0 {
		t.Errorf("empty summary = %+v", s)
	}
	if len(SortedKeys(s.ByExtension)) != 0 {
		t.Error("empty summary has extensions")
	}
}

func TestSortedKeys(t *testing.T) {
	keys := SortedKeys(map[string]Bucket{"b": {}, "a": {}, "c": {}})
	if len(keys) != 3 || keys[0] != "a" || keys[1] != "b" || keys[2] != "c" {
		t.Errorf("keys = %v", keys)
	}
}
