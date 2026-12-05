# Phase 08: WebTransport extensions

**Status: Approved, scheduled later** (owner, 2026-11-04). The original requirement stands (owner, 2026-10-10): "We must support WebTransport". This file schedules implementation. It does not claim working QUIC routing, a published fixture image, or host acceptance.

**Start trigger:** P08-05, P08-07, P08-09, P08-10 and P08-11 (Brine TLS delivery, protocol health checks, shared UDP 443 and transport previews) start when a *released* Caddy version ships actual WebTransport session proxying, from [caddyserver/caddy PR #7669](https://github.com/caddyserver/caddy/pull/7669) or its successor. A merged PR, a moving branch, an HTTP/3 GET test or a custom layer-4 workaround is not that trigger. The relay uses WebSockets now, so no current delivery waits on these tasks. P08-01 stays completed; the open checkboxes below stay open until their own acceptance evidence exists.

**Goal:** extend [direct UDP game-server deployment](08-udp.md) with optional
TLS file delivery and WebTransport protocol probes, then separately qualify
shared UDP 443 and transport previews. The app owns its game protocol.

## Sequencing and scope

The owner's 2026-10-13 decision splits out a UDP-only delivery so game deployment
does not wait for previews, WebTransport probes or certificate tooling. Execute
[the UDP plan](08-udp.md) first. It owns P08-02, P08-03, P08-04, P08-06 and
P08-08, including their checkboxes and physical exit gate. Its generic `[udp]`
declaration supersedes the WebTransport-only foundation shape below. The remaining
research and TLS shape apply to optional extensions, not plain UDP admission.

P08-01 is completed local research. P08-05 and P08-07 qualify an optional
protocol-health mode. P08-11 delivers scoped TLS files when an app requests them.
None is a prerequisite for the UDP-only exit gate.

Coordinate P08-09's shared UDP 443 decision with P07-01 before changing Caddy's
package, global configuration or certificate authority. P08-10 waits for Phase
07's gateway authorization, isolation, lifetime and public-hosting gates. Basic
HTTP drops and direct UDP apps do not wait for transport previews.

D3 covers disposable Pi drills. Any other host requires explicit owner
authorization naming its target and actions. Firewall, DNS and Tailscale changes
remain outside Brine's authority.

## Research findings

Checked **2026-10-10** against upstream documentation, tagged source and GitHub API state. These are design inputs, not Brine integration evidence. Recheck moving PRs at P08-01 and P08-09.

### End-to-end options

| Path | What actually terminates QUIC/TLS | Viability and cost |
| --- | --- | --- |
| Browser to Caddy HTTP/3 to existing HTTP app | Caddy | **Not a WebTransport path.** A successful HTTP/3 GET, WebSocket upgrade, or `transport http { versions 3 }` does not bridge WebTransport sessions. Debian Caddy lacks this feature. |
| Browser to WebTransport-aware Caddy to HTTP/3 app | Caddy on the front; app TLS on the upstream | Attractive target for shared UDP 443, certificate centralization and domain routing. No released support was found through Caddy **v2.11.7**. PR **#7669** implements experimental session bridging but remains **open, unmerged**, dependent on open PR **#7976**. Its manual loopback evidence is not our acceptance. Do not ship its moving branch as production support. |
| Browser to dedicated app UDP port | App | **Selected first delivery.** Rootless Podman publishes an unprivileged UDP port on an operator-approved address. Caddy still serves the ordinary HTTPS page/API. The endpoint URL includes its own port and certificate. Multiple apps get distinct ports, even on one address. No Caddy replacement or QUIC-aware proxy is needed. |
| Browser to UDP 443 SNI proxy to loopback app UDP | App | `caddy-l4` **v0.1.2** documents QUIC SNI/ALPN matching and UDP proxying. A custom Caddy build is required. It routes encrypted packets, not WebTransport sessions, and cannot enforce path, Origin, cookie or drop-view authorization. Its peer-address mapping has important multiplexing and migration limits. P08-09 must prove them before choosing it. |
| Browser to dedicated address UDP 443 | App, directly or behind an address-based UDP forwarder | Avoids SNI parsing and can separate apps by address. Needs operator-provisioned addresses and a privileged listener/forwarder; rootless publishing cannot assume access to port 443. Not the initial mode. Never lower the host's privileged-port threshold automatically. |
| Custom Go session bridge or another QUIC-aware proxy | Proxy front and app upstream | Technically possible with webtransport-go, but becomes a new security-sensitive reverse proxy. Do not build one merely to bypass the upstream gap. Any alternative must independently prove extended CONNECT, sessions, both stream directions and datagrams; generic UDP or HTTP/3 support is insufficient. |

**Hard blocker:** Debian's Caddy **2.6.2-12+deb13u1** and upstream stable **v2.11.7** do not provide the WebTransport session reverse proxy required for transparent Caddy-terminated shared-port hosting. The proposed implementation is experimental and unmerged. Updating Debian Caddy to the latest stable release alone does not solve it. The requirement remains feasible without writing a module through direct app-terminated UDP. Ship that bounded mode first; keep shared UDP 443 and gateway-authorized previews as explicit later gates, not silently unsupported deployments.

### Version and source evidence

1. [Debian trixie Caddy package](https://packages.debian.org/trixie/caddy) lists **2.6.2-12+deb13u1**, including amd64 and arm64. D2/D4's Debian baseline is therefore materially behind the experimental work.
2. [Caddy v2.11.7 release](https://github.com/caddyserver/caddy/releases/tag/v2.11.7), published **2026-10-03**, was the latest release returned by the upstream API. [Tagged HTTP transport source](https://github.com/caddyserver/caddy/blob/v2.11.7/modules/caddyhttp/reverseproxy/httptransport.go) marks upstream HTTP/3 experimental. [Reverse proxy documentation](https://caddyserver.com/docs/caddyfile/directives/reverse_proxy) describes `versions 3`, not WebTransport session bridging.
3. [Caddy PR #7669](https://github.com/caddyserver/caddy/pull/7669) was open and unmerged, last updated **2026-10-05**. Reviewed head **108053242eda829992a4f678ce51398b1bf3b7d8**. It proposes a global `servers { webtransport }` opt-in, HTTP/3 extended CONNECT detection and bridging of bidirectional streams, unidirectional streams and datagrams. Its backend uses TLS and HTTP/3 only. [Prerequisite PR #7976](https://github.com/caddyserver/caddy/pull/7976) was also open and unmerged, updated **2026-10-04**. Neither is a supported released configuration.
4. [Caddy global options](https://caddyserver.com/docs/caddyfile/options) gives default server protocols `h1 h2 h3`. HTTP/3 uses UDP independently of TCP HTTPS. `servers` belongs to the one root global block, not generated app site files. [Caddy v2.6 release](https://github.com/caddyserver/caddy/releases/tag/v2.6.0) made HTTP/3 on by default. Inventory must inspect actual configuration and listeners rather than infer readiness from the package version.
5. [caddy-l4 v0.1.2](https://github.com/mholt/caddy-l4/releases/tag/v0.1.2), published **2026-07-16**, is a non-core module; its README warns of breaking changes. [Its pinned go.mod](https://github.com/mholt/caddy-l4/blob/v0.1.2/go.mod) requires Caddy **v2.11.4**, Go **1.25.1**, quic-go **v0.60.0**. Debian 2.6 is not the build target. [QUIC matcher docs](https://github.com/mholt/caddy-l4/blob/v0.1.2/docs/matchers/quic.md) and [matcher source](https://github.com/mholt/caddy-l4/blob/v0.1.2/modules/l4quic/matcher.go) inspect QUIC/TLS hello metadata, including SNI and ALPN, without forwarding a terminated TLS session. The matcher uses an internal fake QUIC listener to inspect buffered packets. Treat matching cost, fragmented hellos and accepted QUIC versions as test cases, not assurances.
6. [caddy-l4 server source](https://github.com/mholt/caddy-l4/blob/v0.1.2/layer4/server.go) maps UDP associations by downstream **address:port**, with a default **30-second idle timeout**. It is not a connection-ID-aware QUIC router. Multiple connections to different names from one client socket, NAT rebinding and migration need explicit tests. A short-header packet arriving after mapping expiry cannot establish its original SNI route. [Server docs](https://github.com/mholt/caddy-l4/blob/v0.1.2/docs/servers.md) say a layer4 listener cannot also bind an HTTP-owned address. Current docs describe packet-connection wrappers; do not assume those exist in this tagged build. [Tagged listener source](https://github.com/mholt/caddy-l4/blob/v0.1.2/layer4/listener.go) says its listener wrapper does not support UDP. A separate layer4 UDP 443 listener must resolve ownership with the HTTP/3 listener first.
7. [webtransport-go v0.13.0](https://github.com/quic-go/webtransport-go/releases/tag/v0.13.0), published **2026-08-30**, implements **WebTransport-over-HTTP/3 draft-16**, per its [tagged README](https://github.com/quic-go/webtransport-go/blob/v0.13.0/README.md). Its [go.mod](https://github.com/quic-go/webtransport-go/blob/v0.13.0/go.mod) requires Go **1.26.0** and quic-go **v0.62.0**. Brine's Go 1.27 toolchain can build this candidate. [Go API](https://pkg.go.dev/github.com/quic-go/webtransport-go@v0.13.0) exposes `Transport.Dial`, `Server.Upgrade`, stream APIs, `SendDatagram` and `ReceiveDatagram`. It is usable for bounded real probes. Pin this version and test actual browser interoperability; a draft implementation is not proof of every browser revision.
8. [Podman 5.4 Quadlet PublishPort](https://docs.podman.io/en/v5.4.0/markdown/podman-systemd.unit.5.html) accepts explicit IP/host/container publishing and warns that omitted IP binds all IPv4 addresses. [Podman 5.4 run publish](https://docs.podman.io/en/v5.4.0/markdown/podman-run.1.html#publish-p-ip-hostport-containerport-protocol) supplies the `/udp` protocol suffix. TCP and UDP are separate allocations, not interchangeable health facts.
9. [Browser WebTransport constructor](https://developer.mozilla.org/en-US/docs/Web/API/WebTransport/WebTransport) requires a secure endpoint. Certificate-hash mode requires a short-lived X.509v3 certificate valid for less than two weeks, no RSA, and a trusted way to deliver the hash. It is not a substitute for normal production certificate lifecycle. [Tailscale Serve](https://tailscale.com/kb/1242/tailscale-serve) is not an arbitrary UDP WebTransport ingress. Use direct tailnet connectivity and an allowed host UDP listener; HTTPS Serve reachability alone proves nothing about QUIC.

## P08-01 evidence, 2026-10-10

The app owns the protocol. This experiment only establishes that direct QUIC is a viable substrate for the UDP publishing work. It changes no production Go package and touches no enrolled host, Caddy, firewall, DNS or TLS store.

### Immutable pins and upstream recheck

GitHub API release and PR queries were repeated on 2026-10-10. Tags below resolve to these commit objects, not moving branches. The isolated module commits both `go.mod` and checksum-verified `go.sum`; Brine's production module has no new dependency.

| Source | Version/state | Immutable commit |
| --- | --- | --- |
| [webtransport-go](https://github.com/quic-go/webtransport-go/tree/58c37d9b959d910e27145dd39f11df7382f9def4) | v0.13.0, latest release; draft-16; published 2026-08-30 | `58c37d9b959d910e27145dd39f11df7382f9def4` |
| [quic-go experiment pin](https://github.com/quic-go/quic-go/tree/793f74d8e03368c5aded128af6f48d21dbb47f73) | v0.62.0, exactly the webtransport-go v0.13.0 requirement | `793f74d8e03368c5aded128af6f48d21dbb47f73` |
| [quic-go latest](https://github.com/quic-go/quic-go/tree/9d085cc690f7c96451e8ae5659eb0e64671da47a) | v0.63.0, published 2026-09-22; researched, not substituted for the experiment pin | `9d085cc690f7c96451e8ae5659eb0e64671da47a` |
| [Caddy latest](https://github.com/caddyserver/caddy/tree/72dd0fb067f6d7826c7f79907670ba4a713bfe37) | v2.11.7, published 2026-10-03; no released session proxy | `72dd0fb067f6d7826c7f79907670ba4a713bfe37` |
| [Caddy #7669](https://github.com/caddyserver/caddy/pull/7669) | Open, unmerged; updated 2026-10-05T22:13:11Z | `108053242eda829992a4f678ce51398b1bf3b7d8` |
| [Caddy #7976](https://github.com/caddyserver/caddy/pull/7976) | Open, unmerged; updated 2026-10-04T18:32:45Z | `2fcaf6be83ed5750f354e94487b915587542897f` |

Recheck commands (read-only):

```sh
gh api repos/caddyserver/caddy/pulls/7669 --jq '{state,merged,head:.head.sha,updated_at}'
gh api repos/caddyserver/caddy/pulls/7976 --jq '{state,merged,head:.head.sha,updated_at}'
gh api repos/caddyserver/caddy/releases/latest --jq '{tag_name,published_at}'
gh api repos/quic-go/webtransport-go/releases/latest --jq '{tag_name,published_at}'
gh api repos/quic-go/quic-go/releases/latest --jq '{tag_name,published_at}'
# Resolve a tag object to its commit using /git/ref/tags/<tag>, then /git/tags/<object-sha>.
```

### Reproducible real local protocol test (T25)

Run from the repository root. On the shared workstation, put these Go commands through the heavy-job queue. `scripts/check.sh test` also runs this isolated module, its race test and both Linux and Darwin vet checks. `scripts/check.sh lint`, `format`, `structure` and `vulnerability` retain their production gates; lint and vulnerability additionally check the experiment module. All experiment code is test-only, so there is no production reachability exception or dead-code allowlist change.

```sh
cd tools/webtransport-experiment
go test -v -count=1 -timeout 1m ./...
go test -race -count=1 -timeout 1m ./...
go vet ./...
GOOS=darwin GOARCH=arm64 go vet ./...
```

The tests create fresh in-memory ECDSA certs and a private client trust pool. Normal TLS verification stays enabled. Both endpoints bind only a local ephemeral UDP port; no cert/private-key files, fixed port or persistent listener survive. Session/accept/read/write/datagram operations have 15-second budgets, messages are exactly 32 bytes, streams require FIN, and session/transport/server teardown closes the resources. No Caddy participates.

Failing-first evidence: with the server echo body returning `echo not implemented`, session admission succeeded but `TestDirectEcho` failed after its deadline with `stream echo must be exactly 32 bytes: read 0, error deadline exceeded`. After adding echo behavior, both real-socket tests passed, including the race run:

```text
session admitted; ALPN h3; pinned draft-16 implementation (no numeric draft negotiation); current WebTransport and session flow-control settings asserted
bidirectional nonce echo passed
server-to-client unidirectional nonce echo passed
datagram nonce echo passed
HTTP/3 GET 200 succeeded; WebTransport admission refused: server didn't enable WebTransport
PASS
```

The positive pair uses the pinned draft-16 implementation with HTTP/3 ALPN `h3` and modern CONNECT `:protocol=webtransport-h3`. The server asserts the client's `SETTINGS_WT_ENABLED` (`0x2c7cf000`) and session flow-control settings (`0x2b64=1`, `0x2b65=1`, `0x2b61=1024`). The client requires the server's current WebTransport setting. There is no negotiated numeric draft field; this is observed admission/settings and source-pinned draft evidence, not a fabricated wire-version result. See immutable [protocol constants](https://github.com/quic-go/webtransport-go/blob/58c37d9b959d910e27145dd39f11df7382f9def4/protocol.go) and [client requirements](https://github.com/quic-go/webtransport-go/blob/58c37d9b959d910e27145dd39f11df7382f9def4/client_conn.go).

The negative server deliberately enables QUIC datagrams, partial stream reset and HTTP/3 datagrams, serves an HTTP/3 GET 200 and still cannot admit WebTransport because its WebTransport setting is absent. The refusal is a typed `RequirementsNotMetError`, not a timeout, TLS failure or merely a non-200 response.

**Limits:** this proves real local direct QUIC, not a rootless published Podman port or client-vantage remote reachability. Podman is unavailable here; actual rootless UDP publishing remains P08-03/P08-08. No OCI fixture was built/published. The installed **Chromium 152.0.7977.82 (Arch Linux)** is the selected available browser for a later app/probe check. Browser sessions are **unverified**; per the owner's scope correction, browser qualification is not part of this small protocol experiment. Other browser versions must be named when actually selected for an app or optional-probe drill, not inferred as compatible.

### Rust game server research only

The intended app is a Bevy wasm browser game with its own Rust game server. The latest [wtransport 0.7.2](https://github.com/BiagioFesta/wtransport/tree/d022a6ad5f6260cb526e06d8ca42d09516ce6440), published 2026-08-11, is pinned for this research to `d022a6ad5f6260cb526e06d8ca42d09516ce6440`. Its [settings](https://github.com/BiagioFesta/wtransport/blob/d022a6ad5f6260cb526e06d8ca42d09516ce6440/wtransport-proto/src/settings.rs) use legacy `SETTINGS_ENABLE_WEBTRANSPORT=0x2b603742` and `WEBTRANSPORT_MAX_SESSIONS=0xc671706a`; its [session request](https://github.com/BiagioFesta/wtransport/blob/d022a6ad5f6260cb526e06d8ca42d09516ce6440/wtransport-proto/src/session.rs) uses `:protocol=webtransport`, not the current Go client's `webtransport-h3`. These identify a legacy/pre-draft-15 handshake shape, not proof of one precise fully implemented draft. The pinned Go client requires `0x2c7cf000`, so an unchanged wtransport server advertising only those legacy settings would be refused. Go server acceptance of a legacy protocol string alone does not prove Rust-client interoperability or matching QUIC transport requirements. No Rust/browser session was tested, and the upstream README does not establish an exact negotiated browser draft. Browser interoperability remains unverified, not inferred from crate marketing.

P08-05 must qualify a selected Rust crate/version against the probe before claiming Rust protocol-health support. A Rust game server using default HTTP-plus-UDP readiness does **not** need Brine's echo contract. If it opts in, it must implement the bounded nonce contract (or an explicitly supported app-specific protocol) and use a tested compatible handshake. Do not turn an optional Brine probe's draft constraint into a requirement on every app or add production version-skew fallbacks.

## Endpoint, TLS and routing contract

The initial endpoint is a distinct transport origin such as `https://transport.example.invalid:24443/wt`. Documentation uses reserved example names only. The normal app page can remain on Caddy HTTPS. The app must validate the page Origin explicitly because the transport port changes the origin. Session admission, streams, datagrams, game authentication and browser/draft interoperability belong to the app. SNI identifies a certificate/domain, not authorization. Domain admission applies to both page and transport names; path text must never select an arbitrary upstream.

Direct mode preserves D4 and D2. It adds the narrow D6 exception drafted in D10. Public and tailnet listeners are separate policy cases. Never infer an all-interface bind from an app request. Multiple apps may use the same domain with different approved ports, but a future shared-443 mode needs exclusive SNI ownership and cannot distinguish apps by URL path in encrypted packets. Do not advertise `Alt-Svc` for the app's ordinary HTTP origin toward a different server merely to make WebTransport work.

Apps own their QUIC TLS identity in the initial mode. Supply only app-scoped immutable certificate and private-key secrets, not Caddy's storage, ACME account, wildcard private key, DNS token or tailnet credentials. Extend Podman file-secret injection for this purpose; rotate both references in one planned release and verify the key matches the certificate, hostname SAN, chain and expiry. Alternatively, the app may manage short-lived self-signed ECDSA certificates and publish their SHA-256 hashes to its browser through a trusted HTTPS page for `serverCertificateHashes`. That explicitly declared app-owned mode needs no Brine cert/key injection. Certificates must satisfy the browser API requirements (X.509v3, validity less than two weeks, no RSA); app-owned rotation must keep the browser hashes current. Brine must not claim normal public trust or verified certificate renewal in that mode. No silent fallback between TLS modes. The operator supplies/renews certificates through a tested runbook initially. Report expiry well before failure. Agents may install authorized certificate material through typed secret operations, but get no issuance credentials or DNS mutation rights. No private key enters plans, logs, environment output or the repository.

For tailnet-only hosts, QUIC can run over direct Tailscale IP connectivity, even when Tailscale itself relays its underlay. Do not confuse tailnet connectivity with public UDP 443. The operator controls ACL/grants and DNS. Publicly trusted certificates can use operator-side DNS-01 without public port 80 reachability; an operator-provided Tailscale certificate is restricted to its eligible node name, not arbitrary preview domains. A private CA requires client trust configuration. App-managed certificate-hash mode is an explicit application choice, never an implicit fallback for failed normal certificate verification. Its browser support and trusted hash delivery are the app owner's responsibility.

If shared-port passthrough wins later, each app still needs its own cert. Sharing one preview wildcard private key across containers is not acceptable. Caddy's automated certificate store must not be mounted into apps. Prefer eventual released session proxying for Phase 07 because it leaves public TLS and viewer authorization at the gateway. A raw SNI proxy bypasses that gateway, so private drops/previews remain refused until P08-10 proves a separate handshake authorization design.

## Current code and required changes

The baseline at **4d4ec06** is TCP/HTTP-specific. `internal/spec/spec.go` has one `ContainerPort` and HTTP `Health`; strict unknown-field validation rejects UDP declarations. `internal/policy/policy.go` normalizes one `AppPorts` range into `Desired`. `internal/quadlet/render.go` emits one loopback `PublishPort` without a protocol suffix. `internal/caddy/render.go` emits `reverse_proxy 127.0.0.1:port`; `internal/caddy/semantic.go` validates that restricted HTTP shape. `internal/caddy/generation.go` validates and publishes complete generations with ownership and unknown-reload safeguards. `internal/apply/health.go` uses `net/http`, normal TLS verification and local routed dialing. It cannot exercise WebTransport.

`internal/enroll/engine.go` journals fixed steps; `internal/enroll/host_linux.go` and package steps install the runner/runtime, restricted SSH, import and reload-only policy. They do not change firewalls. Preserve that limit. Also update `internal/target`, `internal/inventory`, `internal/plan`, `internal/store`, host composition, diagnostics and status consumers together. A scalar port, TCP listener scan or stored HTTP health result cannot prove UDP ownership or WebTransport health.

### Planned data shape for optional WebTransport

Keep the generic UDP and ordinary HTTP contracts. Add optional typed WebTransport metadata to the UDP endpoint, not generic Podman flags or arbitrary network bindings. Initial mode is `direct_udp`; reserve no silently accepted unsupported modes. The endpoint contains container UDP port, approved transport domain and explicit TLS ownership (`file_secrets` with certificate/key version references, or `app_managed_hashes` with app-owned hash delivery and rotation). Session path and bounded echo details are required only for the optional protocol-health mode. The default readiness contract remains ordinary app HTTP health plus verified ownership of the expected UDP mapping/listener. Return protocol readiness and external reachability as unverified unless a separate probe actually establishes them. Host bind address, public/tailnet exposure and allocated UDP port come from root-owned operator policy, not app-supplied addresses. Return the resulting full endpoint URL after commit.

Normalize TCP/UDP allocations as `(protocol, bind address, host port, resource incarnation)` records. Canonical desired input, plan hash, observed generation, releases, retained rollback artifacts and stale checks bind all fields plus TLS mode, certificate version references when delivered by Brine, selected health mode and ingress capability/build identity. Existing HTTP apps change neither their ingress nor semantics. Update source and consumers together; do not add old-client/new-server compatibility branches.

WebTransport policy defaults to denied. It explicitly allows the protocol, app/domain scope, UDP range, exact bind addresses, exposure class, certificate references and UDP allocations. Session/stream/datagram limits belong to the app; Brine enforces bounded limits on its own optional probe, not the game traffic. Direct mode uses ports at least 1024. Shared UDP 443 belongs only to an operator-enrolled ingress, never to arbitrary app publishes. Deny host networking, sockets, additional capabilities, app-selected public addresses and broad certificate access.

## Tasks

Each task requires failing-first tests for behavior, `go test -p 1 -timeout 30m ./...`, `go vet ./...`, `go build ./cmd/brine`, empty `gofmt -l ./cmd ./internal`, and `git diff --check`. Add race tests for concurrency. Evidence must distinguish fake tests, local real protocol tests, browser tests and authorized host results.

The direct-UDP tasks and their acceptance evidence live in [the UDP plan](08-udp.md).
P08-03 now covers protocol-independent publishing. Its previous optional TLS
file-delivery requirements move to P08-11 below.

- [x] **P08-01** Lock the protocol experiment and source evidence. Depends on Phase 02 contracts. Build a local echo server/client with webtransport-go v0.13.0 and its pinned quic-go v0.62.0; test direct QUIC without Caddy. Check #7669/#7976 state again and record immutable source pins, observed settings/source draft and limitations. Name the available selected browser, but browser/Rust sessions may stay unverified in this small app-owned-protocol experiment. Architect exploration is local, not a host deployment. **Acceptance:** session establishment, one bidirectional echo, server-to-client unidirectional echo and datagram echo succeed under deadlines; an HTTP/3-only endpoint fails WebTransport admission. **Evidence:** T25; reproducible commands and redacted results. No claimed Caddy proxy support from a GET test.

- [ ] **P08-05** Add optional WebTransport protocol health. Depends on P08-01/P08-03/P08-04 and P03-05; delivered TLS files additionally require P08-11. Only apps that explicitly select this health mode must implement the documented bounded echo contract or a declared app-specific protocol. Add a bounded Go probe with `webtransport.Transport.Dial`, normal trust/hostname verification for file-secret TLS, exact SNI/Origin, forced expected destination and cleanup of sessions/connections. App-managed hash trust requires an explicitly authenticated hash source and matching certificate verification before that mode can use the probe; do not add insecure TLS. Verify a nonce over a bidi stream, a server-to-client uni stream and a datagram. **Acceptance:** wrong SNI/Origin, cert, draft/settings, disabled datagrams, missing stream echo or blocked UDP fails opted-in health with bounded typed diagnostics. Datagrams allow a fixed small number of read-only nonce attempts within startup budget. Default HTTP-plus-UDP health does not invoke this probe or claim protocol verification. No redirect, ambient proxy or arbitrary-address dial. Rust game servers need not implement this contract unless they opt in; research or prove selected crate/draft interoperability before claiming it. **Evidence:** T25/T29; real local protocol tests plus fake budget/error tests.

- [ ] **P08-07** Package the optional protocol-health fixture. Depends on P08-01/P08-03/P08-05; delivered TLS files additionally require P08-11. This supports probe qualification, not the default UDP deployment gate. Reuse the small Go echo experiment as the basis for an HTTP `/healthz` and optional WebTransport `/wt` fixture with exact Origin allowlist, bounded sessions/streams/messages, release marker and graceful shutdown. Compile statically for linux/amd64 and linux/arm64 with pinned Go/dependencies, non-root and minimal pinned base. Certs arrive at runtime and never enter image layers. **Acceptance:** when this fixture is needed, publish one OCI index and record its real immutable index/platform digests, source, provenance/SBOM and size (32 MiB compressed per platform, or justified exception). No floating tag or invented digest. This task blocks qualification of the optional probe, not ordinary app deployments or the default P08-08 drill. **Evidence:** T31, registry resolution and architecture tests.

- [ ] **P08-09** Resolve and implement shared UDP 443 ingress. Depends on P08-01/P08-04/P08-08 and coordinated P07-01. First rerun the upstream support check. Prefer a released WebTransport session proxy if available and proven. Otherwise compare an explicitly experimental pinned #7669/#7976 build against caddy-l4 v0.1.2 passthrough in local experiments; do not merge production enablement based solely on upstream author's tests. **Acceptance for choosing a path:** two names/apps on one address/UDP 443, both stream directions and datagrams, connection multiplexing from one client UDP socket, NAT rebinding, idle expiry, QUIC versions, fragmented hellos, missing SNI/ECH refusal, reload/session drain and rollback tests pass or limitations become explicit admission refusals. No dynamic upstream from client SNI. SNI fallback never grants access to an unowned app.
  - Session proxying keeps upstream UDP loopback-only and requires verified app TLS. Configure root-owned `servers` WebTransport/protocol settings and fixed typed upstream HTTP/3 transport. Operator enrollment lists every global/package/cert change and downtime. A latest stable build without the actual session feature must refuse.
  - Passthrough cannot own UDP 443 alongside the same Caddy HTTP/3 listener. Prove a supported pinned packet wrapper or get operator confirmation to disable ordinary Caddy HTTP/3 with `servers { protocols h1 h2 }` and dedicate UDP 443 to the layer4 ingress. TCP 443 stays HTTPS. Do not silently remove unrelated sites' HTTP/3. Keeping normal HTTP/3 on shared UDP 443 needs a tested default route and distinct loopback ingress, not a second conflicting listener.
  - Draft a new numbered amendment superseding D2/D4 for the selected path. Pin Caddy source/module versions, build checksums for both architectures, service executable and upgrade/rollback contract. Preserve one generation transaction, complete validation and authoritative live read-back for every affected HTTP/layer4 config. If a separate service is chosen, its fixed unit/config and narrow reload-only rule need an explicit amendment; never grant generic systemd verbs. No runner-controlled global options or second permissive import. Update import provenance, semantic validators and inventory, including module/build hashes and UDP route ownership. **Evidence:** T32 plus T05/T11/T18/T23. If no candidate meets these criteria, record the shared-port blocker plainly, retain working direct mode, and schedule the failed cases in this task. Do not write a Brine QUIC proxy/module by default.

- [ ] **P08-10** Add WebTransport drops and previews without bypassing viewer authorization. Depends on P08-09 and P07-01/P07-02/P07-05/P07-06/P07-08a/P07-08/P07-10/P07-12. Only admit a topology that validates the view grant at the WebTransport handshake, rejects missing/hostile Origin, strips management credentials and binds sessions to immutable incarnation. Browser cookie behavior for WebTransport must be measured; do not assume fetch/WebSocket credential behavior. If cookies do not suffice, use a short-lived one-use session ticket issued by the trusted gateway, replay-bound to the origin/incarnation, with capability redaction and no management authority. Raw SNI passthrough alone is not adequate. **Acceptance:** private transport denies an unauthenticated browser, revocation/delete/expiry closes streams within the gateway drain deadline, sessions/datagrams never renew TTL, stale tickets/names cannot reach replacements, and full apps cannot overlap the reserved namespace. Prove egress restrictions under the actual UDP network mode. Public transport waits for P07-12. Wildcard DNS does not imply safe wildcard-key distribution. If handshake authorization or isolated ingress is unproved, refuse WebTransport drops/previews explicitly. **Evidence:** T33 and Phase 07 negative browser, isolation, TTL and capacity cases. Fresh host authorization required.

- [ ] **P08-11** Deliver optional app-scoped TLS files and their lifecycle.
  Depends on the UDP plan's P08-02 through P08-04 and P08-06. Add explicit
  `file_secrets` ownership with immutable certificate/key references. Bind TLS
  mode and both versions into plans, releases and rollback evidence. Verify the
  key/certificate match, SAN, trust and expiry. Keep private keys out of plans,
  argv, logs, environment output and images. Give apps no Caddy storage, shared
  wildcard keys, ACME material, DNS tokens or Tailscale credentials. Existing
  app-managed certificate/hash delivery remains an app responsibility.
  **Acceptance:** authorized files reach only their app; rotation is one planned
  release; stale references and wrong/expired certificates refuse; failed update
  restores the previous pair; removal withdraws owned secret access. Physical
  rotation, rollback and a tested operator renewal runbook are required before
  claiming delivered-TLS readiness. No issuance or network changes are implicit.
  **Evidence:** T27-T30 and T23, plus authorized physical certificate cases.

## Test matrix additions

These IDs extend [TEST_MATRIX.md](../TEST_MATRIX.md); they are requirements, not passing evidence.

| ID | Scenario | Required evidence | Tasks |
| --- | --- | --- | --- |
| T25 | Actual WebTransport session and echo, HTTP/3-only false positive | P08-01 real local Go client/server; bidi, uni, datagrams and HTTP/3-only refusal. Named browser evidence is separate optional-probe/application qualification | P08-01/P08-05/P08-07 |
| T26 | UDP policy admission and stale plans; optional TLS extensions | No-effects refusals; hashes bind protocol, bind, exposure and incarnation. Optional TLS also binds domain/cert identity | P08-02/P08-11 |
| T27 | Rootless UDP publish and optional scoped TLS | Exact owned mapping and no added privilege. Optional file delivery additionally proves mounts and cross-app/Caddy denial | P08-03/P08-11 |
| T28 | UDP ownership, collision and drift | TCP/UDP distinction; dual-stack/wildcard overlaps; unknown owners refuse; allocation race and cert/module drift | P08-02/P08-04 |
| T29 | Local health versus external reachability | Default HTTP health plus exact UDP ownership, separate protocol/reachability facts; optional probe negatives for blocked UDP and wrong TLS/Origin/settings; no firewall mutation | P08-04/P08-05/P08-08 |
| T30 | Transport effects interrupted, failed rollback and owned removal | Every new boundary, SIGKILL and unknown outcome; reconcile read-back, no replay/leak, old session health, no data rewind | P08-03/P08-06/P08-08 |
| T31 | Optional immutable protocol-health fixture on both architectures | Published index and selected manifest digests, build provenance, runtime cert injection, real amd64 and arm64 evidence | P08-07 |
| T32 | Shared UDP 443 multiplexing and ingress authority | Two apps, migration, same-socket multiplexing, idle expiry, SNI/ECH handling; actual module build, whole config validation/live read-back and unrelated-site preservation | P08-09 |
| T33 | Private preview WebTransport authorization and disposal | Real browsers; absent/forged/replayed grants, revocation, wrong Origin, stale incarnation, TTL nonrenewal, isolation and public safety gates | P08-10 |

## Exit gates

The [UDP-only exit gate](08-udp.md#checks-and-exit-gate) stands independently.
P08-11 qualifies Brine-delivered TLS files. P08-05/P08-07 and actual browser
streams/datagrams qualify optional protocol health. Do not label HTTP health and
UDP ownership as verified WebTransport, or require a game to implement the probe.

Shared-port support requires P08-09 separately. WebTransport drops/previews require P08-10 separately. Report their status distinctly in release notes and diagnostics. Every supported TLS mode needs a certificate renewal procedure, owned cleanup, policy refusal tests and interruption recovery. No option expands agent access to firewall, DNS, Tailscale, raw Caddy or an unrestricted shell.
