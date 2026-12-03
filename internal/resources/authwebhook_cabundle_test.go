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
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"math/big"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// authWebhookBundleFixture builds a TLS Secret whose serving certificate is
// signed by the returned CA certificate, mirroring the wire shape of
// cert-manager or hook-mode output for authwebhook-tls.
func authWebhookBundleFixture() (*corev1.Secret, []byte) {
	now := time.Now().Add(-time.Minute)
	caKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	Expect(err).NotTo(HaveOccurred())
	caTemplate := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "authwebhook-bundle-ca"},
		NotBefore:             now,
		NotAfter:              now.Add(365 * 24 * time.Hour),
		BasicConstraintsValid: true,
		IsCA:                  true,
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
	}
	caDER, err := x509.CreateCertificate(rand.Reader, caTemplate, caTemplate, &caKey.PublicKey, caKey)
	Expect(err).NotTo(HaveOccurred())
	caTemplate, err = x509.ParseCertificate(caDER)
	Expect(err).NotTo(HaveOccurred())

	leafKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	Expect(err).NotTo(HaveOccurred())
	leafTemplate := &x509.Certificate{
		SerialNumber: big.NewInt(2),
		Subject:      pkix.Name{CommonName: "authwebhook-bundle-leaf"},
		DNSNames:     []string{"authwebhook-service.kubernaut-system.svc"},
		NotBefore:    now,
		NotAfter:     now.Add(365 * 24 * time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	leafDER, err := x509.CreateCertificate(rand.Reader, leafTemplate, caTemplate, &leafKey.PublicKey, caKey)
	Expect(err).NotTo(HaveOccurred())
	leafKeyPEM, err := x509.MarshalECPrivateKey(leafKey)
	Expect(err).NotTo(HaveOccurred())

	caPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: caDER})
	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "authwebhook-tls", Namespace: "kubernaut-system"},
		Type:       corev1.SecretTypeTLS,
		Data: map[string][]byte{
			corev1.TLSCertKey:       pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: leafDER}),
			corev1.TLSPrivateKeyKey: pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: leafKeyPEM}),
			"ca.crt":                caPEM,
		},
	}
	return secret, caPEM
}

var _ = Describe("AuthWebhook trusted CA bundle", func() {
	It("UT-TLS-2759-101 BR-TLS-2759: returns the ca.crt chain when the serving certificate verifies against it", func() {
		secret, caPEM := authWebhookBundleFixture()
		bundle, err := AuthWebhookTrustedCABundle(secret)
		Expect(err).NotTo(HaveOccurred())
		Expect(bundle).To(Equal(caPEM))
	})

	It("UT-TLS-2759-102 BR-TLS-2759: rejects a missing ca.crt without inventing trust", func() {
		secret, _ := authWebhookBundleFixture()
		delete(secret.Data, "ca.crt")
		_, err := AuthWebhookTrustedCABundle(secret)
		Expect(err).To(MatchError(ContainSubstring("missing ca.crt")))
	})

	It("UT-TLS-2759-103 BR-TLS-2759: rejects a ca.crt that did not sign the serving certificate", func() {
		secret, _ := authWebhookBundleFixture()
		unrelatedKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		Expect(err).NotTo(HaveOccurred())
		now := time.Now().Add(-time.Minute)
		template := &x509.Certificate{
			SerialNumber:          big.NewInt(3),
			Subject:               pkix.Name{CommonName: "unrelated-ca"},
			NotBefore:             now,
			NotAfter:              now.Add(24 * time.Hour),
			BasicConstraintsValid: true,
			IsCA:                  true,
			KeyUsage:              x509.KeyUsageCertSign,
		}
		der, err := x509.CreateCertificate(rand.Reader, template, template, &unrelatedKey.PublicKey, unrelatedKey)
		Expect(err).NotTo(HaveOccurred())
		secret.Data["ca.crt"] = pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
		_, err = AuthWebhookTrustedCABundle(secret)
		Expect(err).To(MatchError(ContainSubstring("not signed by")))
	})

	It("UT-TLS-2759-105 BR-TLS-2759: rejects a serving certificate that cannot be parsed", func() {
		secret, _ := authWebhookBundleFixture()
		secret.Data[corev1.TLSCertKey] = []byte("not a certificate")
		_, err := AuthWebhookTrustedCABundle(secret)
		Expect(err).To(MatchError(ContainSubstring("certificate is invalid")))
	})

	It("UT-TLS-2759-106 BR-TLS-2759: verifies through an intermediate when tls.crt carries the full chain and ca.crt only the root", func() {
		now := time.Now().Add(-time.Minute)
		rootKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		Expect(err).NotTo(HaveOccurred())
		rootTemplate := &x509.Certificate{
			SerialNumber:          big.NewInt(11),
			Subject:               pkix.Name{CommonName: "authwebhook-root-ca"},
			NotBefore:             now,
			NotAfter:              now.Add(365 * 24 * time.Hour),
			BasicConstraintsValid: true,
			IsCA:                  true,
			KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
		}
		rootDER, err := x509.CreateCertificate(rand.Reader, rootTemplate, rootTemplate, &rootKey.PublicKey, rootKey)
		Expect(err).NotTo(HaveOccurred())
		root, err := x509.ParseCertificate(rootDER)
		Expect(err).NotTo(HaveOccurred())

		intermediateKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		Expect(err).NotTo(HaveOccurred())
		intermediateTemplate := &x509.Certificate{
			SerialNumber:          big.NewInt(12),
			Subject:               pkix.Name{CommonName: "authwebhook-intermediate-ca"},
			NotBefore:             now,
			NotAfter:              now.Add(365 * 24 * time.Hour),
			BasicConstraintsValid: true,
			IsCA:                  true,
			KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
		}
		intermediateDER, err := x509.CreateCertificate(rand.Reader, intermediateTemplate, root, &intermediateKey.PublicKey, rootKey)
		Expect(err).NotTo(HaveOccurred())
		intermediate, err := x509.ParseCertificate(intermediateDER)
		Expect(err).NotTo(HaveOccurred())

		leafKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		Expect(err).NotTo(HaveOccurred())
		leafTemplate := &x509.Certificate{
			SerialNumber: big.NewInt(13),
			Subject:      pkix.Name{CommonName: "authwebhook-chained-leaf"},
			DNSNames:     []string{"authwebhook-service.kubernaut-system.svc"},
			NotBefore:    now,
			NotAfter:     now.Add(365 * 24 * time.Hour),
			KeyUsage:     x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment,
			ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		}
		leafDER, err := x509.CreateCertificate(rand.Reader, leafTemplate, intermediate, &leafKey.PublicKey, intermediateKey)
		Expect(err).NotTo(HaveOccurred())
		leafKeyPEM, err := x509.MarshalECPrivateKey(leafKey)
		Expect(err).NotTo(HaveOccurred())

		rootPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: rootDER})
		secret := &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: "authwebhook-tls", Namespace: "kubernaut-system"},
			Type:       corev1.SecretTypeTLS,
			Data: map[string][]byte{
				corev1.TLSCertKey: append(append(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: leafDER}),
					'\n'), pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: intermediateDER})...),
				corev1.TLSPrivateKeyKey: pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: leafKeyPEM}),
				"ca.crt":                rootPEM,
			},
		}
		bundle, err := AuthWebhookTrustedCABundle(secret)
		Expect(err).NotTo(HaveOccurred())
		Expect(bundle).To(Equal(rootPEM))
	})

	It("UT-TLS-2759-107 BR-TLS-2759: separates the overlapped generations with a newline even when the new bundle lacks one", func() {
		secret, caPEM := authWebhookBundleFixture()
		previousBundle, err := AuthWebhookCABundle(secret)
		Expect(err).NotTo(HaveOccurred())
		newBundle := caPEM[:len(caPEM)-1] // strip the trailing newline

		overlap := AuthWebhookCABundleOverlap(previousBundle, newBundle)
		Expect(overlap).To(HavePrefix(string(newBundle)))
		Expect(overlap).To(HaveSuffix(string(previousBundle)))
		Expect(string(overlap[len(newBundle) : len(newBundle)+1])).To(Equal("\n"))
		_, err = parseCertificates(overlap)
		Expect(err).NotTo(HaveOccurred())
	})

	It("UT-TLS-2759-104 BR-TLS-2759: rejects a nil secret", func() {
		_, err := AuthWebhookTrustedCABundle(nil)
		Expect(err).To(HaveOccurred())
	})
})
