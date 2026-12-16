# IEEE 829 Test Plan — Issue #363 (kubernaut-console): Exempt immutable Console assets from oauth2-proxy authentication

## 1. Scope

Issue kubernaut-console#363. The Console oauth2-proxy sidecar (pinned
`quay.io/oauth2-proxy/oauth2-proxy` v7.15.5 digest) fronted the static SPA
with no `--skip-auth-route` exemptions: every unauthenticated request,
including `/assets/*.css` and `/assets/*.js`, 302-redirected to the OIDC
login. A browser with an expired session cookie received the login
redirect in place of stylesheets and scripts, dropped them silently, and
rendered the Console broken with no error pointing at the cause.

This change:

1. **Authentication exemption**: `consoleOAuthArgs` adds
   `--skip-auth-route=^/assets/` and `--skip-auth-route=^/favicon\.ico$`.
   Content-hashed build artifacts are immutable public files carrying no
   session data. Both regexes are anchored; oauth2-proxy matches the
   percent-decoded path without query parameters and declines the
   exemption for ambiguous paths (traversal, repeated slashes, semicolons,
   backslashes), so the anchors cannot be abused to reach protected
   routes.
2. **Fallback leak closure**: nginx gains a `location ^~ /assets/ {`
   prefix match with `try_files $uri =404`. Without it, an unauthenticated
   extension-less probe under `/assets/` would skip auth at oauth2-proxy
   and hit the SPA fallback (`location / { try_files ... /index.html; }`),
   serving the SPA shell unauthenticated. The `^~` match outranks both the
   static-asset regex location and the SPA fallback, so missing files
   under `/assets/` return 404.
3. **Header parity on the now-public surface**: nginx stops inheriting
   server-level `add_header` directives once a location defines its own.
   Both locations that define `Cache-Control` and serve the exempted
   artifacts (`^~ /assets/` and the static-asset regex that serves
   `/favicon.ico`) repeat `X-Content-Type-Options "nosniff" always`.

`index.html`, `/runtime-config.js`, `/a2a/`, `/mcp`, `/.well-known/`, and
the console read API (`/api/v1/console/`) remain authentication-protected.
An operator bundle release and redeploy is required for the change to take
effect on deployed lanes; no redeploy was performed in scope.

## 2. Control objectives

| Objective | Business behavior | Evidence |
|---|---|---|
| FedRAMP/NIST AC-6 (least privilege) | The exemption covers only immutable, content-hashed static artifacts; every route carrying session, configuration, or API data stays behind authentication. | `UT-CD-363-001` (anchoring + protected-path negative scan); `IT-CL-363` |
| FedRAMP/NIST SC-7 (boundary protection) | The widened unauthenticated surface cannot reach protected routes: ambiguous-path traversal attempts are declined by oauth2-proxy, and nginx `^~ /assets/` 404s missing files instead of falling back to the SPA shell. | `UT-CN-363-002`; live probe evidence below |
| SOC 2 CC6.1 | Access restrictions are enforced at the trusted proxy boundary: the rendered proxy config carries only the two anchored exemptions, and unauthenticated `/index.html` and `/runtime-config.js` requests still redirect to the OIDC login (redirect behavior proven by the live probes, §5). | `IT-CL-363`; live probe evidence (§5) |
| OWASP ASVS v5.0.0 V2.2.1 (authentication coverage) | Static asset exemptions are anchored path regexes matched against the decoded path. The path-only form intentionally applies to all methods; both exempted paths are served by nginx as static files, so method scope carries no risk beyond the anchored paths. | `UT-CD-363-001`; `IT-CL-363` |
| OWASP ASVS v5.0.0 V14.4.4 / V3.3.1 (header hygiene on public responses) | Publicly served asset responses retain `X-Content-Type-Options: nosniff` despite nginx add_header inheritance rules. | `UT-CN-363-002` |
| SOC 2 CC6.3 (configuration reviewed and evidenced) | The rendered alpha-config plus legacy flags are accepted by the pinned oauth2-proxy version (`--config-test`), and the rendered nginx configuration parses (`nginx -t`). | Live probe evidence below |

These mappings are engineering objectives, not formal FedRAMP
authorization, SOC 2 attestation, or OWASP ASVS conformance claims.

## 3. Test pyramid

### Unit (`internal/resources/console_test.go`)

- `UT-CD-363-001`: the rendered oauth2-proxy container args contain both
  `--skip-auth-route` exemptions; every exemption is anchored at the path
  root and never covers `index.html`, `runtime-config`, `a2a`, `mcp`,
  `well-known`, `api`, or `oauth2` paths.
- `UT-CN-363-002`: the rendered `server.conf` contains the
  `location ^~ /assets/` block; slicing that exact block shows
  `try_files $uri =404`, no `/index.html` fallback, and a repeated
  `nosniff` header. The static-asset regex location serving the exempted
  favicon also repeats `nosniff`.

### Integration (`internal/controller/kubernaut_lifecycle_test.go`, envtest)

- `IT-CL-363`: reconciling an enabled Console CR renders the Deployment
  with both `--skip-auth-route` args (wiring proof through
  `KubernautReconciler`), with a partial protected-path scan
  (`runtime-config`, `index.html`) re-asserted on the live object; the full
  protected-path scan lives in `UT-CD-363-001`.

### E2E / qualification

- The opt-in Kind qualification lane (`test/e2e/kind`) asserts
  unauthenticated denial on `/`, `/a2a/access`, MCP, and the console API;
  those routes remain protected by this change. No qualification flow
  references `/assets/` or the favicon, so no e2e change was required.

## 4. Design notes

- **Why `--skip-auth-route` and not alpha-config**: the alpha-config
  `Upstream` schema has no skip-auth-routes field in v7.15.5; the legacy
  Options flag is explicitly permitted alongside `--alpha-config` (it is
  absent from the removed-options list) and `--config-test` on the pinned
  digest accepts the combination.
- **Why `^~` and `try_files $uri =404`**: oauth2-proxy exempts before
  nginx routes; without a dedicated location, the SPA fallback would serve
  `index.html` for extension-less `/assets/` probes. The `^~` prefix match
  suppresses regex evaluation in nginx, guaranteeing the 404.
- **Throttling**: the exempted locations sit behind no `limit_req`; static
  serving has no upstream or session cost. Accepted deliberately.
- **Favicon**: `^/favicon\.ico$` is fully anchored; nginx serves it via the
  static-asset regex location with `try_files $uri =404`, so it cannot
  route anywhere sensitive. Query strings cannot defeat the `$` anchor
  because oauth2-proxy matches the path only.

## 5. Live probe evidence (development environment, pinned digest)

Empirically validated against the pinned oauth2-proxy v7.15.5 image with
a development OIDC discovery stub and a live nginx:

- `--config-test` accepts `--alpha-config` plus both `--skip-auth-route`
  flags ("configuration is valid").
- `/assets/app.css`, `/assets/app.js`, `/favicon.ico` reach the upstream
  (no 302); `/index.html`, `/runtime-config.js` still 302 to the login.
- Traversal and ambiguity probes stay protected (302):
  `/assets/../../etc/passwd`, `/assets/..%2Findex.html`,
  `/assets/%2e%2e/index.html`, `/assets//index.html`,
  `/assets;x/index.html`, `/ASSETS/app.css`, `/assets-sub/app.css`.
- Rendered `http.conf` + `server.conf` pass `nginx -t`; a live nginx run
  serves a real asset 200 and missing `/assets/` files 404.

## 6. Exit criteria

- `go build ./...`, `golangci-lint run` (0 issues), `make test-unit`,
  `make test-integration` green (controller coverage ≥ 78%).
- `make manifests generate` produces no diff (no CRD change).
- All `#363` UT/IT specs pass; Console auth regression specs pass.
