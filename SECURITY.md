# Security Policy

## Supported Versions

| Version | Supported          |
| ------- | ------------------ |
| 1.5.x   | :white_check_mark: |
| 1.4.x   | :white_check_mark: |
| 1.3.x   | :white_check_mark: |
| < 1.3   | :x:                |

## Reporting a Vulnerability

If you discover a security vulnerability in the Kubernaut Operator, please report it responsibly.

**Do NOT open a public GitHub issue for security vulnerabilities.**

Instead, please email **jgil@redhat.com** with:

1. A description of the vulnerability
2. Steps to reproduce
3. Potential impact
4. Any suggested fix (optional)

### What to Expect

- **Acknowledgment** within 48 hours of your report
- **Assessment** within 5 business days
- **Fix timeline** communicated after assessment, typically within 30 days for critical issues
- **Credit** in the release notes (unless you prefer to remain anonymous)

## Security Considerations

The Kubernaut Operator runs with elevated Kubernetes RBAC permissions to manage
cluster-scoped resources (ClusterRoles, ClusterRoleBindings, CRDs, webhook
configurations) and namespace-scoped workloads. When deploying:

- Follow the principle of least privilege for the operator's ServiceAccount
- TLS for the AuthWebhook is managed by OCP service-CA; the operator annotates
  the Service and webhook configurations for automatic certificate injection
- Restrict who can create/modify the singleton `Kubernaut` CR
- BYO secrets (PostgreSQL, Valkey, LLM credentials) should use short-lived
  credentials where possible and be rotated regularly
- The operator requires `escalate` and `bind` RBAC verbs to provision
  ClusterRoles for managed workloads; see [RBAC documentation](#rbac) below

### Admission Webhooks

The operator creates MutatingWebhookConfiguration and ValidatingWebhookConfiguration
resources for the AuthWebhook service. Key security properties:

- **FailurePolicy: Fail** -- webhook requests are rejected if the AuthWebhook
  service is unavailable. This prevents unauthenticated mutations from bypassing
  policy enforcement. In HA deployments, ensure the AuthWebhook Deployment has
  `replicas >= 2` and an appropriate PodDisruptionBudget to avoid blocking
  API server operations during rolling updates.
- **TimeoutSeconds: 10** -- explicit timeout to prevent slow webhook backends
  from causing API server request pile-up.
- TLS is managed by OCP service-CA: the `authwebhook-service` annotation
  requests automatic certificate injection.
- In `cert-manager` (provisioning) and `manual` TLS modes, the operator
  bootstraps and rotates the webhook `clientConfig.caBundle` itself from the
  `authwebhook-tls` Secret's own `ca.crt`, and only after verifying the
  serving certificate chains to that bundle (kubernaut#2759). Entries already
  written by cert-manager cainjector or an administrator are never claimed;
  operator-managed entries are recorded by webhook name in
  `kubernaut.ai/authwebhook-cabundle-entries` and follow Secret rotation with
  a dual-CA overlap, so the previous trust root stays valid while AuthWebhook
  pods restart onto the new certificate. Writes pass the operator's
  resource-ownership gate and emit a `TLSWebhookCABundleBootstrapped` Event on
  the Kubernaut CR.

### RBAC

The operator requires these elevated permissions:

- **`escalate` / `bind`** on ClusterRoles/ClusterRoleBindings: Required to
  create RBAC bindings for managed workloads (Kubernaut Agent investigator,
  signal processing, monitoring) without granting itself the permissions
  those roles carry.
- **`get/list/watch` on Secrets cluster-wide**: The Kubernaut Agent investigator
  role requires read access to secrets for root-cause analysis across
  namespaces. This is a deliberate design choice documented in the
  `kubernaut-agent-investigator` ClusterRole.

#### Per-ClusterRole Justification

| ClusterRole | Purpose | Scoped Resources |
|---|---|---|
| `<ns>-kubernaut-agent-investigator` | Cluster-wide read-only access for root-cause analysis | Core K8s (pods, deployments, secrets, events, RBAC, etc.), OCP platform (routes, SCCs, DeploymentConfigs, ImageStreams, Builds), OCP machine management (Machines, MachineSets, MachineConfigs, MCPs), OLM (CSVs, Subscriptions, InstallPlans, CatalogSources), admission webhooks, CRDs, PriorityClasses, Istio/Linkerd/cert-manager/ArgoCD/Prometheus. See `internal/resources/rbac.go` for the full rule set. |
| `<ns>-kubernaut-agent-client` | APIFrontend MCP client to the KA service (trusted intermediary model, #1287); the former AIAnalysis binding was removed — the AIAnalysis→Kubernaut Agent channel is now the `AgentSession` CRD via the Kubernetes API server (DD-AA-KA-001) | Services (get/create on `kubernaut-agent`) |
| `<ns>-gateway-role` | Signal fingerprinting and owner-chain resolution | Core K8s read-only (nodes, pods, services, PVs, PVCs), apps (deployments, replicasets, statefulsets, daemonsets), autoscaling (HPAs), batch (jobs), networking (ingresses) |
| `<ns>-signalprocessing-controller` | Process signals and manage remediation lifecycle | Full CRUD on `kubernaut.ai` CRs (signalprocessings, remediationrequests), status/finalizer updates, read-only core K8s (pods, services, namespaces, nodes, deployments, replicasets, statefulsets, daemonsets, HPAs, PDBs, NetworkPolicies), event creation, leader election leases |
| `<ns>-aianalysis-controller` | Manage AI analysis lifecycle | Full CRUD on `kubernaut.ai` CRs (aianalyses), status/finalizer updates, read-only core K8s, event creation, leader election leases |
| `<ns>-remediationorchestrator-controller` | Orchestrate end-to-end remediation | Full CRUD on `kubernaut.ai` CRs (remediationrequests, remediationexecutions, workflowruns), status/finalizer updates, read-only core K8s, event creation, leader election leases |
| `<ns>-workflowexecution-controller` | Execute remediation workflows | Full CRUD on `kubernaut.ai` CRs (workflowexecutions), full CRUD on Tekton PipelineRuns and batch Jobs, status/finalizer updates, read-only core K8s including Pod `get/list/watch` for verified backend-cancellation checks, event creation, leader election leases |
| `<ns>-workflow-runner` | Run remediation actions inside workflows | Broad read-write on core K8s (pods, deployments, statefulsets, daemonsets, services, configmaps, secrets, etc.), Istio/Linkerd/cert-manager/ArgoCD resources |
| `<ns>-effectivenessmonitor-controller` | Monitor remediation effectiveness | Full CRUD on `kubernaut.ai` CRs (effectivenessassessments), read-only core K8s, event creation, leader election leases |
| `<ns>-notification-controller` | Deliver notifications | Full CRUD on `kubernaut.ai` CRs (notifications), status/finalizer updates, event creation, leader election leases |
| `<ns>-data-storage-auth-middleware` | Auth webhook token review | TokenReview create, SubjectAccessReview create |
| `<ns>-data-storage-client` | Service-to-DataStorage API access | Full CRUD on `kubernaut.ai` CRs (datastorageapis). Bound per-service via RoleBindings |
| `<ns>-authwebhook-role` | AuthWebhook admission control | TokenReview create, SubjectAccessReview create, webhook configuration read |
| `<ns>-alertmanager-view` | EffectivenessMonitor reads Prometheus/AlertManager metrics | Always created; cluster-monitoring integration cannot be disabled |
| `<ns>-gateway-signal-source` | AlertManager pushes signals to Gateway | Created only when `gateway.enabled=true`. Bound to OCP alertmanager SA |
| `<ns>-workflowexecution-awx` | WorkflowExecution talks to AWX/AAP | AWX Jobs (CRUD). Created only when `ansible.enabled=true` |
| `kubernaut-console-access` | Opt-in console login gate (kubernaut#1919) | `kubernaut.ai/console` `use` only; grants no action. Fixed namespace-independent name (#692). Created only when `apiFrontend.enabled=true`; unbound — binding is administrator-owned (#682/#684) |
| `kubernaut-console-reader` | Console REST read capabilities for the policy/inventory/fleet-clusters/workflow-catalog/policy-context/remediation-cases projection (#636, #697, #699, #704, #706) | `kubernaut.ai/tools` `use` on the ten console read capability names (since #699: adds `kubernaut_list_workflows` / `kubernaut_get_workflow` for the Console Workflows screen, kubernaut#2751/#2752; `kubernaut_list_workflows` is dual-use upstream — it is also the pre-existing MCP workflow-catalog tool name; since #704: adds `kubernaut_read_policy_context` for the Console Policy context screen, kubernaut#2772/#2775/DD-AF-021 — a distinct capability name so scope-read holders do not silently gain Rego source disclosure, and policy read stays separate from audit read: `kubernaut_get_audit_trail` remains persona-only, l3-audit, AC-6; since #706: adds `kubernaut_list_remediation_cases` / `kubernaut_get_remediation_case` for the Console Investigations screens, kubernaut#2757/#2763 — read-only recorded-case reads, console-specific names with no implicit investigative, chat or workflow-write privilege). Fixed namespace-independent name (#692). Created only when `apiFrontend.enabled=true`; unbound by default |
| `kubernaut-console-inventory-reader` | User-side local-target reads for the console inventory projection (#663) | `get`/`list` on AF's pinned 11-kind Gateway-aligned allowlist (core pods/services/nodes/PVs/namespaces; apps deployments/statefulsets/daemonsets/replicasets; batch jobs/cronjobs). Fixed namespace-independent name (#692). Created only when `apiFrontend.enabled=true`; unbound by default — binding (who may read) is the administrator's decision |

#### Investigator RBAC Risk Assessment

The `kubernaut-agent-investigator` ClusterRole grants **read-only** access to a
broad set of resources across 30+ API groups. Key security considerations:

- **Cluster-wide secret read** (pre-existing): The agent can read all secrets
  in all namespaces. This is required for cross-namespace root-cause analysis.
- **RBAC topology read**: The agent can enumerate all Roles, ClusterRoles, and
  their bindings. An attacker who compromises the agent pod could map the
  entire cluster's principal-to-privilege chains.
- **SCC read** (OCP): Exposes which SecurityContextConstraints exist and which
  SAs are bound to privileged SCCs.
- **MachineConfig read** (OCP): Exposes node-level configuration (ignition
  snippets, kubelet config).
- **OCP networking read**: Includes EgressNetworkPolicies, HostSubnets, and
  NetNamespaces, exposing network topology details.
- **Ecosystem CRD read**: Istio/Linkerd security policies, cert-manager
  certificates, and ArgoCD application state are readable, potentially
  exposing service mesh mTLS configuration and GitOps deployment details.

These capabilities are equivalent to a **cluster auditor** tier — high-sensitivity
read access with no write or escalation capability. The accepted risk boundary
is: "compromise of the agent SA = full cluster read reconnaissance, but no
mutation or data exfiltration beyond secret content."

## Operator RBAC (`manager-role`)

The operator's own ClusterRole (`config/rbac/role.yaml`, `manager-role`) grants the following API access:

| API Group | Resources | Verbs | Justification |
|-----------|-----------|-------|---------------|
| `""` (core) | configmaps, namespaces, secrets, serviceaccounts, services | create, delete, get, list, patch, update, watch | Manage all namespace-scoped resources for the 10 kubernaut services |
| `""` (core) | events | create, patch | Emit Kubernetes events for reconciliation status |
| `admissionregistration.k8s.io` | mutatingwebhookconfigurations, validatingwebhookconfigurations | create, delete, get, list, patch, update, watch | Manage AuthWebhook admission configurations |
| `apiextensions.k8s.io` | customresourcedefinitions | create, get, list, patch, update, watch | Install and update kubernaut workload CRDs |
| `apps` | deployments | create, delete, get, list, patch, update, watch | Manage Deployments for all 10 services |
| `batch` | jobs | create, delete, get, list, patch, update, watch | Manage database migration Jobs |
| `config.openshift.io` | apiservers | get, list, watch | Read OCP APIServer CR to derive TLS profile |
| `kubernaut.ai` | kubernauts, kubernauts/finalizers, kubernauts/status | full CRUD | Reconcile the Kubernaut CR |
| `networking.k8s.io` | networkpolicies | create, delete, get, list, patch, update, watch | Manage NetworkPolicies when enabled |
| `policy` | poddisruptionbudgets | create, delete, get, list, patch, update, watch | Manage PDBs for service availability |
| `rbac.authorization.k8s.io` | clusterroles, clusterrolebindings, roles, rolebindings | bind, create, delete, escalate, get, list, patch, update, watch | Provision RBAC for managed workloads (requires escalate/bind) |

External Routes, Ingresses, Gateway API resources, mesh configuration, hostnames,
edge TLS, and edge authorization are administrator-owned and are not managed by
the operator.

## ServiceAccount Token Model

- Kubernaut Agent uses projected SA tokens (not automounted).
- `AutomountServiceAccountToken: false` on the `kubernaut-agent-sa` ServiceAccount.
- Projected token: expiration 3600s (1 hour), mount path `/var/run/secrets/kubernetes.io/serviceaccount/token`; no audience is set, so the API server selects its own portable service-account audience.
- The consumer fleet identities (#648) — Gateway, RemediationOrchestrator, and APIFrontend — use the same model: their SAs disable automount and their Deployments mount a projected 3600s SA token at the default path (the credential they present to the Fleet Metadata Cache, kubernaut#2661 peer→facade contract).
- EffectivenessMonitor (#653) also uses the projected-token model: its SA-token reads (DataStorage querier, OCP monitoring) run on the same default path.
- The remaining DataStorage client identities (#655) — SignalProcessing, WorkflowExecution, Notification, and AIAnalysis — use the same model: their DataStorage clients (upstream `pkg/audit.NewOpenAPIClientAdapter`) read the SA token on the same default path, so their SAs disable automount and their Deployments mount a projected 3600s SA token at that path.
- AuthWebhook (#655 scope extension) also uses the projected-token model: its DataStorage audit store and its in-cluster Kubernetes API client (controller-runtime manager, CR reads/writes) read the SA token on the same default path.
- All other service SAs use standard automounted tokens.

## Container Hardening

- All containers run as non-root (`runAsNonRoot: true`).
- Privilege escalation disabled (`allowPrivilegeEscalation: false`).
- All Linux capabilities dropped (`capabilities.drop: ["ALL"]`).
- Seccomp profile: `RuntimeDefault`.
- Read-only root filesystem on the operator container.
- Init containers follow the same security context as application containers.

## Supply Chain Integrity

- Operator images signed with Cosign (keyless, GitHub Actions OIDC).
- SBOM (CycloneDX JSON) generated via Syft, attached to GitHub Releases.
- SBOM attested to images via Cosign (`cosign attest --type cyclonedx`).
- Image vulnerability scanning via Trivy (CRITICAL/HIGH gate in CI).
- Build provenance: SLSA Build Level 3, via [`slsa-framework/slsa-github-generator`](https://github.com/slsa-framework/slsa-github-generator)'s container workflow. The provenance's builder identity is the generator's own pinned reusable workflow (not `release.yml` itself), so it can't be forged or influenced by this repository's workflow.
- Init container images pinned by digest and configurable via `RELATED_IMAGE_*` env vars.
- Consumer verification (image signature):

```bash
cosign verify \
  --certificate-oidc-issuer=https://token.actions.githubusercontent.com \
  --certificate-identity-regexp="^https://github.com/jordigilh/kubernaut-operator/.github/workflows/release.yml@refs/tags/" \
  quay.io/kubernaut-ai/kubernaut-operator-image:<version>
```

- Consumer verification (SLSA provenance):

```bash
# via slsa-verifier (https://github.com/slsa-framework/slsa-verifier)
slsa-verifier verify-image \
  --source-uri github.com/jordigilh/kubernaut-operator \
  --builder-id "https://github.com/slsa-framework/slsa-github-generator/.github/workflows/generator_container_slsa3.yml@refs/tags/v2.1.0" \
  quay.io/kubernaut-ai/kubernaut-operator-image:<version>

# or via cosign, against the in-toto/SLSA predicate attestation directly
cosign verify-attestation \
  --type slsaprovenance \
  --certificate-oidc-issuer=https://token.actions.githubusercontent.com \
  --certificate-identity-regexp="^https://github.com/slsa-framework/slsa-github-generator/.github/workflows/generator_container_slsa3.yml@refs/tags/" \
  quay.io/kubernaut-ai/kubernaut-operator-image:<version>
```

## Disclosure Policy

We follow coordinated disclosure. We ask that you give us reasonable time to address the vulnerability before public disclosure.
