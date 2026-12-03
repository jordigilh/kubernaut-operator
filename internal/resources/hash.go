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
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"sort"
	"strings"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const (
	// AnnotationSpecHash is the annotation key used to store the SHA-256 hash of
	// the desired object state. The operator compares this against the live object
	// to skip unnecessary API server writes.
	AnnotationSpecHash = "kubernaut.ai/spec-hash"

	// AnnotationConfigMapHash is the pod template annotation key used to force
	// a rolling restart when the content of a service's ConfigMap changes.
	// Services read config once at startup, so a pod restart is required.
	AnnotationConfigMapHash = "kubernaut.ai/configmap-hash"

	// AnnotationTelemetryMaterialRevision is a non-sensitive pod-template
	// revision for effective OTLP trust/client material. It contains only a
	// controller-derived digest of Secret/ConfigMap resource-version metadata.
	AnnotationTelemetryMaterialRevision = "kubernaut.ai/telemetry-material-revision"

	// AnnotationMonitoringMaterialRevision is a non-sensitive pod-template
	// revision for the shared monitoring CA source. It contains only a
	// controller-derived digest of the referenced Secret/ConfigMap metadata.
	AnnotationMonitoringMaterialRevision = "kubernaut.ai/monitoring-material-revision"

	// AnnotationDataStorageSigningMaterialRevision is a non-sensitive
	// DataStorage pod-template revision for the effective audit-signing Secret.
	AnnotationDataStorageSigningMaterialRevision = "kubernaut.ai/datastorage-signing-material-revision"

	// AnnotationFleetMCPGatewayMaterialRevision is a non-sensitive pod-template
	// revision for the Secret-backed Fleet MCP Gateway CA. It contains only
	// Secret identity/resourceVersion metadata, never CA bytes.
	AnnotationFleetMCPGatewayMaterialRevision = "kubernaut.ai/fleet-mcp-gateway-material-revision"

	// AnnotationPostgreSQLCredentialRevision is a non-sensitive migration Job
	// revision derived from the referenced PostgreSQL Secret metadata.
	AnnotationPostgreSQLCredentialRevision = "kubernaut.ai/postgresql-credential-revision" //nolint:gosec // metadata key, not credential data

	// AnnotationDataStorageDependencyRevision is a non-sensitive DataStorage
	// pod-template revision derived from PostgreSQL and Valkey Secret metadata.
	AnnotationDataStorageDependencyRevision = "kubernaut.ai/datastorage-dependency-revision"

	// AnnotationAuthWebhookCABundleRevision records the SHA-256 digest of the
	// CA bundle generation the operator last published into AuthWebhook
	// webhook clientConfig.caBundle entries. Entries whose digest equals the
	// recorded revision are refreshed when the AuthWebhook Secret's ca.crt
	// rotates; entries written by cert-manager cainjector or an administrator
	// are never touched.
	AnnotationAuthWebhookCABundleRevision = "kubernaut.ai/authwebhook-cabundle-revision"

	// AnnotationAuthWebhookCABundleEntries records the comma-separated webhook
	// names whose clientConfig.caBundle entries the operator manages. Only
	// entries listed here are rotated when the AuthWebhook Secret's ca.crt
	// changes: the set is established by filling empty entries, so bundles
	// written by cert-manager cainjector or an administrator are never claimed.
	AnnotationAuthWebhookCABundleEntries = "kubernaut.ai/authwebhook-cabundle-entries"
)

// ConfigMapDataHash computes a stable SHA-256 hex digest of a ConfigMap's
// Data map. Keys are sorted to ensure deterministic output.
func ConfigMapDataHash(data map[string]string) string {
	keys := make([]string, 0, len(data))
	for k := range data {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var b strings.Builder
	for _, k := range keys {
		b.WriteString(k)
		b.WriteByte(0)
		b.WriteString(data[k])
		b.WriteByte(0)
	}
	return fmt.Sprintf("%x", sha256.Sum256([]byte(b.String())))
}

// SpecHash computes a SHA-256 hex digest of the meaningful content of a
// client.Object. Server-managed metadata (resourceVersion, UID,
// creationTimestamp, managedFields, generation) and the spec-hash annotation
// itself are excluded so the hash is stable across reconcile loops.
// OwnerReferences are included so that CR re-creation triggers re-adoption.
func SpecHash(obj client.Object) string {
	objCopy := obj.DeepCopyObject().(client.Object)
	stripServerMetadata(objCopy)
	data, err := json.Marshal(objCopy)
	if err != nil {
		return ""
	}
	return fmt.Sprintf("%x", sha256.Sum256(data))
}

// CABundleRevision returns the SHA-256 hex digest of a CA bundle, used to
// detect rotation of operator-bootstrapped webhook bundles.
func CABundleRevision(bundle []byte) string {
	return fmt.Sprintf("%x", sha256.Sum256(bundle))
}

// stripServerMetadata zeroes out fields that the API server manages or that
// would cause the hash to change between reconcile loops without any
// meaningful spec drift.
func stripServerMetadata(obj client.Object) {
	obj.SetResourceVersion("")
	obj.SetUID("")
	obj.SetCreationTimestamp(metav1.Time{})
	obj.SetManagedFields(nil)
	obj.SetGeneration(0)
	obj.SetSelfLink("")
	obj.SetDeletionTimestamp(nil)
	obj.SetDeletionGracePeriodSeconds(nil)

	annotations := obj.GetAnnotations()
	if annotations != nil {
		delete(annotations, AnnotationSpecHash)
		if len(annotations) == 0 {
			obj.SetAnnotations(nil)
		} else {
			obj.SetAnnotations(annotations)
		}
	}
}
