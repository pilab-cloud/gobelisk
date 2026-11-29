package auth

import (
	"path/filepath"
	"testing"
)

func TestViewerCanReadButNotWrite(t *testing.T) {
	p, err := NewPolicy([]Binding{{Principal: "alice", Role: "viewer", Tenant: "acme"}})
	if err != nil {
		t.Fatal(err)
	}
	alice := &Principal{ID: "alice", Kind: KindUser}

	if !p.Allow(alice, "acme", PermEndpointRead) {
		t.Error("viewer cannot read endpoints")
	}
	if p.Allow(alice, "acme", PermEndpointWrite) {
		t.Error("viewer can write endpoints")
	}
	if p.Allow(alice, "acme", PermCallControl) {
		t.Error("viewer can control calls")
	}
}

func TestOperatorCanControlCallsButNotConfigure(t *testing.T) {
	p, _ := NewPolicy([]Binding{{Principal: "bob", Role: "operator", Tenant: "acme"}})
	bob := &Principal{ID: "bob"}

	if !p.Allow(bob, "acme", PermCallControl) {
		t.Error("operator cannot control calls")
	}
	if p.Allow(bob, "acme", PermEndpointWrite) {
		t.Error("operator can write endpoints")
	}
}

func TestTenantAdminIsScopedToOneTenant(t *testing.T) {
	p, _ := NewPolicy([]Binding{{Principal: "carol", Role: "tenant-admin", Tenant: "acme"}})
	carol := &Principal{ID: "carol"}

	if !p.Allow(carol, "acme", PermDialplanWrite) {
		t.Error("tenant admin cannot write the dialplan")
	}
	if p.Allow(carol, "globex", PermDialplanWrite) {
		t.Error("tenant admin crossed into another tenant")
	}
	if p.Allow(carol, "acme", PermTenantWrite) {
		t.Error("tenant admin can create tenants")
	}
}

func TestGroupAndTokenBindings(t *testing.T) {
	p, err := NewPolicy([]Binding{
		{Principal: "group:acme-ops", Role: "operator", Tenant: "acme"},
		{Principal: "token:tok_ci", Role: "viewer", Tenant: "acme"},
	})
	if err != nil {
		t.Fatal(err)
	}
	ops := &Principal{ID: "dave", Groups: []string{"acme-ops"}}
	if !p.Allow(ops, "acme", PermCallControl) {
		t.Error("group binding did not apply")
	}
	ci := &Principal{ID: "ci", TokenID: "tok_ci"}
	if !p.Allow(ci, "acme", PermCallRead) || p.Allow(ci, "acme", PermCallControl) {
		t.Error("token binding has the wrong role")
	}
}

func TestWildcardBindingAndPermission(t *testing.T) {
	p, _ := NewPolicy([]Binding{{Principal: "*", Role: "viewer", Tenant: "*"}})
	anon := &Principal{ID: "anyone"}
	if !p.Allow(anon, "acme", PermCallRead) {
		t.Error("wildcard binding did not apply")
	}
	if p.Allow(anon, "acme", PermCallControl) {
		t.Error("wildcard viewer escalated")
	}
}

func TestPrincipalTenantRestriction(t *testing.T) {
	p, _ := NewPolicy([]Binding{{Principal: "erin", Role: "tenant-admin", Tenant: "acme"}})
	erin := &Principal{ID: "erin", Tenant: "globex"}
	if p.Allow(erin, "acme", PermCallRead) {
		t.Error("IdP tenant restriction was ignored")
	}
	if p.Allow(erin, "globex", PermCallRead) {
		t.Error("acme binding leaked into globex")
	}
}

func TestUnknownRoleIsRejected(t *testing.T) {
	if _, err := NewPolicy([]Binding{{Principal: "x", Role: "root", Tenant: "*"}}); err == nil {
		t.Error("unknown role accepted")
	}
	if _, err := NewPolicy([]Binding{{Principal: "", Role: "viewer", Tenant: "*"}}); err == nil {
		t.Error("empty principal accepted")
	}
	if _, err := NewPolicy([]Binding{{Principal: "x", Role: "viewer", Tenant: ""}}); err == nil {
		t.Error("empty tenant accepted")
	}
}

func TestBindingsRoundTrip(t *testing.T) {
	path := filepath.Join(t.TempDir(), "bindings.yaml")
	in := []Binding{
		{Principal: "group:ops", Role: "operator", Tenant: "acme"},
		{Principal: "admin", Role: "platform-admin", Tenant: "*"},
	}
	if err := SaveBindings(path, in); err != nil {
		t.Fatalf("SaveBindings: %v", err)
	}
	out, err := LoadBindings(path)
	if err != nil {
		t.Fatalf("LoadBindings: %v", err)
	}
	if len(out) != 2 {
		t.Fatalf("bindings = %+v", out)
	}
	// Sorted by tenant then principal.
	if out[0].Principal != "admin" || out[1].Principal != "group:ops" {
		t.Errorf("order = %+v", out)
	}
}

func TestMACOnMissingBindingsFile(t *testing.T) {
	out, err := LoadBindings(filepath.Join(t.TempDir(), "missing.yaml"))
	if err != nil || out != nil {
		t.Errorf("LoadBindings = %v, %v", out, err)
	}
}
