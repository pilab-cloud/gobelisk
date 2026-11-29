# Multi-tenant configuration, management API and RBAC

Status: design accepted; Phase 0 in progress (`pkg/tenant`, `pkg/store` landed)
Branch: `feat/tenant-config-rbac`
Related: the ConnectRPC management service (`proto/gobelisk/v1/gobelisk.proto`)

## 1. Summary

Gobelisk today has one flat configuration file, one opaque dialplan string and a
global runtime. That blocks everything the operator UI/RPC needs: saving a
change safely, managing several customers on one server, and controlling who may
do what.

This plan splits the configuration into:

- **core configuration** — one per server/node (listen addresses, TLS, logging,
  storage, media defaults, management API, bootstrap admin);
- **tenant resources** — one set per tenant (endpoints, trunks, routes,
  dialplans, queues, feature settings, ACLs, media/recording policy).

Every tenant resource is addressable, validated, revisioned, persisted and
manageable over ConnectRPC. Management is guarded by RBAC, and the runtime is
tenant-scoped end to end.

Non-goals for this plan: HA/clustering, billing, a web UI, per-tenant CDR
retention automation (planned later).

## 2. Current state (why this breaks)

| Area | Today | Consequence |
|---|---|---|
| Config | one `gobelisk.yaml` | no per-tenant save, no partial update, no rollback |
| `SetConfig` | replaces the in-memory struct | file and memory disagree; next reload discards the change |
| `ReloadConfig` | re-reads the file | silently drops RPC edits |
| Dialplan | one text blob (`route`, `ringgroup`, `timegroup`, `timecondition`, `menu`) | not addressable, not validatable per resource, no CRUD |
| Extensions | only registrations (`regs` map) | no endpoint model; `CreateExtension` writes a fake registration |
| Routing | inbound/outbound routes are config arrays | no RPC CRUD, no reference validation |
| Tenancy | none | one global `regs`, `calls`, `trunks`, `queues`, `agents`, `dnd`, `parks`, CDR, recordings |
| AuthN/Z | one global bearer token | no users, roles, scopes, audit |
| Runtime state | in maps on `Server` | no per-tenant partition, no safe hot-swap |

## 3. Target configuration model

```
etc/gobelisk/
  server.yaml              # core: listen, TLS, logging, storage, media defaults
  secrets.yaml             # core secrets, mode 0600
  tls/                     # certificates for SIP/API
  tenants/
    acme/
      current              # pointer to the active revision (atomic rename)
      revisions/
        000000000042/      # immutable snapshot, one file per resource group
          manifest.yaml    # revision, updated_at, updated_by
          tenant.yaml      # identity: id, display name, domains, status, limits
          endpoints.yaml   # extension/endpoint definitions
          trunks.yaml
          inbound_routes.yaml
          outbound_routes.yaml
          dialplan.yaml    # rules, ring groups, time groups/conditions, menus
          queues.yaml
          features.yaml
          security.yaml
          media.yaml
          recording.yaml
      recordings/          # per-tenant WAV files (runtime)
    globex/
      ...
```

Each save writes a complete snapshot into a staging directory, fsyncs it,
renames it to `revisions/<next>`, then atomically replaces `current`. A reader
therefore never sees a partial write, and rollback is just "apply an older
snapshot as a new revision" (revisions stay monotonic). Old revisions are
pruned by a retention count.

Note: the earlier draft put the resource files directly under the tenant
directory; the revision pointer was added during implementation to make saves
and rollbacks atomic without a database. The per-resource file split is
unchanged.

### 3.1 Core configuration (`server.yaml`)

Node-scoped only: bind addresses/ports (UDP/TCP/TLS), TLS material paths,
logging, storage paths, management API port/TLS, global media defaults
(relay bind/public IP), default tenant id, migration/legacy flags, bootstrap
admin (hash/token path). No phones, trunks or routes.

### 3.2 Tenant resource shapes (illustrative)

`tenant.yaml`
```yaml
id: acme                 # stable, lowercase, used in API and paths
name: ACME Ltd.
domains: [acme.example.com, sip.acme.example.com]
status: active           # active | suspended
limits: {max_endpoints: 500, max_concurrent_calls: 100}
revision: 42             # written by the store, read-only to clients
```

`endpoints.yaml`
```yaml
endpoints:
  - number: "100"        # unique within the tenant
    display_name: Alice
    auth: {username: "100", password_ref: "acme/100"}   # secret reference
    voicemail: {enabled: true, pin_ref: "acme/100-vm"}
    forward: {no_answer: "200", no_answer_seconds: 20}
    dnd: false
    call_waiting: null   # null = tenant default
```

`routes.yaml`
```yaml
inbound:
  - name: main
    did: "3612345*"
    trunk: uplink        # must exist in this tenant
    destination: "queue support"
    cid_strip: 2
    cid_prefix: "+36"
outbound:
  - name: national
    pattern: "06*"
    trunk: uplink
    prefix_strip: 0
    cost: 10
    caller_id: "+3612345678"
```

`dialplan.yaml`
```yaml
rules:
  - pattern: "7*"
    action: "queue support"
ring_groups:
  - name: sales
    members: ["200", "201"]
    strategy: round-robin
time_groups:
  - name: office
    windows: [{days: [mon, tue, wed, thu, fri], start: "09:00", end: "17:00"}]
time_conditions:
  - name: business-hours
    group: office
    destination: "sales"
    otherwise: "500"
menus:
  - name: main
    prompt: "Welcome"
    options: {"1": "sales", "2": "support"}
```

`queues.yaml`
```yaml
queues:
  - name: support
    members: ["300", "301"]
    strategy: least-recent
    ring_timeout_seconds: 15
    max_wait_seconds: 120
    retry_seconds: 10
    overflow: "500"
    wrap_up_seconds: 15
```

Every reference (`members`, `destination`, `trunk`, `overflow`, `group`) is
validated to exist in the same tenant.

## 4. Storage, apply lifecycle and revisions

### 4.1 Store interface

```go
type Store interface {
    LoadTenant(ctx context.Context, id string) (*TenantConfig, error)
    ListTenants(ctx context.Context) ([]TenantMeta, error)
    SaveTenant(ctx context.Context, cfg *TenantConfig, opts SaveOptions) (Revision, error)
    LoadCore(ctx context.Context) (*CoreConfig, error)
    SaveCore(ctx context.Context, cfg *CoreConfig, opts SaveOptions) (Revision, error)
    Revisions(ctx context.Context, tenant string, limit int) ([]RevisionMeta, error)
    Rollback(ctx context.Context, tenant string, rev Revision) error
}
```

Implementations: `file` (recommended first) and later `sqlite`; both behind the
interface. The file store writes with temp file + `fsync` + `rename`, then
`fsync`s the directory. Writes are serialised per tenant with a mutex and an
advisory lock file so two gobelisk processes cannot interleave.

### 4.2 Lifecycle

```
draft ──validate──▶ ApplyTenant(if_revision, persist) ──▶ write temp files
                                                         ──▶ fsync/rename
                                                         ──▶ build snapshot
                                                         ──▶ atomic swap
                                                         ──▶ revision++
                                                         ──▶ audit event
```

- **Validate** returns typed issues (error/warning) with JSON paths:
  duplicate endpoint, dangling reference, invalid CIDR/pattern, forwarding loop,
  cross-tenant reference, unknown trunk/queue, TLS file missing.
- **Optimistic concurrency**: every tenant has a `revision`; writes carry
  `if_revision`. A mismatch returns `FailedPrecondition` with the current
  revision, so a UI can re-read instead of clobbering.
- **Atomic runtime swap**: each tenant has an immutable `*TenantSnapshot`;
  readers use `atomic.Pointer` and never take a lock to route a call.
- **Rollback**: `revisions/<rev>/` keeps the last N (configurable) applied
  snapshots; rollback applies one through the same path.
- **Persistence**: the file is the source of truth. Runtime-only overrides
  (e.g. DND toggled by feature code) stay in the runtime and are not written
  unless an explicit `persist: true` call asks for it.

### 4.3 Secrets

`password_ref` / `pin_ref` point into `secrets.yaml` (or a future vault).
Secrets are never returned by the API; write-only fields accept a new value and
report `has_password: true`. Core secrets live under node config; tenant secrets
are namespaced by tenant and access-checked.

## 5. Multi-tenant runtime isolation

- One `TenantRuntime` per tenant:
  `{snapshot, registrations, calls, queues, agents, parks, stats, dnd}`.
- `Server` holds `map[TenantID]*TenantRuntime` with copy-on-read snapshots.
- Dialing, routing, queues, rings, parking and CDR are all tenant-local.
- The same extension number may exist in two tenants; the SIP domain
  disambiguates.
- **Tenant resolution at ingress**, in order:
  1. explicit listen socket → tenant mapping (per-tenant SIP ports/VIPs),
  2. trunk match (trunk belongs to exactly one tenant),
  3. SIP domain: Request-URI host then To/From host against `tenant.domains`,
  4. `core.default_tenant` if configured.
  Unknown or ambiguous (domain claimed by two tenants) → `404 Not Found` /
  `403 Forbidden`, logged with the reason. No silent fallback.
- Cross-tenant references are rejected at validation time and impossible at
  runtime because lookups are scoped.
- Recordings/CDR paths include the tenant id; every query filters by tenant.
- Per-tenant limits (endpoints, concurrent calls, recording bytes) enforced at
  the gateways; exceeding them returns a SIP cause and an API error.

## 6. Management API (ConnectRPC)

One generated Connect service per domain keeps RBAC and ownership clear. All
tenant-scoped requests carry an explicit `tenant` field (not only a header) so
logs, audit and tools are unambiguous; the interceptor verifies it against the
principal's scope.

```proto
service NodeService {
  rpc GetStatus(GetStatusRequest) returns (GetStatusResponse);       // version, uptime, counts
  rpc GetCoreConfig(GetCoreConfigRequest) returns (GetCoreConfigResponse);
  rpc ApplyCoreConfig(ApplyCoreConfigRequest) returns (ApplyResult);
  rpc ReloadCoreConfig(ReloadCoreConfigRequest) returns (ApplyResult);
  rpc GetMetrics(GetMetricsRequest) returns (GetMetricsResponse);
}

service TenantService {
  rpc ListTenants(ListTenantsRequest) returns (ListTenantsResponse);
  rpc GetTenant(GetTenantRequest) returns (GetTenantResponse);
  rpc CreateTenant(CreateTenantRequest) returns (GetTenantResponse);
  rpc UpdateTenant(UpdateTenantRequest) returns (GetTenantResponse);
  rpc DeleteTenant(DeleteTenantRequest) returns (ApplyResult);
  rpc GetTenantConfig(GetTenantConfigRequest) returns (GetTenantConfigResponse);
  rpc ValidateTenantConfig(ValidateTenantConfigRequest) returns (ValidateTenantConfigResponse);
  rpc ApplyTenantConfig(ApplyTenantConfigRequest) returns (ApplyResult);  // if_revision, persist
  rpc ListRevisions(ListRevisionsRequest) returns (ListRevisionsResponse);
  rpc RollbackTenantConfig(RollbackTenantConfigRequest) returns (ApplyResult);
}

service EndpointService {
  rpc ListEndpoints(ListEndpointsRequest) returns (ListEndpointsResponse);
  rpc GetEndpoint(GetEndpointRequest) returns (GetEndpointResponse);
  rpc CreateEndpoint(CreateEndpointRequest) returns (GetEndpointResponse);
  rpc UpdateEndpoint(UpdateEndpointRequest) returns (GetEndpointResponse);
  rpc DeleteEndpoint(DeleteEndpointRequest) returns (ApplyResult);
  rpc SetDND(SetDNDRequest) returns (ApplyResult);
  rpc SetForwarding(SetForwardingRequest) returns (ApplyResult);
  rpc SetCallWaiting(SetCallWaitingRequest) returns (ApplyResult);
}

service TrunkService { /* CRUD + RegisterNow, ProbeNow, ListTrunkStatus */ }
service RoutingService { /* inbound/outbound route CRUD, ListRouteChoices */ }
service DialplanService { /* rules, ring groups, time groups/conditions, menus */ }
service QueueService { /* queue CRUD + live stats + waiting callers */ }
service AgentService { /* list agents, set availability, wrap-up */ }

service CallService {
  rpc ListCalls(ListCallsRequest) returns (ListCallsResponse);
  rpc GetCall(GetCallRequest) returns (GetCallResponse);
  rpc GetCallTrace(GetCallTraceRequest) returns (GetCallTraceResponse);
  rpc HangupCall(HangupCallRequest) returns (ApplyResult);
  rpc TransferCall(TransferCallRequest) returns (ApplyResult);
  rpc HoldCall(HoldCallRequest) returns (ApplyResult);
  rpc SendDTMF(SendDTMFRequest) returns (ApplyResult);
}

service DiagnosticsService {
  rpc TraceRoute(TraceRouteRequest) returns (TraceRouteResponse);   // dry run
  rpc WatchEvents(WatchEventsRequest) returns (stream Event);
  rpc ListDialAttempts(ListDialAttemptsRequest) returns (ListDialAttemptsResponse);
}

service RecordingService { /* list/get/delete/start/stop, download stays HTTP */ }
service CDRService { /* query + aggregates, tenant-scoped */ }
service SecurityService { /* ACLs, tokens, roles, bindings, audit */ }
```

`ApplyResult` carries `{revision, applied_at, warnings[], changed[]}` so a UI
can show exactly what changed. `TraceRoute` and `WatchEvents` follow the
contract sketched in the previous analysis.

Versioning: `gobelisk.v1` additive; deprecations announced for at least one
minor release.

## 7. RBAC

### 7.1 Principals and tokens

- **Principal**: `{id, kind: user|service, name, groups[]}`.
- **JWT / OIDC (primary)**: the node is configured with an issuer/discovery URL,
  audience and a JWKS cache. Bearer JWTs are validated (signature, issuer,
  audience, expiry) and the principal is built from configurable claims
  (`sub`, `email`, `name`, `groups`). Role bindings can target a user id or an
  IdP group, e.g. `group:acme-ops → operator @ acme`.
- **API tokens (fallback)**: opaque random (32 bytes), stored as SHA-256 plus a
  display prefix; `last_used_at`, `expires_at`, `revoked_at`. Created/rotated/
  revoked over `SecurityService`; the secret is returned exactly once. API
  tokens carry an explicit principal and are intended for automation, CI and
  bootstrap.
- **Bootstrap**: first start writes a platform-admin API token to a `0600` file
  (or takes `GOBELISK_BOOTSTRAP_TOKEN`); it must be rotated once OIDC is wired.
- mTLS for the API listener remains supported and can be combined with either
  token type.

### 7.2 Model

```
Role:       name, permissions[]            # e.g. endpoints:read, calls:control
Binding:    principal, role, tenant | "*"  # scope
Permission: "<resource>:<action>"          # resource = service domain
```

Built-in roles:

| Role | Scope | Permissions |
|---|---|---|
| `platform-admin` | `*` | everything, including tenants and node config |
| `tenant-admin` | tenant | full config + runtime for one tenant |
| `operator` | tenant | read config, control calls/agents/queues/trunks, no config writes |
| `viewer` | tenant | read-only runtime and config |
| `auditor` | tenant | read audit log + read-only config/CDR |

Deny by default. A missing binding is `PermissionDenied`, never "allow".

### 7.3 Enforcement

A Connect interceptor runs before every unary call:

1. extract and verify the bearer token → principal;
2. map procedure → `resource:action` (generated table, one entry per RPC);
3. resolve the request's tenant (explicit field; node-scoped calls use `*`);
4. check a binding for `(principal, tenant, action)` or `(principal, "*", action)`;
5. reject suspended tenants;
6. record an audit entry `{at, principal, tenant, procedure, outcome, request_digest}`.

Store-layer enforcement is mandatory as well: every tenant-scoped query takes a
tenant id from the validated request and filters on it, so a handler bug cannot
cross tenants. Streaming RPCs check the stream's tenant once at open and tag
every event.

Audit log: append-only JSONL per tenant + node, readable via `SecurityService`
with `auditor`/`tenant-admin`; retained per policy.

## 8. Migration (dropped by decision)

The project is pre-release, so there is **no migration path and no legacy
loader**: the new core/tenant layout replaces `gobelisk.yaml` outright. Example
configurations in the repository are rewritten, and the CLI refuses to start
with the old flat file (a clear error points at the new layout).

Runtime registrations were never durable, so nothing else is lost.

## 9. Package layout

```
pkg/tenant      Tenant, resources, validation, references   [landed]
pkg/store       Store interface + YAML revision file store   [landed]
pkg/auth        Principal, OIDC/API tokens, roles, bindings, Connect interceptor
pkg/api         thin service implementations delegating to store/runtime
pkg/pbx         Server -> map[tenantID]*TenantRuntime; per-tenant routing
pkg/config      CoreConfig only (renamed from the current Config)
cmd             manage subcommands per service
proto/gobelisk/v1/*.proto   Node, Tenant, Endpoint, Routing, Dialplan,
                            Queue, Agent, Call, Diagnostics, Recording, CDR,
                            Security services
```

The current `config.Config` becomes `CoreConfig`; tenant resources move to
`pkg/tenant`. `pbx.Server` keeps its SIP logic but all mutable state moves into
`TenantRuntime`.

### What has landed in Phase 0 so far

`pkg/tenant`:
- `Config` aggregates tenant metadata with endpoints, trunks, inbound/outbound
  routes, structured dialplan (rules, ring groups, time groups/conditions,
  menus), queues, feature/security/media/recording policy.
- `Endpoint` separates durable extension provisioning from runtime
  registration; credentials are references (`password_ref`), never plaintext.
- `Validate` returns typed issues with paths and severities; dangling trunk/time
  group references are errors, unknown queue/ring-group members are warnings.

`pkg/store`:
- `Store` interface plus `FileStore` writing immutable revision snapshots and a
  `current` pointer (atomic rename), with pruning, rollback-as-new-revision and
  optimistic concurrency (`IfRevision`).
- Validation runs before writing; invalid configurations never become current.
- Concurrency: in-process writes serialise under a mutex; a reader never sees a
  partial snapshot.

Tests cover the full round trip, conflicts, rollback, retention, deletion,
validation failures and concurrent saves.

`pkg/auth`:
- Principals (user/service, groups, optional tenant restriction).
- Built-in roles `platform-admin`, `tenant-admin`, `operator`, `viewer`,
  `auditor`; bindings by principal id, IdP group, API token or `*`, scoped to a
  tenant or `*`. Deny by default, wildcard-aware permission matching.
- API tokens: `gbk_` secrets, SHA-256 at rest, prefix for display, expiry,
  revocation, last-used tracking, 0600 YAML file, bootstrap admin.
- OIDC/JWT: discovery + JWKS via go-oidc, configurable groups/tenant claims,
  claim-to-principal mapping tested without a live issuer.
- Audit log (JSONL, 0600) for allow/deny/error outcomes.
- Connect unary and streaming interceptors mapping every RPC to a permission;
  unmapped procedures are denied. Recording downloads use the same authorizer.
- The SIP server installs the authorizer and keeps the old single bearer token
  as a fallback when no RBAC is configured.

Tests cover the permission matrix, tenant scoping, group/token bindings,
tokens/expiry/revocation/persistence, bootstrap, claim mapping, audit, and a
live Connect handler with anonymous, viewer and admin clients.

Not yet tenant-scoped at the request level: no current RPC carries a tenant
field, so bindings apply with tenant `*` until the runtime split adds it.

## 10. Phasing

### Phase 0 — Foundation (this is the first mergeable slice)
- [x] `pkg/tenant` model + validation; `pkg/store` file store with revisions
      and atomic writes.
- [ ] Core/tenant split at runtime: `server.yaml` + per-tenant snapshots loaded
      into `map[tenantID]*TenantRuntime`.
- [ ] Tenant resolution at ingress; per-tenant runtime for registrations, calls,
      trunks, queues, agents, DND and parks.
- [x] RBAC: OIDC/JWT + API tokens, roles, bindings, Connect interceptors,
      audit log and bootstrap admin.
- [ ] Existing RPCs tenant-scoped (tenant fields arrive with the runtime split).
- No migration command (decision 6).

Acceptance: two tenants with the same extension number and the same trunk name
work in isolation; a viewer token cannot call `ApplyTenantConfig`; a write with a
stale revision fails; audit shows every call; restart preserves tenant config.

### Phase 1 — Structured config CRUD
Endpoint/trunk/route/dialplan/queue/agent/security services with validate →
apply → persist → revision/rollback, plus `gobelisk manage` commands.
Acceptance: the whole configuration can be created and changed over Connect
without editing YAML, and rolled back to a previous revision.

### Phase 2 — Runtime and observability (tenant-scoped)
Full `ListCalls`/`GetCall`, `TraceRoute`, per-call trace, `WatchEvents`,
registrations with contacts/expiry, agent and queue live views, trunk actions.
Acceptance: an operator can answer "why did this call go there" and "who is on
a call right now" from the API alone.

### Phase 3 — History, limits, operations
CDR query, recording metadata/delete, per-tenant quotas, metrics, RBAC
custom roles, audit retention, multi-node readiness.

## 11. Decisions (confirmed)

| # | Decision | Chosen |
|---|---|---|
| 1 | Storage format | **YAML** revision snapshots per tenant (implemented in `pkg/store`) |
| 2 | Authentication | **JWT/OIDC primary**, opaque API tokens as fallback |
| 3 | Tenant resolution | socket → trunk → SIP domain → default (unchanged) |
| 4 | Dialplan | structured resources are the source of truth; text is import/export |
| 5 | Secrets | `secrets.yaml`, mode 0600, referenced by `*_ref` fields |
| 6 | Migration | none: pre-release, no legacy loader, old flat config rejected |

## 12. Testing strategy

- Unit: validation rules, reference integrity, revision/optimistic locking,
  RBAC decision table, tenant resolution precedence.
- Integration: two tenants end to end (same extension numbers, same trunk
  names), cross-tenant access denied for every service, token rotation/revoke,
  stale-revision conflict, rollback, OIDC/API-token authentication.
- Concurrency: parallel applies to one tenant serialise; readers never see a
  partial config.
- Regression: the existing SIP test suite runs against the default tenant.
