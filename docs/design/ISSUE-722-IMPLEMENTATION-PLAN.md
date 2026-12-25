# Issue #722 — Implementation Plan: stamp AuthWebhook caBundle ownership when bundles already match the Secret ca.crt

Status: approved (owner decision 2026-12-24, approach "stamp on exact match").
Follow-up to #701 (`docs/design/ISSUE-514-OWNERSHIP-CONTRACT.md` lineage; BR-TLS-2759 series).

## Problem

`bootstrapWebhookCABundles` (`internal/controller/kubernaut_controller.go:4065`) returns nil
when every `clientConfig.caBundle` is non-empty and the `kubernaut.ai/authwebhook-cabundle-entries`
annotation is absent. A configuration whose entries already byte-equal the verified
`authwebhook-tls` Secret `ca.crt` but were written by another writer (administrator, cainjector,
pre-#2764 kubernaut E2E harness) therefore never receives the
`kubernaut.ai/authwebhook-cabundle-revision` / `-entries` stamps. The kubernaut harness gate
(`WaitForOperatorAuthWebhookCAConvergence`) requires the revision annotation as proof of operator
authorship and times out on this state.

## Decision

Stamp the ownership annotations **without rewriting bundle bytes** when:

- the entries annotation is empty (nothing is claimed as managed), and
- **every** entry's `caBundle` byte-equals the verified Secret `ca.crt` (`bytes.Equal`), and
- the configuration is ready (implied by the byte match).

Eligibility is evaluated **per configuration**, and the attribution pass runs both on the
retained-state fast path and after the regular refresh pass, so a stamp write that fails
mid-pair converges the stranded half on retry (the joint gate would otherwise make the
half-stamped state permanent — adversarial review finding, 2026-12-25).

### Rotation-authority transfer in cert-manager mode (intended)

In cert-manager provisioning mode, cainjector writes entries that byte-equal the verified
bundle by construction, so the stamp claims them and the operator becomes the rotation
authority on the next ca.crt rotation. This is intended: the issue enumerates cainjector
among the foreign writers of the retained state, and the harness gate requires the
attribution regardless of writer. The operator's rotation writes preserve cainjector's
material via `AuthWebhookCABundleOverlap`, and a cainjector rewrite after an operator
rotation simply re-triggers convergence on the next reconcile.

Rationale: byte-equality with the verified bundle is indistinguishable from operator-written
material, and a later rotation keeps such entries in sync, so claiming them is safe. Entries that
merely contain the bundle (foreign multi-CA material) or differ from it stay unattributed —
preserving #701's never-overwrite and never-claim-foreign contracts (UT-TLS-2759-002/-009 keep
passing: their foreign bytes never equal the verified bundle).

Rejected alternatives: document-only (leaves the harness gate permanently failing on retained
clusters, blocks the v1.6 backwards-compatibility path); partial-entry stamping (claims a subset
the gate still treats as unconverged).

## Design

- The early-return branch in `bootstrapWebhookCABundles` delegates to a new
  `stampMatchingAuthWebhookCABundles` method instead of returning nil.
- The stamp path re-reads the verified bundle via `authWebhookBootstrapBundle` and re-runs
  `checkResourceOwnership` per configuration (the bootstrap writes trust material, so it
  re-authorizes on its own — same defense-in-depth comment applies).
- Bundle read failure on this path is **not** a new failure mode: the readiness validation
  elsewhere fails closed on unusable secrets; the stamp path logs and returns nil (attribution
  is impossible without a verified bundle, and the pre-existing behavior for this state was nil).
- Mutating and validating configurations are stamped independently so a partial write failure
  leaves the successful half observable (mirrors the bootstrap's per-config convergence).
- A structured log entry records each stamp (kind, name, revision, generation, resourceVersion).
  No new Event reason: `ReasonTLSWebhookCABundleBootstrapped` claims entries were bootstrapped or
  rotated, which a stamp-without-rewrite is not.

## Wiring manifest

| Component | Production entry point | Wiring code location | IT test ID |
|-----------|----------------------|---------------------|-----------|
| `stampMatchingAuthWebhookCABundles` | `bootstrapWebhookCABundles` early-return branch | `internal/controller/kubernaut_controller.go` (`validateTLSWebhookReadiness` callers at :4033/:4042) | IT-TLS-2759-002 |

No CRD, RBAC, webhook-configuration, or OLM bundle changes.

## TDD plan

RED (unit, `internal/controller/webhook_cabundle_bootstrap_test.go`):

| Cell | Named defect caught |
|------|-------------------|
| UT-TLS-2759-016 | ready + unmanaged + all entries == verified ca.crt: stamps revision+entries, bytes untouched; second pass writes nothing (idempotence via update-count interceptor) |
| UT-TLS-2759-017 | ready + unmanaged + entries differ (valid foreign CA): no stamp, no update — never claim foreign material |
| UT-TLS-2759-018 | mixed equal/unequal entries: no stamp — partial claims forbidden |
| UT-TLS-2759-019 | verified bundle unreadable on the stamp path: returns nil, no new failure mode |
| UT-TLS-2759-020 | foreign revision annotation present (entries empty) + all entries equal: stamp corrected |
| UT-TLS-2759-021 | foreign-owned configuration in the retained state: the stamp pass's own ownership gate refuses before any write |
| UT-TLS-2759-022 | stamp write fails mid-pair: the stranded half converges on retry (per-configuration eligibility) |
| UT-TLS-2759-023 | mutating stamp write fault surfaces with the stamp error wrap |
| UT-TLS-2759-024 | empty webhook list: never claimed (both configuration kinds) |

RED (integration): IT-TLS-2759-002 — pre-existing configuration with harness-written ca.crt
bytes and no annotations is attributed through the production reconcile path.

GREEN: minimal implementation in `internal/controller/kubernaut_controller.go` only.
REFACTOR: behavior-identical cleanup under green tests; run `go build ./...`, lint,
`make test`, `make manifests generate` (no CRD change expected → no diff).

## Risk

Low. Reachability per the issue is an unsupported retained-cluster path; the change only adds
attribution metadata on a state that today results in a no-op. Regression risk is confined to
the early-return branch, which currently always returns nil.

## Accepted residuals (CodeRabbit architecture review, 2026-12-25)

1. **Dual rotation authority in cert-manager provisioning mode.** The stamp claims
   cainjector-injected entries that byte-equal the verified bundle. A skip-inject-ca-from
   discriminator was rejected: cainjector injects from the same `authwebhook-tls` Secret, so the
   bundles agree by construction, and refusing to stamp them would re-break the harness gate in
   the primary cert-manager E2E mode — the exact state #722 exists to fix. A persistent
   cainjector/operator write war would require cainjector to inject material differing from the
   Secret's own ca.crt, in which case the exact-match predicate declines the entries and no war
   starts.
2. **Split rotation owners across a CA rotation mid-stamp-retry.** If the mutating stamp
   commits, the validating stamp fails, and the Secret's ca.crt rotates before retry, the
   validating side keeps stale trust that the operator cannot adopt without violating the
   never-claim-foreign contract. At the merge base BOTH sides would be stale; the residual is
   the asymmetry, strictly narrower than base. Repair is administrative (rewrite or empty the
   stranded side's bundle), same as any foreign-written entry after rotation pre-#722.
