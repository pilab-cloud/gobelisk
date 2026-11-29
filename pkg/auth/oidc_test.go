package auth

import "testing"

func TestPrincipalFromClaims(t *testing.T) {
	claims := map[string]any{
		"email":  "alice@example.com",
		"name":   "Alice",
		"groups": []any{"acme-ops", "platform"},
		"tenant": "acme",
	}
	pr := PrincipalFromClaims("sub-1", claims, "", "")
	if pr.ID != "sub-1" || pr.Name != "Alice" || pr.Tenant != "acme" {
		t.Errorf("principal = %+v", pr)
	}
	if len(pr.Groups) != 2 || pr.Groups[0] != "acme-ops" {
		t.Errorf("groups = %v", pr.Groups)
	}
	if pr.Kind != KindUser {
		t.Errorf("kind = %q", pr.Kind)
	}
}

func TestPrincipalFromClaimsCustomClaims(t *testing.T) {
	claims := map[string]any{
		"preferred_username": "bob",
		"roles":              "ops,dev",
		"org":                "globex",
	}
	pr := PrincipalFromClaims("sub-2", claims, "roles", "org")
	if pr.Name != "bob" || pr.Tenant != "globex" {
		t.Errorf("principal = %+v", pr)
	}
	if len(pr.Groups) != 2 || pr.Groups[1] != "dev" {
		t.Errorf("groups = %v", pr.Groups)
	}
}

func TestPrincipalFromClaimsFallbacks(t *testing.T) {
	pr := PrincipalFromClaims("", map[string]any{"email": "x@example.com"}, "", "")
	if pr.ID != "x@example.com" {
		t.Errorf("id = %q, want email fallback", pr.ID)
	}

	pr = PrincipalFromClaims("sub-3", map[string]any{}, "", "")
	if pr.ID != "sub-3" || pr.Name != "" || len(pr.Groups) != 0 || pr.Tenant != "" {
		t.Errorf("principal = %+v", pr)
	}
}
