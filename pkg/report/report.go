// Package report aggregates call detail records into the summaries an
// operator asks for: totals, answer rate and average durations, broken down by
// extension, trunk, queue and direction (GOBELISK-50).
package report

import (
	"sort"
	"time"

	"github.com/devopshaven/gobelisk/pkg/cdr"
)

// Bucket is one row of a report.
type Bucket struct {
	Total    int           `json:"total"`
	Answered int           `json:"answered"`
	Missed   int           `json:"missed"`
	Duration time.Duration `json:"duration"`
	Wait     time.Duration `json:"wait"`

	// average duration per call and average wait of answered calls
	AvgDuration time.Duration `json:"avg_duration"`
	AvgWait     time.Duration `json:"avg_wait"`
}

func (b *Bucket) add(r cdr.Record) {
	b.Total++
	b.Duration += r.Duration
	if r.Status == cdr.StatusAnswered {
		b.Answered++
		b.Wait += r.RingDuration
	} else {
		b.Missed++
	}
}

func (b *Bucket) finish() {
	if b.Total > 0 {
		b.AvgDuration = b.Duration / time.Duration(b.Total)
	}
	if b.Answered > 0 {
		b.AvgWait = b.Wait / time.Duration(b.Answered)
	}
}

// Summary is a full report over a set of records.
type Summary struct {
	Total    int `json:"total"`
	Answered int `json:"answered"`
	Missed   int `json:"missed"`
	// AnswerRate is answered/total, 0..1.
	AnswerRate float64 `json:"answer_rate"`

	AvgDuration time.Duration `json:"avg_duration"`
	AvgWait     time.Duration `json:"avg_wait"`

	First time.Time `json:"first,omitempty"`
	Last  time.Time `json:"last,omitempty"`

	ByExtension map[string]Bucket `json:"by_extension,omitempty"`
	ByTrunk     map[string]Bucket `json:"by_trunk,omitempty"`
	ByQueue     map[string]Bucket `json:"by_queue,omitempty"`
	ByDirection map[string]Bucket `json:"by_direction,omitempty"`
}

// Aggregate builds a summary. Records outside the [from, to] window are
// ignored when the window is set (zero bounds mean unbounded).
func Aggregate(records []cdr.Record, from, to time.Time) Summary {
	s := Summary{
		ByExtension: map[string]Bucket{},
		ByTrunk:     map[string]Bucket{},
		ByQueue:     map[string]Bucket{},
		ByDirection: map[string]Bucket{},
	}

	add := func(m map[string]Bucket, key string, r cdr.Record) {
		if key == "" {
			return
		}
		b := m[key]
		b.add(r)
		m[key] = b
	}

	var total int
	for _, r := range records {
		if !from.IsZero() && r.StartTime.Before(from) {
			continue
		}
		if !to.IsZero() && r.StartTime.After(to) {
			continue
		}
		total++
		if s.First.IsZero() || r.StartTime.Before(s.First) {
			s.First = r.StartTime
		}
		if r.StartTime.After(s.Last) {
			s.Last = r.StartTime
		}

		if r.Status == cdr.StatusAnswered {
			s.Answered++
			s.AvgWait += r.RingDuration
		} else {
			s.Missed++
		}
		s.AvgDuration += r.Duration

		add(s.ByExtension, r.Extension, r)
		add(s.ByTrunk, r.Trunk, r)
		add(s.ByDirection, string(r.Direction), r)
		if q := r.Metadata["queue"]; q != "" {
			add(s.ByQueue, q, r)
		}
	}

	if total == 0 {
		return s
	}
	s.Total = total
	s.AnswerRate = float64(s.Answered) / float64(total)
	s.AvgDuration /= time.Duration(total)
	if s.Answered > 0 {
		s.AvgWait /= time.Duration(s.Answered)
	}
	for _, m := range []map[string]Bucket{s.ByExtension, s.ByTrunk, s.ByQueue, s.ByDirection} {
		for k := range m {
			b := m[k]
			b.finish()
			m[k] = b
		}
	}
	return s
}

// SortedKeys returns the map keys alphabetically, for stable output.
func SortedKeys(m map[string]Bucket) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}
