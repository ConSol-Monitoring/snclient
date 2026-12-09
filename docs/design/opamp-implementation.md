# OPAMP Client for SNClient

This document is the implementation specification for making SNClient an
OPAMP (Open Agent Management Protocol) client.

The OPAMP server will live in OMD, either as a Thruk plugin or a standalone
tool. The same server manages other agent types as well, for example
Grafana Alloy and the OpenTelemetry Collector.

For SNClient, fleet management must work together with the existing Thruk
**agents** plugin, which already fetches the SNClient inventory and
generates Naemon configuration from it. The OPAMP server does not replace
that data flow; it reuses it. The agents plugin keeps being the source of
Naemon objects, and the OPAMP server adds management capabilities
(config push, version pinning, fleet drift) on top of the same inventory.
See section 7.

Spec reference: <https://github.com/open-telemetry/opamp-spec>.
The spec is in Beta. Pin the Go SDK version in `go.mod` and track upstream
releases for breaking changes.

## Goals

- SNClient registers with an OMD OPAMP server.
- The server pushes config to the agent as files.
- The agent validates pushed config before applying it.
- The agent reports its redacted effective config and individual file checksums over OpAMP.
- The version check reports one comparable effective config hash and the last load time.
- MSI and deb/rpm installations can set registration details in the main INI file.
- The agent can create and replace its own TLS certificates for the
  outbound connection.

## Non-Goals

- No shell commands. OpAMP defines one command, `Restart`, which phase 1 supports.
- No JSON or YAML remote config in phase 1. INI only.

## 1. New Module: OpAMPClient

Register a new task module `OpAMPClient` (file:
`pkg/snclient/task_opamp.go`). It is **disabled by default** in
`DefaultConfig` under `/modules`.

### Config section

```ini
[/settings/OpAMP]
    # endpoint of the OPAMP server
    url = https://omd.example.com/opamp
    # maximum time to wait for an HTTP response
    request timeout = 30
    # minimum delay between connection attempts on failure
    retry delay = 60
    # time between polls of the server (HTTP polling and WebSocket heartbeat)
    poll interval = 30s
    # comma separated tags sent at registration (section 4). A tag can
    # be key=value, for example role=linux
    # tags = dmz,role=linux
    # http, websocket or auto (try WebSocket, then HTTP polling)
    transport = auto
    # directory for the agent identity file and pushed config (see section 4)
    # empty means the agent cache folder (CACHE_DIRECTORY, or
    # /paths/cache-path, or the system temp folder)
    state dir =
```

Reuse `DefaultHTTPClientConfig` for the outgoing HTTP client so username,
password and client certificates work as in other sections.

### Capabilities reported to the server

Phase 1 declares exactly this:

- `ReportsStatus` (required by the spec)
- `ReportsHeartbeat` to set the poll interval (config key `poll interval`)
- `ReportsEffectiveConfig` on every OpAMP client (section 5)
- `ReportsHealth`
- `ReportsRemoteConfig`
- `AcceptsRemoteConfig`

- `AcceptsRestartCommand` when the agent can restart its process and reconnect
- `AcceptsPackages` and `ReportsPackageStatuses` when local update policy permits managed updates

For `PackagesAvailable`, use the existing `Updates` task to install the offered
SNClient version. A channel scan alone does not apply the server's package.
Verify the offered file's hash and enforce local update and restart policy.
Report the installed version or the failure through `package_statuses`.

### Transports
In `auto` mode, try WebSocket first. Both the system Apache and the site
Apache must forward the WebSocket upgrade on the OpAMP route. Apache 2.4.47
and later can use `mod_proxy_http` with `upgrade=websocket`. Older versions
can use `mod_proxy_wstunnel`. If either hop rejects the upgrade, use HTTP polling.
Test both paths through the public OMD site URL.

## 2. Config Push and Apply

### Wire mapping

`remote_config.config.config_map` maps each INI filename to an object containing
the file bytes in `body`. `remote_config.config_hash` identifies the whole set.
Accept only plain `.ini` filenames without directory components. Store the files
under `<state dir>/opamp/config/`, separate from the identity file.

On startup and reload, read the local config first. If it enables `OpAMPClient`,
let the module add its active `*.ini` files before other modules consume the config.
Read them in filename order. Later files override earlier values.
The local attribute policy controls which settings remote files can change.
Disabling the module skips the entire set on the next load. Neither path edits the main INI.

### Attribute policy for HTTP includes and OpAMP

Use the same section-and-key matcher for all HTTP(S) includes and OpAMP snippets.
Define the rules in local INI files. For example, this policy permits only the log level:

```ini
[/settings/remote config policy]
allow = /settings/log:level
deny = /settings/OpAMP:*
```

Each list contains comma-separated `section:key` patterns. Match the entire section
and key using the parser's name comparison rules. `*` matches any characters,
including `/` within the section pattern. Deny takes precedence over allow.
With an explicit allow list, reject unmatched attributes. An empty allow list permits nothing.
With only a deny list, permit unmatched attributes.

Load the policy from trusted local files before processing remote sources, regardless
of include order. Remote input cannot change the policy itself. Match each assignment
before merging it or acting on an include directive. Preserve its remote origin
through nested includes and cached HTTP responses. On denial, reject the complete
candidate load and report the source, section and key without the value.

For compatibility, existing HTTP includes without a policy retain their current permissions.
For OpAMP, require a local policy before accepting a push. Ship a sample allow list
for monitoring settings. Leave management settings, include directives, script definitions
and execution controls outside that list. Admins can change these permissions locally
without changing the parser.

### Validation before apply

Pushed config is validated before the config reloads:

- Parse the received INI. A parse error rejects the whole batch.
- Apply the local attribute policy to every assignment, even if a later snippet overrides it.
- Run the static type validation (section 3) over the merged result.
- On error, keep the current files and running config. Include the failing
  filename in `error_message` when available.

### External scripts

Install script files with the host's package or configuration management tool.
Define the executable, wrapper and allowed arguments locally under `/settings/external scripts`.
For example, provision a disk-controller check on storage hosts and tag those hosts
only after their inventory lists the check. Thruk can then monitor it by its registered name.
This keeps existing external checks usable without granting Git contributors command execution on agents.

Phase 1 sends INI snippets only. The sample policy excludes script definitions,
aliases, wrappers, argument policies, script paths and module switches.
Allowing remote script definitions grants the source permission to configure commands on the host.
Script contents and command lines never enter the effective config report.

### Apply

Stage each complete set separately. Switch sets as a unit so removed snippets
do not survive the next apply. Restore the last working set if reload fails.
On success the module triggers the existing config reload path (the same
path the admin API `/api/v1/admin/reload` and SIGHUP use, in
`snclient.go`/`snclient_windows.go`). No new reload mechanism is built.

### Status reporting

Echo the server's `config_hash` in `RemoteConfigStatus.last_remote_config_hash`.
Report `APPLIED` after successful reload or `FAILED` with the reason.

## 3. Static Type Configuration (Prerequisite)

This is not implemented yet and is a prerequisite for validating incoming
config.

### Design

A registry maps every known config section and key to a type. New file:
`pkg/snclient/config_types.go`.

```go
type ConfigType int // string, int, bool, float, duration, path, enum, list

type ConfigSchema struct {
    Sections map[string]map[string]KeySchema
}

type KeySchema struct {
    Type     ConfigType
    Values   []string // allowed values for enum
    Min, Max *float64 // bounds for numeric types
    Pattern  *regexp.Regexp
}
```

Rules:

- Unknown **sections** are allowed. Forward compatibility matters because
  OMD may push sections for features added in newer versions.
- Unknown **keys** in known sections are a warning, not an error.
- A known key with a value that fails its type check is an error.
- The registry is populated from the existing `DefaultConfig` map and the
  `ConfigInit` defaults of each module. Every `DefaultListenHTTPConfig`,
  `DefaultListenTCPConfig` and `DefaultHTTPClientConfig` entry is derived
  automatically from where it is registered.

### Integration points

1. Normal config load (`config.go`) runs the check after parsing and
   reports errors with section and key.
2. OPAMP apply (section 2) runs the check on the merged config.
3. `make docs` gains the schema so `docs/configuration/` documents the
   allowed types and values.

## 4. Registration and Agent Identity

### Installer settings

The registration URL and the OpAMP URL serve different requests. They can share
a host. In this design, `/opamp/register` is an OMD enrollment endpoint, outside
the OpAMP protocol. `/opamp` handles normal OpAMP traffic after enrollment.
The enrollment response supplies the operational URL. The agent does not derive
one URL from the other or reuse the enrollment token for normal traffic.

The installer merges the registration setting into the main INI:

```
[/settings/OpAMP]
registration url = https://omd.example.com/opamp/register?token=SECRET
```

First start only:

1. If the registration URL is set and the identity file does not exist, the
   agent generates the outbound key and CSR in the state dir (section
   6) and POSTs it as JSON to the registration URL. The request body
   carries `csr` (PEM), `host_name`, `agent` (`snclient`), `version`,
   `os`, `arch`, `web_admin_url`, `ip_addresses` (comma separated) and
   `tags` (comma separated). The address fields let the server reach the
   agent over its admin API without a DNS lookup.
2. The server answers JSON:

```json
{
    "instance_uid": "...",
    "secret": "...",
    "url": "https://omd.example.com/opamp",
    "host_name": "...",
    "certificate": "-----BEGIN CERTIFICATE-----\n...\n"
}
```

The `host_name` echoes the agent's value so the server can store the
mapping to the agents plugin inventory endpoint (section 7).
`certificate` is the chain signed by the OMD CA and is only present
when the server requires client certificates.
3. The agent writes the identity file to
   `<state dir>/opamp/agent.json` with mode `0600`:

```json
{
    "instance_uid": "...",
    "secret": "...",
    "url": "https://...",
    "host_name": "...",
    "certificate": "-----BEGIN CERTIFICATE-----\n...\n"
}
```

4. The module then connects to `url` with the configured transport and
   presents the identity and certificate.

Use one reusable enrollment token per rollout or site. Deployment tooling supplies
it at install time, so every host can use the same unmodified MSI, DEB or RPM.
The token authorizes enrollment only. Each agent generates its own key and receives
its own operational credentials. Token expiry or revocation blocks new enrollments
without disconnecting registered hosts.

Restrict access to the registration setting and never log its token. A shared token
does not prove ownership of a hostname. Require site approval or independent host
verification before binding a new identity to an existing inventory record.
On retry, reuse the pending key so a lost response does not create another identity.
After enrollment, ignore the bootstrap URL. Re-enrollment requires a local admin action.

### Local configuration without installers

An admin can instead set `url` and a static `token` directly in
`/settings/OpAMP`. This path needs no identity file and is used for
single agents. Precedence: identity file wins over the ini settings.

### Installer hooks (separate task, documented here)
Accept `SNCLIENT_OPAMP_REGISTRATION` as an install-time input on deb/rpm
and a corresponding MSI property. When supplied, merge `registration url`
and `/modules` → `OpAMPClient = enabled` into the main INI.
Extend the MSI `tmp_installer.ini` merge handler to recognize both keys.
The service needs no environment variable or systemd drop-in.

## 5. Config Hash and Date in check_snclient_version

### Hash definition

After a successful load, render one canonical INI from the merged settings and
defaults. Use parsed values before host or environment macro expansion.
Omit include directives, comments, blank lines, source paths and load metadata.
Omit schema-designated identity fields such as the agent identifier and hostname.
Keep identity in the OpAMP envelope and agent description. Never strip arbitrary
values just because they happen to match the hostname.

Export only settings whose section and key names are safe to disclose.
Write `<redacted>` for secret values and omit unclassified settings and free-form
command definitions. Never export credential-bearing URLs. Sort sections and keys
by their UTF-8 bytes. Use the same INI escaping on all platforms. Write `[section]`
and `key = value` lines in UTF-8 without a BOM, each ending in LF.

Send these bytes as `effective.ini` in `effective_config.config_map.config_map`.
`config hash` is the lowercase SHA-256 of exactly that object's body.
Two agents with the same reportable settings have the same hash even when their
identities differ. Different reportable settings still produce different hashes.
Compare agents with the same expected settings and schema version. The hash cannot
detect differences confined to omitted or redacted values.

### Individual file checksums (OpAMP only)

For each source, hash the exact bytes that the parser reads with SHA-256.
Include the main files, resolved includes and active OpAMP snippets in load order.
Cache each source name and lowercase hex digest after a successful load.
For local files, `sha256sum FILE` gives the same digest. For HTTP includes,
use the response body and omit credentials and query parameters from the displayed URL.
Report the ordered source names and digests as a separate SNClient object named
`file-checksums.json` in the same config map. Each entry has `source` and `sha256`.
OpAMP defines the config map but does not prescribe this manifest. Exclude the
manifest from the effective hash. Never send the raw input files.

### Config date

`ConfigDate` is the time the current config was last loaded, RFC 3339 with
UTC, for example `2026-12-03T14:22:00Z`. It changes on every reload, not
only when file content changes.

### Output change

Keep the existing version row and `version` metric. Add `config date` and
one `config hash` to the detail row. The check works without an OpAMP connection.
```
    check_snclient_version
    SNClient v0.13.0001 (Build: 5e351bb, go1.24.0)
    name            version       build    go        config date           config hash
    SNClient        v0.13.0001    5e351bb  go1.24.0  2026-12-03T14:22:00Z  3f9a...c2
```

### Tests

- Hash is stable across restarts with the same files.
- Changing a reportable merged value changes both the effective hash and its source file's digest.
- Editing comments or reordering independent keys changes only that file's digest.
- Changing only the agent identifier leaves the effective hash unchanged.
- Hashing the received `effective.ini` reproduces the version check's hash.
- Two installations using one enrollment token receive distinct identities.
- With the sample policy, a pushed registration URL or script definition rejects the whole batch.
- A deny rule overrides a matching allow rule for both HTTP includes and OpAMP.
- Nested includes and cached responses cannot bypass the local rules.
- Date advances after a reload.

## 6. TLS Certificates

SNClient already creates and replaces its own certificates. The WEB
admin API in `listen_web_admin.go` exposes two endpoints:

- `POST /api/v1/admin/csr` generates a private key (or reuses the
  configured one), builds a CSR (`github.com/subuk/csrtool`) and
  returns the CSR PEM.
- `POST /api/v1/admin/certs/replace` replaces the configured
  `certificate`/`certificate key` pair with a server-signed one.

For OPAMP the same building blocks are reused, but the flow is outbound:

- On first registration (section 4) the agent generates a dedicated
  key and CSR in the state dir, separate from the WEB listener
  certificate. The CSR is sent to the server as part of registration.
- The OMD server signs the CSR with the OMD CA and returns the
  certificate chain in the registration response. The agent writes it
  to the state dir and uses it for the OPAMP connection.
- The agent stores its CSR in the state dir. CSRs do not expire, so
  renewal is a server-side re-sign: when the agent detects that less
  than one third of its certificate validity remains, it POSTs the CSR
  to a dedicated authenticated endpoint on the OPAMP server
  (`POST /opamp/cert/renew`, authenticated with `instance_uid` and
  `secret`). The server signs and answers; the agent installs the new
  certificate. No OPAMP protocol capability is needed for this; it is
  a plain HTTPS exchange, the same trust level as registration.
- If the server does not require client certificates, plain
  server-validated TLS with the static token/secret is the fallback.

So the only new agent code is key/CSR generation for the outbound
client and the renewal check. The CSR creation and certificate
installation follow the existing admin API logic and share its
helpers.

## 7. Fleet Usage

The server manages multiple agent types. SNClient reports its status in
the standard OPAMP messages. No custom protocol fields are needed.

### Agent list columns

The OPAMP server list view shows, per connected agent, at least:

| Column | Source message / field |
|--------|------------------------|
| machine name | `agent_description.identifying_attributes["host_name"]` |
| agent type and version | `agent_description.identifying_attributes["agent_name"]`, `["agent_version"]` |
| OS | `agent_description.non_identifying_attributes["os"]`, `["os_version"]`, `["arch"]` |
| local user | `agent_description.non_identifying_attributes["local_user"]` |
| config date | `agent_description.non_identifying_attributes["config_date"]` (SNClient load time, section 5) |
| uptime | `health.start_time_unix_nano` (agent process start), plus `agent_description.non_identifying_attributes["system_boot_time"]` for the host boot |
| health | `health.healthy`, `health.status`, `health.last_error` |
| connection | derived on the server from the last message time (online / stale / offline) |

`effective_config.config_map` carries the canonical redacted INI and the file checksum manifest.
Use `remote_config_status` to check whether the agent applied the desired set.
Use the per-file checksums from section 5 to compare the loaded snippets
with the file bytes the server sent.

Other fields that make sense in the list view, from the same standard
messages:

- `remote_config_status.status` — `APPLYING`, `APPLIED` or `FAILED`, with
  `error_message`. A rejected config is the single most common reason
  an agent "looks wrong" in a fleet.
- version vs. pinned version — server-side comparison of
  `agent_version` against the version the admin pinned for the agent's
  section or tag.
- certificate validity — the agent knows its own client certificate
  (section 6); reporting `cert_expires` in `non_identifying_attributes`
  lets the list view flag certificates close to expiry.

`local_user` is the user the agent process runs as (effective UID name
on unix, account name on Windows). `system_boot_time` comes from the
same source as `check_uptime`. All of these are collected once per start
and once per config load; none of them triggers a new status report by
itself.

What stays out of the OPAMP channel on purpose: the inventory (check
list, perfdata sources) and logs. Those are fetched on demand via the
admin API by the agents plugin and the OPAMP server (section 7.1 and
7.3), so the management channel stays lightweight.

### First status report

On connect, the agent sends the full status report in one
`AgentToServer` message: `agent_description`, `capabilities`, `health`
and `effective_config`. Per the spec, unchanged fields are omitted in
later messages; the server asks for the full state again with the
`ReportFullState` flag if needed (for example after a server restart).

No SNClient-specific server logic is needed. Type-specific config
validation (section 3) happens **client side**, so the server can serve
heterogeneous fleets without knowing the SNClient schema.

### Integration with the Thruk agents plugin

The Thruk **agents** plugin
(`/src/thruk/plugins/plugins-available/agents`, `Thruk::Agents`) already
does two things per agent: it polls the SNClient inventory
(`POST /api/v1/inventory` on the WEB admin listener) and stores the
result in `<var_path>/agents/hosts/<hostname>.json` (default
`inventory_interval = 60`), and it generates Naemon configuration from
that inventory (`get_config_objects` writes `agents/[section]/<hostname>.cfg`
objects). Agent definitions live in the Thruk config under
`<Component Thruk::Agents><snclient>` (see `/src/omd-config/agents.conf`)
with `backend`, `hostname`, `port`, `password`, `section`, `tags`,
`cloned_from`.

The OPAMP server reuses that pipeline instead of building a parallel
one:

- The inventory and the agents plugin remain the source of truth for
  *what* is monitored and how Naemon objects are generated. The plugin
  keeps working unchanged.
- The OPAMP server adds *management* on top of the same data: which
  config files are pushed to which agent group, which version is pinned,
  and which agents drifted (from `RemoteConfigStatus` and the config
  hash reported in `check_snclient_version`, section 5).
- Both systems must agree on agent identity. The agents plugin
  identifies an agent by its inventory endpoint (hostname and port from
  the agent definition), the OPAMP server identifies it by
  `instance_uid`. The OPAMP server stores the mapping
  (`instance_uid` -> hostname, port, section) at registration: the
  registration response in section 4 carries the hostname back, and the
  server cross-checks it against the agents plugin's known agent list.
  Agents present in one system but missing in the other are visible as
  a sync error in the UI. If the OPAMP server is a standalone tool, it
  reads the agent definitions from the same Thruk config
  (`<Component Thruk::Agents>`) or the inventory cache under
  `<var_path>/agents/`, so both deployments share one source.
- Reuse the agents plugin's `section` and manual `tags`. Server rules can add tags
  from inventory or reported attributes, for example `linux` from the agent OS.
  Read snippets from a Git checkout. For each desired set, read one commit.
  Select regular files from `sections/<section>/*.ini` and `tags/<tag>/*.ini`
  for the agent's section and matched tags. For example, an agent in `dmz`
  with tag `linux` receives snippets from `sections/dmz/` and `tags/linux/`.
  Treat section and tag names as single directory names. Do not follow symlinks.
  Send the basenames in the flat wire map. Their sorted order sets precedence
  across both directories (section 2). Record the commit with the desired set.
  When the selected Git revision, tags or rules change,
  recompute the full set from all matches. Include a shared snippet only once.
  Reject conflicting contents for the same filename. Push the new set when it
  changes, including an empty set when the last match disappears.
- Drift flagging: the agents plugin UI shows, next to the Naemon objects
  it already renders, whether the agent's effective config matches the
  pushed baseline. `RemoteConfigStatus` identifies the last set received and
  its apply result. Compare the OpAMP file manifest with the selected Git files.
  Compare the version check's effective hash with a known-good peer or baseline
  for the same settings, not with the server's remote config hash.

### Log access

The OPAMP server can view SNClient logs. It reuses the existing WEB
admin API; no new protocol surface and no new agent code are needed
beyond the small note below:

- `GET /api/v1/admin/log/file` returns the current log file. The server
  uses the same host, port and credentials the agents plugin already
  stores per agent (the `_AGENT_PASSWORD` / inventory endpoint from
  section 7.1). The server never writes log files to its own storage;
  it fetches on demand for the UI and support workflows.
- `POST /api/v1/admin/log/level` lets the server raise the log level
  temporarily for a debug session, optionally with a restore duration.
  The server must always prefer the timed form so the agent falls back
  to the configured level on its own.
- Limitation to note in the UI: the endpoint returns 404 when the agent
  logs to stdout/stderr instead of a file. The server shows "log file
  unavailable" and offers the log level endpoint as the fallback.
- Small agent-side addition: `GET /api/v1/admin/log/file?last=N`
  returns only the last N lines (default: the whole file). This keeps
  the UI fast on large log files. It is the only new code this feature
  needs, in `listen_web_admin.go`.

Streaming logs over the OPAMP connection (via `CustomMessage`) is
explicitly rejected: that capability is still in Development status in
the spec, and a log stream would add continuous traffic to the
management channel.

So the division is: **agents plugin** = inventory -> Naemon config and
grouping, **OPAMP server** = config delivery, registration, version
pinning, updates, fleet status and on-demand log access. SNClient side
changes: the `last=N` option in `listen_web_admin.go`, documented in
section 9.

## 8. Security

- Require HTTPS for the endpoint and registration URL. Use TLS for WebSocket upgrades.
- Remove credentials and query tokens from logs, including installer logs.
- The identity file is `0600`, never read by checks or exported.
- Accept only the OpAMP `Restart` command. Ignore unknown command types.
- Parse pushed files as INI. Check include directives against the attribute policy before resolving them.
- Always apply section 5 redaction before reporting or hashing the effective INI.
- Keep both URLs outside the remote allow list to prevent remote reassignment.
  Do not accept OpAMP connection redirects or follow cross-origin enrollment redirects.

## 9. Implementation Plan

Phase 1 (one PR set):

| Step | Files |
|------|-------|
| Config schema registry + load-time check | new `pkg/snclient/config_types.go`, `config.go`, `make docs` target |
| Local allow and deny lists for HTTP includes and OpAMP config | `pkg/snclient/config.go`, `packaging/snclient.ini`, config parser tests |
| Config hash and date, `check_snclient_version` | `snclient.go`, `check_snclient_version.go`, tests |
| OpAMPClient module (HTTP polling and WebSocket), registration, remote config | new `pkg/snclient/task_opamp.go`, `DefaultConfig` entry, `go.mod` (opamp-go SDK) |
| Restart, package offers and install status | `task_opamp.go`, `task_updates.go` |
| Installer inputs and INI merge | deb/rpm packaging, `packaging/windows/snclient.wxs`, `pkg/snclient/config.go` |
| Certificate renewal for the outbound client | extend `listen_web_admin.go` helpers into a shared function, new `pkg/snclient/cert_renew.go` |
| `last=N` option for `/api/v1/admin/log/file` | `listen_web_admin.go` |
| Docs | `docs/configuration/`, `docs/prometheus/` via `make docs` |

Phase 2:

- JSON remote config, if other OMD-managed agents (Alloy, OTel Collector)
  need it and the shared OMD server code already supports it.

Acceptance for phase 1: `make citest` green, plus a manual test against a
public reference OPAMP server, and against the OMD server prototype.
