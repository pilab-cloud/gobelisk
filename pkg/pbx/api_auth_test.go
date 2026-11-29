package pbx

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"connectrpc.com/connect"
	"github.com/rs/zerolog"

	"github.com/devopshaven/gobelisk/gen/go/gobelisk/v1"
	"github.com/devopshaven/gobelisk/gen/go/gobelisk/v1/gobeliskv1connect"
	"github.com/devopshaven/gobelisk/pkg/auth"
	"github.com/devopshaven/gobelisk/pkg/config"
	"github.com/devopshaven/gobelisk/pkg/dialplan"
)

// newAPIServer serves the management mux over httptest.
func newAPIServer(t *testing.T, s *Server) *httptest.Server {
	t.Helper()
	ts := httptest.NewServer(s.managementMux())
	t.Cleanup(ts.Close)
	return ts
}

func withToken(tok string) connect.ClientOption {
	return connect.WithInterceptors(connect.UnaryInterceptorFunc(
		func(next connect.UnaryFunc) connect.UnaryFunc {
			return func(ctx context.Context, req connect.AnyRequest) (connect.AnyResponse, error) {
				if tok != "" {
					req.Header().Set("Authorization", "Bearer "+tok)
				}
				return next(ctx, req)
			}
		},
	))
}

// TestManagementAPIEnforcesRBAC exercises the real Connect handler with a
// token-backed authorizer: authentication, permission mapping and recordings.
func TestManagementAPIEnforcesRBAC(t *testing.T) {
	dir := t.TempDir()
	store, err := auth.OpenTokenStore(filepath.Join(dir, "tokens.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	adminSecret, _, err := store.Create("admin", "admin", auth.KindService, nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	viewerSecret, _, err := store.Create("viewer", "viewer", auth.KindService, nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	policy, err := auth.NewPolicy([]auth.Binding{
		{Principal: "admin", Role: "platform-admin", Tenant: "*"},
		{Principal: "viewer", Role: "viewer", Tenant: "*"},
	})
	if err != nil {
		t.Fatal(err)
	}
	auditPath := filepath.Join(dir, "audit.log")
	audit, err := auth.OpenAudit(auditPath)
	if err != nil {
		t.Fatal(err)
	}
	authorizer, err := auth.NewAuthorizer(auth.AuthorizerOptions{
		Tokens: store, Policy: policy, Audit: audit,
	})
	if err != nil {
		t.Fatal(err)
	}

	cfg := config.Default()
	cfg.Recording.Dir = filepath.Join(dir, "recordings")
	if err := os.MkdirAll(cfg.Recording.Dir, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cfg.Recording.Dir, "call-a.wav"), []byte("RIFF"), 0o640); err != nil {
		t.Fatal(err)
	}

	s := NewServer(
		WithConfig(cfg),
		WithDialPlan(dialplan.New()),
		WithLogger(zerolog.Nop()),
		WithManagementAuthorizer(authorizer),
	)
	ts := newAPIServer(t, s)

	// No token: unauthenticated.
	anon := gobeliskv1connect.NewManagementClient(ts.Client(), ts.URL)
	if _, err := anon.Status(context.Background(), connect.NewRequest(&gobeliskv1.StatusRequest{})); connect.CodeOf(err) != connect.CodeUnauthenticated {
		t.Fatalf("anonymous Status = %v, want unauthenticated", err)
	}

	// Viewer: node:read works, users:write is denied.
	viewer := gobeliskv1connect.NewManagementClient(ts.Client(), ts.URL, withToken(viewerSecret))
	if _, err := viewer.Status(context.Background(), connect.NewRequest(&gobeliskv1.StatusRequest{})); err != nil {
		t.Fatalf("viewer Status: %v", err)
	}
	if _, err := viewer.AddUser(context.Background(), connect.NewRequest(&gobeliskv1.AddUserRequest{User: "x", Password: "y"})); connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Fatalf("viewer AddUser = %v, want permission denied", err)
	}

	// Platform admin: writes succeed.
	admin := gobeliskv1connect.NewManagementClient(ts.Client(), ts.URL, withToken(adminSecret))
	if _, err := admin.AddUser(context.Background(), connect.NewRequest(&gobeliskv1.AddUserRequest{User: "x", Password: "y"})); err != nil {
		t.Fatalf("admin AddUser: %v", err)
	}

	// Recordings follow the same authorizer.
	resp, err := http.Get(ts.URL + "/recordings/call-a.wav")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("anonymous recording status = %d, want 401", resp.StatusCode)
	}
	req, _ := http.NewRequest("GET", ts.URL+"/recordings/call-a.wav", nil)
	req.Header.Set("Authorization", "Bearer "+viewerSecret)
	resp, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Errorf("authorized recording status = %d, want 200", resp.StatusCode)
	}

	// The audit log shows allow and deny outcomes.
	_ = audit.Close()
	data, err := os.ReadFile(auditPath)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), `"outcome":"allow"`) || !strings.Contains(string(data), `"outcome":"deny"`) {
		t.Errorf("audit log missing outcomes:\n%s", data)
	}
}

func TestManagementAPILegacyBearerStillWorks(t *testing.T) {
	cfg := config.Default()
	cfg.Server.GRPCBearerToken = "legacy-token"
	s := NewServer(WithConfig(cfg), WithDialPlan(dialplan.New()), WithLogger(zerolog.Nop()))
	ts := newAPIServer(t, s)

	anon := gobeliskv1connect.NewManagementClient(ts.Client(), ts.URL)
	if _, err := anon.Status(context.Background(), connect.NewRequest(&gobeliskv1.StatusRequest{})); connect.CodeOf(err) != connect.CodeUnauthenticated {
		t.Fatalf("anonymous Status = %v, want unauthenticated", err)
	}
	legacy := gobeliskv1connect.NewManagementClient(ts.Client(), ts.URL, withToken("legacy-token"))
	if _, err := legacy.Status(context.Background(), connect.NewRequest(&gobeliskv1.StatusRequest{})); err != nil {
		t.Fatalf("legacy bearer Status: %v", err)
	}
}
