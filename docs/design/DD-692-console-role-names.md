# DD-692: Console Role Names — Fixed, Prefix-Free Constants

| Version | Date | Owner | Notes |
|---------|------|-------|-------|
| 1.0 | 2026-11-29 | Operator Team | Initial decision; closes #692 |

## Context and Problem

The three operator-rendered console ClusterRoles were named
`<CR-namespace>-console-access`, `-console-reader` and
`-console-inventory-reader` (`clusterRoleName = kn.Namespace + "-" + base`).
The prefix existed to disambiguate one operator reconciling multiple
Kubernaut CRs, but:

- it leaked an implementation detail into the deployer experience — the
  user-facing docs (kubernaut#2727, `docs/user/ROLES_AND_CAPABILITIES.md`)
  had to carry an `<ns>-` prefix caveat before a deployer could write a
  binding;
- a wrong or stale prefix produced the worst failure mode in the roles-only
  model: login succeeds, then every console read/tool call silently 403s
  (SAR denial) instead of an obvious error;
- ClusterRoles are cluster-scoped anyway — the prefix was naming, not
  scoping.

## Alternatives Considered

1. **Namespaced Roles in the CR's namespace (issue's recommendation) —
   rejected.** The #692 spike found the issue's "the SAR checks are
   unaffected" premise false. The console gate (`kubernaut.ai/console`
   `use`, resource `console`, no name — DD-636 inventory row 1), the
   `kubernaut.ai/tools` capability SARs (three at #692 time; five since
   #697; seven since #699; eight since #704; ten since #706) and the default unfiltered
   inventory list SAR are all **cluster-scoped**. Kubernetes RBAC honors a
   namespaced `Role` grant only for requests/SARs carrying a matching
   namespace, so a RoleBinding on a namespaced Role can never satisfy them:
   every gated console login and read would 403. It would also remove the
   documented administrator `ClusterRoleBinding` path (a CRB RoleRef must
   reference a ClusterRole). Fixing this would require upstream AF SAR
   shape changes — out of scope.
2. **Fixed ClusterRole names per CR (`kubernaut-<cr-name>-console-*`) —
   accepted, simplified.** The singleton webhook already pins the CR name
   to `kubernaut` (one CR per cluster), so `<cr-name>` is a constant and
   the names collapse to fixed constants. This is the implemented design.

## Decision

The three console ClusterRoles keep their cluster scope, rules, labels and
lifecycle exactly as before; only their names change to fixed,
namespace-independent constants:

| Old name | New name |
|---|---|
| `<ns>-console-access` | `kubernaut-console-access` |
| `<ns>-console-reader` | `kubernaut-console-reader` |
| `<ns>-console-inventory-reader` | `kubernaut-console-inventory-reader` |

The `ConsoleAccessClusterRoleName` / `ConsoleReaderClusterRoleName` /
`ConsoleInventoryReaderClusterRoleName` helpers become exported string
constants. Every other namespace-prefixed RBAC object the operator renders
(component roles, CRBs) is unchanged — the prefix still buys real
disambiguation there for hypothetical multi-namespace futures, and #692 is
scoped to the deployer-facing console roles only.

### Why the prefix was safe to drop

The singleton validating webhook permits exactly one Kubernaut CR, named
`kubernaut`, per cluster. The multi-CR disambiguation the prefix provided
cannot occur; two CRs in different namespaces render identical (correct)
names.

## Migration

v1.6 is pre-GA and expects clean deployments (DD-682 precedent); no
backward compatibility is carried. On upgrade from an operator that
rendered the prefixed names, the generic `LabelCoreClusterRBAC` prune pass
(#341) deletes the old `<ns>-console-*` roles and the new fixed names are
rendered in the same reconcile. Administrator-owned external bindings
referencing the old prefixed names are the administrator's objects; the
upgrade note in `docs/installation/02-configure-services.md` covers
re-pointing them.

## Audit / Least-Privilege Note (AC-6)

No permission shape changes: the roles' rules, verbs, resourceNames and
unbind-by-default lifecycle are byte-identical. The change is naming only,
which affects the *audit surface* in one way: cluster-scoped RBAC objects
carrying the operator's labels now have names independent of the install
namespace, so audit tooling matching on the documented constant names works
across clusters. Narrower is not possible: three cluster-scoped read/gate
roles, each still rendered unbound.

## Wiring Manifest

| Component | Production Entry Point | Wiring Code Location | IT Test ID |
|-----------|----------------------|---------------------|-----------|
| `kubernaut-console-access` ClusterRole | `deployCoreRBAC` → `ClusterRoles()` AF-enabled block | `internal/resources/rbac.go` `ConsoleAccessClusterRole` | IT-CONSOLE-001 (rendered), IT-CONSOLE-005 (finalizer) |
| `kubernaut-console-reader` ClusterRole | same aggregator path | `internal/resources/rbac.go` `ConsoleReaderClusterRole` | IT-CONSOLE-006 (rendered, unbound), IT-CONSOLE-008 (prune), IT-CONSOLE-009 (finalizer) |
| `kubernaut-console-inventory-reader` ClusterRole | same aggregator path | `internal/resources/rbac.go` `ConsoleInventoryReaderClusterRole` | IT-CONSOLE-663-001..004 |

## Test Evidence (pyramid)

| Requirement | Tier | Evidence | Control mapping |
|---|---|---|---|
| #692 names are fixed constants, namespace-independent | UT | `internal/resources/issue692_console_role_names_test.go` (rendered names, no CR-namespace derivation, cluster-scope pin) | SOC 2 CC6.1; FedRAMP AC-6 |
| #692 roles stay cluster-scoped (spike outcome) | UT | same file: cluster-scope pin so the cluster-scoped SARs keep working | FedRAMP AC-6 |
| #289/#636/#663 role shapes unchanged | UT | existing rbac/issue636/issue663 specs, updated to the constant names | AC-3 / AC-6 |
| Reconciliation path renders/prunes/finalizes the renamed roles | IT | IT-CONSOLE-001/005/006/008/009/663-* (envtest, updated to the constant names) | AC-3 / AC-6 |
| Bound user satisfies the exact local-target SAR shapes | IT | IT-CONSOLE-663-003/004 (real SAR allow/deny against the renamed role) | AC-3 / AC-6 |

## Follow-Ups

- Upstream doc regeneration (`docs/user/ROLES_AND_CAPABILITIES.md`,
  kubernaut#2727) drops the `<ns>-` prefix column/caveat — coordinated in
  the #692 issue; not edited from this repo.
