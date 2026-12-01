# SWF Windows Updater — Integration Guide (cascade v1.8.4)

Audience: the SWF team building the **Windows updater agent**. You own the
agent's code (Windows service, installer, install/rollback mechanics). This
document is the complete protocol contract your agent must speak. The protocol
is small: five HTTP endpoints, two headers, JSON bodies.

## 1. Where SWF sits in the cascade

```
updates.mysoc.ai  →  mysoc updater (relay)  →  siemcore updater (relay)  →  SWF agent (leaf)
```

Your agent talks to **exactly one endpoint: the siemcore cascade updater's
relay port** on the SIEMCore server that the SWF machine already forwards logs
to. It never contacts `updates.mysoc.ai` or the mysoc platform — no internet
egress, no extra firewall rules beyond reaching the SIEMCore server.

- Base URL: `https://<siemcore-server-address>:18443` (the siemcore team
  confirms the address and port; `18443` is the kit default).
- Transport is **TLS-only as of relay 1.9.0** — plain HTTP connections are
  refused. There are two server-side trust modes; the siemcore operator tells
  you which one their host uses:
  - **Publicly trusted certificate (recommended, fleet default).** The relay
    serves the same publicly trusted `*.siemcore.ai` certificate the host's
    web UI on `:443` presents. Your agent validates it against the **Windows
    system trust store** with hostname + expiry checks — exactly like a
    browser, **no pinning and no CA file needed**. This is the target state
    for the whole SiemCore fleet.
  - **Self-signed + pin (fallback for internal/private names only).** When the
    relay cannot have a public certificate, it self-provisions a self-signed
    one; the operator gives you its `cert.pem` (from the relay's `relay-tls`
    directory) and your agent pins it as the sole trust root for this base URL.
  In **both** modes: never disable verification. Make the trust anchor a
  config value (system-trust vs. a pinned CA file) so an operator can migrate
  a host from self-signed to public trust — or rotate either — **without
  reinstalling your agent**. When a host switches from self-signed to a public
  certificate, the previously pinned `cert.pem` stops matching; drop the pin
  (switch that node to system trust) at the same maintenance window.
- Your node appears on the central dashboard automatically through the
  relay's fleet rollup — you do not register anywhere.

## 2. Identity and authentication

Three values, all decided by you at install time and persisted on the device:

| Value | Header / field | Rules |
|---|---|---|
| Instance ID | `instance_id` in every body | Stable and unique per machine, e.g. `swf-<customer>-<hostname>`. Never reuse across machines. |
| Device secret | `X-License-Key` header on **every** request | Self-generated at install (e.g. 32 random hex chars), stored on the device (DPAPI-protected recommended). The relay requires it non-empty; it is your device credential, not a license from us. |
| Relay token | `X-Relay-Token` header | **Issued by the relay** in the first heartbeat response (`relay_token` field, non-empty only on enrollment). Persist it and present it on every later request. Requests for your `instance_id` with a wrong token get `401`. |

Enrollment is trust-on-first-contact: the first heartbeat for a new
`instance_id` enrolls it and returns the token. If the relay restarts and
forgets you, the token you present is re-adopted — keep presenting it.

Credential lifecycle (confirmed):

- Tokens are static — no rotation, no expiry. The relay's child table is
  in-memory only.
- **Lost token / lost secret**: the device cannot recover by itself. Recovery
  is operator-driven: the siemcore operator restarts the relay service
  (`siemcore-cascade-updater`), which clears the in-memory bindings; the
  device's next heartbeat re-enrolls it (presenting whatever it has) and, if
  it presented no token, receives a fresh one.
- **On `401`**: do not retry-loop or invent credentials. Keep heartbeating at
  the normal 60 s cadence with what you have, and raise a local alert — a
  relay restart on the other side heals the mismatch without device-side
  action. Never wipe your stored token in response to a 401.

## 3. The five endpoints

All requests carry `Content-Type: application/json` plus the two headers above.
Errors are `{"error": "<message>"}` with a 4xx/5xx status.

### 3.1 Heartbeat — `POST /api/v1/heartbeat`

Send every **60 seconds**. The server derives liveness from this: silent for
5 minutes reads as offline on the dashboard.

```json
{
  "instance_id": "swf-acme-WS0042",
  "instance_type": "swf",
  "product_tier": "swf",
  "parent_instance_id": "<the siemcore updater's instance id, e.g. siemcore-testing-01>",
  "customer_id": "acme",
  "customer_name": "Acme Corp",
  "hostname": "WS0042",
  "updater_version": "<your agent's own version>",
  "products": [
    { "name": "swf", "version": "2.2.0", "channel": "stable", "status": "running" }
  ],
  "system": {
    "os": "windows",
    "arch": "amd64",
    "cpu_usage": 12.5,
    "memory_total": 17179869184,
    "memory_used": 9663676416,
    "disk_total": 511101108224,
    "disk_used": 214748364800,
    "uptime": 432000
  },
  "timestamp": "2026-08-20T04:30:00Z"
}
```

Response: `{"status":"ok","updates":[],"relay_token":"rt_…"}` —
`relay_token` is non-empty **only on first enrollment**; store it.

Telemetry rules (the dashboard renders only what was measured):

- If you collect host metrics, `memory_total` **must be > 0** — that is the
  marker that measurements are real. Bytes for memory/disk, percent 0–100 for
  `cpu_usage`, `uptime` in whole seconds since boot (host uptime, **not** your
  process uptime).
- If you don't collect metrics yet, send only `"os"` and `"arch"` and leave
  the rest at zero — the dashboard will show "Not reported" instead of fake
  0% readings.
- Omit `license` and `security` entirely. Leaf nodes are covered by the
  operator's platform license upstream; the dashboard knows this.
- After an install attempt, include it in the next heartbeat as
  `"last_update_attempt": {"from_version":"2.2.0","target_version":"2.3.0","success":true,"error":"","timestamp":"…"}`.

Delivery telemetry (optional, added cascade 1.15.0): attach a `telemetry`
object to your **own** product entry (matched by `name: "swf"`, not array
position) to make "is SWF actually sending logs?" visible on the dashboard:

```json
"products": [
  {
    "name": "swf", "version": "2.2.0", "channel": "stable", "status": "running",
    "telemetry": {
      "ready": true, "connection": "connected",
      "sent": 14820, "seen": 14821, "admitted": 14820,
      "delivery_eps_milli": 2500,
      "last_write_utc": "2026-08-20T04:29:58Z",
      "spool_events": 0, "spool_bytes": 0,
      "status_utc": "2026-08-20T04:29:59Z",
      "last_error": ""
    }
  }
]
```

Each field maps to a `status.ini` (`format_version = 2`) key on your side:

| Heartbeat field | `status.ini` v2 key |
|---|---|
| `ready` | `ready` |
| `connection` | `connection_state` |
| `sent` | `sent` |
| `seen` | `seen` |
| `admitted` | `admitted` |
| `delivery_eps_milli` | `delivery_rate_milli_eps` |
| `last_write_utc` | `last_socket_write` |
| `spool_events` | `queue_count` |
| `spool_bytes` | `spool_physical_bytes` |
| `status_utc` | `status_timestamp` |
| `last_error` | `last_error` |
| `target_endpoint` (1.16.0) | `target_endpoint` — configured `host:port` as dialled |
| `target_resolved_ip` (1.16.0) | `target_resolved_ip` — last DNS answer; empty if resolution failed or host is a literal IP |
| `target_tls` (1.16.0) | `target_tls` — bool; **omitted when false** |
| `target_sni` (1.16.0) | `target_sni` — TLS server name; omitted when TLS off / same as host |
| `last_connect_ok_utc` (1.16.0) | `last_connect_ok` — last successful connect (+ handshake); omitted if never |

The five `1.16.0` rows describe **where** SWF delivers so an operator can tell
"right collector, blocked by a firewall" from "wrong host:port" while the SOC
channel is dark. They are read-only diagnostics — the updates server cannot
change your destination and has no endpoint to do so. Full contract:
[Relay 1.16.0 Contract Addendum](RELAY-1.16.0-CONTRACT-ADDENDUM.md) (proposed
for your countersign).

Rules (full contract: [Relay 1.15.0 Contract Addendum](RELAY-1.15.0-CONTRACT-ADDENDUM.md)):

- Fail-open. Telemetry must never delay or fail a heartbeat.
- Omit the `telemetry` key **entirely** (never an empty object, never empty
  strings) when SWF is absent, its status file is missing/unparsable, or is not
  `format_version = 2`. Individual empty-string fields are omitted one by one;
  partial numeric data is fine. The whole object stays **< 1 KiB**.
- `sent` counts socket writes, **not** ingestion acknowledgements.
- `delivery_eps_milli` is events/sec × 1000 (integer transport of a fractional
  EPS). `last_write_utc` / `status_utc` are RFC 3339 UTC; the dashboard uses
  `status_utc` to tell "delivering" from "silent" even while `connected`.
- `last_error` is credential-redacted and length-bounded (**≤ 512 bytes**) on
  your side — no log content.
- Roll a cascade updater and updates server at 1.15.0+ before or with this so
  the object is not dropped by an older relay hop on the way up; **1.16.0+**
  for the five destination fields (an older hop drops just those, the counters
  still arrive).
- Omit timestamps you don't have rather than sending a zero/epoch value; do not
  infer "TLS off" on your side from anything — just omit `target_tls` when off.

### 3.2 Update check — `POST /api/v1/updates/swf/check`

Poll every 5–15 minutes (jittered). The relay forwards the check upstream
under its own credential and rewrites the download URL to itself.

```json
{
  "instance_id": "swf-acme-WS0042",
  "current_version": "2.2.0",
  "updater_version": "<your agent version>",
  "os": "windows",
  "arch": "amd64",
  "hostname": "WS0042",
  "channel": "stable"
}
```

`channel` is a fixed legacy wire field: always send `"stable"` and ignore it in
responses. It selects nothing. Which release you are offered is decided only by
your node's **update group** (ring: `alpha`, `beta`, `stable`, `production`),
which the server owns and reports back as `update_group`.

No update: `{"update_available":false,"current_version":"2.2.0","update_group":"stable"}`

Update offered:

```json
{
  "update_available": true,
  "latest_version": "2.3.0",
  "download_url": "/api/v1/releases/swf/2.3.0/download",
  "sha256": "<lowercase hex sha-256 of the artifact>",
  "signature": "<base64 ed25519 signature>",
  "release_notes": "…",
  "channel": "stable",
  "update_group": "stable"
}
```

`download_url` is relative to the relay base URL — download from the relay,
never from anywhere else.

### 3.3 Download — `GET /api/v1/releases/swf/{version}/download`

Headers as always. The relay serves the artifact from its verified
pull-through cache (fetching and verifying from its parent on first request,
so the first download of a new version can take longer). Response headers
repeat `X-Checksum-SHA256` and `X-Signature-Ed25519`.

### 3.4 Release metadata — `GET /api/v1/releases/swf/{version}`

Optional for a leaf — the check response (3.2) already carries checksum and
signature — but useful for re-verifying a previously downloaded artifact.

Guaranteed flat keys (relay ≥ 1.8.7 and the server itself):

```json
{
  "product": "swf",
  "version": "2.2.0.29",
  "checksum": "<lowercase hex sha-256>",
  "signature": "<base64 ed25519>",
  "size": 9945272
}
```

The payload is a **superset**: alongside the keys above, the upstream release
object's fields are also present (`product_name`, `artifact_size`, `channel`,
`release_notes`, `target_groups`, `manifest`, …) and more may be added over
time — parse leniently and ignore unknown keys.

History: relays running 1.8.4.x emitted only the upstream field names
(`product_name`/`artifact_size`, no flat `product`/`size`), which broke
agents built against this guide; 1.8.7 added the guaranteed flat keys at
every hop.

### 3.5 Install report — `POST /api/v1/updates/swf/report`

Send after **every** install attempt, success or failure. This is how
failures become visible on the central dashboard (via rollup).

```json
{
  "instance_id": "swf-acme-WS0042",
  "from_version": "2.2.0",
  "to_version": "2.3.0",
  "success": false,
  "error": "health check failed after service restart; rolled back"
}
```

## 4. Mandatory verification before install

Every release is signed by the updates server at publish time with ed25519.
**Verify the signature and the checksum before executing anything.** A relay
hop (or anyone on the network path) must not be able to substitute artifacts.

The signed message is this exact byte string (newline-separated, no trailing
newline):

```
mysoc-release-v1\n<product>\n<version>\n<lowercase hex sha-256>
```

For example, for product `swf` version `2.3.0`:
`"mysoc-release-v1\nswf\n2.3.0\nd22bd7fa…"`.

- Signature: base64, ed25519, from the `signature` field / `X-Signature-Ed25519` header.
- Public key (production, pin it in your agent's config — verify out-of-band
  with us, or fetch once from `https://updates.mysoc.ai/api/v1/signing-key`):

```
1f1aa11a80d6ac549a26bb25daac4798c42dd469138680e68f89832bd32e7f57
```

Order of operations: verify the signature over (product, version, checksum
**from the offer**) → download → compute SHA-256 of the downloaded bytes →
compare to the offered checksum → only then install. Reject and report on any
mismatch. .NET note: ed25519 is not in the BCL — use NSec or BouncyCastle.

The key is a raw 32-byte ed25519 public key, hex-encoded — no PEM/DER
wrapping. Test vector (a real production-signed release; must verify against
the pinned key above):

```
product:   updater-linux-amd64
version:   1.8.4.1
checksum:  d22bd7fa746d45f79fd1b5418015dacfb1bb63cdf75ed7f6fe71748bbab0f4bb
message:   "mysoc-release-v1\nupdater-linux-amd64\n1.8.4.1\nd22bd7fa746d45f79fd1b5418015dacfb1bb63cdf75ed7f6fe71748bbab0f4bb"
signature: A27Af3+U0jutLmEZz/mhV3FEW6c3BFex57X/N0JTlXoPivrXyiX2o/dLGqPJM4wjXCZ+JAvyU450wzp3Bfp/Ag==
```

Key rotation / revocation: manual and coordinated — there is no online
revocation. A new key is distributed out-of-band (config update at every
node), after which releases signed with the old key stop verifying. Design
your agent so the pinned key is a config value, not a compile-time constant.

## 5. Install behavior expected of your agent

The mechanics are yours (MSI, service swap, etc.), but the cascade expects:

1. **Staged install**: download and verify to a staging directory; never
   modify the live install before verification passes.
2. **Health check + rollback**: after swapping, verify SWF is functional; on
   failure roll back to the previous version. Either way, report (3.5) and
   include `last_update_attempt` in the next heartbeat.
3. **Simulate mode first**: ship a config flag that stops short of the actual
   install (download + verify + report only). Pilots run in simulate mode
   until the round-trip is proven — same policy the siemcore tier followed.
4. **Server-side kill switch**: the dashboard's per-instance Auto Update
   toggle gates offers upstream. SWF leaves enrolled through the cascade
   default to **OFF** — during the pilot we flip it on per node, deliberately.
   Your check simply returns `update_available:false` while it's off; no
   special handling needed.

## 6. Publishing SWF releases (your build → the fleet)

SWF owns its products end to end, **including its own updater**. You build,
sign off, version and publish each of them; the updates team builds only the
Linux cascade updaters (`updater-linux-*`) and runs the distribution plane
(signing, rings, relays, dashboard). Your products ride that plane like any
other:

| Product | What it is |
|---|---|
| `swf` | the Win Forwarder application |
| `updater-windows-amd64` | SWF's own Windows updater |
| `swf-setup-windows-amd64` | the generic setup package |

Each is versioned independently as `MAJOR.MINOR.PATCH.BUILD`.

**Rings are the only selector.** A release is offered to the nodes in the rings
(target groups) it is published to: `alpha` → `beta` → `stable` →
`production`. There is no channel to choose; never pass one.

1. **Upload to alpha only**, with the release-upload key in `UPDATES_API_KEY`:

   ```bash
   scripts/upload-release.sh --product swf --version 2.3.0.22 \
     --file ./dist/swf-2.3.0.22.zip --groups alpha --notes "what changed"
   ```

   `--groups` is mandatory: an upload without target groups reaches every ring,
   production included. The server signs the artifact at upload (§4); nothing
   is signed on a workstation.
2. **Prove it on alpha.** Turn Auto Update on for the pilot node (§5.4), run
   simulate mode first, then a real install, and watch the install report
   (§3.5) and `last_update_attempt` on the dashboard.
3. **Widen one ring at a time**, each after a soak on the previous ring and its
   own explicit approval. Send the complete new list:

   ```bash
   curl -X PUT https://updates.mysoc.ai/api/v1/releases/swf/2.3.0.22/target-groups \
     -H "X-API-Key: $UPDATES_API_KEY" -H 'Content-Type: application/json' \
     -d '{"target_groups": ["alpha", "beta"]}'
   ```

   Then add `stable`, then `production`. `{"target_groups": []}` withdraws it.

Releases are immutable: a product/version pair is uploaded once. Fix a mistake
with a new build number, never a re-upload. The cascade handles distribution:
mysoc and siemcore relays pull and verify each release hop by hop, and your
agents receive the offer from their local relay.

## 7. Pilot checklist (testing fleet)

1. Pick one Windows machine that can reach the pilot SIEMCore server
   (`siemcore-testing-01`'s host) on port `18443`.
2. Get from the siemcore team: the relay address, its relay CA file
   (`cert.pem`), and confirmation the port is reachable from that machine.
3. Configure your agent: `instance_id` (`swf-<customer>-<hostname>`),
   generated device secret, pinned signing key, simulate mode ON, and the
   confirmed pilot identity values:
   - `parent_instance_id`: `siemcore-testing-01`
   - `customer_id`: `siemcore-internal`
   - `customer_name`: `SiemCore Internal (Testing)`
4. Start it. Within ~2 minutes the node must appear on the dashboard under
   the customer, `reported_via` showing the cascade path. That round-trip is
   the pilot's success criterion.
5. We then publish a test SWF release and watch your agent check → verify →
   download → (simulated) install → report, end to end.

Quick smoke test from the Windows machine (curl.exe ships with Windows):

```bat
curl -s --cacert relay-ca.pem https://SIEMCORE-ADDRESS:18443/health
curl -s --cacert relay-ca.pem -X POST https://SIEMCORE-ADDRESS:18443/api/v1/heartbeat ^
  -H "Content-Type: application/json" -H "X-License-Key: <device-secret>" ^
  -d "{\"instance_id\":\"swf-pilot-test\",\"product_tier\":\"swf\",\"hostname\":\"%COMPUTERNAME%\"}"
```

(In **public-cert mode** — the fleet default — drop `--cacert relay-ca.pem`
entirely: `curl` validates against the system store just like `:443`. Only in
**self-signed mode** is `relay-ca.pem` the relay's `cert.pem` provided by the
siemcore team; a certificate error there means the relay regenerated its
material or you were given the wrong file — re-fetch it from the operator; do
not bypass it.)

The heartbeat reply's `relay_token` proves enrollment works; the node will
show on the dashboard within a heartbeat cycle. (Delete the test node from
the dashboard afterwards.)

## 8. Field notes and error semantics

Status codes on the child-facing endpoints (confirmed against the
implementation):

| Status | Meaning | Agent behavior |
|---|---|---|
| `401` | Missing `X-License-Key`, or relay-token mismatch for your `instance_id` | See §2 credential recovery. Keep normal cadence; never wipe stored credentials. |
| `404` | Unknown product/version (passed through from upstream) | Treat as "no such release". Log, don't retry the same version aggressively. |
| `409`, `429` | **Not emitted today** on child-facing endpoints | Future-proof: treat `429` as retryable with backoff and honor `Retry-After` if present; treat `409` as fatal for that operation. |
| `5xx` / network error | Relay restarting, upstream unreachable | Exponential backoff, resume normal cadence on recovery. The relay itself does the same toward its parent. |

Other confirmed limits and rules:

- Request body caps: 4 MB (heartbeat), 1 MB (check, report).
- Maximum artifact size: none fixed (server 1.22.0+; earlier servers capped
  uploads at 500 MB). Size an agent's download by the `Content-Length` header
  and its own free disk, and abort on a stalled or crawling transfer rather
  than on a fixed end-to-end deadline: a large artifact on a slow but steady
  link must be allowed to finish.
- No redirects are ever issued — configure your HTTP client to **not follow
  redirects** and treat one as an error.
- Install reports are idempotent — a duplicate report simply overwrites the
  last-attempt record; retrying a report after a network error is safe.
- Versions: four-part `MAJOR.MINOR.PATCH.BUILD` is fully supported — stored,
  displayed, and signed exactly as uploaded, and all four components
  participate in update comparison (server ≥ 1.8.5).
- Product and version strings: letters, digits, dots, dashes, underscores.
- Never skip signature verification because a previous attempt verified the
  same version.
- Transport: **TLS-only since relay 1.9.0** (the earlier pilot-only plain
  HTTP no longer exists). Base URL is `https://`; the relay speaks TLS 1.2+.
  Trust is anchored either in the **Windows system store** (public-cert mode,
  the fleet default — no CA file) or in a **pinned relay CA file** from config
  (self-signed fallback). Whichever mode a host uses, plan for the trust
  anchor to be **replaceable in your agent's config without reinstalling**:
  the operator may add hostnames/IPs to a self-signed cert (it regenerates),
  rotate a public cert, or migrate a host from self-signed to public trust.
- Your agent's own self-update rides the same protocol as product
  `updater-windows-amd64`, which SWF builds and publishes (§6), mirroring how
  the Linux updaters update themselves.
