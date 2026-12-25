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

	yamlv3 "go.yaml.in/yaml/v3"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/utils/ptr"

	kubernautv1alpha2 "github.com/jordigilh/kubernaut-operator/api/v1alpha2"
)

const (
	consoleProxyPort                  = int32(4180)
	consoleStaticPort                 = int32(8080)
	consoleOAuth2ProxyConfigKey       = "oauth2-proxy.yaml"
	consoleOAuth2ProxyConfigVolume    = "oauth2-proxy-config"
	consoleOAuth2ProxyConfigMountPath = "/etc/oauth2-proxy/alpha-config.yaml"
)

// ConsoleDeployment builds the Deployment for the standalone web console.
// The administrator-owned external exposure supplies the explicit OAuth2
// callback URL through spec.console.auth.redirectURL.
func ConsoleDeployment(kn *kubernautv1alpha2.Kubernaut) (*appsv1.Deployment, error) {
	consoleImage, err := ResolveImage(kn, "console")
	if err != nil {
		return nil, err
	}
	oauth2ProxyImage, err := ResolveImage(kn, "oauth2-proxy")
	if err != nil {
		return nil, err
	}

	if err := validateConsoleEffectiveIssuer(kn); err != nil {
		return nil, err
	}

	secretName := kn.Spec.Console.Auth.SecretName
	if secretName == "" {
		return nil, fmt.Errorf("console.auth.secretName is required")
	}
	if err := validateConsoleRedirectURL(kn); err != nil {
		return nil, err
	}
	if err := validateConsoleProviderLogoutURL(kn); err != nil {
		return nil, err
	}

	redirectURL := consoleRedirectURL(kn)
	caFile := InterServiceTLSCAFileFor(kn)
	caDir := InterServiceTLSCADirFor(kn)
	logoutURL := kn.Spec.Console.Auth.ProviderLogoutURL
	combinedCAFile, initContainers, err := consoleLogoutTLSSettings(kn, logoutURL, caFile, caDir)
	if err != nil {
		return nil, err
	}

	oauthArgs := consoleOAuthArgs(redirectURL)
	resources := consoleContainerResources(kn)

	volumes := consoleDeploymentVolumes(kn, logoutURL != "")

	replicas := int32(1)
	dep := &appsv1.Deployment{
		ObjectMeta: ObjectMeta(kn, ComponentConsole, ComponentConsole),
		Spec: appsv1.DeploymentSpec{
			Replicas: &replicas,
			Selector: &metav1.LabelSelector{
				MatchLabels: SelectorLabels(ComponentConsole),
			},
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{
					Labels: ComponentLabels(kn, ComponentConsole),
				},
				Spec: corev1.PodSpec{
					InitContainers: initContainers,
					SecurityContext: &corev1.PodSecurityContext{
						RunAsNonRoot: ptr.To(true),
						SeccompProfile: &corev1.SeccompProfile{
							Type: corev1.SeccompProfileTypeRuntimeDefault,
						},
					},
					Containers: []corev1.Container{
						consoleOAuth2ProxyContainer(oauth2ProxyImage, oauthArgs, secretName, caDir, combinedCAFile, resources),
						consoleAppContainer(kn, consoleImage, resources),
					},
					Volumes: volumes,
				},
			},
		},
	}

	return dep, nil
}

// validateConsoleEffectiveIssuer rejects an enabled Console without the
// effective OIDC issuer required by oauth2-proxy.
func validateConsoleEffectiveIssuer(kn *kubernautv1alpha2.Kubernaut) error {
	if kn.Spec.ConsoleEnabled() && kn.Spec.ConsoleIssuerURL() == "" {
		return fmt.Errorf("console requires a valid effective OIDC issuer")
	}
	return nil
}

func consoleOAuthArgs(redirectURL string) []string {
	return []string{
		"--alpha-config=" + consoleOAuth2ProxyConfigMountPath,
		fmt.Sprintf("--redirect-url=%s", redirectURL),
		"--skip-provider-button=true",
		"--cookie-name=_kubernaut_console",
		"--cookie-secure=true",
		"--cookie-samesite=lax",
		"--email-domain=*",
		"--skip-jwt-bearer-tokens=true",
		"--cookie-refresh=25m",
		"--ping-path=/oauth2/ping",
		// #363 (kubernaut-console): content-hashed build artifacts under
		// /assets/ and the favicon are immutable public files carrying no
		// session data. Exempting them keeps an expired session cookie from
		// serving the IdP login redirect in place of CSS/JS, which silently
		// broke styling. Everything else -- index.html, runtime-config.js,
		// the /a2a/, /mcp/, /.well-known/ and console API routes -- remains
		// authentication-protected. nginx complements the exemption with a
		// ^~ /assets/ location that 404s missing files, so the SPA fallback
		// cannot serve index.html to an unauthenticated /assets/ probe.
		// oauth2-proxy matches the decoded path
		// without query parameters and declines the exemption for ambiguous
		// paths (traversal, repeated slashes, semicolons, backslashes), so
		// the anchored regexes cannot be abused to reach protected routes.
		"--skip-auth-route=^/assets/",
		"--skip-auth-route=^/favicon\\.ico$",
	}
}

const (
	consoleCombinedCADir  = "/etc/ssl/combined"
	consoleCombinedCAFile = consoleCombinedCADir + "/ca-bundle.crt"
)

func consoleLogoutTLSSettings(kn *kubernautv1alpha2.Kubernaut, logoutURL, caFile, caDir string) (string, []corev1.Container, error) {
	if logoutURL == "" {
		return "", nil, nil
	}
	// #483: oauth2-proxy's backendLogout uses http.Get rather than the provider
	// client configured by --provider-ca-file. Reuse the operator's existing
	// merged system/provider trust pattern so self-signed endpoints remain
	// certificate-verified without changing the pinned oauth2-proxy image.
	initImage, err := ResolveImage(kn, "init-ubi-minimal")
	if err != nil {
		return "", nil, err
	}
	return consoleCombinedCAFile, []corev1.Container{consoleLogoutCAInitContainer(kn, initImage, caFile, caDir)}, nil
}

func consoleDeploymentVolumes(kn *kubernautv1alpha2.Kubernaut, includeCombinedCA bool) []corev1.Volume {
	volumes := []corev1.Volume{
		{Name: "nginx-tmp", VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}},
		{Name: "nginx-config", VolumeSource: corev1.VolumeSource{ConfigMap: &corev1.ConfigMapVolumeSource{
			LocalObjectReference: corev1.LocalObjectReference{Name: ComponentConsole + "-nginx"},
		}}},
		InterServiceTLSCAVolume(kn),
	}
	if includeCombinedCA {
		// #571 documented exception (docs/security/ISSUE-571-AMBIENT-CA-EXCEPTIONS.md):
		// the pinned oauth2-proxy image's backendLogout uses a bare http.Get
		// that ignores provider CAFiles, so a merged system+provider bundle is
		// assembled for SSL_CERT_FILE. The staging volume is memory-backed,
		// written only by the build-ca-bundle init container, and mounted
		// read-only by the oauth2-proxy container.
		volumes = append(volumes, corev1.Volume{
			Name: "combined-ca",
			VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{
				Medium:    corev1.StorageMediumMemory,
				SizeLimit: ambientCAStagingSizeLimit,
			}},
		})
	}
	volumes = append(volumes, corev1.Volume{
		Name: consoleOAuth2ProxyConfigVolume,
		VolumeSource: corev1.VolumeSource{ConfigMap: &corev1.ConfigMapVolumeSource{
			LocalObjectReference: corev1.LocalObjectReference{Name: ComponentConsole + "-oauth2-proxy"},
			Items:                []corev1.KeyToPath{{Key: consoleOAuth2ProxyConfigKey, Path: consoleOAuth2ProxyConfigKey}},
		}},
	})
	return volumes
}

func consoleLogoutCAInitContainer(kn *kubernautv1alpha2.Kubernaut, image, caFile, caDir string) corev1.Container {
	return corev1.Container{
		Name:            "build-ca-bundle",
		Image:           image,
		ImagePullPolicy: kn.Spec.Image.PullPolicy,
		Command: []string{
			"sh", "-c", "cat /etc/pki/ca-trust/extracted/pem/tls-ca-bundle.pem \"$1\" > /combined/ca-bundle.crt",
			"build-ca-bundle", caFile,
		},
		VolumeMounts: []corev1.VolumeMount{
			{Name: "tls-ca", MountPath: caDir, ReadOnly: true},
			{Name: "combined-ca", MountPath: "/combined"},
		},
		SecurityContext: &corev1.SecurityContext{
			RunAsNonRoot:             ptr.To(true),
			AllowPrivilegeEscalation: ptr.To(false),
			Capabilities:             &corev1.Capabilities{Drop: []corev1.Capability{"ALL"}},
			SeccompProfile:           &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeRuntimeDefault},
		},
	}
}

// consoleOAuth2ProxyContainer builds the oauth2-proxy sidecar container that
// terminates OIDC auth in front of the static console container.
func consoleOAuth2ProxyContainer(image string, args []string, secretName, caDir, combinedCAFile string, resources corev1.ResourceRequirements) corev1.Container {
	env := []corev1.EnvVar{
		{Name: "OAUTH2_PROXY_CLIENT_ID", ValueFrom: &corev1.EnvVarSource{
			SecretKeyRef: &corev1.SecretKeySelector{
				LocalObjectReference: corev1.LocalObjectReference{Name: secretName},
				Key:                  "client-id",
			},
		}},
		{Name: "OAUTH2_PROXY_CLIENT_SECRET", ValueFrom: &corev1.EnvVarSource{
			SecretKeyRef: &corev1.SecretKeySelector{
				LocalObjectReference: corev1.LocalObjectReference{Name: secretName},
				Key:                  "client-secret",
			},
		}},
		{Name: "OAUTH2_PROXY_COOKIE_SECRET", ValueFrom: &corev1.EnvVarSource{
			SecretKeyRef: &corev1.SecretKeySelector{
				LocalObjectReference: corev1.LocalObjectReference{Name: secretName},
				Key:                  "cookie-secret",
			},
		}},
	}
	if combinedCAFile != "" {
		env = append(env, corev1.EnvVar{Name: "SSL_CERT_FILE", Value: combinedCAFile})
	}
	volumeMounts := []corev1.VolumeMount{
		{Name: consoleOAuth2ProxyConfigVolume, MountPath: consoleOAuth2ProxyConfigMountPath, SubPath: consoleOAuth2ProxyConfigKey, ReadOnly: true},
		{Name: "tls-ca", MountPath: caDir, ReadOnly: true},
	}
	if combinedCAFile != "" {
		volumeMounts = append(volumeMounts, corev1.VolumeMount{
			Name: "combined-ca", MountPath: consoleCombinedCADir, ReadOnly: true,
		})
	}

	return corev1.Container{
		Name:         "oauth2-proxy",
		Image:        image,
		Args:         args,
		VolumeMounts: volumeMounts,
		Env:          env,
		Ports: []corev1.ContainerPort{
			{Name: "http", ContainerPort: consoleProxyPort, Protocol: corev1.ProtocolTCP},
		},
		SecurityContext: &corev1.SecurityContext{
			AllowPrivilegeEscalation: ptr.To(false),
			Capabilities:             &corev1.Capabilities{Drop: []corev1.Capability{"ALL"}},
			ReadOnlyRootFilesystem:   ptr.To(true),
		},
		ReadinessProbe: &corev1.Probe{
			ProbeHandler: corev1.ProbeHandler{HTTPGet: &corev1.HTTPGetAction{
				Path: "/oauth2/ping", Port: intstr.FromInt32(consoleProxyPort),
			}},
			InitialDelaySeconds: 3, PeriodSeconds: 5,
		},
		LivenessProbe: &corev1.Probe{
			ProbeHandler: corev1.ProbeHandler{HTTPGet: &corev1.HTTPGetAction{
				Path: "/oauth2/ping", Port: intstr.FromInt32(consoleProxyPort),
			}},
			InitialDelaySeconds: 10, PeriodSeconds: 15,
		},
		Resources: resources,
	}
}

// consoleAppContainer builds the static nginx container that serves the
// console SPA and proxies /a2a, /mcp, and /.well-known to API Frontend.
func consoleAppContainer(kn *kubernautv1alpha2.Kubernaut, image string, resources corev1.ResourceRequirements) corev1.Container {
	return corev1.Container{
		Name:            "console",
		Image:           image,
		ImagePullPolicy: kn.Spec.Image.PullPolicy,
		Ports: []corev1.ContainerPort{
			{Name: "static", ContainerPort: consoleStaticPort, Protocol: corev1.ProtocolTCP},
		},
		SecurityContext: &corev1.SecurityContext{
			AllowPrivilegeEscalation: ptr.To(false),
			Capabilities:             &corev1.Capabilities{Drop: []corev1.Capability{"ALL"}},
		},
		ReadinessProbe: &corev1.Probe{
			ProbeHandler: corev1.ProbeHandler{HTTPGet: &corev1.HTTPGetAction{
				Path: "/healthz", Port: intstr.FromInt32(consoleStaticPort),
			}},
			InitialDelaySeconds: 2, PeriodSeconds: 5,
		},
		LivenessProbe: &corev1.Probe{
			ProbeHandler: corev1.ProbeHandler{HTTPGet: &corev1.HTTPGetAction{
				Path: "/healthz", Port: intstr.FromInt32(consoleStaticPort),
			}},
			InitialDelaySeconds: 5, PeriodSeconds: 10,
		},
		Resources: resources,
		VolumeMounts: []corev1.VolumeMount{
			{Name: "nginx-tmp", MountPath: "/tmp"},
			{Name: "nginx-config", MountPath: "/opt/app-root/etc/nginx.d/kubernaut-http.conf", SubPath: "http.conf", ReadOnly: true},
			{Name: "nginx-config", MountPath: "/opt/app-root/etc/nginx.default.d/kubernaut-server.conf", SubPath: "server.conf", ReadOnly: true},
			InterServiceTLSCAMount(kn),
		},
	}
}

// ConsoleService builds the Service for the console.
func ConsoleService(kn *kubernautv1alpha2.Kubernaut) *corev1.Service {
	return &corev1.Service{
		ObjectMeta: ObjectMeta(kn, ComponentConsole, ComponentConsole),
		Spec: corev1.ServiceSpec{
			Selector: SelectorLabels(ComponentConsole),
			Ports: []corev1.ServicePort{
				{Name: "http", Port: consoleProxyPort, TargetPort: intstr.FromString("http"), Protocol: corev1.ProtocolTCP},
			},
		},
	}
}

// ConsoleNginxConfigMap builds the nginx configuration ConfigMap for the console.
func ConsoleNginxConfigMap(kn *kubernautv1alpha2.Kubernaut) *corev1.ConfigMap {
	afURL := fmt.Sprintf("https://%s.%s.svc:%d", ComponentAPIFrontend, kn.Namespace, PortHTTPS)
	// #702: the deployment mode is derived from the hub's own fleet
	// configuration. The operator is the authoritative topology source; the
	// browser never derives it (console design rule N04).
	deploymentMode := "local"
	if kn.Spec.FleetEnabled() {
		deploymentMode = "fleet"
	}

	return &corev1.ConfigMap{
		ObjectMeta: ObjectMeta(kn, ComponentConsole+"-nginx", ComponentConsole),
		Data: map[string]string{
			"http.conf":   consoleNginxHTTPConf(),
			"server.conf": consoleNginxServerConf(afURL, kn.Spec.Console.EnableRawThinkingValue(), deploymentMode, InterServiceTLSCAFileFor(kn)),
		},
	}
}

type consoleOAuth2ProxyConfigYAML struct {
	Server               consoleOAuth2ProxyServerYAML         `json:"server" yaml:"server"`
	UpstreamConfig       consoleOAuth2ProxyUpstreamConfigYAML `json:"upstreamConfig" yaml:"upstreamConfig"`
	InjectRequestHeaders []consoleOAuth2ProxyHeaderYAML       `json:"injectRequestHeaders" yaml:"injectRequestHeaders"`
	Providers            []consoleOAuth2ProxyProviderYAML     `json:"providers" yaml:"providers"`
}

type consoleOAuth2ProxyServerYAML struct {
	BindAddress string `json:"bindAddress" yaml:"bindAddress"`
}

type consoleOAuth2ProxyUpstreamConfigYAML struct {
	Upstreams []consoleOAuth2ProxyUpstreamYAML `json:"upstreams" yaml:"upstreams"`
}

type consoleOAuth2ProxyUpstreamYAML struct {
	ID   string `json:"id" yaml:"id"`
	Path string `json:"path" yaml:"path"`
	URI  string `json:"uri" yaml:"uri"`
}

type consoleOAuth2ProxyHeaderYAML struct {
	Name   string                              `json:"name" yaml:"name"`
	Values []consoleOAuth2ProxyHeaderValueYAML `json:"values" yaml:"values"`
}

type consoleOAuth2ProxyHeaderValueYAML struct {
	ClaimSource *consoleOAuth2ProxyClaimSourceYAML `json:"claimSource,omitempty" yaml:"claimSource,omitempty"`
}

type consoleOAuth2ProxyClaimSourceYAML struct {
	Claim string `json:"claim" yaml:"claim"`
}

// consoleOAuth2ProxyEnvPlaceholder renders an environment placeholder as a
// YAML literal scalar. OAuth2 Proxy substitutes environment references before
// decoding its alpha YAML, so a block scalar keeps YAML-significant credential
// characters such as ':', '#', and '[' inside the scalar value.
type consoleOAuth2ProxyEnvPlaceholder string

func (v consoleOAuth2ProxyEnvPlaceholder) MarshalYAML() (any, error) {
	return &yamlv3.Node{
		Kind:  yamlv3.ScalarNode,
		Tag:   "!!str",
		Value: string(v),
		Style: yamlv3.LiteralStyle,
	}, nil
}

type consoleOAuth2ProxyProviderYAML struct {
	ID                       string                           `json:"id" yaml:"id"`
	Type                     string                           `json:"provider" yaml:"provider"`
	ClientID                 consoleOAuth2ProxyEnvPlaceholder `json:"clientID" yaml:"clientID"`
	ClientSecret             consoleOAuth2ProxyEnvPlaceholder `json:"clientSecret" yaml:"clientSecret"`
	CAFiles                  []string                         `json:"caFiles" yaml:"caFiles"`
	UseSystemTrustStore      bool                             `json:"useSystemTrustStore" yaml:"useSystemTrustStore"`
	OIDCConfig               consoleOAuth2ProxyOIDCYAML       `json:"oidcConfig" yaml:"oidcConfig"`
	Scope                    string                           `json:"scope" yaml:"scope"`
	AdditionalClaims         []string                         `json:"additionalClaims" yaml:"additionalClaims"`
	SkipClaimsFromProfileURL bool                             `json:"skipClaimsFromProfileURL" yaml:"skipClaimsFromProfileURL"`
	BackendLogoutURL         string                           `json:"backendLogoutURL,omitempty" yaml:"backendLogoutURL,omitempty"`
}

type consoleOAuth2ProxyOIDCYAML struct {
	IssuerURL string `json:"issuerURL" yaml:"issuerURL"`
}

var marshalConsoleOAuth2ProxyYAML = func(config consoleOAuth2ProxyConfigYAML) ([]byte, error) {
	return yamlv3.Marshal(config)
}

// ConsoleOAuth2ProxyConfigMap builds the alpha configuration consumed by the
// Console oauth2-proxy sidecar. Credentials remain environment substitutions
// so the Secret values never enter ConfigMap data. The placeholders are
// rendered as YAML literal scalars because OAuth2 Proxy substitutes them before
// parsing the alpha configuration.
func ConsoleOAuth2ProxyConfigMap(kn *kubernautv1alpha2.Kubernaut) (*corev1.ConfigMap, error) {
	if err := validateConsoleEffectiveIssuer(kn); err != nil {
		return nil, err
	}
	if err := validateConsoleProviderLogoutURL(kn); err != nil {
		return nil, err
	}
	issuerURL := kn.Spec.ConsoleIssuerURL()

	config := consoleOAuth2ProxyConfigYAML{
		Server: consoleOAuth2ProxyServerYAML{BindAddress: "0.0.0.0:4180"},
		UpstreamConfig: consoleOAuth2ProxyUpstreamConfigYAML{
			Upstreams: []consoleOAuth2ProxyUpstreamYAML{{
				ID: "console", Path: "/", URI: "http://localhost:8080",
			}},
		},
		InjectRequestHeaders: []consoleOAuth2ProxyHeaderYAML{{
			Name: "X-Forwarded-Access-Token",
			Values: []consoleOAuth2ProxyHeaderValueYAML{{
				ClaimSource: &consoleOAuth2ProxyClaimSourceYAML{Claim: "access_token"},
			}},
		}},
		// offline_access (#723): without it Keycloak mints no refresh token,
		// so --cookie-refresh can only refresh while the 60-min access token
		// lives and long e2e suites hard-expire mid-run. This only enables the
		// standard OIDC refresh flow for an active session; it does not extend
		// any token lifetime or weaken strictness.
		Providers: []consoleOAuth2ProxyProviderYAML{{ //nolint:gosec // client credentials are environment placeholders, never secret values
			ID:                       "oidc",
			Type:                     "oidc",
			ClientID:                 consoleOAuth2ProxyEnvPlaceholder("${OAUTH2_PROXY_CLIENT_ID}"),
			ClientSecret:             consoleOAuth2ProxyEnvPlaceholder("${OAUTH2_PROXY_CLIENT_SECRET}"),
			CAFiles:                  []string{InterServiceTLSCAFileFor(kn)},
			UseSystemTrustStore:      true,
			OIDCConfig:               consoleOAuth2ProxyOIDCYAML{IssuerURL: issuerURL},
			Scope:                    "openid email profile offline_access",
			AdditionalClaims:         []string{"iss", "sub", "sid"},
			SkipClaimsFromProfileURL: true,
			BackendLogoutURL:         kn.Spec.Console.Auth.ProviderLogoutURL,
		}},
	}

	data, err := marshalConsoleOAuth2ProxyYAML(config)
	if err != nil {
		return nil, fmt.Errorf("marshalling oauth2-proxy alpha config: %w", err)
	}
	return &corev1.ConfigMap{
		ObjectMeta: ObjectMeta(kn, ComponentConsole+"-oauth2-proxy", ComponentConsole),
		Data:       map[string]string{consoleOAuth2ProxyConfigKey: string(data)},
	}, nil
}

// consoleNginxHTTPConf returns the http-level nginx directives (rate-limit
// zones, gzip) shared by every Console deployment.
func consoleNginxHTTPConf() string {
	return `limit_req_zone $binary_remote_addr zone=api:10m rate=30r/s;
limit_req_zone $binary_remote_addr zone=mcp:10m rate=10r/s;

gzip on;
gzip_types text/plain text/css application/json application/javascript text/xml application/xml text/javascript image/svg+xml;
gzip_min_length 256;
gzip_vary on;
`
}

// consoleAPIProxyLocation renders the NGINX location that routes the
// authenticated Console policy and inventory read API (#638,
// GET /api/v1/console/...) to API Frontend. The bare proxy_pass (no URI
// part) preserves the complete request path and query string; opaque
// resource IDs survive unchanged. The ^~ modifier stops the static-asset
// regex in consoleNginxServerConf from matching IDs that happen to end in
// an asset-like extension. Authorization is forwarded from the OAuth2
// Proxy-injected X-Forwarded-Access-Token only, so client-supplied identity
// headers cannot reach AF, and the raw forwarded token plus the
// client-forgeable X-Forwarded-User/Email identity headers are not passed on
// to AF (#668; AF authenticates solely via Authorization: Bearer, so the
// clears are defense-in-depth). limit_except restricts the boundary to reads
// (HEAD stays permitted, matching AF's Go ServeMux "GET" pattern
// registration). Server-level proxy_ssl_verify on and the trusted
// service CA apply to this upstream.
//
// The prefix deliberately matches only the slashed /api/v1/console/
// namespace: every endpoint the Console read client issues
// (kubernaut-console#164) is a sub-path of that prefix, and the slashless
// /api/v1/console root is left to the SPA fallback. Unlike the /a2a/
// location, the long proxy_read_timeout/proxy_send_timeout streaming
// overrides are intentionally omitted: these are plain authenticated GETs,
// so NGINX's 60s defaults apply.
func consoleAPIProxyLocation(afURL string) string {
	return fmt.Sprintf(`location ^~ /api/v1/console/ {
  limit_req zone=api burst=50 nodelay;
  proxy_pass %s;
  proxy_http_version 1.1;
  proxy_set_header Connection "";
  proxy_set_header Host $host;
  proxy_set_header X-Real-IP $remote_addr;
  proxy_set_header X-Forwarded-For $proxy_add_x_forwarded_for;
  proxy_set_header Authorization "Bearer $http_x_forwarded_access_token";
  proxy_set_header X-Forwarded-Access-Token "";
  proxy_set_header X-Forwarded-User "";
  proxy_set_header X-Forwarded-Email "";
  limit_except GET { deny all; }
  proxy_buffering off;
  proxy_cache off;
}
`, afURL)
}

// consoleInvestigationCancelProxyLocation renders the NGINX location that
// routes the browser-safe interactive-investigation cancellation
// (#710, kubernaut-console#348 / ADR-013) to API Frontend
// (kubernaut#2370: POST /api/v1/console/investigations/{rr_id}/cancel).
// The console issues a body-less keepalive POST on pagehide, same-origin
// behind oauth2-proxy; without this location the POST is denied by the read
// location's GET-only boundary (or would fall into the SPA fallback as a
// 405), so the cancellation is silently lost and the session waits for KA
// inactivity reclamation -- the up-to-30-minute dead-session window
// kubernaut#2370 was built to close.
//
// The ^~ prefix is deliberately longer than the read location's
// /api/v1/console/ prefix: nginx picks the longest matching ^~ prefix
// regardless of declaration order, and ^~ suppresses the static-asset
// regex, so rr_ids that look like filenames (e.g. .../rr.foo.js/cancel)
// cannot be hijacked. The bare proxy_pass (no URI part) preserves the
// complete request path. Authorization is forwarded from the OAuth2
// Proxy-injected X-Forwarded-Access-Token only, and the raw token plus the
// client-forgeable X-Forwarded-User/Email identity headers are cleared
// toward AF (#668 parity). limit_except restricts the boundary to POST,
// mirroring AF's Go 1.22 method-pattern registration, which answers every
// other method with 405 before the handler runs. The upstream route has
// its own bounded write deadline and a closed empty query set, so a 30s
// proxy_read_timeout suffices. proxy_buffering/proxy_cache overrides are
// intentionally omitted like the /mcp location: the response is a small
// one-shot status document, not a stream, so NGINX's defaults apply.
// Server-level proxy_ssl_verify on and the trusted service CA apply to
// this upstream.
func consoleInvestigationCancelProxyLocation(afURL string) string {
	return fmt.Sprintf(`location ^~ /api/v1/console/investigations/ {
  limit_req zone=api burst=20 nodelay;
  proxy_pass %s;
  proxy_http_version 1.1;
  proxy_set_header Connection "";
  proxy_set_header Host $host;
  proxy_set_header X-Real-IP $remote_addr;
  proxy_set_header X-Forwarded-For $proxy_add_x_forwarded_for;
  proxy_set_header Authorization "Bearer $http_x_forwarded_access_token";
  proxy_set_header X-Forwarded-Access-Token "";
  proxy_set_header X-Forwarded-User "";
  proxy_set_header X-Forwarded-Email "";
  limit_except POST { deny all; }
  proxy_read_timeout 30s;
}
`, afURL)
}

// consoleA2AProxyLocation renders the NGINX location that proxies the
// authenticated A2A task/chat streams to AF. Authorization is rewritten from
// the OAuth2 Proxy-injected X-Forwarded-Access-Token, and the raw token plus
// the client-forgeable X-Forwarded-User/Email identity headers are cleared
// toward AF (#668; AF authenticates solely via Authorization: Bearer, so the
// clears are defense-in-depth). The long streaming timeouts keep SSE/chat
// streams alive; server-level proxy_ssl_verify on applies to this upstream.
func consoleA2AProxyLocation(afURL string) string {
	return fmt.Sprintf(`location /a2a/ {
  limit_req zone=api burst=50 nodelay;
  proxy_pass %s;
  proxy_http_version 1.1;
  proxy_set_header Connection "";
  proxy_set_header Host $host;
  proxy_set_header X-Real-IP $remote_addr;
  proxy_set_header X-Forwarded-For $proxy_add_x_forwarded_for;
  proxy_set_header Authorization "Bearer $http_x_forwarded_access_token";
  proxy_set_header X-Forwarded-Access-Token "";
  proxy_set_header X-Forwarded-User "";
  proxy_set_header X-Forwarded-Email "";
  proxy_buffering off;
  proxy_cache off;
  proxy_read_timeout 3600s;
  proxy_send_timeout 3600s;
  send_timeout 3600s;
  keepalive_timeout 3600s;
}`, afURL)
}

// consoleMCPProxyLocation renders the NGINX location that proxies the MCP
// JSON-RPC endpoint to AF. Authorization is rewritten from the OAuth2
// Proxy-injected X-Forwarded-Access-Token, and the raw token plus the
// client-forgeable X-Forwarded-User/Email identity headers are cleared
// toward AF (#668; AF authenticates solely via Authorization: Bearer, so the
// clears are defense-in-depth). Mcp-Session-Id must survive the proxy hop
// for streamable HTTP resumption; server-level proxy_ssl_verify on applies
// to this upstream.
func consoleMCPProxyLocation(afURL string) string {
	return fmt.Sprintf(`location = /mcp {
  limit_req zone=mcp burst=20 nodelay;
  proxy_pass %s;
  proxy_http_version 1.1;
  proxy_set_header Host $host;
  proxy_set_header X-Real-IP $remote_addr;
  proxy_set_header X-Forwarded-For $proxy_add_x_forwarded_for;
  proxy_set_header Authorization "Bearer $http_x_forwarded_access_token";
  proxy_set_header X-Forwarded-Access-Token "";
  proxy_set_header X-Forwarded-User "";
  proxy_set_header X-Forwarded-Email "";
  proxy_set_header Mcp-Session-Id $http_mcp_session_id;
  proxy_read_timeout 30s;
  proxy_hide_header Access-Control-Expose-Headers;
  add_header Access-Control-Expose-Headers "Mcp-Session-Id" always;
}`, afURL)
}

// consoleSecurityHeaderDirectives is the complete security-header set applied
// at server level. nginx add_header inheritance stops at the first location
// that defines its own add_header, so every location adding any header must
// re-declare the full set or its responses silently drop the rest (#713; the
// public asset locations are the current re-declaration sites). Lines are
// two-space indented so the block reads uniformly inside location bodies;
// nginx ignores indentation.
const consoleSecurityHeaderDirectives = `  add_header Content-Security-Policy "default-src 'self'; script-src 'self'; style-src 'self' 'unsafe-inline' https://fonts.googleapis.com; img-src 'self' data:; connect-src 'self'; font-src 'self' https://fonts.gstatic.com; frame-ancestors 'none'; base-uri 'self'; form-action 'self'" always;
  add_header X-Content-Type-Options "nosniff" always;
  add_header X-Frame-Options "DENY" always;
  add_header Referrer-Policy "strict-origin-when-cross-origin" always;
  add_header Permissions-Policy "camera=(), microphone=(), geolocation=()" always;
  add_header Strict-Transport-Security "max-age=31536000; includeSubDomains" always;`

// consoleAssetsNginxLocation renders the NGINX location for the immutable,
// content-hashed /assets/ build artifacts. oauth2-proxy exempts ^/assets/ from
// authentication (#363, kubernaut-console), so this ^~ prefix match -- which
// outranks the static-asset regex and the SPA fallback -- must 404 missing
// files: an unauthenticated probe for an extension-less or nonexistent path
// under /assets/ can never receive the SPA shell (index.html stays
// auth-protected). Serving is unthrottled by design: static files with no
// upstream or session cost.
func consoleAssetsNginxLocation() string {
	return consoleStaticAssetNginxLocation("^~ /assets/")
}

// consoleStaticFileExtensionsNginxLocation renders the NGINX location serving
// extension-matched static files (favicon, fonts, images) from the console
// image. The #363 auth exemption makes favicon.ico publicly reachable through
// this regex location, so it carries the same public-surface header
// treatment as the /assets/ location.
func consoleStaticFileExtensionsNginxLocation() string {
	return consoleStaticAssetNginxLocation(`~* \.(js|css|png|jpg|jpeg|gif|ico|svg|woff2?|ttf|eot)$`)
}

// consoleStaticAssetNginxLocation renders the shared body of the two static
// asset locations (#713, parity with kubernaut-console #365): a single
// explicit Cache-Control add_header (the expires directive emitted a second
// Cache-Control header), the complete security-header set re-declared because
// nginx add_header inheritance stops once a location defines its own
// add_header and both surfaces are publicly reachable via the #363 auth
// exemption, and a 404 fallback so probes for missing files can never reach
// the SPA shell.
func consoleStaticAssetNginxLocation(matcher string) string {
	return fmt.Sprintf(`location %s {
  add_header Cache-Control "public, max-age=31536000, immutable";
%s
  try_files $uri =404;
}`, matcher, consoleSecurityHeaderDirectives)
}

// consoleNginxServerConf returns the server-level nginx directives: security
// headers, TLS trust for the AF upstream, and the location blocks proxying
// /a2a/, /mcp, /.well-known/, the authenticated console read API (#638),
// the browser-safe investigation cancellation POST (#710),
// static assets, /runtime-config.js (#314), and the SPA fallback. Every
// location that rewrites Authorization from the OAuth2 Proxy token also
// clears X-Forwarded-Access-Token (the trusted raw credential) and the
// client-forgeable X-Forwarded-User/Email identity headers toward AF (#668):
// AF authenticates solely via Authorization: Bearer, so the clears are
// defense-in-depth with no behavior change. The /.well-known/ location,
// which performs no Authorization rewrite, carries the same clears (#679),
// closing the last AF-proxied location that forwarded client-supplied
// X-Forwarded-* headers raw.
func consoleNginxServerConf(afURL string, enableRawThinking bool, deploymentMode string, caFiles ...string) string {
	caFile := InterServiceTLSCAFile
	if len(caFiles) > 0 && caFiles[0] != "" {
		caFile = caFiles[0]
	}
	return fmt.Sprintf(`%s

proxy_ssl_trusted_certificate %s;
proxy_ssl_verify on;
proxy_ssl_server_name on;

%s

%s

location /.well-known/ {
  proxy_pass %s;
  proxy_http_version 1.1;
  proxy_set_header Host $host;
  # Parity with the other AF-proxied locations: normalize the forwarded
  # client IP headers rather than passing client-supplied values raw.
  proxy_set_header X-Real-IP $remote_addr;
  proxy_set_header X-Forwarded-For $proxy_add_x_forwarded_for;
  # #679: clear the OAuth2 Proxy-injected raw token and the
  # client-forgeable identity headers toward AF. AF authenticates
  # solely via Authorization: Bearer and reads none of these, so this
  # is defense-in-depth only; the location keeps no Authorization
  # rewrite because it proxies public discovery documents.
  proxy_set_header X-Forwarded-Access-Token "";
  proxy_set_header X-Forwarded-User "";
  proxy_set_header X-Forwarded-Email "";
}

%s

%s

%s

%s

# #314: the console loads this same-origin script unconditionally on every
# page load to source window.__KUBERNAUT_CONFIG__.enableRawThinking, which
# hides the "Hide/Show raw thinking" header button when disabled. Default
# false keeps raw thinking hidden for new users; set
# spec.console.enableRawThinking=true only for explicit diagnostic access.
# #702: deploymentMode is the console's authoritative topology, derived from
# spec.fleet.enabled by the operator. In local mode the console reads managed
# resources directly and ignores the cluster label; in fleet mode the
# Clusters section is visible and list reads require an explicit cluster
# filter. The mode changes only by redeploying -- no runtime mutation path.
# The deploymentMode value uses JavaScript single quotes because this return
# body is a single nginx double-quoted token: an unescaped double quote would
# terminate the token and make server.conf unparseable.
location = /runtime-config.js {
  default_type application/javascript;
  add_header Cache-Control "no-cache, must-revalidate" always;
  return 200 "window.__KUBERNAUT_CONFIG__ = { enableRawThinking: %t, deploymentMode: '%s' };\n";
}

location / {
  add_header Cache-Control "no-cache, must-revalidate";
  try_files $uri $uri/ /index.html;
}
`, consoleSecurityHeaderDirectives, caFile, consoleA2AProxyLocation(afURL), consoleMCPProxyLocation(afURL), afURL, consoleInvestigationCancelProxyLocation(afURL), consoleAPIProxyLocation(afURL), consoleAssetsNginxLocation(), consoleStaticFileExtensionsNginxLocation(), enableRawThinking, deploymentMode)
}

func consoleRedirectURL(kn *kubernautv1alpha2.Kubernaut) string {
	return kn.Spec.Console.Auth.RedirectURL
}

func consoleContainerResources(kn *kubernautv1alpha2.Kubernaut) corev1.ResourceRequirements {
	return MergeResources(kn.Spec.Console.Resources)
}
