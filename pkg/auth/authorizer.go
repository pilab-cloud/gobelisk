package auth

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"connectrpc.com/connect"

	"github.com/devopshaven/gobelisk/gen/go/gobelisk/v1/gobeliskv1connect"
)

// Authorizer authenticates Connect calls, authorizes them against the policy
// and audits every outcome.
type Authorizer struct {
	tokens *TokenStore
	oidc   TokenVerifier
	policy *Policy
	audit  *AuditLog
	perms  map[string]Permission
}

// AuthorizerOptions wires an Authorizer. Tokens and Policy are required;
// OIDC and Audit are optional.
type AuthorizerOptions struct {
	Tokens *TokenStore
	OIDC   TokenVerifier
	Policy *Policy
	Audit  *AuditLog
	// Permissions overrides the built-in procedure map (tests, extensions).
	Permissions map[string]Permission
}

// NewAuthorizer builds an authorizer.
func NewAuthorizer(opts AuthorizerOptions) (*Authorizer, error) {
	if opts.Tokens == nil {
		return nil, fmt.Errorf("token store is required")
	}
	if opts.Policy == nil {
		return nil, fmt.Errorf("policy is required")
	}
	perms := opts.Permissions
	if perms == nil {
		perms = DefaultProcedurePermissions()
	}
	return &Authorizer{
		tokens: opts.Tokens,
		oidc:   opts.OIDC,
		policy: opts.Policy,
		audit:  opts.Audit,
		perms:  perms,
	}, nil
}

// DefaultProcedurePermissions maps every management RPC to a permission.
// Unknown procedures are denied.
func DefaultProcedurePermissions() map[string]Permission {
	return map[string]Permission{
		gobeliskv1connect.ManagementStatusProcedure:       PermNodeRead,
		gobeliskv1connect.ManagementGetConfigProcedure:    PermNodeRead,
		gobeliskv1connect.ManagementSetConfigProcedure:    PermNodeWrite,
		gobeliskv1connect.ManagementReloadConfigProcedure: PermNodeWrite,

		gobeliskv1connect.ManagementListUsersProcedure:  PermUserRead,
		gobeliskv1connect.ManagementAddUserProcedure:    PermUserWrite,
		gobeliskv1connect.ManagementRemoveUserProcedure: PermUserWrite,

		gobeliskv1connect.ManagementGetDialPlanProcedure: PermDialplanRead,
		gobeliskv1connect.ManagementSetDialPlanProcedure: PermDialplanWrite,

		gobeliskv1connect.ManagementListCallsProcedure:     PermCallRead,
		gobeliskv1connect.ManagementOriginateCallProcedure: PermCallControl,

		gobeliskv1connect.ManagementGeneratePromptProcedure:  PermVoiceUse,
		gobeliskv1connect.ManagementTranscribeAudioProcedure: PermVoiceUse,

		gobeliskv1connect.ManagementListExtensionsProcedure:  PermEndpointRead,
		gobeliskv1connect.ManagementGetExtensionProcedure:    PermEndpointRead,
		gobeliskv1connect.ManagementCreateExtensionProcedure: PermEndpointWrite,
		gobeliskv1connect.ManagementUpdateExtensionProcedure: PermEndpointWrite,
		gobeliskv1connect.ManagementRemoveExtensionProcedure: PermEndpointWrite,

		gobeliskv1connect.ManagementListQueueStatsProcedure: PermQueueRead,

		gobeliskv1connect.ManagementListTrunksProcedure:  PermTrunkRead,
		gobeliskv1connect.ManagementCreateTrunkProcedure: PermTrunkWrite,
		gobeliskv1connect.ManagementUpdateTrunkProcedure: PermTrunkWrite,
		gobeliskv1connect.ManagementRemoveTrunkProcedure: PermTrunkWrite,

		gobeliskv1connect.ManagementListRoomsProcedure:  PermRoomRead,
		gobeliskv1connect.ManagementCreateRoomProcedure: PermRoomWrite,
		gobeliskv1connect.ManagementRemoveRoomProcedure: PermRoomWrite,

		gobeliskv1connect.ManagementListMeetingsProcedure:  PermMeetingRead,
		gobeliskv1connect.ManagementCreateMeetingProcedure: PermMeetingWrite,
		gobeliskv1connect.ManagementRemoveMeetingProcedure: PermMeetingWrite,
	}
}

const (
	reflectionV1      = "/grpc.reflection.v1.ServerReflection/ServerReflectionInfo"
	reflectionV1Alpha = "/grpc.reflection.v1alpha.ServerReflection/ServerReflectionInfo"
)

// Authenticate resolves a bearer secret: API tokens first, then OIDC JWT.
func (a *Authorizer) Authenticate(ctx context.Context, raw string) (*Principal, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil, ErrInvalidToken
	}
	if strings.HasPrefix(raw, TokenPrefix) {
		return a.tokens.Authenticate(raw)
	}
	if a.oidc != nil {
		return a.oidc.Verify(ctx, raw)
	}
	return nil, ErrInvalidToken
}

// Allowed reports whether the principal may run procedure for tenant.
func (a *Authorizer) Allowed(pr *Principal, procedure, tenant string) error {
	if pr == nil {
		return connect.NewError(connect.CodeUnauthenticated, ErrInvalidToken)
	}
	if procedure == reflectionV1 || procedure == reflectionV1Alpha {
		return nil // authenticated callers may read the schema
	}
	perm, ok := a.perms[procedure]
	if !ok {
		return connect.NewError(connect.CodePermissionDenied,
			fmt.Errorf("no permission mapping for %s", procedure))
	}
	if !a.policy.Allow(pr, tenant, perm) {
		return connect.NewError(connect.CodePermissionDenied,
			fmt.Errorf("permission %s denied", perm))
	}
	return nil
}

// UnaryInterceptor enforces authentication and authorization on unary calls.
func (a *Authorizer) UnaryInterceptor() connect.UnaryInterceptorFunc {
	return func(next connect.UnaryFunc) connect.UnaryFunc {
		return func(ctx context.Context, req connect.AnyRequest) (connect.AnyResponse, error) {
			pr, err := a.Authenticate(ctx, bearer(req.Header().Get("Authorization")))
			if err != nil {
				a.record(nil, req, "deny", "unauthenticated", err, "")
				return nil, connect.NewError(connect.CodeUnauthenticated, err)
			}
			tenant := tenantOf(req.Any())
			if err := a.Allowed(pr, req.Spec().Procedure, tenant); err != nil {
				a.record(pr, req, "deny", connect.CodeOf(err).String(), err, tenant)
				return nil, err
			}
			resp, err := next(ctx, req)
			outcome, code := "allow", ""
			if err != nil {
				outcome, code = "error", connect.CodeOf(err).String()
			}
			a.record(pr, req, outcome, code, err, tenant)
			return resp, err
		}
	}
}

// StreamingInterceptor is the streaming counterpart of UnaryInterceptor.
func (a *Authorizer) StreamingInterceptor() connect.Interceptor {
	return streamingInterceptorFunc(func(next connect.StreamingHandlerFunc) connect.StreamingHandlerFunc {
		return func(ctx context.Context, conn connect.StreamingHandlerConn) error {
			pr, err := a.Authenticate(ctx, bearer(conn.RequestHeader().Get("Authorization")))
			if err != nil {
				a.recordStream(nil, conn.Spec().Procedure, "deny", "unauthenticated", err, conn.RequestHeader())
				return connect.NewError(connect.CodeUnauthenticated, err)
			}
			if err := a.Allowed(pr, conn.Spec().Procedure, ""); err != nil {
				a.recordStream(pr, conn.Spec().Procedure, "deny", connect.CodeOf(err).String(), err, conn.RequestHeader())
				return err
			}
			err = next(ctx, conn)
			outcome, code := "allow", ""
			if err != nil {
				outcome, code = "error", connect.CodeOf(err).String()
			}
			a.recordStream(pr, conn.Spec().Procedure, outcome, code, err, conn.RequestHeader())
			return err
		}
	})
}

// Interceptors returns the unary and streaming interceptors for a handler.
func (a *Authorizer) Interceptors() []connect.Interceptor {
	return []connect.Interceptor{a.UnaryInterceptor(), a.StreamingInterceptor()}
}

// streamingInterceptorFunc adapts a handler wrapper to connect.Interceptor
// (connect only ships a unary adapter).
type streamingInterceptorFunc func(connect.StreamingHandlerFunc) connect.StreamingHandlerFunc

func (f streamingInterceptorFunc) WrapUnary(next connect.UnaryFunc) connect.UnaryFunc { return next }

func (f streamingInterceptorFunc) WrapStreamingClient(next connect.StreamingClientFunc) connect.StreamingClientFunc {
	return next
}

func (f streamingInterceptorFunc) WrapStreamingHandler(next connect.StreamingHandlerFunc) connect.StreamingHandlerFunc {
	return f(next)
}

// AuthorizeHTTP authenticates a recording download and checks recordings:read.
// It satisfies the management authorizer interface used by the SIP server.
func (a *Authorizer) AuthorizeHTTP(r *http.Request) error {
	_, err := a.AuthorizeHTTPPermission(r, PermRecordingRead, "")
	return err
}

// AuthorizeHTTPPermission authenticates an HTTP request and checks perm.
// tenant may be empty when the resource is not tenant-scoped yet.
func (a *Authorizer) AuthorizeHTTPPermission(r *http.Request, perm Permission, tenant string) (*Principal, error) {
	pr, err := a.Authenticate(r.Context(), bearer(r.Header.Get("Authorization")))
	if err != nil {
		a.audit.Record(AuditEntry{
			Principal: "", Tenant: tenant, Procedure: r.URL.Path,
			Outcome: "deny", Code: "unauthenticated", RemoteAddr: r.RemoteAddr,
		})
		return nil, err
	}
	if !a.policy.Allow(pr, tenant, perm) {
		err := fmt.Errorf("permission %s denied", perm)
		a.audit.Record(AuditEntry{
			Principal: pr.ID, Tenant: tenant, Procedure: r.URL.Path,
			Outcome: "deny", Code: "permission_denied", RemoteAddr: r.RemoteAddr,
		})
		return pr, err
	}
	a.audit.Record(AuditEntry{
		Principal: pr.ID, Tenant: tenant, Procedure: r.URL.Path,
		Outcome: "allow", RemoteAddr: r.RemoteAddr,
	})
	return pr, nil
}

// Policy exposes the policy for read-only inspection.
func (a *Authorizer) Policy() *Policy { return a.policy }

// Tokens exposes the token store for the security service.
func (a *Authorizer) Tokens() *TokenStore { return a.tokens }

// Audit exposes the audit log.
func (a *Authorizer) Audit() *AuditLog { return a.audit }

// Close flushes tokens and closes the audit log.
func (a *Authorizer) Close() error {
	var errs []error
	if a.tokens != nil {
		errs = append(errs, a.tokens.Flush())
	}
	if a.audit != nil {
		errs = append(errs, a.audit.Close())
	}
	return errors.Join(errs...)
}

func (a *Authorizer) record(pr *Principal, req connect.AnyRequest, outcome, code string, err error, tenant string) {
	if a.audit == nil {
		return
	}
	e := AuditEntry{
		Tenant:     tenant,
		Procedure:  req.Spec().Procedure,
		Outcome:    outcome,
		Code:       code,
		RemoteAddr: req.Peer().Addr,
	}
	if pr != nil {
		e.Principal = pr.ID
	}
	if err != nil && outcome != "allow" {
		e.Detail = err.Error()
	}
	a.audit.Record(e)
}

func (a *Authorizer) recordStream(pr *Principal, procedure, outcome, code string, err error, header http.Header) {
	if a.audit == nil {
		return
	}
	e := AuditEntry{
		Procedure:  procedure,
		Outcome:    outcome,
		Code:       code,
		RemoteAddr: header.Get("X-Forwarded-For"),
	}
	if pr != nil {
		e.Principal = pr.ID
	}
	if err != nil && outcome != "allow" {
		e.Detail = err.Error()
	}
	a.audit.Record(e)
}

func bearer(header string) string {
	const prefix = "bearer "
	if len(header) > len(prefix) && strings.EqualFold(header[:len(prefix)], prefix) {
		return strings.TrimSpace(header[len(prefix):])
	}
	return ""
}

// tenantOf extracts a tenant id from a request message that exposes GetTenant.
func tenantOf(msg any) string {
	if m, ok := msg.(interface{ GetTenant() string }); ok {
		return m.GetTenant()
	}
	return ""
}
