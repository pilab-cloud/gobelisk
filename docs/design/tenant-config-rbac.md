# Multi-tenant configuration, management API and RBAC

Status: design plan, not implemented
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
  secrets.yaml             # core secrets, mode 0600 (tokens, trunk passwords? see 4.3)
  tls/                     # certificates for SIP/API
  tenants/
    acme/
      tenant.yaml          # identity: id, display name, domains, status, limits
      endpoints.yaml       # extension/endpoint definitions
      trunks.yaml          # SIP/PSTN trunks, credentials
      routes.yaml          # inbound + outbound routes
      dialplan.yaml        # rules, ring groups, time groups/conditions, menus
      queues.yaml          # queue definitions
      features.yaml        # DND, forwarding, call waiting, park, feature codes
      security.yaml        # per-tenant source ACLs
      media.yaml           # relay/recording policy for the tenant
      recordings/          # per-tenant WAV files (runtime)
      revisions/           # last N applied revisions (config snapshots)
    globex/
      ...
```

Core and tenant resources never share a file. A tenant change touches only that
tenant's directory, so saving is a small atomic write instead of rewriting a
global document.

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

- **Principal**: `{id, kind: user|service, name}`.
- **API token**: opaque random (32 bytes), stored as SHA-256 + prefix for
  display; `last_used_at`, `expires_at`, `revoked_at`. Created/rotated/revoked
  over `SecurityService`; the secret is returned exactly once.
- **Bootstrap**: first start creates a platform admin token to a `0600` file or
  from `GOBELISK_BOOTSTRAP_TOKEN`; it must be rotated on first use.
- Optional mTLS for the API listener (already supported) and optional JWT later;
  not required for phase 0.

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

## 8. Migration from the current single config

- `gobelisk migrate --config gobelisk.yaml --out etc/gobelisk` creates
  `tenants/default/` from the existing file: trunks, inbound/outbound routes,
  queues, features, security and the dialplan text converted into structured
  resources. Anything not representable is reported, not silently dropped.
- Runtime registrations are **not** migrated (they are ephemeral).
- Legacy mode: for one release, starting with only `gobelisk.yaml` transparently
  builds the `default` tenant in memory and logs a deprecation warning. The
  migration command writes the new layout.
- After migration the old file is ignored (kept as a `.bak`).

## 9. Package layout

```
pkg/tenant      Tenant, TenantID, resources, validation, references
pkg/store       Store interface, file store, revisions, locking
pkg/auth        Principal, tokens, roles, bindings, policy, connect interceptor
pkg/api         thin service implementations delegating to store/runtime
pkg/pbx         Server -> map[tenantID]*TenantRuntime; per-tenant routing
pkg/config      CoreConfig only (renamed from the current Config)
cmd             migrate command; manage subcommands per service
proto/gobelisk/v1/*.proto   Node, Tenant, Endpoint, Routing, Dialplan,
                            Queue, Agent, Call, Diagnostics, Recording, CDR,
                            Security services
```

The current `config.Config` becomes `CoreConfig`; tenant resources move to
`pkg/tenant`. `pbx.Server` keeps its SIP logic but all mutable state moves into
`TenantRuntime`.

## 10. Phasing

### Phase 0 — Foundation (this is the first mergeable slice)
- `pkg/tenant` model + validation; `pkg/store` file store with revisions and
  atomic writes; core/tenant split with `server.yaml` and `tenants/<id>/`.
- Migration command for the existing `gobelisk.yaml` (tenant `default`).
- Tenant resolution at ingress; per-tenant runtime for registrations, calls,
  trunks, queues, agents, DND and parks.
- RBAC: tokens, roles, bindings, Connect interceptor, audit log; bootstrap admin.
- Existing RPCs tenant-scoped and authorized.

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

## 11. Decisions needed

1. **Storage format**: YAML files per tenant (recommended) vs SQLite vs both.
2. **Token type**: opaque API tokens (recommended) vs JWT vs both.
3. **Tenant resolution precedence**: socket → trunk → domain (recommended) —
   confirm the order, especially for shared trunks.
4. **Dialplan**: structured resources as the source of truth with the text
   format kept as import/export (recommended), or keep text primary.
5. **Secret storage**: `secrets.yaml` file (recommended for now) vs vault.
6. **Migration**: automatic legacy conversion at startup for one release, or
   require the explicit `migrate` command.

## 12. Testing strategy

- Unit: validation rules, reference integrity, revision/optimistic locking,
  RBAC decision table, tenant resolution precedence.
- Integration: two tenants end to end (same extension numbers, same trunk
  names), cross-tenant access denied for every service, token rotation/revoke,
  stale-revision conflict, rollback, migration of a representative legacy config.
- Concurrency: parallel applies to one tenant serialise; readers never see a
  partial config.
- Regression: the existing SIP test suite runs against the default tenant.
