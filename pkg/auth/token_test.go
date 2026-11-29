package auth

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestTokenCreateAuthenticateRevoke(t *testing.T) {
	store, err := OpenTokenStore(filepath.Join(t.TempDir(), "tokens.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	secret, tok, err := store.Create("ci", "ci-bot", KindService, []string{"ops"}, 0)
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if secret == "" || tok.ID == "" || tok.Prefix == "" {
		t.Fatalf("bad token: %+v", tok)
	}

	pr, err := store.Authenticate(secret)
	if err != nil {
		t.Fatalf("Authenticate: %v", err)
	}
	if pr.ID != "ci-bot" || pr.Kind != KindService || pr.TokenID != tok.ID {
		t.Errorf("principal = %+v", pr)
	}
	if !pr.InGroup("ops") {
		t.Error("groups not carried")
	}

	if _, err := store.Authenticate("gbk_wrong"); err == nil {
		t.Error("wrong secret authenticated")
	}
	if _, err := store.Authenticate("not-a-token"); err == nil {
		t.Error("foreign secret authenticated")
	}

	if err := store.Revoke(tok.ID); err != nil {
		t.Fatalf("Revoke: %v", err)
	}
	if _, err := store.Authenticate(secret); err == nil {
		t.Error("revoked token authenticated")
	}
	if err := store.Revoke(tok.ID); err == nil {
		t.Error("double revoke succeeded")
	}
}

func TestTokenExpiry(t *testing.T) {
	store, _ := OpenTokenStore("")
	secret, _, err := store.Create("short", "svc", KindService, nil, time.Millisecond)
	if err != nil {
		t.Fatal(err)
	}
	time.Sleep(5 * time.Millisecond)
	if _, err := store.Authenticate(secret); err == nil {
		t.Error("expired token authenticated")
	}
}

func TestTokenPersistence(t *testing.T) {
	path := filepath.Join(t.TempDir(), "tokens.yaml")
	store, _ := OpenTokenStore(path)
	secret, tok, err := store.Create("api", "svc", KindService, nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Save(); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Errorf("token file mode = %o, want 600", info.Mode().Perm())
	}

	reopened, err := OpenTokenStore(path)
	if err != nil {
		t.Fatal(err)
	}
	pr, err := reopened.Authenticate(secret)
	if err != nil || pr.ID != "svc" {
		t.Fatalf("reopened Authenticate = %+v, %v", pr, err)
	}
	list := reopened.List()
	if len(list) != 1 || list[0].ID != tok.ID || list[0].Hash == "" {
		t.Errorf("list = %+v", list)
	}
}

func TestEnsureBootstrapOnlyOnce(t *testing.T) {
	store, _ := OpenTokenStore(filepath.Join(t.TempDir(), "tokens.yaml"))
	secret, created, err := store.EnsureBootstrap("bootstrap-admin")
	if err != nil || !created || secret == "" {
		t.Fatalf("EnsureBootstrap = %q, %v, %v", secret, created, err)
	}
	pr, err := store.Authenticate(secret)
	if err != nil || pr.ID != "bootstrap-admin" {
		t.Fatalf("bootstrap Authenticate = %+v, %v", pr, err)
	}
	if _, created, _ := store.EnsureBootstrap("bootstrap-admin"); created {
		t.Error("second bootstrap created another token")
	}
}

func TestTokenStoreWithoutFile(t *testing.T) {
	store, err := OpenTokenStore("")
	if err != nil {
		t.Fatal(err)
	}
	secret, _, err := store.Create("mem", "svc", KindService, nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.Authenticate(secret); err != nil {
		t.Errorf("in-memory Authenticate: %v", err)
	}
	if err := store.Save(); err != nil {
		t.Errorf("in-memory Save: %v", err)
	}
}

func TestCreateRequiresPrincipal(t *testing.T) {
	store, _ := OpenTokenStore("")
	if _, _, err := store.Create("x", "", KindService, nil, 0); err == nil {
		t.Error("empty principal accepted")
	}
}
