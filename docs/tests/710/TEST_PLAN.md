# IEEE 829 Test Plan — Issue #710: Proxy the browser-safe abandonment-cancellation route in the rendered Console NGINX ConfigMap

## 1. Scope

Issue #710 adds the `location ^~ /api/v1/console/investigations/` block to
the operator-rendered Console NGINX ConfigMap (`server.conf`), mirroring the
authenticated-proxy pattern already used by the `/a2a/`, `/mcp`, and
`^~ /api/v1/console/` locations (#638). The console (kubernaut-console#348,
ADR-013) sends a body-less keepalive
`POST /api/v1/console/investigations/{rr_id}/cancel` on `pagehide`,
same-origin behind oauth2-proxy; the upstream route is POST-only with a
closed empty query set and its own bounded write deadline (kubernaut#2370 /
PR #2785, `pkg/apifrontend/handler/console_investigationcancel.go`).

Without this location, chart deployments lose the cancellation: today the
POST is denied by the read location's `limit_except GET { deny all; }`
boundary (403 at nginx; the issue's SPA-fallback/405 description is the
same failure from before #638 landed), and the session waits for KA
inactivity reclamation — the up-to-30-minute dead-session window
kubernaut#2370 was built to close.

1. **Routing**: `^~ /api/v1/console/investigations/` is a longer prefix
   than the read location's `^~ /api/v1/console/`, so nginx's longest-prefix
   match selects it regardless of declaration order, and `^~` suppresses
   the static-asset regex for rr_ids that look like filenames
   (e.g. `.../rr.foo.js/cancel`).
2. **POST-only boundary**: `limit_except POST { deny all; }` mirrors AF's
   Go 1.22 method-pattern registration, which answers every other method
   with 405 before the handler runs.
3. **Token hygiene (#668 parity)**: `Authorization` is rewritten from the
   OAuth2 Proxy-injected `X-Forwarded-Access-Token` only; the raw token and
   the client-forgeable `X-Forwarded-User` / `X-Forwarded-Email` are cleared
   toward AF.
4. **Bounded timeout and rate limit**: `proxy_read_timeout 30s;` and
   `limit_req zone=api burst=20 nodelay;` match the console repo's
   standalone deploy copies (kubernaut-console#348).
5. **Rollout**: the rendered change follows the ordinary ConfigMap-hash
   roll (`deployConfigMaps` subPath roll mechanism, #638), proven by the
   extended drift IT.

No CRD, RBAC, webhook, or new resource-builder changes.

## 2. Control objectives

| Objective | Business behavior | Evidence |
|---|---|---|
| FedRAMP/NIST AC-3 (access enforcement) | The cancellation boundary is POST-only at the proxy boundary; every other method is denied before AF. | `UT-CN-710-002`; `IT-CN-638-001` (extended); `E2E-CN-710-HTTP-001` |
| FedRAMP/NIST AC-6 (least privilege) | The raw session token is not forwarded to AF in a second header; identity forwarding uses only the OAuth2 Proxy session token. | `UT-CN-668-004`; `IT-CN-638-001` (extended); `E2E-CN-710-HTTP-001` |
| SOC 2 CC6.1 | The proxy boundary enforces the trusted identity transport and denies unauthenticated access before AF. | `UT-CN-668-004`; `E2E-CN-710-HTTP-001` |
| SOC 2 CC6.3 | Configured access restrictions (POST-only methods, rate limit, bounded read timeout, TLS-verified upstream) are reviewed and evidenced. | `UT-CN-710-001`–`005`; `IT-CN-638-001` (extended) |
| OWASP ASVS v5.0.0 V4.1.1 / V4.2.1 (access control) | Route-level access decisions happen at the trusted proxy/AF layer, not the browser; requests without a valid session never reach AF. | `E2E-CN-710-HTTP-001` |
| OWASP ASVS v5.0.0 V14.4.4 (transport) | Upstream connections stay HTTPS with certificate verification inherited from the server level. | `UT-CN-710-004` |
| FedRAMP/NIST CM-6 / SOC 2 CC6.8 (configuration) | A drifted nginx ConfigMap is repaired and rolled to the running Console pod. | `IT-CN-638-001` (extended drift case) |

These mappings are engineering objectives, not formal FedRAMP authorization,
SOC 2 attestation, or OWASP ASVS conformance claims.

## 3. Test pyramid

### Unit (`internal/resources/console_test.go`)

- `UT-CN-710-001 [AC-3, AC-6, CC6.1; ASVS v5.0.0-V4.1.1]` — the
  investigations location proxies to the AF upstream with a bare
  `proxy_pass` (full request path preserved) and never falls through to the
  SPA (`try_files` absent).
- `UT-CN-710-002 [AC-3, CC6.3; ASVS v5.0.0-V4.1.1]` — `limit_except POST
  { deny all; }`.
- `UT-CN-710-003 [SI-4, CC6.1]` — `limit_req zone=api burst=20 nodelay;`
  and `proxy_read_timeout 30s;`.
- `UT-CN-710-004 [SC-8; ASVS v5.0.0-V14.4.4]` — inherits server-level
  `proxy_ssl_verify on` (no local override).
- `UT-CN-710-005 [AC-3, CC6.3]` (negative) — the read location stays
  GET/HEAD-only and the two markers extract distinct blocks
  (longest-prefix precedence).
- `UT-CN-668-004 [AC-6, CC6.1]` (in the #668 hygiene Context) — the
  cancellation location rewrites `Authorization` from the OAuth2 Proxy
  token and clears the raw token and forged identity headers toward AF.

All assertions are scoped to the extracted
`location ^~ /api/v1/console/investigations/` block via
`nginxLocationBlock` (block-scoped, not whole-file, because the read
location already carries `limit_except GET` and `/mcp` already carries
`proxy_read_timeout 30s;`).

### Integration (`internal/controller/kubernaut_lifecycle_test.go`)

`IT-CN-638-001` is extended (spec text now covering #710):

- On reconcile-to-Running the rendered `server.conf` contains the
  investigations location with the AF `proxy_pass`, the trusted-token
  `Authorization` rewrite, the POST-only boundary, the bounded read
  timeout, and no `try_files`.
- The #668 hygiene-clear loop now includes the investigations marker.
- Drift: both location markers are tampered with; re-reconciliation
  restores both and rolls the subPath-mounted Console pod.

### Qualification (opt-in Kind lane, `test/e2e/kind/qualification_test.go`)

`E2E-CN-710-HTTP-001 [AC-3, AC-6, CC6.1; ASVS V4.1.1/V4.2.1]` proves the
business-level journey end to end against the real AF:

- An authenticated body-less POST to
  `/api/v1/console/investigations/qualification-probe-rr/cancel` with
  forged identity headers is answered by AF's own handler (JSON status —
  200 idempotent, 403 RBAC, or 404 problem detail — never the SPA index
  and never nginx's 405/403), with no forged value or credential
  reflected.
- A GET to the same path is denied with 403 by nginx's own boundary
  (non-JSON error page), proving `limit_except POST`.
- An unauthenticated POST is denied by OAuth2 Proxy before AF.

## 4. Out of scope

- AF-side cancellation semantics (kubernaut#2370): delegated unchanged to
  KA's `kubernaut_investigate action=cancel` handler; not exercised beyond
  AF's own response status.
- The console's pagehide beacon itself (kubernaut-console#348, already
  merged and covered by the console repo's tests).
- Network-level access to the Console NGINX listener: NGINX trusts the
  `X-Forwarded-Access-Token` that oauth2-proxy injects, and does not itself
  verify the request traversed the sidecar; AF remains the authoritative
  token validator and authorizer on every AF-proxied location (`/a2a/`,
  `/mcp`, the read API, and this route alike — merge-base parity). Console
  ingress/network policy is an administrator concern
  (ADR-PLATFORM-003).
- E2E on a live OCP cluster (`test/e2e`): the opt-in Kind qualification
  lane provides the proxy-level evidence; full OCP qualification belongs to
  upstream/release validation.
