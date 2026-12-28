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

package kind

import (
	"context"
	_ "embed"
	"encoding/json"
	"fmt"
	"net/http"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/utils/ptr"
)

// The realm is intentionally based on the upstream Kubernaut Keycloak E2E
// fixture: the Console and API Frontend clients, sre-user/password, /sre
// membership, groups mapper, and API/Console audience mapper are retained.
// This lane uses upstream Keycloak itself, not Dex or a test OIDC stub.
//
//go:embed keycloak-realm-demo.json
var qualificationKeycloakRealm string

// ValidateQualificationRealmScopeReferences checks that every client scope
// referenced by a client in the embedded realm (defaultClientScopes and
// optionalClientScopes) resolves to an entry in the realm's clientScopes.
// Hand-authored realm imports do not auto-seed Keycloak's standard scopes
// (see the profile scope's description in the realm file), so an undefined
// reference is dead config: Keycloak rejects the matching scope request
// with invalid_scope at login time. Caught for #723, where the console
// oauth2-proxy began requesting offline_access.
func ValidateQualificationRealmScopeReferences() error {
	var realm struct {
		Clients []struct {
			ClientID             string   `json:"clientId"`
			DefaultClientScopes  []string `json:"defaultClientScopes"`
			OptionalClientScopes []string `json:"optionalClientScopes"`
		} `json:"clients"`
		ClientScopes []struct {
			Name string `json:"name"`
		} `json:"clientScopes"`
	}
	if err := json.Unmarshal([]byte(qualificationKeycloakRealm), &realm); err != nil {
		return fmt.Errorf("parsing embedded Keycloak realm: %w", err)
	}
	defined := make(map[string]struct{}, len(realm.ClientScopes))
	for _, scope := range realm.ClientScopes {
		defined[scope.Name] = struct{}{}
	}
	for _, client := range realm.Clients {
		referenced := make([]string, 0, len(client.DefaultClientScopes)+len(client.OptionalClientScopes))
		referenced = append(referenced, client.DefaultClientScopes...)
		referenced = append(referenced, client.OptionalClientScopes...)
		for _, scope := range referenced {
			if _, ok := defined[scope]; !ok {
				return fmt.Errorf("client %q references undefined client scope %q", client.ClientID, scope)
			}
		}
	}
	return nil
}

// ValidateQualificationRealmScopeDescriptions enforces Keycloak's H2 255-char
// DESCRIPTION column limit on every clientScope description (#723 follow-up).
// Keycloak's --import-realm batches ALL clientScope upserts together, so one
// oversized description aborts the whole realm import and the Keycloak pod
// never becomes ready. Receipt: kubernaut#2945's first CI run — the 443-char
// offline_access description here (mirrored upstream at 478 chars) failed all
// Keycloak-deploying E2E lanes at deployment rollout while unrelated lanes
// and the adjacent PR stayed green.
func ValidateQualificationRealmScopeDescriptions() error {
	return ValidateRealmScopeDescriptionLimits(qualificationKeycloakRealm)
}

// ValidateRealmScopeDescriptionLimits checks an arbitrary realm document so
// tests can probe the boundary (255 passes, 256 fails) instead of only the
// positive arm against the already-fixed fixture.
func ValidateRealmScopeDescriptionLimits(realmJSON string) error {
	var realm struct {
		ClientScopes []struct {
			Name        string `json:"name"`
			Description string `json:"description"`
		} `json:"clientScopes"`
	}
	if err := json.Unmarshal([]byte(realmJSON), &realm); err != nil {
		return fmt.Errorf("parsing realm document: %w", err)
	}
	for _, scope := range realm.ClientScopes {
		// H2's VARCHAR(255) limit is enforced by Java's String.length(),
		// i.e. UTF-16 code units: BMP characters count 1, astral-plane
		// characters count 2. One oversized description aborts the whole
		// realm import batch.
		if units := utf16Length(scope.Description); units > 255 {
			return fmt.Errorf("client scope %q description is %d chars, over the 255-char limit",
				scope.Name, units)
		}
	}
	return nil
}

// ValidateQualificationRealmUserOfflineRole checks that every user in the
// embedded realm holds the offline_access realm role. Keycloak realm-import
// creates users with NO default roles, so the client scope grant alone is
// insufficient: a role-less user's token request with scope=offline_access
// is rejected with HTTP 400 not_allowed, breaking console login at the
// token endpoint.
func ValidateQualificationRealmUserOfflineRole() error {
	return ValidateRealmUserOfflineRole(qualificationKeycloakRealm)
}

// ValidateRealmUserOfflineRole checks an arbitrary realm document so tests
// can probe the failure arm (a role-less user fails, naming the user)
// instead of only the positive arm against the already-fixed fixture.
func ValidateRealmUserOfflineRole(realmJSON string) error {
	var realm struct {
		Users []struct {
			Username   string   `json:"username"`
			RealmRoles []string `json:"realmRoles"`
		} `json:"users"`
	}
	if err := json.Unmarshal([]byte(realmJSON), &realm); err != nil {
		return fmt.Errorf("parsing realm document: %w", err)
	}
	if len(realm.Users) == 0 {
		return fmt.Errorf("realm document declares no users")
	}
	for _, user := range realm.Users {
		roles := make(map[string]struct{}, len(user.RealmRoles))
		for _, role := range user.RealmRoles {
			roles[role] = struct{}{}
		}
		if _, ok := roles["offline_access"]; !ok {
			return fmt.Errorf("user %q lacks the offline_access realm role", user.Username)
		}
	}
	return nil
}

// utf16Length returns the length of s in UTF-16 code units, matching Java's
// String.length() and therefore H2's VARCHAR length semantics.
func utf16Length(s string) int {
	units := 0
	for _, r := range s {
		if r > 0xFFFF {
			units += 2
		} else {
			units++
		}
	}
	return units
}

const (
	qualificationKeycloakRealmName = "kubernaut-demo"
	qualificationKeycloakTLSSecret = "keycloak-tls" //nolint:gosec // Kubernetes object name, not secret material
	qualificationKeycloakRealmMap  = "keycloak-realm-config"
)

// ensureQualificationKeycloak deploys the disposable upstream Keycloak
// fixture and waits until the imported realm is reachable.
func ensureQualificationKeycloak(ctx context.Context) error {
	if !qualificationLane {
		return nil
	}
	fixture, err := activeManualTLSFixture()
	if err != nil {
		return fmt.Errorf("loading the active TLS fixture for Keycloak: %w", err)
	}
	if fixture.caCertificate == nil || fixture.caKey == nil || len(fixture.caPEM) == 0 {
		return fmt.Errorf("active TLS fixture does not contain a reusable CA")
	}
	if err := ensureNamespace(ctx, qualificationKeycloakNamespace); err != nil {
		return fmt.Errorf("creating Keycloak namespace: %w", err)
	}
	keycloakTLS, err := newQualificationKeycloakTLSSecret(fixture)
	if err != nil {
		return fmt.Errorf("creating Keycloak TLS fixture: %w", err)
	}
	if err := applyYAML(ctx,
		keycloakTLS,
		qualificationKeycloakRealmConfigMap(),
		qualificationKeycloakDeployment(),
		qualificationKeycloakServiceObject(),
		qualificationKeycloakAliasService(),
		qualificationConsoleOIDCSecret(),
	); err != nil {
		return fmt.Errorf("applying Keycloak qualification fixtures: %w", err)
	}
	if _, err := kubectl(
		ctx, "rollout", "status", "deployment/keycloak", "-n", qualificationKeycloakNamespace, "--timeout=5m",
	); err != nil {
		return fmt.Errorf("waiting for Keycloak rollout: %w", err)
	}
	if err := pollUntilSuccess(ctx, 3*time.Minute, 2*time.Second, func() error {
		client := qualificationHTTPClient(fixture.caPEM, nil)
		request, requestErr := http.NewRequestWithContext(
			ctx, http.MethodGet, "https://keycloak:8443/realms/"+qualificationKeycloakRealmName, nil,
		)
		if requestErr != nil {
			return requestErr
		}
		resp, getErr := client.Do(request)
		if getErr != nil {
			return getErr
		}
		defer func() { _ = resp.Body.Close() }()
		if resp.StatusCode != http.StatusOK {
			return fmt.Errorf("keycloak realm endpoint returned HTTP %d", resp.StatusCode)
		}
		return nil
	}); err != nil {
		return fmt.Errorf("waiting for the imported Keycloak realm: %w", err)
	}
	return nil
}

// newQualificationKeycloakTLSSecret creates the Keycloak leaf certificate
// signed by the active administrator-owned manual TLS fixture.
func newQualificationKeycloakTLSSecret(fixture manualTLSFixture) (*corev1.Secret, error) {
	certificate, key, err := generateManualLeaf(
		time.Now().UTC(), fixture.caCertificate, fixture.caKey,
		qualificationKeycloakService, qualificationKeycloakNamespace, "keycloak",
	)
	if err != nil {
		return nil, err
	}
	return &corev1.Secret{
		TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "Secret"},
		ObjectMeta: metav1.ObjectMeta{
			Name:      qualificationKeycloakTLSSecret,
			Namespace: qualificationKeycloakNamespace,
			Labels: map[string]string{
				"app.kubernetes.io/managed-by": "issue-609-qualification",
				"kubernaut.ai/qualification":   "issue-609",
			},
		},
		Type: corev1.SecretTypeTLS,
		Data: map[string][]byte{
			corev1.TLSCertKey:       certificate,
			corev1.TLSPrivateKeyKey: key,
			"ca.crt":                append([]byte(nil), fixture.caPEM...),
		},
	}, nil
}

// qualificationKeycloakRealmConfigMap returns the embedded upstream realm
// import consumed by the disposable Keycloak deployment.
func qualificationKeycloakRealmConfigMap() *corev1.ConfigMap {
	return &corev1.ConfigMap{
		TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "ConfigMap"},
		ObjectMeta: metav1.ObjectMeta{
			Name:      qualificationKeycloakRealmMap,
			Namespace: qualificationKeycloakNamespace,
			Labels: map[string]string{
				"app.kubernetes.io/managed-by": "issue-609-qualification",
				"kubernaut.ai/qualification":   "issue-609",
			},
		},
		Data: map[string]string{
			"kubernaut-demo-realm.json": qualificationKeycloakRealm,
		},
	}
}

// qualificationKeycloakDeployment returns the HTTPS Keycloak fixture
// deployment with its realm and TLS material mounted.
func qualificationKeycloakDeployment() *appsv1.Deployment {
	return &appsv1.Deployment{
		TypeMeta: metav1.TypeMeta{APIVersion: "apps/v1", Kind: "Deployment"},
		ObjectMeta: metav1.ObjectMeta{
			Name:      qualificationKeycloakService,
			Namespace: qualificationKeycloakNamespace,
			Labels: map[string]string{
				"app.kubernetes.io/managed-by": "issue-609-qualification",
				"kubernaut.ai/qualification":   "issue-609",
			},
		},
		Spec: appsv1.DeploymentSpec{
			Replicas: ptr.To[int32](1),
			Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"app": qualificationKeycloakService}},
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{
					"app":                        qualificationKeycloakService,
					"kubernaut.ai/qualification": "issue-609",
				}},
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{qualificationKeycloakContainer()},
					Volumes: []corev1.Volume{
						{
							Name: "realm-config",
							VolumeSource: corev1.VolumeSource{ConfigMap: &corev1.ConfigMapVolumeSource{
								LocalObjectReference: corev1.LocalObjectReference{Name: qualificationKeycloakRealmMap},
							}},
						},
						{
							Name: "tls-certs",
							VolumeSource: corev1.VolumeSource{Secret: &corev1.SecretVolumeSource{
								SecretName: qualificationKeycloakTLSSecret,
							}},
						},
					},
				},
			},
		},
	}
}

// qualificationKeycloakContainer defines the upstream Keycloak container and
// its HTTPS health probes for the qualification fixture.
func qualificationKeycloakContainer() corev1.Container {
	return corev1.Container{
		Name:  qualificationKeycloakService,
		Image: qualificationKeycloakImage(),
		Args:  []string{"start-dev", "--import-realm"},
		Env: []corev1.EnvVar{
			{Name: "KC_BOOTSTRAP_ADMIN_USERNAME", Value: "admin"},
			{Name: "KC_BOOTSTRAP_ADMIN_PASSWORD", Value: "admin"}, //nolint:gosec // disposable qualification fixture
			{Name: "KC_HTTPS_CERTIFICATE_FILE", Value: "/etc/keycloak-tls/tls.crt"},
			{Name: "KC_HTTPS_CERTIFICATE_KEY_FILE", Value: "/etc/keycloak-tls/tls.key"},
			{Name: "KC_HOSTNAME", Value: "https://keycloak:8443"},
			{Name: "KC_HOSTNAME_STRICT_HTTPS", Value: "false"},
		},
		Ports: []corev1.ContainerPort{{Name: "https", ContainerPort: 8443, Protocol: corev1.ProtocolTCP}},
		VolumeMounts: []corev1.VolumeMount{
			{Name: "realm-config", MountPath: "/opt/keycloak/data/import", ReadOnly: true},
			{Name: "tls-certs", MountPath: "/etc/keycloak-tls", ReadOnly: true},
		},
		ReadinessProbe: &corev1.Probe{
			ProbeHandler: corev1.ProbeHandler{HTTPGet: &corev1.HTTPGetAction{
				Path: "/realms/master", Port: intstr.FromInt32(8443), Scheme: corev1.URISchemeHTTPS,
			}},
			InitialDelaySeconds: 15,
			PeriodSeconds:       5,
			FailureThreshold:    24,
		},
		LivenessProbe: &corev1.Probe{
			ProbeHandler: corev1.ProbeHandler{HTTPGet: &corev1.HTTPGetAction{
				Path: "/realms/master", Port: intstr.FromInt32(8443), Scheme: corev1.URISchemeHTTPS,
			}},
			InitialDelaySeconds: 30,
			PeriodSeconds:       10,
			FailureThreshold:    12,
		},
		Resources: corev1.ResourceRequirements{
			Requests: corev1.ResourceList{
				corev1.ResourceCPU:    resourceMustParse("250m"),
				corev1.ResourceMemory: resourceMustParse("768Mi"),
			},
			Limits: corev1.ResourceList{
				corev1.ResourceCPU:    resourceMustParse("1000m"),
				corev1.ResourceMemory: resourceMustParse("1536Mi"),
			},
		},
	}
}

// qualificationKeycloakServiceObject exposes Keycloak through the loopback
// NodePort used by the qualification client.
func qualificationKeycloakServiceObject() *corev1.Service {
	return &corev1.Service{
		TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "Service"},
		ObjectMeta: metav1.ObjectMeta{
			Name:      qualificationKeycloakService,
			Namespace: qualificationKeycloakNamespace,
			Labels: map[string]string{
				"app.kubernetes.io/managed-by": "issue-609-qualification",
				"kubernaut.ai/qualification":   "issue-609",
			},
		},
		Spec: corev1.ServiceSpec{
			Type:     corev1.ServiceTypeNodePort,
			Selector: map[string]string{"app": qualificationKeycloakService},
			Ports: []corev1.ServicePort{{
				Name: "https", Port: 8443, TargetPort: intstr.FromInt32(8443), NodePort: qualificationKeycloakNodePort,
			}},
		},
	}
}

// qualificationKeycloakAliasService gives in-cluster components the stable
// keycloak service name used by the issuer and JWKS URLs.
func qualificationKeycloakAliasService() *corev1.Service {
	return &corev1.Service{
		TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "Service"},
		ObjectMeta: metav1.ObjectMeta{
			Name:      qualificationKeycloakService,
			Namespace: kubernautNamespace,
			Labels: map[string]string{
				"app.kubernetes.io/managed-by": "issue-609-qualification",
				"kubernaut.ai/qualification":   "issue-609",
			},
		},
		Spec: corev1.ServiceSpec{
			Type:         corev1.ServiceTypeExternalName,
			ExternalName: qualificationKeycloakService + "." + qualificationKeycloakNamespace + ".svc.cluster.local",
		},
	}
}

// qualificationConsoleOIDCSecret returns disposable OIDC credentials for the
// operator-managed Console configuration.
func qualificationConsoleOIDCSecret() *corev1.Secret {
	return &corev1.Secret{
		TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "Secret"},
		ObjectMeta: metav1.ObjectMeta{
			Name:      "console-oidc-creds",
			Namespace: kubernautNamespace,
			Labels: map[string]string{
				"app.kubernetes.io/managed-by": "issue-609-qualification",
				"kubernaut.ai/qualification":   "issue-609",
			},
		},
		Type: corev1.SecretTypeOpaque,
		StringData: map[string]string{
			"client-id":     qualificationConsoleClient,
			"client-secret": qualificationConsoleSecret,
			"cookie-secret": qualificationConsoleCookie,
		},
	}
}

// resourceMustParse keeps this fixture's resource literals local and avoids
// silently accepting invalid values in a manifest builder.
func resourceMustParse(value string) resource.Quantity {
	return resource.MustParse(value)
}
