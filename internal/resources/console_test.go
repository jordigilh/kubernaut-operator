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
	"fmt"
	"os"
	"strings"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/utils/ptr"
	sigsyaml "sigs.k8s.io/yaml"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	kubernautv1alpha2 "github.com/jordigilh/kubernaut-operator/api/v1alpha2"
)

func testKubernautWithConsole() *kubernautv1alpha2.Kubernaut {
	kn := testKubernaut()
	kn.Spec.Console = kubernautv1alpha2.ConsoleSpec{
		Enabled: ptr.To(true),
		Auth:    kubernautv1alpha2.ConsoleAuthSpec{SecretName: "console-oidc-creds", RedirectURL: "https://console.example.com/oauth2/callback"},
	}
	return kn
}

// nginxLocationBlock extracts the named location block from a rendered
// server.conf so assertions can be scoped to that block rather than the
// whole file. It terminates at the first "\n}\n" and assumes the location
// blocks contain no multi-line nested braces (the only inner braces,
// limit_except GET { deny all; } and limit_except POST { deny all; }, are
// single-line). Returns "" when the marker is absent; callers must assert
// non-emptiness so a renamed marker fails loudly.
func nginxLocationBlock(serverConf, marker string) string {
	start := strings.Index(serverConf, marker)
	if start < 0 {
		return ""
	}
	end := strings.Index(serverConf[start:], "\n}\n")
	if end < 0 {
		return serverConf[start:]
	}
	return serverConf[start : start+end+3]
}

var _ = Describe("Console Resources", func() {

	Context("ConsoleDeployment", func() {
		It("UT-EXP-565-CONSOLE-003 [AC-6, SC-8, SI-10; SOC2 CC6.1, CC8.1; ASVS v5.0.0-V2.2.1, v5.0.0-V12.2.1]: rejects a missing administrator-owned callback before deployment", func() {
			kn := testKubernautWithConsole()
			kn.Spec.Console.Auth.RedirectURL = ""

			dep, err := ConsoleDeployment(kn)
			Expect(dep).To(BeNil())
			Expect(err).To(MatchError(ContainSubstring("redirectURL")))
		})

		It("UT-CD-01 [CM-6, CC8.1]: rejects deployment when container image is unresolvable", func() {
			kn := testKubernautWithConsole()
			saved := os.Getenv("RELATED_IMAGE_CONSOLE")
			Expect(os.Unsetenv("RELATED_IMAGE_CONSOLE")).To(Succeed())
			defer func() { Expect(os.Setenv("RELATED_IMAGE_CONSOLE", saved)).To(Succeed()) }()

			dep, err := ConsoleDeployment(kn)
			Expect(err).To(HaveOccurred())
			Expect(dep).To(BeNil())
			Expect(err.Error()).To(ContainSubstring("console"))
		})

		It("UT-CD-02 [IA-5, CC6.1]: rejects deployment when the issuer is empty", func() {
			kn := testKubernautWithConsole()
			kn.Spec.APIFrontend.Auth.IssuerURL = ""
			kn.Spec.APIFrontend.Auth.JWTProviders = nil

			dep, err := ConsoleDeployment(kn)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("effective OIDC issuer"))
			Expect(dep).To(BeNil())
		})

		It("propagates an explicit issuer override identically to Console and API Frontend", func() {
			const issuer = "https://idp.example.com/realms/kubernaut-demo"
			kn := testKubernautWithConsole()
			kn.Spec.APIFrontend.Auth.IssuerURL = issuer

			dep, err := ConsoleDeployment(kn)
			Expect(err).NotTo(HaveOccurred())
			Expect(dep.Spec.Template.Spec.Containers[0].Args).NotTo(ContainElement("--oidc-issuer-url=" + issuer))
			oauth2ConfigMap, err := ConsoleOAuth2ProxyConfigMap(kn)
			Expect(err).NotTo(HaveOccurred())
			var config consoleOAuth2ProxyConfigYAML
			Expect(sigsyaml.Unmarshal([]byte(oauth2ConfigMap.Data["oauth2-proxy.yaml"]), &config)).To(Succeed())
			Expect(config.Providers[0].OIDCConfig.IssuerURL).To(Equal(issuer))

			cm, err := APIFrontendConfigMap(kn, testKnV2(kn))
			Expect(err).NotTo(HaveOccurred())
			Expect(cm.Data["config.yaml"]).To(ContainSubstring("issuerURL: " + issuer))
		})

		It("uses the first validated provider as the Console issuer in multi-provider mode", func() {
			const issuer = "https://secondary.example.com"
			kn := testKubernautWithConsole()
			kn.Spec.APIFrontend.Auth.IssuerURL = ""
			kn.Spec.APIFrontend.Auth.JWTProviders = []kubernautv1alpha2.JWTProviderSpec{
				{
					Name:      "secondary",
					IssuerURL: issuer,
					JWKSURL:   "https://secondary.example.com/keys",
					Audiences: []string{"kubernaut-console"},
				},
			}

			dep, err := ConsoleDeployment(kn)
			Expect(err).NotTo(HaveOccurred())
			Expect(dep.Spec.Template.Spec.Containers[0].Args).NotTo(ContainElement("--oidc-issuer-url=" + issuer))
			oauth2ConfigMap, err := ConsoleOAuth2ProxyConfigMap(kn)
			Expect(err).NotTo(HaveOccurred())
			var config consoleOAuth2ProxyConfigYAML
			Expect(sigsyaml.Unmarshal([]byte(oauth2ConfigMap.Data["oauth2-proxy.yaml"]), &config)).To(Succeed())
			Expect(config.Providers[0].OIDCConfig.IssuerURL).To(Equal(issuer))

			cm, err := APIFrontendConfigMap(kn, testKnV2(kn))
			Expect(err).NotTo(HaveOccurred())
			data := cm.Data["config.yaml"]
			Expect(data).To(ContainSubstring("issuerURL: " + issuer))
			Expect(data).To(ContainSubstring("name: secondary"))
		})

		It("UT-CD-483-001 [AC-12, CC6.1/CC6.3; ASVS V3.3/V7.2.1]: renders the provider logout URL only in oauth2-proxy", func() {
			const logoutURL = "https://idp.example.com/realms/kubernaut/protocol/openid-connect/logout?id_token_hint={id_token}"
			kn := testKubernautWithConsole()
			kn.Spec.Console.Auth.ProviderLogoutURL = logoutURL

			dep, err := ConsoleDeployment(kn)
			Expect(err).NotTo(HaveOccurred())

			oauth2 := dep.Spec.Template.Spec.Containers[0]
			Expect(oauth2.Args).NotTo(ContainElement("--backend-logout-url=" + logoutURL))
			configMap, err := ConsoleOAuth2ProxyConfigMap(kn)
			Expect(err).NotTo(HaveOccurred())
			var config consoleOAuth2ProxyConfigYAML
			Expect(sigsyaml.Unmarshal([]byte(configMap.Data["oauth2-proxy.yaml"]), &config)).To(Succeed())
			Expect(config.Providers).To(HaveLen(1))
			Expect(config.Providers[0].BackendLogoutURL).To(Equal(logoutURL))
			Expect(oauth2.Env).To(ContainElement(corev1.EnvVar{Name: "SSL_CERT_FILE", Value: "/etc/ssl/combined/ca-bundle.crt"}))
			Expect(oauth2.VolumeMounts).To(ContainElement(corev1.VolumeMount{
				Name: "combined-ca", MountPath: "/etc/ssl/combined", ReadOnly: true,
			}))

			Expect(dep.Spec.Template.Spec.InitContainers).To(HaveLen(1))
			init := dep.Spec.Template.Spec.InitContainers[0]
			Expect(init.Name).To(Equal("build-ca-bundle"))
			Expect(init.Image).To(Equal("registry.access.redhat.com/ubi10/ubi-minimal:latest"))
			Expect(init.Command).To(ContainElement(ContainSubstring("/etc/pki/ca-trust/extracted/pem/tls-ca-bundle.pem")))
			Expect(init.Command).To(ContainElement(ContainSubstring("\"$1\"")))
			Expect(init.Command).To(ContainElement(InterServiceTLSCAFileFor(kn)))
			Expect(init.Command).To(ContainElement(ContainSubstring("/combined/ca-bundle.crt")))
			Expect(init.VolumeMounts).To(ContainElements(
				corev1.VolumeMount{Name: "tls-ca", MountPath: "/etc/tls-ca", ReadOnly: true},
				corev1.VolumeMount{Name: "combined-ca", MountPath: "/combined"},
			))
			// #571: the combined-ca exception is memory-backed and bounded (no
			// disk-backed persistence location for staged trust material).
			Expect(dep.Spec.Template.Spec.Volumes).To(ContainElements(
				corev1.Volume{Name: "combined-ca", VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{
					Medium:    corev1.StorageMediumMemory,
					SizeLimit: ambientCAStagingSizeLimit,
				}}},
			))
		})

		It("UT-CD-483-002 [AC-6; ASVS V5/V8]: rejects unsafe logout URLs when the builder is called directly", func() {
			for _, value := range []string{
				"http://idp.example.com/logout?id_token_hint={id_token}",
				"https://other.example.com/logout?id_token_hint={id_token}",
				"https://idp.example.com/logout#fragment",
				"https://idp.example.com/logout?rd=https://console.example.com",
			} {
				kn := testKubernautWithConsole()
				kn.Spec.Console.Auth.ProviderLogoutURL = value

				dep, err := ConsoleDeployment(kn)
				Expect(err).To(HaveOccurred(), value)
				Expect(err.Error()).To(ContainSubstring("providerLogoutURL"), value)
				Expect(dep).To(BeNil(), value)
			}
		})

		It("UT-CD-483-003 [SC-8; ASVS V8]: fails closed when the CA-bundle init image is unavailable", func() {
			const logoutURL = "https://idp.example.com/logout?id_token_hint={id_token}"
			kn := testKubernautWithConsole()
			kn.Spec.Console.Auth.ProviderLogoutURL = logoutURL
			saved, hadImage := os.LookupEnv("RELATED_IMAGE_INIT_UBI_MINIMAL")
			Expect(os.Unsetenv("RELATED_IMAGE_INIT_UBI_MINIMAL")).To(Succeed())
			defer func() {
				if hadImage {
					Expect(os.Setenv("RELATED_IMAGE_INIT_UBI_MINIMAL", saved)).To(Succeed())
					return
				}
				Expect(os.Unsetenv("RELATED_IMAGE_INIT_UBI_MINIMAL")).To(Succeed())
			}()

			dep, err := ConsoleDeployment(kn)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("init-ubi-minimal"))
			Expect(dep).To(BeNil())
		})

		It("UT-CD-03 [IA-5, CC6.1]: rejects deployment when auth secret name is missing", func() {
			kn := testKubernautWithConsole()
			kn.Spec.Console.Auth.SecretName = ""

			dep, err := ConsoleDeployment(kn)
			Expect(err).To(HaveOccurred())
			Expect(dep).To(BeNil())
			Expect(err.Error()).To(ContainSubstring("secretName"))
		})

		It("UT-CD-04 [SC-7, CC6.6]: produces hardened pod spec with oauth2-proxy sidecar", func() {
			kn := testKubernautWithConsole()

			dep, err := ConsoleDeployment(kn)
			Expect(err).NotTo(HaveOccurred())
			Expect(dep).NotTo(BeNil())

			Expect(dep.Name).To(Equal(ComponentConsole))
			Expect(dep.Namespace).To(Equal(testSystemNamespace))
			Expect(dep.Spec.Replicas).To(Equal(ptr.To(int32(1))))

			spec := dep.Spec.Template.Spec

			Expect(spec.SecurityContext).NotTo(BeNil())
			Expect(*spec.SecurityContext.RunAsNonRoot).To(BeTrue())
			Expect(spec.SecurityContext.SeccompProfile.Type).To(Equal(corev1.SeccompProfileTypeRuntimeDefault))

			Expect(spec.Containers).To(HaveLen(2))

			oauth2 := spec.Containers[0]
			Expect(oauth2.Name).To(Equal("oauth2-proxy"))
			Expect(oauth2.Image).To(Equal("quay.io/oauth2-proxy/oauth2-proxy@sha256:8498b0d0ef0a7b29686414000a08aee467f02d0299c9ed1e006a8f33fc017916"))
			Expect(*oauth2.SecurityContext.ReadOnlyRootFilesystem).To(BeTrue())
			Expect(*oauth2.SecurityContext.AllowPrivilegeEscalation).To(BeFalse())
			Expect(oauth2.SecurityContext.RunAsUser).To(BeNil(), "hardcoded RunAsUser breaks OCP restricted SCC")
			Expect(oauth2.Resources.Requests[corev1.ResourceCPU]).To(Equal(resource.MustParse("100m")))
			Expect(oauth2.Resources.Requests[corev1.ResourceMemory]).To(Equal(resource.MustParse("128Mi")))
			Expect(oauth2.Resources.Limits[corev1.ResourceCPU]).To(Equal(resource.MustParse("500m")))
			Expect(oauth2.Resources.Limits[corev1.ResourceMemory]).To(Equal(resource.MustParse("256Mi")))
			Expect(oauth2.Ports).To(HaveLen(1))
			Expect(oauth2.Ports[0].ContainerPort).To(Equal(consoleProxyPort))
			Expect(oauth2.Env).To(HaveLen(3))
			for _, env := range oauth2.Env {
				Expect(env.ValueFrom.SecretKeyRef.Name).To(Equal("console-oidc-creds"))
			}
			Expect(oauth2.ReadinessProbe).NotTo(BeNil())
			Expect(oauth2.LivenessProbe).NotTo(BeNil())

			console := spec.Containers[1]
			Expect(console.Name).To(Equal("console"))
			Expect(console.Image).To(Equal("quay.io/kubernaut-ai/console:v1.3.0"))
			Expect(console.ImagePullPolicy).To(Equal(corev1.PullIfNotPresent))
			Expect(*console.SecurityContext.AllowPrivilegeEscalation).To(BeFalse())
			Expect(console.SecurityContext.RunAsUser).To(BeNil(), "hardcoded RunAsUser breaks OCP restricted SCC")
			Expect(console.Resources.Requests[corev1.ResourceCPU]).To(Equal(resource.MustParse("100m")))
			Expect(console.Resources.Requests[corev1.ResourceMemory]).To(Equal(resource.MustParse("128Mi")))
			Expect(console.Resources.Limits[corev1.ResourceCPU]).To(Equal(resource.MustParse("500m")))
			Expect(console.Resources.Limits[corev1.ResourceMemory]).To(Equal(resource.MustParse("256Mi")))
			Expect(console.VolumeMounts).To(HaveLen(4))

			Expect(spec.Volumes).To(HaveLen(4))
			Expect(spec.Volumes[0].Name).To(Equal("nginx-tmp"))
			Expect(spec.Volumes[1].Name).To(Equal("nginx-config"))
			Expect(spec.Volumes[1].ConfigMap.Name).To(Equal(ComponentConsole + "-nginx"))
			Expect(spec.Volumes[2].Name).To(Equal("tls-ca"))
		})

		It("applies spec.console.resources to both long-running containers", func() {
			kn := testKubernautWithConsole()
			kn.Spec.Console.Resources = corev1.ResourceRequirements{
				Requests: corev1.ResourceList{
					corev1.ResourceCPU:    resource.MustParse("250m"),
					corev1.ResourceMemory: resource.MustParse("256Mi"),
				},
				Limits: corev1.ResourceList{
					corev1.ResourceCPU:    resource.MustParse("750m"),
					corev1.ResourceMemory: resource.MustParse("512Mi"),
				},
			}

			dep, err := ConsoleDeployment(kn)
			Expect(err).NotTo(HaveOccurred())
			Expect(dep.Spec.Template.Spec.Containers[0].Resources).To(Equal(kn.Spec.Console.Resources))
			Expect(dep.Spec.Template.Spec.Containers[1].Resources).To(Equal(kn.Spec.Console.Resources))
		})

		It("UT-CD-363-001 [SC-7, AC-6, CC6.1; ASVS v5.0.0-V2.2.1]: exempts only immutable static assets from authentication", func() {
			kn := testKubernautWithConsole()

			dep, err := ConsoleDeployment(kn)
			Expect(err).NotTo(HaveOccurred())

			oauth2 := dep.Spec.Template.Spec.Containers[0]
			// #363 (kubernaut-console): content-hashed /assets/ build artifacts
			// and the favicon are immutable public static files; an expired
			// session must not 302-redirect them to the IdP login (which drops
			// stylesheets silently). Everything else -- notably index.html,
			// runtime-config.js, the /a2a/, /mcp/, /.well-known/ and console API
			// proxies -- stays behind authentication.
			Expect(oauth2.Args).To(ContainElement("--skip-auth-route=^/assets/"))
			Expect(oauth2.Args).To(ContainElement("--skip-auth-route=^/favicon\\.ico$"))
			routes := []string{}
			for _, arg := range oauth2.Args {
				if !strings.HasPrefix(arg, "--skip-auth-route=") {
					continue
				}
				route := strings.TrimPrefix(arg, "--skip-auth-route=")
				routes = append(routes, route)
				Expect(route).To(HavePrefix("^/"), "exemption must be anchored at the path root: %s", route)
				for _, protected := range []string{
					"index.html", "runtime-config", "a2a", "mcp", "well-known", "api", "oauth2",
				} {
					Expect(route).NotTo(ContainSubstring(protected),
						"skip-auth-route must never cover auth-protected paths: %s", route)
				}
			}
			Expect(routes).To(HaveLen(2), "only /assets/ and /favicon.ico may be exempt, got: %v", routes)
		})

		It("UT-CD-606-002 [AC-6, AC-12, CC6.1/CC6.3; ASVS V3.3/V7.2.1]: mounts only the dedicated alpha configuration and removes conflicting legacy flags", func() {
			kn := testKubernautWithConsole()

			dep, err := ConsoleDeployment(kn)
			Expect(err).NotTo(HaveOccurred())

			oauth2 := dep.Spec.Template.Spec.Containers[0]
			Expect(oauth2.Args).To(ContainElement("--alpha-config=/etc/oauth2-proxy/alpha-config.yaml"))
			Expect(oauth2.Args).To(ContainElement("--redirect-url=https://console.example.com/oauth2/callback"))
			for _, arg := range oauth2.Args {
				for _, legacyPrefix := range []string{
					"--provider=",
					"--oidc-issuer-url=",
					"--http-address=",
					"--upstream=",
					"--pass-access-token=",
					"--scope=",
					"--provider-ca-file=",
					"--use-system-trust-store=",
					"--backend-logout-url=",
				} {
					Expect(arg).NotTo(HavePrefix(legacyPrefix))
				}
			}

			Expect(oauth2.VolumeMounts).To(ContainElement(corev1.VolumeMount{
				Name: "oauth2-proxy-config", MountPath: "/etc/oauth2-proxy/alpha-config.yaml", SubPath: "oauth2-proxy.yaml", ReadOnly: true,
			}))
			var configVolume *corev1.Volume
			for i := range dep.Spec.Template.Spec.Volumes {
				if dep.Spec.Template.Spec.Volumes[i].Name == "oauth2-proxy-config" {
					configVolume = &dep.Spec.Template.Spec.Volumes[i]
					break
				}
			}
			Expect(configVolume).NotTo(BeNil())
			Expect(configVolume.ConfigMap).NotTo(BeNil())
			Expect(configVolume.ConfigMap.Name).To(Equal("kubernaut-console-oauth2-proxy"))
			Expect(configVolume.ConfigMap.Items).To(ConsistOf(corev1.KeyToPath{Key: "oauth2-proxy.yaml", Path: "oauth2-proxy.yaml"}))
		})
	})

	Context("ConsoleOAuth2ProxyConfigMap", func() {
		It("UT-CM-606-001 [AC-6, AC-12, CC6.1/CC6.3]: renders the complete alpha configuration without secret values", func() {
			const logoutURL = "https://idp.example.com/logout?id_token_hint={id_token}"
			kn := testKubernautWithConsole()
			kn.Spec.Console.Auth.ProviderLogoutURL = logoutURL

			cm, err := ConsoleOAuth2ProxyConfigMap(kn)
			Expect(err).NotTo(HaveOccurred())
			Expect(cm.Name).To(Equal("kubernaut-console-oauth2-proxy"))
			Expect(cm.Data).To(HaveKey("oauth2-proxy.yaml"))

			var config consoleOAuth2ProxyConfigYAML
			Expect(sigsyaml.Unmarshal([]byte(cm.Data["oauth2-proxy.yaml"]), &config)).To(Succeed())
			Expect(config.Server.BindAddress).To(Equal("0.0.0.0:4180"))
			Expect(config.UpstreamConfig.Upstreams).To(ConsistOf(consoleOAuth2ProxyUpstreamYAML{
				ID: "console", Path: "/", URI: "http://localhost:8080",
			}))
			Expect(config.InjectRequestHeaders).To(ConsistOf(consoleOAuth2ProxyHeaderYAML{
				Name:   "X-Forwarded-Access-Token",
				Values: []consoleOAuth2ProxyHeaderValueYAML{{ClaimSource: &consoleOAuth2ProxyClaimSourceYAML{Claim: "access_token"}}},
			}))
			Expect(config.Providers).To(HaveLen(1))
			provider := config.Providers[0]
			Expect(provider.ID).To(Equal("oidc"))
			Expect(provider.Type).To(Equal("oidc"))
			Expect(string(provider.ClientID)).To(Equal("${OAUTH2_PROXY_CLIENT_ID}"))
			Expect(string(provider.ClientSecret)).To(Equal("${OAUTH2_PROXY_CLIENT_SECRET}"))
			Expect(provider.OIDCConfig.IssuerURL).To(Equal(kn.Spec.ConsoleIssuerURL()))
			// #723: offline_access must be in the scope set so oauth2-proxy
			// obtains a refresh token and can refresh past the IdP access
			// token lifespan; --cookie-refresh is already rendered.
			Expect(provider.Scope).To(Equal("openid email profile offline_access"))
			Expect(provider.CAFiles).To(ConsistOf(InterServiceTLSCAFileFor(kn)))
			Expect(provider.UseSystemTrustStore).To(BeTrue())
			Expect(provider.AdditionalClaims).To(Equal([]string{"iss", "sub", "sid"}))
			Expect(provider.SkipClaimsFromProfileURL).To(BeTrue())
			Expect(provider.BackendLogoutURL).To(Equal(kn.Spec.Console.Auth.ProviderLogoutURL))
			Expect(cm.Data["oauth2-proxy.yaml"]).To(ContainSubstring("clientID: |-"))
			Expect(cm.Data["oauth2-proxy.yaml"]).To(ContainSubstring("clientSecret: |-"))
			Expect(cm.Data["oauth2-proxy.yaml"]).NotTo(ContainSubstring("cid"))
			Expect(cm.Data["oauth2-proxy.yaml"]).NotTo(ContainSubstring("csec"))
			Expect(cm.Data["oauth2-proxy.yaml"]).NotTo(ContainSubstring("cook"))
		})

		It("preserves YAML-significant credential characters after OAuth2 Proxy environment substitution", func() {
			cm, err := ConsoleOAuth2ProxyConfigMap(testKubernautWithConsole())
			Expect(err).NotTo(HaveOccurred())

			data := strings.ReplaceAll(cm.Data["oauth2-proxy.yaml"], "${OAUTH2_PROXY_CLIENT_ID}", "client:id # [value]")
			data = strings.ReplaceAll(data, "${OAUTH2_PROXY_CLIENT_SECRET}", "secret: # [value]")

			var config consoleOAuth2ProxyConfigYAML
			Expect(sigsyaml.Unmarshal([]byte(data), &config)).To(Succeed())
			Expect(string(config.Providers[0].ClientID)).To(Equal("client:id # [value]"))
			Expect(string(config.Providers[0].ClientSecret)).To(Equal("secret: # [value]"))
		})

		It("reports alpha configuration marshal failures", func() {
			original := marshalConsoleOAuth2ProxyYAML
			marshalConsoleOAuth2ProxyYAML = func(consoleOAuth2ProxyConfigYAML) ([]byte, error) {
				return nil, fmt.Errorf("injected alpha config marshal failure")
			}
			defer func() { marshalConsoleOAuth2ProxyYAML = original }()

			cm, err := ConsoleOAuth2ProxyConfigMap(testKubernautWithConsole())
			Expect(cm).To(BeNil())
			Expect(err).To(MatchError("marshalling oauth2-proxy alpha config: injected alpha config marshal failure"))
		})

		It("rejects unsafe provider logout URLs before writing the alpha ConfigMap", func() {
			for _, value := range []string{
				"http://idp.example.com/logout?id_token_hint={id_token}",
				"https://other.example.com/logout?id_token_hint={id_token}",
				"https://idp.example.com/logout#fragment",
			} {
				kn := testKubernautWithConsole()
				kn.Spec.Console.Auth.ProviderLogoutURL = value

				cm, err := ConsoleOAuth2ProxyConfigMap(kn)
				Expect(cm).To(BeNil(), value)
				Expect(err).To(MatchError(ContainSubstring("providerLogoutURL")), value)
			}
		})

		It("rejects an empty effective issuer before writing the alpha ConfigMap", func() {
			kn := testKubernautWithConsole()
			kn.Spec.APIFrontend.Enabled = ptr.To(false)
			kn.Spec.APIFrontend.Auth.IssuerURL = ""
			kn.Spec.APIFrontend.Auth.JWTProviders = nil

			cm, err := ConsoleOAuth2ProxyConfigMap(kn)
			Expect(cm).To(BeNil())
			Expect(err).To(MatchError(ContainSubstring("effective OIDC issuer")))
		})

		It("UT-CM-606-002 [AC-6, AC-12]: omits the optional backend logout field when it is not configured", func() {
			cm, err := ConsoleOAuth2ProxyConfigMap(testKubernautWithConsole())
			Expect(err).NotTo(HaveOccurred())

			var config consoleOAuth2ProxyConfigYAML
			Expect(sigsyaml.Unmarshal([]byte(cm.Data["oauth2-proxy.yaml"]), &config)).To(Succeed())
			Expect(config.Providers).To(HaveLen(1))
			Expect(config.Providers[0].BackendLogoutURL).To(BeEmpty())
			Expect(cm.Data["oauth2-proxy.yaml"]).NotTo(ContainSubstring("backendLogoutURL"))
		})
	})

	Context("ConsoleService", func() {
		It("UT-CS-01 [SC-7, CC6.6]: exposes only the oauth2-proxy port", func() {
			kn := testKubernautWithConsole()
			svc := ConsoleService(kn)

			Expect(svc.Name).To(Equal(ComponentConsole))
			Expect(svc.Namespace).To(Equal(testSystemNamespace))
			Expect(svc.Spec.Selector).To(Equal(SelectorLabels(ComponentConsole)))
			Expect(svc.Spec.Ports).To(HaveLen(1))
			Expect(svc.Spec.Ports[0].Name).To(Equal("http"))
			Expect(svc.Spec.Ports[0].Port).To(Equal(consoleProxyPort))
			Expect(svc.Spec.Ports[0].Protocol).To(Equal(corev1.ProtocolTCP))
		})
	})

	Context("ConsoleNginxConfigMap", func() {
		It("UT-CN-01 [SC-8, CC6.7]: enforces transport security headers", func() {
			kn := testKubernautWithConsole()
			cm := ConsoleNginxConfigMap(kn)

			serverConf := cm.Data["server.conf"]
			Expect(serverConf).To(ContainSubstring("Strict-Transport-Security"))
			Expect(serverConf).To(ContainSubstring("Content-Security-Policy"))
			Expect(serverConf).To(ContainSubstring("X-Frame-Options"))
			Expect(serverConf).To(ContainSubstring("X-Content-Type-Options"))
			Expect(serverConf).To(ContainSubstring("Referrer-Policy"))
			Expect(serverConf).To(ContainSubstring("Permissions-Policy"))
		})

		It("UT-CN-363-002 [SC-7, AC-6, CC6.1; ASVS v5.0.0-V2.2.1, V14.4.4, V3.3.1]: serves /assets/ without the SPA fallback so the auth exemption cannot leak index.html", func() {
			kn := testKubernautWithConsole()
			cm := ConsoleNginxConfigMap(kn)

			serverConf := cm.Data["server.conf"]
			// #363: the ^~ prefix match outranks both the static-asset regex
			// and the SPA fallback, so an unauthenticated probe for a missing
			// or extension-less path under /assets/ gets 404, never the SPA
			// shell. index.html itself stays behind oauth2-proxy.
			start := strings.Index(serverConf, "location ^~ /assets/ {")
			Expect(start).To(BeNumerically(">", -1), "server.conf must contain the ^~ /assets/ location")
			end := strings.Index(serverConf[start:], "}")
			Expect(end).To(BeNumerically(">", -1))
			assetsBlock := serverConf[start : start+end]
			Expect(assetsBlock).To(ContainSubstring("try_files $uri =404;"),
				"the /assets/ location itself must 404 missing files")
			Expect(assetsBlock).NotTo(ContainSubstring("/index.html"),
				"the /assets/ location must never fall back to the SPA shell")
			Expect(assetsBlock).To(ContainSubstring(`X-Content-Type-Options "nosniff"`),
				"server-level headers stop inheriting once the location adds its own; nosniff must be repeated")
			// The favicon exemption (#363) is served by the static-asset regex
			// location, which also defines its own add_header and therefore
			// also loses the server-level nosniff on a now-public surface.
			regexStart := strings.Index(serverConf, `location ~* \.(js|css|png|jpg|jpeg|gif|ico|svg|woff2?|ttf|eot)$ {`)
			Expect(regexStart).To(BeNumerically(">", -1), "server.conf must contain the static-asset regex location")
			regexEnd := strings.Index(serverConf[regexStart:], "}")
			Expect(regexEnd).To(BeNumerically(">", -1))
			regexBlock := serverConf[regexStart : regexStart+regexEnd]
			Expect(regexBlock).To(ContainSubstring(`X-Content-Type-Options "nosniff"`))
		})

		It("UT-CN-713-001 [SC-8, CC6.6; ASVS v5.0.0-V3.3.1, V14.4.4]: re-declares the full security-header set inside both public asset locations", func() {
			kn := testKubernautWithConsole()
			serverConf := ConsoleNginxConfigMap(kn).Data["server.conf"]

			// Regression guard for the server-level set itself: the location
			// re-declarations below must never become the only source of
			// these headers. If the server-level %s substitution ever
			// dropped the set, auth-protected surfaces (SPA, /mcp, /a2a/)
			// would silently lose CSP/HSTS while location-scoped tests
			// still pass.
			// Anchored to "\nlocation " so a future server-level comment
			// containing the word "location" cannot silently truncate the
			// guarded region and make this check vacuous.
			serverLevel := serverConf
			if first := strings.Index(serverConf, "\nlocation "); first >= 0 {
				serverLevel = serverConf[:first]
			}
			for _, header := range []string{
				"Content-Security-Policy",
				`X-Content-Type-Options "nosniff" always;`,
				`X-Frame-Options "DENY" always;`,
				`Referrer-Policy "strict-origin-when-cross-origin" always;`,
				`Permissions-Policy "camera=(), microphone=(), geolocation=()" always;`,
				`Strict-Transport-Security "max-age=31536000; includeSubDomains" always;`,
			} {
				Expect(serverLevel).To(ContainSubstring(header),
					"the server-level security-header set must remain before the first location block")
			}

			// #713: nginx add_header inheritance stops at the first location
			// defining its own add_header, so any security header not repeated
			// inside a location is silently dropped on that surface. Both asset
			// locations are publicly reachable through the #363 auth exemption,
			// so each must carry the complete server-level set.
			for _, marker := range []string{
				"location ^~ /assets/ {",
				`location ~* \.(js|css|png|jpg|jpeg|gif|ico|svg|woff2?|ttf|eot)$ {`,
			} {
				block := nginxLocationBlock(serverConf, marker)
				Expect(block).NotTo(BeEmpty(), "server.conf must contain the %q location", marker)
				Expect(block).To(ContainSubstring(`add_header Content-Security-Policy "default-src 'self'; script-src 'self'; style-src 'self' 'unsafe-inline' https://fonts.googleapis.com; img-src 'self' data:; connect-src 'self'; font-src 'self' https://fonts.gstatic.com; frame-ancestors 'none'; base-uri 'self'; form-action 'self'" always;`),
					"%q: CSP must be re-declared; inheritance drops it once the location adds its own add_header", marker)
				Expect(block).To(ContainSubstring(`X-Content-Type-Options "nosniff" always;`), marker)
				Expect(block).To(ContainSubstring(`X-Frame-Options "DENY" always;`), marker)
				Expect(block).To(ContainSubstring(`Referrer-Policy "strict-origin-when-cross-origin" always;`), marker)
				Expect(block).To(ContainSubstring(`Permissions-Policy "camera=(), microphone=(), geolocation=()" always;`), marker)
				Expect(block).To(ContainSubstring(`Strict-Transport-Security "max-age=31536000; includeSubDomains" always;`), marker)
			}
		})

		It("UT-CN-713-002 [SC-8, CC6.6; ASVS v5.0.0-V14.4.4]: asset locations emit exactly one Cache-Control header and no expires directive", func() {
			kn := testKubernautWithConsole()
			serverConf := ConsoleNginxConfigMap(kn).Data["server.conf"]

			// #713 parity with kubernaut-console #365: expires 1y; plus the
			// explicit add_header produced two Cache-Control headers on asset
			// responses. A single explicit add_header must replace expires so
			// assets carry exactly one Cache-Control, mirroring the console
			// repo's in-build probe assertion.
			for _, marker := range []string{
				"location ^~ /assets/ {",
				`location ~* \.(js|css|png|jpg|jpeg|gif|ico|svg|woff2?|ttf|eot)$ {`,
			} {
				block := nginxLocationBlock(serverConf, marker)
				Expect(block).NotTo(BeEmpty(), "server.conf must contain the %q location", marker)
				Expect(block).NotTo(ContainSubstring("expires"),
					"%q: the expires directive duplicates Cache-Control; remove it in favor of one explicit add_header", marker)
				Expect(block).To(ContainSubstring(`add_header Cache-Control "public, max-age=31536000, immutable";`), marker)
				Expect(strings.Count(block, "Cache-Control")).To(Equal(1),
					"%q: asset responses must carry exactly one Cache-Control header", marker)
			}
		})

		It("UT-CN-02 [AC-4, CC6.6]: upstream targets namespace-scoped API Frontend", func() {
			kn := testKubernautWithConsole()
			cm := ConsoleNginxConfigMap(kn)

			Expect(cm.Name).To(Equal(ComponentConsole + "-nginx"))
			Expect(cm.Namespace).To(Equal(testSystemNamespace))

			serverConf := cm.Data["server.conf"]
			Expect(serverConf).To(ContainSubstring(ComponentAPIFrontend + "." + testSystemNamespace + ".svc"))
			Expect(serverConf).To(ContainSubstring("/a2a/"))
			Expect(serverConf).To(ContainSubstring("/mcp"))
			Expect(serverConf).To(ContainSubstring("/.well-known/"))
			Expect(serverConf).To(ContainSubstring("try_files $uri $uri/ /index.html"))

			httpConf := cm.Data["http.conf"]
			Expect(httpConf).To(ContainSubstring("limit_req_zone"))
			Expect(httpConf).To(ContainSubstring("gzip on"))
		})
	})

	Context("ConsoleNginxConfigMap TLS (#198)", func() {
		It("UT-CN-198-001 [SC-8]: proxy_pass uses https:// scheme for AF upstream", func() {
			kn := testKubernautWithConsole()
			cm := ConsoleNginxConfigMap(kn)
			serverConf := cm.Data["server.conf"]
			Expect(serverConf).To(ContainSubstring("proxy_pass https://"),
				"proxy_pass must use https:// to connect to AF over TLS")
		})

		It("UT-CN-198-002 [SC-8]: includes proxy_ssl_trusted_certificate directive", func() {
			kn := testKubernautWithConsole()
			cm := ConsoleNginxConfigMap(kn)
			serverConf := cm.Data["server.conf"]
			Expect(serverConf).To(ContainSubstring("proxy_ssl_trusted_certificate"),
				"nginx must trust the service-ca bundle for upstream TLS verification")
		})

		It("UT-CN-198-003 [SC-8]: includes proxy_ssl_verify on", func() {
			kn := testKubernautWithConsole()
			cm := ConsoleNginxConfigMap(kn)
			serverConf := cm.Data["server.conf"]
			Expect(serverConf).To(ContainSubstring("proxy_ssl_verify on"),
				"nginx must verify the AF upstream certificate")
		})

		It("UT-CN-198-004 [SC-8]: proxy_pass does NOT use http:// (negative)", func() {
			kn := testKubernautWithConsole()
			cm := ConsoleNginxConfigMap(kn)
			serverConf := cm.Data["server.conf"]
			Expect(serverConf).NotTo(ContainSubstring("proxy_pass http://"),
				"plaintext HTTP proxy_pass to AF must not appear")
		})
	})

	Context("ConsoleNginxConfigMap console API routing (#638)", func() {
		// Extract the /api/v1/console/ location block so assertions are
		// scoped to it rather than to the whole server.conf.
		consoleAPIBlock := func() string {
			serverConf := ConsoleNginxConfigMap(testKubernautWithConsole()).Data["server.conf"]
			return nginxLocationBlock(serverConf, "location ^~ /api/v1/console/ {")
		}

		It("UT-CN-638-001 [AC-3, CC6.1]: routes /api/v1/console/ to the AF upstream with the full request path preserved", func() {
			block := consoleAPIBlock()
			Expect(block).NotTo(BeEmpty(), "server.conf must contain a location ^~ /api/v1/console/ block")
			// Bare proxy_pass (no URI part) so NGINX forwards the original
			// /api/v1/console/... path and query string unchanged.
			Expect(block).To(ContainSubstring(
				fmt.Sprintf("proxy_pass https://%s.%s.svc:%d;\n", ComponentAPIFrontend, testSystemNamespace, PortHTTPS)),
				"the console API location must proxy_pass to the AF upstream without a URI part")
			Expect(block).NotTo(ContainSubstring("try_files"),
				"the console API location must not fall through to the SPA")
		})

		It("UT-CN-638-002 [AC-3, AC-6, CC6.1, CC6.3]: forwards only the trusted OAuth2 Proxy access token as the AF Authorization header", func() {
			block := consoleAPIBlock()
			Expect(block).NotTo(BeEmpty())
			Expect(block).To(ContainSubstring(
				`proxy_set_header Authorization "Bearer $http_x_forwarded_access_token";`),
				"AF authorization must come from the OAuth2 Proxy-injected X-Forwarded-Access-Token, discarding any client-supplied Authorization header")
			Expect(block).NotTo(ContainSubstring("proxy_set_header Authorization $http_authorization"),
				"a client-supplied Authorization header must never be forwarded to AF")
		})

		It("UT-CN-638-003 [SI-4, CC6.1]: applies the shared api rate-limit zone to the console API location", func() {
			block := consoleAPIBlock()
			Expect(block).NotTo(BeEmpty())
			Expect(block).To(ContainSubstring("limit_req zone=api burst=50 nodelay;"),
				"console API reads must be rate limited like the /a2a/ proxy location")
		})

		It("UT-CN-638-004 [AC-6, CC6.1]: does not route unrelated /api/ paths (negative)", func() {
			cm := ConsoleNginxConfigMap(testKubernautWithConsole())
			serverConf := cm.Data["server.conf"]
			Expect(serverConf).NotTo(ContainSubstring("location /api/ "))
			Expect(serverConf).NotTo(ContainSubstring("location /api/v1/ "))
			Expect(serverConf).NotTo(ContainSubstring("location = /api/"))
		})

		It("UT-CN-638-005 [SC-8]: the console API location inherits AF upstream TLS verification", func() {
			cm := ConsoleNginxConfigMap(testKubernautWithConsole())
			serverConf := cm.Data["server.conf"]
			// proxy_ssl_verify/proxy_ssl_trusted_certificate are server-level
			// and inherited by every location; the new block must not override
			// them (which would require re-declaring them locally).
			block := consoleAPIBlock()
			Expect(block).NotTo(BeEmpty())
			Expect(block).NotTo(ContainSubstring("proxy_ssl_verify off"))
			Expect(block).NotTo(ContainSubstring("proxy_ssl_trusted_certificate"))
			Expect(serverConf).To(ContainSubstring("proxy_ssl_verify on"))
		})
	})

	Context("ConsoleDeployment TLS (#198)", func() {
		const tlsCAMountPath = "/etc/tls-ca"

		It("UT-CD-198-001 [SC-8]: console container mounts tls-ca volume at /etc/tls-ca", func() {
			kn := testKubernautWithConsole()
			dep, err := ConsoleDeployment(kn)
			Expect(err).NotTo(HaveOccurred())

			console := dep.Spec.Template.Spec.Containers[1]
			Expect(console.Name).To(Equal("console"))

			found := false
			for _, m := range console.VolumeMounts {
				if m.Name == testVolumeTLSCA && m.MountPath == tlsCAMountPath && m.ReadOnly {
					found = true
				}
			}
			Expect(found).To(BeTrue(),
				"console container must mount tls-ca at %s for nginx proxy_ssl_trusted_certificate", tlsCAMountPath)
		})

		It("UT-CD-198-002 [CM-6]: tls-ca volume sources from the trust-bundle ConfigMap", func() {
			kn := testKubernautWithConsole()
			dep, err := ConsoleDeployment(kn)
			Expect(err).NotTo(HaveOccurred())

			found := false
			for _, v := range dep.Spec.Template.Spec.Volumes {
				if v.Name == testVolumeTLSCA && v.ConfigMap != nil && v.ConfigMap.Name == TrustBundleConfigMapName {
					found = true
				}
			}
			Expect(found).To(BeTrue(),
				"tls-ca volume must source from the trust-bundle ConfigMap (merges inter-service-ca with the cluster's ingress CA so oauth2-proxy also trusts Route-based TLS)")
		})
	})

	Context("ConsoleNginxConfigMap runtime-config.js (#314)", func() {
		It("UT-CN-476-001 [CM-6, SI-10, CC8.1]: hides raw thinking by default", func() {
			kn := testKubernautWithConsole()
			cm := ConsoleNginxConfigMap(kn)
			serverConf := cm.Data["server.conf"]

			Expect(serverConf).To(ContainSubstring("location = /runtime-config.js"),
				"must serve /runtime-config.js as an exact-match location so the console's unconditional script tag load resolves")
			Expect(serverConf).To(ContainSubstring("window.__KUBERNAUT_CONFIG__ = { enableRawThinking: false, deploymentMode: 'local' };"),
				"new deployments must hide raw thinking unless an administrator explicitly enables diagnostics")
		})

		It("UT-CN-476-002 [CM-6, SI-10, CC8.1]: preserves an explicit disabled setting", func() {
			kn := testKubernautWithConsole()
			kn.Spec.Console.EnableRawThinking = ptr.To(false)
			cm := ConsoleNginxConfigMap(kn)
			serverConf := cm.Data["server.conf"]

			Expect(serverConf).To(ContainSubstring("window.__KUBERNAUT_CONFIG__ = { enableRawThinking: false, deploymentMode: 'local' };"),
				"an explicit false setting must keep raw thinking hidden")
		})

		It("UT-CN-476-003 [CM-6, SI-10, CC8.1]: preserves an explicit diagnostic override", func() {
			kn := testKubernautWithConsole()
			kn.Spec.Console.EnableRawThinking = ptr.To(true)
			cm := ConsoleNginxConfigMap(kn)
			serverConf := cm.Data["server.conf"]

			Expect(serverConf).To(ContainSubstring("window.__KUBERNAUT_CONFIG__ = { enableRawThinking: true, deploymentMode: 'local' };"),
				"administrators must be able to enable raw thinking explicitly for diagnostics")
		})

		It("UT-CN-702-001 [CM-6, AC-3, CC6.6]: derives fleet mode when fleet federation is enabled", func() {
			kn := testKubernautWithConsole()
			kn.Spec.Fleet.Enabled = ptr.To(true)
			cm := ConsoleNginxConfigMap(kn)
			serverConf := cm.Data["server.conf"]

			Expect(serverConf).To(ContainSubstring("window.__KUBERNAUT_CONFIG__ = { enableRawThinking: false, deploymentMode: 'fleet' };"),
				"with fleet federation enabled the operator must serve fleet mode: the Clusters section is visible and list reads require an explicit cluster filter")
		})

		It("UT-CN-702-002 [CM-6, SC-8, CC6.6]: the runtime-config return body stays a single nginx-quoted argument", func() {
			// The nginx `return 200 "..."` body is a double-quoted token:
			// an unescaped double quote inside it terminates the token and
			// makes the whole server.conf unparseable (the console container
			// crashloops). deploymentMode therefore uses single quotes, which
			// are inert inside the nginx-quoted body and valid JavaScript.
			kn := testKubernautWithConsole()
			kn.Spec.Fleet.Enabled = ptr.To(true)
			serverConf := ConsoleNginxConfigMap(kn).Data["server.conf"]

			block := nginxLocationBlock(serverConf, "location = /runtime-config.js")
			returnLine := ""
			for _, line := range strings.Split(block, "\n") {
				if strings.Contains(line, "return 200") {
					returnLine = strings.TrimSpace(line)
					break
				}
			}
			Expect(returnLine).NotTo(BeEmpty(), "precondition: the runtime-config location must contain a return directive")
			Expect(strings.Count(returnLine, `"`)).To(Equal(2),
				"the return body must be a single nginx double-quoted argument: any additional unescaped double quote would split the token and make server.conf unparseable")
			Expect(returnLine).To(ContainSubstring("deploymentMode: 'fleet' };"),
				"the deployment mode must be inside the quoted body using JavaScript single quotes")
		})

		It("UT-CN-314-004 [SC-8]: serves runtime-config.js with a JavaScript content type and no-cache", func() {
			kn := testKubernautWithConsole()
			cm := ConsoleNginxConfigMap(kn)
			serverConf := cm.Data["server.conf"]

			idx := strings.Index(serverConf, "location = /runtime-config.js")
			Expect(idx).To(BeNumerically(">=", 0), "precondition: runtime-config.js location must exist")
			block := serverConf[idx:]

			Expect(block).To(ContainSubstring("default_type application/javascript;"),
				"browsers must receive a JS content type for the runtime-config.js script tag")
			Expect(block).To(ContainSubstring(`Cache-Control "no-cache, must-revalidate"`),
				"the flag is loaded unconditionally on every page load and must never be served from a stale cache")
		})
	})

	Context("ConsoleNginxConfigMap console API read-only boundary and token hygiene (#638)", func() {
		consoleAPIBlock := func() string {
			serverConf := ConsoleNginxConfigMap(testKubernautWithConsole()).Data["server.conf"]
			return nginxLocationBlock(serverConf, "location ^~ /api/v1/console/ {")
		}

		It("UT-CN-638-006 [AC-3, CC6.3]: restricts the console API location to GET requests", func() {
			block := consoleAPIBlock()
			Expect(block).NotTo(BeEmpty(), "server.conf must contain a location ^~ /api/v1/console/ block")
			Expect(block).To(ContainSubstring("limit_except GET { deny all; }"),
				"the console API location must deny non-GET methods at the proxy boundary "+
					"(HEAD stays permitted, matching AF's Go ServeMux GET pattern registration)")
		})

		It("UT-CN-638-007 [AC-6, CC6.1]: does not forward the raw access token to AF in a second header", func() {
			block := consoleAPIBlock()
			Expect(block).NotTo(BeEmpty())
			Expect(block).To(ContainSubstring(`proxy_set_header X-Forwarded-Access-Token "";`),
				"AF authenticates solely via Authorization: Bearer; the OAuth2 Proxy-injected raw token "+
					"must not also be forwarded in X-Forwarded-Access-Token")
		})
	})

	Context("ConsoleNginxConfigMap AF header hygiene (#668)", func() {
		requireLocationBlock := func(marker string) string {
			serverConf := ConsoleNginxConfigMap(testKubernautWithConsole()).Data["server.conf"]
			block := nginxLocationBlock(serverConf, marker)
			Expect(block).NotTo(BeEmpty(), "server.conf must contain a %s block", marker)
			Expect(block).To(ContainSubstring("proxy_pass"),
				"the extracted %s block must contain its proxy_pass directive", marker)
			return block
		}

		// assertHygieneClears holds the header clears that apply to every
		// AF-proxied location, including /.well-known/ (#679), which performs
		// no Authorization rewrite.
		assertHygieneClears := func(marker, block string) {
			Expect(block).To(ContainSubstring(`proxy_set_header X-Forwarded-Access-Token "";`),
				marker+" must clear the OAuth2 Proxy-injected raw access token toward AF; "+
					"AF authenticates solely via Authorization: Bearer")
			Expect(block).To(ContainSubstring(`proxy_set_header X-Forwarded-User "";`),
				marker+" must clear the client-forgeable X-Forwarded-User toward AF")
			Expect(block).To(ContainSubstring(`proxy_set_header X-Forwarded-Email "";`),
				marker+" must clear the client-forgeable X-Forwarded-Email toward AF")
		}

		assertClearedTowardAF := func(marker, block string) {
			assertHygieneClears(marker, block)
			Expect(block).To(ContainSubstring(`proxy_set_header Authorization "Bearer $http_x_forwarded_access_token";`),
				marker+" must keep rewriting Authorization from the OAuth2 Proxy-injected token "+
					"(header clearing must not change the auth path)")
		}

		It("UT-CN-668-001 [AC-6, CC6.1]: /a2a/ clears the raw access token and forged identity headers toward AF without changing proxying", func() {
			block := requireLocationBlock("location /a2a/ {")
			assertClearedTowardAF("the /a2a/ location", block)
			// Regression guards: the streaming overrides must survive the
			// hygiene edit untouched (#668 changes headers only).
			Expect(block).To(ContainSubstring("proxy_read_timeout 3600s;"),
				"the /a2a/ streaming override must be unchanged")
			Expect(block).To(ContainSubstring("limit_req zone=api burst=50 nodelay;"),
				"the /a2a/ rate limit must be unchanged")
		})

		It("UT-CN-668-002 [AC-6, CC6.1]: = /mcp clears the raw access token and forged identity headers toward AF without changing proxying", func() {
			block := requireLocationBlock("location = /mcp {")
			assertClearedTowardAF("the = /mcp location", block)
			Expect(block).To(ContainSubstring("proxy_set_header Mcp-Session-Id $http_mcp_session_id;"),
				"MCP session forwarding must be unchanged")
			Expect(block).To(ContainSubstring("limit_req zone=mcp burst=20 nodelay;"),
				"the /mcp rate limit must be unchanged")
		})

		It("UT-CN-668-003 [AC-6, CC6.1]: the console read location clears forged identity headers toward AF", func() {
			block := requireLocationBlock("location ^~ /api/v1/console/ {")
			// The raw access token clear is UT-CN-638-007; #668 folds the
			// forged-identity headers into the same hygiene pass.
			Expect(block).To(ContainSubstring(`proxy_set_header X-Forwarded-User "";`),
				"the console read location must clear the client-forgeable X-Forwarded-User toward AF")
			Expect(block).To(ContainSubstring(`proxy_set_header X-Forwarded-Email "";`),
				"the console read location must clear the client-forgeable X-Forwarded-Email toward AF")
		})

		It("UT-CN-679-001 [AC-6, CC6.1]: /.well-known/ clears the raw access token and forged identity headers toward AF without changing proxying", func() {
			block := requireLocationBlock("location /.well-known/ {")
			// Unlike the #668 locations, /.well-known/ performs no
			// Authorization rewrite: it proxies public discovery documents
			// through the authenticated console origin, so only the hygiene
			// clears apply here.
			assertHygieneClears("the /.well-known/ location", block)
			// Parity with the other AF-proxied locations: the forwarded
			// client IP headers are normalized, not passed through raw.
			Expect(block).To(ContainSubstring("proxy_set_header X-Real-IP $remote_addr;"),
				"the /.well-known/ location must derive X-Real-IP from the connection, not the client header")
			Expect(block).To(ContainSubstring("proxy_set_header X-Forwarded-For $proxy_add_x_forwarded_for;"),
				"the /.well-known/ location must normalize X-Forwarded-For like the other AF locations")
			// Regression guards: the proxying behavior must be unchanged
			// (#679 adds header hygiene only).
			Expect(block).To(ContainSubstring("proxy_set_header Host $host;"),
				"the /.well-known/ Host forwarding must be unchanged")
			Expect(block).NotTo(ContainSubstring(`proxy_set_header Authorization`),
				"the /.well-known/ location must not gain an Authorization rewrite; "+
					"it serves public discovery documents without credential forwarding")
		})

		It("UT-CN-668-004 [AC-6, CC6.1]: the investigation cancellation location clears the raw access token and forged identity headers toward AF without changing proxying (#710)", func() {
			block := requireLocationBlock("location ^~ /api/v1/console/investigations/ {")
			assertClearedTowardAF("the investigation cancellation location", block)
			// Regression guards: the #710 POST-only boundary and the bounded
			// read timeout must survive the hygiene pass (#668 changes
			// headers only).
			Expect(block).To(ContainSubstring("limit_except POST { deny all; }"),
				"the cancellation location must stay POST-only at the proxy boundary")
			Expect(block).To(ContainSubstring("proxy_read_timeout 30s;"),
				"the cancellation location must keep its bounded read timeout")
		})
	})

	Context("ConsoleNginxConfigMap investigation cancellation proxy (#710)", func() {
		// Extract the /api/v1/console/investigations/ location block so
		// assertions are scoped to it rather than to the whole server.conf
		// (a whole-file ContainSubstring would be vacuous: the read location
		// already carries limit_except GET { deny all; } and the /mcp
		// location already carries proxy_read_timeout 30s;).
		investigationsBlock := func() string {
			serverConf := ConsoleNginxConfigMap(testKubernautWithConsole()).Data["server.conf"]
			return nginxLocationBlock(serverConf, "location ^~ /api/v1/console/investigations/ {")
		}

		It("UT-CN-710-001 [AC-3, AC-6, CC6.1; ASVS v5.0.0-V4.1.1]: routes the browser-safe cancellation POST to AF with the full request path preserved", func() {
			block := investigationsBlock()
			Expect(block).NotTo(BeEmpty(), "server.conf must contain a location ^~ /api/v1/console/investigations/ block")
			// Bare proxy_pass (no URI part) so NGINX forwards the original
			// /api/v1/console/investigations/{rr_id}/cancel path unchanged.
			Expect(block).To(ContainSubstring(
				fmt.Sprintf("proxy_pass https://%s.%s.svc:%d;\n", ComponentAPIFrontend, testSystemNamespace, PortHTTPS)),
				"the cancellation location must proxy_pass to the AF upstream without a URI part")
			Expect(block).NotTo(ContainSubstring("try_files"),
				"the cancellation POST must never fall through to the SPA: a POST to a static file is a 405 and the cancellation is silently lost, leaving the up-to-30-minute dead-session window kubernaut#2370 closed")
		})

		It("UT-CN-710-002 [AC-3, CC6.3; ASVS v5.0.0-V4.1.1]: restricts the cancellation location to POST requests", func() {
			block := investigationsBlock()
			Expect(block).NotTo(BeEmpty())
			Expect(block).To(ContainSubstring("limit_except POST { deny all; }"),
				"the cancellation boundary must be POST-only at the proxy boundary, mirroring AF's Go 1.22 method-pattern registration (kubernaut#2370)")
		})

		It("UT-CN-710-003 [SI-4, CC6.1]: applies the shared api rate-limit zone with a bounded read timeout", func() {
			block := investigationsBlock()
			Expect(block).NotTo(BeEmpty())
			Expect(block).To(ContainSubstring("limit_req zone=api burst=20 nodelay;"),
				"the single pagehide cancellation POST must share the api rate-limit zone, matching the console repo's standalone deploy copies (kubernaut-console#348)")
			Expect(block).To(ContainSubstring("proxy_read_timeout 30s;"),
				"the upstream route has its own bounded write deadline (kubernaut#2370), so a 30s proxy_read_timeout suffices and holds no connection open longer")
		})

		It("UT-CN-710-004 [SC-8; ASVS v5.0.0-V14.4.4]: the cancellation location inherits AF upstream TLS verification", func() {
			block := investigationsBlock()
			Expect(block).NotTo(BeEmpty())
			// proxy_ssl_verify/proxy_ssl_trusted_certificate are server-level
			// and inherited by every location; the new block must not override
			// them (which would require re-declaring them locally). Pin the
			// inheritance premise itself: the server level must still enable
			// verification.
			Expect(block).NotTo(ContainSubstring("proxy_ssl_verify off"))
			Expect(block).NotTo(ContainSubstring("proxy_ssl_trusted_certificate"))
			serverConf := ConsoleNginxConfigMap(testKubernautWithConsole()).Data["server.conf"]
			Expect(serverConf).To(ContainSubstring("proxy_ssl_verify on;"),
				"the server level must enable AF upstream TLS verification for the cancellation location to inherit")
		})

		It("UT-CN-710-005 [AC-3, CC6.3]: the console read location stays read-only and distinct (negative)", func() {
			serverConf := ConsoleNginxConfigMap(testKubernautWithConsole()).Data["server.conf"]
			readBlock := nginxLocationBlock(serverConf, "location ^~ /api/v1/console/ {")
			Expect(readBlock).NotTo(BeEmpty(), "server.conf must still contain the read location")
			Expect(readBlock).To(ContainSubstring("limit_except GET { deny all; }"),
				"the read location must stay GET/HEAD-only: the cancellation exemption lives only in its own longest-prefix location")
			// Longest-prefix precedence: both markers must resolve to distinct
			// blocks (the extractor terminates at the first "\n}\n").
			cancelBlock := investigationsBlock()
			Expect(cancelBlock).NotTo(BeEmpty())
			Expect(readBlock).NotTo(Equal(cancelBlock),
				"the read and cancellation markers must extract distinct blocks")
		})
	})

	Context("ConsoleDeployment oauth2-proxy TLS (#309)", func() {
		const tlsCAMountPath = "/etc/tls-ca"

		It("UT-CD-309-001 [SC-8, CC6.1]: does not disable TLS verification on the oauth2-proxy sidecar", func() {
			kn := testKubernautWithConsole()
			dep, err := ConsoleDeployment(kn)
			Expect(err).NotTo(HaveOccurred())

			oauth2 := dep.Spec.Template.Spec.Containers[0]
			Expect(oauth2.Name).To(Equal("oauth2-proxy"))
			for _, arg := range oauth2.Args {
				Expect(arg).NotTo(Equal("--ssl-insecure-skip-verify=true"),
					"oauth2-proxy must verify the OIDC issuer's TLS certificate rather than skip verification")
			}
		})

		It("UT-CD-309-002 [SC-8, CC6.1]: points alpha-config at the mounted CA bundle for issuer TLS verification", func() {
			kn := testKubernautWithConsole()
			dep, err := ConsoleDeployment(kn)
			Expect(err).NotTo(HaveOccurred())

			oauth2 := dep.Spec.Template.Spec.Containers[0]
			Expect(oauth2.Args).NotTo(ContainElement(fmt.Sprintf("--provider-ca-file=%s/service-ca.crt", tlsCAMountPath)))
			configMap, err := ConsoleOAuth2ProxyConfigMap(kn)
			Expect(err).NotTo(HaveOccurred())
			var config consoleOAuth2ProxyConfigYAML
			Expect(sigsyaml.Unmarshal([]byte(configMap.Data["oauth2-proxy.yaml"]), &config)).To(Succeed())
			Expect(config.Providers[0].CAFiles).To(ConsistOf(fmt.Sprintf("%s/service-ca.crt", tlsCAMountPath)))
			Expect(config.Providers[0].UseSystemTrustStore).To(BeTrue())
		})

		It("UT-CD-309-003 [SC-8]: oauth2-proxy container mounts tls-ca volume at /etc/tls-ca", func() {
			kn := testKubernautWithConsole()
			dep, err := ConsoleDeployment(kn)
			Expect(err).NotTo(HaveOccurred())

			oauth2 := dep.Spec.Template.Spec.Containers[0]
			found := false
			for _, m := range oauth2.VolumeMounts {
				if m.Name == testVolumeTLSCA && m.MountPath == tlsCAMountPath && m.ReadOnly {
					found = true
				}
			}
			Expect(found).To(BeTrue(),
				"oauth2-proxy container must mount tls-ca at %s to back --provider-ca-file", tlsCAMountPath)
		})

		It("UT-TLS-491-008 [SC-8; SOC2 CC6; ASVS v5.0.0-V12.2.1, v5.0.0-V13.2.1] uses the Helm TLS paths and preserves the system trust store", func() {
			kn := testKubernautWithConsole()
			kn.Spec.TLS = kubernautv1alpha2.TLSConfigSpec{
				Mode: kubernautv1alpha2.TLSModeCertManager,
				CertManager: &kubernautv1alpha2.CertManagerTLSConfig{
					Provisioning: &kubernautv1alpha2.CertManagerTLSProvisioning{},
				},
			}
			dep, err := ConsoleDeployment(kn)
			Expect(err).NotTo(HaveOccurred())

			oauth2 := dep.Spec.Template.Spec.Containers[0]
			Expect(oauth2.Args).NotTo(ContainElement("--provider-ca-file=/etc/tls-ca/ca.crt"))
			Expect(oauth2.Args).NotTo(ContainElement("--use-system-trust-store=true"))
			configMap, err := ConsoleOAuth2ProxyConfigMap(kn)
			Expect(err).NotTo(HaveOccurred())
			var config consoleOAuth2ProxyConfigYAML
			Expect(sigsyaml.Unmarshal([]byte(configMap.Data["oauth2-proxy.yaml"]), &config)).To(Succeed())
			Expect(config.Providers[0].CAFiles).To(ConsistOf("/etc/tls-ca/ca.crt"))
			Expect(config.Providers[0].UseSystemTrustStore).To(BeTrue())
			Expect(oauth2.VolumeMounts).To(ContainElement(corev1.VolumeMount{
				Name: "tls-ca", MountPath: "/etc/tls-ca", ReadOnly: true,
			}))

			var tlsCA corev1.Volume
			for _, volume := range dep.Spec.Template.Spec.Volumes {
				if volume.Name == "tls-ca" {
					tlsCA = volume
					break
				}
			}
			Expect(tlsCA.ConfigMap).NotTo(BeNil())
			Expect(tlsCA.ConfigMap.Name).To(Equal(TrustBundleConfigMapName))
			Expect(tlsCA.ConfigMap.Items).To(ConsistOf(corev1.KeyToPath{Key: "ca.crt", Path: "ca.crt"}))
			Expect(ConsoleNginxConfigMap(kn).Data["server.conf"]).To(ContainSubstring("proxy_ssl_trusted_certificate /etc/tls-ca/ca.crt;"))
		})
	})

	Context("consoleRedirectURL", func() {
		It("UT-CRU-01 [IA-5, CC6.1; ASVS v5.0.0-V2.2.1]: uses the explicit administrator-owned callback URL", func() {
			kn := testKubernautWithConsole()

			url := consoleRedirectURL(kn)
			Expect(url).To(Equal("https://console.example.com/oauth2/callback"))
		})
	})

	Context("consoleContainerResources", func() {
		It("UT-CCR-01 [SC-5, CC6.6]: applies default resource limits when unset", func() {
			kn := testKubernautWithConsole()
			kn.Spec.Console.Resources = corev1.ResourceRequirements{}

			res := consoleContainerResources(kn)
			Expect(res.Requests[corev1.ResourceCPU]).To(Equal(resource.MustParse("100m")))
			Expect(res.Requests[corev1.ResourceMemory]).To(Equal(resource.MustParse("128Mi")))
			Expect(res.Limits[corev1.ResourceCPU]).To(Equal(resource.MustParse("500m")))
			Expect(res.Limits[corev1.ResourceMemory]).To(Equal(resource.MustParse("256Mi")))
		})

		It("UT-CCR-02 [CM-6, CC8.1]: operator overrides take precedence", func() {
			kn := testKubernautWithConsole()
			kn.Spec.Console.Resources = corev1.ResourceRequirements{
				Requests: corev1.ResourceList{
					corev1.ResourceCPU:    resource.MustParse("100m"),
					corev1.ResourceMemory: resource.MustParse("128Mi"),
				},
				Limits: corev1.ResourceList{
					corev1.ResourceCPU:    resource.MustParse("500m"),
					corev1.ResourceMemory: resource.MustParse("512Mi"),
				},
			}

			res := consoleContainerResources(kn)
			Expect(res.Requests[corev1.ResourceCPU]).To(Equal(resource.MustParse("100m")))
			Expect(res.Requests[corev1.ResourceMemory]).To(Equal(resource.MustParse("128Mi")))
			Expect(res.Limits[corev1.ResourceCPU]).To(Equal(resource.MustParse("500m")))
			Expect(res.Limits[corev1.ResourceMemory]).To(Equal(resource.MustParse("512Mi")))
		})
	})
})
