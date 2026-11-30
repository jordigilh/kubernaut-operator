# ISSUE-571: Ambient CA Exception Register — Threat-Model Documentation

**Issue**: [kubernaut-operator#571](https://github.com/jordigilh/kubernaut-operator/issues/571)
**Status**: Approved exception lane (post-spike, 2026-11-24; E-3 eliminated
and register reconciled 2026-11-29)
**Unblock trackers**: [kubernaut#2548](https://github.com/jordigilh/kubernaut/issues/2548)
(contract guardrails, landed), [kubernaut#2540](https://github.com/jordigilh/kubernaut/issues/2540)
(FMC scoped MCP Gateway trust, landed — closed E-3),
[kubernaut#2736](https://github.com/jordigilh/kubernaut/issues/2736)
(E-2, low priority), [oauth2-proxy#3621](https://github.com/oauth2-proxy/oauth2-proxy/issues/3621) (E-1, third-party — outside our control)
**Related**: `DD-TLS-001` (upstream no-write ambient CA trust injection), `BR-SECURITY-2545`, operator issue #404

## Purpose

Issue #571 requires that no long-running production operand container holds a
writable directory solely for ambient CA injection, `SSL_CERT_FILE`,
`SSL_CERT_DIR`, or TLS/SSL certificate assembly. The 11 core operand
Deployments were migrated to the upstream runtime ambient-CA contract
(`5931441`, `UT-TLS-2545-OP-001/002`). The former FleetMetadataCache
exception (E-3) was **eliminated** after upstream kubernaut#2540 delivered
the scoped `mcpGateway.tlsCaFile` trust lane (see the elimination record
below). Two rendering paths remain on the
legacy pattern because their elimination is **blocked on upstream runtime
changes** — an operator-only workaround would bypass upstream TLS semantics,
which issue #571 explicitly forbids. Separately, the chart's development
certificate bootstrap hook Job stages generated CA material in a writable
`/tmp` by design (development-mode only, never a production operand). This
register documents each retained exception under the issue's own escape hatch:

> "If an init-only certificate operation remains unavoidable, it must be
> isolated from the main container, bounded/memory-backed where appropriate,
> read-only to the main container, and documented as an approved
> threat-model exception."

Every exception below holds that shape — E-4 differs from E-1/E-2 in that
no long-running container exists at all. Contract tests
(`UT-TLS-571-001..004` and the corpus-wide `UT-TLS-571-006`,
`internal/resources/ambient_ca_2545_test.go`),
`UT-TLS-571-005` on the rendered chart (`test/helm/chart_test.go`), the
FMC reconciliation IT (`IT-TLS-571-OP-001`), and the
Console lifecycle integration test enforce it.

## Exception register

### E-1 — Console oauth2-proxy backend-logout CA bundle

**Location**: `internal/resources/console.go` (`consoleLogoutTLSSettings`,
`consoleLogoutCAInitContainer`, `consoleDeploymentVolumes`), rendered when
`spec.console.auth.providerLogoutURL` is set.

**Why it exists**: the pinned oauth2-proxy image's `backendLogout` performs a
bare `http.Get` that ignores the provider `CAFiles` configuration (documented
in operator issue #483). Ambient `SSL_CERT_FILE` pointing at a merged
system+provider bundle is the only mechanism that keeps provider logout
certificate-verified against self-signed IdP CAs without changing the image.

**Exception shape**: `build-ca-bundle` runs only as an init container; the
`combined-ca` staging volume is **memory-backed and bounded**
(`emptyDir.medium: Memory`, `sizeLimit: 1Mi`); the oauth2-proxy container
mounts it **read-only**.

**Unblock condition**: upstream oauth2-proxy fix routing backend logout
through the provider's CA-configured client, followed by a pinned-image
upgrade to the release containing it — tracked as
[oauth2-proxy#3621](https://github.com/oauth2-proxy/oauth2-proxy/issues/3621).
Verified 2026-11-24: no released version does this — `backendLogout` still
uses a bare `http.Get` on master (ahead of v7.15.6), and v7.15.0's #3352 only
fixed logout/session ordering, not the TLS client. Until then,
`SSL_CERT_FILE` against the merged bundle is the only certificate-verified
backend-logout path for self-signed IdPs. On adoption, drop the init
container, the `combined-ca` volume, and the `SSL_CERT_FILE` env from
`consoleOAuth2ProxyContainer`.

### E-2 — WorkflowExecution AAP CA merge

**Location**: `internal/resources/deployments.go`
(`WorkflowExecutionDeployment`), rendered when
`spec.workflowExecution.ansible.caCertSecretRef` is set.

**Why it exists**: upstream `sharedtls.DefaultBaseTransport()` — the AWX/AAP
client's trust path (upstream issue #902) — trusts only the single
`TLS_CA_FILE` bundle and ignores `SSL_CERT_DIR`. The inter-service CA and the
AAP CA must therefore be merged into one file before the process starts.

**Exception shape**: `build-ca-bundle` runs only as an init container; the
`combined-ca` staging volume is **memory-backed and bounded**
(`emptyDir.medium: Memory`, `sizeLimit: 1Mi` — the staged payload is the
selected inter-service CA, ~2-5KiB across TLS source modes, plus the
admin-supplied AAP CA, kilobyte-scale PEM material, leaving ~100x headroom;
a pathologically oversized admin bundle fails closed and observably when
the init container cannot write to the full tmpfs); the long-running
container
mounts it **read-only**; no static `SSL_CERT_FILE`/`SSL_CERT_DIR` env is
declared (the `tlsCaFile` config field flows through the runtime adapter per
`DD-TLS-001`).

**Unblock condition**: an upstream `AnsibleConfig`-scoped AAP CA field (or a
`DefaultBaseTransport` that consumes a multi-CA directory). Status verified
2026-11-29: upstream kubernaut#2548 (PR #2721) delivered the TLS
writable-directory **contract guardrails only** — the detector and source
guards — not this runtime change; `sharedtls.DefaultBaseTransport()` still
trusts only the single `TLS_CA_FILE` file and `AnsibleConfig` carries no
AAP-scoped CA field. Tracked upstream as
[kubernaut#2736](https://github.com/jordigilh/kubernaut/issues/2736)
(low priority: the ansible/AAP execution lane does not work for fleet
scenarios today, so this gap blocks no current qualification). On adoption,
replace the merge with a read-only projected volume holding both CA files.

### E-3 — FleetMetadataCache static `SSL_CERT_FILE` (ELIMINATED)

**Status**: eliminated 2026-11-29; no longer an exception.

**Location (former)**: `internal/resources/fleetmetadatacache.go`
(`FleetMetadataCacheDeployment` env).

**Why it existed**: upstream `cmd/fleetmetadatacache` never called
`sharedtls.InjectAmbientCACerts`; its MCP Gateway session transport read no
explicit CA field, so a static `SSL_CERT_FILE` pointing at the read-only
inter-service CA file was the only private-CA trust path.

**How it was eliminated**: upstream
[kubernaut#2540](https://github.com/jordigilh/kubernaut/issues/2540)
(merged 2026-10-20) delivered the scoped MCP Gateway trust lane —
`FleetConfig.MCPGateway.TLSCAFile` (`mcpGateway.tlsCAFile`) consumed by
`mcpclient.WithMCPGatewayTLSCAFile` as a reloadable CA-aware transport that
fails closed on an unreadable or invalid CA file. The lane is present in the
operator's pinned go.mod revision (`v1.6.0-rc9.0.20261124…-5c9e9b274f3a`)
and in the deployed rc29 FMC image (digest `a59fa06e…`, pinned 2026-10-29,
post-merge). The operator already rendered `mcpGateway.tlsCAFile` defaulting
to the read-only inter-service CA file, making the env var redundant: the
Deployment now declares no ambient trust env at all, and FMC holds the same
runtime-adapter contract as the 11 core Deployments.

**Deliberate behavior change (system-trust lane)**: previously the env var
was set to the inter-service CA regardless of the CR's trust source, so a CR
selecting `source: system` while the gateway served an inter-service-CA
certificate verified by accident. Now `source: system` omits
`mcpGateway.tlsCAFile` and the session transport uses Go system roots —
the admin's trust choice is honored exactly. CRs mixing `source: system`
with a private-CA gateway endpoint will fail TLS verification, which is the
correct fail-closed semantics.

**Enforcement**: `UT-TLS-571-003` (revised) asserts no ambient env and no
writable volume on FMC, plus the rendered `mcpGateway.tlsCAFile`;
`IT-TLS-571-OP-001` asserts the same on the reconciled Deployment and
ConfigMap through envtest.

### E-4 — Chart development certificate bootstrap Job

**Location**: `charts/kubernaut-operator/templates/certificates/development-bootstrap-job.yaml`
(`kubernaut-operator-cert-bootstrap`), rendered only when
`webhook.tls.mode=development` (the chart default for non-production
installs); the operator's OLM bundle renders no certificate Job at all.

**Why it exists**: development mode bootstraps the webhook serving CA and
certificate because no cluster CA infrastructure (cert-manager, OpenShift
service CA, or an administrator-supplied Secret) is in play. The pre-install
hook Job generates the material with `openssl` in a `mktemp -d /tmp/...`
workspace, publishes it to the `kubernaut-operator-webhook-cert` Secret, and
is deleted on completion (`helm.sh/hook-delete-policy`), so no consumer
container ever mounts the staging directory. Unlike E-1–E-3 this path is not
upstream-blocked; it is the chart's sanctioned development-only certificate
provisioning, explicitly classified per #571's boundary rather than silently
treated as a production-operand exception.

**Exception shape**: the ephemeral hook Job's sole container keeps
`readOnlyRootFilesystem: true`; its only writable path is the
`cert-bootstrap-tmp` volume at `/tmp`, which is **memory-backed and
bounded** (`emptyDir.medium: Memory`, `sizeLimit: 1Mi`) — the shape the
upstream rendered-bundle gate (kubernaut#2548, PR kubernaut#2721,
`UT-TLS-2548-009`) requires for init-only `kind: Job` certificate staging.
The `sizeLimit` is a **tmpfs volume capacity limit**: kubelet passes it to
the mount as `size=`, so the kernel caps the staging directory at 1Mi.
The E-1/E-2 register bound (`ambientCAStagingSizeLimit`) was reconciled to
the same agreed 1Mi value (PR history: #689 originally set 16Mi sized for
merged CA bundles of unknown count; the #690 review settled 1Mi as the
agreed number, and the largest E-1 payload — Console's merged UBI system
bundle plus provider CA, ~250KiB — keeps ~4x headroom within it). For both
E-4 and E-1/E-2 the bound
bounds the volume only, not total container memory (these containers set
no memory limit, so process RAM is not capped: it may consume available
node memory, with kubelet eviction and OOM handling responding to node
pressure rather than imposing a bound). For E-1/E-2, exceeding the bound
surfaces as the `build-ca-bundle` init container failing on a full tmpfs
(pod CrashLoop), an observable fail-closed failure mode. The enforced
anti-persistence contract is `medium: Memory`: it removes disk-backed
*staging* of the generated material — the container's writable layer and
node disk are never used as a scratch location (except on
a swap-enabled node without effective tmpfs `noswap` support, where tmpfs
pages may be swapped to persistent storage; clusters are expected to run
with swap disabled, the Kubernetes default). It does not mean the material
never touches any persistent store by design: the Job publishes `tls.key`
to the `kubernaut-operator-webhook-cert` Secret, which Kubernetes persists
in etcd like any Secret — that publication is the Job's purpose and is
outside this exception's staging scope.

**Unblock condition**: none tracked upstream. Remove this exception when the
chart stops bootstrapping development certificates (for example if the
development TLS mode is retired in favor of cert-manager/service-CA
everywhere).

## Non-TLS writable storage (classified, not exceptions)

The following writable paths remain by business purpose and are **out of
scope** for #571 per the issue's own boundary:

| Path | Component | Purpose |
|---|---|---|
| `/tmp` (`tmp` emptyDir) | DataStorage | generic scratch for the Go runtime; not TLS-specific |
| `/data` (`data` emptyDir) | DataStorage | data volume with independent business purpose |
| `nginx-tmp` | Console nginx | nginx runtime scratch (client bodies, proxy temp) |
| Notification file output, workflow execution scratch | per upstream | independently justified upstream storage |

## Control mapping

| Control | How this register satisfies it |
|---|---|
| FedRAMP AC-6 / CM-7 | Retained writable locations are minimized to memory-backed, init-only, read-only-to-workload staging; every exception is enumerated and test-enforced |
| FedRAMP SC-8 / SC-13 | No trust path is silently downgraded: certificate verification against private CAs is preserved in all four exceptions; development CA material is never staged on disk (memory-only staging, assuming the cluster default of disabled swap or effective tmpfs `noswap` support; the published webhook Secret persisting in etcd is the Job's purpose, not a staging path) |
| SOC 2 CC7.2 | The exception inventory plus contract tests give auditable evidence of the deployment boundary |
| OWASP ASVS V15.2.5 (V14/15 deployment boundaries) | No long-running container can persist staged TLS material to disk; staging is tmpfs-only and read-only after assembly |

## Enforcement

- `UT-TLS-571-001..004` — `internal/resources/ambient_ca_2545_test.go`
  (001/002: E-2/E-1 exception shapes; 003 revised: FMC holds the
  runtime-adapter contract with no ambient env and no writable volume plus
  the rendered `mcpGateway.tlsCAFile`; 004: no disk-backed combined-ca)
- `UT-TLS-571-006` — `internal/resources/ambient_ca_2545_test.go`
  (corpus-wide operand-side mirror of the upstream #2548 contract: every
  operand Deployment builder — including the Console default and
  logout-URL variants and the WFE AAP-CA path — declares no static
  `SSL_CERT_FILE`/`SSL_CERT_DIR`/`TLS_CA_FILE` env outside the E-1
  allowlist, and mounts CA/TLS material read-only from
  secret/configMap/projected backing outside the E-1/E-2 combined-ca
  exception lane)
- `UT-TLS-571-005` — `test/helm/chart_test.go` (rendered chart: bootstrap
  Job staging volume is memory-backed, 1Mi-bounded, container root stays
  read-only)
- `IT-TLS-571-OP-001` — `internal/controller/fleetmetadatacache_test.go`
  (envtest: the reconciled FMC Deployment carries no ambient trust env and
  the ConfigMap renders the scoped `mcpGateway.tlsCAFile`)
- Console lifecycle IT — `internal/controller/kubernaut_lifecycle_test.go`
  (memory-backed combined-ca assertion on the reconciled Deployment)
- `UT-TLS-2545-OP-001/002` — the 11 migrated Deployments remain on the
  runtime ambient-CA contract (regression guard for this register's scope)
