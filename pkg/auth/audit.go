package auth

import (
	"encoding/json"
	"os"
	"path/filepath"
	"sync"
	"time"
)

// AuditEntry is one management action or attempt.
type AuditEntry struct {
	At         time.Time `json:"at"`
	Principal  string    `json:"principal,omitempty"`
	Tenant     string    `json:"tenant,omitempty"`
	Procedure  string    `json:"procedure"`
	Outcome    string    `json:"outcome"` // allow | deny | error
	Code       string    `json:"code,omitempty"`
	RemoteAddr string    `json:"remote_addr,omitempty"`
	Detail     string    `json:"detail,omitempty"`
}

// AuditLog appends management events as JSON lines. A nil log discards.
type AuditLog struct {
	mu sync.Mutex
	f  *os.File
}

// OpenAudit opens (or creates) the audit log with 0600 permissions. An empty
// path returns a nil log, which discards entries.
func OpenAudit(path string) (*AuditLog, error) {
	if path == "" {
		return nil, nil
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return nil, err
	}
	return &AuditLog{f: f}, nil
}

// Record appends an entry. It never fails the request.
func (a *AuditLog) Record(e AuditEntry) {
	if a == nil || a.f == nil {
		return
	}
	if e.At.IsZero() {
		e.At = time.Now().UTC()
	}
	line, err := json.Marshal(e)
	if err != nil {
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	_, _ = a.f.Write(append(line, '\n'))
}

// Close closes the underlying file.
func (a *AuditLog) Close() error {
	if a == nil || a.f == nil {
		return nil
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	err := a.f.Close()
	a.f = nil
	return err
}

// Path returns the audit file path, if any.
func (a *AuditLog) Path() string {
	if a == nil || a.f == nil {
		return ""
	}
	return a.f.Name()
}
