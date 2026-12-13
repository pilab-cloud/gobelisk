# Programmable SIP Rules (`expr-lang`)

Gobelisk includes a compiled, goroutine-safe SIP rule engine built on [`expr-lang/expr`](https://github.com/expr-lang/expr) and configured directly under `rules:` in `gobelisk.yaml`. It lets you filter SIP scanners, enforce registration policies, rewrite headers and caller IDs, inspect live extension/trunk state, and make dynamic routing decisions without modifying Go code or restarting the server.

---

## Why This Design Is So Good for a Go SIP Server

Most embedded scripting engines (Lua `LState`, JS VMs, Python) carry heavy runtime baggage in a concurrent network server. Gobelisk's rule engine is designed specifically for high-throughput Go SIP signaling:

| Property | Traditional Embedded VM (e.g. Lua) | Gobelisk `expr-lang` Rules |
| :--- | :--- | :--- |
| **Goroutine safety** | Single VM state is **not** goroutine-safe; requires `sync.Pool` or locks across SIP workers | Compiled `*vm.Program` bytecode is **immutable** and 100% goroutine-safe with zero locks |
| **Packet serialization** | Often builds a fresh `map[string]any` / table of all headers and body per request | Passes a thin `*rules.Context` pointer with **lazy, on-demand** header/URI accessors |
| **Zero-rule overhead** | Hook setup still enters VM boundary if unchecked | `HasOnRequest()` / `HasOnRegister()` / `HasOnRoute()` / `HasOnResponse()` / `HasOnCallEnd()` short-circuit with zero allocations |
| **Type & syntax safety** | Typos and wrong return types surface only at runtime when a rare call hits that branch | Expressions are **type-checked and compiled** at startup and before hot-reload (`expr.AsBool()`, `expr.AsKind(reflect.String)`) |
| **Execution bounds** | User scripts can hang SIP goroutines with infinite loops | Expression-only evaluation has no unbounded loops, keeping signaling latency predictable |
| **Hot reload** | Requires draining or replacing VM pools carefully | Config and compiled rules swap atomically (`atomic.Pointer`) with no call drops |
| **Binary portability** | C-based bindings require CGO | Pure Go, zero CGO, cross-compiles cleanly |

### Under the Hood: Lazy Evaluation Without Eager Allocation

Gobelisk spawns a goroutine per incoming UDP datagram (`ListenUDP`) and per TCP/TLS connection (`handleTCPConn`). On every rule evaluation, Gobelisk wraps the raw message, peer address, and live server state reader in a tiny stack/heap `*rules.Context`:

1. **Nothing is copied upfront:** Headers, `From`/`To`/Request-URI user parts, peer IP string, trunk lookup, and wall-clock time are **never extracted** unless an expression actually calls that method.
2. **Per-request caching:** Expensive derivations (`FromUser()`, `ToUser()`, `TargetUser()`, `SourceIP()`, `Trunk()`, `Hour()`/`Minute()`/`Weekday()`/`TimeHHMM()`) are computed on first call and cached on that `Context` for subsequent rules in the same hook.
3. **Rule-to-rule coherence:** If an early rule modifies a header via `set_headers` / `remove_headers` or overrides `destination` / `caller_id`, downstream rules in the chain immediately observe those updates via `Header(...)`, `HasHeader(...)`, `Dialed()`, and `CallerID()`.

---

## Request Lifecycle & Hook Order

Rules attach to five lifecycle hooks plus reusable named rules (`rules.named`) in `pkg/pbx`:

```mermaid
flowchart TD
    IN["Incoming SIP Request (UDP / TCP / TLS)"] --> H1["1. Hook: on_request (every method)"]
    H1 -->|reply matched| R1["Send SIP Response & Stop"]
    H1 -->|continue / mutate headers| SW{"Method?"}

    SW -->|REGISTER| AUTH["Digest Auth + Source ACL"]
    AUTH --> H2["2. Hook: on_register"]
    H2 -->|reply matched| R2["Send SIP Response & Stop"]
    H2 -->|continue| REG["Store Registration & 200 OK"]

    SW -->|INVITE| IND{"In-dialog or Retransmission?"}
    IND -->|yes| RELAY["Relay In-Dialog / Pending Response"]
    IND -->|no| PRE["Source ACL -> Feature Codes -> Inbound DID Route"]
    PRE --> H3["3. Hook: on_route"]
    H3 -->|reply matched| R3["Send SIP Response & Stop"]
    H3 -->|continue / rewrite| RES["resolveCallee: Dialplan (incl. rule <name>), DND, Forwarding, Ring Groups, Queues, Trunks"]
    RES --> H4["4. Hook: on_response (far-leg responses >= 180)"]
    H4 --> END["5. Hook: on_call_end (when call finishes)"]
```

### Exact Semantics of Each Hook

1. **`on_request`** (`handleRequest` in `pkg/pbx/server.go`):
   - Runs at the very top of request handling for **every** SIP method (`INVITE`, `REGISTER`, `OPTIONS`, `MESSAGE`, `ACK`, `BYE`, `CANCEL`, `INFO`, `REFER`, etc.).
   - Ideal for dropping scanners before Digest `401` challenges, blocking unwanted SIP methods, or adding/stripping edge headers (`X-*`, `Diversion`, `P-Asserted-Identity`).
   - Header mutations (`set_headers`, `set_header_exprs`, `remove_headers`) update the request in place and propagate into `on_route` and forwarded `INVITE` / `MESSAGE` requests.
   - `destination` / `caller_id` actions are **not allowed** in `on_request` (caught at compile time).

2. **`on_register`** (`handleRegister` in `pkg/pbx/server.go`):
   - Runs **after** Digest authentication (`auth`) and `security` source ACLs, and **before** storing the contact in the registration table.
   - Ideal for extension-level registration policies, User-Agent allowlists, or blocking specific extensions from registering from certain networks.
   - `Dialed()` is pre-populated with the resolved extension (`ext`).
   - `destination` / `caller_id` actions are **not allowed** in `on_register` (caught at compile time).

3. **`on_route`** (`handleInvite` in `pkg/pbx/server.go`):
   - Runs for **initial out-of-dialog `INVITE`s** right after Source ACLs, Feature Codes (`*78`, `*79`, `*70`, `*81`, `*82`), and `inbound_routes` DID matching, and **before** `resolveCallee`.
   - `Dialed()` reflects the current destination (including any DID rewrite performed by `inbound_routes`), while `TargetUser()` preserves the original Request-URI user.
   - Supports immediate replies (`302`, `403`, `486`, `603`, etc.), destination overrides (`destination` / `destination_expr`), caller ID rewrites (`caller_id` / `caller_id_expr`), and outbound header mutations.
   - Outbound header mutations set in `on_request` / `on_route` also propagate into **ring-group** and **call-queue** forked `INVITE`s (`sendRingInvite`), as well as **no-answer forwarding hops**.

4. **`named` rules from Dialplan** (`resolveCallee` in `pkg/pbx/forward.go`):
   - Define reusable rules under `rules.named.<name>` and invoke them selectively from the decision language via `route <pattern> -> rule <name>` (or `rule:<name>`).
   - Supports the exact same actions as `on_route` (including `reply`, `destination`, `caller_id`, and headers) and participates in forwarding hop-limit protection (`maxForwardHops = 5`).

5. **`on_response`** (`relayedResponseBody` in `pkg/pbx/hold.go` / `pkg/pbx/pending.go`):
   - Runs before relaying far-leg SIP responses (`>= 180`, including ring-group and queue winning answers).
   - Inspects `StatusCode()`, `StatusDesc()`, `Leg()`, `IsSuccess()`, and response headers; can inject/strip headers on the relayed response (`set_headers`, `remove_headers`) or replace the response altogether with `reply` (e.g., turning a downstream `503` into `480`).

6. **`on_call_end`** (`finishCall` in `pkg/pbx/server.go`):
   - Runs once when a call finishes alongside CDR export.
   - Inspects `Answered()`, `Canceled()`, `Direction()`, `DurationSeconds()`, `BillableSeconds()`, `Queue()`, `Extension()`, `Trunk()`, `Dialed()`, and `FromUser()`, and can emit structured `log` entries or trigger bounded asynchronous HTTP `webhook` notifications.
   - `reply`, `destination`, and `caller_id` actions are **not allowed** in `on_call_end`.

---

## Configuration Reference

All fields live under `rules:` in `gobelisk.yaml`:

```yaml
rules:
  on_request: []
  on_register: []
  on_route: []
  on_response: []
  on_call_end: []
  named: {}
```

### `RuleConfig` Fields

| Field | Type | Hooks | Description |
| :--- | :--- | :--- | :--- |
| `name` | `string` | All | Rule identifier shown in logs and compile error messages. |
| `enabled` | `*bool` | All | Set `false` to skip compiling/running the rule (`nil` defaults to `true`). |
| `when` | `string` | All | `expr-lang` **boolean** expression (`expr.AsBool()`). Empty string means always match. |
| `reply` | `*RuleReply` | All except `on_call_end` | Immediately respond with a SIP status and stop rule evaluation. |
| `destination` | `string` | `on_route`, `named` | Static dialplan target override (e.g. `"100"`, `"queue support"`, `"ringgroup sales"`, `"timecondition office"`). Mutually exclusive with `destination_expr`. |
| `destination_expr` | `string` | `on_route`, `named` | `expr-lang` **string** expression evaluated when the rule matches. Empty result `""` leaves the current destination unchanged. |
| `caller_id` | `string` | `on_route`, `named` | Static user part override for the callee-leg `From` header (preserves display name, host, and dialog `tag=`). Mutually exclusive with `caller_id_expr`. |
| `caller_id_expr` | `string` | `on_route`, `named` | `expr-lang` **string** expression for dynamic caller ID rewriting. Empty result `""` leaves `From` unchanged. |
| `set_headers` | `map[string]string` | All | Static SIP headers added/overridden on the forwarded request/response and visible to later rules. |
| `set_header_exprs` | `map[string]string` | All | Dynamic header expressions (`expr-lang` **string**). Header names cannot duplicate keys in `set_headers` (case-insensitive). |
| `remove_headers` | `[]string` | All | SIP header names (case-insensitive) to strip from the request/response and from prior rule overrides. |
| `log` | `string` | All | `expr-lang` **string** expression emitted as an `INFO` log line when matched. |
| `webhook` | `*RuleWebhook` | All | Bounded asynchronous HTTP callout (`url`, `method`, `headers`, `body_expr`, `timeout_seconds`). |
| `stop` | `*bool` | All | Stop evaluating remaining rules in the same hook on match. If omitted (`nil`): defaults to **`true`** when `reply`, `destination`, or `destination_expr` is set; **`false`** otherwise. |

### `RuleReply` Fields

| Field | Type | Description |
| :--- | :--- | :--- |
| `code` | `int` | Required SIP response code (`100`–`699`). |
| `reason` | `string` | Optional reason phrase. When omitted, standard SIP phrases are filled automatically (`302 Moved Temporarily`, `403 Forbidden`, `486 Busy Here`, `503 Service Unavailable`, `603 Declined`, etc.). |
| `headers` | `map[string]string` | Extra headers written to the SIP response (for example `Contact` on `302`, `Retry-After` on `503`, `Warning`, or `X-*`). |

### Compile-Time Validation Rules

`rules.Compile` (run at server startup, `SetConfig`, and `ReloadConfig`) rejects invalid configurations immediately:
- Invalid `expr-lang` syntax or unknown methods/functions.
- `when` returning a non-boolean type.
- `destination_expr`, `caller_id_expr`, or `set_header_exprs` returning a non-string type.
- Setting both `destination` and `destination_expr`, or both `caller_id` and `caller_id_expr`.
- Using `destination`, `destination_expr`, `caller_id`, or `caller_id_expr` in `on_request` or `on_register`.
- Defining the same header (case-insensitively) in both `set_headers` and `set_header_exprs`.
- Reply `code < 100` or `code > 699`.

> **Tip:** Disabled rules (`enabled: false`) are skipped completely during compilation and consume zero memory or CPU.

---

## Expression Context & Built-in Reference

Every method below is defined on `*rules.Context` and evaluated lazily on demand. Remember that Go methods in `expr-lang` **always take parentheses** (for example `Dialed()`, not `Dialed`).

### SIP Packet & Header Methods

| Method | Return | Cached? | Description |
| :--- | :--- | :--- | :--- |
| `Method()` | `string` | Raw field | SIP method (`"INVITE"`, `"REGISTER"`, `"OPTIONS"`, `"MESSAGE"`, ...). |
| `RequestURI()` | `string` | Raw field | Full Request-URI from the SIP start line. |
| `Header(name)` | `string` | Direct lookup | Case-insensitive header value (reflects earlier `set_headers` / `remove_headers` mutations; falls back to raw packet scan if `Msg` is nil). |
| `GetHeader(name)` | `string` | Direct lookup | Alias for `Header(name)`. |
| `Headers(name)` | `[]string` | Direct lookup | All values of header `name` in arrival order (preserves repeated headers such as `Via` or `Route`). |
| `HeaderAt(name, idx)` | `string` | Direct lookup | 0-based `idx`-th occurrence of header `name` (`""` if out of bounds). |
| `HasHeader(name)` | `bool` | Direct lookup | `true` when `Header(name) != ""`. |
| `From()` | `string` | Direct lookup | Raw `From` header value. |
| `To()` | `string` | Direct lookup | Raw `To` header value. |
| `CallID()` | `string` | Direct lookup | `Call-ID` header value. |
| `Body()` | `string` | Raw field | Raw SIP message body (e.g. SDP). |

### Identity & Routing Methods

| Method | Return | Cached? | Description |
| :--- | :--- | :--- | :--- |
| `FromUser()` | `string` | Yes | User part extracted from the `From` SIP/SIPS URI. |
| `ToUser()` | `string` | Yes | User part extracted from the `To` SIP/SIPS URI. |
| `TargetUser()` | `string` | Yes | User part extracted from the Request-URI (empty if no `@`). |
| `Dialed()` | `string` | Dynamic | Current routing destination (`dialed` in `on_route`, `ext` in `on_register`, or `TargetUser()` fallback). |
| `CallerID()` | `string` | Dynamic | Effective caller ID (overridden `caller_id` if a prior rule set it, otherwise `FromUser()`). |
| `Inbound()` | `bool` | Flag | `true` when the `INVITE` arrived on a provisioned trunk and matched an `inbound_routes` entry. |

### Network & Live PBX State Methods

| Method | Return | Cached? | Description |
| :--- | :--- | :--- | :--- |
| `SourceIP()` | `string` | Yes | Peer source IP string (e.g. `"192.0.2.10"`). |
| `SourcePort()` | `int` | Raw field | Peer source port (e.g. `5060`). |
| `InCIDR(cidr)` | `bool` | No | `true` if peer IP matches `cidr` (`"10.0.0.0/8"` or bare IP `"127.0.0.1"`). |
| `Trunk()` | `string` | Yes | Matched provisioned trunk name by peer `IP:port`, or `""` if not a trunk. |
| `IsTrunk()` | `bool` | Yes | `true` when `Trunk() != ""`. |
| `IsRegistered(ext)` | `bool` | Live query | `true` if `ext` currently has a non-expired registration. |
| `IsBusy(ext)` | `bool` | Live query | `true` if `ext` currently has an established active call. |
| `IsDND(ext)` | `bool` | Live query | `true` if `ext` currently has Do Not Disturb active (config or `*78`). |

### Response & Call-End Methods (`on_response` / `on_call_end`)

| Method | Return | Hook | Description |
| :--- | :--- | :--- | :--- |
| `StatusCode()` | `int` | `on_response` | SIP response status code (e.g. `200`, `486`, `503`). |
| `StatusDesc()` | `string` | `on_response` | SIP response reason phrase. |
| `Leg()` | `string` | `on_response` | Originating transaction leg (`"caller"` or `"callee"`). |
| `IsSuccess()` | `bool` | `on_response` | `true` when `StatusCode()` is `2xx`. |
| `Answered()` | `bool` | `on_call_end` | `true` if the call was answered (`2xx`). |
| `Canceled()` | `bool` | `on_call_end` | `true` if the caller sent `CANCEL` before answer. |
| `Direction()` | `string` | `on_call_end` | `"internal"`, `"inbound"`, or `"outbound"`. |
| `DurationSeconds()` | `float64` | `on_call_end` | Total call duration in seconds. |
| `BillableSeconds()` | `float64` | `on_call_end` | Answered talk duration in seconds (`0` if unanswered). |
| `Queue()` | `string` | `on_call_end` | Queue name if the call waited in an ACD queue. |
| `Extension()` | `string` | `on_call_end` | Resolved callee extension / trunk / target on the finished call. |

### Clock Methods

| Method | Return | Cached? | Description |
| :--- | :--- | :--- | :--- |
| `Hour()` | `int` | Yes | Local hour (`0`–`23`). |
| `Minute()` | `int` | Yes | Local minute (`0`–`59`). |
| `Weekday()` | `string` | Yes | Lowercase 3-letter weekday (`"sun"`, `"mon"`, `"tue"`, `"wed"`, `"thu"`, `"fri"`, `"sat"`). |
| `TimeHHMM()` | `string` | Yes | 24-hour clock string formatted `"HH:MM"` (lexicographically comparable!). |

### Useful `expr-lang` Operators & Built-ins

- **String matching:** `contains`, `startsWith`, `endsWith`, `matches` (regex), `lower(...)`, `upper(...)`, `trim(...)`, `split(...)`
- **Membership & logic:** `in`, `not in`, `&&`, `||`, `!`, `==`, `!=`, `<`, `<=`, `>`, `>=`
- **Conditional values:** `cond ? "a" : "b"`

---

## Practical Examples

### 1. Block SIP Scanners & Restrict `OPTIONS` Probing (`on_request`)

Rejects common VoIP vulnerability scanners before they even reach authentication or call routing:

```yaml
rules:
  on_request:
    - name: block-scanners
      when: >
        Header("User-Agent") contains "friendly-scanner" ||
        Header("User-Agent") contains "sipvicious" ||
        Header("User-Agent") contains "sipcli"
      reply:
        code: 403
        reason: "Forbidden"

    - name: options-lan-only
      when: 'Method() == "OPTIONS" && !InCIDR("10.0.0.0/8") && !InCIDR("127.0.0.0/8")'
      reply:
        code: 403
```

### 2. Enforce Registration Policies (`on_register`)

Restrict which extensions or softphones can register:

```yaml
rules:
  on_register:
    - name: block-legacy-ua
      when: 'Header("User-Agent") contains "OldBrokenPhone/1."'
      reply:
        code: 403
        reason: "Unsupported SIP Client"

    - name: admin-ext-vpn-only
      when: 'Dialed() startsWith "9" && !InCIDR("10.8.0.0/24")'
      reply:
        code: 403
        reason: "VPN Required for Admin Extensions"
```

### 3. VIP Detection, Custom Ringtone & Caller ID Tagging (`on_route`)

Route VIP callers straight to an agent, tag their caller ID, set `Alert-Info`, and strip the internal `X-VIP` header before forwarding:

```yaml
rules:
  on_route:
    - name: vip-fast-track
      when: 'Dialed() == "500" && (Header("X-VIP") == "true" || FromUser() == "+36301234567")'
      caller_id_expr: '"VIP-" + FromUser()'
      set_headers:
        Alert-Info: "<http://pbx.local/vip.wav>"
        X-Priority: "high"
      set_header_exprs:
        X-Original-DID: 'TargetUser()'
      remove_headers:
        - "X-VIP"
      destination: "100"
```

### 4. Business Hours, DND/Busy Overflow & `302` Redirect (`on_route`)

Combine clock conditions with live extension state:

```yaml
rules:
  on_route:
    - name: after-hours-redirect
      when: 'Dialed() == "200" && (Weekday() in ["sat", "sun"] || TimeHHMM() < "09:00" || TimeHHMM() >= "17:00")'
      reply:
        code: 302
        reason: "Moved Temporarily"
        headers:
          Contact: "<sip:afterhours@backup-pbx.example.com>"

    - name: support-dnd-or-busy-to-queue
      when: 'Dialed() == "200" && (IsDND("200") || IsBusy("200") || !IsRegistered("200"))'
      destination: "queue support"
```

### 5. Multi-Rule Chaining (`stop: false`) + Trunk Normalization

Use `stop: false` (or omit `stop` on header-only rules) so rule #1 classifies the call and rule #2 routes based on the newly set header:

```yaml
rules:
  on_route:
    - name: tag-uplink-tenant
      when: 'IsTrunk() && Trunk() == "uplink" && Inbound()'
      remove_headers:
        - "X-Internal-Token"
      set_headers:
        X-Tenant: "acme"
      set_header_exprs:
        X-Arrival-Time: 'TimeHHMM()'
      # stop defaults to false here because no destination/reply is set

    - name: route-acme-sales
      when: 'Header("X-Tenant") == "acme" && Dialed() == "700"'
      destination_expr: 'IsRegistered("201") ? "201" : "ringgroup sales"'
```

### 6. `on_response`, `on_call_end` Webhooks & Dialplan `rule` Targets

```yaml
dialplan: |
  route 800 -> rule vip_check

rules:
  named:
    vip_check:
      when: 'FromUser() == "300"'
      caller_id: "VIP-300"
      set_headers:
        X-Named: "yes"
      destination: "100"

  on_response:
    - name: mask-upstream-503
      when: 'StatusCode() == 503'
      reply:
        code: 480
        reason: "Temporarily Unavailable"

  on_call_end:
    - name: post-cdr-webhook
      when: 'Answered()'
      log: '"completed " + CallID() + " -> " + Extension()'
      webhook:
        url: "https://crm.example.com/webhooks/call-ended"
        method: "POST"
        body_expr: 'CallID() + ":" + FromUser() + "->" + Extension()'
        timeout_seconds: 3
```

### 7. Validate, Dry-Run & Hot-Reload Live

Validate expressions offline or dry-run a synthetic SIP request before pushing to production:

```bash
# Validate all rules in gobelisk.yaml
gobelisk manage rules validate --file ./gobelisk.yaml

# Simulate an INVITE hitting on_route (or --named <rule>)
gobelisk manage rules test --file ./gobelisk.yaml \
  --hook on_route --from 300 --to 500 --header X-VIP=true --registered 100

# Reload live without restarting
gobelisk manage config reload
# Or push a new YAML config file over Connect/gRPC
gobelisk manage config set ./gobelisk.yaml
```

If an expression fails validation, the management call returns the compile error and keeps the previous rules active.

---

## Troubleshooting & Common Gotchas

### 1. Config Fails to Load or Reload With Compile Errors

| Error Pattern | Cause | Fix |
| :--- | :--- | :--- |
| `invalid operation ...` or `cannot call ...` | Missing `()` on context methods (e.g. `Dialed == "100"` instead of `Dialed() == "100"`). | Always add parentheses: `Dialed()`, `FromUser()`, `Method()`. |
| `expected bool, but got string` on `.when` | `when` returned a non-boolean value (e.g. `when: 'FromUser()'`). | Write a boolean condition: `when: 'FromUser() != ""'`. |
| `expected string, but got int` on `.destination_expr` | Wrote `'100'` inside `destination_expr` — `expr-lang` parses `100` as an integer! | Quote string literals inside expressions: `destination_expr: '"100"'` (or use static `destination: "100"`). |
| `destination and caller_id actions are only supported in on_route` | Put `destination` or `caller_id` under `on_request` or `on_register`. | Move routing/caller-ID rules to `on_route`. |
| `header "X-..." appears in both set_headers and set_header_exprs` | Same header defined in both maps (checked case-insensitively). | Keep the header in either `set_headers` or `set_header_exprs`, not both. |

### 2. Rule Matches Locally in My Head, But Never Fires in Traffic

- **An earlier rule stopped the chain:** Remember that setting `destination`, `destination_expr`, or `reply` defaults `stop` to `true`. If you want later rules to keep running after changing `destination`, set `stop: false` explicitly.
- **`Dialed()` changed after `inbound_routes`:** In `on_route`, `inbound_routes` has already rewritten the incoming DID to its `destination`. Check `TargetUser()` for the original Request-URI user, and `Dialed()` for the post-DID destination.
- **`on_route` only runs on initial `INVITE`s:** In-dialog `re-INVITE`s (hold/resume), `INVITE` retransmissions, and self-terminating feature codes (`*78`, `*79`, `*81`, `*82`) bypass `on_route`.
- **`on_register` runs after `auth` and `security` ACLs:** Unauthenticated `REGISTER` packets get `401 Unauthorized` before `on_register` runs. If you want to drop unauthorized `REGISTER` probes before sending a `401`, put the check in `on_request`.
- **Disabled rule flag:** Check `enabled: false` on the rule.
- **Behind a reverse proxy / SBC:** `SourceIP()` and `InCIDR()` inspect the UDP/TCP socket peer address. If an upstream SBC sits in front of Gobelisk, match forwarded headers with `Header("X-Real-IP")` instead.

### 3. Headers Not Appearing on the Outbound `INVITE`

- **Protected signaling headers:** Gobelisk acts as a B2BUA and explicitly controls `Via`, `Max-Forwards`, `Contact`, and `From` (`buildRequest` in `pkg/pbx/server.go`). Use `caller_id` / `caller_id_expr` to change the `From` user part; custom headers (`X-*`, `Alert-Info`, `P-Asserted-Identity`, `Diversion`) pass through via `set_headers` / `set_header_exprs`.
- **Call-waiting `Alert-Info` precedence:** When call waiting triggers on a busy extension, Gobelisk sets `Alert-Info: <urn:alert:service:call-waiting>` on that leg.
- **Repeated headers:** `sip.RawMessage.Headers` stores the single/last value per header name, while `HeaderLines` preserves all repeated headers in arrival order; use `Headers("Via")` or `HeaderAt("Via", 0)` in rules to inspect multi-valued headers.
- **Relayed responses vs rule replies:** `set_headers` in `on_request` / `on_route` modifies forwarded outbound **requests**. Use `on_response` to add/remove headers on relayed SIP responses, or `reply.headers` on an immediate `reply` rule.

### 4. Runtime Expression Errors

If an expression compiles cleanly but hits a runtime error (for example a bad regex or unexpected state), Gobelisk logs a warning at `WARN` level (`"rule evaluation error"`) with `hook` and `method`, skips the failing rule action, and falls through to normal PBX handling so calls are not silently dropped.

### 5. Verifying Rules Locally with Go Tests

Run the rule engine unit tests (including concurrency stress tests) and PBX end-to-end rule tests with the Go race detector:

```bash
go test -v -race ./pkg/rules/... ./pkg/config/...
go test -v -race ./pkg/pbx -run TestRules
```
