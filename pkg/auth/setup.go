package auth

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// SetupOptions wires the management authentication from core configuration.
type SetupOptions struct {
	TokensFile   string
	BindingsFile string
	// AdminTokenFile receives the generated bootstrap secret (0600). If empty
	// the secret is returned in SetupResult for the caller to print once.
	AdminTokenFile string
	AuditFile      string
	// BootstrapPrincipal is the identity of the generated admin token.
	BootstrapPrincipal string
	// OIDC is optional; when nil only API tokens authenticate.
	OIDC TokenVerifier
}

// SetupResult is the outcome of Setup.
type SetupResult struct {
	Authorizer *Authorizer
	// Created is true when a bootstrap admin token was minted.
	Created bool
	// AdminTokenSecret is set only when Created and AdminTokenFile was empty.
	AdminTokenSecret string
	// AdminTokenFile is the file the secret was written to, when applicable.
	AdminTokenFile string
}

// Setup opens the token store, bindings and audit log, ensures a bootstrap
// platform-admin token exists, and builds the authorizer.
func Setup(ctx context.Context, opts SetupOptions) (*SetupResult, error) {
	_ = ctx
	principal := strings.TrimSpace(opts.BootstrapPrincipal)
	if principal == "" {
		principal = "bootstrap-admin"
	}

	tokens, err := OpenTokenStore(opts.TokensFile)
	if err != nil {
		return nil, err
	}
	bindings, err := LoadBindings(opts.BindingsFile)
	if err != nil {
		return nil, fmt.Errorf("load bindings: %w", err)
	}

	secret, created, err := tokens.EnsureBootstrap(principal)
	if err != nil {
		return nil, err
	}

	if created || len(bindings) == 0 {
		if !hasAdminBinding(bindings, principal) {
			bindings = append(bindings, Binding{
				Principal: principal,
				Role:      "platform-admin",
				Tenant:    "*",
			})
			if opts.BindingsFile != "" {
				if err := SaveBindings(opts.BindingsFile, bindings); err != nil {
					return nil, fmt.Errorf("save bindings: %w", err)
				}
			}
		}
	}

	policy, err := NewPolicy(bindings)
	if err != nil {
		return nil, err
	}
	audit, err := OpenAudit(opts.AuditFile)
	if err != nil {
		return nil, fmt.Errorf("open audit log: %w", err)
	}
	authorizer, err := NewAuthorizer(AuthorizerOptions{
		Tokens: tokens,
		OIDC:   opts.OIDC,
		Policy: policy,
		Audit:  audit,
	})
	if err != nil {
		audit.Close()
		return nil, err
	}

	result := &SetupResult{Authorizer: authorizer, Created: created}
	if created {
		if opts.AdminTokenFile != "" {
			if err := os.MkdirAll(filepath.Dir(opts.AdminTokenFile), 0o750); err != nil {
				return nil, err
			}
			content := secret + "\n"
			if err := os.WriteFile(opts.AdminTokenFile, []byte(content), 0o600); err != nil {
				return nil, err
			}
			result.AdminTokenFile = opts.AdminTokenFile
		} else {
			result.AdminTokenSecret = secret
		}
	}
	return result, nil
}

func hasAdminBinding(bindings []Binding, principal string) bool {
	for _, b := range bindings {
		if b.Principal == principal && b.Role == "platform-admin" && b.Tenant == "*" {
			return true
		}
	}
	return false
}
