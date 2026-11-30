/*
Copyright 2026 Jordi Gil.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package resources

import (
	"strings"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	"sigs.k8s.io/yaml"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	kubernautv1alpha2 "github.com/jordigilh/kubernaut-operator/api/v1alpha2"
)

var _ = Describe("Ambient CA deployment contract (#2545)", func() {
	It("UT-TLS-2545-OP-001 [AC-6, CM-7; SOC2 CC7.2; ASVS V15.2.5]: does not declare legacy ambient env vars or ambient-only writable volumes", func() {
		kn := testKubernaut()
		knV2 := testKnV2(kn)
		builders := []struct {
			name  string
			build func() (*appsv1.Deployment, error)
		}{
			{name: "gateway", build: func() (*appsv1.Deployment, error) { return GatewayDeployment(kn, knV2) }},
			{name: "datastorage", build: func() (*appsv1.Deployment, error) { return DataStorageDeployment(kn) }},
			{name: "aianalysis", build: func() (*appsv1.Deployment, error) { return AIAnalysisDeployment(kn, knV2) }},
			{name: "signalprocessing", build: func() (*appsv1.Deployment, error) { return SignalProcessingDeployment(kn, knV2) }},
			{name: "remediationorchestrator", build: func() (*appsv1.Deployment, error) { return RemediationOrchestratorDeployment(kn, knV2) }},
			{name: "workflowexecution", build: func() (*appsv1.Deployment, error) { return WorkflowExecutionDeployment(kn, knV2) }},
			{name: "effectivenessmonitor", build: func() (*appsv1.Deployment, error) { return EffectivenessMonitorDeployment(kn, knV2) }},
			{name: "notification", build: func() (*appsv1.Deployment, error) { return NotificationDeployment(kn, knV2) }},
			{name: "authwebhook", build: func() (*appsv1.Deployment, error) { return AuthWebhookDeployment(kn, knV2) }},
			{name: "kubernautagent", build: func() (*appsv1.Deployment, error) { return KubernautAgentDeployment(kn, knV2) }},
			{name: "apifrontend", build: func() (*appsv1.Deployment, error) { return APIFrontendDeployment(kn, knV2) }},
		}

		for _, entry := range builders {
			dep, err := entry.build()
			Expect(err).NotTo(HaveOccurred(), entry.name)

			for _, env := range dep.Spec.Template.Spec.Containers[0].Env {
				Expect([]string{"SSL_CERT_FILE", "SSL_CERT_DIR", "TLS_CA_FILE"}).NotTo(ContainElement(env.Name), entry.name)
			}
			for _, volume := range dep.Spec.Template.Spec.Volumes {
				Expect([]string{"ambient-tmp", "combined-ca"}).NotTo(ContainElement(volume.Name), entry.name)
			}
			for _, mount := range dep.Spec.Template.Spec.Containers[0].VolumeMounts {
				Expect(mount.MountPath).NotTo(Equal("/var/run/kubernaut/ambient-tmp"), entry.name)
			}
		}
	})

	It("UT-TLS-2545-OP-002 [SC-8, SC-13; SOC2 CC7.2; ASVS V12.3.1]: renders runtime tlsCaFile for every shared-TLS bootstrap service", func() {
		kn := testKubernaut()
		knV2 := testKnV2(kn)
		builders := []struct {
			name  string
			key   string
			build func() (*corev1.ConfigMap, error)
		}{
			{name: "aianalysis", key: "config.yaml", build: func() (*corev1.ConfigMap, error) { return AIAnalysisConfigMap(kn, knV2) }},
			{name: "signalprocessing", key: "config.yaml", build: func() (*corev1.ConfigMap, error) { return SignalProcessingConfigMap(kn, knV2) }},
			{name: "remediationorchestrator", key: "remediationorchestrator.yaml", build: func() (*corev1.ConfigMap, error) { return RemediationOrchestratorConfigMap(kn, knV2) }},
			{name: "workflowexecution", key: "workflowexecution.yaml", build: func() (*corev1.ConfigMap, error) { return WorkflowExecutionConfigMap(kn, knV2) }},
			{name: "notification", key: "config.yaml", build: func() (*corev1.ConfigMap, error) { return NotificationControllerConfigMap(kn, knV2) }},
			{name: "authwebhook", key: "authwebhook.yaml", build: func() (*corev1.ConfigMap, error) { return AuthWebhookConfigMap(kn, knV2) }},
		}

		for _, entry := range builders {
			configMap, err := entry.build()
			Expect(err).NotTo(HaveOccurred(), entry.name)
			var config struct {
				TLSCAFile string `yaml:"tlsCaFile"`
			}
			Expect(yaml.Unmarshal([]byte(configMap.Data[entry.key]), &config)).To(Succeed(), entry.name)
			Expect(config.TLSCAFile).To(Equal(InterServiceTLSCAFileFor(knV2)), entry.name)
		}
	})

	// #571: two locations still render legacy ambient-CA shapes because
	// their elimination is blocked on upstream runtime changes (the pinned
	// oauth2-proxy image; the upstream AAP-scoped CA gap). The former FMC
	// exception (E-3) was eliminated via upstream kubernaut#2540. The
	// retained paths are held under the documented threat-model exception
	// register in docs/security/ISSUE-571-AMBIENT-CA-EXCEPTIONS.md and must
	// hold the exception shape the register allows: init-isolated assembly,
	// memory-backed staging, read-only exposure to the long-running
	// container.
	const testProviderLogoutURL = "https://idp.example.com/logout?id_token_hint={id_token}"

	Context("documented ambient CA exceptions (#571)", func() {

		findVolume := func(dep *appsv1.Deployment, name string) *corev1.Volume {
			for i := range dep.Spec.Template.Spec.Volumes {
				if dep.Spec.Template.Spec.Volumes[i].Name == name {
					return &dep.Spec.Template.Spec.Volumes[i]
				}
			}
			return nil
		}

		isInitOnly := func(dep *appsv1.Deployment, name string) bool {
			for _, c := range dep.Spec.Template.Spec.Containers {
				if c.Name == name {
					return false
				}
			}
			for _, c := range dep.Spec.Template.Spec.InitContainers {
				if c.Name == name {
					return true
				}
			}
			return false
		}

		It("UT-TLS-571-001 [AC-6, CM-7; SOC2 CC7.2; ASVS V15.2.5]: WorkflowExecution AAP combined-ca holds the documented exception shape", func() {
			kn := testKubernaut()
			knV2 := testKnV2(kn)
			kn.Spec.WorkflowExecution.Ansible.CACertSecretRef = &kubernautv1alpha2.CACertSecretRef{Name: "aap-ca-secret"}
			dep, err := WorkflowExecutionDeployment(kn, knV2)
			Expect(err).NotTo(HaveOccurred())

			combined := findVolume(dep, testVolumeCombinedCA)
			Expect(combined).NotTo(BeNil(), "the AAP CA exception renders the combined-ca volume")
			Expect(combined.EmptyDir).NotTo(BeNil())
			Expect(combined.EmptyDir.Medium).To(Equal(corev1.StorageMediumMemory),
				"the combined-ca staging volume must be memory-backed so a compromised process gains no disk-backed persistence location")
			Expect(combined.EmptyDir.SizeLimit).To(Equal(ambientCAStagingSizeLimit),
				"the combined-ca staging volume must be bounded")
			Expect(combined.EmptyDir.SizeLimit.Cmp(resource.MustParse("1Mi"))).To(BeZero(),
				"the staging bound is the single agreed register number (1Mi, #690 review settlement)")
			Expect(isInitOnly(dep, "build-ca-bundle")).To(BeTrue(),
				"CA assembly must run only in the init container, never in the long-running container")
			for _, c := range dep.Spec.Template.Spec.Containers {
				for _, env := range c.Env {
					Expect([]string{"SSL_CERT_FILE", "SSL_CERT_DIR"}).NotTo(ContainElement(env.Name),
						c.Name+" must not statically declare ambient trust env; tlsCaFile flows through the runtime adapter")
				}
				for _, m := range c.VolumeMounts {
					if m.Name == "combined-ca" {
						Expect(m.ReadOnly).To(BeTrue(),
							"the long-running container must only read the assembled bundle")
					}
				}
			}
		})

		It("UT-TLS-571-002 [AC-6, CM-7; SOC2 CC7.2; ASVS V15.2.5]: Console logout combined-ca holds the documented exception shape", func() {
			kn := testKubernautWithConsole()
			kn.Spec.Console.Auth.ProviderLogoutURL = testProviderLogoutURL
			dep, err := ConsoleDeployment(kn)
			Expect(err).NotTo(HaveOccurred())

			combined := findVolume(dep, testVolumeCombinedCA)
			Expect(combined).NotTo(BeNil(), "the oauth2-proxy backend-logout exception renders the combined-ca volume")
			Expect(combined.EmptyDir).NotTo(BeNil())
			Expect(combined.EmptyDir.Medium).To(Equal(corev1.StorageMediumMemory),
				"the combined-ca staging volume must be memory-backed so a compromised process gains no disk-backed persistence location")
			Expect(combined.EmptyDir.SizeLimit).To(Equal(ambientCAStagingSizeLimit),
				"the combined-ca staging volume must be bounded")
			Expect(isInitOnly(dep, "build-ca-bundle")).To(BeTrue(),
				"CA assembly must run only in the init container, never in the long-running console containers")
			for _, c := range dep.Spec.Template.Spec.Containers {
				for _, m := range c.VolumeMounts {
					if m.Name == "combined-ca" {
						Expect(m.ReadOnly).To(BeTrue(),
							"the long-running container must only read the assembled bundle")
					}
				}
			}
		})

		// UT-TLS-571-003 (revised, #571 E-3 elimination): FMC's MCP Gateway
		// session trust is the scoped, reloadable mcpGateway.tlsCAFile config
		// field (upstream kubernaut#2540, present in the pinned rc29+ images),
		// not a static SSL_CERT_FILE env var. The former exception is closed:
		// FMC now holds the same runtime-adapter contract as the 11 core
		// Deployments, with no ambient env and no writable volume at all.
		It("UT-TLS-571-003 [AC-6, CM-7; SOC2 CC7.2; ASVS V15.2.5]: FleetMetadataCache trusts the MCP Gateway via the scoped tlsCAFile config field, not ambient env", func() {
			kn, knV2 := testKubernautWithFMC()
			dep, err := FleetMetadataCacheDeployment(kn, knV2)
			Expect(err).NotTo(HaveOccurred())

			for _, c := range append(dep.Spec.Template.Spec.Containers, dep.Spec.Template.Spec.InitContainers...) {
				for _, env := range c.Env {
					Expect([]string{"SSL_CERT_FILE", "SSL_CERT_DIR", "TLS_CA_FILE"}).NotTo(ContainElement(env.Name),
						c.Name+" must not statically declare ambient trust env (E-3 eliminated: kubernaut#2540 delivers the scoped mcpGateway.tlsCAFile lane)")
				}
			}
			for _, v := range dep.Spec.Template.Spec.Volumes {
				Expect(v.EmptyDir).To(BeNil(),
					v.Name+" must not be a writable volume: FMC holds read-only file trust with no CA assembly")
			}
			for _, c := range dep.Spec.Template.Spec.Containers {
				for _, m := range c.VolumeMounts {
					Expect(m.ReadOnly).To(BeTrue(),
						c.Name+" mounts "+m.Name+" read-only: all FMC trust material is read-only")
				}
			}

			// The scoped trust lane must actually be rendered: the ConfigMap
			// carries mcpGateway.tlsCAFile pointing at the read-only
			// inter-service CA file, which upstream's
			// mcpclient.WithMCPGatewayTLSCAFile consumes as a reloadable
			// CA-aware transport (fail-closed on an unreadable CA file).
			cm, cmErr := FleetMetadataCacheConfigMap(kn, knV2)
			Expect(cmErr).NotTo(HaveOccurred())
			var cfg fleetMetadataCacheConfigYAML
			Expect(yaml.Unmarshal([]byte(cm.Data["config.yaml"]), &cfg)).To(Succeed())
			Expect(cfg.MCPGateway.TLSCAFile).To(Equal(InterServiceTLSCAFileFor(knV2)),
				"the MCP Gateway session trust must default to the read-only inter-service CA file")
		})

		It("UT-TLS-571-004 [AC-6, CM-7; SOC2 CC7.2; ASVS V15.2.5]: no operand renders a disk-backed combined-ca volume (negative)", func() {
			kn := testKubernaut()
			knV2 := testKnV2(kn)
			knConsole := testKubernautWithConsole()
			knConsole.Spec.Console.Auth.ProviderLogoutURL = testProviderLogoutURL
			builders := []struct {
				name  string
				build func() (*appsv1.Deployment, error)
			}{
				{name: "workflowexecution+aap-ca", build: func() (*appsv1.Deployment, error) {
					k := testKubernaut()
					k.Spec.WorkflowExecution.Ansible.CACertSecretRef = &kubernautv1alpha2.CACertSecretRef{Name: "aap-ca-secret"}
					return WorkflowExecutionDeployment(k, testKnV2(k))
				}},
				{name: "console+logout", build: func() (*appsv1.Deployment, error) { return ConsoleDeployment(knConsole) }},
				{name: "fleetmetadatacache", build: func() (*appsv1.Deployment, error) { return FleetMetadataCacheDeployment(kn, knV2) }},
			}
			for _, entry := range builders {
				dep, err := entry.build()
				Expect(err).NotTo(HaveOccurred(), entry.name)
				for i := range dep.Spec.Template.Spec.Volumes {
					v := dep.Spec.Template.Spec.Volumes[i]
					if v.Name == testVolumeCombinedCA {
						Expect(v.EmptyDir).NotTo(BeNil(), entry.name)
						Expect(v.EmptyDir.Medium).To(Equal(corev1.StorageMediumMemory), entry.name,
							"any retained combined-ca staging volume must be memory-backed")
						Expect(v.EmptyDir.SizeLimit).To(Equal(ambientCAStagingSizeLimit), entry.name,
							"any retained combined-ca staging volume must be bounded")
					}
				}
			}
		})
	})

	// UT-TLS-571-006: the operand-side mirror of upstream kubernaut#2548's
	// rendered-bundle contract (UT-TLS-2548-001..009), applied to the
	// Deployments the operator renders at runtime from the Kubernaut CR.
	// Contract: (1) no statically injected SSL_CERT_FILE/SSL_CERT_DIR/
	// TLS_CA_FILE env anywhere (ambient trust is runtime-owned per
	// DD-TLS-001); (2) CA/TLS material is mounted read-only from
	// secret/configMap/projected backing, never writable or disk-backed —
	// the only exception is the register's E-1/E-2 combined-ca staging
	// (memory-backed, bounded, init-only assembly, read-only to every
	// long-running container).
	It("UT-TLS-571-006 [AC-6, CM-7, SC-8; SOC2 CC7.2; ASVS V15.2.5]: every operand Deployment holds the TLS writable-directory contract", func() {
		kn := testKubernaut()
		knV2 := testKnV2(kn)
		knConsole := testKubernautWithConsole()
		knConsoleLogout := testKubernautWithConsole()
		knConsoleLogout.Spec.Console.Auth.ProviderLogoutURL = testProviderLogoutURL
		knAAP := testKubernaut()
		knAAP.Spec.WorkflowExecution.Ansible.CACertSecretRef = &kubernautv1alpha2.CACertSecretRef{Name: "aap-ca-secret"}
		knFMC, knV2FMC := testKubernautWithFMC()

		builders := []struct {
			name  string
			build func() (*appsv1.Deployment, error)
		}{
			{name: "gateway", build: func() (*appsv1.Deployment, error) { return GatewayDeployment(kn, knV2) }},
			{name: "datastorage", build: func() (*appsv1.Deployment, error) { return DataStorageDeployment(kn) }},
			{name: "aianalysis", build: func() (*appsv1.Deployment, error) { return AIAnalysisDeployment(kn, knV2) }},
			{name: "signalprocessing", build: func() (*appsv1.Deployment, error) { return SignalProcessingDeployment(kn, knV2) }},
			{name: "remediationorchestrator", build: func() (*appsv1.Deployment, error) { return RemediationOrchestratorDeployment(kn, knV2) }},
			{name: "workflowexecution", build: func() (*appsv1.Deployment, error) { return WorkflowExecutionDeployment(kn, knV2) }},
			{name: "workflowexecution+aap-ca", build: func() (*appsv1.Deployment, error) { return WorkflowExecutionDeployment(knAAP, testKnV2(knAAP)) }},
			{name: "effectivenessmonitor", build: func() (*appsv1.Deployment, error) { return EffectivenessMonitorDeployment(kn, knV2) }},
			{name: "notification", build: func() (*appsv1.Deployment, error) { return NotificationDeployment(kn, knV2) }},
			{name: "authwebhook", build: func() (*appsv1.Deployment, error) { return AuthWebhookDeployment(kn, knV2) }},
			{name: "kubernautagent", build: func() (*appsv1.Deployment, error) { return KubernautAgentDeployment(kn, knV2) }},
			{name: "apifrontend", build: func() (*appsv1.Deployment, error) { return APIFrontendDeployment(kn, knV2) }},
			{name: "console", build: func() (*appsv1.Deployment, error) { return ConsoleDeployment(knConsole) }},
			{name: "console+logout", build: func() (*appsv1.Deployment, error) { return ConsoleDeployment(knConsoleLogout) }},
			{name: "fleetmetadatacache", build: func() (*appsv1.Deployment, error) { return FleetMetadataCacheDeployment(knFMC, knV2FMC) }},
		}

		// caMaterialTokens mirrors upstream #2548's token heuristic: a path
		// or volume name is CA/TLS material when any of its tokens is one
		// of these markers. /etc/ssl is always CA material.
		caMaterialTokens := func(s string) bool {
			if strings.HasPrefix(s, "/etc/ssl") {
				return true
			}
			for _, tok := range strings.FieldsFunc(strings.ToLower(s), func(r rune) bool {
				return (r < 'a' || r > 'z') && (r < '0' || r > '9')
			}) {
				switch tok {
				case "ca", "cert", "certs", "pki", "ssl", "tls", "x509":
					return true
				}
			}
			return false
		}

		// Register-sanctioned env allowlist: E-1's oauth2-proxy
		// SSL_CERT_FILE is the only mechanism keeping provider logout
		// certificate-verified against self-signed IdP CAs on the pinned
		// image (oauth2-proxy#3621). Every other operand container must
		// hold the runtime-owned ambient env contract.
		allowedAmbientEnv := map[string]string{
			"console+logout/oauth2-proxy": "SSL_CERT_FILE",
		}

		// assertNoAmbientEnv asserts the DD-TLS-001 env policy for one
		// container list: no statically declared SSL_CERT_FILE/SSL_CERT_DIR/
		// TLS_CA_FILE outside the E-1 allowlist.
		assertNoAmbientEnv := func(entryName string, containers []corev1.Container) {
			for _, c := range containers {
				for _, env := range c.Env {
					if allowedAmbientEnv[entryName+"/"+c.Name] == env.Name {
						continue
					}
					Expect([]string{"SSL_CERT_FILE", "SSL_CERT_DIR", "TLS_CA_FILE"}).NotTo(ContainElement(env.Name),
						entryName+"/"+c.Name+": ambient trust env is runtime-owned (DD-TLS-001)")
				}
			}
		}

		// assertCAMaterialMounts asserts the CA/TLS mount hygiene for one
		// container list: CA/TLS-material mounts are read-only and
		// secret/configMap/projected-backed. The E-1/E-2 combined-ca
		// exception lane must be memory-backed and bounded; long-running
		// containers may only read it — the init-only assembly container
		// is the one permitted writer, kept explicit via longRunning=false.
		assertCAMaterialMounts := func(entryName string, containers []corev1.Container, volumes map[string]corev1.Volume, longRunning bool) {
			for _, c := range containers {
				for _, m := range c.VolumeMounts {
					v, known := volumes[m.Name]
					Expect(known).To(BeTrue(), entryName+"/"+c.Name+" mounts unknown volume "+m.Name)

					if v.Name == testVolumeCombinedCA {
						if !longRunning {
							// init-only assembly: the one permitted writer
							continue
						}
						Expect(v.EmptyDir).NotTo(BeNil(), entryName+": combined-ca must be emptyDir-backed")
						Expect(v.EmptyDir.Medium).To(Equal(corev1.StorageMediumMemory), entryName+": combined-ca staging must be memory-backed (no disk persistence)")
						Expect(v.EmptyDir.SizeLimit).NotTo(BeNil(), entryName+": combined-ca staging must be bounded")
						Expect(v.EmptyDir.SizeLimit.Value()).To(BeNumerically(">", 0), entryName+": combined-ca staging bound must be positive")
						Expect(m.ReadOnly).To(BeTrue(), entryName+"/"+c.Name+": long-running containers must only read combined-ca")
						continue
					}

					if caMaterialTokens(m.MountPath) || caMaterialTokens(m.Name) {
						Expect(m.ReadOnly).To(BeTrue(),
							entryName+"/"+c.Name+": CA/TLS material mount "+m.Name+" ("+m.MountPath+") must be read-only")
						Expect([]bool{v.Secret != nil, v.ConfigMap != nil, v.Projected != nil}).To(ContainElement(true),
							entryName+"/"+c.Name+": CA/TLS material volume "+m.Name+" must be secret/configMap/projected-backed, never emptyDir/hostPath/PVC")
					}
				}
			}
		}

		for _, entry := range builders {
			dep, err := entry.build()
			Expect(err).NotTo(HaveOccurred(), entry.name)

			volumes := map[string]corev1.Volume{}
			for _, v := range dep.Spec.Template.Spec.Volumes {
				volumes[v.Name] = v
			}

			assertNoAmbientEnv(entry.name, dep.Spec.Template.Spec.Containers)
			assertNoAmbientEnv(entry.name, dep.Spec.Template.Spec.InitContainers)

			// Long-running containers: CA/TLS material is read-only and
			// secret/configMap/projected-backed (or the E-1/E-2 combined-ca
			// exception lane, read-only here).
			assertCAMaterialMounts(entry.name, dep.Spec.Template.Spec.Containers, volumes, true)

			// Init containers: same backing hygiene applies (e.g. EM's
			// wait-for-service-ca mounts a read-only ConfigMap); the
			// combined-ca assembly mount is the one permitted writer.
			assertCAMaterialMounts(entry.name, dep.Spec.Template.Spec.InitContainers, volumes, false)
		}
	})
})
