package auth

import (
	"context"
	"fmt"
	"strings"

	"github.com/coreos/go-oidc/v3/oidc"
)

// OIDCConfig configures JWT verification against an OIDC provider.
type OIDCConfig struct {
	Issuer   string `yaml:"issuer"`
	Audience string `yaml:"audience"`
	// GroupsClaim is the claim holding group names (default "groups").
	GroupsClaim string `yaml:"groups_claim"`
	// TenantClaim restricts a principal to one tenant when present
	// (default "tenant").
	TenantClaim string `yaml:"tenant_claim"`
}

// TokenVerifier turns a bearer token into a principal.
type TokenVerifier interface {
	Verify(ctx context.Context, raw string) (*Principal, error)
}

// OIDCVerifier validates JWTs using the provider's discovery document and
// JWKS, refreshed by go-oidc.
type OIDCVerifier struct {
	verifier    *oidc.IDTokenVerifier
	issuer      string
	groupsClaim string
	tenantClaim string
}

// NewOIDC discovers the issuer and prepares a verifier. It fails fast on a
// non-empty but unusable configuration; callers may log and fall back to API
// tokens only.
func NewOIDC(ctx context.Context, cfg OIDCConfig) (*OIDCVerifier, error) {
	if strings.TrimSpace(cfg.Issuer) == "" || strings.TrimSpace(cfg.Audience) == "" {
		return nil, fmt.Errorf("oidc issuer and audience are required")
	}
	provider, err := oidc.NewProvider(ctx, cfg.Issuer)
	if err != nil {
		return nil, fmt.Errorf("oidc discovery: %w", err)
	}
	return &OIDCVerifier{
		verifier:    provider.Verifier(&oidc.Config{ClientID: cfg.Audience}),
		issuer:      cfg.Issuer,
		groupsClaim: defaultString(cfg.GroupsClaim, "groups"),
		tenantClaim: defaultString(cfg.TenantClaim, "tenant"),
	}, nil
}

// Issuer returns the configured issuer, for logs.
func (v *OIDCVerifier) Issuer() string {
	if v == nil {
		return ""
	}
	return v.issuer
}

// Verify checks the JWT and builds a principal from its claims.
func (v *OIDCVerifier) Verify(ctx context.Context, raw string) (*Principal, error) {
	if v == nil || v.verifier == nil {
		return nil, fmt.Errorf("oidc is not configured")
	}
	idToken, err := v.verifier.Verify(ctx, raw)
	if err != nil {
		return nil, err
	}
	var claims map[string]any
	if err := idToken.Claims(&claims); err != nil {
		return nil, err
	}
	return PrincipalFromClaims(idToken.Subject, claims, v.groupsClaim, v.tenantClaim), nil
}

// PrincipalFromClaims maps OIDC claims to a principal. It is exported so the
// mapping can be tested without a live issuer.
func PrincipalFromClaims(subject string, claims map[string]any, groupsClaim, tenantClaim string) *Principal {
	if groupsClaim == "" {
		groupsClaim = "groups"
	}
	if tenantClaim == "" {
		tenantClaim = "tenant"
	}
	pr := &Principal{ID: subject, Kind: KindUser}

	for _, key := range []string{"name", "email", "preferred_username"} {
		if s, ok := claims[key].(string); ok && s != "" {
			pr.Name = s
			break
		}
	}
	pr.Groups = stringSlice(claims[groupsClaim])
	if tenant, ok := claims[tenantClaim].(string); ok {
		pr.Tenant = strings.TrimSpace(tenant)
	}
	if pr.ID == "" && pr.Name != "" {
		pr.ID = pr.Name
	}
	return pr
}

func stringSlice(v any) []string {
	switch value := v.(type) {
	case []string:
		return append([]string(nil), value...)
	case []any:
		out := make([]string, 0, len(value))
		for _, item := range value {
			if s, ok := item.(string); ok && s != "" {
				out = append(out, s)
			}
		}
		return out
	case string:
		// Some IdPs send a space- or comma-separated string.
		return strings.FieldsFunc(value, func(r rune) bool { return r == ',' || r == ' ' })
	}
	return nil
}

func defaultString(v, def string) string {
	if strings.TrimSpace(v) == "" {
		return def
	}
	return v
}
