# Changelog

All notable changes to this project will be documented in this file.

The format is based on [Keep a Changelog](https://keepachangelog.com/en/1.0.0/),
and this project adheres to [Semantic Versioning](https://semver.org/spec/v2.0.0.html).

## [Unreleased]

### Added
- Time groups and time conditions in the dialplan: named clock windows
  (weekday sets, overnight wrap) route a dialed name to an in-window or
  otherwise destination (GOBELISK-19).
- `random` ring group strategy, completing simultaneous, round-robin,
  least-recent and random (GOBELISK-44).
- `pkg/media`: RTP relay with SDP rewriting and audio payload negotiation,
  wired behind `media.relay` so both call legs send media through the server
  (GOBELISK-52).
- RTP parsing and payload-type mapping, G.711 µ-law/A-law transcoding, and
  per-direction codec selection derived from the offer/answer (GOBELISK-53).
- `pkg/recording`: streaming mono WAV writers and a relay media tap, so
  relayed calls can be recorded per direction (`recording.enabled`,
  `recording.dir`) (GOBELISK-48).
- Source ACLs for REGISTER and INVITE, globally, per extension and per trunk,
  validated when the config loads (`security` section) (GOBELISK-62).
- CDR persistence wired into the call lifecycle: answered/no-answer status,
  direction, trunk, ring and billable durations, exported to CSV/XML
  (`cdr.exporter`, `cdr.path`) (GOBELISK-49).
- Meeting routing to a SIP bridge peer (`meeting_bridge_peer`): a dialed
  meeting becomes `sip:<meeting>@<peer>` with relayed, codec-matched audio
  (GOBELISK-52 / GOBELISK-53).
- End-to-end dial-in tests: meeting calls through the bridge peer for
  answer, reject, cancel and codec-mismatch paths, asserting RTP, CDR and
  recording (GOBELISK-55).
- Shutdown now waits briefly for in-flight request handlers, and a caller
  CANCEL answers the pending INVITE with 487 and stops the handler instead
  of leaving it waiting (CDR status is `canceled`).
- Call queues (ACD): `queues` config with members, a ring strategy, retry,
  maximum wait and overflow; calls enter with `route <n> -> queue <name>`
  and the queue name is recorded in the CDR (GOBELISK-42).
- Queue agent availability: `agent_login` / `agent_logout` feature codes and
  `wrap_up_seconds`, with per-queue SLA counters served by the
  `ListQueueStats` gRPC method (`gobelisk manage queues stats`)
  (GOBELISK-43/45/46).
- Management API moved from google.golang.org/grpc to ConnectRPC: one
  server port speaks Connect, gRPC (h2c/TLS) and gRPC-Web, with gRPC
  reflection, bearer auth and the same generated protobuf service. The CLI
  uses the Connect client. Recording downloads are served from the same port
  under `/recordings/` (the separate `http_port` is gone).
- `pkg/report` + `gobelisk report`: totals, answer rate and average
  durations, broken down by extension, trunk, queue and direction; `cdr.ReadCSV`
  reads the exported CDR file back (GOBELISK-50).
- Complete SIP stack implementation (RFC 3261)
- Call routing with dialplan support
- IVR menus with DTMF collection
- Extension management via gRPC API
- Room/conference support
- Pir² meeting integration
- CLI tools (server, manage, shell, web)
- Management gRPC API
- Comprehensive documentation

### Changed
- Updated copyright to Progressive Innovation LAB

## [0.1.0] - 2024-01-01

### Added
- Initial release
- Basic SIP functionality
- Core PBX server
