package cdr

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/devopshaven/gobelisk/pkg/config"
)

func TestOpenNoopByDefault(t *testing.T) {
	for _, name := range []string{"", "noop", "none"} {
		e, err := Open(config.CDRConfig{Exporter: name})
		if err != nil {
			t.Fatalf("Open(%q): %v", name, err)
		}
		if _, ok := e.(Noop); !ok {
			t.Errorf("Open(%q) = %T, want Noop", name, e)
		}
		e.Close()
	}
}

func TestOpenCSVWritesRecords(t *testing.T) {
	path := filepath.Join(t.TempDir(), "cdr.csv")
	e, err := Open(config.CDRConfig{Exporter: "csv", Path: path})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	rec := sampleRecord()
	if err := e.Export(rec); err != nil {
		t.Fatalf("Export: %v", err)
	}
	if err := e.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	lines := strings.Split(strings.TrimSpace(string(data)), "\n")
	if len(lines) != 2 {
		t.Fatalf("csv lines = %d, want header + 1 row:\n%s", len(lines), data)
	}
	if !strings.HasPrefix(lines[0], "call_id,from,to") {
		t.Errorf("header = %q", lines[0])
	}
	if !strings.Contains(lines[1], rec.CallID) || !strings.Contains(lines[1], string(rec.Status)) {
		t.Errorf("row = %q", lines[1])
	}
}

func TestOpenXMLCreatesDocument(t *testing.T) {
	path := filepath.Join(t.TempDir(), "nested", "cdr.xml")
	e, err := Open(config.CDRConfig{Exporter: "xml", Path: path})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	if err := e.Export(sampleRecord()); err != nil {
		t.Fatalf("Export: %v", err)
	}
	if err := e.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	if !strings.Contains(string(data), "<cdrs>") || !strings.Contains(string(data), "</cdrs>") {
		t.Errorf("xml document is not closed:\n%s", data)
	}
}

func TestOpenRejectsUnknownAndMissingPath(t *testing.T) {
	if _, err := Open(config.CDRConfig{Exporter: "kafka"}); err == nil {
		t.Error("unknown exporter = nil error")
	}
	if _, err := Open(config.CDRConfig{Exporter: "csv"}); err == nil {
		t.Error("csv without path = nil error")
	}
}
