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

package controller

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"fmt"
	"math/big"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	admissionv1 "k8s.io/api/admissionregistration/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/client-go/tools/events"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	kubernautv1alpha2 "github.com/jordigilh/kubernaut-operator/api/v1alpha2"
	"github.com/jordigilh/kubernaut-operator/internal/resources"
)

const authWebhookTLSSecretName = "authwebhook-tls"

func authWebhookBootstrapSecrets(kn *kubernautv1alpha2.Kubernaut) []*corev1.Secret {
	secrets, err := testRuntimeTLSSecrets(kn, nil, time.Now().Add(-time.Hour))
	ExpectWithOffset(1, err).NotTo(HaveOccurred())
	return secrets
}

func authWebhookBootstrapSecret(secrets []*corev1.Secret) *corev1.Secret {
	for _, secret := range secrets {
		if secret.Name == authWebhookTLSSecretName {
			return secret
		}
	}
	Fail("authwebhook-tls fixture secret not found")
	return nil
}

// unrelatedAuthWebhookCAPEM generates a valid self-signed CA that did not sign
// the fixture serving certificate, for the trust-verification failure path.
func unrelatedAuthWebhookCAPEM() []byte {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	ExpectWithOffset(1, err).NotTo(HaveOccurred())
	now := time.Now().Add(-time.Minute)
	template := &x509.Certificate{
		SerialNumber:          big.NewInt(4242),
		Subject:               pkix.Name{CommonName: "unrelated-bootstrap-ca"},
		NotBefore:             now,
		NotAfter:              now.Add(24 * time.Hour),
		BasicConstraintsValid: true,
		IsCA:                  true,
		KeyUsage:              x509.KeyUsageCertSign,
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	ExpectWithOffset(1, err).NotTo(HaveOccurred())
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
}

var _ = Describe("AuthWebhook webhook caBundle bootstrap convergence", Label("unit"), func() {
	It("UT-TLS-2759-001 BR-TLS-2759: converges empty caBundles from the AuthWebhook secret ca.crt in cert-manager provisioning mode", func() {
		kn := certManagerLifecycleCR("Issuer")
		r := businessUnitReconciler(kn, interceptor.Funcs{})
		material, err := resources.ResolveTLSMaterial(kn)
		Expect(err).NotTo(HaveOccurred())
		secrets := authWebhookBootstrapSecrets(kn)
		for _, secret := range secrets {
			Expect(r.Create(ctx, secret)).To(Succeed())
		}
		// The kubernaut#2759 stuck state: both webhook configurations exist
		// with empty clientConfig.caBundle and no external writer (cert-manager
		// cainjector or an administrator) ever populates them.
		Expect(r.Create(ctx, resources.MutatingWebhookConfigurationWithCertManagerInjection(kn))).To(Succeed())
		Expect(r.Create(ctx, resources.ValidatingWebhookConfigurationWithCertManagerInjection(kn))).To(Succeed())

		Expect(r.validateTLSWebhookReadiness(ctx, kn, material)).To(Succeed())

		expected := authWebhookBootstrapSecret(secrets).Data["ca.crt"]
		mutating := &admissionv1.MutatingWebhookConfiguration{}
		Expect(r.Get(ctx, client.ObjectKey{Name: kn.Namespace + "-authwebhook-mutating"}, mutating)).To(Succeed())
		for index := range mutating.Webhooks {
			Expect(mutating.Webhooks[index].ClientConfig.CABundle).To(Equal(expected))
		}
		Expect(mutating.Annotations).To(HaveKeyWithValue(resources.AnnotationAuthWebhookCABundleRevision,
			resources.CABundleRevision(expected)))
		validating := &admissionv1.ValidatingWebhookConfiguration{}
		Expect(r.Get(ctx, client.ObjectKey{Name: kn.Namespace + "-authwebhook-validating"}, validating)).To(Succeed())
		for index := range validating.Webhooks {
			Expect(validating.Webhooks[index].ClientConfig.CABundle).To(Equal(expected))
		}
		// The convergence must be observable for support and forensics in the
		// mode the original kubernaut#2759 deadlock targeted.
		Eventually(r.Recorder.(*events.FakeRecorder).Events).Should(Receive(ContainSubstring(ReasonTLSWebhookCABundleBootstrapped)))
	})

	It("UT-TLS-2759-002 BR-TLS-2759: never overwrites non-empty caBundles owned by cainjector or an administrator", func() {
		kn := certManagerLifecycleCR("Issuer")
		r := businessUnitReconciler(kn, interceptor.Funcs{})
		material, err := resources.ResolveTLSMaterial(kn)
		Expect(err).NotTo(HaveOccurred())
		secrets := authWebhookBootstrapSecrets(kn)
		for _, secret := range secrets {
			Expect(r.Create(ctx, secret)).To(Succeed())
		}
		mutating := resources.MutatingWebhookConfigurationWithCertManagerInjection(kn)
		Expect(r.Create(ctx, mutating)).To(Succeed())
		// cainjector wrote the first webhook's bundle; the operator must keep it.
		foreignBundle := []byte("cainjector-owned-bundle")
		mutating.Webhooks[0].ClientConfig.CABundle = foreignBundle
		Expect(r.Update(ctx, mutating)).To(Succeed())
		validating := resources.ValidatingWebhookConfigurationWithCertManagerInjection(kn)
		Expect(r.Create(ctx, validating)).To(Succeed())
		// The same foreign ownership applies to the validating configuration.
		validating.Webhooks[0].ClientConfig.CABundle = foreignBundle
		Expect(r.Update(ctx, validating)).To(Succeed())

		Expect(r.validateTLSWebhookReadiness(ctx, kn, material)).To(Succeed())

		expected := authWebhookBootstrapSecret(secrets).Data["ca.crt"]
		live := &admissionv1.MutatingWebhookConfiguration{}
		Expect(r.Get(ctx, client.ObjectKey{Name: kn.Namespace + "-authwebhook-mutating"}, live)).To(Succeed())
		Expect(live.Webhooks[0].ClientConfig.CABundle).To(Equal(foreignBundle))
		for index := 1; index < len(live.Webhooks); index++ {
			Expect(live.Webhooks[index].ClientConfig.CABundle).To(Equal(expected))
		}
		liveValidating := &admissionv1.ValidatingWebhookConfiguration{}
		Expect(r.Get(ctx, client.ObjectKey{Name: kn.Namespace + "-authwebhook-validating"}, liveValidating)).To(Succeed())
		Expect(liveValidating.Webhooks[0].ClientConfig.CABundle).To(Equal(foreignBundle))
		for index := 1; index < len(liveValidating.Webhooks); index++ {
			Expect(liveValidating.Webhooks[index].ClientConfig.CABundle).To(Equal(expected))
		}
	})

	It("UT-TLS-2759-003 BR-TLS-2759: converges empty caBundles in manual TLS mode", func() {
		kn := newMinimalCR()
		kn.Spec.TLS = kubernautv1alpha2.TLSConfigSpec{Mode: kubernautv1alpha2.TLSModeManual,
			Manual: &kubernautv1alpha2.ManualTLSConfig{
				InternalCASecretName:  "kubernaut-internal-ca",
				ServiceTLSSecretNames: testServiceTLSSecretNames(),
			}}
		r := businessUnitReconciler(kn, interceptor.Funcs{})
		material, err := resources.ResolveTLSMaterial(kn)
		Expect(err).NotTo(HaveOccurred())
		secrets := authWebhookBootstrapSecrets(kn)
		for _, secret := range secrets {
			Expect(r.Create(ctx, secret)).To(Succeed())
		}
		Expect(r.Create(ctx, resources.MutatingWebhookConfiguration(kn))).To(Succeed())
		Expect(r.Create(ctx, resources.ValidatingWebhookConfiguration(kn))).To(Succeed())

		Expect(r.validateTLSWebhookReadiness(ctx, kn, material)).To(Succeed())

		expected := authWebhookBootstrapSecret(secrets).Data["ca.crt"]
		mutating := &admissionv1.MutatingWebhookConfiguration{}
		Expect(r.Get(ctx, client.ObjectKey{Name: kn.Namespace + "-authwebhook-mutating"}, mutating)).To(Succeed())
		Expect(mutating.Webhooks).To(HaveLen(3))
		for index := range mutating.Webhooks {
			Expect(mutating.Webhooks[index].ClientConfig.CABundle).To(Equal(expected))
		}
		Expect(mutating.Annotations).To(HaveKeyWithValue(resources.AnnotationAuthWebhookCABundleRevision,
			resources.CABundleRevision(expected)))
		Expect(mutating.Annotations).To(HaveKey(resources.AnnotationAuthWebhookCABundleEntries))
		validating := &admissionv1.ValidatingWebhookConfiguration{}
		Expect(r.Get(ctx, client.ObjectKey{Name: kn.Namespace + "-authwebhook-validating"}, validating)).To(Succeed())
		Expect(validating.Webhooks).To(HaveLen(4))
		for index := range validating.Webhooks {
			Expect(validating.Webhooks[index].ClientConfig.CABundle).To(Equal(expected))
		}
		// The convergence must be observable for support and forensics.
		Eventually(r.Recorder.(*events.FakeRecorder).Events).Should(Receive(ContainSubstring(ReasonTLSWebhookCABundleBootstrapped)))
	})

	It("UT-TLS-2759-004 BR-TLS-2759: refuses to bootstrap webhook configurations outside the ownership contract", func() {
		kn := certManagerLifecycleCR("Issuer")
		r := businessUnitReconciler(kn, interceptor.Funcs{})
		material, err := resources.ResolveTLSMaterial(kn)
		Expect(err).NotTo(HaveOccurred())
		secrets := authWebhookBootstrapSecrets(kn)
		for _, secret := range secrets {
			Expect(r.Create(ctx, secret)).To(Succeed())
		}
		foreign := resources.MutatingWebhookConfigurationWithCertManagerInjection(kn)
		foreign.Labels = map[string]string{"foreign-owner": "true"}
		Expect(r.Create(ctx, foreign)).To(Succeed())
		Expect(r.Create(ctx, resources.ValidatingWebhookConfigurationWithCertManagerInjection(kn))).To(Succeed())

		// The bootstrap's own gate (defense in depth beyond the ensure path):
		// an unauthorized object must not be patched with trust material.
		err = r.bootstrapWebhookCABundles(ctx, kn, material)
		Expect(err).To(MatchError(ContainSubstring("ownership check")))

		live := &admissionv1.MutatingWebhookConfiguration{}
		Expect(r.Get(ctx, client.ObjectKey{Name: kn.Namespace + "-authwebhook-mutating"}, live)).To(Succeed())
		for index := range live.Webhooks {
			Expect(live.Webhooks[index].ClientConfig.CABundle).To(BeEmpty(), "an unauthorized object must not be patched")
		}
	})

	It("UT-TLS-2759-005 BR-TLS-2759: fails closed when the AuthWebhook secret has no ca.crt to bootstrap from", func() {
		kn := certManagerLifecycleCR("Issuer")
		r := businessUnitReconciler(kn, interceptor.Funcs{})
		material, err := resources.ResolveTLSMaterial(kn)
		Expect(err).NotTo(HaveOccurred())
		secrets := authWebhookBootstrapSecrets(kn)
		delete(authWebhookBootstrapSecret(secrets).Data, "ca.crt")
		for _, secret := range secrets {
			Expect(r.Create(ctx, secret)).To(Succeed())
		}
		Expect(r.Create(ctx, resources.MutatingWebhookConfigurationWithCertManagerInjection(kn))).To(Succeed())
		Expect(r.Create(ctx, resources.ValidatingWebhookConfigurationWithCertManagerInjection(kn))).To(Succeed())

		err = r.validateTLSWebhookReadiness(ctx, kn, material)
		Expect(err).To(MatchError(ContainSubstring("ca.crt")))
		Expect(err).To(MatchError(ContainSubstring("authwebhook-tls")))
	})

	It("UT-TLS-2759-006 BR-TLS-2759: fails closed when the AuthWebhook ca.crt does not sign the serving certificate", func() {
		kn := certManagerLifecycleCR("Issuer")
		r := businessUnitReconciler(kn, interceptor.Funcs{})
		material, err := resources.ResolveTLSMaterial(kn)
		Expect(err).NotTo(HaveOccurred())
		secrets := authWebhookBootstrapSecrets(kn)
		authWebhookBootstrapSecret(secrets).Data["ca.crt"] = unrelatedAuthWebhookCAPEM()
		for _, secret := range secrets {
			Expect(r.Create(ctx, secret)).To(Succeed())
		}
		Expect(r.Create(ctx, resources.MutatingWebhookConfigurationWithCertManagerInjection(kn))).To(Succeed())
		Expect(r.Create(ctx, resources.ValidatingWebhookConfigurationWithCertManagerInjection(kn))).To(Succeed())

		err = r.validateTLSWebhookReadiness(ctx, kn, material)
		Expect(err).To(MatchError(ContainSubstring("not signed by")))

		mutating := &admissionv1.MutatingWebhookConfiguration{}
		Expect(r.Get(ctx, client.ObjectKey{Name: kn.Namespace + "-authwebhook-mutating"}, mutating)).To(Succeed())
		for index := range mutating.Webhooks {
			Expect(mutating.Webhooks[index].ClientConfig.CABundle).To(BeEmpty(), "untrusted CA material must not be published")
		}
	})

	It("UT-TLS-2759-007 BR-TLS-2759: surfaces webhook configuration update failures instead of claiming readiness", func() {
		kn := certManagerLifecycleCR("Issuer")
		r := businessUnitReconciler(kn, interceptor.Funcs{Update: func(ctx context.Context, api client.WithWatch,
			object client.Object, options ...client.UpdateOption) error {
			if _, ok := object.(*admissionv1.MutatingWebhookConfiguration); ok {
				return fmt.Errorf("update API denied")
			}
			return api.Update(ctx, object, options...)
		}})
		material, err := resources.ResolveTLSMaterial(kn)
		Expect(err).NotTo(HaveOccurred())
		secrets := authWebhookBootstrapSecrets(kn)
		for _, secret := range secrets {
			Expect(r.Create(ctx, secret)).To(Succeed())
		}
		Expect(r.Create(ctx, resources.MutatingWebhookConfigurationWithCertManagerInjection(kn))).To(Succeed())
		Expect(r.Create(ctx, resources.ValidatingWebhookConfigurationWithCertManagerInjection(kn))).To(Succeed())

		err = r.validateTLSWebhookReadiness(ctx, kn, material)
		Expect(err).To(MatchError(ContainSubstring("update API denied")))
	})

	It("UT-TLS-2759-008 BR-TLS-2759: rotates operator-written bundles when the AuthWebhook secret ca.crt changes", func() {
		kn := certManagerLifecycleCR("Issuer")
		r := businessUnitReconciler(kn, interceptor.Funcs{})
		material, err := resources.ResolveTLSMaterial(kn)
		Expect(err).NotTo(HaveOccurred())
		secrets := authWebhookBootstrapSecrets(kn)
		for _, secret := range secrets {
			Expect(r.Create(ctx, secret)).To(Succeed())
		}
		Expect(r.Create(ctx, resources.MutatingWebhookConfigurationWithCertManagerInjection(kn))).To(Succeed())
		Expect(r.Create(ctx, resources.ValidatingWebhookConfigurationWithCertManagerInjection(kn))).To(Succeed())
		Expect(r.validateTLSWebhookReadiness(ctx, kn, material)).To(Succeed())
		previous := authWebhookBootstrapSecret(secrets).Data["ca.crt"]

		// The converged state has no external writer, so the operator is the
		// rotation owner: a rotated authwebhook-tls must be followed.
		rotated := authWebhookBootstrapSecrets(kn)
		rotatedSecret := authWebhookBootstrapSecret(rotated)
		live := &corev1.Secret{}
		Expect(r.Get(ctx, client.ObjectKeyFromObject(rotatedSecret), live)).To(Succeed())
		live.Data = rotatedSecret.Data
		Expect(r.Update(ctx, live)).To(Succeed())

		Expect(r.validateTLSWebhookReadiness(ctx, kn, material)).To(Succeed())

		expected := rotatedSecret.Data["ca.crt"]
		mutating := &admissionv1.MutatingWebhookConfiguration{}
		Expect(r.Get(ctx, client.ObjectKey{Name: kn.Namespace + "-authwebhook-mutating"}, mutating)).To(Succeed())
		for index := range mutating.Webhooks {
			// Dual-CA overlap: the new generation leads and the previous one
			// stays trusted while pods restart onto the new certificate.
			Expect(mutating.Webhooks[index].ClientConfig.CABundle).To(HavePrefix(string(expected)))
			Expect(mutating.Webhooks[index].ClientConfig.CABundle).To(ContainSubstring(string(previous)))
		}
		Expect(mutating.Annotations).To(HaveKeyWithValue(resources.AnnotationAuthWebhookCABundleRevision,
			resources.CABundleRevision(expected)))
		validating := &admissionv1.ValidatingWebhookConfiguration{}
		Expect(r.Get(ctx, client.ObjectKey{Name: kn.Namespace + "-authwebhook-validating"}, validating)).To(Succeed())
		for index := range validating.Webhooks {
			Expect(validating.Webhooks[index].ClientConfig.CABundle).To(HavePrefix(string(expected)))
			Expect(validating.Webhooks[index].ClientConfig.CABundle).To(ContainSubstring(string(previous)))
		}
	})

	It("UT-TLS-2759-010 BR-TLS-2759: keeps the mutating convergence observable when the validating update fails, and converges on retry", func() {
		kn := certManagerLifecycleCR("Issuer")
		denied := false
		r := businessUnitReconciler(kn, interceptor.Funcs{Update: func(ctx context.Context, api client.WithWatch,
			object client.Object, options ...client.UpdateOption) error {
			// Deny only the bootstrap's own validating write (entries already
			// filled in-memory), not the ensure path's empty-bundle update,
			// and only once: the retry reconcile must converge.
			config, ok := object.(*admissionv1.ValidatingWebhookConfiguration)
			if ok && !denied && len(config.Webhooks) > 0 && len(config.Webhooks[0].ClientConfig.CABundle) > 0 {
				denied = true
				return fmt.Errorf("validating update denied")
			}
			return api.Update(ctx, object, options...)
		}})
		material, err := resources.ResolveTLSMaterial(kn)
		Expect(err).NotTo(HaveOccurred())
		secrets := authWebhookBootstrapSecrets(kn)
		for _, secret := range secrets {
			Expect(r.Create(ctx, secret)).To(Succeed())
		}
		Expect(r.Create(ctx, resources.MutatingWebhookConfigurationWithCertManagerInjection(kn))).To(Succeed())
		Expect(r.Create(ctx, resources.ValidatingWebhookConfigurationWithCertManagerInjection(kn))).To(Succeed())

		// The mutating half converged even though the reconcile errored.
		err = r.validateTLSWebhookReadiness(ctx, kn, material)
		Expect(err).To(MatchError(ContainSubstring("validating update denied")))
		expected := authWebhookBootstrapSecret(secrets).Data["ca.crt"]
		mutating := &admissionv1.MutatingWebhookConfiguration{}
		Expect(r.Get(ctx, client.ObjectKey{Name: kn.Namespace + "-authwebhook-mutating"}, mutating)).To(Succeed())
		for index := range mutating.Webhooks {
			Expect(mutating.Webhooks[index].ClientConfig.CABundle).To(Equal(expected))
		}
		Eventually(r.Recorder.(*events.FakeRecorder).Events).Should(Receive(ContainSubstring(ReasonTLSWebhookCABundleBootstrapped)))

		// A later reconcile without the fault converges the validating half.
		Expect(r.validateTLSWebhookReadiness(ctx, kn, material)).To(Succeed())
		validating := &admissionv1.ValidatingWebhookConfiguration{}
		Expect(r.Get(ctx, client.ObjectKey{Name: kn.Namespace + "-authwebhook-validating"}, validating)).To(Succeed())
		for index := range validating.Webhooks {
			Expect(validating.Webhooks[index].ClientConfig.CABundle).To(Equal(expected))
		}
	})

	It("UT-TLS-2759-011 BR-TLS-2759: fails closed in manual TLS mode when the AuthWebhook secret has no ca.crt", func() {
		kn := newMinimalCR()
		kn.Spec.TLS = kubernautv1alpha2.TLSConfigSpec{Mode: kubernautv1alpha2.TLSModeManual,
			Manual: &kubernautv1alpha2.ManualTLSConfig{
				InternalCASecretName:  "kubernaut-internal-ca",
				ServiceTLSSecretNames: testServiceTLSSecretNames(),
			}}
		r := businessUnitReconciler(kn, interceptor.Funcs{})
		material, err := resources.ResolveTLSMaterial(kn)
		Expect(err).NotTo(HaveOccurred())
		secrets := authWebhookBootstrapSecrets(kn)
		delete(authWebhookBootstrapSecret(secrets).Data, "ca.crt")
		for _, secret := range secrets {
			Expect(r.Create(ctx, secret)).To(Succeed())
		}
		Expect(r.Create(ctx, resources.MutatingWebhookConfiguration(kn))).To(Succeed())
		Expect(r.Create(ctx, resources.ValidatingWebhookConfiguration(kn))).To(Succeed())

		err = r.validateTLSWebhookReadiness(ctx, kn, material)
		Expect(err).To(MatchError(ContainSubstring("ca.crt")))
	})

	It("UT-TLS-2759-012 BR-TLS-2759: tolerates absent configurations and surfaces bootstrap read and input faults", func() {
		kn := certManagerLifecycleCR("Issuer")
		material, err := resources.ResolveTLSMaterial(kn)
		Expect(err).NotTo(HaveOccurred())
		// Neither configuration exists: nothing to bootstrap, not an error.
		r := businessUnitReconciler(kn, interceptor.Funcs{})
		Expect(r.bootstrapWebhookCABundles(ctx, kn, material)).To(Succeed())
		// Only the mutating configuration exists: still nothing to converge.
		Expect(r.Create(ctx, resources.MutatingWebhookConfigurationWithCertManagerInjection(kn))).To(Succeed())
		Expect(r.bootstrapWebhookCABundles(ctx, kn, material)).To(Succeed())
		Expect(r.Create(ctx, resources.ValidatingWebhookConfigurationWithCertManagerInjection(kn))).To(Succeed())

		// API read faults on either configuration surface with bootstrap context.
		for _, kind := range []string{"*v1.MutatingWebhookConfiguration", "*v1.ValidatingWebhookConfiguration"} {
			faulted := businessUnitReconciler(kn, interceptor.Funcs{Get: func(_ context.Context, api client.WithWatch,
				key client.ObjectKey, object client.Object, options ...client.GetOption) error {
				if fmt.Sprintf("%T", object) == kind {
					return fmt.Errorf("read API denied")
				}
				return api.Get(ctx, key, object, options...)
			}})
			Expect(faulted.Create(ctx, resources.MutatingWebhookConfigurationWithCertManagerInjection(kn))).To(Succeed())
			Expect(faulted.Create(ctx, resources.ValidatingWebhookConfigurationWithCertManagerInjection(kn))).To(Succeed())
			Expect(faulted.bootstrapWebhookCABundles(ctx, kn, material)).To(MatchError(ContainSubstring("read API denied")))
		}

		// A material without an authwebhook secret mapping cannot bootstrap.
		missingMapping := material
		missingMapping.ServiceTLSSecretNames = map[string]string{}
		for serviceKey, secretName := range material.ServiceTLSSecretNames {
			if serviceKey != resources.TLSServiceAuthWebhook {
				missingMapping.ServiceTLSSecretNames[serviceKey] = secretName
			}
		}
		err = r.bootstrapWebhookCABundles(ctx, kn, missingMapping)
		Expect(err).To(MatchError(ContainSubstring("authwebhook TLS secret name is not configured")))

		// Secret read faults surface with bootstrap context.
		secretFaulted := businessUnitReconciler(kn, interceptor.Funcs{Get: func(_ context.Context, api client.WithWatch,
			key client.ObjectKey, object client.Object, options ...client.GetOption) error {
			if _, ok := object.(*corev1.Secret); ok && key.Name == authWebhookTLSSecretName {
				return fmt.Errorf("secret read denied")
			}
			return api.Get(ctx, key, object, options...)
		}})
		Expect(secretFaulted.Create(ctx, resources.MutatingWebhookConfigurationWithCertManagerInjection(kn))).To(Succeed())
		Expect(secretFaulted.Create(ctx, resources.ValidatingWebhookConfigurationWithCertManagerInjection(kn))).To(Succeed())
		Expect(secretFaulted.bootstrapWebhookCABundles(ctx, kn, material)).To(MatchError(ContainSubstring("secret read denied")))
	})

	It("UT-TLS-2759-013 BR-TLS-2759: stamps the revision on configurations without annotations and surfaces the mutating update fault", func() {
		kn := certManagerLifecycleCR("Issuer")
		material, err := resources.ResolveTLSMaterial(kn)
		Expect(err).NotTo(HaveOccurred())
		secrets := authWebhookBootstrapSecrets(kn)
		denied := false
		r := businessUnitReconciler(kn, interceptor.Funcs{Update: func(ctx context.Context, api client.WithWatch,
			object client.Object, options ...client.UpdateOption) error {
			// Deny only the bootstrap's own mutating write (entries already
			// filled in-memory), not the ensure path's empty-bundle update,
			// and only once: the retry must converge.
			config, ok := object.(*admissionv1.MutatingWebhookConfiguration)
			if ok && !denied && len(config.Webhooks) > 0 && len(config.Webhooks[0].ClientConfig.CABundle) > 0 {
				denied = true
				return fmt.Errorf("mutating update denied")
			}
			return api.Update(ctx, object, options...)
		}})
		for _, secret := range secrets {
			Expect(r.Create(ctx, secret)).To(Succeed())
		}
		// Configurations without any annotation map still receive the stamp.
		mutating := resources.MutatingWebhookConfigurationWithCertManagerInjection(kn)
		mutating.Annotations = nil
		Expect(r.Create(ctx, mutating)).To(Succeed())
		Expect(r.Create(ctx, resources.ValidatingWebhookConfigurationWithCertManagerInjection(kn))).To(Succeed())

		err = r.bootstrapWebhookCABundles(ctx, kn, material)
		Expect(err).To(MatchError(ContainSubstring("mutating update denied")))
		Expect(err).To(MatchError(ContainSubstring("bootstrapping AuthWebhook MutatingWebhookConfiguration CA bundle")))

		Expect(r.bootstrapWebhookCABundles(ctx, kn, material)).To(Succeed())
		live := &admissionv1.MutatingWebhookConfiguration{}
		Expect(r.Get(ctx, client.ObjectKey{Name: kn.Namespace + "-authwebhook-mutating"}, live)).To(Succeed())
		expected := authWebhookBootstrapSecret(secrets).Data["ca.crt"]
		for index := range live.Webhooks {
			Expect(live.Webhooks[index].ClientConfig.CABundle).To(Equal(expected))
		}
		Expect(live.Annotations).To(HaveKey(resources.AnnotationAuthWebhookCABundleRevision))
	})

	It("UT-TLS-2759-014 BR-TLS-2759: reports the mutating configuration as not ready before the validating one", func() {
		kn := certManagerLifecycleCR("Issuer")
		r := businessUnitReconciler(kn, interceptor.Funcs{})
		Expect(r.Create(ctx, resources.MutatingWebhookConfigurationWithCertManagerInjection(kn))).To(Succeed())
		Expect(r.validateWebhookCABundles(ctx, kn)).To(MatchError(ContainSubstring(
			"AuthWebhook MutatingWebhookConfiguration CA bundle is not ready")))
	})

	It("UT-TLS-2759-015 BR-TLS-2759: retains already-current managed entries in the ownership set across converging passes", func() {
		kn := certManagerLifecycleCR("Issuer")
		r := businessUnitReconciler(kn, interceptor.Funcs{})
		material, err := resources.ResolveTLSMaterial(kn)
		Expect(err).NotTo(HaveOccurred())
		secrets := authWebhookBootstrapSecrets(kn)
		for _, secret := range secrets {
			Expect(r.Create(ctx, secret)).To(Succeed())
		}
		Expect(r.Create(ctx, resources.MutatingWebhookConfigurationWithCertManagerInjection(kn))).To(Succeed())
		Expect(r.Create(ctx, resources.ValidatingWebhookConfigurationWithCertManagerInjection(kn))).To(Succeed())
		Expect(r.validateTLSWebhookReadiness(ctx, kn, material)).To(Succeed())

		// A pass that converges only one managed entry (the others are
		// already current) must not drop those others from the ownership set.
		mutating := &admissionv1.MutatingWebhookConfiguration{}
		Expect(r.Get(ctx, client.ObjectKey{Name: kn.Namespace + "-authwebhook-mutating"}, mutating)).To(Succeed())
		mutating.Webhooks[1].ClientConfig.CABundle = []byte("stale-garbage")
		Expect(r.Update(ctx, mutating)).To(Succeed())
		Expect(r.validateTLSWebhookReadiness(ctx, kn, material)).To(Succeed())

		// The next rotation must still update every managed entry.
		rotated := authWebhookBootstrapSecrets(kn)
		rotatedSecret := authWebhookBootstrapSecret(rotated)
		live := &corev1.Secret{}
		Expect(r.Get(ctx, client.ObjectKeyFromObject(rotatedSecret), live)).To(Succeed())
		live.Data = rotatedSecret.Data
		Expect(r.Update(ctx, live)).To(Succeed())

		Expect(r.validateTLSWebhookReadiness(ctx, kn, material)).To(Succeed())

		expected := rotatedSecret.Data["ca.crt"]
		converged := &admissionv1.MutatingWebhookConfiguration{}
		Expect(r.Get(ctx, client.ObjectKey{Name: kn.Namespace + "-authwebhook-mutating"}, converged)).To(Succeed())
		for index := range converged.Webhooks {
			Expect(converged.Webhooks[index].ClientConfig.CABundle).To(HavePrefix(string(expected)),
				"already-current managed entries must stay in the ownership set")
		}
	})

	It("UT-TLS-2759-009 BR-TLS-2759: never claims entries a foreign writer owned, and converges its own managed entries whose material was replaced", func() {
		kn := certManagerLifecycleCR("Issuer")
		r := businessUnitReconciler(kn, interceptor.Funcs{})
		material, err := resources.ResolveTLSMaterial(kn)
		Expect(err).NotTo(HaveOccurred())
		secrets := authWebhookBootstrapSecrets(kn)
		for _, secret := range secrets {
			Expect(r.Create(ctx, secret)).To(Succeed())
		}
		// An entry a foreign writer populated before the operator ever filled
		// it: it never enters the managed set and is never claimed.
		foreignBundle := []byte("cainjector-owned-bundle")
		mutating := resources.MutatingWebhookConfigurationWithCertManagerInjection(kn)
		mutating.Webhooks[0].ClientConfig.CABundle = foreignBundle
		Expect(r.Create(ctx, mutating)).To(Succeed())
		Expect(r.Create(ctx, resources.ValidatingWebhookConfigurationWithCertManagerInjection(kn))).To(Succeed())
		Expect(r.validateTLSWebhookReadiness(ctx, kn, material)).To(Succeed())

		rotated := authWebhookBootstrapSecrets(kn)
		rotatedSecret := authWebhookBootstrapSecret(rotated)
		liveSecret := &corev1.Secret{}
		Expect(r.Get(ctx, client.ObjectKeyFromObject(rotatedSecret), liveSecret)).To(Succeed())
		liveSecret.Data = rotatedSecret.Data
		Expect(r.Update(ctx, liveSecret)).To(Succeed())
		// A managed entry whose bytes were replaced with unparseable material:
		// the operator converges it back to the verified bundle instead of
		// concatenating invalid PEM into the caBundle.
		live := &admissionv1.MutatingWebhookConfiguration{}
		Expect(r.Get(ctx, client.ObjectKey{Name: kn.Namespace + "-authwebhook-mutating"}, live)).To(Succeed())
		live.Webhooks[1].ClientConfig.CABundle = []byte("stale-garbage")
		Expect(r.Update(ctx, live)).To(Succeed())

		Expect(r.validateTLSWebhookReadiness(ctx, kn, material)).To(Succeed())

		expected := rotatedSecret.Data["ca.crt"]
		converged := &admissionv1.MutatingWebhookConfiguration{}
		Expect(r.Get(ctx, client.ObjectKey{Name: kn.Namespace + "-authwebhook-mutating"}, converged)).To(Succeed())
		Expect(converged.Webhooks[0].ClientConfig.CABundle).To(Equal(foreignBundle), "foreign entries are never claimed")
		Expect(converged.Webhooks[1].ClientConfig.CABundle).To(Equal(expected), "unparseable managed material is replaced, not concatenated")
		for index := 2; index < len(converged.Webhooks); index++ {
			Expect(converged.Webhooks[index].ClientConfig.CABundle).To(HavePrefix(string(expected)))
		}
	})

	It("UT-TLS-2759-016 BR-TLS-2759: stamps ownership on unstamped configurations whose entries already equal the verified ca.crt", func() {
		kn := certManagerLifecycleCR("Issuer")
		secrets := authWebhookBootstrapSecrets(kn)
		expected := authWebhookBootstrapSecret(secrets).Data["ca.crt"]
		updates := 0
		r := businessUnitReconciler(kn, interceptor.Funcs{Update: func(ctx context.Context, api client.WithWatch,
			object client.Object, options ...client.UpdateOption) error {
			switch object.(type) {
			case *admissionv1.MutatingWebhookConfiguration, *admissionv1.ValidatingWebhookConfiguration:
				updates++
			}
			return api.Update(ctx, object, options...)
		}})
		for _, secret := range secrets {
			Expect(r.Create(ctx, secret)).To(Succeed())
		}
		// kubernaut#722: a foreign writer (administrator, cainjector, or the
		// pre-#2764 kubernaut E2E harness) filled every entry with bytes that
		// already equal the verified Secret ca.crt. The bootstrap must stamp
		// the ownership annotations without rewriting the bundle bytes.
		for _, object := range []client.Object{
			resources.MutatingWebhookConfigurationWithCertManagerInjection(kn),
			resources.ValidatingWebhookConfigurationWithCertManagerInjection(kn),
		} {
			Expect(r.Create(ctx, object)).To(Succeed())
			Expect(r.Get(ctx, client.ObjectKeyFromObject(object), object)).To(Succeed())
			object.SetAnnotations(nil)
			switch config := object.(type) {
			case *admissionv1.MutatingWebhookConfiguration:
				for index := range config.Webhooks {
					config.Webhooks[index].ClientConfig.CABundle = append([]byte(nil), expected...)
				}
			case *admissionv1.ValidatingWebhookConfiguration:
				for index := range config.Webhooks {
					config.Webhooks[index].ClientConfig.CABundle = append([]byte(nil), expected...)
				}
			}
			Expect(r.Update(ctx, object)).To(Succeed())
		}

		material, err := resources.ResolveTLSMaterial(kn)
		Expect(err).NotTo(HaveOccurred())
		updates = 0 // exclude the fixture's own writes from the count
		Expect(r.bootstrapWebhookCABundles(ctx, kn, material)).To(Succeed())

		mutating := &admissionv1.MutatingWebhookConfiguration{}
		Expect(r.Get(ctx, client.ObjectKey{Name: kn.Namespace + "-authwebhook-mutating"}, mutating)).To(Succeed())
		Expect(mutating.Annotations).To(SatisfyAll(
			HaveKeyWithValue(resources.AnnotationAuthWebhookCABundleRevision, resources.CABundleRevision(expected)),
			HaveKeyWithValue(resources.AnnotationAuthWebhookCABundleEntries, authWebhookEntryNames(mutating.Webhooks)),
		))
		for index := range mutating.Webhooks {
			Expect(mutating.Webhooks[index].ClientConfig.CABundle).To(Equal(expected), "the stamp must not rewrite bundle bytes")
		}
		validating := &admissionv1.ValidatingWebhookConfiguration{}
		Expect(r.Get(ctx, client.ObjectKey{Name: kn.Namespace + "-authwebhook-validating"}, validating)).To(Succeed())
		Expect(validating.Annotations).To(SatisfyAll(
			HaveKeyWithValue(resources.AnnotationAuthWebhookCABundleRevision, resources.CABundleRevision(expected)),
			HaveKeyWithValue(resources.AnnotationAuthWebhookCABundleEntries, authWebhookValidatingEntryNames(validating.Webhooks)),
		))
		Expect(updates).To(Equal(2), "each configuration is stamped exactly once")

		// Idempotence: a second pass over already-attributed state writes nothing.
		Expect(r.bootstrapWebhookCABundles(ctx, kn, material)).To(Succeed())
		Expect(updates).To(Equal(2))
	})

	It("UT-TLS-2759-017 BR-TLS-2759: never stamps ownership on foreign-written entries that differ from the verified ca.crt", func() {
		kn := certManagerLifecycleCR("Issuer")
		secrets := authWebhookBootstrapSecrets(kn)
		expected := authWebhookBootstrapSecret(secrets).Data["ca.crt"]
		foreign := unrelatedAuthWebhookCAPEM()
		updates := 0
		r := businessUnitReconciler(kn, interceptor.Funcs{Update: func(ctx context.Context, api client.WithWatch,
			object client.Object, options ...client.UpdateOption) error {
			switch object.(type) {
			case *admissionv1.MutatingWebhookConfiguration, *admissionv1.ValidatingWebhookConfiguration:
				updates++
			}
			return api.Update(ctx, object, options...)
		}})
		for _, secret := range secrets {
			Expect(r.Create(ctx, secret)).To(Succeed())
		}
		for _, object := range []client.Object{
			resources.MutatingWebhookConfigurationWithCertManagerInjection(kn),
			resources.ValidatingWebhookConfigurationWithCertManagerInjection(kn),
		} {
			Expect(r.Create(ctx, object)).To(Succeed())
			Expect(r.Get(ctx, client.ObjectKeyFromObject(object), object)).To(Succeed())
			object.SetAnnotations(nil)
			switch config := object.(type) {
			case *admissionv1.MutatingWebhookConfiguration:
				for index := range config.Webhooks {
					config.Webhooks[index].ClientConfig.CABundle = append([]byte(nil), foreign...)
				}
			case *admissionv1.ValidatingWebhookConfiguration:
				for index := range config.Webhooks {
					config.Webhooks[index].ClientConfig.CABundle = append([]byte(nil), foreign...)
				}
			}
			Expect(r.Update(ctx, object)).To(Succeed())
		}

		material, err := resources.ResolveTLSMaterial(kn)
		Expect(err).NotTo(HaveOccurred())
		updates = 0 // exclude the fixture's own writes from the count
		Expect(r.bootstrapWebhookCABundles(ctx, kn, material)).To(Succeed())

		liveMutating := &admissionv1.MutatingWebhookConfiguration{}
		Expect(r.Get(ctx, client.ObjectKey{Name: kn.Namespace + "-authwebhook-mutating"}, liveMutating)).To(Succeed())
		Expect(liveMutating.Annotations).NotTo(HaveKey(resources.AnnotationAuthWebhookCABundleRevision),
			"foreign material must stay unattributed")
		liveValidating := &admissionv1.ValidatingWebhookConfiguration{}
		Expect(r.Get(ctx, client.ObjectKey{Name: kn.Namespace + "-authwebhook-validating"}, liveValidating)).To(Succeed())
		Expect(liveValidating.Annotations).NotTo(HaveKey(resources.AnnotationAuthWebhookCABundleRevision),
			"foreign material must stay unattributed")
		Expect(updates).To(BeZero(), "no configuration may be written")
		Expect(foreign).NotTo(Equal(expected))
	})

	It("UT-TLS-2759-018 BR-TLS-2759: never stamps ownership when only some entries equal the verified ca.crt", func() {
		kn := certManagerLifecycleCR("Issuer")
		secrets := authWebhookBootstrapSecrets(kn)
		expected := authWebhookBootstrapSecret(secrets).Data["ca.crt"]
		foreign := unrelatedAuthWebhookCAPEM()
		updates := 0
		r := businessUnitReconciler(kn, interceptor.Funcs{Update: func(ctx context.Context, api client.WithWatch,
			object client.Object, options ...client.UpdateOption) error {
			switch object.(type) {
			case *admissionv1.MutatingWebhookConfiguration, *admissionv1.ValidatingWebhookConfiguration:
				updates++
			}
			return api.Update(ctx, object, options...)
		}})
		for _, secret := range secrets {
			Expect(r.Create(ctx, secret)).To(Succeed())
		}
		// Mixed state: one harness-written entry matching the Secret ca.crt,
		// every other entry foreign-written. A partial claim is forbidden.
		mutating := resources.MutatingWebhookConfigurationWithCertManagerInjection(kn)
		mutating.Annotations = nil
		for index := range mutating.Webhooks {
			if index == 0 {
				mutating.Webhooks[index].ClientConfig.CABundle = append([]byte(nil), expected...)
				continue
			}
			mutating.Webhooks[index].ClientConfig.CABundle = append([]byte(nil), foreign...)
		}
		Expect(r.Create(ctx, mutating)).To(Succeed())
		validating := resources.ValidatingWebhookConfigurationWithCertManagerInjection(kn)
		validating.Annotations = nil
		for index := range validating.Webhooks {
			validating.Webhooks[index].ClientConfig.CABundle = append([]byte(nil), foreign...)
		}
		Expect(r.Create(ctx, validating)).To(Succeed())

		material, err := resources.ResolveTLSMaterial(kn)
		Expect(err).NotTo(HaveOccurred())
		updates = 0 // exclude the fixture's own writes from the count
		Expect(r.bootstrapWebhookCABundles(ctx, kn, material)).To(Succeed())

		live := &admissionv1.MutatingWebhookConfiguration{}
		Expect(r.Get(ctx, client.ObjectKey{Name: kn.Namespace + "-authwebhook-mutating"}, live)).To(Succeed())
		Expect(live.Annotations).NotTo(HaveKey(resources.AnnotationAuthWebhookCABundleRevision),
			"a configuration with any non-matching entry stays unattributed")
		Expect(updates).To(BeZero())
	})

	It("UT-TLS-2759-019 BR-TLS-2759: keeps the stamp path silent when the verified bundle is unreadable", func() {
		kn := certManagerLifecycleCR("Issuer")
		secrets := authWebhookBootstrapSecrets(kn)
		expected := authWebhookBootstrapSecret(secrets).Data["ca.crt"]
		// The authwebhook-tls secret is absent: the pre-existing behavior for
		// ready-but-unmanaged configurations was a no-op, and attribution is
		// impossible without a verified bundle, so the stamp path must not
		// introduce a new failure mode.
		r := businessUnitReconciler(kn, interceptor.Funcs{})
		for _, object := range []client.Object{
			resources.MutatingWebhookConfigurationWithCertManagerInjection(kn),
			resources.ValidatingWebhookConfigurationWithCertManagerInjection(kn),
		} {
			Expect(r.Create(ctx, object)).To(Succeed())
			Expect(r.Get(ctx, client.ObjectKeyFromObject(object), object)).To(Succeed())
			object.SetAnnotations(nil)
			switch config := object.(type) {
			case *admissionv1.MutatingWebhookConfiguration:
				for index := range config.Webhooks {
					config.Webhooks[index].ClientConfig.CABundle = append([]byte(nil), expected...)
				}
			case *admissionv1.ValidatingWebhookConfiguration:
				for index := range config.Webhooks {
					config.Webhooks[index].ClientConfig.CABundle = append([]byte(nil), expected...)
				}
			}
			Expect(r.Update(ctx, object)).To(Succeed())
		}

		material, err := resources.ResolveTLSMaterial(kn)
		Expect(err).NotTo(HaveOccurred())
		Expect(r.bootstrapWebhookCABundles(ctx, kn, material)).To(Succeed())
		live := &admissionv1.MutatingWebhookConfiguration{}
		Expect(r.Get(ctx, client.ObjectKey{Name: kn.Namespace + "-authwebhook-mutating"}, live)).To(Succeed())
		Expect(live.Annotations).NotTo(HaveKey(resources.AnnotationAuthWebhookCABundleRevision))
	})

	It("UT-TLS-2759-020 BR-TLS-2759: corrects a foreign revision annotation when every entry equals the verified ca.crt", func() {
		kn := certManagerLifecycleCR("Issuer")
		secrets := authWebhookBootstrapSecrets(kn)
		expected := authWebhookBootstrapSecret(secrets).Data["ca.crt"]
		r := businessUnitReconciler(kn, interceptor.Funcs{})
		for _, secret := range secrets {
			Expect(r.Create(ctx, secret)).To(Succeed())
		}
		for _, object := range []client.Object{
			resources.MutatingWebhookConfigurationWithCertManagerInjection(kn),
			resources.ValidatingWebhookConfigurationWithCertManagerInjection(kn),
		} {
			Expect(r.Create(ctx, object)).To(Succeed())
			Expect(r.Get(ctx, client.ObjectKeyFromObject(object), object)).To(Succeed())
			object.SetAnnotations(map[string]string{resources.AnnotationAuthWebhookCABundleRevision: "foreign-writer-revision"})
			switch config := object.(type) {
			case *admissionv1.MutatingWebhookConfiguration:
				for index := range config.Webhooks {
					config.Webhooks[index].ClientConfig.CABundle = append([]byte(nil), expected...)
				}
			case *admissionv1.ValidatingWebhookConfiguration:
				for index := range config.Webhooks {
					config.Webhooks[index].ClientConfig.CABundle = append([]byte(nil), expected...)
				}
			}
			Expect(r.Update(ctx, object)).To(Succeed())
		}

		material, err := resources.ResolveTLSMaterial(kn)
		Expect(err).NotTo(HaveOccurred())
		Expect(r.bootstrapWebhookCABundles(ctx, kn, material)).To(Succeed())

		mutating := &admissionv1.MutatingWebhookConfiguration{}
		Expect(r.Get(ctx, client.ObjectKey{Name: kn.Namespace + "-authwebhook-mutating"}, mutating)).To(Succeed())
		Expect(mutating.Annotations).To(HaveKeyWithValue(resources.AnnotationAuthWebhookCABundleRevision,
			resources.CABundleRevision(expected)))
		Expect(mutating.Annotations).To(HaveKeyWithValue(resources.AnnotationAuthWebhookCABundleEntries,
			authWebhookEntryNames(mutating.Webhooks)))
		validating := &admissionv1.ValidatingWebhookConfiguration{}
		Expect(r.Get(ctx, client.ObjectKey{Name: kn.Namespace + "-authwebhook-validating"}, validating)).To(Succeed())
		Expect(validating.Annotations).To(HaveKeyWithValue(resources.AnnotationAuthWebhookCABundleRevision,
			resources.CABundleRevision(expected)))
		Expect(validating.Annotations).To(HaveKeyWithValue(resources.AnnotationAuthWebhookCABundleEntries,
			authWebhookValidatingEntryNames(validating.Webhooks)))
	})

	It("UT-TLS-2759-021 BR-TLS-2759: refuses to stamp webhook configurations outside the ownership contract", func() {
		kn := certManagerLifecycleCR("Issuer")
		secrets := authWebhookBootstrapSecrets(kn)
		expected := authWebhookBootstrapSecret(secrets).Data["ca.crt"]
		r := businessUnitReconciler(kn, interceptor.Funcs{})
		for _, secret := range secrets {
			Expect(r.Create(ctx, secret)).To(Succeed())
		}
		// Both configurations sit in the retained state (ready, unattributed,
		// matching), but the mutating one is foreign-owned: the stamp pass's
		// own gate must refuse it before anything is written.
		foreign := resources.MutatingWebhookConfigurationWithCertManagerInjection(kn)
		foreign.Labels = map[string]string{"foreign-owner": "true"}
		foreign.Annotations = nil
		for index := range foreign.Webhooks {
			foreign.Webhooks[index].ClientConfig.CABundle = append([]byte(nil), expected...)
		}
		Expect(r.Create(ctx, foreign)).To(Succeed())
		validating := resources.ValidatingWebhookConfigurationWithCertManagerInjection(kn)
		validating.Annotations = nil
		for index := range validating.Webhooks {
			validating.Webhooks[index].ClientConfig.CABundle = append([]byte(nil), expected...)
		}
		Expect(r.Create(ctx, validating)).To(Succeed())

		material, err := resources.ResolveTLSMaterial(kn)
		Expect(err).NotTo(HaveOccurred())
		Expect(r.bootstrapWebhookCABundles(ctx, kn, material)).To(MatchError(ContainSubstring("ownership check")))

		live := &admissionv1.MutatingWebhookConfiguration{}
		Expect(r.Get(ctx, client.ObjectKey{Name: kn.Namespace + "-authwebhook-mutating"}, live)).To(Succeed())
		Expect(live.Annotations).NotTo(HaveKey(resources.AnnotationAuthWebhookCABundleRevision),
			"an unauthorized object must not be stamped")
	})

	It("UT-TLS-2759-024 BR-TLS-2759: never stamps a configuration whose webhook list is empty", func() {
		kn := certManagerLifecycleCR("Issuer")
		secrets := authWebhookBootstrapSecrets(kn)
		expected := authWebhookBootstrapSecret(secrets).Data["ca.crt"]
		material, err := resources.ResolveTLSMaterial(kn)
		Expect(err).NotTo(HaveOccurred())

		// A degenerate MutatingWebhookConfiguration with zero webhooks beside a
		// managed validating configuration: the refresh pass reports nothing to
		// do, and the attribution pass must not claim an empty entry set.
		r := businessUnitReconciler(kn, interceptor.Funcs{})
		for _, secret := range secrets {
			Expect(r.Create(ctx, secret)).To(Succeed())
		}
		emptyMutating := resources.MutatingWebhookConfigurationWithCertManagerInjection(kn)
		emptyMutating.Annotations = nil
		emptyMutating.Webhooks = nil
		Expect(r.Create(ctx, emptyMutating)).To(Succeed())
		managedValidating := resources.ValidatingWebhookConfigurationWithCertManagerInjection(kn)
		managedValidating.Annotations = map[string]string{
			resources.AnnotationAuthWebhookCABundleEntries:  managedValidating.Webhooks[0].Name,
			resources.AnnotationAuthWebhookCABundleRevision: resources.CABundleRevision(expected),
		}
		for index := range managedValidating.Webhooks {
			managedValidating.Webhooks[index].ClientConfig.CABundle = append([]byte(nil), expected...)
		}
		Expect(r.Create(ctx, managedValidating)).To(Succeed())
		Expect(r.bootstrapWebhookCABundles(ctx, kn, material)).To(Succeed())
		liveMutating := &admissionv1.MutatingWebhookConfiguration{}
		Expect(r.Get(ctx, client.ObjectKey{Name: kn.Namespace + "-authwebhook-mutating"}, liveMutating)).To(Succeed())
		Expect(liveMutating.Annotations).NotTo(HaveKey(resources.AnnotationAuthWebhookCABundleRevision),
			"an empty webhook list has no entries to attribute")

		// Mirror: a degenerate ValidatingWebhookConfiguration beside a managed
		// mutating one.
		r2 := businessUnitReconciler(kn, interceptor.Funcs{})
		for _, secret := range secrets {
			secretCopy := secret.DeepCopy()
			secretCopy.ResourceVersion = ""
			Expect(r2.Create(ctx, secretCopy)).To(Succeed())
		}
		managedMutating := resources.MutatingWebhookConfigurationWithCertManagerInjection(kn)
		managedMutating.Annotations = map[string]string{
			resources.AnnotationAuthWebhookCABundleEntries:  managedMutating.Webhooks[0].Name,
			resources.AnnotationAuthWebhookCABundleRevision: resources.CABundleRevision(expected),
		}
		for index := range managedMutating.Webhooks {
			managedMutating.Webhooks[index].ClientConfig.CABundle = append([]byte(nil), expected...)
		}
		Expect(r2.Create(ctx, managedMutating)).To(Succeed())
		emptyValidating := resources.ValidatingWebhookConfigurationWithCertManagerInjection(kn)
		emptyValidating.Annotations = nil
		emptyValidating.Webhooks = nil
		Expect(r2.Create(ctx, emptyValidating)).To(Succeed())
		Expect(r2.bootstrapWebhookCABundles(ctx, kn, material)).To(Succeed())
		liveValidating := &admissionv1.ValidatingWebhookConfiguration{}
		Expect(r2.Get(ctx, client.ObjectKey{Name: kn.Namespace + "-authwebhook-validating"}, liveValidating)).To(Succeed())
		Expect(liveValidating.Annotations).NotTo(HaveKey(resources.AnnotationAuthWebhookCABundleRevision),
			"an empty webhook list has no entries to attribute")
	})

	It("UT-TLS-2759-025 BR-TLS-2759: refuses the stamp when only the validating configuration is foreign-owned", func() {
		kn := certManagerLifecycleCR("Issuer")
		secrets := authWebhookBootstrapSecrets(kn)
		expected := authWebhookBootstrapSecret(secrets).Data["ca.crt"]
		r := businessUnitReconciler(kn, interceptor.Funcs{})
		for _, secret := range secrets {
			Expect(r.Create(ctx, secret)).To(Succeed())
		}
		// Mirror of UT-TLS-2759-021: the mutating configuration is authorized
		// and the validating one is foreign-owned. The gate must refuse the
		// pair before either configuration is stamped.
		authorizedMutating := resources.MutatingWebhookConfigurationWithCertManagerInjection(kn)
		authorizedMutating.Annotations = nil
		for index := range authorizedMutating.Webhooks {
			authorizedMutating.Webhooks[index].ClientConfig.CABundle = append([]byte(nil), expected...)
		}
		Expect(r.Create(ctx, authorizedMutating)).To(Succeed())
		foreignValidating := resources.ValidatingWebhookConfigurationWithCertManagerInjection(kn)
		foreignValidating.Labels = map[string]string{"foreign-owner": "true"}
		foreignValidating.Annotations = nil
		for index := range foreignValidating.Webhooks {
			foreignValidating.Webhooks[index].ClientConfig.CABundle = append([]byte(nil), expected...)
		}
		Expect(r.Create(ctx, foreignValidating)).To(Succeed())

		material, err := resources.ResolveTLSMaterial(kn)
		Expect(err).NotTo(HaveOccurred())
		Expect(r.bootstrapWebhookCABundles(ctx, kn, material)).To(MatchError(ContainSubstring("ownership check")))

		liveMutating := &admissionv1.MutatingWebhookConfiguration{}
		Expect(r.Get(ctx, client.ObjectKey{Name: kn.Namespace + "-authwebhook-mutating"}, liveMutating)).To(Succeed())
		Expect(liveMutating.Annotations).NotTo(HaveKey(resources.AnnotationAuthWebhookCABundleRevision),
			"no configuration may be stamped when its pair is unauthorized")
		liveForeign := &admissionv1.ValidatingWebhookConfiguration{}
		Expect(r.Get(ctx, client.ObjectKey{Name: kn.Namespace + "-authwebhook-validating"}, liveForeign)).To(Succeed())
		Expect(liveForeign.Annotations).NotTo(HaveKey(resources.AnnotationAuthWebhookCABundleRevision),
			"an unauthorized object must not be stamped")
	})

	It("UT-TLS-2759-022 BR-TLS-2759: converges the unattributed half when a stamp write fails mid-pair", func() {
		kn := certManagerLifecycleCR("Issuer")
		secrets := authWebhookBootstrapSecrets(kn)
		expected := authWebhookBootstrapSecret(secrets).Data["ca.crt"]
		denied := false
		stampPass := false
		r := businessUnitReconciler(kn, interceptor.Funcs{Update: func(ctx context.Context, api client.WithWatch,
			object client.Object, options ...client.UpdateOption) error {
			// Deny only the stamp pass's own validating write (entries are
			// already populated in this fixture), and only once: the retry
			// must converge the stranded half.
			config, ok := object.(*admissionv1.ValidatingWebhookConfiguration)
			if ok && stampPass && !denied && len(config.Webhooks) > 0 && len(config.Webhooks[0].ClientConfig.CABundle) > 0 {
				denied = true
				return fmt.Errorf("validating stamp denied")
			}
			return api.Update(ctx, object, options...)
		}})
		for _, secret := range secrets {
			Expect(r.Create(ctx, secret)).To(Succeed())
		}
		for _, object := range []client.Object{
			resources.MutatingWebhookConfigurationWithCertManagerInjection(kn),
			resources.ValidatingWebhookConfigurationWithCertManagerInjection(kn),
		} {
			Expect(r.Create(ctx, object)).To(Succeed())
			Expect(r.Get(ctx, client.ObjectKeyFromObject(object), object)).To(Succeed())
			object.SetAnnotations(nil)
			switch config := object.(type) {
			case *admissionv1.MutatingWebhookConfiguration:
				for index := range config.Webhooks {
					config.Webhooks[index].ClientConfig.CABundle = append([]byte(nil), expected...)
				}
			case *admissionv1.ValidatingWebhookConfiguration:
				for index := range config.Webhooks {
					config.Webhooks[index].ClientConfig.CABundle = append([]byte(nil), expected...)
				}
			}
			Expect(r.Update(ctx, object)).To(Succeed())
		}

		material, err := resources.ResolveTLSMaterial(kn)
		Expect(err).NotTo(HaveOccurred())
		// First pass: the mutating stamp lands, the validating write fails.
		stampPass = true
		Expect(r.bootstrapWebhookCABundles(ctx, kn, material)).To(MatchError(ContainSubstring(
			"stamping AuthWebhook ValidatingWebhookConfiguration CA bundle ownership")))

		// Retry: the mutating half is now attributed, so only the refresh path
		// runs for it, but the stranded validating half must still converge.
		Expect(r.bootstrapWebhookCABundles(ctx, kn, material)).To(Succeed())

		liveMutating := &admissionv1.MutatingWebhookConfiguration{}
		Expect(r.Get(ctx, client.ObjectKey{Name: kn.Namespace + "-authwebhook-mutating"}, liveMutating)).To(Succeed())
		Expect(liveMutating.Annotations).To(HaveKeyWithValue(resources.AnnotationAuthWebhookCABundleRevision,
			resources.CABundleRevision(expected)))
		liveValidating := &admissionv1.ValidatingWebhookConfiguration{}
		Expect(r.Get(ctx, client.ObjectKey{Name: kn.Namespace + "-authwebhook-validating"}, liveValidating)).To(Succeed())
		Expect(liveValidating.Annotations).To(HaveKeyWithValue(resources.AnnotationAuthWebhookCABundleRevision,
			resources.CABundleRevision(expected)),
			"a stamp failure mid-pair must not permanently strand the other configuration")
		for index := range liveValidating.Webhooks {
			Expect(liveValidating.Webhooks[index].ClientConfig.CABundle).To(Equal(expected), "the stamp must not rewrite bundle bytes")
		}
	})

	It("UT-TLS-2759-023 BR-TLS-2759: surfaces the mutating stamp write fault", func() {
		kn := certManagerLifecycleCR("Issuer")
		secrets := authWebhookBootstrapSecrets(kn)
		expected := authWebhookBootstrapSecret(secrets).Data["ca.crt"]
		stampPass := false
		r := businessUnitReconciler(kn, interceptor.Funcs{Update: func(ctx context.Context, api client.WithWatch,
			object client.Object, options ...client.UpdateOption) error {
			config, ok := object.(*admissionv1.MutatingWebhookConfiguration)
			if ok && stampPass && len(config.Webhooks) > 0 && len(config.Webhooks[0].ClientConfig.CABundle) > 0 {
				return fmt.Errorf("mutating stamp denied")
			}
			return api.Update(ctx, object, options...)
		}})
		for _, secret := range secrets {
			Expect(r.Create(ctx, secret)).To(Succeed())
		}
		for _, object := range []client.Object{
			resources.MutatingWebhookConfigurationWithCertManagerInjection(kn),
			resources.ValidatingWebhookConfigurationWithCertManagerInjection(kn),
		} {
			Expect(r.Create(ctx, object)).To(Succeed())
			Expect(r.Get(ctx, client.ObjectKeyFromObject(object), object)).To(Succeed())
			object.SetAnnotations(nil)
			switch config := object.(type) {
			case *admissionv1.MutatingWebhookConfiguration:
				for index := range config.Webhooks {
					config.Webhooks[index].ClientConfig.CABundle = append([]byte(nil), expected...)
				}
			case *admissionv1.ValidatingWebhookConfiguration:
				for index := range config.Webhooks {
					config.Webhooks[index].ClientConfig.CABundle = append([]byte(nil), expected...)
				}
			}
			Expect(r.Update(ctx, object)).To(Succeed())
		}

		material, err := resources.ResolveTLSMaterial(kn)
		Expect(err).NotTo(HaveOccurred())
		stampPass = true
		err = r.bootstrapWebhookCABundles(ctx, kn, material)
		Expect(err).To(MatchError(ContainSubstring("mutating stamp denied")))
		Expect(err).To(MatchError(ContainSubstring(
			"stamping AuthWebhook MutatingWebhookConfiguration CA bundle ownership")))
		liveValidating := &admissionv1.ValidatingWebhookConfiguration{}
		Expect(r.Get(ctx, client.ObjectKey{Name: kn.Namespace + "-authwebhook-validating"}, liveValidating)).To(Succeed())
		Expect(liveValidating.Annotations).NotTo(HaveKey(resources.AnnotationAuthWebhookCABundleRevision),
			"a mutating stamp fault must fail before the validating half is written")
	})
})

// authWebhookEntryNames renders the expected -entries annotation value for a
// mutating configuration: every webhook name, in order, comma-joined.
func authWebhookEntryNames(webhooks []admissionv1.MutatingWebhook) string {
	names := make([]string, 0, len(webhooks))
	for index := range webhooks {
		names = append(names, webhooks[index].Name)
	}
	return strings.Join(names, ",")
}

func authWebhookValidatingEntryNames(webhooks []admissionv1.ValidatingWebhook) string {
	names := make([]string, 0, len(webhooks))
	for index := range webhooks {
		names = append(names, webhooks[index].Name)
	}
	return strings.Join(names, ",")
}

var _ = Describe("AuthWebhook caBundle bootstrap wiring", Label("integration"), func() {
	BeforeEach(func() {
		createBYOSecrets(ctx)
		deleteExternalTLSFixtureSecrets(ctx)
		for _, crd := range certManagerLifecycleCRDs() {
			Expect(k8sClient.Create(ctx, crd)).To(Succeed())
			Eventually(func(g Gomega) {
				live := &apiextensionsv1.CustomResourceDefinition{}
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(crd), live)).To(Succeed())
				g.Expect(live.Status.Conditions).To(ContainElement(And(
					HaveField("Type", apiextensionsv1.Established), HaveField("Status", apiextensionsv1.ConditionTrue))))
			}, 10*time.Second, 100*time.Millisecond).Should(Succeed())
		}
	})
	AfterEach(func() {
		deleteExternalTLSFixtureSecrets(ctx)
		cleanupNamespacedResources(ctx)
		deleteCRIfExists(ctx)
		deleteBYOSecrets(ctx)
		cleanupClusterScoped(ctx)
		for _, crd := range certManagerLifecycleCRDs() {
			Expect(k8sClient.Delete(ctx, crd)).To(Succeed())
			Eventually(func() bool {
				return apierrors.IsNotFound(k8sClient.Get(ctx, client.ObjectKeyFromObject(crd), crd))
			}, 10*time.Second, 100*time.Millisecond).Should(BeTrue())
		}
	})

	It("IT-TLS-2759-001 BR-TLS-2759: converges webhook caBundles through the production reconcile path without an external CA writer", func() {
		kn := certManagerLifecycleCR("Issuer")
		Expect(k8sClient.Create(ctx, kn)).To(Succeed())
		Expect(k8sClient.Create(ctx, certManagerExternalLifecycleIssuer(kn))).To(Succeed())
		r := newReconciler()
		request := reconcile.Request{NamespacedName: client.ObjectKeyFromObject(kn)}
		for range 2 {
			_, err := r.Reconcile(ctx, request)
			Expect(err).NotTo(HaveOccurred())
		}
		objects, err := resources.CertManagerTLSResources(kn)
		Expect(err).NotTo(HaveOccurred())
		for _, object := range objects {
			if object.GetKind() != unitCertificateKind {
				continue
			}
			live := object.DeepCopy()
			Expect(r.Get(ctx, client.ObjectKeyFromObject(object), live)).To(Succeed())
			live.Object["status"] = map[string]interface{}{"conditions": []interface{}{map[string]interface{}{
				"type": "Ready", "status": "True",
			}}}
			Expect(r.Status().Update(ctx, live)).To(Succeed())
		}
		generator := kn.DeepCopy()
		generator.Spec.TLS = kubernautv1alpha2.TLSConfigSpec{Mode: kubernautv1alpha2.TLSModeManual}
		secrets, err := testRuntimeTLSSecrets(generator, nil, time.Now().Add(-time.Hour))
		Expect(err).NotTo(HaveOccurred())
		material, err := resources.ResolveTLSMaterial(kn)
		Expect(err).NotTo(HaveOccurred())
		secrets[0].Name = material.InternalCASecretName
		secrets[0].Data[corev1.TLSCertKey] = append([]byte(nil), secrets[0].Data["ca.crt"]...)
		var expected []byte
		for _, secret := range secrets {
			if secret.Name == authWebhookTLSSecretName {
				expected = secret.Data["ca.crt"]
			}
			secret.Labels, secret.OwnerReferences = map[string]string{"external-issuer": "true"}, nil
			Expect(r.Create(ctx, secret)).To(Succeed())
		}
		// kubernaut#2759: no external writer patches the webhook caBundles.
		// The operator itself must converge them from authwebhook-tls.
		_, err = r.Reconcile(ctx, request)
		Expect(err).NotTo(HaveOccurred())

		mutating := &admissionv1.MutatingWebhookConfiguration{}
		Expect(r.Get(ctx, client.ObjectKey{Name: kn.Namespace + "-authwebhook-mutating"}, mutating)).To(Succeed())
		for index := range mutating.Webhooks {
			Expect(mutating.Webhooks[index].ClientConfig.CABundle).To(Equal(expected))
		}
		validating := &admissionv1.ValidatingWebhookConfiguration{}
		Expect(r.Get(ctx, client.ObjectKey{Name: kn.Namespace + "-authwebhook-validating"}, validating)).To(Succeed())
		for index := range validating.Webhooks {
			Expect(validating.Webhooks[index].ClientConfig.CABundle).To(Equal(expected))
		}
		refreshBusinessUnitCR(r, kn)
		Expect(meta.IsStatusConditionTrue(kn.Status.Conditions, kubernautv1alpha2.ConditionTLSReady)).To(BeTrue())
		jobs := &batchv1.JobList{}
		Expect(r.List(ctx, jobs, client.InNamespace(kn.Namespace))).To(Succeed())
		Expect(jobs.Items).To(HaveLen(1), "TLS convergence must unblock the migration phase")
	})

	It("IT-TLS-2759-002 BR-TLS-2759: stamps ownership annotations through the production reconcile path when a foreign writer already wrote matching bundles", func() {
		kn := certManagerLifecycleCR("Issuer")
		Expect(k8sClient.Create(ctx, kn)).To(Succeed())
		Expect(k8sClient.Create(ctx, certManagerExternalLifecycleIssuer(kn))).To(Succeed())
		r := newReconciler()
		request := reconcile.Request{NamespacedName: client.ObjectKeyFromObject(kn)}
		for range 2 {
			_, err := r.Reconcile(ctx, request)
			Expect(err).NotTo(HaveOccurred())
		}
		objects, err := resources.CertManagerTLSResources(kn)
		Expect(err).NotTo(HaveOccurred())
		for _, object := range objects {
			if object.GetKind() != unitCertificateKind {
				continue
			}
			live := object.DeepCopy()
			Expect(r.Get(ctx, client.ObjectKeyFromObject(object), live)).To(Succeed())
			live.Object["status"] = map[string]interface{}{"conditions": []interface{}{map[string]interface{}{
				"type": "Ready", "status": "True",
			}}}
			Expect(r.Status().Update(ctx, live)).To(Succeed())
		}
		generator := kn.DeepCopy()
		generator.Spec.TLS = kubernautv1alpha2.TLSConfigSpec{Mode: kubernautv1alpha2.TLSModeManual}
		secrets, err := testRuntimeTLSSecrets(generator, nil, time.Now().Add(-time.Hour))
		Expect(err).NotTo(HaveOccurred())
		material, err := resources.ResolveTLSMaterial(kn)
		Expect(err).NotTo(HaveOccurred())
		secrets[0].Name = material.InternalCASecretName
		secrets[0].Data[corev1.TLSCertKey] = append([]byte(nil), secrets[0].Data["ca.crt"]...)
		var expected []byte
		for _, secret := range secrets {
			if secret.Name == authWebhookTLSSecretName {
				expected = secret.Data["ca.crt"]
			}
			secret.Labels, secret.OwnerReferences = map[string]string{"external-issuer": "true"}, nil
			Expect(r.Create(ctx, secret)).To(Succeed())
		}
		_, err = r.Reconcile(ctx, request)
		Expect(err).NotTo(HaveOccurred())

		// kubernaut#722: a retained cluster whose configurations were written
		// by the pre-#701 operator (or the pre-#2764 harness) carry bundles
		// equal to the verified Secret ca.crt but no ownership annotations.
		// Wiping only the annotations simulates that state; the bytes stay.
		mutating := &admissionv1.MutatingWebhookConfiguration{}
		Expect(r.Get(ctx, client.ObjectKey{Name: kn.Namespace + "-authwebhook-mutating"}, mutating)).To(Succeed())
		mutating.Annotations = nil
		Expect(r.Update(ctx, mutating)).To(Succeed())
		validating := &admissionv1.ValidatingWebhookConfiguration{}
		Expect(r.Get(ctx, client.ObjectKey{Name: kn.Namespace + "-authwebhook-validating"}, validating)).To(Succeed())
		validating.Annotations = nil
		Expect(r.Update(ctx, validating)).To(Succeed())
		_, err = r.Reconcile(ctx, request)
		Expect(err).NotTo(HaveOccurred())

		stampedMutating := &admissionv1.MutatingWebhookConfiguration{}
		Expect(r.Get(ctx, client.ObjectKey{Name: kn.Namespace + "-authwebhook-mutating"}, stampedMutating)).To(Succeed())
		Expect(stampedMutating.Annotations).To(HaveKeyWithValue(resources.AnnotationAuthWebhookCABundleRevision,
			resources.CABundleRevision(expected)))
		for index := range stampedMutating.Webhooks {
			Expect(stampedMutating.Webhooks[index].ClientConfig.CABundle).To(Equal(expected), "the stamp must not rewrite bundle bytes")
		}
		stampedValidating := &admissionv1.ValidatingWebhookConfiguration{}
		Expect(r.Get(ctx, client.ObjectKey{Name: kn.Namespace + "-authwebhook-validating"}, stampedValidating)).To(Succeed())
		Expect(stampedValidating.Annotations).To(HaveKeyWithValue(resources.AnnotationAuthWebhookCABundleRevision,
			resources.CABundleRevision(expected)))
	})
})
