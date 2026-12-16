# Changelog

All notable changes to the Kubernaut Operator will be documented in this file.

The format is based on [Keep a Changelog](https://keepachangelog.com/en/1.1.0/),
and this project adheres to [Semantic Versioning](https://semver.org/spec/v2.0.0.html).

## [Unreleased]

### Added
- **Console Investigations read capabilities** ([#706](https://github.com/jordigilh/kubernaut-operator/issues/706)): the rendered
  `kubernaut-console-reader` ClusterRole now grants `kubernaut_list_remediation_cases` and
  `kubernaut_get_remediation_case` (upstream kubernaut#2757/#2763), so the Console
  Investigations list/case screens render live data for a principal holding those
  capabilities — whether through a console-reader binding or any other ClusterRole
  granting them, since AF authorizes the capability, not the binding — provided the
  Console and API Frontend images carry the Investigations screens and
  remediation-cases endpoints (see the image prerequisites in
  `docs/installation/02-configure-services.md#console-read-api-prerequisites-638`; older
  API Frontend images return their own 404 and older Console images do not issue the
  requests). On images that carry the screens, principals lacking the capabilities keep
  the Console's honest fail-closed forbidden state (AC-6). Capability-only read grants:
  no investigative, chat or workflow-write privilege is added implicitly.

### Changed
- **Console UX release and raw-thinking policy** ([#476](https://github.com/jordigilh/kubernaut-operator/issues/476)) now pins the
  `kubernaut-console` `1.6.0-rc23` multi-architecture image
  (`sha256:68cf5aebbca09c079fccda92b4c86f4a019a8f6878cf30e5b6724f4e2e48657b`)
  and hides raw thinking by default. Set `spec.console.enableRawThinking: true`
  for an explicit diagnostic override.
- **Console provider logout configuration** ([#483](https://github.com/jordigilh/kubernaut-operator/issues/483)) adds the optional v1alpha2 `spec.console.auth.providerLogoutURL`. The operator renders OAuth2 Proxy's server-side logout argument, rejects non-HTTPS or mismatched-provider endpoints, and supports public or self-signed provider certificates without exposing tokens to the SPA.
- **Fleet v1alpha2 contract** ([#522](https://github.com/jordigilh/kubernaut-operator/pull/522)) uses nested `spec.fleet.mcpGateway`, provider-scoped `spec.fleet.scopeCheck`, Fleet OAuth2 without an `enabled` field, and `spec.fleet.mcpClient` retry/timeouts. FMC endpoint and trust are derived; ACM endpoint, TLS, and token Secret references are nested under `scopeCheck.acm`.
- **Monitoring client TLS trust** ([#563](https://github.com/jordigilh/kubernaut-operator/issues/563)) now uses one optional administrator-owned `spec.monitoring.tls.caCertSecretRef`. An omitted reference uses system trust; a populated reference is materialized read-only at `/etc/monitoring-tls/ca.crt` for EM, KA, and API Frontend consumers. The unpublished source selector and ConfigMap reference are removed.
- Monitoring trust remains separate from serving and inter-service TLS, rejects plaintext monitoring endpoints, and validates complete, current CA certificate chains before dependent workloads proceed.
- Pinned the upstream `github.com/jordigilh/kubernaut` dependency and operand
  image set to `v1.6.0-rc20`, which provides fail-closed server-side TLS for
  the Fleet Metadata Cache API.

### Fixed
- **Console static asset authentication exemption** ([kubernaut-console#363](https://github.com/jordigilh/kubernaut-console/issues/363)): the Console oauth2-proxy
  now exempts the immutable, content-hashed `/assets/` build artifacts and the favicon from authentication. Previously an expired session cookie made the
  proxy serve the login redirect in place of CSS/JS, silently breaking rendering. nginx additionally serves `/assets/` without the SPA fallback (missing files
  return 404), so the exemption cannot leak the SPA shell. `index.html`, `runtime-config.js`, and all API/A2A/MCP routes stay authentication-protected.
- **AuthWebhook webhook caBundle convergence** ([kubernaut#2759](https://github.com/jordigilh/kubernaut/issues/2759)): in `cert-manager` (provisioning) and
  `manual` TLS modes the operator now bootstraps empty `clientConfig.caBundle` entries on the AuthWebhook
  Mutating/ValidatingWebhookConfigurations from the `authwebhook-tls` Secret's own `ca.crt` (verified to sign the
  serving certificate) instead of deadlocking the Kubernaut CR in `Error` on `TLSReady=False` when cert-manager
  cainjector or an administrator never writes the bundle. Operator-managed entries are recorded by webhook name in
  `kubernaut.ai/authwebhook-cabundle-entries` and rotated with a dual-CA overlap when the Secret's `ca.crt` changes,
  keeping the previous trust root valid while AuthWebhook pods restart onto the new certificate; entries written by
  cainjector or an administrator are never claimed, keeping their writer as rotation owner. The write passes the
  resource ownership gate and emits a `TLSWebhookCABundleBootstrapped` Normal Event.
- **WorkflowExecution verified cancellation Pod access** ([#599](https://github.com/jordigilh/kubernaut-operator/issues/599)) prepares the managed
  `workflowexecution-controller` ClusterRole for upstream fail-closed
  cancellation by granting read-only `get`/`list`/`watch` access to core Pods.
  No Pod write access or Fleet execution-RBAC change is included; the compatible
  upstream operand release remains a separate dependency on kubernaut PR #2583.
- **Kubernaut Agent Fleet OAuth2 credentials mount** ([#413](https://github.com/jordigilh/kubernaut-operator/issues/413)) now uses KA's current `/etc/kubernaut-agent/<credentialsSecretRef>` path, preventing silent fallback to local-only tools.
- **Fresh-install migration trust bundle ordering** ([#452](https://github.com/jordigilh/kubernaut-operator/issues/452)) now creates `inter-service-trust-bundle` before the database migration Job when PostgreSQL uses the default `verify-full` TLS mode.

## [1.6.0-rc8] - 2026-08-26

### Fixed
- **24 `networkPolicies.*` fields and 2 `monitoring.*.tlsCaFile` fields**
  accepted by the v1alpha2 CRD schema but never read by any builder -- a
  cluster-admin setting these got silent no-op behavior with no validation
  error ([#421](https://github.com/jordigilh/kubernaut-operator/issues/421)
  audit, closing
  [#422](https://github.com/jordigilh/kubernaut-operator/issues/422)-[#441](https://github.com/jordigilh/kubernaut-operator/issues/441)).
  Wired 21 of 24 in-scope `networkPolicies.*` overrides (apiServer CIDR/port,
  per-component ingress CIDR/namespace/selector overrides, per-destination
  egress cidr/port overrides) into `internal/resources/networkpolicies.go`,
  with new kubebuilder port-bound validation markers
  (`Minimum=1`/`Maximum=65535`). Wired `monitoring.prometheus/alertManager.tlsCaFile`
  into EM/KA/AF config builders -- EM's `external.tlsCaFile` is a single
  combined field upstream, so it takes Prometheus's value with precedence
  over AlertManager's.
- **`kubernautAgent.alignmentCheck.llmProfileRef`** (v1alpha2): documented as
  the fix for v1alpha1's broken `AlignmentCheckLLMSpec` credentials path, but
  the config builder never actually read it -- entirely inert in production,
  same bug class as above. Now resolves via `ResolveLLMProfile`, taking
  precedence over the legacy `alignmentCheck.llm` literal for backward
  compatibility.
- Backfilled test coverage and/or FedRAMP control-tag traceability for
  ~100 fields across 17 components; closed 6 cross-consumer consistency
  gaps (a field tested in `internal/resources` but its `internal/controller`
  consumer had zero sibling coverage): `image.pullSecrets`,
  `postgresql.sslMode`, `notification.routing.configMapName`,
  `gateway.resources`, `additionalClusterRoles`.
- **`workflowexecution-controller` RBAC missing `get`/`list`/`watch` on core
  `events`** ([#411](https://github.com/jordigilh/kubernaut-operator/issues/411),
  FedRAMP AC-6): the ClusterRole only granted `create`/`patch` on `events`
  (the write-only `Recorder.Event()` pattern most controllers use). Kubernaut
  core's `countPodCreationAttempts` (BR-WE-019/DD-WE-008,
  `pkg/workflowexecution/executor/job.go`) lists `SuccessfulCreate` events on
  the Job object to work around `job.Status.Failed` not incrementing for
  `PodFailurePolicy`-tolerated failures (OOM-kill, node disruption), which
  makes controller-runtime register a cluster-scoped watch/list cache
  reflector on `*v1.Event`. Without the missing verbs that reflector's cache
  never synced, blocking all WorkflowExecution reconciliation. Added
  `get`/`list`/`watch` alongside the existing `create`/`patch`. This code
  path is `v1.6`-only (not present in `release/v1.5`), so the gap was latent
  until now.
- **OLM bundle / installer drift**: `bundle/manifests/` and `dist/install.yaml`
  had been stale since [#409](https://github.com/jordigilh/kubernaut-operator/pull/409)
  (which simplified `debug.pprofEnabled` from a per-component field to a
  single cluster-wide toggle) -- neither had been regenerated since, so both
  still shipped the old per-component `debug` schema for 12 components
  instead of the current single top-level `spec.debug` field. Refreshed via
  `make manifests generate bundle build-installer`.

### Removed
- **`networkPolicies.externalRegistry.{cidr,port}`**
  ([#444](https://github.com/jordigilh/kubernaut-operator/issues/444)):
  removed from the v1alpha2 CRD schema outright -- no pod-level
  `NetworkPolicy` enforcement point exists for kubelet/CRI-O-level image
  pulls, and the operator manages no in-cluster registry mirror whose
  egress a `NetworkPolicy` rule could scope instead. v1alpha2-only field, no
  v1alpha1 equivalent, no conversion-webhook impact.

### Changed
- **`networkPolicies.console.ingressNamespaces`** documented as
  intentionally excluded by design
  ([#443](https://github.com/jordigilh/kubernaut-operator/issues/443))
  rather than wired to a new builder -- Console's ingress is browser/end-user
  traffic through its own OCP Route, not a predictable operator-known peer
  set like every other exposed component. See
  `docs/security/credentials-and-tls.md`'s NetworkPolicy (SC-7) section for
  BYO-`NetworkPolicy` guidance.
- **`RELATED_IMAGE_CONSOLE`** bumped to `kubernaut-console` `1.1.0`
  (`sha256:98f75c56b8f2a4e2ee0276e31f353175b91dec9e95478775843590c37f876062`,
  resolved from `quay.io/kubernaut-ai/kubernaut-console:1.1.0`), picking up
  upstream console bugfixes. No operator code or CRD changes.

## [1.6.0-rc7] - 2026-08-25

### Added
- **`debug.pprofEnabled`**: exposes upstream's new secure-by-default pprof
  toggle (defaults `false`) on all 12 component specs in `v1alpha2.Kubernaut`,
  rendered into each service's ConfigMap. The pprof container port (`:6060`)
  is conditionally exposed on the 7 controller-runtime-managed services when
  enabled. Mirrors upstream kubernaut PR
  [#2277](https://github.com/jordigilh/kubernaut/pull/2277) (#403)

### Fixed
- **KubernautAgent/APIFrontend**: `SSL_CERT_FILE` was declared twice in both
  containers' env (once via each service's own base env, once via
  `appendInterServiceTLSCA`), with the inter-service-only value silently
  winning. Since Go's `SSL_CERT_FILE` replaces rather than extends the
  system trust store, this broke verification of public-CA endpoints (Vertex
  AI/Anthropic/OpenAI for KA's LLM calls; AF's `severityTriage` LLM profile)
  once inter-service TLS trust was wired in. `appendInterServiceTLSCA` now
  only appends `SSL_CERT_FILE` if absent; KA's and AF's own `build-ca-bundle`
  init containers now merge the system trust bundle with their respective
  inter-service bundles so each service's single, winning `SSL_CERT_FILE`
  covers both. `TLS_CA_FILE` is unaffected in both services. Complements
  upstream's own ambient-CA-trust fix for its 12 services in
  [kubernaut#2288](https://github.com/jordigilh/kubernaut/pull/2288)
  (closing [kubernaut#2276](https://github.com/jordigilh/kubernaut/issues/2276)) (#404)
- **hack/airgap/imageset-config.yaml**: added the missing
  `fleetmetadatacache` image entry (never included since fleet support was
  added) while refreshing digests for this release.

### Changed
- Bumped upstream `github.com/jordigilh/kubernaut` dependency to
  [v1.6.0-rc7](https://github.com/jordigilh/kubernaut/releases/tag/v1.6.0-rc7)
  and refreshed all 13 `RELATED_IMAGE_*` digests. Notable upstream changes in
  this RC: Valkey mTLS client auth + PostgreSQL server-side TLS
  ([kubernaut#2272](https://github.com/jordigilh/kubernaut/pull/2272),
  closing the [kubernaut#2269](https://github.com/jordigilh/kubernaut/issues/2269)
  Valkey auth gap noted in the `v1.6.0-rc5` Known Issues below), ambient CA
  trust injection, and a CEL nullable-field false-positive fix that was
  causing infinite reconcile loops in AIAnalysis/WorkflowExecution
  ([kubernaut#2284](https://github.com/jordigilh/kubernaut/pull/2290)). No
  console image changes in this release.

### Known Issues
- **`debug.pprofEnabled` is a per-component CRD field on all 12 component
  specs**, mirroring upstream's per-service config schema. In practice this
  toggle has only ever been used all-or-nothing (enable everywhere for
  troubleshooting); a follow-up
  ([kubernaut-operator#406](https://github.com/jordigilh/kubernaut-operator/issues/406))
  will simplify this to a single top-level `spec.debug.pprofEnabled` field
  applied uniformly, once the current design has shipped in this RC.

## [1.6.0-rc6] - 2026-08-24

### Fixed
- **AIAnalysis RBAC**: `aianalysis-controller`'s ClusterRole was missing
  `update` on `aianalyses/finalizers`, a hard, 100%-reproducible block on
  every investigation. `AgentSessionCreator.GetOrCreate` sets an
  ownerReference from `AgentSession` back to the `AIAnalysis` CR via
  `controllerutil.SetControllerReference`, which defaults
  `blockOwnerDeletion` to `true` -- Kubernetes'
  `OwnerReferencesPermissionEnforcement` admission plugin requires `update`
  on the *owner's* `/finalizers` subresource for that to be permitted.
  Every sibling controller that owns its own CR (SignalProcessing,
  RemediationOrchestrator, WorkflowExecution, Notification, AuthWebhook)
  already granted the equivalent rule; AIAnalysis was the sole omission,
  causing every `AgentSession` creation to fail with "cannot set
  blockOwnerDeletion if an ownerReference refers to a resource you can't
  set finalizers on" and blocking all workflow discovery/remediation on
  `v1.6.0-rc5` (#400)

## [1.6.0-rc5] - 2026-08-24

### Known Issues
- **FleetMetadataCache/DataStorage/APIFrontend Valkey clients have no
  authentication beyond one-way TLS** -- any pod that can reach Valkey's
  port can read/write the cache with zero credentials. Upstream is closing
  this via client-certificate mTLS
  ([kubernaut#2269](https://github.com/jordigilh/kubernaut/issues/2269),
  DD-PLATFORM-006 Decision Area 19) rather than password auth as originally
  requested; this operator's `spec.valkey.tls.clientCertSecretName` wiring
  (added in #398) is already forward-compatible with that design and will
  require no operator changes once it lands. Two further hardening
  follow-ups are scoped as part of the same upstream effort:
  [kubernaut#2270](https://github.com/jordigilh/kubernaut/issues/2270)
  (Postgres `sslMode` chart default hardening) and
  [kubernaut#2271](https://github.com/jordigilh/kubernaut/issues/2271)
  (Valkey per-user ACL mapped to mTLS client cert CN, backlog/no-urgency).
  None of these block this release -- they are pre-existing upstream gaps,
  not regressions introduced by the fixes below.

### Fixed
- **DataStorage**: Postgres/Valkey addresses were pre-resolved to a raw IP
  before being written into `datastorage-config`, breaking TLS hostname
  verification the moment `spec.valkey.tls` (or the operator's own
  `verify-full` default `spec.postgresql.sslMode`) is enabled -- a
  service-ca-issued serving cert only has DNS SANs, not IP SANs, so
  connecting via IP fails with `x509: cannot validate certificate ... doesn't
  contain any IP SANs`. This IP pre-resolution (`resolveHostToIP`) was added
  in #175 as a workaround for `ubi-minimal`'s unreliable glibc DNS resolver,
  but the same PR also added `GODEBUG=netdns=go` to every deployment, making
  the pre-resolution redundant since. Removed it entirely; DataStorage now
  renders the configured hostname verbatim, matching FleetMetadataCache's
  `ValkeyAddr()` (which never resolved to an IP and was unaffected) (#399)
- **FleetMetadataCache**: `spec.valkey.tls` was silently ignored -- unlike
  DataStorage/APIFrontend, FMC's rendered config never had a `valkey.tls`
  block at all, even though upstream's `pkg/fleet/fmc/config.ValkeyConfig`
  supports it. Per upstream DD-PLATFORM-006 Decision Area 8, the chart's own
  Valkey deployment is TLS-only (one-way TLS -- no client cert required),
  so without this FMC could never connect to a TLS-secured Valkey. Now
  renders `valkey.tls.enabled`/`caFile`/`certFile`/`keyFile` and mounts the
  `valkey-ca`/`valkey-client-cert` secret volumes whenever
  `spec.valkey.tls.enabled` is set, mirroring `DataStorageConfigMap`/
  `DataStorageDeployment`'s existing rendering exactly. A separate gap --
  upstream's Valkey client having no password/AUTH support at all, meaning
  any in-namespace pod can read/write the cache unauthenticated -- is not
  fixable from the operator and has been filed upstream
  ([kubernaut#2269](https://github.com/jordigilh/kubernaut/issues/2269)) (#398)
- **FleetMetadataCache**: stopped `metricsAddr` colliding with `healthAddr`'s
  implicit default. The rendered config omitted `healthAddr` entirely, so
  FMC fell back to its own default (`:8081`) for the health server, but the
  ConfigMap explicitly set `metricsAddr` to that same `:8081`, crashing the
  metrics server with "bind: address already in use" on every startup.
  Now renders `healthAddr: :8081` explicitly and `metricsAddr: :9090`
  (`PortHealthProbe`/`PortMetrics`), matching every other service in this
  operator (#396)
- **Historical v1.6.0-rc5 NetworkPolicy behavior**: fleet-aware components (FleetMetadataCache,
  SignalProcessing, RemediationOrchestrator, EffectivenessMonitor,
  KubernautAgent, APIFrontend, Gateway) could not reach a Route-fronted MCP
  Gateway -- `fleetDestinationsEgressRule`'s `namespaceSelector: {}` peer
  only matches destinations backed by a namespaced Pod IP, but an
  OpenShift Route resolves to the Ingress Router's hostNetwork VIP, which
  OVN-Kubernetes silently drops regardless of that peer. The rule now also
  resolves `spec.fleet.mcpGatewayEndpoint`/`oauth2.tokenURL`/`endpoint`'s
  hostnames via DNS and adds their real IPs as `ipBlock` peers, mirroring
  the same live-resolve/cache/fail-closed pattern already used for the
  Kubernetes API server egress fix. Confirmed via live on-cluster curl
  reproduction (#392)
- **NetworkPolicy**: `workflowExecutionNetworkPolicy` never granted any
  fleet egress at all, a gap missed by the original #224/#204 retrofit,
  despite WorkflowExecution being fully fleet-config-aware since #390 (#392)

## [1.6.0-rc4] - 2026-08-23

### Added
- **Historical v1.6.0-rc4 API**: `spec.fleet.resilience` tuned the MCP client's startup backoff
  and per-operation timeouts (`initialInterval`, `maxInterval`,
  `maxElapsedTime`, `tokenRefreshTimeout`, `connectTimeout`,
  `discoverProbeTimeout`) shared by every fleet-aware component (Gateway,
  RemediationOrchestrator, APIFrontend, EffectivenessMonitor,
  SignalProcessing, WorkflowExecution, KubernautAgent,
  FleetMetadataCache). Mirrors upstream `pkg/fleet.FleetResilienceConfig`
  (kubernaut#2262 Phase 2, kubernaut#2268). Every field is optional and
  zero-value-safe -- omitting `spec.fleet.resilience` entirely preserves
  each service's existing hardcoded defaults unchanged (#390)

### Fixed
- **Resolves the rc3 Known Issue**: bumped the `RELATED_IMAGE_*` digests for
  all 13 operand images (Gateway, DataStorage, AIAnalysis,
  SignalProcessing, RemediationOrchestrator, WorkflowExecution,
  EffectivenessMonitor, Notification, KubernautAgent, AuthWebhook,
  APIFrontend, FleetMetadataCache, DB-Migrate) and the
  `github.com/jordigilh/kubernaut` Go module dependency to upstream
  [v1.6.0-rc6](https://github.com/jordigilh/kubernaut/releases/tag/v1.6.0-rc6).
  This pulls in the upstream fix for
  [kubernaut#2262](https://github.com/jordigilh/kubernaut/issues/2262) --
  FleetMetadataCache's `mcpclient.NewResilient()` no longer hangs
  establishing an MCP session against a Kuadrant-fronted MCP Gateway; the
  SEP-2575 `server/discover` probe is now bounded by its own sub-timeout
  independent of the connect timeout. Fleet-mode deployments should now
  reach `Ready` without the workaround noted in rc3.
- No changes to `kubernaut-console`; `RELATED_IMAGE_CONSOLE` is unchanged
  from rc3.

## [1.6.0-rc3] - 2026-08-23

### Known Issues
- **Fleet mode: FleetMetadataCache may not reach Ready.** On clusters where
  `fleetmetadatacache` (FMC) connects to a Kuadrant-fronted MCP Gateway,
  `mcpclient.NewResilient()` (upstream `kubernaut` core) can time out
  establishing an MCP session (`context deadline exceeded`) even though
  DNS, TCP, TLS, OAuth2, and the raw MCP protocol handshake all
  independently succeed against the same live endpoint. This is an
  upstream `kubernaut` core issue, not an operator defect -- tracked at
  [kubernaut#2262](https://github.com/jordigilh/kubernaut/issues/2262).
  Non-fleet (single-cluster) deployments are unaffected.

### Fixed
- **NetworkPolicy**: Egress rules to the Kubernetes API server used the
  `KUBERNETES_SERVICE_HOST` ClusterIP (e.g. `172.30.0.1/32`) as an `ipBlock`
  CIDR. On OVN-Kubernetes, NetworkPolicy egress ACLs are evaluated against
  the **post-DNAT** destination, i.e. the real API server endpoint IP(s),
  not the ClusterIP the pod dialed -- so this rule never actually matched
  traffic, and every operand pod (`apifrontend`, `authwebhook`,
  `notification`, `remediationorchestrator`, `effectivenessmonitor`,
  `workflowexecution`, `fleetmetadatacache`, `aianalysis`,
  `signalprocessing`, ...) got `dial tcp <ClusterIP>:443: i/o timeout`
  reaching the API server whenever NetworkPolicies were enabled.
  `resolveAPIServerIPs()`/`apiServerEgressRule()` already existed in
  `internal/resources/networkpolicies.go` to resolve the real endpoint
  IPs from the `default/kubernetes` Endpoints object and use those in the
  `ipBlock` instead, but the operator's ClusterRole never granted `get` on
  `endpoints`, so every lookup returned `403 Forbidden` and silently fell
  back to the broken `KUBERNETES_SERVICE_HOST` CIDR. Added a narrowly
  scoped RBAC rule (`resources=endpoints,verbs=get,resourceNames=kubernetes`)
  and switched `resolveAPIServerIPs()` to fail closed: on a failed live
  lookup it now reuses the last successfully-resolved IPs (cached
  in-memory) rather than falling back to the ClusterIP, and only uses
  `KUBERNETES_SERVICE_HOST` -- uncached, so every later call keeps
  retrying live -- when no successful resolution has occurred yet (e.g.
  the very first reconcile). This keeps egress correct across API server
  IP changes (e.g. HA failover) without ever regressing to the
  known-ineffective ClusterIP rule once a real IP has been resolved once
- **RBAC generation**: `config/rbac/role.yaml` has not actually been
  regenerated by `make manifests` for an unknown period of time, for two
  independent, compounding reasons:
  1. The `+kubebuilder:rbac` marker block in
     `internal/controller/kubernaut_controller.go` was written as an
     unbroken comment directly above `func (*KubernautReconciler) Reconcile`
     with no blank line separating it from the function. Go's parser
     attaches such a block as that function's GoDoc, and
     `controller-tools`' marker-association logic only treats markers as
     package-level (required for `+kubebuilder:rbac`) for specific AST
     node kinds (`GenDecl`/`TypeSpec`/`Field`/`File`) or free-floating
     comments -- a `FuncDecl`'s GoDoc isn't one of them, so the entire
     block was silently discarded on every generation (verified: 0 RBAC
     rules emitted without a separating blank line + doc comment, 231
     with one added)
  2. Independently, the `manifests` Makefile target never passed
     `output:rbac:artifacts:config=...` to `controller-gen` -- only
     `output:crd:artifacts:config=...` was set. `controller-gen`'s
     default output rule for any generator without an explicit
     `output:<generator>:...` flag is `OutputToNothing`, a silent no-op,
     so RBAC output had nowhere to go regardless of (1)
  Fixed both: added the blank line + doc comment, and added
  `output:rbac:artifacts:config=config/rbac` to the `manifests` target.
  Regenerating surfaced one real pre-existing gap beyond the `endpoints`
  rule above:   `spire.spiffe.io/clusterspiffeids` permissions declared via
  marker were never in the applied ClusterRole either. Removed
  `config/rbac/spire_role.yaml` and `spire_role_binding.yaml`, a
  hand-maintained standalone `ClusterRole`/`ClusterRoleBinding` pair that
  had been added as a workaround for this same missing permission (its
  own comment misattributed the cause to "API groups not in the Go
  module's dependency graph" -- not the actual root cause above), now
  redundant and removed to avoid duplicate rules in the generated OLM
  bundle CSV
- **TLS trust (ingress/router CA)**: `fleetmetadatacache` and
  `kubernaut-console` failed TLS verification
  (`x509: certificate signed by unknown authority`) against OpenShift
  Routes (MCP Gateway, Keycloak OIDC), which are signed by the
  cluster's default IngressController CA -- a separate chain from the
  service-ca-operator's inter-service CA that the operator's existing
  `inter-service-ca` ConfigMap already covered. Added a new
  operator-computed `inter-service-trust-bundle` ConfigMap that merges
  `inter-service-ca` with `openshift-config-managed/default-ingress-cert`
  (both reads fail open, live-read pattern mirroring
  `resolveAPIServerIPs`), granted a narrowly scoped RBAC rule
  (`get`-only, `resourceNames=default-ingress-cert`) to read it, and
  repointed every component's `tls-ca` mount (console, Gateway,
  DataStorage, APIFrontend, RemediationOrchestrator,
  WorkflowExecution/AAP, EffectivenessMonitor, FleetMetadataCache, the
  migration Job, and the Gateway `AlertmanagerConfig`'s
  `ServiceMonitor`) at this new bundle instead of `inter-service-ca`
  directly, at the same mount path -- no client-side code changes
  required
- **TLS trust (MCP Gateway session, operator-only workaround)**:
  `fleetmetadatacache`'s actual MCP Gateway session transport (upstream
  `pkg/fleet/mcpclient.WithReloadableOAuth2Transport`) builds its HTTP
  transport from an unmodified `http.DefaultTransport` -- none of its
  three call sites (`cmd/gateway`, `cmd/remediationorchestrator`,
  `cmd/fleetmetadatacache`) ever call `mcpclient.WithHTTPClient` to
  inject a custom CA, so `config.yaml`'s `fleet.oauth2.tlsCAFile` only
  ever covered the separate OAuth2 token fetch, never the actual MCP
  protocol traffic itself. Set `SSL_CERT_FILE` alongside `TLS_CA_FILE`
  on every component carrying the inter-service CA env var (plus a new
  dedicated env var on FleetMetadataCache, which previously had none)
  as an operator-only workaround, since Go's `crypto/x509` additively
  extends -- rather than replaces -- the system cert pool with the file
  it names. A proper fix requires an upstream `kubernaut` core change;
  tracked separately
- **Fleet backend TLS default**: `resolveFleetConfig`'s top-level
  `tlsCAFile` (verifies `fleet.Endpoint`'s TLS, e.g.
  FleetMetadataCache's in-cluster Service, via upstream's
  Backend/Endpoint scope-check adapter) was only ever set when the
  admin configured an explicit `fleet.CASecretName` -- the common case
  of relying on the operator's own service-ca-signed endpoint got no CA
  at all. Now defaults to the trust-bundle path, matching the adjacent
  `fleet.oauth2.tlsCAFile` default
- **FleetMetadataCache readiness**: `startupProbe`/`readinessProbe`/
  `livenessProbe` all targeted the `api` port (8080), but FMC's own
  startup log (`"healthAddr":":8081"`) shows `/healthz` and `/readyz`
  are actually served on the `metrics` port (8081) -- confirmed via
  on-cluster validation of the TLS trust-bundle fix above, which left
  FMC stuck at `0/1 Ready` (`startup probe: connection refused`) even
  once otherwise healthy. Probes now target the metrics port

## [1.6.0-rc2] - 2026-08-23

### Fixed
- **Webhook**: `SingletonValidator` (the `validate-kubernaut-singleton`
  admission webhook enforcing the one-CR-per-cluster constraint) panicked
  with a nil pointer dereference on every `Kubernaut` CR `CREATE`, denying
  all installs. `cmd/main.go` constructed it as a bare struct literal and
  relied on the legacy `InjectDecoder`/`DecoderInjector` mechanism to supply
  a decoder; that auto-injection path was removed from `controller-runtime`
  several versions ago (this repo is on v0.24.1), so `decoder` stayed `nil`
  and `Handle` crashed on the first `v.decoder.Decode(...)` call. Added
  `webhook.NewSingletonValidator(client, scheme)`, the only supported
  constructor, which builds a working `admission.NewDecoder(scheme)`;
  `cmd/main.go` now uses it instead of the literal. This had zero test
  coverage at any tier prior to this fix

## [1.6.0-rc1] - 2026-08-22

### Added
- **CR**: `spec.apiFrontend.rbac.consoleAccessGroups` for the coarse-grained
  `kubernaut.ai/console` `use` RBAC gate (kubernaut#1919/#1940). When unset,
  defaults to the deduplicated union of groups already present in
  `roleBindings`, so upgrading to an AF version enforcing this gate does not
  silently deny existing deployments' console access. Set to an explicit
  empty list to opt out, or a non-empty list for independent control (#290)
- **Webhook**: AuthWebhook's `ValidatingWebhookConfiguration` now includes
  an `agentsession.validate.kubernaut.ai` entry mirroring upstream
  kubernaut's AgentSession CREATE existence gate (kubernaut#2244,
  BR-AA-KA-065.13) -- denies creation when
  `Spec.RemediationRequestRef` does not resolve to a real
  `RemediationRequest` in the same namespace

### Changed
- **BREAKING**: `spec.monitoring` (and its `enabled` field) is removed from
  the CRD entirely. OCP monitoring integration (Prometheus/AlertManager
  auto-discovery, its RBAC, and its NetworkPolicy egress) is now
  provisioned unconditionally on every reconcile; there is no spec field
  left that can disable it. This operator has no non-OCP monitoring
  backend to fall back to, and disabling monitoring used to cause
  severity-gated remediation request creation to fail closed once upstream
  kubernaut#1839 removed AF's ungrounded LLM severity fallback. See
  `docs/upgrade-1.5-to-1.6.md` and
  `docs/design/DD-273-deprecate-monitoring-disabled.md` (#273)
- **RBAC**: SignalProcessing's `ClusterRole` no longer grants any verbs on
  `remediationrequests`, matching upstream's least-privilege fix
  (kubernaut#2243, FedRAMP AC-6). SP never performs CRUD against the
  RemediationRequest CRD -- it only reads `Spec.RemediationRequestRef.Name`
  (a plain string field on its own CRD) for audit correlation
- **Images**: Bumped the 13 kubernaut-service `RELATED_IMAGE_*` env vars,
  the bundle CSV, the airgap imageset, and `dist/install.yaml` to reference
  the freshly-built upstream kubernaut `v1.6.0-rc5` images. Bumped the
  `kubernaut` Go module dependency to `v1.6.0-rc5`. Bumped `VERSION` to
  `1.6.0-rc1`. The operator's own image and bundle references remain
  tag-based (`1.6.0-rc1`) pending the tag build; a follow-up PR will pin
  them to digests once published, matching the pattern used for
  v1.5.6/v1.5.7/v1.5.8

### Fixed
- `ConsoleRoute()` now sets the `haproxy.router.openshift.io/timeout: 3600s`
  annotation, mirroring `GatewayRoute`/`APIFrontendRoute`. Without it, OCP
  HAProxy's default route timeout silently killed long-running A2A
  investigation streams mid-stream ("context canceled"), dropping the
  console's train-of-thought and hanging tool calls (#268)

### Removed
- **BREAKING**: `spec.kubernautAgent.alignmentCheck.llm.apiKey` is removed
  from the CRD. This field never had any effect -- KA resolves LLM API keys
  purely via provider-named env vars (`ANTHROPIC_API_KEY`, `OPENAI_API_KEY`,
  etc.), never from a plaintext CR field, and has no config field to bind
  a rendered `apiKey` YAML key to. Setting this field on an existing CR is
  a silent no-op both before and after this change (#237)

## [1.5.0] - 2026-06-01

### Added
- **CR**: `spec.kubernautAgent.llm.tlsCertFile`, `tlsKeyFile`, and
  `tlsClientSecretRef` for mTLS client certificate authentication to LLM
  endpoints (#154)
- **CR**: `spec.apiFrontend.metricsPort` and `healthPort` for configurable
  AF metrics and health probe ports (#153)
- **CR**: `spec.apiFrontend.auth.tokenReviewAudience` for Kubernetes
  TokenReview audience validation (FedRAMP IA-5) (#139)
- **SPIRE**: Operator creates `ClusterSPIFFEID` for API Frontend when
  `spec.apiFrontend.spire.enabled=true` and the SPIRE CRD is present (#136)
- **Webhook**: Singleton `ValidatingWebhookConfiguration` enforces the
  one-Kubernaut-CR-per-cluster constraint at admission time
- **Monitoring**: ServiceMonitors for all 11 components (Gateway,
  AIAnalysis, SignalProcessing, RemediationOrchestrator, WorkflowExecution,
  EffectivenessMonitor, Notification, AuthWebhook, plus existing AF, DS, KA)
- **NetworkPolicy**: Kubernaut Agent now has port-443 egress for external
  LLM API calls when an LLM provider is configured

### Fixed
- **MCP**: Corrected MCPServerRegistration endpoint DNS from
  `apifrontend-service` to `apifrontend` (matching the actual Service name)
- **Init containers**: Aligned fallback image digests in `common.go` with
  the digests in `manager.yaml` for PostgreSQL and UBI-minimal init
  containers
- **Error handling**: Fixed silent error swallowing in RBAC status patching
  (`kubernaut_controller.go`) and MCP resource construction
  (`mcpgateway.go`) — errors are now returned/logged instead of discarded

### Security
- **TLS**: Replaced `InsecureSkipVerify: true` on the AlertManager →
  Gateway webhook with proper CA verification via the OCP service-CA
  trust bundle
- **Admission**: Singleton webhook prevents accidental creation of
  duplicate Kubernaut CRs

### Changed
- **OLM**: Bundle regenerated for v1.5.0 with updated CRD schema
- `MCPGatewayHTTPRoute` and `MCPServerRegistration` now return errors
  instead of silently ignoring `unstructured.SetNested*` failures

## [1.4.0] - 2026-05-12

### Added
- **RBAC**: Expanded `kubernaut-agent-investigator` ClusterRole with read-only
  access to OCP and core K8s resources for incident investigation:
  - OLM: CSVs, Subscriptions, InstallPlans, OperatorGroups, CatalogSources
  - OCP platform: Routes, DeploymentConfigs, SCCs, ImageStreams, Builds
  - OCP machine management: Machines, MachineSets, MachineConfigs, MCPs
  - Core K8s: RBAC objects, admission webhooks, CRDs, PriorityClasses
- **RBAC**: Added `persistentvolumeclaims` and `horizontalpodautoscalers`
  read access to the Gateway ClusterRole for owner-chain resolution during
  signal fingerprinting (#87)
- **RBAC**: Added egress rules to `kubernaut-agent` NetworkPolicy for
  API server, data-storage, and monitoring stack (Thanos Querier TCP 9091,
  AlertManager TCP 9094) access when NetworkPolicies are enabled
- **CR**: New `spec.kubernautAgent.alignmentCheck` configuration for shadow
  agent alignment verification (enabled, timeout, maxStepTokens, LLM config)
- **CR**: New `spec.remediationOrchestrator.dryRun` and `dryRunHoldPeriod`
  for remediation dry-run mode
- **CR**: New `spec.kubernautAgent.llm.tlsCaFile` for custom CA certificates
  on LLM endpoints
- **CR**: New `spec.kubernautAgent.llm.oauth2` configuration for OAuth2-based
  LLM authentication (tokenURL, scopes, credentialsSecretRef)
- **CR**: New `spec.kubernautAgent.safety` configuration for anomaly detection
  and input sanitization (maxToolCallsPerTool, maxTotalToolCalls,
  maxRepeatedFailures, injection pattern detection, credential scrubbing)
- **CR**: New `spec.kubernautAgent.summarizer` configuration for tool output
  summarization (threshold, maxToolOutputSize)
- **Security**: Agent deployment now uses projected service account tokens
  with 1-hour TTL and audience binding instead of long-lived automounted tokens
- **UX**: `RBACProvisioned` condition now set to `False` with descriptive
  message when RBAC provisioning fails, plus Warning Event emitted
- **UX**: `AdditionalRBACBound` condition now uses `Status=False` when
  referenced ClusterRoles do not exist (was incorrectly `True`)
- **CI**: Coverage threshold enforcement (80% minimum) in test workflow
- **Docs**: RBAC troubleshooting section in deployment guide
- **Docs**: Agent cluster access summary in OLM CSV description
- **Docs**: `SECURITY.md` investigator risk assessment section
- **Docs**: `CHANGELOG.md` established for tracking security-relevant changes
- **Docs**: Installation guide updated with new CR spec fields

### Fixed
- **CRDs**: Operator now embeds CRDs from kubernaut v1.4.0 (was v1.3.1),
  ensuring new enum values like `alignment_check_failed` are applied to
  the cluster on reconciliation (#88)
- **RBAC**: Gateway SA was missing read access for `PersistentVolumeClaim`
  and `HorizontalPodAutoscaler`, causing signals to be silently dropped
  during owner-chain resolution (#87)
- **Docs**: Corrected AWX ClusterRole name in `SECURITY.md`
  (`<ns>-awx-integration` → `<ns>-workflowexecution-awx`)
- **Docs**: Updated stale test plan entries (test counts, verb descriptions,
  CI coverage claims)
