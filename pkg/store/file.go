// Package store persists tenant configurations. The file store keeps one
// immutable revision directory per applied configuration and a small "current"
// pointer, so a save is atomic (rename the pointer), rollback is cheap, and a
// reader never sees a half-written configuration.
package store

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/devopshaven/gobelisk/pkg/config"
	"github.com/devopshaven/gobelisk/pkg/tenant"
)

// ErrNotFound is returned when a tenant does not exist.
var ErrNotFound = errors.New("tenant not found")

// ConflictError reports an optimistic-concurrency failure.
type ConflictError struct {
	Current uint64
}

func (e *ConflictError) Error() string {
	return fmt.Sprintf("configuration changed: current revision is %d", e.Current)
}

// SaveOptions controls a write.
type SaveOptions struct {
	// IfRevision, when set, requires the current revision to match. Use 0 to
	// create a tenant only if it does not exist yet.
	IfRevision *uint64
	// UpdatedBy is recorded in the revision manifest (principal id).
	UpdatedBy string
	// Retain is how many revisions to keep (default 20, minimum 1).
	Retain int
}

// Meta describes a tenant without loading its full configuration.
type Meta struct {
	ID        tenant.ID     `json:"id"`
	Name      string        `json:"name"`
	Status    tenant.Status `json:"status"`
	Domains   []string      `json:"domains,omitempty"`
	Revision  uint64        `json:"revision"`
	UpdatedAt time.Time     `json:"updated_at"`
	UpdatedBy string        `json:"updated_by,omitempty"`
}

// Store is the persistence contract for tenant configurations.
type Store interface {
	List(ctx context.Context) ([]Meta, error)
	Load(ctx context.Context, id tenant.ID) (*tenant.Config, uint64, error)
	Save(ctx context.Context, cfg *tenant.Config, opts SaveOptions) (uint64, error)
	Revisions(ctx context.Context, id tenant.ID) ([]uint64, error)
	Rollback(ctx context.Context, id tenant.ID, rev uint64, updatedBy string) (uint64, error)
	Delete(ctx context.Context, id tenant.ID) error
}

const (
	currentFile  = "current"
	revisionsDir = "revisions"
	manifestFile = "manifest.yaml"
	tenantsDir   = "tenants"

	fileTenant         = "tenant.yaml"
	fileEndpoints      = "endpoints.yaml"
	fileTrunks         = "trunks.yaml"
	fileInboundRoutes  = "inbound_routes.yaml"
	fileOutboundRoutes = "outbound_routes.yaml"
	fileDialplan       = "dialplan.yaml"
	fileQueues         = "queues.yaml"
	fileFeatures       = "features.yaml"
	fileSecurity       = "security.yaml"
	fileMedia          = "media.yaml"
	fileRecording      = "recording.yaml"
)

// FileStore stores tenants as YAML revision directories under root/tenants.
type FileStore struct {
	root   string
	retain int
	mu     sync.Mutex
}

// NewFile creates a file store rooted at dir and ensures the tenants directory
// exists.
func NewFile(dir string) (*FileStore, error) {
	abs, err := filepath.Abs(dir)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(filepath.Join(abs, tenantsDir), 0o750); err != nil {
		return nil, err
	}
	return &FileStore{root: abs, retain: 20}, nil
}

// Root returns the store directory.
func (s *FileStore) Root() string { return s.root }

func (s *FileStore) tenantDir(id tenant.ID) string {
	return filepath.Join(s.root, tenantsDir, string(id))
}

func (s *FileStore) revisionDir(id tenant.ID, rev uint64) string {
	return filepath.Join(s.tenantDir(id), revisionsDir, fmt.Sprintf("%012d", rev))
}

type manifest struct {
	Revision  uint64    `yaml:"revision"`
	UpdatedAt time.Time `yaml:"updated_at"`
	UpdatedBy string    `yaml:"updated_by,omitempty"`
}

// List returns every tenant's metadata.
func (s *FileStore) List(ctx context.Context) ([]Meta, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	entries, err := os.ReadDir(filepath.Join(s.root, tenantsDir))
	if err != nil {
		return nil, err
	}
	out := make([]Meta, 0, len(entries))
	for _, e := range entries {
		if !e.IsDir() || strings.HasPrefix(e.Name(), ".") {
			continue
		}
		id := tenant.ID(e.Name())
		rev, err := s.readCurrent(id)
		if err != nil {
			continue // incomplete or removed concurrently
		}
		cfg, err := s.loadRevision(id, rev)
		if err != nil {
			continue
		}
		m := Meta{
			ID:       cfg.Tenant.ID,
			Name:     cfg.Tenant.Name,
			Status:   cfg.Tenant.Status,
			Domains:  cfg.Tenant.Domains,
			Revision: rev,
		}
		if m.ID == "" {
			m.ID = id
		}
		if man, err := s.readManifest(id, rev); err == nil {
			m.UpdatedAt = man.UpdatedAt
			m.UpdatedBy = man.UpdatedBy
		}
		out = append(out, m)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out, nil
}

// Load returns a tenant configuration at its current revision.
func (s *FileStore) Load(ctx context.Context, id tenant.ID) (*tenant.Config, uint64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	rev, err := s.readCurrent(id)
	if err != nil {
		return nil, 0, err
	}
	cfg, err := s.loadRevision(id, rev)
	if err != nil {
		return nil, 0, err
	}
	return cfg, rev, nil
}

// Save validates and writes a new revision, then points "current" at it.
func (s *FileStore) Save(ctx context.Context, cfg *tenant.Config, opts SaveOptions) (uint64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.saveLocked(cfg, opts)
}

func (s *FileStore) saveLocked(cfg *tenant.Config, opts SaveOptions) (uint64, error) {
	if cfg == nil || cfg.Tenant.ID == "" {
		return 0, &tenant.ValidationError{Issues: []tenant.Issue{{
			Severity: tenant.SeverityError, Path: "tenant.id", Message: "is required",
		}}}
	}
	if issues := tenant.Validate(cfg); tenant.HasErrors(issues) {
		return 0, &tenant.ValidationError{Issues: issues}
	}

	id := cfg.Tenant.ID
	current, err := s.readCurrent(id)
	if err != nil && !errors.Is(err, ErrNotFound) {
		return 0, err
	}
	if opts.IfRevision != nil && *opts.IfRevision != current {
		return 0, &ConflictError{Current: current}
	}

	rev := current + 1
	revDir := s.revisionDir(id, rev)
	stage := filepath.Join(s.tenantDir(id), revisionsDir, fmt.Sprintf(".tmp-%012d-%d", rev, os.Getpid()))
	if err := os.MkdirAll(stage, 0o750); err != nil {
		return 0, err
	}
	cleanup := func() { _ = os.RemoveAll(stage) }

	files := map[string]any{
		fileTenant: cfg.Tenant,
		fileEndpoints: struct {
			Endpoints []tenant.Endpoint `yaml:"endpoints"`
		}{cfg.Endpoints},
		fileTrunks: struct {
			Trunks []config.TrunkConfig `yaml:"trunks"`
		}{cfg.Trunks},
		fileInboundRoutes: struct {
			Routes []config.InboundRoute `yaml:"inbound_routes"`
		}{cfg.InboundRoutes},
		fileOutboundRoutes: struct {
			Routes []config.OutboundRoute `yaml:"outbound_routes"`
		}{cfg.OutboundRoutes},
		fileDialplan: cfg.Dialplan,
		fileQueues: struct {
			Queues []config.QueueConfig `yaml:"queues"`
		}{cfg.Queues},
		fileFeatures:  cfg.Features,
		fileSecurity:  cfg.Security,
		fileMedia:     cfg.Media,
		fileRecording: cfg.Recording,
	}
	for name, value := range files {
		if err := writeYAML(filepath.Join(stage, name), value); err != nil {
			cleanup()
			return 0, err
		}
	}
	man := manifest{Revision: rev, UpdatedAt: time.Now().UTC(), UpdatedBy: opts.UpdatedBy}
	if err := writeYAML(filepath.Join(stage, manifestFile), man); err != nil {
		cleanup()
		return 0, err
	}
	if err := syncDir(stage); err != nil {
		cleanup()
		return 0, err
	}
	if err := os.Rename(stage, revDir); err != nil {
		cleanup()
		return 0, err
	}
	if err := syncDir(filepath.Join(s.tenantDir(id), revisionsDir)); err != nil {
		return 0, err
	}
	if err := s.writeCurrent(id, rev); err != nil {
		return 0, err
	}
	s.pruneLocked(id, opts.Retain)
	return rev, nil
}

// Revisions lists the stored revision numbers, newest first.
func (s *FileStore) Revisions(ctx context.Context, id tenant.ID) ([]uint64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, err := s.readCurrent(id); err != nil {
		return nil, err
	}
	entries, err := os.ReadDir(filepath.Join(s.tenantDir(id), revisionsDir))
	if err != nil {
		return nil, err
	}
	var revs []uint64
	for _, e := range entries {
		if !e.IsDir() || strings.HasPrefix(e.Name(), ".") {
			continue
		}
		n, err := strconv.ParseUint(e.Name(), 10, 64)
		if err != nil {
			continue
		}
		revs = append(revs, n)
	}
	sort.Slice(revs, func(i, j int) bool { return revs[i] > revs[j] })
	return revs, nil
}

// Rollback re-applies an older revision as a new one, so revisions stay
// monotonic and optimistic concurrency keeps working.
func (s *FileStore) Rollback(ctx context.Context, id tenant.ID, rev uint64, updatedBy string) (uint64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	current, err := s.readCurrent(id)
	if err != nil {
		return 0, err
	}
	if rev == 0 || rev > current {
		return 0, fmt.Errorf("revision %d does not exist", rev)
	}
	cfg, err := s.loadRevision(id, rev)
	if err != nil {
		return 0, err
	}
	return s.saveLocked(cfg, SaveOptions{IfRevision: &current, UpdatedBy: updatedBy})
}

// Delete removes a tenant and all its revisions.
func (s *FileStore) Delete(ctx context.Context, id tenant.ID) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, err := s.readCurrent(id); err != nil {
		return err
	}
	return os.RemoveAll(s.tenantDir(id))
}

// ---- internals ----

func (s *FileStore) readCurrent(id tenant.ID) (uint64, error) {
	data, err := os.ReadFile(filepath.Join(s.tenantDir(id), currentFile))
	if err != nil {
		if os.IsNotExist(err) {
			return 0, ErrNotFound
		}
		return 0, err
	}
	rev, err := strconv.ParseUint(strings.TrimSpace(string(data)), 10, 64)
	if err != nil || rev == 0 {
		return 0, fmt.Errorf("tenant %s: corrupt current pointer", id)
	}
	return rev, nil
}

func (s *FileStore) writeCurrent(id tenant.ID, rev uint64) error {
	dir := s.tenantDir(id)
	tmp := filepath.Join(dir, currentFile+".tmp")
	if err := writeFileSync(tmp, []byte(fmt.Sprintf("%d\n", rev))); err != nil {
		return err
	}
	if err := os.Rename(tmp, filepath.Join(dir, currentFile)); err != nil {
		return err
	}
	return syncDir(dir)
}

func (s *FileStore) loadRevision(id tenant.ID, rev uint64) (*tenant.Config, error) {
	dir := s.revisionDir(id, rev)
	if _, err := os.Stat(dir); err != nil {
		if os.IsNotExist(err) {
			return nil, fmt.Errorf("tenant %s: revision %d is missing", id, rev)
		}
		return nil, err
	}
	cfg := &tenant.Config{}
	read := func(name string, out any) error {
		data, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			if os.IsNotExist(err) {
				return nil // optional file
			}
			return err
		}
		return yaml.Unmarshal(data, out)
	}
	if err := read(fileTenant, &cfg.Tenant); err != nil {
		return nil, err
	}
	// Decode into wrappers whose slices are backed by locals, then assign.
	var endpoints struct {
		Endpoints []tenant.Endpoint `yaml:"endpoints"`
	}
	if err := read(fileEndpoints, &endpoints); err != nil {
		return nil, err
	}
	cfg.Endpoints = endpoints.Endpoints
	var trunks struct {
		Trunks []config.TrunkConfig `yaml:"trunks"`
	}
	if err := read(fileTrunks, &trunks); err != nil {
		return nil, err
	}
	cfg.Trunks = trunks.Trunks
	var inbound struct {
		Routes []config.InboundRoute `yaml:"inbound_routes"`
	}
	if err := read(fileInboundRoutes, &inbound); err != nil {
		return nil, err
	}
	cfg.InboundRoutes = inbound.Routes
	var outbound struct {
		Routes []config.OutboundRoute `yaml:"outbound_routes"`
	}
	if err := read(fileOutboundRoutes, &outbound); err != nil {
		return nil, err
	}
	cfg.OutboundRoutes = outbound.Routes
	if err := read(fileDialplan, &cfg.Dialplan); err != nil {
		return nil, err
	}
	var queues struct {
		Queues []config.QueueConfig `yaml:"queues"`
	}
	if err := read(fileQueues, &queues); err != nil {
		return nil, err
	}
	cfg.Queues = queues.Queues
	if err := read(fileFeatures, &cfg.Features); err != nil {
		return nil, err
	}
	if err := read(fileSecurity, &cfg.Security); err != nil {
		return nil, err
	}
	if err := read(fileMedia, &cfg.Media); err != nil {
		return nil, err
	}
	if err := read(fileRecording, &cfg.Recording); err != nil {
		return nil, err
	}
	if cfg.Tenant.ID == "" {
		cfg.Tenant.ID = id
	}
	return cfg, nil
}

func (s *FileStore) readManifest(id tenant.ID, rev uint64) (manifest, error) {
	var man manifest
	data, err := os.ReadFile(filepath.Join(s.revisionDir(id, rev), manifestFile))
	if err != nil {
		return man, err
	}
	return man, yaml.Unmarshal(data, &man)
}

func (s *FileStore) pruneLocked(id tenant.ID, retain int) {
	if retain <= 0 {
		retain = s.retain
	}
	if retain < 1 {
		retain = 1
	}
	current, err := s.readCurrent(id)
	if err != nil {
		return
	}
	entries, err := os.ReadDir(filepath.Join(s.tenantDir(id), revisionsDir))
	if err != nil {
		return
	}
	var revs []uint64
	for _, e := range entries {
		if !e.IsDir() || strings.HasPrefix(e.Name(), ".") {
			continue
		}
		if n, err := strconv.ParseUint(e.Name(), 10, 64); err == nil && n < current {
			revs = append(revs, n)
		}
	}
	sort.Slice(revs, func(i, j int) bool { return revs[i] < revs[j] })
	for len(revs) > retain-1 {
		_ = os.RemoveAll(s.revisionDir(id, revs[0]))
		revs = revs[1:]
	}
}

func writeYAML(path string, value any) error {
	data, err := yaml.Marshal(value)
	if err != nil {
		return err
	}
	return writeFileSync(path, data)
}

func writeFileSync(path string, data []byte) error {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o640)
	if err != nil {
		return err
	}
	if _, err := f.Write(data); err != nil {
		f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		f.Close()
		return err
	}
	return f.Close()
}

func syncDir(path string) error {
	d, err := os.Open(path)
	if err != nil {
		return err
	}
	defer d.Close()
	return d.Sync()
}
