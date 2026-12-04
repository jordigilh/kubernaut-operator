# IEEE 829 Test Plan — Issue #702: Template the console deployment mode into the runtime-config ConfigMap

## 1. Scope

Issue #702 adds `window.__KUBERNAUT_CONFIG__.deploymentMode` to
`/runtime-config.js`, the console's only deployment-input channel
(established in #314/#476 for `enableRawThinking`).

- The mode is **derived** from the hub's own fleet configuration:
  `spec.fleet.enabled` → `'fleet'`; otherwise → `'local'` (approved
  design decision — the issue explicitly allows deriving from the fleet
  configuration at install time; no new CRD field, no omit path).
- The operator is the authoritative topology source. The browser never
  derives topology (console design rule N04: unknown never silently
  becomes local); in local mode the console reads managed resources
  directly and **ignores the cluster label** (there is no
  `cluster_id=local`).
- No runtime mutation path: the mode changes only by upgrading/redeploying.
- A misconfigured fleet-disabled deployment with multi-cluster data fails
  loudly at the gateway (user configuration issue), consistent with alert
  ingestion semantics.

### Design note: nginx quoting

The `return 200 "..."` body in the `/runtime-config.js` location is a
single nginx double-quoted token. `deploymentMode` therefore uses
JavaScript **single quotes** (`deploymentMode: 'fleet'`), which are inert
inside the nginx-quoted body. An unescaped double quote would terminate
the token and make `server.conf` unparseable (console crashloop) — this
was caught in adversarial review and is guarded by `UT-CN-702-002`.

## 2. Control objectives

| Objective | Business behavior | Evidence |
|---|---|---|
| FedRAMP/NIST CM-6 (configuration management) | The deployment mode is operator-controlled configuration derived from `spec.fleet.enabled`, with no runtime mutation path. | `UT-CN-702-001`; `IT-CN-702-001` |
| FedRAMP/NIST AC-3 (access enforcement) | In fleet mode the console shows the Clusters section and list reads require an explicit cluster filter; in local mode reads ignore the cluster label. | `UT-CN-702-001`; `IT-CN-702-001` |
| SOC 2 CC6.6 (configuration) | The rendered runtime configuration is generated from trusted operator state, not client input. | `UT-CN-702-001`; `IT-CN-702-001` |
| FedRAMP/NIST SC-8 / SOC 2 CC6.8 | The nginx configuration stays parseable and the runtime policy is served from the operator-rendered, drift-repaired ConfigMap. | `UT-CN-702-002`; `IT-CN-476-002` (roll path) |

These mappings are engineering objectives, not formal FedRAMP
authorization, SOC 2 attestation, or OWASP ASVS conformance claims.

## 3. Test pyramid

### Unit (`internal/resources/console_test.go`)

- `UT-CN-476-001`–`003` (updated): the runtime-config object now includes
  `deploymentMode: 'local'` alongside `enableRawThinking`.
- `UT-CN-702-001`: fleet federation enabled renders
  `deploymentMode: 'fleet'`.
- `UT-CN-702-002`: the `return 200` body of `/runtime-config.js` is a
  single nginx double-quoted argument (exactly two `"` characters) and
  the mode is inside it with JavaScript single quotes — guards the
  tokenization regression found in review.

### Integration (`internal/controller/kubernaut_lifecycle_test.go`, envtest)

- `IT-CN-476-001` (updated): default (fleet-disabled) reconciliation
  serves `deploymentMode: 'local'`.
- `IT-CN-702-001`: fleet-enabled reconciliation (full fleet fixture via
  `enableFleetMetadataCacheWithFleet` + `reconcileToDeployPhase`) serves
  `deploymentMode: 'fleet'` in the reconciled `server.conf` — proves the
  reconciler wiring, not just builder construction (pyramid invariant).

The console nginx ConfigMap is already hashed into the Console
pod-template hash (`componentCMHashKey "console"`), so a mode change
rolls the console pods (path proven by `IT-CN-476-002` for the sibling
field; not re-proven here).

### E2E / deployed lane

Console behavior in both modes is verified in the deployed lane by
kubernaut-console#215 (out of this repo's scope); the acceptance
criterion "a fleet-mode and a local-mode deployment each serve the
field" is met at IT level here and verified on-cluster in that lane.

## 4. Version prerequisites and qualification gaps

- Operators without this change serve no `deploymentMode`; the console
  fails closed to its honest "Topology unknown" state (N04-compliant).
- Consumers: kubernaut-console#226 (authoritative deployment-mode
  source) and the topology-gated live console reads
  (kubernaut-console#112/#172/#173).
