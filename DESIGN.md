# localapp Design

A local DNS + reverse-proxy daemon that gives every app a stable URL of the
form `https://<app>.<domain>`.

> This document holds the design and its rationale. Development guide:
> [CLAUDE.md](CLAUDE.md) · remaining work: [TODO.md](TODO.md) · user docs:
> [README.md](README.md).

## Problem

Developing several apps locally means tracking which app is on which port.
Ports change between runs (dev servers move when a port is taken), and
`localhost:PORT` identifies nothing.

```
https://app1.localapp        → app1 frontend
https://app1.localapp/api/*  → app1 backend (same origin)
https://app2.localapp        → app2
https://localapp             → dashboard
```

A CLI and an agent skill let AI coding agents register dev servers at startup,
so registration never gets forgotten.

## Principles

1. **Minimal core** — name resolution, forwarding, registry. Dashboard and
   `scan` are add-ons; the core works without them.
2. **Everything scriptable** — all CLI output available as `--json`; exit
   codes are meaningful; decoration is limited to default output.
3. **The CLI is a thin client** — the primary interface is HTTP+JSON over a
   Unix socket. `curl --unix-socket` can do everything.
4. **Platform-independent core** — OS specifics (resolver, CA trust, service
   registration, privileged ports) live in `internal/platform` only. v1 is
   macOS; Linux next, with no core changes.
5. **Minimal dependencies** — stdlib + `miekg/dns`. No CLI framework. Single
   static binary.

## Architecture

One Go binary `localapp` acts as both daemon and CLI.

```
browser ──(1) resolve app1.localapp ──▶ OS resolver config (platform layer)
                                         └─▶ 127.0.0.1:15353 (DNS) — always answers 127.0.0.1 / ::1
        ──(2) https://app1.localapp ──▶ 127.0.0.1:443 (proxy)
                                         ├─ issues cert on demand from SNI
                                         └─ forwards per registry → localhost:5173
CLI / agent / curl ─(3) HTTP+JSON ──▶ control.sock ──▶ registry update
```

| Listener | Address | Purpose |
|---|---|---|
| DNS (UDP/TCP) | `127.0.0.1:15353` | wildcard answer `*.<domain>` → `127.0.0.1` (A), `::1` (AAAA, see below) |
| HTTP | `127.0.0.1:80`, `[::1]:80` | 301 redirect to HTTPS |
| HTTPS | `127.0.0.1:443`, `[::1]:443` | reverse proxy + dashboard |
| Control Plane API | `<state>/control.sock` | HTTP+JSON |

All listeners bind to loopback addresses (`127.0.0.1`, `::1`); never `0.0.0.0`
or `::` (see Security).

The IPv6 listeners are optional and are opened as a pair. If either
`[::1]` bind fails at startup (IPv6 disabled, `::1` not yet assigned, or the
port is held exclusively by another process), the daemon logs a warning, runs
IPv4-only, and retries the pair every 10 seconds until it binds. AAAA queries
are answered with `::1` only while the IPv6 pair is listening; otherwise they
get NODATA. NODATA replies carry a synthetic SOA in the authority section so
that resolvers can cache them for the answer TTL (RFC 2308). An AAAA answer without a listener would send IPv6-preferring clients
to whatever other process accepts `[::1]:443` (for example one bound to
`[::]:443`). `GET /v1/status` reports the pair as `http6` / `https6`.

## Decisions

| Topic | Decision | Why |
|---|---|---|
| Language | Go | single static binary; DNS/TLS with stdlib + `miekg/dns`; easy cross-compilation |
| DNS | own tiny server | wildcard-only, no dnsmasq dependency, zero config per new app |
| HTTPS | own root CA, on-demand leaf issuance | no mkcert; new hostnames get certs on first access |
| Routing | both path mounts and subdomains | path mounts give one origin (no CORS); subdomains match production |
| Control plane | HTTP+JSON over Unix socket | no port conflicts; file permissions as authz; not exposed; any HTTP client works |
| Domain | `localapp`, configurable | `.local` is mDNS, `.dev` is a real HSTS-preloaded TLD |

## CLI

`app/service` uses a path-like syntax.

```sh
localapp add 5173                          # app = cwd basename, default service
localapp add 8000 --path /api              # path-mount an api service
localapp add 3000 --app app2               # explicit app
localapp rm app1/api                       # remove one service
```

| Command | Purpose |
|---|---|
| `localapp add <port>` | register (idempotent). `--app --service --path --strip-path --pid --json` |
| `localapp run [--] <cmd> [args...]` | allocate a free port, inject it as `PORT`, register, run the command; exits with the command's status. `--app --service --path --strip-path` |
| `localapp logforward [<app>[/<service>]]` | copy stdin to stdout and forward it to the log stream of a registered service; never exits because of daemon state (that would break the pipe) |
| `localapp logcat [-f] [-n lines] <app>[/<service>]` | print the captured log of a service (last `lines`, default 200, `0` for the whole window); `-f` follows over the control socket |
| `localapp rm <app>[/<service>]` | remove registration |
| `localapp ls [--json]` | list (URL, port, status) |
| `localapp open <app>` | open in browser |
| `localapp status [--json]` | daemon liveness; exit 1 when stopped |
| `localapp logs [-f]` | daemon log |
| `localapp scan` | find unregistered listening ports |
| `localapp daemon` | run the daemon in the foreground (launchd / systemd entry point) |
| `localapp install [--domain <name>]` | resolver + CA trust + service registration; the only sudo command |
| `localapp uninstall` | remove all of the above |
| `localapp ca path` | print the root CA certificate path |
| `localapp skill show` | print the agent skill to stdout |
| `localapp skill install <claude\|codex>` | place SKILL.md (`--project --dir`) |
| `localapp skill uninstall <claude\|codex>` | remove placed SKILL.md |
| `localapp version` | print the version |

Conventions: exit codes `0/1/2` (ok / error / usage); data on stdout,
diagnostics on stderr; `--json` schemas are stable interfaces; default service
name `web`; default app name = cwd basename normalized to `[a-z0-9-]`
(deterministic, so every caller derives the same name).

## Control Plane API

HTTP+JSON over a Unix socket. The CLI is a thin client of this API.

```sh
curl --unix-socket /usr/local/var/localapp/control.sock \
     -X PUT http://localapp/v1/apps/app1/services/api -d '{"port":8000,"path":"/api"}'
```

Rules:

- Socket owned by the installing user, mode `0600`; permissions are the authz
  (no auth headers). URL authority is ignored.
- `/v1/` versioning: fields are never removed or repurposed; clients ignore
  unknown fields.
- `PUT` / `DELETE` are idempotent. Concurrency: last-write-wins, serialized in
  the daemon, atomic write to `registry.json`. In-memory changes are published
  only after persistence succeeds; a failed write leaves the registry unchanged.
- `LOCALAPP_SOCKET` overrides the socket path (tests, multiple instances).

Resource model:

```
App                              Service
├─ name  [a-z0-9-]{1,63}         ├─ name        [a-z0-9-]{1,63} (default "web")
└─ services: []Service           ├─ port        1-65535 (forwards to localhost:port)
                                 ├─ path        optional path mount, starts with "/"
                                 ├─ strip_path  bool (default false)
                                 ├─ pid         optional, informational
                                 ├─ status      "up" | "down" (server-derived, read-only)
                                 └─ urls        []string (server-derived, read-only)
```

Endpoints:

| Method / path | Purpose | Success |
|---|---|---|
| `GET /v1/status` | daemon state (version, domain, listeners, counts) | 200 |
| `GET /v1/apps` | all apps and services | 200 |
| `GET /v1/apps/{app}` | one app | 200 |
| `PUT /v1/apps/{app}/services/{service}` | register (idempotent upsert; body: `{"port", "path"?, "strip_path"?, "pid"?}`; response: full service incl. derived fields) | 200 |
| `DELETE /v1/apps/{app}/services/{service}` | remove a service | 204 |
| `DELETE /v1/apps/{app}` | remove an app | 204 |
| `POST /v1/apps/{app}/services/{service}/logs` | append a batch of output to the in-memory log stream (body: `{"text": <base64 bytes>}`, max 1 MiB; 404 unless the service is registered) | 204 |
| `GET /v1/apps/{app}/services/{service}/logs` | the retained window: `{"text", "captured", "next"}` (`next` is the offset to follow from) | 200 |
| `GET /v1/apps/{app}/services/{service}/logs/stream` | follow as Server-Sent Events (same events as the dashboard's `/logs/stream`; `Last-Event-ID` resumes) | 200 |

Errors are uniform — `{"error":{"code","message"}}` — with stable machine-readable
codes: 400 `invalid_name` / `invalid_port` / `invalid_path` / `bad_json`,
404 `not_found`, 405 `method_not_allowed`, 500 `internal`. Validation happens
server-side (names `[a-z0-9-]{1,63}`, port 1–65535, path starts with `/`).

CLI mapping: `add` → PUT, `rm` → DELETE, `ls` → GET /v1/apps, `status` →
GET /v1/status. `--json` output is the API response verbatim.

## Configuration

No config file. Defaults + environment variables only.

| Variable | Default | Purpose |
|---|---|---|
| `LOCALAPP_DOMAIN` | `localapp` | domain suffix |
| `LOCALAPP_DNS_PORT` | `15353` | DNS listener port |
| `LOCALAPP_HTTP_PORT` / `LOCALAPP_HTTPS_PORT` | `80` / `443` | listener ports (non-root dev/test override) |
| `LOCALAPP_STATE_DIR` | platform-dependent | state directory |
| `LOCALAPP_SOCKET` | `<state>/control.sock` | control socket |

Domain selection: `install --domain <name>` (overrides `LOCALAPP_DOMAIN`).
Because launchd does not inherit environment variables, `install` persists
non-default settings, including an independently overridden `LOCALAPP_SOCKET`,
into the LaunchDaemon plist's `EnvironmentVariables` (systemd `Environment=`
on Linux). Configuration loading and environment serialization are both owned
by `internal/config`. Install also records the domain in `<state>/domain` so
`uninstall` can find the resolver file without relying on the environment.
Validation is shared by the CA, DNS and resolver layers and runs before
installation side effects: dot-joined `[a-z0-9-]` labels of 1–63 characters,
without leading/trailing hyphens, and at most 253 characters overall.
`local` / `localhost` and anything
beneath them are rejected (mDNS / RFC 6761 — notably a 2-label apex like
`dev.local` is captured by mDNS and the dashboard becomes unreachable).
Changing the domain requires `uninstall` → `install` because the CA's Name
Constraints bake the domain into the certificate; `install` detects the
mismatch and says so. Recommended values: `localapp` (default) or `test`
(RFC 6761); never a real TLD.

## Routing model

The unit of registration is a service under an app. Subdomain routes always
exist; path mounts are opt-in (`--path`) — an asymmetry that keeps the
client-side decision tree minimal.

| URL | Target | Condition |
|---|---|---|
| `https://app1.localapp/` | default service | always |
| `https://app1.localapp/api/*` | api service | only with `--path` |
| `https://api.app1.localapp/` | api service | always |
| `https://localapp/` | dashboard | fixed |

Host resolution order: ① `<service>.<app>.<domain>` (path passthrough) →
② `<app>.<domain>` longest path-prefix match → ③ default service → ④ apex =
dashboard. `--strip-path` is off by default (`/api/users` is forwarded as-is);
enable it only when the backend serves without the prefix.

Use path mounts when in-browser JS calls the app's own API (same origin: no
CORS, no SameSite issues — the recommended default). Use subdomains to match
production layouts.

### Wrapper mode (`run`)

`add` attaches to something already listening; `run` inverts the causality:
it asks the kernel for a free loopback port, registers it, then executes the
command with `PORT=<port>` in the environment — the PaaS convention most web
frameworks honor. This removes port conflicts and the register step entirely.
Registration happens before the spawn (fail fast when the daemon is down),
the child PID is recorded after, signals are forwarded, and the exit status
is the command's. When nothing listens on the port after a few seconds, a
hint points at `add` (the command likely ignores `PORT` — e.g. Vite, Flask;
see "Known limitations" for the convention's reach). The registration
persists after exit, like any other.

## Registration lifecycle

Clients re-run `add` (or `run`) on every dev-server restart, so:

- **Idempotent** — re-registering the same `app`+`service` overwrites the port.
- **Registrations persist** — a stopped server shows `down`; only explicit
  `rm` deletes. This keeps URLs stable.
- **Liveness at proxy time** — a TCP dial before forwarding; on failure the
  error page names the app/service/port (never a bare 502). `status` is always
  dial-derived; `pid` is informational.
- Persistence: atomic write (temp + rename) of `registry.json`.

## TLS / CA

- Root CA: ECDSA P-256, generated on first `install`, trusted via the
  platform layer. 10-year validity.
- **Name Constraints**: the CA certificate carries critical
  `PermittedDNSDomains: ["<domain>"]` (RFC 5280: matches apex and subdomains).
  A leaked key cannot issue browser-valid certificates outside the dev domain.
- Leaf certificates: issued per SNI inside `tls.Config.GetCertificate`,
  cached in memory and on disk, 90-day validity, reissued when <30 days
  remain. `ExtKeyUsageServerAuth` + DNS SAN.
- **SNI validation**: before issuance, caching, or any filesystem use, the
  SNI must be `[a-z0-9-]` labels + the configured domain suffix (or the apex).
  Anything else aborts the handshake. Doubles as path-traversal protection
  because cache filenames derive from the hostname.
- Issuance outside the configured domain is refused in code as well — defense
  in depth with the Name Constraints.

## Proxy requirements

Dev servers are unusual upstreams:

- WebSocket `Upgrade` passthrough (HMR rides on it)
- `FlushInterval: -1` for SSE/streaming
- Preserve the original `Host` header
- Always set `X-Forwarded-Proto: https` (apps generate `http://` URLs without
  it), plus `X-Forwarded-For` / `X-Forwarded-Host`. `X-Forwarded-For` is the
  loopback address the client connected from: `127.0.0.1` or `::1`. Backends
  that allowlist loopback must accept both
- No response timeout — first compiles can take tens of seconds

## Security

Trust boundary — untrusted: the network, cross-origin pages in the browser,
other users on a multi-user machine. Trusted: same-user processes
(`control.sock` `0600` implements this boundary).

| Area | Threat | Mitigation |
|---|---|---|
| CA key | leak → arbitrary MITM | critical Name Constraints on the CA itself; key `0600` root; code-level issuance guard |
| Listeners | LAN hosts reaching localhost-only dev servers through the proxy | everything binds loopback only (`127.0.0.1`, `::1`) |
| SNI | crafted SNI → path traversal via cert-cache filenames | validate before use; reject at handshake |
| Control plane | CSRF from the browser | general mutating endpoints exist only on the Unix socket; the dashboard exposes only service deletion, behind a confirmation page and a per-daemon CSRF token |
| Registered values | XSS in error pages / dashboard | server-side name validation + `html/template` escaping |
| root daemon (macOS) | parsing network input as root | deps limited to stdlib + `miekg/dns`; non-root via launchd socket activation is a future option; Linux runs non-root via `CAP_NET_BIND_SERVICE` |
| install/uninstall | root writes | fixed paths only, no user input in paths; uninstall removes everything incl. trust |
| DNS | rebinding involvement | answers are always `127.0.0.1` / `::1`; AAAA is answered only while the `::1` listeners are up (NODATA otherwise); out-of-domain queries get REFUSED |

App isolation: browsers treat an unknown TLD's first label as a public
suffix, so `app1.localapp` and `app2.localapp` are different sites and a
`Domain=.localapp` cookie is rejected. Accepted risks: any same-user process
can rewrite registrations; browser reachability of localhost equals direct
`localhost:PORT` access; Firefox/NSS needs manual CA import.

## Platform abstraction

OS specifics sit behind `internal/platform.Platform`; core packages never
import platform.

```go
type Platform interface {
    StateDir() string
    InstallResolver(domain string, dnsPort int) error
    UninstallResolver(domain string) error
    InstallTrust(caCertPath string) error
    UninstallTrust(caCertPath string) error
    InstallService(execPath string, env map[string]string) error
    UninstallService() error
}
```

| Concern | macOS (v1) | Linux (next) |
|---|---|---|
| resolver | `/etc/resolver/<domain>` (`nameserver 127.0.0.1` + `port`) | systemd-resolved drop-in (`DNS=127.0.0.1:15353`, `Domains=~<domain>`) |
| CA trust | `security add-trusted-cert` (System keychain) | `update-ca-certificates` / `trust anchor` |
| service | LaunchDaemon (root; macOS has no non-root 80/443) | systemd + `AmbientCapabilities=CAP_NET_BIND_SERVICE` (non-root) |
| state dir | `/usr/local/var/localapp` | `/var/lib/localapp` |
| resolution scope | `getaddrinfo` only (not Go/Node pure resolvers) | resolved stub in `/etc/resolv.conf` covers pure resolvers too |
| browser CA | Safari/Chrome: keychain; Firefox: manual | Chrome/Firefox: NSS, manual |

### State directory layout

Uninstall stops the service before removing the resolver or CA trust. If
stopping the service fails, dependent cleanup is skipped. Once stopped,
resolver and trust removal are attempted independently; state is deleted only
when both succeed, preserving the domain record and certificate for retries.

```
registry.json      registry (hand-editable while the daemon is stopped)
domain             installed domain (read by uninstall)
owner              installing user "<uid>:<gid>" (control.sock ownership)
ca/root.crt        root CA certificate (world-readable; ca/ is 0755)
ca/root.key        root CA key (0600)
certs/<host>.*     leaf cache (0700 dir)
control.sock       control socket (installing user, 0600)
daemon.log
```

## Known limitations

| Symptom | Cause | Fix |
|---|---|---|
| Vite `Blocked request` | Vite 5.4+ rejects unknown Hosts | `server.allowedHosts: ['.<domain>']` |
| HMR fails | WS client targets `localhost:PORT` | `server.hmr: { clientPort: 443, protocol: 'wss' }` |
| Next.js cross-origin warning | dev-origin check | `allowedDevOrigins` |
| App emits `http://` URLs | proxy not detected | honor `X-Forwarded-Proto` |
| Go/Node scripts can't resolve (macOS) | `/etc/resolver` is getaddrinfo-only | use `localhost:PORT` between programs |
| Docker containers can't resolve | containers don't see host resolver config | `--add-host <app>.<domain>:host-gateway` + mount CA |
| Node/curl cert errors | own CA unknown | `NODE_EXTRA_CA_CERTS=$(localapp ca path)` |
| Firefox cert errors | own trust store | `certutil -A`, manual |
| Address bar searches | unknown TLD | type `https://`, or `localapp open` |

## Agent skill

`skills/localapp/SKILL.md`, Agent Skills format, one file shared by Claude
Code and Codex, embedded via `go:embed` and placed by `localapp skill install
<claude|codex>` (`--project` for repo scope, `--dir` for anything else;
idempotent overwrite; no sudo).

Spec highlights: check `status` first and never run sudo on the user's behalf;
read the actual listen port from server output; register with `add --json`;
present `urls[0]` — never `localhost:PORT`, never a self-assembled URL (the
domain is per-environment; take it from `status --json` when needed); the only
decision branch is whether to path-mount a backend.

## Extension points

Not implemented, deliberately not precluded: registry hand-edit + fsnotify
reload; `GET /v1/events` (SSE) for live dashboard / `ls --watch`; launchd
socket activation (non-root macOS); per-project `.localapp.json`; HTTP/3 and
gRPC passthrough. The dashboard uses server-rendered HTML with a small script for log preview.

### Web log preview

The apex dashboard links each service to `/logs?app=<app>&service=<service>`.

**Write path.** `localapp run` tees stdout/stderr to a bounded, asynchronous
queue (the log forwarder) that sends batches every 300 ms over the existing
private Unix socket (`POST /v1/apps/{app}/services/{service}/logs`).
`localapp logforward` feeds the same forwarder from stdin for processes `run` cannot
wrap (services registered with `add`, `docker compose logs -f`, `tail -f` of a
log file); it copies stdin to stdout unchanged, so terminal output is kept and
can be discarded with a shell redirect. logforward reports a missing registration or
an unreachable daemon once on stderr and keeps copying: exiting would deliver
SIGPIPE to the producer. When forwarding later succeeds, the omitted-output
marker shows the gap. Writers to one service are not exclusive; batches are
concatenated in receipt order. The JSON `text` field contains base64-encoded
bytes to preserve UTF-8 characters that span batch boundaries; the daemon
concatenates batches into one buffer per service, so split characters heal on
receipt. Output remains visible in the terminal; a slow or absent daemon never
blocks child output (the queue drops the oldest bytes and inserts a marker).

**Retention.** The daemon retains the last 1000 lines per service, with a
256 KiB hard cap so a few very long lines cannot grow memory, for at most 64
recently active services in memory; restart clears history. Retention is by
line count only: no timestamps, no expiry timers, and no state that depends on
whether anyone reads. Memory is bounded at about 16 MiB regardless of
uptime. Logs are not persisted or inferred from arbitrary file paths.

**Read path.** `/logs/stream` serves the retained window as Server-Sent
Events (stdlib only; a WebSocket server would need a hand-rolled RFC 6455
implementation or an external dependency). Every byte ever appended has a
monotonically increasing offset; each event's `id` is the offset to resume
from, which `EventSource` returns as `Last-Event-ID` on reconnect. Events:
`reset` (the whole window; sent first and whenever the client's offset has
been trimmed away), `append` (new output only), `gone` (mapping removed).
`Append` never waits on a reader: each stream holds a one-slot wake channel and
re-reads the store from its own offset, so a slow browser only delays itself.
At most 32 streams are open at once; a comment line every 15 s keeps idle
connections alive. Request contexts derive from the daemon context, so streams
end on shutdown. The browser mirrors the retention rule client-side, so the
page never grows past what the daemon keeps; pause closes the stream and resume
reopens it from a fresh `reset`. `/logs/data` returns the same window as one
JSON snapshot. Log contents are rendered as text, never HTML. Registration is
required for writes and reads. `add` cannot capture an existing process's
stdout/stderr; its preview explains how to use `run` or `logforward`.

**CLI read path.** `localapp logcat` reads the same window over the control
socket (`GET .../logs`, or `.../logs/stream` with `-f`), so agents and scripts
can tail application output without a browser. It prints the retained text
verbatim on stdout, applies `-n` only to the initial window, and exits 1 with a
message when the service is unregistered or the daemon is unreachable. The
daemon log (`localapp logs`) is unchanged and separate.
