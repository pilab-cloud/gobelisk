package cdr

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/devopshaven/gobelisk/pkg/config"
)

// fileExporter wraps an exporter and closes the file it writes to.
type fileExporter struct {
	Exporter
	f *os.File
}

func (e *fileExporter) Close() error {
	err := e.Exporter.Close()
	if ferr := e.f.Close(); err == nil {
		err = ferr
	}
	return err
}

// Open builds the exporter selected by cfg. The default (empty or "noop")
// discards records. CSV and XML append to cfg.Path; SQL needs a database
// handle injected by the caller.
func Open(cfg config.CDRConfig) (Exporter, error) {
	switch strings.ToLower(strings.TrimSpace(cfg.Exporter)) {
	case "", "noop", "none":
		return Noop{}, nil

	case "csv", "xml":
		if cfg.Path == "" {
			return nil, fmt.Errorf("cdr exporter %q needs a path", cfg.Exporter)
		}
		if err := os.MkdirAll(filepath.Dir(cfg.Path), 0o750); err != nil {
			return nil, err
		}
		f, err := os.OpenFile(cfg.Path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o640)
		if err != nil {
			return nil, err
		}
		if strings.EqualFold(cfg.Exporter, "xml") {
			// An XML file holds one document, so a fresh run starts a new
			// file instead of appending a second root element.
			f.Close()
			f, err = os.OpenFile(cfg.Path, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o640)
			if err != nil {
				return nil, err
			}
			x, err := NewXMLExporter(f)
			if err != nil {
				f.Close()
				return nil, err
			}
			return &fileExporter{Exporter: x, f: f}, nil
		}
		return &fileExporter{Exporter: NewCSVExporter(f), f: f}, nil

	default:
		return nil, fmt.Errorf("unknown cdr exporter %q (want noop, csv or xml)", cfg.Exporter)
	}
}
