package cdr

import (
	"bytes"
	"strings"
	"testing"
	"time"
)

func TestCSVRoundTrip(t *testing.T) {
	rec := sampleRecord()
	rec.Metadata = map[string]string{"queue": "support"}

	var buf bytes.Buffer
	e := NewCSVExporter(&buf)
	if err := e.Export(rec); err != nil {
		t.Fatalf("Export: %v", err)
	}
	if err := e.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	records, err := ReadCSV(strings.NewReader(buf.String()))
	if err != nil {
		t.Fatalf("ReadCSV: %v", err)
	}
	if len(records) != 1 {
		t.Fatalf("records = %d, want 1", len(records))
	}
	got := records[0]
	if got.CallID != rec.CallID || got.From != rec.From || got.To != rec.To {
		t.Errorf("identity fields = %+v", got)
	}
	if got.Status != rec.Status || got.Direction != rec.Direction {
		t.Errorf("status/direction = %s/%s", got.Status, got.Direction)
	}
	if !got.StartTime.Equal(rec.StartTime) || !got.AnswerTime.Equal(rec.AnswerTime) || !got.EndTime.Equal(rec.EndTime) {
		t.Errorf("times = %v / %v / %v", got.StartTime, got.AnswerTime, got.EndTime)
	}
	if got.Duration != rec.Duration || got.RingDuration != rec.RingDuration {
		t.Errorf("durations = %v / %v", got.Duration, got.RingDuration)
	}
	if got.Metadata["queue"] != "support" {
		t.Errorf("metadata = %v", got.Metadata)
	}
}

func TestReadCSVRejectsNonCDR(t *testing.T) {
	if _, err := ReadCSV(strings.NewReader("a,b,c\n1,2,3\n")); err == nil {
		t.Error("ReadCSV on foreign csv = nil error")
	}
}

func TestReadCSVEmpty(t *testing.T) {
	records, err := ReadCSV(strings.NewReader(""))
	if err != nil || records != nil {
		t.Errorf("ReadCSV(empty) = %v, %v", records, err)
	}
}

func TestReadCSVToleratesShortRows(t *testing.T) {
	input := "call_id,from,to,direction,status,trunk,extension,start_time,answer_time,end_time,duration_ms,billable_ms,ring_ms,metadata\n" +
		"x,100,800,internal,answered,,,2026-11-29T10:00:00Z,2026-11-29T10:00:05Z,2026-11-29T10:01:00Z,60000,55000,5000,\n"
	records, err := ReadCSV(strings.NewReader(input))
	if err != nil || len(records) != 1 {
		t.Fatalf("ReadCSV = %v, %v", records, err)
	}
	if records[0].Duration != time.Minute {
		t.Errorf("duration = %v", records[0].Duration)
	}
}
