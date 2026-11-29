package store

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/devopshaven/gobelisk/pkg/config"
	"github.com/devopshaven/gobelisk/pkg/tenant"
)

func testConfig(id tenant.ID) *tenant.Config {
	return &tenant.Config{
		Tenant: tenant.Tenant{
			ID:      id,
			Name:    string(id) + " Ltd.",
			Domains: []string{string(id) + ".example.com"},
			Status:  tenant.StatusActive,
		},
		Endpoints: []tenant.Endpoint{
			{Number: "100", DisplayName: "Alice", Auth: tenant.EndpointAuth{Username: "100", PasswordRef: string(id) + "/100"}},
		},
		Trunks: []config.TrunkConfig{{Name: "uplink", Type: "sip", Host: "sip.example.com"}},
		OutboundRoutes: []config.OutboundRoute{
			{Name: "national", Pattern: "06*", Trunk: "uplink"},
		},
		Queues: []config.QueueConfig{{Name: "support", Members: []string{"100"}}},
	}
}

func newStore(t *testing.T) *FileStore {
	t.Helper()
	s, err := NewFile(t.TempDir())
	if err != nil {
		t.Fatalf("NewFile: %v", err)
	}
	return s
}

func TestSaveAndLoadRoundTrip(t *testing.T) {
	s := newStore(t)
	ctx := context.Background()
	cfg := testConfig("acme")

	rev, err := s.Save(ctx, cfg, SaveOptions{UpdatedBy: "admin"})
	if err != nil {
		t.Fatalf("Save: %v", err)
	}
	if rev != 1 {
		t.Fatalf("revision = %d, want 1", rev)
	}

	got, gotRev, err := s.Load(ctx, "acme")
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if gotRev != rev {
		t.Errorf("loaded revision = %d, want %d", gotRev, rev)
	}
	if got.Tenant.Name != cfg.Tenant.Name || got.Tenant.Domains[0] != "acme.example.com" {
		t.Errorf("tenant = %+v", got.Tenant)
	}
	if len(got.Endpoints) != 1 || got.Endpoints[0].Number != "100" {
		t.Errorf("endpoints = %+v", got.Endpoints)
	}
	if len(got.Trunks) != 1 || got.Trunks[0].Name != "uplink" {
		t.Errorf("trunks = %+v", got.Trunks)
	}
	if len(got.OutboundRoutes) != 1 || got.OutboundRoutes[0].Pattern != "06*" {
		t.Errorf("routes = %+v", got.OutboundRoutes)
	}
	if len(got.Queues) != 1 || got.Queues[0].Members[0] != "100" {
		t.Errorf("queues = %+v", got.Queues)
	}

	// The revision is on disk as a self-contained snapshot.
	dir := filepath.Join(s.Root(), "tenants", "acme", "revisions", "000000000001")
	for _, name := range []string{fileTenant, fileEndpoints, fileTrunks, fileOutboundRoutes, fileQueues, manifestFile} {
		if _, err := os.Stat(filepath.Join(dir, name)); err != nil {
			t.Errorf("missing snapshot file %s: %v", name, err)
		}
	}
}

func TestOptimisticConcurrency(t *testing.T) {
	s := newStore(t)
	ctx := context.Background()

	rev1, err := s.Save(ctx, testConfig("acme"), SaveOptions{})
	if err != nil {
		t.Fatal(err)
	}
	stale := rev1
	cfg := testConfig("acme")
	cfg.Tenant.Name = "Renamed"

	if _, err := s.Save(ctx, cfg, SaveOptions{IfRevision: &stale}); err != nil {
		t.Fatalf("save with current revision: %v", err)
	}

	_, err = s.Save(ctx, cfg, SaveOptions{IfRevision: &stale})
	var conflict *ConflictError
	if !errors.As(err, &conflict) {
		t.Fatalf("stale save error = %v, want ConflictError", err)
	}
	if conflict.Current != rev1+1 {
		t.Errorf("conflict current = %d, want %d", conflict.Current, rev1+1)
	}
}

func TestCreateOnlyIfAbsent(t *testing.T) {
	s := newStore(t)
	ctx := context.Background()
	zero := uint64(0)

	if _, err := s.Save(ctx, testConfig("acme"), SaveOptions{IfRevision: &zero}); err != nil {
		t.Fatalf("create: %v", err)
	}
	var conflict *ConflictError
	if _, err := s.Save(ctx, testConfig("acme"), SaveOptions{IfRevision: &zero}); !errors.As(err, &conflict) {
		t.Fatalf("second create error = %v, want ConflictError", err)
	}
}

func TestRollbackCreatesNewRevision(t *testing.T) {
	s := newStore(t)
	ctx := context.Background()

	cfg := testConfig("acme")
	rev1, _ := s.Save(ctx, cfg, SaveOptions{})
	cfg.Tenant.Name = "Renamed"
	rev2, _ := s.Save(ctx, cfg, SaveOptions{})

	rev3, err := s.Rollback(ctx, "acme", rev1, "admin")
	if err != nil {
		t.Fatalf("Rollback: %v", err)
	}
	if rev3 != rev2+1 {
		t.Errorf("rollback revision = %d, want %d", rev3, rev2+1)
	}
	got, _, _ := s.Load(ctx, "acme")
	if got.Tenant.Name == "Renamed" {
		t.Error("rollback did not restore the old name")
	}
	revs, err := s.Revisions(ctx, "acme")
	if err != nil || len(revs) != 3 || revs[0] != rev3 {
		t.Errorf("revisions = %v, %v", revs, err)
	}
	if _, err := s.Rollback(ctx, "acme", 99, ""); err == nil {
		t.Error("rollback to a missing revision succeeded")
	}
}

func TestListAndDelete(t *testing.T) {
	s := newStore(t)
	ctx := context.Background()

	if _, err := s.Save(ctx, testConfig("acme"), SaveOptions{UpdatedBy: "admin"}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Save(ctx, testConfig("globex"), SaveOptions{}); err != nil {
		t.Fatal(err)
	}
	list, err := s.List(ctx)
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(list) != 2 || list[0].ID != "acme" || list[1].ID != "globex" {
		t.Fatalf("list = %+v", list)
	}
	if list[0].Revision != 1 || list[0].UpdatedBy != "admin" {
		t.Errorf("meta = %+v", list[0])
	}

	if err := s.Delete(ctx, "acme"); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	if _, _, err := s.Load(ctx, "acme"); !errors.Is(err, ErrNotFound) {
		t.Errorf("Load after delete = %v, want ErrNotFound", err)
	}
	if err := s.Delete(ctx, "acme"); !errors.Is(err, ErrNotFound) {
		t.Errorf("second delete = %v, want ErrNotFound", err)
	}
}

func TestSaveRejectsInvalidConfig(t *testing.T) {
	s := newStore(t)
	cfg := testConfig("acme")
	cfg.Queues[0].Members = nil

	_, err := s.Save(context.Background(), cfg, SaveOptions{})
	var verr *tenant.ValidationError
	if !errors.As(err, &verr) {
		t.Fatalf("Save error = %v, want ValidationError", err)
	}
	if _, _, err := s.Load(context.Background(), "acme"); !errors.Is(err, ErrNotFound) {
		t.Error("invalid save created a tenant")
	}
}

func TestRetentionKeepsRecentRevisions(t *testing.T) {
	s := newStore(t)
	ctx := context.Background()
	cfg := testConfig("acme")
	for i := 0; i < 5; i++ {
		cfg.Tenant.Name = "ACME " + string(rune('A'+i))
		if _, err := s.Save(ctx, cfg, SaveOptions{Retain: 3}); err != nil {
			t.Fatal(err)
		}
	}
	revs, err := s.Revisions(ctx, "acme")
	if err != nil {
		t.Fatal(err)
	}
	if len(revs) != 3 {
		t.Errorf("revisions = %v, want 3 kept", revs)
	}
}

func TestConcurrentSavesSerialise(t *testing.T) {
	s := newStore(t)
	ctx := context.Background()
	if _, err := s.Save(ctx, testConfig("acme"), SaveOptions{}); err != nil {
		t.Fatal(err)
	}

	var wg sync.WaitGroup
	for i := 0; i < 10; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			cfg := testConfig("acme")
			cfg.Tenant.Name = "ACME"
			_, _ = s.Save(ctx, cfg, SaveOptions{})
		}(i)
	}
	wg.Wait()

	_, rev, err := s.Load(ctx, "acme")
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if rev != 11 {
		t.Errorf("revision = %d, want 11", rev)
	}
	revs, _ := s.Revisions(ctx, "acme")
	if len(revs) != 11 {
		t.Errorf("stored revisions = %d, want 11", len(revs))
	}
}

func TestLoadMissingTenant(t *testing.T) {
	s := newStore(t)
	if _, _, err := s.Load(context.Background(), "nope"); !errors.Is(err, ErrNotFound) {
		t.Errorf("Load = %v, want ErrNotFound", err)
	}
}
