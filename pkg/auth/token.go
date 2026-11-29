package auth

import (
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"gopkg.in/yaml.v3"
)

// TokenPrefix prefixes every API token secret so they are recognisable.
const TokenPrefix = "gbk_"

// ErrInvalidToken is returned for unknown, revoked or expired tokens.
var ErrInvalidToken = errors.New("invalid or expired token")

// Token is a stored API token. The secret itself is never stored.
type Token struct {
	ID        string     `json:"id" yaml:"id"`
	Name      string     `json:"name" yaml:"name"`
	Principal string     `json:"principal" yaml:"principal"`
	Kind      Kind       `json:"kind" yaml:"kind"`
	Groups    []string   `json:"groups,omitempty" yaml:"groups,omitempty"`
	Prefix    string     `json:"prefix" yaml:"prefix"`
	Hash      string     `json:"-" yaml:"hash"`
	CreatedAt time.Time  `json:"created_at" yaml:"created_at"`
	ExpiresAt *time.Time `json:"expires_at,omitempty" yaml:"expires_at,omitempty"`
	RevokedAt *time.Time `json:"revoked_at,omitempty" yaml:"revoked_at,omitempty"`
	LastUsed  *time.Time `json:"last_used_at,omitempty" yaml:"last_used_at,omitempty"`
}

// Active reports whether the token may authenticate now.
func (t Token) Active(now time.Time) bool {
	if t.RevokedAt != nil {
		return false
	}
	if t.ExpiresAt != nil && !now.Before(*t.ExpiresAt) {
		return false
	}
	return true
}

type tokenFile struct {
	Tokens []Token `yaml:"tokens"`
}

// TokenStore persists API tokens in a YAML file (mode 0600).
type TokenStore struct {
	mu     sync.Mutex
	path   string
	tokens []Token
	dirty  bool
}

// OpenTokenStore loads (or creates) the token file at path.
func OpenTokenStore(path string) (*TokenStore, error) {
	s := &TokenStore{path: path}
	if path == "" {
		return s, nil // in-memory only
	}
	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return s, nil
		}
		return nil, err
	}
	var f tokenFile
	if err := yaml.Unmarshal(data, &f); err != nil {
		return nil, fmt.Errorf("parse token file: %w", err)
	}
	s.tokens = f.Tokens
	return s, nil
}

// Create mints a token and returns the secret exactly once. ttl 0 means "no
// expiry".
func (s *TokenStore) Create(name, principal string, kind Kind, groups []string, ttl time.Duration) (string, Token, error) {
	if strings.TrimSpace(principal) == "" {
		return "", Token{}, fmt.Errorf("token principal is required")
	}
	id, err := randomID()
	if err != nil {
		return "", Token{}, err
	}
	raw := make([]byte, 32)
	if _, err := rand.Read(raw); err != nil {
		return "", Token{}, err
	}
	secret := TokenPrefix + base64.RawURLEncoding.EncodeToString(raw)

	now := time.Now().UTC()
	t := Token{
		ID:        "tok_" + id,
		Name:      name,
		Principal: principal,
		Kind:      kind,
		Groups:    append([]string(nil), groups...),
		Prefix:    secret[:12],
		Hash:      hashSecret(secret),
		CreatedAt: now,
	}
	if ttl > 0 {
		exp := now.Add(ttl)
		t.ExpiresAt = &exp
	}

	s.mu.Lock()
	s.tokens = append(s.tokens, t)
	s.mu.Unlock()
	if err := s.Save(); err != nil {
		return "", Token{}, err
	}
	return secret, t, nil
}

// List returns token metadata (never secrets).
func (s *TokenStore) List() []Token {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := append([]Token(nil), s.tokens...)
	sort.Slice(out, func(i, j int) bool { return out[i].CreatedAt.Before(out[j].CreatedAt) })
	return out
}

// Revoke marks a token unusable.
func (s *TokenStore) Revoke(id string) error {
	s.mu.Lock()
	found := false
	now := time.Now().UTC()
	for i := range s.tokens {
		if s.tokens[i].ID == id && s.tokens[i].RevokedAt == nil {
			s.tokens[i].RevokedAt = &now
			found = true
		}
	}
	s.mu.Unlock()
	if !found {
		return fmt.Errorf("token %q not found or already revoked", id)
	}
	return s.Save()
}

// Authenticate resolves a bearer secret to a principal and records its use.
func (s *TokenStore) Authenticate(secret string) (*Principal, error) {
	if !strings.HasPrefix(secret, TokenPrefix) {
		return nil, ErrInvalidToken
	}
	hash := hashSecret(secret)
	now := time.Now().UTC()

	s.mu.Lock()
	defer s.mu.Unlock()
	for i := range s.tokens {
		t := &s.tokens[i]
		if subtle.ConstantTimeCompare([]byte(t.Hash), []byte(hash)) != 1 {
			continue
		}
		if !t.Active(now) {
			return nil, ErrInvalidToken
		}
		t.LastUsed = &now
		s.dirty = true
		return &Principal{
			ID:      t.Principal,
			Kind:    t.Kind,
			Groups:  append([]string(nil), t.Groups...),
			TokenID: t.ID,
		}, nil
	}
	return nil, ErrInvalidToken
}

// EnsureBootstrap creates a platform-admin token when the store is empty.
// It returns the secret only when a token was created.
func (s *TokenStore) EnsureBootstrap(principal string) (secret string, created bool, err error) {
	s.mu.Lock()
	for _, t := range s.tokens {
		if t.RevokedAt == nil {
			s.mu.Unlock()
			return "", false, nil
		}
	}
	s.mu.Unlock()

	secret, _, err = s.Create("bootstrap admin", principal, KindService, []string{"platform-admins"}, 0)
	if err != nil {
		return "", false, err
	}
	return secret, true, nil
}

// Save writes the token file atomically with 0600 permissions.
func (s *TokenStore) Save() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.dirty = false
	if s.path == "" {
		return nil
	}
	data, err := yaml.Marshal(tokenFile{Tokens: s.tokens})
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(s.path), 0o750); err != nil {
		return err
	}
	tmp := s.path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, s.path)
}

// Flush persists last-used timestamps if they changed.
func (s *TokenStore) Flush() error {
	s.mu.Lock()
	dirty := s.dirty
	s.mu.Unlock()
	if !dirty {
		return nil
	}
	return s.Save()
}

func hashSecret(secret string) string {
	sum := sha256.Sum256([]byte(secret))
	return hex.EncodeToString(sum[:])
}

func randomID() (string, error) {
	b := make([]byte, 8)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}
