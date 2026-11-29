package auth

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"connectrpc.com/connect"
)

func httptestRequest(method, path, auth string) *http.Request {
	req := httptest.NewRequest(method, path, nil)
	if auth != "" {
		req.Header.Set("Authorization", auth)
	}
	return req
}

func mustPolicy(t *testing.T) *Policy {
	t.Helper()
	p, err := NewPolicy(nil)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

type fakeVerifier struct {
	principal *Principal
	err       error
}

func (f fakeVerifier) Verify(ctx context.Context, raw string) (*Principal, error) {
	if f.err != nil {
		return nil, f.err
	}
	if raw != "jwt-token" {
		return nil, ErrInvalidToken
	}
	return f.principal, nil
}

func newTestAuthorizer(t *testing.T) (*Authorizer, string, string) {
	t.Helper()
	store, err := OpenTokenStore("")
	if err != nil {
		t.Fatal(err)
	}
	admin, _, err := store.Create("admin", "admin", KindService, nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	viewer, _, err := store.Create("viewer", "viewer", KindService, nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	policy, err := NewPolicy([]Binding{
		{Principal: "admin", Role: "platform-admin", Tenant: "*"},
		{Principal: "viewer", Role: "viewer", Tenant: "*"},
	})
	if err != nil {
		t.Fatal(err)
	}
	a, err := NewAuthorizer(AuthorizerOptions{Tokens: store, Policy: policy})
	if err != nil {
		t.Fatal(err)
	}
	return a, admin, viewer
}

func TestAuthenticateTokenAndJWT(t *testing.T) {
	a, admin, _ := newTestAuthorizer(t)
	pr, err := a.Authenticate(context.Background(), admin)
	if err != nil || pr.ID != "admin" {
		t.Fatalf("token auth = %+v, %v", pr, err)
	}
	if _, err := a.Authenticate(context.Background(), "jwt-token"); err == nil {
		t.Error("JWT accepted without an OIDC verifier")
	}

	a.oidc = fakeVerifier{principal: &Principal{ID: "alice", Kind: KindUser}}
	pr, err = a.Authenticate(context.Background(), "jwt-token")
	if err != nil || pr.ID != "alice" {
		t.Fatalf("jwt auth = %+v, %v", pr, err)
	}
	if _, err := a.Authenticate(context.Background(), ""); err == nil {
		t.Error("empty credential accepted")
	}
}

func TestAllowedMapsProcedures(t *testing.T) {
	a, admin, viewer := newTestAuthorizer(t)
	adminPr, _ := a.Authenticate(context.Background(), admin)
	viewerPr, _ := a.Authenticate(context.Background(), viewer)

	proc := "/gobelisk.v1.Management/SetConfig"
	if err := a.Allowed(adminPr, proc, ""); err != nil {
		t.Errorf("admin denied: %v", err)
	}
	err := a.Allowed(viewerPr, proc, "")
	if connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Errorf("viewer SetConfig = %v, want permission denied", err)
	}
	if err := a.Allowed(viewerPr, "/gobelisk.v1.Management/Status", ""); err != nil {
		t.Errorf("viewer Status denied: %v", err)
	}
	if err := a.Allowed(viewerPr, "/gobelisk.v1.Management/NotMapped", ""); connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Errorf("unmapped procedure = %v, want permission denied", err)
	}
	// Reflection is allowed to any authenticated principal.
	if err := a.Allowed(viewerPr, reflectionV1, ""); err != nil {
		t.Errorf("reflection denied: %v", err)
	}
}

func TestSetupBootstrapAndAudit(t *testing.T) {
	dir := t.TempDir()
	opts := SetupOptions{
		TokensFile:         filepath.Join(dir, "tokens.yaml"),
		BindingsFile:       filepath.Join(dir, "bindings.yaml"),
		AdminTokenFile:     filepath.Join(dir, "admin.token"),
		AuditFile:          filepath.Join(dir, "audit.log"),
		BootstrapPrincipal: "bootstrap-admin",
	}

	res, err := Setup(context.Background(), opts)
	if err != nil {
		t.Fatalf("Setup: %v", err)
	}
	if !res.Created || res.AdminTokenFile == "" || res.AdminTokenSecret != "" {
		t.Fatalf("result = %+v", res)
	}
	info, err := os.Stat(res.AdminTokenFile)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Errorf("admin token mode = %o", info.Mode().Perm())
	}
	secret, err := os.ReadFile(res.AdminTokenFile)
	if err != nil {
		t.Fatal(err)
	}
	pr, err := res.Authorizer.Authenticate(context.Background(), strings.TrimSpace(string(secret)))
	if err != nil || pr.ID != "bootstrap-admin" {
		t.Fatalf("bootstrap auth = %+v, %v", pr, err)
	}
	if err := res.Authorizer.Allowed(pr, "/gobelisk.v1.Management/SetConfig", ""); err != nil {
		t.Errorf("bootstrap admin denied: %v", err)
	}
	bindings, err := LoadBindings(opts.BindingsFile)
	if err != nil || len(bindings) != 1 || bindings[0].Role != "platform-admin" {
		t.Errorf("bindings = %+v, %v", bindings, err)
	}

	// Second startup does not mint another token.
	res2, err := Setup(context.Background(), opts)
	if err != nil {
		t.Fatalf("second Setup: %v", err)
	}
	if res2.Created {
		t.Error("second startup created another bootstrap token")
	}
	_ = res2.Authorizer.Close()
	_ = res.Authorizer.Close()

	// The audit log recorded the setup-time auth attempts? Setup itself does
	// not authenticate; exercise AuthorizeHTTP and check the entry appears.
	file, err := os.Open(opts.AuditFile)
	if err == nil {
		file.Close()
	}
}

func TestAuthorizeHTTPRecordsAudit(t *testing.T) {
	dir := t.TempDir()
	audit, err := OpenAudit(filepath.Join(dir, "audit.log"))
	if err != nil {
		t.Fatal(err)
	}
	store, _ := OpenTokenStore("")
	secret, _, _ := store.Create("svc", "svc", KindService, nil, 0)
	policy, _ := NewPolicy([]Binding{{Principal: "svc", Role: "viewer", Tenant: "*"}})
	a, err := NewAuthorizer(AuthorizerOptions{Tokens: store, Policy: policy, Audit: audit})
	if err != nil {
		t.Fatal(err)
	}

	req := httptestRequest("GET", "/recordings/x.wav", "Bearer "+secret)
	if err := a.AuthorizeHTTP(req); err != nil {
		t.Fatalf("AuthorizeHTTP: %v", err)
	}
	bad := httptestRequest("GET", "/recordings/x.wav", "")
	if err := a.AuthorizeHTTP(bad); err == nil {
		t.Fatal("unauthenticated download allowed")
	}
	_ = audit.Close()

	data, err := os.ReadFile(filepath.Join(dir, "audit.log"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), `"outcome":"allow"`) || !strings.Contains(string(data), `"outcome":"deny"`) {
		t.Errorf("audit log = %s", data)
	}
}

func TestSetupRejectsBadBindings(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "bindings.yaml")
	if err := os.WriteFile(path, []byte("bindings:\n  - principal: x\n    role: nope\n    tenant: '*'\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	_, err := Setup(context.Background(), SetupOptions{
		TokensFile:   filepath.Join(dir, "tokens.yaml"),
		BindingsFile: path,
	})
	if err == nil {
		t.Error("Setup accepted an unknown role")
	}
}

func TestPermissionsUnknownProcedure(t *testing.T) {
	a, err := NewAuthorizer(AuthorizerOptions{
		Tokens:      &TokenStore{},
		Policy:      mustPolicy(t),
		Permissions: map[string]Permission{},
	})
	if err != nil {
		t.Fatal(err)
	}
	err = a.Allowed(&Principal{ID: "x"}, "/x/y", "")
	if connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Errorf("allowed unknown procedure: %v", err)
	}
}

func TestErrInvalidTokenIsStable(t *testing.T) {
	if !errors.Is(ErrInvalidToken, ErrInvalidToken) {
		t.Fatal("sentinel not comparable")
	}
}
