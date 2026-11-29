package cdr

import (
	"encoding/csv"
	"encoding/json"
	"fmt"
	"io"
	"strconv"
	"time"
)

// ReadCSV parses the file written by the CSV exporter back into records. It is
// what reporting and offline analysis use, so the two stay in step.
func ReadCSV(r io.Reader) ([]Record, error) {
	reader := csv.NewReader(r)
	reader.FieldsPerRecord = -1

	header, err := reader.Read()
	if err != nil {
		if err == io.EOF {
			return nil, nil
		}
		return nil, err
	}
	col := make(map[string]int, len(header))
	for i, name := range header {
		col[name] = i
	}
	if _, ok := col["call_id"]; !ok {
		return nil, fmt.Errorf("not a CDR csv: missing call_id column")
	}

	var out []Record
	for {
		row, err := reader.Read()
		if err == io.EOF {
			return out, nil
		}
		if err != nil {
			return out, err
		}
		rec, err := rowRecord(col, row)
		if err != nil {
			return out, err
		}
		out = append(out, rec)
	}
}

func rowRecord(col map[string]int, row []string) (Record, error) {
	get := func(name string) string {
		i, ok := col[name]
		if !ok || i >= len(row) {
			return ""
		}
		return row[i]
	}

	start, err := parseTime(get("start_time"))
	if err != nil {
		return Record{}, fmt.Errorf("start_time: %w", err)
	}
	answer, err := parseTime(get("answer_time"))
	if err != nil {
		return Record{}, fmt.Errorf("answer_time: %w", err)
	}
	end, err := parseTime(get("end_time"))
	if err != nil {
		return Record{}, fmt.Errorf("end_time: %w", err)
	}

	rec := Record{
		CallID:     get("call_id"),
		From:       get("from"),
		To:         get("to"),
		Direction:  Direction(get("direction")),
		Status:     Status(get("status")),
		Trunk:      get("trunk"),
		Extension:  get("extension"),
		StartTime:  start,
		AnswerTime: answer,
		EndTime:    end,
	}
	rec.Duration = msDuration(get("duration_ms"))
	rec.BillableDuration = msDuration(get("billable_ms"))
	rec.RingDuration = msDuration(get("ring_ms"))

	if raw := get("metadata"); raw != "" {
		meta := map[string]string{}
		if err := json.Unmarshal([]byte(raw), &meta); err != nil {
			return Record{}, fmt.Errorf("metadata: %w", err)
		}
		rec.Metadata = meta
	}
	return rec, nil
}

func parseTime(s string) (time.Time, error) {
	if s == "" {
		return time.Time{}, nil
	}
	return time.Parse(time.RFC3339Nano, s)
}

func msDuration(s string) time.Duration {
	if s == "" {
		return 0
	}
	ms, err := strconv.ParseInt(s, 10, 64)
	if err != nil || ms <= 0 {
		return 0
	}
	return time.Duration(ms) * time.Millisecond
}
