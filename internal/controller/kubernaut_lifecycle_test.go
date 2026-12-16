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
	"fmt"
	"os"
	"slices"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	configv1 "github.com/openshift/api/config/v1"
	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	appsv1 "k8s.io/api/apps/v1"
	autoscalingv2 "k8s.io/api/autoscaling/v2"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/tools/events"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	kubernautv1alpha2 "github.com/jordigilh/kubernaut-operator/api/v1alpha2"
	"github.com/jordigilh/kubernaut-operator/internal/resources"
)

const (
	testAwxAPIURL           = "https://awx.example.com"
	testConsoleRedirectURL  = "https://console.example.com/oauth2/callback"
	tamperedConfigYAML      = "tampered: true\n"
	tamperedConfigNoNewline = "tampered: true"
)

// kubernautVerbs returns the effective kubernaut.ai verbs for one resource.
func kubernautVerbs(role *rbacv1.ClusterRole, resourceName string) []string {
	verbSet := make(map[string]struct{})
	for i := range role.Rules {
		rule := &role.Rules[i]
		if slices.Contains(rule.APIGroups, "kubernaut.ai") && slices.Contains(rule.Resources, resourceName) {
			for _, verb := range rule.Verbs {
				verbSet[verb] = struct{}{}
			}
		}
	}

	verbs := make([]string, 0, len(verbSet))
	for verb := range verbSet {
		verbs = append(verbs, verb)
	}
	return verbs
}

// deleteFailingClient wraps a real client but returns an error on Delete
// calls for ClusterRole objects, simulating a persistent cleanup failure.
type deleteFailingClient struct {
	client.Client
}

func (c *deleteFailingClient) Delete(ctx context.Context, obj client.Object, opts ...client.DeleteOption) error {
	if _, ok := obj.(*rbacv1.ClusterRole); ok {
		return fmt.Errorf("simulated: permission denied deleting ClusterRole %s", obj.GetName())
	}
	return c.Client.Delete(ctx, obj, opts...)
}

// rbacCreateFailingClient wraps a real client but returns an error on
// Create and Update calls for ClusterRole objects, simulating an RBAC
// provisioning failure during the deploy phase.
// Note: ensureResource uses Create/Update, not Patch, for ClusterRoles.
// If that changes, this mock must also override Patch.
type rbacCreateFailingClient struct {
	client.Client
}

func (c *rbacCreateFailingClient) Create(ctx context.Context, obj client.Object, opts ...client.CreateOption) error {
	if _, ok := obj.(*rbacv1.ClusterRole); ok {
		return fmt.Errorf("simulated: forbidden creating ClusterRole %s", obj.GetName())
	}
	return c.Client.Create(ctx, obj, opts...)
}

func (c *rbacCreateFailingClient) Update(ctx context.Context, obj client.Object, opts ...client.UpdateOption) error {
	if _, ok := obj.(*rbacv1.ClusterRole); ok {
		return fmt.Errorf("simulated: forbidden updating ClusterRole %s", obj.GetName())
	}
	return c.Client.Update(ctx, obj, opts...)
}

// markMigrationJobComplete creates or patches the migration Job to have a
// JobComplete condition, allowing the reconciler to proceed past phaseMigrate.
func markMigrationJobComplete(ctx context.Context) {
	job := &batchv1.Job{}
	key := types.NamespacedName{Name: "kubernaut-db-migration", Namespace: testNamespace}
	Eventually(func() error {
		return k8sClient.Get(ctx, key, job)
	}, timeout, interval).Should(Succeed(), "migration Job should be created by reconcile")

	now := metav1.Now()
	job.Status.StartTime = &now
	job.Status.CompletionTime = &now
	job.Status.Conditions = append(job.Status.Conditions,
		batchv1.JobCondition{
			Type:   "SuccessCriteriaMet",
			Status: corev1.ConditionTrue,
		},
		batchv1.JobCondition{
			Type:   batchv1.JobComplete,
			Status: corev1.ConditionTrue,
		},
	)
	Expect(k8sClient.Status().Update(ctx, job)).To(Succeed())
}

// markMigrationJobFailed patches the Job to have a JobFailed condition.
func markMigrationJobFailed(ctx context.Context) {
	job := &batchv1.Job{}
	key := types.NamespacedName{Name: "kubernaut-db-migration", Namespace: testNamespace}
	Eventually(func() error {
		return k8sClient.Get(ctx, key, job)
	}, timeout, interval).Should(Succeed())

	now := metav1.Now()
	job.Status.StartTime = &now
	job.Status.Conditions = append(job.Status.Conditions,
		batchv1.JobCondition{
			Type:   "FailureTarget",
			Status: corev1.ConditionTrue,
		},
		batchv1.JobCondition{
			Type:   batchv1.JobFailed,
			Status: corev1.ConditionTrue,
		},
	)
	Expect(k8sClient.Status().Update(ctx, job)).To(Succeed())
}

// setDeploymentReady patches a Deployment status to have ready replicas.
func setDeploymentReady(ctx context.Context, name string) {
	dep := &appsv1.Deployment{}
	key := types.NamespacedName{Name: name, Namespace: testNamespace}
	Eventually(func() error {
		return k8sClient.Get(ctx, key, dep)
	}, timeout, interval).Should(Succeed(), "Deployment %s should exist", name)

	desired := int32(1)
	if dep.Spec.Replicas != nil {
		desired = *dep.Spec.Replicas
	}
	dep.Status.ReadyReplicas = desired
	dep.Status.Replicas = desired
	dep.Status.AvailableReplicas = desired
	Expect(k8sClient.Status().Update(ctx, dep)).To(Succeed())
}

// fetchKnV2 fetches the singleton Kubernaut CR as an independent v1alpha2
// value for resource builders that retain a two-argument compatibility shape.
func fetchKnV2(ctx context.Context) *kubernautv1alpha2.Kubernaut {
	knV2 := &kubernautv1alpha2.Kubernaut{}
	Expect(k8sClient.Get(ctx, singletonKey(), knV2)).To(Succeed())
	return knV2
}

// testKnV2 returns an independent copy of an in-memory v1alpha2 fixture.
func testKnV2(kn *kubernautv1alpha2.Kubernaut) *kubernautv1alpha2.Kubernaut {
	return kn.DeepCopy()
}

func testAPIFrontendHPA(kn *kubernautv1alpha2.Kubernaut, owned bool) *autoscalingv2.HorizontalPodAutoscaler {
	hpa := &autoscalingv2.HorizontalPodAutoscaler{
		ObjectMeta: metav1.ObjectMeta{
			Name:      resources.ComponentAPIFrontend + "-hpa",
			Namespace: kn.Namespace,
		},
		Spec: autoscalingv2.HorizontalPodAutoscalerSpec{
			ScaleTargetRef: autoscalingv2.CrossVersionObjectReference{
				APIVersion: "apps/v1",
				Kind:       "Deployment",
				Name:       resources.DeploymentName(resources.ComponentAPIFrontend),
			},
			MinReplicas: ptr.To(int32(1)),
			MaxReplicas: 5,
		},
	}
	if owned {
		resources.StampOwnership(kn, hpa)
		Expect(resources.SetOwnerReference(kn, hpa, k8sClient.Scheme())).To(Succeed())
	}
	return hpa
}

// setAllDeploymentsReady marks every active service Deployment as ready.
// Uses ActiveComponents rather than AllComponents: opt-in components
// (Gateway, APIFrontend, FleetMetadataCache) don't get a Deployment at all
// when disabled, and most callers' CRs leave FleetMetadataCache at its
// default (disabled).
func setAllDeploymentsReady(ctx context.Context) {
	kn := &kubernautv1alpha2.Kubernaut{}
	Expect(k8sClient.Get(ctx, singletonKey(), kn)).To(Succeed())
	for _, c := range resources.ActiveComponents(kn, fetchKnV2(ctx)) {
		setDeploymentReady(ctx, resources.DeploymentName(c))
	}
}

// newCRWithAnsibleEnabled returns a minimal CR with Ansible enabled and a
// tokenSecretRef pointing to the given secret name.
func newCRWithAnsibleEnabled(secretName string) *kubernautv1alpha2.Kubernaut {
	cr := newMinimalCR()
	cr.Spec.WorkflowExecution.Ansible.Enabled = true
	cr.Spec.WorkflowExecution.Ansible.APIURL = testAwxAPIURL
	cr.Spec.WorkflowExecution.Ansible.TokenSecretRef = &kubernautv1alpha2.SecretKeyRef{
		Name: secretName,
		Key:  "token",
	}
	return cr
}

// createAnsibleSecret creates a Secret with the given name and key/value pair.
func createAnsibleSecret(ctx context.Context, name, key, value string) { //nolint:unparam // name varies in future tests
	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: testNamespace},
		Data:       map[string][]byte{key: []byte(value)},
	}
	Expect(k8sClient.Create(ctx, secret)).To(Succeed())
}

// deleteAnsibleSecret removes the ansible token Secret if it exists.
func deleteAnsibleSecret(ctx context.Context, name string) {
	secret := &corev1.Secret{}
	err := k8sClient.Get(ctx, types.NamespacedName{Name: name, Namespace: testNamespace}, secret)
	if err == nil {
		_ = k8sClient.Delete(ctx, secret)
	}
}

// reconcileToDeployPhase drives a reconciler through finalizer, validate,
// migration, and deploy phases, returning the reconciler for further use.
func reconcileToDeployPhase(ctx context.Context) *KubernautReconciler {
	r := newReconciler()
	_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: singletonKey()})
	Expect(err).NotTo(HaveOccurred())
	_, err = r.Reconcile(ctx, reconcile.Request{NamespacedName: singletonKey()})
	Expect(err).NotTo(HaveOccurred())
	markMigrationJobComplete(ctx)
	_, err = r.Reconcile(ctx, reconcile.Request{NamespacedName: singletonKey()})
	Expect(err).NotTo(HaveOccurred())
	_, err = r.Reconcile(ctx, reconcile.Request{NamespacedName: singletonKey()})
	Expect(err).NotTo(HaveOccurred())
	return r
}

func setDataStorageAuditHashKey(kn *kubernautv1alpha2.Kubernaut, spec *kubernautv1alpha2.DataStorageAuditHashKeySpec) {
	if spec == nil {
		if kn.Spec.DataStorage.Audit != nil {
			kn.Spec.DataStorage.Audit.HashKey = nil
		}
		return
	}
	if kn.Spec.DataStorage.Audit == nil {
		kn.Spec.DataStorage.Audit = &kubernautv1alpha2.DataStorageAuditSpec{}
	}
	kn.Spec.DataStorage.Audit.HashKey = spec
}

// reconcileToRunning drives a CR through all phases until Running.
// Returns the reconciler for subsequent use.
func reconcileToRunning(ctx context.Context) *KubernautReconciler {
	r := newReconciler()

	By("reconcile 1: add finalizer")
	_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: singletonKey()})
	Expect(err).NotTo(HaveOccurred())

	By("reconcile 2: validate + start migration")
	_, err = r.Reconcile(ctx, reconcile.Request{NamespacedName: singletonKey()})
	Expect(err).NotTo(HaveOccurred())

	By("marking migration Job complete")
	markMigrationJobComplete(ctx)

	By("reconcile 3: complete migration + deploy")
	_, err = r.Reconcile(ctx, reconcile.Request{NamespacedName: singletonKey()})
	Expect(err).NotTo(HaveOccurred())

	By("reconcile 4: deploy phase (may need additional cycle)")
	_, err = r.Reconcile(ctx, reconcile.Request{NamespacedName: singletonKey()})
	Expect(err).NotTo(HaveOccurred())

	By("marking all Deployments ready")
	setAllDeploymentsReady(ctx)

	By("reconcile 5: Running phase")
	_, err = r.Reconcile(ctx, reconcile.Request{NamespacedName: singletonKey()})
	Expect(err).NotTo(HaveOccurred())

	return r
}

// cleanupNamespacedResources removes operator-managed namespaced resources
// that envtest's lack of GC won't handle via owner references.
func cleanupNamespacedResources(ctx context.Context) {
	propagation := metav1.DeletePropagationBackground
	// Production audit HMAC objects intentionally carry deletion-protection
	// finalizers. Test teardown explicitly removes those guards; production
	// reconciliation never does so automatically.
	for _, object := range []client.Object{
		&corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: resources.DataStorageAuditHashKeySecretName, Namespace: testNamespace}},
		&corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: resources.DataStorageAuditHashKeyStateConfigMapName, Namespace: testNamespace}},
	} {
		live := object.DeepCopyObject().(client.Object)
		if err := k8sClient.Get(ctx, client.ObjectKeyFromObject(object), live); err != nil {
			continue
		}
		if len(live.GetFinalizers()) == 0 {
			continue
		}
		live.SetFinalizers(nil)
		_ = k8sClient.Update(ctx, live)
	}

	// Migration Job
	job := &batchv1.Job{}
	if err := k8sClient.Get(ctx, types.NamespacedName{Name: "kubernaut-db-migration", Namespace: testNamespace}, job); err == nil {
		_ = k8sClient.Delete(ctx, job, &client.DeleteOptions{PropagationPolicy: &propagation})
	}

	// Deployments
	depList := &appsv1.DeploymentList{}
	_ = k8sClient.List(ctx, depList, client.InNamespace(testNamespace), client.MatchingLabels{"app.kubernetes.io/managed-by": "kubernaut-operator"})
	for i := range depList.Items {
		_ = k8sClient.Delete(ctx, &depList.Items[i], &client.DeleteOptions{PropagationPolicy: &propagation})
	}

	// HPAs are not included in the operator-managed label sweep because the
	// lifecycle specs also exercise preservation of foreign HPAs.
	hpaList := &autoscalingv2.HorizontalPodAutoscalerList{}
	_ = k8sClient.List(ctx, hpaList, client.InNamespace(testNamespace))
	for i := range hpaList.Items {
		_ = k8sClient.Delete(ctx, &hpaList.Items[i])
	}

	// ConfigMaps
	cmList := &corev1.ConfigMapList{}
	_ = k8sClient.List(ctx, cmList, client.InNamespace(testNamespace), client.MatchingLabels{"app.kubernetes.io/managed-by": "kubernaut-operator"})
	for i := range cmList.Items {
		_ = k8sClient.Delete(ctx, &cmList.Items[i])
	}

	// Secrets (operator-managed, not BYO)
	secretList := &corev1.SecretList{}
	_ = k8sClient.List(ctx, secretList, client.InNamespace(testNamespace), client.MatchingLabels{"app.kubernetes.io/managed-by": "kubernaut-operator"})
	for i := range secretList.Items {
		_ = k8sClient.Delete(ctx, &secretList.Items[i])
	}
	// External TLS fixtures are deliberately unlabeled and therefore outside
	// the operator-managed sweep above. Remove the fixed fixture names between
	// specs so one lifecycle journey cannot contaminate the next one.
	for _, name := range []string{
		"kubernaut-internal-ca", "kubernaut-interservice-ca-secret",
		resources.GatewayTLSSecretName, resources.DataStorageTLSSecretName,
		resources.KubernautAgentTLSSecretName, resources.APIFrontendTLSSecretName,
		resources.FleetMetadataCacheTLSSecretName, "authwebhook-tls",
		"datastorage-signing-cert", "customer-signing", "telemetry-ca", "telemetry-client",
		// #647: unlabeled ACM source fixtures, named directly by specs in
		// fleetmetadatacache_test.go — same contamination hazard the list
		// exists for.
		"acm-search-token", "acm-source-ca", "missing-acm-source-token",
	} {
		secret := &corev1.Secret{}
		if err := k8sClient.Get(ctx, client.ObjectKey{Namespace: testNamespace, Name: name}, secret); err == nil {
			_ = k8sClient.Delete(ctx, secret)
		}
	}
	for _, name := range []string{resources.InterServiceCAConfigMapName, resources.TrustBundleConfigMapName} {
		configMap := &corev1.ConfigMap{}
		if err := k8sClient.Get(ctx, client.ObjectKey{Namespace: testNamespace, Name: name}, configMap); err == nil {
			_ = k8sClient.Delete(ctx, configMap)
		}
	}

	// ServiceAccounts
	saList := &corev1.ServiceAccountList{}
	_ = k8sClient.List(ctx, saList, client.InNamespace(testNamespace), client.MatchingLabels{"app.kubernetes.io/managed-by": "kubernaut-operator"})
	for i := range saList.Items {
		_ = k8sClient.Delete(ctx, &saList.Items[i])
	}

	// Services
	svcList := &corev1.ServiceList{}
	_ = k8sClient.List(ctx, svcList, client.InNamespace(testNamespace), client.MatchingLabels{"app.kubernetes.io/managed-by": "kubernaut-operator"})
	for i := range svcList.Items {
		_ = k8sClient.Delete(ctx, &svcList.Items[i])
	}

	// Roles and RoleBindings
	roleList := &rbacv1.RoleList{}
	_ = k8sClient.List(ctx, roleList, client.InNamespace(testNamespace), client.MatchingLabels{"app.kubernetes.io/managed-by": "kubernaut-operator"})
	for i := range roleList.Items {
		_ = k8sClient.Delete(ctx, &roleList.Items[i])
	}
	rbList := &rbacv1.RoleBindingList{}
	_ = k8sClient.List(ctx, rbList, client.InNamespace(testNamespace), client.MatchingLabels{"app.kubernetes.io/managed-by": "kubernaut-operator"})
	for i := range rbList.Items {
		_ = k8sClient.Delete(ctx, &rbList.Items[i])
	}
}

func cleanupTLSFixtureResources(ctx context.Context) {
	if os.Getenv("KUBERNAUT_CONTROLLER_TEST_TIER") == controllerUnitTier || k8sClient == nil {
		return
	}
	for _, name := range []string{
		"kubernaut-internal-ca", "kubernaut-interservice-ca-secret",
		resources.GatewayTLSSecretName, resources.DataStorageTLSSecretName,
		resources.KubernautAgentTLSSecretName, resources.APIFrontendTLSSecretName,
		resources.FleetMetadataCacheTLSSecretName, "authwebhook-tls",
		"datastorage-signing-cert", "customer-signing", "telemetry-ca", "telemetry-client",
	} {
		secret := &corev1.Secret{}
		if err := k8sClient.Get(ctx, client.ObjectKey{Namespace: testNamespace, Name: name}, secret); err == nil {
			_ = k8sClient.Delete(ctx, secret)
		}
	}
	for _, name := range []string{resources.InterServiceCAConfigMapName, resources.TrustBundleConfigMapName} {
		configMap := &corev1.ConfigMap{}
		if err := k8sClient.Get(ctx, client.ObjectKey{Namespace: testNamespace, Name: name}, configMap); err == nil {
			_ = k8sClient.Delete(ctx, configMap)
		}
	}
	for _, object := range []client.Object{
		&admissionregistrationv1.MutatingWebhookConfiguration{ObjectMeta: metav1.ObjectMeta{Name: testNamespace + "-authwebhook-mutating"}},
		&admissionregistrationv1.ValidatingWebhookConfiguration{ObjectMeta: metav1.ObjectMeta{Name: testNamespace + "-authwebhook-validating"}},
	} {
		_ = k8sClient.Delete(ctx, object)
	}
}

// stripWorkflowNamespaceCreatedByAnnotation removes the created-by annotation so the finalizer
// skips namespace deletion, keeping envtest healthy. envtest lacks a namespace
// controller, so deleting a namespace puts it into Terminating forever.
func stripWorkflowNamespaceCreatedByAnnotation(ctx context.Context) {
	ns := &corev1.Namespace{}
	wfNsName := resources.DefaultWorkflowNamespace
	if err := k8sClient.Get(ctx, types.NamespacedName{Name: wfNsName}, ns); err == nil {
		delete(ns.Annotations, resources.AnnotationCreatedBy)
		Expect(k8sClient.Update(ctx, ns)).To(Succeed())
	}
}

// cleanupClusterScoped removes all operator-managed cluster-scoped resources.
// Note: we intentionally skip deleting the workflow namespace because envtest
// lacks a namespace controller and namespace deletion leaves the namespace stuck
// in Terminating, blocking subsequent tests from creating resources in it.
func cleanupClusterScoped(ctx context.Context) {
	crList := &rbacv1.ClusterRoleList{}
	_ = k8sClient.List(ctx, crList, client.MatchingLabels{"app.kubernetes.io/managed-by": "kubernaut-operator"})
	for i := range crList.Items {
		_ = k8sClient.Delete(ctx, &crList.Items[i])
	}
	crbList := &rbacv1.ClusterRoleBindingList{}
	_ = k8sClient.List(ctx, crbList, client.MatchingLabels{"app.kubernetes.io/managed-by": "kubernaut-operator"})
	for i := range crbList.Items {
		_ = k8sClient.Delete(ctx, &crbList.Items[i])
	}

	// Clean up resources *inside* the workflow namespace without deleting the namespace itself.
	wfNsName := resources.DefaultWorkflowNamespace
	wfSAList := &corev1.ServiceAccountList{}
	_ = k8sClient.List(ctx, wfSAList, client.InNamespace(wfNsName), client.MatchingLabels{"app.kubernetes.io/managed-by": "kubernaut-operator"})
	for i := range wfSAList.Items {
		_ = k8sClient.Delete(ctx, &wfSAList.Items[i])
	}
	wfRoleList := &rbacv1.RoleList{}
	_ = k8sClient.List(ctx, wfRoleList, client.InNamespace(wfNsName), client.MatchingLabels{"app.kubernetes.io/managed-by": "kubernaut-operator"})
	for i := range wfRoleList.Items {
		_ = k8sClient.Delete(ctx, &wfRoleList.Items[i])
	}
	wfRBList := &rbacv1.RoleBindingList{}
	_ = k8sClient.List(ctx, wfRBList, client.InNamespace(wfNsName), client.MatchingLabels{"app.kubernetes.io/managed-by": "kubernaut-operator"})
	for i := range wfRBList.Items {
		_ = k8sClient.Delete(ctx, &wfRBList.Items[i])
	}
}

var _ = Describe("Kubernaut Lifecycle", func() {

	ctx := context.Background()

	AfterEach(func() {
		cleanupNamespacedResources(ctx)
		deleteCRIfExists(ctx)
		deleteBYOSecrets(ctx)
		cleanupClusterScoped(ctx)
	})

	// ======================================================================
	// 1. Phase Progression
	// ======================================================================

	Context("Phase Progression", func() {
		It("IT-EXP-565-RECONCILE-001 [SC-7, CM-6, SI-4; SOC2 CC7.2; ASVS v5.0.0-V16.5.2]: reaches Running with internal Services and no operator-managed external exposure", func() {
			createBYOSecrets(ctx)
			Expect(k8sClient.Create(ctx, newMinimalCR())).To(Succeed())
			reconcileToRunning(ctx)

			service := &corev1.Service{}
			Expect(k8sClient.Get(ctx, types.NamespacedName{Name: "gateway-service", Namespace: testNamespace}, service)).To(Succeed())
			Expect(service.Spec.Type).To(Equal(corev1.ServiceTypeClusterIP))

			ingresses := &networkingv1.IngressList{}
			Expect(k8sClient.List(ctx, ingresses, client.InNamespace(testNamespace))).To(Succeed())
			Expect(ingresses.Items).To(BeEmpty(), "the operator must not create external Ingress resources")

			kn := &kubernautv1alpha2.Kubernaut{}
			Expect(k8sClient.Get(ctx, singletonKey(), kn)).To(Succeed())
			Expect(findCondition(kn.Status.Conditions, "RouteReady")).To(BeNil())
			Expect(findCondition(kn.Status.Conditions, kubernautv1alpha2.ConditionExposureReady).Reason).To(Equal(ReasonExposureInternal))
		})

		It("IT-TLS-GAP-003 [SC-8, SC-17, SI-4; SOC2 CC6, CC7, A1; ASVS v5.0.0-V12.1.3, v5.0.0-V13.2.1, v5.0.0-V16.5.2] deploys generic TLS and webhook resources without OpenShift annotations", func() {
			createBYOSecrets(ctx)
			cr := newMinimalCR()
			cr.Spec.TLS = kubernautv1alpha2.TLSConfigSpec{
				Mode: kubernautv1alpha2.TLSModeManual,
				Manual: &kubernautv1alpha2.ManualTLSConfig{
					InternalCASecretName:  "kubernaut-internal-ca",
					ServiceTLSSecretNames: certManagerServiceTLSSecretNames(),
				},
			}
			runtimeSecrets, err := testRuntimeTLSSecrets(cr, nil, time.Now().Add(-time.Hour))
			Expect(err).NotTo(HaveOccurred())
			for _, secret := range runtimeSecrets {
				Expect(k8sClient.Create(ctx, secret)).To(Succeed())
				DeferCleanup(func() {
					deleteErr := k8sClient.Delete(context.Background(), secret)
					Expect(deleteErr == nil || errors.IsNotFound(deleteErr)).To(BeTrue())
				})
			}
			mutating := resources.MutatingWebhookConfigurationWithCABundle(cr, runtimeSecrets[0].Data["ca.crt"])
			for index := range mutating.Webhooks {
				mutating.Webhooks[index].Rules[0].APIVersions = []string{"v1alpha2"}
			}
			for _, webhook := range []client.Object{
				mutating,
				resources.ValidatingWebhookConfigurationWithCABundle(cr, runtimeSecrets[0].Data["ca.crt"]),
			} {
				Expect(k8sClient.Create(ctx, webhook)).To(Succeed())
			}
			Expect(k8sClient.Create(ctx, cr)).To(Succeed())

			reconcileToDeployPhase(ctx)

			ca := &corev1.Secret{}
			Expect(k8sClient.Get(ctx, types.NamespacedName{Name: "kubernaut-internal-ca", Namespace: testNamespace}, ca)).To(Succeed())
			Expect(ca.Data["ca.crt"]).NotTo(BeEmpty())

			service := &corev1.Service{}
			Expect(k8sClient.Get(ctx, types.NamespacedName{Name: "gateway-service", Namespace: testNamespace}, service)).To(Succeed())
			Expect(service.Annotations).NotTo(HaveKey(resources.OCPServingCertAnnotation))

			mwc := &admissionregistrationv1.MutatingWebhookConfiguration{}
			Expect(k8sClient.Get(ctx, types.NamespacedName{Name: testNamespace + "-authwebhook-mutating", Namespace: ""}, mwc)).To(Succeed())
			Expect(mwc.Annotations).NotTo(HaveKey(resources.OCPServiceCAInjectAnnotation))
			Expect(mwc.Webhooks).To(HaveLen(3))
			for index, webhook := range mwc.Webhooks {
				Expect(webhook.ClientConfig.CABundle).To(Equal(ca.Data["ca.crt"]), "webhook[%d] CA bundle", index)
				Expect(webhook.Rules).To(HaveLen(1), "webhook[%d] rules", index)
				Expect(webhook.Rules[0].APIVersions).To(Equal([]string{"v1alpha1"}), "webhook[%d] API version", index)
			}

			kn := &kubernautv1alpha2.Kubernaut{}
			Expect(k8sClient.Get(ctx, singletonKey(), kn)).To(Succeed())
			Expect(findCondition(kn.Status.Conditions, kubernautv1alpha2.ConditionTLSReady).Status).To(Equal(metav1.ConditionTrue))
			Expect(findCondition(kn.Status.Conditions, kubernautv1alpha2.ConditionExposureReady).Status).To(Equal(metav1.ConditionTrue))
		})

		It("should transition from Validating through Migrating to Deploying", func() {
			createBYOSecrets(ctx)
			Expect(k8sClient.Create(ctx, newMinimalCR())).To(Succeed())

			r := newReconciler()

			By("first reconcile: adds finalizer")
			_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: singletonKey()})
			Expect(err).NotTo(HaveOccurred())

			By("second reconcile: validates + starts migration")
			_, err = r.Reconcile(ctx, reconcile.Request{NamespacedName: singletonKey()})
			Expect(err).NotTo(HaveOccurred())

			kn := &kubernautv1alpha2.Kubernaut{}
			Expect(k8sClient.Get(ctx, singletonKey(), kn)).To(Succeed())

			cond := findCondition(kn.Status.Conditions, kubernautv1alpha2.ConditionBYOValidated)
			Expect(cond).NotTo(BeNil())
			Expect(cond.Status).To(Equal(metav1.ConditionTrue))

			By("marking migration Job complete")
			markMigrationJobComplete(ctx)

			By("third reconcile: migration done + deploy starts")
			_, err = r.Reconcile(ctx, reconcile.Request{NamespacedName: singletonKey()})
			Expect(err).NotTo(HaveOccurred())

			Expect(k8sClient.Get(ctx, singletonKey(), kn)).To(Succeed())
			migCond := findCondition(kn.Status.Conditions, kubernautv1alpha2.ConditionMigrationComplete)
			Expect(migCond).NotTo(BeNil())
			Expect(migCond.Status).To(Equal(metav1.ConditionTrue))
		})

		It("should reach Running phase when all Deployments are ready", func() {
			createBYOSecrets(ctx)
			Expect(k8sClient.Create(ctx, newMinimalCR())).To(Succeed())

			reconcileToRunning(ctx)

			kn := &kubernautv1alpha2.Kubernaut{}
			Expect(k8sClient.Get(ctx, singletonKey(), kn)).To(Succeed())
			Expect(kn.Status.Phase).To(Equal(kubernautv1alpha2.PhaseRunning))

			deployCond := findCondition(kn.Status.Conditions, kubernautv1alpha2.ConditionServicesDeployed)
			Expect(deployCond).NotTo(BeNil())
			Expect(deployCond.Status).To(Equal(metav1.ConditionTrue))
		})

		It("should set per-service status for all 11 components", func() {
			createBYOSecrets(ctx)
			Expect(k8sClient.Create(ctx, newMinimalCR())).To(Succeed())
			reconcileToRunning(ctx)

			kn := &kubernautv1alpha2.Kubernaut{}
			Expect(k8sClient.Get(ctx, singletonKey(), kn)).To(Succeed())
			Expect(kn.Status.Services).To(HaveLen(11))

			for _, svc := range kn.Status.Services {
				Expect(svc.Ready).To(BeTrue(), "service %q should be ready", svc.Name)
				Expect(svc.ReadyReplicas).To(BeNumerically(">=", int32(1)))
			}
		})

		It("should requeue after 60s when Running", func() {
			createBYOSecrets(ctx)
			Expect(k8sClient.Create(ctx, newMinimalCR())).To(Succeed())
			r := reconcileToRunning(ctx)

			result, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: singletonKey()})
			Expect(err).NotTo(HaveOccurred())
			Expect(result.RequeueAfter).To(BeNumerically("==", 60_000_000_000),
				"should requeue after 60s when healthy")
		})
	})

	// ======================================================================
	// 2. Degraded State
	// ======================================================================

	Context("Degraded State", func() {
		It("should report Degraded when a Deployment has insufficient replicas", func() {
			createBYOSecrets(ctx)
			Expect(k8sClient.Create(ctx, newMinimalCR())).To(Succeed())
			r := reconcileToDeployPhase(ctx)

			By("marking all except gateway as ready")
			kn := &kubernautv1alpha2.Kubernaut{}
			Expect(k8sClient.Get(ctx, singletonKey(), kn)).To(Succeed())
			for _, c := range resources.ActiveComponents(kn, fetchKnV2(ctx)) {
				if c != resources.ComponentGateway {
					setDeploymentReady(ctx, resources.DeploymentName(c))
				}
			}

			By("reconciling to check readiness")
			result, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: singletonKey()})
			Expect(err).NotTo(HaveOccurred())
			Expect(result.RequeueAfter).To(BeNumerically("==", 15_000_000_000),
				"should requeue after 15s when degraded")

			Expect(k8sClient.Get(ctx, singletonKey(), kn)).To(Succeed())
			Expect(kn.Status.Phase).To(Equal(kubernautv1alpha2.PhaseDegraded))

			for _, svc := range kn.Status.Services {
				if svc.Name == resources.ComponentGateway {
					Expect(svc.Ready).To(BeFalse())
				}
			}
		})

		It("should recover from Degraded to Running when Deployments become ready", func() {
			createBYOSecrets(ctx)
			Expect(k8sClient.Create(ctx, newMinimalCR())).To(Succeed())
			r := reconcileToDeployPhase(ctx)

			By("driving to degraded")
			kn := &kubernautv1alpha2.Kubernaut{}
			Expect(k8sClient.Get(ctx, singletonKey(), kn)).To(Succeed())
			for _, c := range resources.ActiveComponents(kn, fetchKnV2(ctx)) {
				if c != resources.ComponentGateway {
					setDeploymentReady(ctx, resources.DeploymentName(c))
				}
			}
			_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: singletonKey()})
			Expect(err).NotTo(HaveOccurred())

			Expect(k8sClient.Get(ctx, singletonKey(), kn)).To(Succeed())
			Expect(kn.Status.Phase).To(Equal(kubernautv1alpha2.PhaseDegraded))

			By("marking the gateway as ready")
			setDeploymentReady(ctx, "gateway")

			By("reconciling - should recover to Running")
			_, err = r.Reconcile(ctx, reconcile.Request{NamespacedName: singletonKey()})
			Expect(err).NotTo(HaveOccurred())

			Expect(k8sClient.Get(ctx, singletonKey(), kn)).To(Succeed())
			Expect(kn.Status.Phase).To(Equal(kubernautv1alpha2.PhaseRunning))
		})
	})

	// ======================================================================
	// 3. Migration Job Lifecycle
	// ======================================================================

	Context("Migration Job Lifecycle", func() {
		It("should wait for migration Job to complete with requeue", func() {
			createBYOSecrets(ctx)
			Expect(k8sClient.Create(ctx, newMinimalCR())).To(Succeed())

			r := newReconciler()
			_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: singletonKey()})
			Expect(err).NotTo(HaveOccurred())

			By("reconciling after validate - Job created, not complete yet")
			result, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: singletonKey()})
			Expect(err).NotTo(HaveOccurred())
			Expect(result.RequeueAfter).To(BeNumerically("==", 10_000_000_000),
				"should requeue after 10s while migration is in progress")

			kn := &kubernautv1alpha2.Kubernaut{}
			Expect(k8sClient.Get(ctx, singletonKey(), kn)).To(Succeed())
			Expect(kn.Status.Phase).To(Equal(kubernautv1alpha2.PhaseMigrating))

			migCond := findCondition(kn.Status.Conditions, kubernautv1alpha2.ConditionMigrationComplete)
			Expect(migCond).NotTo(BeNil())
			Expect(migCond.Reason).To(Equal("MigrationInProgress"))
		})

		It("should delete a failed Job and requeue for retry", func() {
			createBYOSecrets(ctx)
			Expect(k8sClient.Create(ctx, newMinimalCR())).To(Succeed())

			r := newReconciler()
			_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: singletonKey()})
			Expect(err).NotTo(HaveOccurred())
			_, err = r.Reconcile(ctx, reconcile.Request{NamespacedName: singletonKey()})
			Expect(err).NotTo(HaveOccurred())

			By("marking Job as failed")
			markMigrationJobFailed(ctx)

			By("reconciling - should detect failure and delete Job")
			result, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: singletonKey()})
			Expect(err).NotTo(HaveOccurred())
			Expect(result.RequeueAfter).To(BeNumerically(">", 0))

			kn := &kubernautv1alpha2.Kubernaut{}
			Expect(k8sClient.Get(ctx, singletonKey(), kn)).To(Succeed())

			migCond := findCondition(kn.Status.Conditions, kubernautv1alpha2.ConditionMigrationComplete)
			Expect(migCond).NotTo(BeNil())
			Expect(migCond.Reason).To(Equal("MigrationFailed"))
		})

		It("should not duplicate the Job if it already exists", func() {
			createBYOSecrets(ctx)
			Expect(k8sClient.Create(ctx, newMinimalCR())).To(Succeed())

			r := newReconciler()
			_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: singletonKey()})
			Expect(err).NotTo(HaveOccurred())
			_, err = r.Reconcile(ctx, reconcile.Request{NamespacedName: singletonKey()})
			Expect(err).NotTo(HaveOccurred())

			By("getting the existing Job UID")
			job := &batchv1.Job{}
			key := types.NamespacedName{Name: "kubernaut-db-migration", Namespace: testNamespace}
			Expect(k8sClient.Get(ctx, key, job)).To(Succeed())
			origUID := job.UID

			By("reconciling again - Job should not be recreated")
			_, err = r.Reconcile(ctx, reconcile.Request{NamespacedName: singletonKey()})
			Expect(err).NotTo(HaveOccurred())

			Expect(k8sClient.Get(ctx, key, job)).To(Succeed())
			Expect(job.UID).To(Equal(origUID), "Job should not be recreated")
		})

		It("should skip migration when a completed Job with matching spec-hash exists", func() {
			createBYOSecrets(ctx)
			Expect(k8sClient.Create(ctx, newMinimalCR())).To(Succeed())
			r := reconcileToRunning(ctx)

			By("capturing the completed Job UID and resourceVersion")
			job := &batchv1.Job{}
			key := types.NamespacedName{Name: "kubernaut-db-migration", Namespace: testNamespace}
			Expect(k8sClient.Get(ctx, key, job)).To(Succeed())
			origUID := job.UID
			origRV := job.ResourceVersion

			Expect(job.Annotations).To(HaveKey(resources.AnnotationSpecHash),
				"completed Job should carry a spec-hash annotation")

			By("reconciling again (simulates operator restart)")
			_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: singletonKey()})
			Expect(err).NotTo(HaveOccurred())

			By("verifying the Job was not deleted/recreated")
			Expect(k8sClient.Get(ctx, key, job)).To(Succeed())
			Expect(job.UID).To(Equal(origUID), "Job UID should be unchanged")
			Expect(job.ResourceVersion).To(Equal(origRV), "Job should not have been updated")
		})
	})

	// ======================================================================
	// 4. Feature Toggle Conditional Resources
	// ======================================================================

	Context("Feature Toggle Conditional Resources", func() {
		// #372: IT-CL-01 and IT-CL-03 below both create a Secret literally
		// named "console-oidc" in testNamespace, but neither the suite's
		// AfterEach (deleteBYOSecrets only knew about pgSecretName/
		// vkSecretName) nor cleanupNamespacedResources (scoped to
		// app.kubernetes.io/managed-by: kubernaut-operator; console-oidc is
		// user-supplied/BYO, not operator-managed) ever removed it. That's
		// latent today only because Ginkgo's default (non
		// -ginkgo.randomize-all) run preserves in-file spec order, but it
		// would surface as "secrets \"console-oidc\" already exists" the
		// moment these two specs ran back-to-back with IT-CL-01 second under
		// full spec randomization. This proves deleteBYOSecrets now covers
		// it, independent of suite-wide run order.
		It("#372: deleteBYOSecrets removes a leftover console-oidc BYO secret", func() {
			Expect(k8sClient.Create(ctx, &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{Name: consoleOIDCSecretName, Namespace: testNamespace},
				Data: map[string][]byte{
					"client-id":     []byte("cid"),
					"client-secret": []byte("csec"),
					"cookie-secret": []byte("cook"),
				},
			})).To(Succeed())

			deleteBYOSecrets(ctx)

			err := k8sClient.Get(ctx, types.NamespacedName{Name: consoleOIDCSecretName, Namespace: testNamespace}, &corev1.Secret{})
			Expect(errors.IsNotFound(err)).To(BeTrue(), "deleteBYOSecrets should remove the console-oidc BYO secret so later specs don't collide with it")
		})

		It("should create monitoring RBAC when monitoring is enabled (default)", func() {
			createBYOSecrets(ctx)
			Expect(k8sClient.Create(ctx, newMinimalCR())).To(Succeed())
			reconcileToRunning(ctx)

			crList := &rbacv1.ClusterRoleList{}
			Expect(k8sClient.List(ctx, crList, client.MatchingLabels{
				"app.kubernetes.io/managed-by": "kubernaut-operator",
			})).To(Succeed())

			names := make(map[string]bool)
			for _, cr := range crList.Items {
				names[cr.Name] = true
			}
			Expect(names).To(HaveKey(testNamespace+"-alertmanager-view"),
				"monitoring ClusterRole should exist when monitoring is enabled")
			Expect(names).To(HaveKey(testNamespace + "-gateway-signal-source"))
		})

		// NOTE (#273): "should delete monitoring RBAC and service-CA CMs when
		// monitoring is disabled" was removed here. As of v1.6, spec.monitoring
		// is removed from the v1alpha2 CRD entirely --
		// there is no field left to disable, monitoring integration is always
		// reconciled, and the pruneStaleMonitoringRBAC toggle-cleanup path it
		// exercised was deleted along with the field. See MON-001/MON-002 in
		// kubernaut_controller_test.go for coverage that monitoring RBAC/
		// NetworkPolicy/severityTriage are always provisioned.

		It("should create AWX RBAC when ansible is enabled", func() {
			createBYOSecrets(ctx)
			cr := newMinimalCR()
			cr.Spec.WorkflowExecution.Ansible.Enabled = true
			cr.Spec.WorkflowExecution.Ansible.APIURL = testAwxAPIURL
			Expect(k8sClient.Create(ctx, cr)).To(Succeed())
			reconcileToRunning(ctx)

			awxCR := &rbacv1.ClusterRole{}
			Expect(k8sClient.Get(ctx, types.NamespacedName{Name: testNamespace + "-workflowexecution-awx"}, awxCR)).To(Succeed())
		})

		It("should delete AWX RBAC when ansible is disabled", func() {
			createBYOSecrets(ctx)
			cr := newMinimalCR()
			cr.Spec.WorkflowExecution.Ansible.Enabled = true
			cr.Spec.WorkflowExecution.Ansible.APIURL = testAwxAPIURL
			Expect(k8sClient.Create(ctx, cr)).To(Succeed())
			r := reconcileToRunning(ctx)

			By("disabling ansible")
			kn := &kubernautv1alpha2.Kubernaut{}
			Expect(k8sClient.Get(ctx, singletonKey(), kn)).To(Succeed())
			kn.Spec.WorkflowExecution.Ansible.Enabled = false
			Expect(k8sClient.Update(ctx, kn)).To(Succeed())

			_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: singletonKey()})
			Expect(err).NotTo(HaveOccurred())

			awxCR := &rbacv1.ClusterRole{}
			err = k8sClient.Get(ctx, types.NamespacedName{Name: testNamespace + "-workflowexecution-awx"}, awxCR)
			Expect(errors.IsNotFound(err)).To(BeTrue(), "AWX ClusterRole should be deleted")
		})

		It("should not generate LLM runtime ConfigMap when runtimeConfigMapName is set", func() {
			cm, err := resources.KubernautAgentLLMRuntimeConfigMap(newMinimalCR())
			Expect(err).NotTo(HaveOccurred())
			Expect(cm).NotTo(BeNil(), "should generate default LLM runtime ConfigMap")

			crWithExternal := newMinimalCR()
			crWithExternal.Spec.KubernautAgent.RuntimeConfigMapName = "user-managed-llm-runtime"
			cm, err = resources.KubernautAgentLLMRuntimeConfigMap(crWithExternal)
			Expect(err).NotTo(HaveOccurred())
			Expect(cm).To(BeNil(), "should not generate LLM runtime ConfigMap when user provides one")
		})

		It("IT-CN-476-001 [CM-3, CM-6, SI-10, CC8.1]: console enabled creates a default-off runtime configuration", func() {
			createBYOSecrets(ctx)
			cr := newMinimalCR()
			t := true
			cr.Spec.Console.Enabled = &t
			cr.Spec.Console.Auth.SecretName = consoleOIDCSecretName
			cr.Spec.Console.Auth.RedirectURL = testConsoleRedirectURL
			Expect(k8sClient.Create(ctx, &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{Name: consoleOIDCSecretName, Namespace: testNamespace},
				Data: map[string][]byte{
					"client-id":     []byte("cid"),
					"client-secret": []byte("csec"),
					"cookie-secret": []byte("cook"),
				},
			})).To(Succeed())
			Expect(k8sClient.Create(ctx, cr)).To(Succeed())
			reconcileToRunning(ctx)

			dep := &appsv1.Deployment{}
			Expect(k8sClient.Get(ctx, types.NamespacedName{
				Name: string(resources.ComponentConsole), Namespace: testNamespace,
			}, dep)).To(Succeed())
			Expect(dep.Spec.Template.Spec.Containers).To(HaveLen(2))

			svc := &corev1.Service{}
			Expect(k8sClient.Get(ctx, types.NamespacedName{
				Name: string(resources.ComponentConsole), Namespace: testNamespace,
			}, svc)).To(Succeed())

			cm := &corev1.ConfigMap{}
			Expect(k8sClient.Get(ctx, types.NamespacedName{
				Name: string(resources.ComponentConsole) + "-nginx", Namespace: testNamespace,
			}, cm)).To(Succeed())
			Expect(cm.Data).To(HaveKey("server.conf"))
			Expect(cm.Data["server.conf"]).To(ContainSubstring(
				"window.__KUBERNAUT_CONFIG__ = { enableRawThinking: false, deploymentMode: 'local' };"),
				"the reconciled Console runtime configuration must hide raw thinking by default and serve local mode when fleet federation is disabled")

			oauth2Config := &corev1.ConfigMap{}
			Expect(k8sClient.Get(ctx, types.NamespacedName{
				Name: string(resources.ComponentConsole) + "-oauth2-proxy", Namespace: testNamespace,
			}, oauth2Config)).To(Succeed())
			Expect(oauth2Config.Data).To(HaveKey("oauth2-proxy.yaml"))
			Expect(oauth2Config.Data["oauth2-proxy.yaml"]).To(ContainSubstring("additionalClaims:"))
			Expect(oauth2Config.Data["oauth2-proxy.yaml"]).To(ContainSubstring("X-Forwarded-Access-Token"))
		})

		It("IT-CN-702-001 [CM-6, AC-3, CC6.6]: fleet-enabled reconciliation serves fleet mode in the console runtime configuration", func() {
			createBYOSecrets(ctx)
			cr := newMinimalCR()
			cr.Spec.Console.Enabled = ptr.To(true)
			cr.Spec.Console.Auth.SecretName = consoleOIDCSecretName
			cr.Spec.Console.Auth.RedirectURL = testConsoleRedirectURL
			Expect(k8sClient.Create(ctx, &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{Name: consoleOIDCSecretName, Namespace: testNamespace},
				Data: map[string][]byte{
					"client-id": []byte("cid"), "client-secret": []byte("csec"), "cookie-secret": []byte("cook"),
				},
			})).To(Succeed())
			Expect(k8sClient.Create(ctx, cr)).To(Succeed())
			enableFleetMetadataCacheWithFleet(ctx, defaultFMCFleetSpec())
			reconcileToDeployPhase(ctx)

			cm := &corev1.ConfigMap{}
			Expect(k8sClient.Get(ctx, types.NamespacedName{
				Name: string(resources.ComponentConsole) + "-nginx", Namespace: testNamespace,
			}, cm)).To(Succeed())
			Expect(cm.Data).To(HaveKey("server.conf"))
			Expect(cm.Data["server.conf"]).To(ContainSubstring(
				"window.__KUBERNAUT_CONFIG__ = { enableRawThinking: false, deploymentMode: 'fleet' };"),
				"the reconcile loop must derive the console deployment mode from spec.fleet.enabled, not just in unit-level builder construction")
		})

		It("IT-CN-476-002 [CM-3, CM-6, SI-10, CC8.1]: raw-thinking changes roll the Console pod", func() {
			createBYOSecrets(ctx)
			cr := newMinimalCR()
			cr.Spec.Console.Enabled = ptr.To(true)
			cr.Spec.Console.Auth.SecretName = consoleOIDCSecretName
			cr.Spec.Console.Auth.RedirectURL = testConsoleRedirectURL
			Expect(k8sClient.Create(ctx, &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{Name: consoleOIDCSecretName, Namespace: testNamespace},
				Data: map[string][]byte{
					"client-id": []byte("cid"), "client-secret": []byte("csec"), "cookie-secret": []byte("cook"),
				},
			})).To(Succeed())
			Expect(k8sClient.Create(ctx, cr)).To(Succeed())
			r := reconcileToRunning(ctx)

			deployment := &appsv1.Deployment{}
			deploymentKey := types.NamespacedName{Name: string(resources.ComponentConsole), Namespace: testNamespace}
			Expect(k8sClient.Get(ctx, deploymentKey, deployment)).To(Succeed())
			initialHash := deployment.Spec.Template.Annotations[resources.AnnotationConfigMapHash]
			Expect(initialHash).NotTo(BeEmpty(), "Console Deployment must carry the nginx ConfigMap hash")

			By("enabling raw thinking explicitly")
			Expect(k8sClient.Get(ctx, singletonKey(), cr)).To(Succeed())
			cr.Spec.Console.EnableRawThinking = ptr.To(true)
			Expect(k8sClient.Update(ctx, cr)).To(Succeed())
			_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: singletonKey()})
			Expect(err).NotTo(HaveOccurred())

			updatedHash := ""
			Eventually(func() string {
				Expect(k8sClient.Get(ctx, deploymentKey, deployment)).To(Succeed())
				updatedHash = deployment.Spec.Template.Annotations[resources.AnnotationConfigMapHash]
				return updatedHash
			}, timeout, interval).ShouldNot(Equal(initialHash), "enabling raw thinking must roll the Console pod")

			By("disabling raw thinking again")
			Expect(k8sClient.Get(ctx, singletonKey(), cr)).To(Succeed())
			cr.Spec.Console.EnableRawThinking = ptr.To(false)
			Expect(k8sClient.Update(ctx, cr)).To(Succeed())
			_, err = r.Reconcile(ctx, reconcile.Request{NamespacedName: singletonKey()})
			Expect(err).NotTo(HaveOccurred())

			Eventually(func() string {
				Expect(k8sClient.Get(ctx, deploymentKey, deployment)).To(Succeed())
				return deployment.Spec.Template.Annotations[resources.AnnotationConfigMapHash]
			}, timeout, interval).ShouldNot(Equal(updatedHash), "disabling raw thinking must roll the Console pod again")
		})

		It("IT-CN-638-001 [CM-3, AC-3, AC-6, CC6.1/CC6.3; ASVS V4.1.1/V4.2.1]: console API location is reconciled and restored on drift (extended by #668: IT-CN-668-001 AF header hygiene; extended by #710: investigation cancellation location)", func() {
			createBYOSecrets(ctx)
			cr := newMinimalCR()
			t := true
			cr.Spec.Console.Enabled = &t
			cr.Spec.Console.Auth.SecretName = consoleOIDCSecretName
			cr.Spec.Console.Auth.RedirectURL = testConsoleRedirectURL
			Expect(k8sClient.Create(ctx, &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{Name: consoleOIDCSecretName, Namespace: testNamespace},
				Data: map[string][]byte{
					"client-id":     []byte("cid"),
					"client-secret": []byte("csec"),
					"cookie-secret": []byte("cook"),
				},
			})).To(Succeed())
			Expect(k8sClient.Create(ctx, cr)).To(Succeed())
			r := reconcileToRunning(ctx)

			cmKey := types.NamespacedName{Name: string(resources.ComponentConsole) + "-nginx", Namespace: testNamespace}
			cm := &corev1.ConfigMap{}
			Expect(k8sClient.Get(ctx, cmKey, cm)).To(Succeed())

			By("routing /api/v1/console/ reads to AF rather than the SPA")
			serverConf := cm.Data["server.conf"]
			Expect(serverConf).To(ContainSubstring("location ^~ /api/v1/console/ {"),
				"the reconciled Console NGINX config must contain the console API location")
			Expect(serverConf).To(ContainSubstring(
				fmt.Sprintf("proxy_pass https://%s.%s.svc:%d;\n", resources.ComponentAPIFrontend, testNamespace, resources.PortHTTPS)),
				"the console API location must proxy to the AF upstream")
			Expect(serverConf).To(ContainSubstring(
				`proxy_set_header Authorization "Bearer $http_x_forwarded_access_token";`),
				"AF authorization must flow from the OAuth2 Proxy-injected access token only")
			Expect(serverConf).To(ContainSubstring("limit_except GET { deny all; }"),
				"the Console read API must be read-only at the proxy boundary")

			By("routing the browser-safe cancellation POST to AF rather than the SPA (#710)")
			// Block-scoped extractor: terminates at the first "\n}\n"; it
			// assumes the location blocks contain no multi-line nested braces
			// (the only inner braces, limit_except GET/POST { deny all; },
			// are single-line). It mirrors nginxLocationBlock in
			// internal/resources/console_test.go (kept local: the helper is
			// unexported there).
			locationBlock := func(marker string) string {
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
			Expect(serverConf).To(ContainSubstring("location ^~ /api/v1/console/investigations/ {"),
				"the reconciled Console NGINX config must contain the investigation cancellation location")
			cancelBlock := locationBlock("location ^~ /api/v1/console/investigations/ {")
			Expect(cancelBlock).NotTo(BeEmpty(), "server.conf must contain a location ^~ /api/v1/console/investigations/ block")
			Expect(cancelBlock).To(ContainSubstring(
				fmt.Sprintf("proxy_pass https://%s.%s.svc:%d;\n", resources.ComponentAPIFrontend, testNamespace, resources.PortHTTPS)),
				"the cancellation location must proxy to the AF upstream")
			Expect(cancelBlock).To(ContainSubstring(
				`proxy_set_header Authorization "Bearer $http_x_forwarded_access_token";`),
				"AF authorization must flow from the OAuth2 Proxy-injected access token only")
			Expect(cancelBlock).To(ContainSubstring("limit_except POST { deny all; }"),
				"the cancellation boundary must be POST-only at the proxy boundary (kubernaut#2370)")
			Expect(cancelBlock).To(ContainSubstring("proxy_read_timeout 30s;"),
				"the cancellation location must carry its bounded read timeout")
			Expect(cancelBlock).NotTo(ContainSubstring("try_files"),
				"the cancellation POST must never fall through to the SPA: a POST to a static file is a 405 and the cancellation is silently lost")

			By("clearing the raw token and forged identity headers toward AF on every proxied location (#668)")
			// Block-scoped: a whole-file ContainSubstring would be vacuous once
			// the console read location carries the same clear.
			for _, marker := range []string{"location /a2a/ {", "location = /mcp {", "location ^~ /api/v1/console/investigations/ {", "location ^~ /api/v1/console/ {"} {
				block := locationBlock(marker)
				Expect(block).NotTo(BeEmpty(), "server.conf must contain a %s block", marker)
				Expect(block).To(ContainSubstring(`proxy_set_header X-Forwarded-Access-Token "";`),
					marker+" must clear the raw access token toward AF")
				Expect(block).To(ContainSubstring(`proxy_set_header X-Forwarded-User "";`),
					marker+" must clear the forgeable X-Forwarded-User toward AF")
				Expect(block).To(ContainSubstring(`proxy_set_header X-Forwarded-Email "";`),
					marker+" must clear the forgeable X-Forwarded-Email toward AF")
				Expect(block).To(ContainSubstring(`proxy_set_header Authorization "Bearer $http_x_forwarded_access_token";`),
					marker+" must keep the trusted-token Authorization rewrite")
			}

			By("clearing the raw token and forged identity headers toward AF on the /.well-known/ proxy location (#679)")
			// /.well-known/ performs no Authorization rewrite (it proxies
			// public discovery documents), so only the hygiene clears apply.
			wellKnownBlock := locationBlock("location /.well-known/ {")
			Expect(wellKnownBlock).NotTo(BeEmpty(), "server.conf must contain a location /.well-known/ block")
			Expect(wellKnownBlock).To(ContainSubstring(`proxy_set_header X-Forwarded-Access-Token "";`),
				"the /.well-known/ location must clear the raw access token toward AF")
			Expect(wellKnownBlock).To(ContainSubstring(`proxy_set_header X-Forwarded-User "";`),
				"the /.well-known/ location must clear the forgeable X-Forwarded-User toward AF")
			Expect(wellKnownBlock).To(ContainSubstring(`proxy_set_header X-Forwarded-Email "";`),
				"the /.well-known/ location must clear the forgeable X-Forwarded-Email toward AF")
			Expect(wellKnownBlock).To(ContainSubstring("proxy_set_header Host $host;"),
				"the /.well-known/ Host forwarding must be unchanged by the hygiene clears")
			Expect(wellKnownBlock).NotTo(ContainSubstring("proxy_set_header Authorization"),
				"the /.well-known/ location must not gain an Authorization rewrite; "+
					"it serves public discovery documents without credential forwarding")

			deployment := &appsv1.Deployment{}
			deploymentKey := types.NamespacedName{Name: string(resources.ComponentConsole), Namespace: testNamespace}
			Expect(k8sClient.Get(ctx, deploymentKey, deployment)).To(Succeed())
			initialHash := deployment.Spec.Template.Annotations[resources.AnnotationConfigMapHash]
			Expect(initialHash).NotTo(BeEmpty(), "Console Deployment must carry the nginx ConfigMap hash")

			By("tampering with the ConfigMap (drift) and re-reconciling")
			tampered := strings.Replace(serverConf, "location ^~ /api/v1/console/ {", "location /api/v1/console/ {", 1)
			tampered = strings.Replace(tampered, "location ^~ /api/v1/console/investigations/ {", "location /api/v1/console/investigations/ {", 1)
			Expect(tampered).NotTo(Equal(serverConf), "tampering must actually change the config")
			cm.Data["server.conf"] = tampered
			Expect(k8sClient.Update(ctx, cm)).To(Succeed())
			_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: singletonKey()})
			Expect(err).NotTo(HaveOccurred())

			// The nginx ConfigMap files are subPath-mounted, so a repaired
			// ConfigMap is not reflected in an already-running console
			// container. The console-nginx ConfigMap therefore participates
			// in the same resourceVersion-based roll mechanism as
			// console-oauth2-proxy: the drift repair changes the live
			// resourceVersion, which is folded into the Console pod-template
			// hash so the running nginx reloads the repaired configuration.
			Eventually(func() string {
				Expect(k8sClient.Get(ctx, cmKey, cm)).To(Succeed())
				return cm.Data["server.conf"]
			}, timeout, interval).Should(ContainSubstring("location ^~ /api/v1/console/ {"),
				"re-reconciliation must restore the drifted console API location")

			Eventually(func() string {
				Expect(k8sClient.Get(ctx, cmKey, cm)).To(Succeed())
				return cm.Data["server.conf"]
			}, timeout, interval).Should(ContainSubstring("location ^~ /api/v1/console/investigations/ {"),
				"re-reconciliation must restore the drifted investigation cancellation location (#710)")

			Eventually(func() string {
				Expect(k8sClient.Get(ctx, deploymentKey, deployment)).To(Succeed())
				return deployment.Spec.Template.Annotations[resources.AnnotationConfigMapHash]
			}, timeout, interval).ShouldNot(Equal(initialHash),
				"a repaired nginx ConfigMap must roll the subPath-mounted Console pod so the running nginx reloads it")
		})

		It("IT-CL-483-001 [AC-2/AC-12, CC6.1/CC6.3; ASVS V3.3/V7.2.1]: renders and regenerates provider logout configuration", func() {
			const (
				logoutURL1 = "https://idp.example.com/realms/kubernaut/logout?id_token_hint={id_token}"
				logoutURL2 = "https://idp.example.com/realms/kubernaut/protocol/openid-connect/logout?id_token_hint={id_token}"
			)
			createBYOSecrets(ctx)
			cr := newMinimalCR()
			t := true
			cr.Spec.Console.Enabled = &t
			cr.Spec.Console.Auth.SecretName = consoleOIDCSecretName
			cr.Spec.Console.Auth.RedirectURL = testConsoleRedirectURL
			cr.Spec.Console.Auth.ProviderLogoutURL = logoutURL1
			Expect(k8sClient.Create(ctx, &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{Name: consoleOIDCSecretName, Namespace: testNamespace},
				Data: map[string][]byte{
					"client-id":     []byte("cid"),
					"client-secret": []byte("csec"),
					"cookie-secret": []byte("cook"),
				},
			})).To(Succeed())
			Expect(k8sClient.Create(ctx, cr)).To(Succeed())
			r := reconcileToRunning(ctx)

			deployment := &appsv1.Deployment{}
			Expect(k8sClient.Get(ctx, types.NamespacedName{Name: string(resources.ComponentConsole), Namespace: testNamespace}, deployment)).To(Succeed())
			initialHash := deployment.Spec.Template.Annotations[resources.AnnotationConfigMapHash]
			Expect(initialHash).NotTo(BeEmpty(), "Console Deployment must carry the combined Console ConfigMap hash")
			Expect(deployment.Spec.Template.Spec.Containers[0].Args).NotTo(ContainElement("--backend-logout-url=" + logoutURL1))
			oauth2Config := &corev1.ConfigMap{}
			Expect(k8sClient.Get(ctx, types.NamespacedName{Name: string(resources.ComponentConsole) + "-oauth2-proxy", Namespace: testNamespace}, oauth2Config)).To(Succeed())
			Expect(oauth2Config.Data["oauth2-proxy.yaml"]).To(ContainSubstring("backendLogoutURL"))
			Expect(oauth2Config.Data["oauth2-proxy.yaml"]).To(ContainSubstring(logoutURL1))
			Expect(deployment.Spec.Template.Spec.Containers[0].Env).To(ContainElement(corev1.EnvVar{Name: "SSL_CERT_FILE", Value: "/etc/ssl/combined/ca-bundle.crt"}))
			Expect(deployment.Spec.Template.Spec.InitContainers).To(HaveLen(1))
			Expect(deployment.Spec.Template.Spec.InitContainers[0].Name).To(Equal("build-ca-bundle"))
			// #571: the retained combined-ca exception must be memory-backed
			// (docs/security/ISSUE-571-AMBIENT-CA-EXCEPTIONS.md).
			var combinedCAVolume *corev1.Volume
			for i := range deployment.Spec.Template.Spec.Volumes {
				if deployment.Spec.Template.Spec.Volumes[i].Name == "combined-ca" {
					combinedCAVolume = &deployment.Spec.Template.Spec.Volumes[i]
				}
			}
			Expect(combinedCAVolume).NotTo(BeNil(), "the console logout CA exception renders the combined-ca volume")
			Expect(combinedCAVolume.EmptyDir).NotTo(BeNil())
			Expect(combinedCAVolume.EmptyDir.Medium).To(Equal(corev1.StorageMediumMemory),
				"the reconciled combined-ca staging volume must be memory-backed (no disk-backed persistence location)")

			liveCR := &kubernautv1alpha2.Kubernaut{}
			Expect(k8sClient.Get(ctx, singletonKey(), liveCR)).To(Succeed())
			liveCR.Spec.Console.Auth.ProviderLogoutURL = logoutURL2
			Expect(k8sClient.Update(ctx, liveCR)).To(Succeed())
			_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: singletonKey()})
			Expect(err).NotTo(HaveOccurred())

			Expect(k8sClient.Get(ctx, types.NamespacedName{Name: string(resources.ComponentConsole), Namespace: testNamespace}, deployment)).To(Succeed())
			Expect(deployment.Spec.Template.Spec.Containers[0].Args).NotTo(ContainElement("--backend-logout-url=" + logoutURL2))
			Expect(deployment.Spec.Template.Annotations[resources.AnnotationConfigMapHash]).NotTo(Equal(initialHash))
			Expect(k8sClient.Get(ctx, types.NamespacedName{Name: string(resources.ComponentConsole) + "-oauth2-proxy", Namespace: testNamespace}, oauth2Config)).To(Succeed())
			Expect(oauth2Config.Data["oauth2-proxy.yaml"]).To(ContainSubstring(logoutURL2))

			Expect(k8sClient.Delete(ctx, oauth2Config)).To(Succeed())
			_, err = r.Reconcile(ctx, reconcile.Request{NamespacedName: singletonKey()})
			Expect(err).NotTo(HaveOccurred())
			Eventually(func() error {
				return k8sClient.Get(ctx, types.NamespacedName{Name: string(resources.ComponentConsole) + "-oauth2-proxy", Namespace: testNamespace}, oauth2Config)
			}, timeout, interval).Should(Succeed())
			Expect(oauth2Config.Data["oauth2-proxy.yaml"]).To(ContainSubstring(logoutURL2))

			Expect(k8sClient.Delete(ctx, deployment)).To(Succeed())
			_, err = r.Reconcile(ctx, reconcile.Request{NamespacedName: singletonKey()})
			Expect(err).NotTo(HaveOccurred())
			Eventually(func() error {
				return k8sClient.Get(ctx, types.NamespacedName{Name: string(resources.ComponentConsole), Namespace: testNamespace}, deployment)
			}, timeout, interval).Should(Succeed())
			Expect(deployment.Spec.Template.Spec.Containers[0].Args).NotTo(ContainElement("--backend-logout-url=" + logoutURL2))
		})

		It("IT-CL-03 [SC-7, AC-6, CC6.1; ASVS v5.0.0-V2.2.1]: console redirect URL uses the administrator-owned callback URL", func() {
			createBYOSecrets(ctx)
			cr := newMinimalCR()
			t := true
			cr.Spec.Console.Enabled = &t
			cr.Spec.Console.Auth.SecretName = consoleOIDCSecretName
			cr.Spec.Console.Auth.RedirectURL = testConsoleRedirectURL
			oidcSecret := &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{Name: consoleOIDCSecretName, Namespace: testNamespace},
				Data: map[string][]byte{
					"client-id":     []byte("cid"),
					"client-secret": []byte("csec"),
					"cookie-secret": []byte("cook"),
				},
			}
			if err := k8sClient.Create(ctx, oidcSecret); err != nil {
				Expect(errors.IsAlreadyExists(err)).To(BeTrue(), "unexpected error creating console-oidc secret: %v", err)
			}
			Expect(k8sClient.Create(ctx, cr)).To(Succeed())
			reconcileToRunning(ctx)

			dep := &appsv1.Deployment{}
			Expect(k8sClient.Get(ctx, types.NamespacedName{
				Name: string(resources.ComponentConsole), Namespace: testNamespace,
			}, dep)).To(Succeed())

			oauth2Args := dep.Spec.Template.Spec.Containers[0].Args
			var redirectURL string
			for _, arg := range oauth2Args {
				if strings.HasPrefix(arg, "--redirect-url=") {
					redirectURL = strings.TrimPrefix(arg, "--redirect-url=")
				}
			}
			Expect(redirectURL).To(Equal(testConsoleRedirectURL),
				"redirect URL must use the administrator-owned callback URL")
		})

		It("IT-CL-363 [SC-7, AC-6, CC6.1; ASVS v5.0.0-V2.2.1]: console proxy exempts only immutable static assets from authentication", func() {
			createBYOSecrets(ctx)
			cr := newMinimalCR()
			t := true
			cr.Spec.Console.Enabled = &t
			cr.Spec.Console.Auth.SecretName = consoleOIDCSecretName
			cr.Spec.Console.Auth.RedirectURL = testConsoleRedirectURL
			if err := k8sClient.Create(ctx, &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{Name: consoleOIDCSecretName, Namespace: testNamespace},
				Data:       map[string][]byte{"client-id": []byte("cid"), "client-secret": []byte("csec"), "cookie-secret": []byte("cook")},
			}); err != nil {
				Expect(errors.IsAlreadyExists(err)).To(BeTrue(), "unexpected error creating console-oidc secret: %v", err)
			}
			Expect(k8sClient.Create(ctx, cr)).To(Succeed())
			reconcileToRunning(ctx)

			dep := &appsv1.Deployment{}
			Expect(k8sClient.Get(ctx, types.NamespacedName{
				Name: string(resources.ComponentConsole), Namespace: testNamespace,
			}, dep)).To(Succeed())

			oauth2Args := dep.Spec.Template.Spec.Containers[0].Args
			Expect(oauth2Args).To(ContainElement("--skip-auth-route=^/assets/"),
				"hashed /assets/ build artifacts must not redirect to the IdP login when the session expired")
			Expect(oauth2Args).To(ContainElement("--skip-auth-route=^/favicon\\.ico$"))
			routes := []string{}
			for _, arg := range oauth2Args {
				if strings.HasPrefix(arg, "--skip-auth-route=") {
					route := strings.TrimPrefix(arg, "--skip-auth-route=")
					routes = append(routes, route)
					Expect(route).To(HavePrefix("^/"), "exemption must be anchored at the path root: %s", route)
					Expect(route).NotTo(ContainSubstring("runtime-config"))
					Expect(route).NotTo(ContainSubstring("index.html"))
				}
			}
			Expect(routes).To(HaveLen(2), "only /assets/ and /favicon.ico may be exempt, got: %v", routes)
		})

		It("IT-CL-02 [SC-7, CC6.6]: console disabled produces no Console resources", func() {
			createBYOSecrets(ctx)
			cr := newMinimalCR()
			Expect(k8sClient.Create(ctx, cr)).To(Succeed())
			reconcileToRunning(ctx)

			dep := &appsv1.Deployment{}
			err := k8sClient.Get(ctx, types.NamespacedName{
				Name: string(resources.ComponentConsole), Namespace: testNamespace,
			}, dep)
			Expect(errors.IsNotFound(err)).To(BeTrue(),
				"Console Deployment should not exist when console is disabled")
		})

		It("removes Console Deployment, Service, and ConfigMaps when disabled after being enabled", func() {
			createBYOSecrets(ctx)
			cr := newMinimalCR()
			cr.Spec.Console.Enabled = ptr.To(true)
			cr.Spec.Console.Auth.SecretName = consoleOIDCSecretName
			cr.Spec.Console.Auth.RedirectURL = testConsoleRedirectURL
			Expect(k8sClient.Create(ctx, &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{Name: consoleOIDCSecretName, Namespace: testNamespace},
				Data: map[string][]byte{
					"client-id": []byte("cid"), "client-secret": []byte("csec"), "cookie-secret": []byte("cook"),
				},
			})).To(Succeed())
			Expect(k8sClient.Create(ctx, cr)).To(Succeed())
			r := reconcileToRunning(ctx)

			deployment := &appsv1.Deployment{}
			service := &corev1.Service{}
			nginxConfig := &corev1.ConfigMap{}
			oauth2Config := &corev1.ConfigMap{}
			Expect(k8sClient.Get(ctx, types.NamespacedName{Name: string(resources.ComponentConsole), Namespace: testNamespace}, deployment)).To(Succeed())
			Expect(k8sClient.Get(ctx, types.NamespacedName{Name: string(resources.ComponentConsole), Namespace: testNamespace}, service)).To(Succeed())
			Expect(k8sClient.Get(ctx, types.NamespacedName{Name: string(resources.ComponentConsole) + "-nginx", Namespace: testNamespace}, nginxConfig)).To(Succeed())
			Expect(k8sClient.Get(ctx, types.NamespacedName{Name: string(resources.ComponentConsole) + "-oauth2-proxy", Namespace: testNamespace}, oauth2Config)).To(Succeed())

			liveCR := &kubernautv1alpha2.Kubernaut{}
			Expect(k8sClient.Get(ctx, singletonKey(), liveCR)).To(Succeed())
			liveCR.Spec.Console.Enabled = ptr.To(false)
			Expect(k8sClient.Update(ctx, liveCR)).To(Succeed())
			_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: singletonKey()})
			Expect(err).NotTo(HaveOccurred())

			Eventually(func() bool {
				for _, object := range []client.Object{
					&appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: string(resources.ComponentConsole), Namespace: testNamespace}},
					&corev1.Service{ObjectMeta: metav1.ObjectMeta{Name: string(resources.ComponentConsole), Namespace: testNamespace}},
					&corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: string(resources.ComponentConsole) + "-nginx", Namespace: testNamespace}},
					&corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: string(resources.ComponentConsole) + "-oauth2-proxy", Namespace: testNamespace}},
				} {
					if err := k8sClient.Get(ctx, client.ObjectKeyFromObject(object), object); !errors.IsNotFound(err) {
						return false
					}
				}
				return true
			}, timeout, interval).Should(BeTrue(), "all Console resources should be deleted after disabling Console")
		})

		It("repairs a tampered OAuth2 Proxy ConfigMap and rolls the Console pod", func() {
			createBYOSecrets(ctx)
			cr := newMinimalCR()
			cr.Spec.Console.Enabled = ptr.To(true)
			cr.Spec.Console.Auth.SecretName = consoleOIDCSecretName
			cr.Spec.Console.Auth.RedirectURL = testConsoleRedirectURL
			Expect(k8sClient.Create(ctx, &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{Name: consoleOIDCSecretName, Namespace: testNamespace},
				Data: map[string][]byte{
					"client-id": []byte("cid"), "client-secret": []byte("csec"), "cookie-secret": []byte("cook"),
				},
			})).To(Succeed())
			Expect(k8sClient.Create(ctx, cr)).To(Succeed())
			r := reconcileToRunning(ctx)

			deployment := &appsv1.Deployment{}
			deploymentKey := types.NamespacedName{Name: string(resources.ComponentConsole), Namespace: testNamespace}
			Expect(k8sClient.Get(ctx, deploymentKey, deployment)).To(Succeed())
			initialHash := deployment.Spec.Template.Annotations[resources.AnnotationConfigMapHash]
			Expect(initialHash).NotTo(BeEmpty())

			oauth2Config := &corev1.ConfigMap{}
			oauth2ConfigKey := types.NamespacedName{Name: string(resources.ComponentConsole) + "-oauth2-proxy", Namespace: testNamespace}
			Expect(k8sClient.Get(ctx, oauth2ConfigKey, oauth2Config)).To(Succeed())
			expectedConfig := oauth2Config.Data["oauth2-proxy.yaml"]
			oauth2Config.Data["oauth2-proxy.yaml"] = tamperedConfigYAML
			Expect(k8sClient.Update(ctx, oauth2Config)).To(Succeed())

			_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: singletonKey()})
			Expect(err).NotTo(HaveOccurred())

			Eventually(func() string {
				if err := k8sClient.Get(ctx, oauth2ConfigKey, oauth2Config); err != nil {
					return ""
				}
				return oauth2Config.Data["oauth2-proxy.yaml"]
			}, timeout, interval).Should(Equal(expectedConfig), "drifted alpha config should be restored")
			Eventually(func() string {
				if err := k8sClient.Get(ctx, deploymentKey, deployment); err != nil {
					return ""
				}
				return deployment.Spec.Template.Annotations[resources.AnnotationConfigMapHash]
			}, timeout, interval).ShouldNot(Equal(initialHash), "repairing alpha config drift should roll the Console pod")
		})

		It("IT-CN-609-001 [CM-3, CM-6, SI-4, CC8.1]: repairs persisted OAuth2 Proxy drift after a fresh reconciler", func() {
			createBYOSecrets(ctx)
			cr := newMinimalCR()
			cr.Spec.Console.Enabled = ptr.To(true)
			cr.Spec.Console.Auth.SecretName = consoleOIDCSecretName
			cr.Spec.Console.Auth.RedirectURL = testConsoleRedirectURL
			Expect(k8sClient.Create(ctx, &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{Name: consoleOIDCSecretName, Namespace: testNamespace},
				Data: map[string][]byte{
					"client-id": []byte("cid"), "client-secret": []byte("csec"), "cookie-secret": []byte("cook"),
				},
			})).To(Succeed())
			Expect(k8sClient.Create(ctx, cr)).To(Succeed())

			By("persisting the Console resources with the first reconciler instance")
			reconcileToRunning(ctx)

			deploymentKey := types.NamespacedName{Name: string(resources.ComponentConsole), Namespace: testNamespace}
			deployment := &appsv1.Deployment{}
			Expect(k8sClient.Get(ctx, deploymentKey, deployment)).To(Succeed())
			initialHash := deployment.Spec.Template.Annotations[resources.AnnotationConfigMapHash]
			Expect(initialHash).NotTo(BeEmpty())

			oauth2ConfigKey := types.NamespacedName{
				Name: string(resources.ComponentConsole) + "-oauth2-proxy", Namespace: testNamespace,
			}
			oauth2Config := &corev1.ConfigMap{}
			Expect(k8sClient.Get(ctx, oauth2ConfigKey, oauth2Config)).To(Succeed())
			expectedConfig := oauth2Config.Data["oauth2-proxy.yaml"]
			oauth2Config.Data["oauth2-proxy.yaml"] = tamperedConfigYAML
			Expect(k8sClient.Update(ctx, oauth2Config)).To(Succeed())

			By("starting a fresh reconciler against the persisted objects")
			restarted := newReconciler()
			_, err := restarted.Reconcile(ctx, reconcile.Request{NamespacedName: singletonKey()})
			Expect(err).NotTo(HaveOccurred())

			Eventually(func() string {
				if err := k8sClient.Get(ctx, oauth2ConfigKey, oauth2Config); err != nil {
					return ""
				}
				return oauth2Config.Data["oauth2-proxy.yaml"]
			}, timeout, interval).Should(Equal(expectedConfig), "a fresh reconciler must repair persisted OAuth2 Proxy drift")
			Eventually(func() string {
				if err := k8sClient.Get(ctx, deploymentKey, deployment); err != nil {
					return ""
				}
				return deployment.Spec.Template.Annotations[resources.AnnotationConfigMapHash]
			}, timeout, interval).ShouldNot(Equal(initialHash), "a repaired subPath ConfigMap must roll the Console pod")
		})

		It("[SC-7, AC-3, CC6.6] applies standard policies without provider gating or API egress restriction", func() {
			createBYOSecrets(ctx)
			cr := newMinimalCR()
			Expect(k8sClient.Create(ctx, cr)).To(Succeed())
			r := newReconciler()
			_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: singletonKey()})
			Expect(err).NotTo(HaveOccurred())
			_, err = r.Reconcile(ctx, reconcile.Request{NamespacedName: singletonKey()})
			Expect(err).NotTo(HaveOccurred())

			npList := &networkingv1.NetworkPolicyList{}
			Expect(k8sClient.List(ctx, npList, client.InNamespace(testNamespace), client.MatchingLabels{
				"app.kubernetes.io/managed-by": "kubernaut-operator",
			})).To(Succeed())
			Expect(npList.Items).NotTo(BeEmpty(), "the portable contract must apply standard NetworkPolicies")
			for _, networkPolicy := range npList.Items {
				Expect(networkPolicy.Spec.Egress).To(BeEmpty(), "API-server egress remains administrator-owned")
			}
			kn := &kubernautv1alpha2.Kubernaut{}
			Expect(k8sClient.Get(ctx, singletonKey(), kn)).To(Succeed())
			Expect(findCondition(kn.Status.Conditions, kubernautv1alpha2.ConditionNetworkPolicyReady).Status).To(Equal(metav1.ConditionTrue))
		})

		It("[SC-7] keeps standard policies applied after a CR update", func() {
			createBYOSecrets(ctx)
			cr := newMinimalCR()
			Expect(k8sClient.Create(ctx, cr)).To(Succeed())
			r := reconcileToRunning(ctx)

			npList := &networkingv1.NetworkPolicyList{}
			Expect(k8sClient.List(ctx, npList, client.InNamespace(testNamespace), client.MatchingLabels{
				"app.kubernetes.io/managed-by": "kubernaut-operator",
			})).To(Succeed())
			Expect(npList.Items).NotTo(BeEmpty(), "standard NetworkPolicy is the runtime contract")

			kn := &kubernautv1alpha2.Kubernaut{}
			Expect(k8sClient.Get(ctx, singletonKey(), kn)).To(Succeed())
			kn.Spec.WorkflowExecution.CooldownPeriod = "2m"
			Expect(k8sClient.Update(ctx, kn)).To(Succeed())
			_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: singletonKey()})
			Expect(err).NotTo(HaveOccurred())
			Expect(k8sClient.List(ctx, npList, client.InNamespace(testNamespace), client.MatchingLabels{
				"app.kubernetes.io/managed-by": "kubernaut-operator",
			})).To(Succeed())
			Expect(npList.Items).NotTo(BeEmpty(), "standard policies must remain applied after the update")
		})

	})

	// ======================================================================
	// 7. Spec Update Propagation
	// ======================================================================

	Context("Spec Update Propagation", func() {
		It("should update ConfigMap data when spec changes", func() {
			createBYOSecrets(ctx)
			Expect(k8sClient.Create(ctx, newMinimalCR())).To(Succeed())
			r := reconcileToRunning(ctx)

			By("checking initial timeout value")
			cm := &corev1.ConfigMap{}
			Expect(k8sClient.Get(ctx, types.NamespacedName{
				Name: "remediationorchestrator-config", Namespace: testNamespace,
			}, cm)).To(Succeed())
			Expect(cm.Data["remediationorchestrator.yaml"]).To(ContainSubstring("global: 1h"))

			By("updating the spec")
			kn := &kubernautv1alpha2.Kubernaut{}
			Expect(k8sClient.Get(ctx, singletonKey(), kn)).To(Succeed())
			kn.Spec.RemediationOrchestrator.Timeouts.Global = "2h"
			Expect(k8sClient.Update(ctx, kn)).To(Succeed())

			By("reconciling to propagate")
			_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: singletonKey()})
			Expect(err).NotTo(HaveOccurred())

			Expect(k8sClient.Get(ctx, types.NamespacedName{
				Name: "remediationorchestrator-config", Namespace: testNamespace,
			}, cm)).To(Succeed())
			Expect(cm.Data["remediationorchestrator.yaml"]).To(ContainSubstring("global: 2h"))
		})

		It("should update Deployment image when spec.image.tag changes", func() {
			createBYOSecrets(ctx)
			Expect(k8sClient.Create(ctx, newMinimalCR())).To(Succeed())
			r := reconcileToRunning(ctx)

			By("verifying initial image tag")
			dep := &appsv1.Deployment{}
			Expect(k8sClient.Get(ctx, types.NamespacedName{
				Name: "gateway", Namespace: testNamespace,
			}, dep)).To(Succeed())
			Expect(dep.Spec.Template.Spec.Containers[0].Image).To(ContainSubstring(":test"))

			By("setting an image override for gateway")
			kn := &kubernautv1alpha2.Kubernaut{}
			Expect(k8sClient.Get(ctx, singletonKey(), kn)).To(Succeed())
			kn.Spec.Image.Overrides = map[string]string{
				"gateway": "myregistry.example.com/gateway:v2.0.0",
			}
			Expect(k8sClient.Update(ctx, kn)).To(Succeed())

			By("reconciling to propagate")
			_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: singletonKey()})
			Expect(err).NotTo(HaveOccurred())

			Expect(k8sClient.Get(ctx, types.NamespacedName{
				Name: "gateway", Namespace: testNamespace,
			}, dep)).To(Succeed())
			Expect(dep.Spec.Template.Spec.Containers[0].Image).To(Equal("myregistry.example.com/gateway:v2.0.0"))
		})

		It("should set owner references on namespaced resources", func() {
			createBYOSecrets(ctx)
			Expect(k8sClient.Create(ctx, newMinimalCR())).To(Succeed())
			reconcileToRunning(ctx)

			kn := &kubernautv1alpha2.Kubernaut{}
			Expect(k8sClient.Get(ctx, singletonKey(), kn)).To(Succeed())

			dep := &appsv1.Deployment{}
			Expect(k8sClient.Get(ctx, types.NamespacedName{
				Name: "gateway", Namespace: testNamespace,
			}, dep)).To(Succeed())

			Expect(dep.OwnerReferences).NotTo(BeEmpty())
			Expect(dep.OwnerReferences[0].UID).To(Equal(kn.UID))
			Expect(dep.OwnerReferences[0].Kind).To(Equal("Kubernaut"))
		})

		It("should apply custom resource limits from spec", func() {
			createBYOSecrets(ctx)
			cr := newMinimalCR()
			cr.Spec.Gateway.Resources = corev1.ResourceRequirements{
				Limits: corev1.ResourceList{
					corev1.ResourceMemory: resource.MustParse("512Mi"),
				},
			}
			Expect(k8sClient.Create(ctx, cr)).To(Succeed())
			reconcileToRunning(ctx)

			dep := &appsv1.Deployment{}
			Expect(k8sClient.Get(ctx, types.NamespacedName{
				Name: "gateway", Namespace: testNamespace,
			}, dep)).To(Succeed())

			limit := dep.Spec.Template.Spec.Containers[0].Resources.Limits[corev1.ResourceMemory]
			Expect(limit.String()).To(Equal("512Mi"))
		})
	})

	// ======================================================================
	// 6. Deletion / Finalizer Edge Cases
	// ======================================================================

	Context("Deletion Edge Cases", func() {
		It("should skip deletion of workflow namespace not managed by operator", func() {
			createBYOSecrets(ctx)
			Expect(k8sClient.Create(ctx, newMinimalCR())).To(Succeed())
			r := reconcileToRunning(ctx)

			By("WNS-030 [AC-4]: verifying the reconciled workflow namespace carries the restricted PSA labels (pyramid invariant: proves end-to-end wiring through a real reconcile, not just Go-level struct construction)")
			createdNs := &corev1.Namespace{}
			Expect(k8sClient.Get(ctx, types.NamespacedName{Name: resources.DefaultWorkflowNamespace}, createdNs)).To(Succeed())
			Expect(createdNs.Labels).To(HaveKeyWithValue("pod-security.kubernetes.io/enforce", "restricted"))
			Expect(createdNs.Labels).To(HaveKeyWithValue("pod-security.kubernetes.io/audit", "restricted"))
			Expect(createdNs.Labels).To(HaveKeyWithValue("pod-security.kubernetes.io/warn", "restricted"))

			By("removing created-by annotation to simulate user-managed namespace")
			stripWorkflowNamespaceCreatedByAnnotation(ctx)

			By("deleting the CR")
			kn := &kubernautv1alpha2.Kubernaut{}
			Expect(k8sClient.Get(ctx, singletonKey(), kn)).To(Succeed())
			Expect(k8sClient.Delete(ctx, kn)).To(Succeed())

			_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: singletonKey()})
			Expect(err).NotTo(HaveOccurred())

			By("verifying the namespace is NOT being deleted")
			existingNs := &corev1.Namespace{}
			wfNsName := resources.DefaultWorkflowNamespace
			Expect(k8sClient.Get(ctx, types.NamespacedName{Name: wfNsName}, existingNs)).To(Succeed())
			Expect(existingNs.DeletionTimestamp).To(BeNil(),
				"namespace without created-by annotation should not be deleted")
		})

		It("should clean up all cluster-scoped RBAC on deletion", func() {
			createBYOSecrets(ctx)
			Expect(k8sClient.Create(ctx, newMinimalCR())).To(Succeed())
			r := reconcileToRunning(ctx)

			By("verifying cluster-scoped resources exist")
			crList := &rbacv1.ClusterRoleList{}
			Expect(k8sClient.List(ctx, crList, client.MatchingLabels{
				"app.kubernetes.io/managed-by": "kubernaut-operator",
			})).To(Succeed())
			Expect(crList.Items).NotTo(BeEmpty())

			By("preventing namespace deletion for envtest stability")
			stripWorkflowNamespaceCreatedByAnnotation(ctx)

			By("deleting the CR")
			kn := &kubernautv1alpha2.Kubernaut{}
			Expect(k8sClient.Get(ctx, singletonKey(), kn)).To(Succeed())
			Expect(k8sClient.Delete(ctx, kn)).To(Succeed())

			By("reconciling the deletion")
			_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: singletonKey()})
			Expect(err).NotTo(HaveOccurred())

			By("verifying ClusterRoles are cleaned up")
			Expect(k8sClient.List(ctx, crList, client.MatchingLabels{
				"app.kubernetes.io/managed-by": "kubernaut-operator",
			})).To(Succeed())
			Expect(crList.Items).To(BeEmpty(), "all operator-managed ClusterRoles should be deleted")

			By("verifying CRBs are cleaned up")
			crbList := &rbacv1.ClusterRoleBindingList{}
			Expect(k8sClient.List(ctx, crbList, client.MatchingLabels{
				"app.kubernetes.io/managed-by": "kubernaut-operator",
			})).To(Succeed())
			Expect(crbList.Items).To(BeEmpty(), "all operator-managed CRBs should be deleted")
		})

		// NOTE (#273): "should always attempt monitoring cleanup even when
		// monitoring is disabled" was removed here for the same reason as
		// the analogous test above -- spec.monitoring no longer exists, so
		// there is no supported way to reach this precondition through
		// k8sClient, and the toggle-cleanup code path itself was deleted.

		It("should always attempt AWX cleanup even when ansible is disabled", func() {
			createBYOSecrets(ctx)
			cr := newMinimalCR()
			cr.Spec.WorkflowExecution.Ansible.Enabled = true
			cr.Spec.WorkflowExecution.Ansible.APIURL = testAwxAPIURL
			Expect(k8sClient.Create(ctx, cr)).To(Succeed())
			r := reconcileToRunning(ctx)

			awxName := testNamespace + "-workflowexecution-awx"
			awxCR := &rbacv1.ClusterRole{}
			Expect(k8sClient.Get(ctx, types.NamespacedName{Name: awxName}, awxCR)).To(Succeed())

			By("disabling ansible and deleting CR")
			kn := &kubernautv1alpha2.Kubernaut{}
			Expect(k8sClient.Get(ctx, singletonKey(), kn)).To(Succeed())
			kn.Spec.WorkflowExecution.Ansible.Enabled = false
			Expect(k8sClient.Update(ctx, kn)).To(Succeed())

			stripWorkflowNamespaceCreatedByAnnotation(ctx)
			Expect(k8sClient.Delete(ctx, kn)).To(Succeed())

			_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: singletonKey()})
			Expect(err).NotTo(HaveOccurred())

			err = k8sClient.Get(ctx, types.NamespacedName{Name: awxName}, awxCR)
			Expect(errors.IsNotFound(err)).To(BeTrue(),
				"AWX ClusterRole should be cleaned up even when ansible is disabled")
		})
	})

	// ======================================================================
	// 7. Concurrent / Conflict Handling
	// ======================================================================

	Context("Concurrent Operations", func() {
		It("should handle status patch safely under concurrent spec changes", func() {
			createBYOSecrets(ctx)
			Expect(k8sClient.Create(ctx, newMinimalCR())).To(Succeed())

			r := newReconciler()
			_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: singletonKey()})
			Expect(err).NotTo(HaveOccurred())

			By("modifying spec between reconcile cycles (simulating concurrent edit)")
			kn := &kubernautv1alpha2.Kubernaut{}
			Expect(k8sClient.Get(ctx, singletonKey(), kn)).To(Succeed())
			kn.Spec.RemediationOrchestrator.Timeouts.Global = "3h"
			Expect(k8sClient.Update(ctx, kn)).To(Succeed())

			By("reconciling - status patch should not conflict with spec change")
			_, err = r.Reconcile(ctx, reconcile.Request{NamespacedName: singletonKey()})
			Expect(err).NotTo(HaveOccurred())

			Expect(k8sClient.Get(ctx, singletonKey(), kn)).To(Succeed())
			cond := findCondition(kn.Status.Conditions, kubernautv1alpha2.ConditionBYOValidated)
			Expect(cond).NotTo(BeNil())
			Expect(cond.Status).To(Equal(metav1.ConditionTrue))
		})
	})

	// ======================================================================
	// 8. Singleton Enforcement
	// ======================================================================

	Context("Singleton Enforcement", func() {
		It("should not create any resources for a non-singleton CR name", func() {
			createBYOSecrets(ctx)
			badCR := newMinimalCR()
			badCR.Name = "not-kubernaut-2"
			Expect(k8sClient.Create(ctx, badCR)).To(Succeed())
			defer func() { _ = k8sClient.Delete(ctx, badCR) }()

			r := newReconciler()
			_, err := r.Reconcile(ctx, reconcile.Request{
				NamespacedName: types.NamespacedName{Name: "not-kubernaut-2", Namespace: testNamespace},
			})
			Expect(err).NotTo(HaveOccurred())

			result := &kubernautv1alpha2.Kubernaut{}
			Expect(k8sClient.Get(ctx, types.NamespacedName{Name: "not-kubernaut-2", Namespace: testNamespace}, result)).To(Succeed())
			Expect(result.Finalizers).To(BeEmpty())
			Expect(result.Status.Phase).To(BeEmpty())
		})

		It("should use namespace-prefixed names for cluster-scoped resources", func() {
			createBYOSecrets(ctx)
			Expect(k8sClient.Create(ctx, newMinimalCR())).To(Succeed())
			reconcileToRunning(ctx)

			cr := &rbacv1.ClusterRole{}
			prefixedName := testNamespace + "-gateway-role"
			Expect(k8sClient.Get(ctx, types.NamespacedName{Name: prefixedName}, cr)).To(Succeed())

			unprefixedName := "gateway-role"
			err := k8sClient.Get(ctx, types.NamespacedName{Name: unprefixedName}, cr)
			Expect(errors.IsNotFound(err)).To(BeTrue(),
				"non-prefixed ClusterRole should not exist")
		})
	})

	// ======================================================================
	// 9. CRD Installation Idempotency
	// ======================================================================

	Context("CRD Installation", func() {
		It("should create workload CRDs during migration phase", func() {
			createBYOSecrets(ctx)
			Expect(k8sClient.Create(ctx, newMinimalCR())).To(Succeed())

			r := newReconciler()
			_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: singletonKey()})
			Expect(err).NotTo(HaveOccurred())
			_, err = r.Reconcile(ctx, reconcile.Request{NamespacedName: singletonKey()})
			Expect(err).NotTo(HaveOccurred())

			kn := &kubernautv1alpha2.Kubernaut{}
			Expect(k8sClient.Get(ctx, singletonKey(), kn)).To(Succeed())
			crdCond := findCondition(kn.Status.Conditions, kubernautv1alpha2.ConditionCRDsInstalled)
			Expect(crdCond).NotTo(BeNil(), "ConditionCRDsInstalled should be set")
			Expect(crdCond.Status).To(Equal(metav1.ConditionTrue))
		})

		It("should be idempotent on repeated EnsureCRDs calls", func() {
			err := resources.EnsureCRDs(ctx, cfg)
			Expect(err).NotTo(HaveOccurred())

			err = resources.EnsureCRDs(ctx, cfg)
			Expect(err).NotTo(HaveOccurred(), "second call should be idempotent")
		})
	})

	// ======================================================================
	// 10. Resource Builder Edge Cases
	// ======================================================================

	Context("Resource Builder Edge Cases", func() {
		It("should use default PostgreSQL port 5432 when not specified", func() {
			cr := newMinimalCR()
			cr.Spec.PostgreSQL.Port = 0

			dep, err := resources.DataStorageDeployment(cr)
			Expect(err).NotTo(HaveOccurred())

			initEnv := dep.Spec.Template.Spec.InitContainers[0].Env
			var found bool
			for _, e := range initEnv {
				if e.Name == "PGPORT" {
					Expect(e.Value).To(Equal("5432"))
					found = true
				}
			}
			Expect(found).To(BeTrue(), "PGPORT env var should be set")
		})

		It("should use custom PostgreSQL port when specified", func() {
			cr := newMinimalCR()
			cr.Spec.PostgreSQL.Port = 5433

			dep, err := resources.DataStorageDeployment(cr)
			Expect(err).NotTo(HaveOccurred())

			initEnv := dep.Spec.Template.Spec.InitContainers[0].Env
			var found bool
			for _, e := range initEnv {
				if e.Name == "PGPORT" {
					Expect(e.Value).To(Equal("5433"))
					found = true
				}
			}
			Expect(found).To(BeTrue(), "PGPORT env var should be set")
		})

		It("should use image override when set", func() {
			cr := newMinimalCR()
			cr.Spec.Image.Overrides = map[string]string{
				"gateway": "custom.io/gw:v2@sha256:abc123",
			}

			dep, err := resources.GatewayDeployment(cr, testKnV2(cr))
			Expect(err).NotTo(HaveOccurred())
			Expect(dep.Spec.Template.Spec.Containers[0].Image).To(Equal("custom.io/gw:v2@sha256:abc123"))
		})

		It("should propagate pull secrets to Deployments", func() {
			cr := newMinimalCR()
			cr.Spec.Image.PullSecrets = []corev1.LocalObjectReference{
				{Name: "my-pull-secret"},
			}

			dep, err := resources.GatewayDeployment(cr, testKnV2(cr))
			Expect(err).NotTo(HaveOccurred())
			Expect(dep.Spec.Template.Spec.ImagePullSecrets).To(HaveLen(1))
			Expect(dep.Spec.Template.Spec.ImagePullSecrets[0].Name).To(Equal("my-pull-secret"))
		})

		It("should use custom workflow namespace for RBAC resources", func() {
			cr := newMinimalCR()
			cr.Spec.WorkflowExecution.WorkflowNamespace = "custom-wf"

			roles, rbs := resources.WorkflowNamespaceRBAC(cr)
			for _, r := range roles {
				Expect(r.Namespace).To(Equal("custom-wf"))
			}
			for _, rb := range rbs {
				Expect(rb.Namespace).To(Equal("custom-wf"))
			}

			crbs := resources.ClusterRoleBindings(cr, testKnV2(cr))
			found := false
			for _, crb := range crbs {
				if crb.Name == cr.Namespace+"-workflow-runner-binding" {
					found = true
					Expect(crb.Subjects[0].Namespace).To(Equal("custom-wf"))
				}
			}
			Expect(found).To(BeTrue(), "should find workflow-runner CRB")
		})

		It("should produce valid resources with minimal required fields", func() {
			cr := newMinimalCR()
			knV2 := testKnV2(cr)

			for _, build := range []func(*kubernautv1alpha2.Kubernaut, *kubernautv1alpha2.Kubernaut) (*appsv1.Deployment, error){
				resources.GatewayDeployment,
				func(kn *kubernautv1alpha2.Kubernaut, _ *kubernautv1alpha2.Kubernaut) (*appsv1.Deployment, error) {
					return resources.DataStorageDeployment(kn)
				},
				resources.AIAnalysisDeployment,
				resources.SignalProcessingDeployment,
				resources.RemediationOrchestratorDeployment,
				resources.WorkflowExecutionDeployment,
				resources.EffectivenessMonitorDeployment,
				resources.NotificationDeployment,
				resources.KubernautAgentDeployment,
				resources.AuthWebhookDeployment,
			} {
				dep, err := build(cr, knV2)
				Expect(err).NotTo(HaveOccurred())
				Expect(dep.Name).NotTo(BeEmpty())
				Expect(dep.Spec.Template.Spec.Containers).NotTo(BeEmpty())
				Expect(dep.Spec.Template.Spec.Containers[0].Image).NotTo(BeEmpty())
			}
		})

		It("should resolve image from RELATED_IMAGE env var", func() {
			cr := newMinimalCR()
			dep, err := resources.GatewayDeployment(cr, testKnV2(cr))
			Expect(err).NotTo(HaveOccurred())
			Expect(dep.Spec.Template.Spec.Containers[0].Image).To(Equal("quay.io/kubernaut-ai/gateway:test"))
		})

		It("should use default Valkey port 6379 when not specified", func() {
			spec := &kubernautv1alpha2.ValkeySpec{Host: "valkey", Port: 0}
			addr := resources.ValkeyAddr(spec)
			Expect(addr).To(Equal("valkey:6379"))
		})

		It("should use custom Valkey port when specified", func() {
			spec := &kubernautv1alpha2.ValkeySpec{Host: "valkey", Port: 6380}
			addr := resources.ValkeyAddr(spec)
			Expect(addr).To(Equal("valkey:6380"))
		})
	})

	// ======================================================================
	// 11. Policy Prerequisite Validation
	// ======================================================================

	Context("Policy Prerequisite Validation", func() {
		It("IT-CONFIG-512-001 [CM-6, SI-10]: blocks migration and workload creation when a required runtime ConfigMap is absent", func() {
			createBYOSecrets(ctx)
			cr := newMinimalCR()
			cr.Spec.KubernautAgent.RuntimeConfigMapName = "missing-llm-runtime"
			Expect(k8sClient.Create(ctx, cr)).To(Succeed())

			r := newReconciler()
			_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: singletonKey()})
			Expect(err).NotTo(HaveOccurred())
			result, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: singletonKey()})
			Expect(err).NotTo(HaveOccurred())
			Expect(result.RequeueAfter).To(Equal(requeueError))
			Expect(r.Recorder.(*events.FakeRecorder).Events).To(Receive(ContainSubstring(ReasonPrecreatedConfigurationInvalid)))

			live := &kubernautv1alpha2.Kubernaut{}
			Expect(k8sClient.Get(ctx, singletonKey(), live)).To(Succeed())
			condition := findCondition(live.Status.Conditions, kubernautv1alpha2.ConditionBYOValidated)
			Expect(condition).NotTo(BeNil())
			Expect(condition.Status).To(Equal(metav1.ConditionFalse))
			Expect(condition.Reason).To(Equal(ReasonPrecreatedConfigurationInvalid))
			Expect(condition.Message).To(ContainSubstring("missing-llm-runtime"))

			jobs := &batchv1.JobList{}
			Expect(k8sClient.List(ctx, jobs, client.InNamespace(testNamespace))).To(Succeed())
			Expect(jobs.Items).To(BeEmpty())
			deployments := &appsv1.DeploymentList{}
			Expect(k8sClient.List(ctx, deployments, client.InNamespace(testNamespace))).To(Succeed())
			Expect(deployments.Items).To(BeEmpty())

			By("recovering after the administrator creates the required ConfigMap")
			Expect(k8sClient.Create(ctx, &corev1.ConfigMap{
				ObjectMeta: metav1.ObjectMeta{Name: "missing-llm-runtime", Namespace: testNamespace},
				Data:       map[string]string{"llm-runtime.yaml": "models: {}\n"},
			})).To(Succeed())
			_, err = r.Reconcile(ctx, reconcile.Request{NamespacedName: singletonKey()})
			Expect(err).NotTo(HaveOccurred())
			Expect(k8sClient.Get(ctx, singletonKey(), live)).To(Succeed())
			condition = findCondition(live.Status.Conditions, kubernautv1alpha2.ConditionBYOValidated)
			Expect(condition).NotTo(BeNil())
			Expect(condition.Status).To(Equal(metav1.ConditionTrue))
		})

		It("IT-CONFIG-512-002 [CM-6, SI-10]: blocks migration when a required policy key is empty or absent", func() {
			createBYOSecrets(ctx)
			policy := &corev1.ConfigMap{}
			Expect(k8sClient.Get(ctx, types.NamespacedName{Name: "aianalysis-policy", Namespace: testNamespace}, policy)).To(Succeed())
			delete(policy.Data, "approval.rego")
			Expect(k8sClient.Update(ctx, policy)).To(Succeed())
			Expect(k8sClient.Create(ctx, newMinimalCR())).To(Succeed())

			r := newReconciler()
			_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: singletonKey()})
			Expect(err).NotTo(HaveOccurred())
			_, err = r.Reconcile(ctx, reconcile.Request{NamespacedName: singletonKey()})
			Expect(err).NotTo(HaveOccurred())

			live := &kubernautv1alpha2.Kubernaut{}
			Expect(k8sClient.Get(ctx, singletonKey(), live)).To(Succeed())
			condition := findCondition(live.Status.Conditions, kubernautv1alpha2.ConditionBYOValidated)
			Expect(condition).NotTo(BeNil())
			Expect(condition.Reason).To(Equal(ReasonPrecreatedConfigurationInvalid))
			Expect(condition.Message).To(ContainSubstring("approval.rego"))
			jobs := &batchv1.JobList{}
			Expect(k8sClient.List(ctx, jobs, client.InNamespace(testNamespace))).To(Succeed())
			Expect(jobs.Items).To(BeEmpty())
		})

		It("should preserve pre-created policy CMs and create generated runtime ConfigMaps", func() {
			createBYOSecrets(ctx)
			Expect(k8sClient.Create(ctx, newMinimalCR())).To(Succeed())
			reconcileToRunning(ctx)

			By("verifying effectivenessmonitor-service-ca exists with inject-cabundle annotation")
			emCA := &corev1.ConfigMap{}
			Expect(k8sClient.Get(ctx, types.NamespacedName{
				Name: "effectivenessmonitor-service-ca", Namespace: testNamespace,
			}, emCA)).To(Succeed())
			Expect(emCA.Annotations).To(HaveKeyWithValue(
				"service.beta.openshift.io/inject-cabundle", "true"))

			By("verifying kubernaut-agent-service-ca exists with inject-cabundle annotation")
			kaCA := &corev1.ConfigMap{}
			Expect(k8sClient.Get(ctx, types.NamespacedName{
				Name: "kubernaut-agent-service-ca", Namespace: testNamespace,
			}, kaCA)).To(Succeed())
			Expect(kaCA.Annotations).To(HaveKeyWithValue(
				"service.beta.openshift.io/inject-cabundle", "true"))

			By("verifying the pre-created aianalysis-policy remains external and has its required key")
			aiPolicyCM := &corev1.ConfigMap{}
			err := k8sClient.Get(ctx, types.NamespacedName{
				Name: "aianalysis-policy", Namespace: testNamespace,
			}, aiPolicyCM)
			Expect(err).NotTo(HaveOccurred())
			Expect(aiPolicyCM.Data).To(HaveKey("approval.rego"))
			Expect(aiPolicyCM.OwnerReferences).To(BeEmpty(), "administrator-owned policy ConfigMaps must not be adopted")

			By("verifying the pre-created signalprocessing-policy remains external and has its required key")
			spPolicyCM := &corev1.ConfigMap{}
			err = k8sClient.Get(ctx, types.NamespacedName{
				Name: "signalprocessing-policy", Namespace: testNamespace,
			}, spPolicyCM)
			Expect(err).NotTo(HaveOccurred())
			Expect(spPolicyCM.Data).To(HaveKey("policy.rego"))
			Expect(spPolicyCM.OwnerReferences).To(BeEmpty(), "administrator-owned policy ConfigMaps must not be adopted")

			By("verifying the built-in Signal Processing mappings CM exists with proactive-signal-mappings.yaml key")
			proactiveCM := &corev1.ConfigMap{}
			Expect(k8sClient.Get(ctx, types.NamespacedName{
				Name: resources.SignalProcessingProactiveSignalMappingsConfigMapName, Namespace: testNamespace,
			}, proactiveCM)).To(Succeed())
			Expect(proactiveCM.Data).To(HaveKey("proactive-signal-mappings.yaml"))
		})

	})

	// #423 CONS-003: notification.routing.configMapName was flagged as a
	// cross-consumer consistency gap (consumer exists in
	// internal/controller, no test in that package). Asserts the BYO
	// ConfigMap branch in buildCoreConfigMaps's "notification-routing"
	// builder entry is actually reachable from the reconcile loop.
	Context("Notification Routing ConfigMap BYO override (#423 CONS-003)", func() {
		It("CONS-003 [CM-6]: does not create the auto-generated notification-routing-config CM when the user supplies their own", func() {
			createBYOSecrets(ctx)
			customRouting := &corev1.ConfigMap{
				ObjectMeta: metav1.ObjectMeta{Name: "my-notification-routing", Namespace: testNamespace},
				Data:       map[string]string{"routing.yaml": "route: {}"},
			}
			Expect(k8sClient.Create(ctx, customRouting)).To(Succeed())
			DeferCleanup(func() { Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, customRouting))).To(Succeed()) })
			kn := newMinimalCR()
			kn.Spec.Notification.Routing = &kubernautv1alpha2.ConfigMapRef{ConfigMapName: "my-notification-routing"}
			Expect(k8sClient.Create(ctx, kn)).To(Succeed())
			reconcileToRunning(ctx)

			routingCM := &corev1.ConfigMap{}
			err := k8sClient.Get(ctx, types.NamespacedName{
				Name: "notification-routing-config", Namespace: testNamespace,
			}, routingCM)
			Expect(errors.IsNotFound(err)).To(BeTrue(), "operator must not create the auto-generated notification-routing-config CM when spec.notification.routing.configMapName is set, got err=%v", err)
		})
	})

	// ======================================================================
	// 11b. API Frontend Auth Enforcement (FedRAMP IA-2, CM-6)
	// ======================================================================

	Context("API Frontend shared OIDC issuer", func() {
		It("rejects a missing issuerURL instead of inventing an identity provider", func() {
			createBYOSecrets(ctx)
			cr := newMinimalCR()
			cr.Spec.APIFrontend.Auth.IssuerURL = ""
			Expect(k8sClient.Create(ctx, cr)).To(Succeed())

			r := newReconciler()
			_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: singletonKey()})
			Expect(err).NotTo(HaveOccurred())
			result, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: singletonKey()})
			Expect(err).NotTo(HaveOccurred())
			Expect(result.RequeueAfter).To(Equal(30 * time.Second))

			updated := &kubernautv1alpha2.Kubernaut{}
			Expect(k8sClient.Get(ctx, singletonKey(), updated)).To(Succeed())
			Expect(updated.Status.Phase).To(Equal(kubernautv1alpha2.PhaseError))
			cond := findCondition(updated.Status.Conditions, kubernautv1alpha2.ConditionBYOValidated)
			Expect(cond).NotTo(BeNil())
			Expect(cond.Status).To(Equal(metav1.ConditionFalse))
			Expect(cond.Reason).To(Equal("SpecValidationFailed"))
			Expect(cond.Message).To(ContainSubstring("spec.apiFrontend.auth.issuerURL"))
		})

		It("IT-483-FAIL-CLOSED-001 [AC-6; CC6.1; ASVS V5/V8]: rejects an unsafe Console logout URL before workload creation", func() {
			createBYOSecrets(ctx)
			cr := newMinimalCR()
			t := true
			cr.Spec.Console.Enabled = &t
			cr.Spec.Console.Auth.SecretName = consoleOIDCSecretName
			cr.Spec.Console.Auth.RedirectURL = testConsoleRedirectURL
			cr.Spec.Console.Auth.ProviderLogoutURL = "https://other.example.com/logout?id_token_hint={id_token}"
			Expect(k8sClient.Create(ctx, &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{Name: consoleOIDCSecretName, Namespace: testNamespace},
				Data: map[string][]byte{
					"client-id":     []byte("cid"),
					"client-secret": []byte("csec"),
					"cookie-secret": []byte("cook"),
				},
			})).To(Succeed())
			Expect(k8sClient.Create(ctx, cr)).To(Succeed())

			r := newReconciler()
			_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: singletonKey()})
			Expect(err).NotTo(HaveOccurred())
			_, err = r.Reconcile(ctx, reconcile.Request{NamespacedName: singletonKey()})
			Expect(err).NotTo(HaveOccurred())

			updated := &kubernautv1alpha2.Kubernaut{}
			Expect(k8sClient.Get(ctx, singletonKey(), updated)).To(Succeed())
			cond := findCondition(updated.Status.Conditions, kubernautv1alpha2.ConditionBYOValidated)
			Expect(cond).NotTo(BeNil())
			Expect(cond.Status).To(Equal(metav1.ConditionFalse))
			Expect(cond.Reason).To(Equal("SpecValidationFailed"))
			Expect(cond.Message).To(ContainSubstring("providerLogoutURL"))

			deployment := &appsv1.Deployment{}
			Expect(errors.IsNotFound(k8sClient.Get(ctx, types.NamespacedName{Name: string(resources.ComponentConsole), Namespace: testNamespace}, deployment))).To(BeTrue())
			Eventually(r.Recorder.(*events.FakeRecorder).Events, timeout, interval).Should(Receive(ContainSubstring("SpecValidationFailed")))
		})

		It("preserves an explicit demo issuer URL", func() {
			createBYOSecrets(ctx)
			cr := newMinimalCR()
			cr.Spec.APIFrontend.Auth.IssuerURL = "https://idp.example.com/realms/kubernaut-demo"
			Expect(k8sClient.Create(ctx, cr)).To(Succeed())
			reconcileToRunning(ctx)

			cm := &corev1.ConfigMap{}
			Expect(k8sClient.Get(ctx, types.NamespacedName{
				Name: "apifrontend-config", Namespace: testNamespace,
			}, cm)).To(Succeed())
			Expect(cm.Data["config.yaml"]).To(ContainSubstring(
				"issuerURL: https://idp.example.com/realms/kubernaut-demo"))
		})

		It("propagates one explicit issuer to API Frontend and Console", func() {
			const issuer = "https://idp.example.com/realms/kubernaut-demo"
			createBYOSecrets(ctx)
			consoleEnabled := true
			cr := newMinimalCR()
			cr.Spec.APIFrontend.Auth.IssuerURL = issuer
			cr.Spec.Console.Enabled = &consoleEnabled
			cr.Spec.Console.Auth.SecretName = consoleOIDCSecretName
			cr.Spec.Console.Auth.RedirectURL = testConsoleRedirectURL
			Expect(k8sClient.Create(ctx, &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{Name: consoleOIDCSecretName, Namespace: testNamespace},
				Data: map[string][]byte{
					"client-id":     []byte("cid"),
					"client-secret": []byte("csec"),
					"cookie-secret": []byte("cook"),
				},
			})).To(Succeed())
			Expect(k8sClient.Create(ctx, cr)).To(Succeed())
			reconcileToRunning(ctx)

			apiFrontendConfig := &corev1.ConfigMap{}
			Expect(k8sClient.Get(ctx, types.NamespacedName{
				Name: "apifrontend-config", Namespace: testNamespace,
			}, apiFrontendConfig)).To(Succeed())
			Expect(apiFrontendConfig.Data["config.yaml"]).To(ContainSubstring("issuerURL: " + issuer))

			consoleDeployment := &appsv1.Deployment{}
			Expect(k8sClient.Get(ctx, types.NamespacedName{
				Name: string(resources.ComponentConsole), Namespace: testNamespace,
			}, consoleDeployment)).To(Succeed())
			Expect(consoleDeployment.Spec.Template.Spec.Containers[0].Args).NotTo(
				ContainElement("--oidc-issuer-url=" + issuer))
			oauth2ProxyConfig := &corev1.ConfigMap{}
			Expect(k8sClient.Get(ctx, types.NamespacedName{
				Name: string(resources.ComponentConsole) + "-oauth2-proxy", Namespace: testNamespace,
			}, oauth2ProxyConfig)).To(Succeed())
			Expect(oauth2ProxyConfig.Data["oauth2-proxy.yaml"]).To(ContainSubstring("issuerURL: " + issuer))
		})

		It("uses API Frontend TLS without an external sidecar", func() {
			createBYOSecrets(ctx)
			cr := newMinimalCR()
			Expect(k8sClient.Create(ctx, cr)).To(Succeed())
			reconcileToRunning(ctx)

			cm := &corev1.ConfigMap{}
			Expect(k8sClient.Get(ctx, types.NamespacedName{
				Name: "apifrontend-config", Namespace: testNamespace,
			}, cm)).To(Succeed())
			Expect(cm.Data["config.yaml"]).To(ContainSubstring("certDir: /etc/apifrontend/tls"))
			Expect(cm.Data["config.yaml"]).To(ContainSubstring("required: true"))
		})

	})

	// ======================================================================
	// 12. Kubernaut Agent Client RoleBinding Provisioning
	// ======================================================================

	Context("Kubernaut Agent Client RoleBinding", func() {
		It("should prune the stale kubernaut-agent-client-aianalysis RoleBinding during deploy (#655)", func() {
			// The AIAnalysis→Kubernaut Agent channel is the AgentSession CRD
			// (DD-AA-KA-001); the RoleBinding is no longer rendered. Pre-seed
			// it with the operator ownership labels — as a previous operator
			// version would have — and assert the reconcile deletes it.
			kn := newMinimalCR()
			createBYOSecrets(ctx)
			stale := &rbacv1.RoleBinding{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "kubernaut-agent-client-aianalysis",
					Namespace: testNamespace,
					Labels:    resources.CommonLabels(kn),
				},
				RoleRef: rbacv1.RoleRef{
					APIGroup: rbacv1.GroupName,
					Kind:     "ClusterRole",
					Name:     testNamespace + "-kubernaut-agent-client",
				},
			}
			Expect(k8sClient.Create(ctx, stale)).To(Succeed())
			Expect(k8sClient.Create(ctx, kn)).To(Succeed())
			reconcileToRunning(ctx)

			err := k8sClient.Get(ctx, types.NamespacedName{
				Name: "kubernaut-agent-client-aianalysis", Namespace: testNamespace,
			}, &rbacv1.RoleBinding{})
			Expect(errors.IsNotFound(err)).To(BeTrue(),
				"the stale aianalysis KA client RoleBinding must be pruned; got err %v", err)
		})
	})

	// ======================================================================
	// 13. Spec-Hash Reconcile Optimization
	// ======================================================================

	Context("Spec-Hash Reconcile Optimization", func() {
		It("IT-AUDIT-515-DRIFT-001 [CM-6, SI-4]: repairs live Service metrics drift through Reconcile while preserving allocation and platform metadata", func() {
			createBYOSecrets(ctx)
			Expect(k8sClient.Create(ctx, newMinimalCR())).To(Succeed())
			r := reconcileToRunning(ctx)
			key := client.ObjectKey{Namespace: testNamespace, Name: "data-storage-service"}
			service := &corev1.Service{}
			Expect(k8sClient.Get(ctx, key, service)).To(Succeed())
			clusterIP, clusterIPs := service.Spec.ClusterIP, append([]string(nil), service.Spec.ClusterIPs...)
			hash := service.Annotations[resources.AnnotationSpecHash]
			service.Spec.Ports = []corev1.ServicePort{service.Spec.Ports[0]}
			service.Annotations["platform.example/marker"] = "retain"
			service.Labels["platform.example/marker"] = "retain"
			Expect(k8sClient.Update(ctx, service)).To(Succeed())
			_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: singletonKey()})
			Expect(err).NotTo(HaveOccurred())
			Expect(k8sClient.Get(ctx, key, service)).To(Succeed())
			Expect(service.Spec.Ports).To(ContainElement(And(HaveField("Name", "metrics"), HaveField("Port", int32(9090)))))
			Expect(service.Spec.ClusterIP).To(Equal(clusterIP))
			Expect(service.Spec.ClusterIPs).To(Equal(clusterIPs))
			Expect(service.Annotations).To(HaveKeyWithValue(resources.AnnotationSpecHash, hash))
			Expect(service.Annotations).To(HaveKeyWithValue("platform.example/marker", "retain"))
			Expect(service.Labels).To(HaveKeyWithValue("platform.example/marker", "retain"))
			rv := service.ResourceVersion
			_, err = r.Reconcile(ctx, reconcile.Request{NamespacedName: singletonKey()})
			Expect(err).NotTo(HaveOccurred())
			Expect(k8sClient.Get(ctx, key, service)).To(Succeed())
			Expect(service.ResourceVersion).To(Equal(rv), "normalization must not create an update loop")
		})

		It("should stamp spec-hash annotation on created resources", func() {
			createBYOSecrets(ctx)
			Expect(k8sClient.Create(ctx, newMinimalCR())).To(Succeed())
			reconcileToRunning(ctx)

			cm := &corev1.ConfigMap{}
			Expect(k8sClient.Get(ctx, types.NamespacedName{
				Name: "remediationorchestrator-config", Namespace: testNamespace,
			}, cm)).To(Succeed())
			Expect(cm.Annotations).To(HaveKey(resources.AnnotationSpecHash),
				"ConfigMap should have spec-hash annotation after creation")
			Expect(cm.Annotations[resources.AnnotationSpecHash]).NotTo(BeEmpty())
		})

		It("should skip update when hash matches (no drift)", func() {
			createBYOSecrets(ctx)
			Expect(k8sClient.Create(ctx, newMinimalCR())).To(Succeed())
			r := reconcileToRunning(ctx)

			cm := &corev1.ConfigMap{}
			Expect(k8sClient.Get(ctx, types.NamespacedName{
				Name: "remediationorchestrator-config", Namespace: testNamespace,
			}, cm)).To(Succeed())
			origRV := cm.ResourceVersion

			By("reconciling again without spec changes")
			_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: singletonKey()})
			Expect(err).NotTo(HaveOccurred())

			Expect(k8sClient.Get(ctx, types.NamespacedName{
				Name: "remediationorchestrator-config", Namespace: testNamespace,
			}, cm)).To(Succeed())
			Expect(cm.ResourceVersion).To(Equal(origRV),
				"ResourceVersion should not change when there is no drift")
		})

		It("should detect and correct out-of-band ConfigMap edits", func() {
			createBYOSecrets(ctx)
			Expect(k8sClient.Create(ctx, newMinimalCR())).To(Succeed())
			r := reconcileToRunning(ctx)

			cm := &corev1.ConfigMap{}
			Expect(k8sClient.Get(ctx, types.NamespacedName{
				Name: "remediationorchestrator-config", Namespace: testNamespace,
			}, cm)).To(Succeed())
			origHash := cm.Annotations[resources.AnnotationSpecHash]

			By("simulating an out-of-band edit")
			cm.Data["remediationorchestrator.yaml"] = tamperedConfigNoNewline
			cm.Annotations[resources.AnnotationSpecHash] = "stale-hash"
			Expect(k8sClient.Update(ctx, cm)).To(Succeed())

			By("reconciling to detect and correct the drift")
			_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: singletonKey()})
			Expect(err).NotTo(HaveOccurred())

			Expect(k8sClient.Get(ctx, types.NamespacedName{
				Name: "remediationorchestrator-config", Namespace: testNamespace,
			}, cm)).To(Succeed())
			Expect(cm.Data["remediationorchestrator.yaml"]).To(ContainSubstring("global: 1h"),
				"ConfigMap should be restored to the desired state")
			Expect(cm.Annotations[resources.AnnotationSpecHash]).To(Equal(origHash),
				"hash should be restored to the original value")
		})

		It("should update hash when CR spec changes", func() {
			createBYOSecrets(ctx)
			Expect(k8sClient.Create(ctx, newMinimalCR())).To(Succeed())
			r := reconcileToRunning(ctx)

			cm := &corev1.ConfigMap{}
			Expect(k8sClient.Get(ctx, types.NamespacedName{
				Name: "remediationorchestrator-config", Namespace: testNamespace,
			}, cm)).To(Succeed())
			oldHash := cm.Annotations[resources.AnnotationSpecHash]

			By("changing the CR spec")
			kn := &kubernautv1alpha2.Kubernaut{}
			Expect(k8sClient.Get(ctx, singletonKey(), kn)).To(Succeed())
			kn.Spec.RemediationOrchestrator.Timeouts.Global = "5h"
			Expect(k8sClient.Update(ctx, kn)).To(Succeed())

			By("reconciling to propagate the change")
			_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: singletonKey()})
			Expect(err).NotTo(HaveOccurred())

			Expect(k8sClient.Get(ctx, types.NamespacedName{
				Name: "remediationorchestrator-config", Namespace: testNamespace,
			}, cm)).To(Succeed())
			Expect(cm.Data["remediationorchestrator.yaml"]).To(ContainSubstring("global: 5h"))
			Expect(cm.Annotations[resources.AnnotationSpecHash]).NotTo(Equal(oldHash),
				"hash should change when spec changes")
		})
	})

	// ======================================================================
	// 14. TLS Profile Injection and ConfigMap-Hash Rollout
	// ======================================================================

	Context("TLS Profile Injection and ConfigMap-Hash Rollout", func() {
		It("should stamp configmap-hash annotation on Deployment pod templates", func() {
			createBYOSecrets(ctx)
			Expect(k8sClient.Create(ctx, newMinimalCR())).To(Succeed())
			reconcileToRunning(ctx)

			dep := &appsv1.Deployment{}
			Expect(k8sClient.Get(ctx, types.NamespacedName{
				Name: "gateway", Namespace: testNamespace,
			}, dep)).To(Succeed())

			podAnnotations := dep.Spec.Template.Annotations
			Expect(podAnnotations).To(HaveKey(resources.AnnotationConfigMapHash),
				"Deployment pod template should have configmap-hash annotation")
			Expect(podAnnotations[resources.AnnotationConfigMapHash]).NotTo(BeEmpty())
		})

		It("should update configmap-hash when a ConfigMap-affecting spec field changes", func() {
			createBYOSecrets(ctx)
			Expect(k8sClient.Create(ctx, newMinimalCR())).To(Succeed())
			r := reconcileToRunning(ctx)

			dep := &appsv1.Deployment{}
			Expect(k8sClient.Get(ctx, types.NamespacedName{
				Name: "remediationorchestrator-controller", Namespace: testNamespace,
			}, dep)).To(Succeed())
			oldHash := dep.Spec.Template.Annotations[resources.AnnotationConfigMapHash]
			Expect(oldHash).NotTo(BeEmpty())

			By("changing a spec field that alters the RO ConfigMap")
			kn := &kubernautv1alpha2.Kubernaut{}
			Expect(k8sClient.Get(ctx, singletonKey(), kn)).To(Succeed())
			kn.Spec.RemediationOrchestrator.Timeouts.Global = "99h"
			Expect(k8sClient.Update(ctx, kn)).To(Succeed())

			By("reconciling to propagate")
			_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: singletonKey()})
			Expect(err).NotTo(HaveOccurred())

			Expect(k8sClient.Get(ctx, types.NamespacedName{
				Name: "remediationorchestrator-controller", Namespace: testNamespace,
			}, dep)).To(Succeed())
			newHash := dep.Spec.Template.Annotations[resources.AnnotationConfigMapHash]
			Expect(newHash).NotTo(Equal(oldHash),
				"configmap-hash should change when the underlying ConfigMap content changes")
		})

		It("should gracefully skip TLS profile on non-OCP clusters (no tlsProfile in ConfigMaps)", func() {
			createBYOSecrets(ctx)
			Expect(k8sClient.Create(ctx, newMinimalCR())).To(Succeed())
			reconcileToRunning(ctx)

			cm := &corev1.ConfigMap{}
			Expect(k8sClient.Get(ctx, types.NamespacedName{
				Name: "gateway-config", Namespace: testNamespace,
			}, cm)).To(Succeed())
			Expect(cm.Data["config.yaml"]).NotTo(ContainSubstring("tlsProfile"),
				"tlsProfile should be omitted when the APIServer CR is not available")
		})
	})

	// ======================================================================
	// 15. Deletion Cleanup Completeness
	// ======================================================================

	Context("Deletion Cleanup Completeness", func() {
		It("should clean up all resource categories on deletion including webhooks and workflow namespace resources", func() {
			createBYOSecrets(ctx)
			Expect(k8sClient.Create(ctx, newMinimalCR())).To(Succeed())
			r := reconcileToRunning(ctx)

			ns := testNamespace

			By("verifying webhook configurations exist")
			mwcName := ns + "-authwebhook-mutating"
			vwcName := ns + "-authwebhook-validating"
			preMWC := &admissionregistrationv1.MutatingWebhookConfiguration{}
			Expect(k8sClient.Get(ctx, types.NamespacedName{Name: mwcName}, preMWC)).To(Succeed(),
				"MutatingWebhookConfiguration should exist before deletion")
			preVWC := &admissionregistrationv1.ValidatingWebhookConfiguration{}
			Expect(k8sClient.Get(ctx, types.NamespacedName{Name: vwcName}, preVWC)).To(Succeed(),
				"ValidatingWebhookConfiguration should exist before deletion")

			By("verifying workflow namespace resources exist")
			wfNsName := resources.DefaultWorkflowNamespace
			wfSAList := &corev1.ServiceAccountList{}
			Expect(k8sClient.List(ctx, wfSAList,
				client.InNamespace(wfNsName),
				client.MatchingLabels{"app.kubernetes.io/managed-by": "kubernaut-operator"},
			)).To(Succeed())
			Expect(wfSAList.Items).NotTo(BeEmpty(), "workflow runner SA should exist before deletion")

			wfRoleList := &rbacv1.RoleList{}
			Expect(k8sClient.List(ctx, wfRoleList,
				client.InNamespace(wfNsName),
				client.MatchingLabels{"app.kubernetes.io/managed-by": "kubernaut-operator"},
			)).To(Succeed())
			Expect(wfRoleList.Items).NotTo(BeEmpty(), "workflow roles should exist before deletion")

			By("preventing namespace deletion for envtest stability")
			stripWorkflowNamespaceCreatedByAnnotation(ctx)

			By("deleting the CR")
			kn := &kubernautv1alpha2.Kubernaut{}
			Expect(k8sClient.Get(ctx, singletonKey(), kn)).To(Succeed())
			Expect(k8sClient.Delete(ctx, kn)).To(Succeed())

			By("reconciling the deletion")
			_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: singletonKey()})
			Expect(err).NotTo(HaveOccurred())

			By("verifying ClusterRoles are cleaned up")
			crList := &rbacv1.ClusterRoleList{}
			Expect(k8sClient.List(ctx, crList, client.MatchingLabels{
				"app.kubernetes.io/managed-by": "kubernaut-operator",
			})).To(Succeed())
			Expect(crList.Items).To(BeEmpty(), "all operator-managed ClusterRoles should be deleted")

			By("verifying CRBs are cleaned up")
			crbList := &rbacv1.ClusterRoleBindingList{}
			Expect(k8sClient.List(ctx, crbList, client.MatchingLabels{
				"app.kubernetes.io/managed-by": "kubernaut-operator",
			})).To(Succeed())
			Expect(crbList.Items).To(BeEmpty(), "all operator-managed CRBs should be deleted")

			By("verifying MutatingWebhookConfiguration is cleaned up")
			mwc := &admissionregistrationv1.MutatingWebhookConfiguration{}
			err = k8sClient.Get(ctx, types.NamespacedName{Name: mwcName}, mwc)
			Expect(errors.IsNotFound(err)).To(BeTrue(),
				"MutatingWebhookConfiguration should be deleted")

			By("verifying ValidatingWebhookConfiguration is cleaned up")
			vwc := &admissionregistrationv1.ValidatingWebhookConfiguration{}
			err = k8sClient.Get(ctx, types.NamespacedName{Name: vwcName}, vwc)
			Expect(errors.IsNotFound(err)).To(BeTrue(),
				"ValidatingWebhookConfiguration should be deleted")

			By("verifying workflow namespace roles are cleaned up")
			Expect(k8sClient.List(ctx, wfRoleList,
				client.InNamespace(wfNsName),
				client.MatchingLabels{"app.kubernetes.io/managed-by": "kubernaut-operator"},
			)).To(Succeed())
			Expect(wfRoleList.Items).To(BeEmpty(),
				"workflow namespace roles should be deleted")

			By("verifying workflow namespace SAs are cleaned up")
			Expect(k8sClient.List(ctx, wfSAList,
				client.InNamespace(wfNsName),
				client.MatchingLabels{"app.kubernetes.io/managed-by": "kubernaut-operator"},
			)).To(Succeed())
			Expect(wfSAList.Items).To(BeEmpty(),
				"workflow namespace SAs should be deleted")
		})
	})

	// ======================================================================
	// 16. ConfigMap Drift Detection (Issue #16, TDD Red — Phase 1)
	// ======================================================================

	Context("ConfigMap Drift Detection", func() {
		BeforeEach(func() {
			deleteCRIfExists(ctx)
			cleanupNamespacedResources(ctx)
			deleteBYOSecrets(ctx)
		})
		AfterEach(func() {
			deleteCRIfExists(ctx)
			cleanupNamespacedResources(ctx)
		})

		It("D1-I: should restore ConfigMap data when annotation is preserved but data is tampered", func() {
			createBYOSecrets(ctx)
			Expect(k8sClient.Create(ctx, newMinimalCR())).To(Succeed())
			r := reconcileToRunning(ctx)

			cm := &corev1.ConfigMap{}
			cmKey := types.NamespacedName{Name: "workflowexecution-config", Namespace: testNamespace}
			Expect(k8sClient.Get(ctx, cmKey, cm)).To(Succeed())

			origData := cm.Data["workflowexecution.yaml"]
			origHash := cm.Annotations[resources.AnnotationSpecHash]
			Expect(origData).NotTo(BeEmpty())
			Expect(origHash).NotTo(BeEmpty())

			By("simulating external actor modifying data but PRESERVING the spec-hash annotation")
			cm.Data["workflowexecution.yaml"] = tamperedConfigYAML
			Expect(k8sClient.Update(ctx, cm)).To(Succeed())

			By("verifying annotation is still the original hash (simulates the issue)")
			Expect(k8sClient.Get(ctx, cmKey, cm)).To(Succeed())
			Expect(cm.Annotations[resources.AnnotationSpecHash]).To(Equal(origHash))
			Expect(cm.Data["workflowexecution.yaml"]).To(Equal(tamperedConfigYAML))

			By("reconciling — operator should detect content drift and restore")
			_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: singletonKey()})
			Expect(err).NotTo(HaveOccurred())

			By("verifying data is restored to operator-desired state")
			Expect(k8sClient.Get(ctx, cmKey, cm)).To(Succeed())
			Expect(cm.Data["workflowexecution.yaml"]).To(Equal(origData),
				"ConfigMap data should be restored after annotation-preserved tampering")
		})

		It("D4-I: should not update ConfigMap when annotation and content both match (regression guard)", func() {
			createBYOSecrets(ctx)
			Expect(k8sClient.Create(ctx, newMinimalCR())).To(Succeed())
			r := reconcileToRunning(ctx)

			cm := &corev1.ConfigMap{}
			cmKey := types.NamespacedName{Name: "workflowexecution-config", Namespace: testNamespace}
			Expect(k8sClient.Get(ctx, cmKey, cm)).To(Succeed())
			origRV := cm.ResourceVersion

			By("reconciling again without any external changes")
			_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: singletonKey()})
			Expect(err).NotTo(HaveOccurred())

			Expect(k8sClient.Get(ctx, cmKey, cm)).To(Succeed())
			Expect(cm.ResourceVersion).To(Equal(origRV),
				"ResourceVersion should not change when there is no drift")
		})
	})

	// ======================================================================
	// 17. AnsibleReady Condition Lifecycle (Issue #17, TDD Red — Phase 4)
	// ======================================================================

	Context("AnsibleReady Condition Lifecycle", func() {
		const ansibleSecretName = "ansible-token"

		BeforeEach(func() {
			deleteCRIfExists(ctx)
			cleanupNamespacedResources(ctx)
			deleteBYOSecrets(ctx)
			deleteAnsibleSecret(ctx, ansibleSecretName)
		})
		AfterEach(func() {
			deleteCRIfExists(ctx)
			cleanupNamespacedResources(ctx)
			deleteAnsibleSecret(ctx, ansibleSecretName)
		})

		It("A1: should set AnsibleReady=True/Disabled when ansible is not enabled", func() {
			createBYOSecrets(ctx)
			cr := newMinimalCR()
			cr.Spec.WorkflowExecution.Ansible.Enabled = false
			Expect(k8sClient.Create(ctx, cr)).To(Succeed())

			reconcileToRunning(ctx)

			kn := &kubernautv1alpha2.Kubernaut{}
			Expect(k8sClient.Get(ctx, singletonKey(), kn)).To(Succeed())

			cond := findCondition(kn.Status.Conditions, kubernautv1alpha2.ConditionAnsibleReady)
			Expect(cond).NotTo(BeNil(), "AnsibleReady condition should be present")
			Expect(cond.Status).To(Equal(metav1.ConditionTrue))
			Expect(cond.Reason).To(Equal("Disabled"))
		})

		It("A2: should set AnsibleReady=True/Ready when ansible is enabled with valid token Secret", func() {
			createBYOSecrets(ctx)
			createAnsibleSecret(ctx, ansibleSecretName, "token", "my-token-value")
			cr := newCRWithAnsibleEnabled(ansibleSecretName)
			Expect(k8sClient.Create(ctx, cr)).To(Succeed())

			reconcileToRunning(ctx)

			kn := &kubernautv1alpha2.Kubernaut{}
			Expect(k8sClient.Get(ctx, singletonKey(), kn)).To(Succeed())

			cond := findCondition(kn.Status.Conditions, kubernautv1alpha2.ConditionAnsibleReady)
			Expect(cond).NotTo(BeNil(), "AnsibleReady condition should be present")
			Expect(cond.Status).To(Equal(metav1.ConditionTrue))
			Expect(cond.Reason).To(Equal("Ready"))
		})

		It("A3: should set AnsibleReady=False/TokenSecretNotFound when Secret does not exist", func() {
			createBYOSecrets(ctx)
			cr := newCRWithAnsibleEnabled("nonexistent-secret")
			Expect(k8sClient.Create(ctx, cr)).To(Succeed())

			reconcileToRunning(ctx)

			kn := &kubernautv1alpha2.Kubernaut{}
			Expect(k8sClient.Get(ctx, singletonKey(), kn)).To(Succeed())

			cond := findCondition(kn.Status.Conditions, kubernautv1alpha2.ConditionAnsibleReady)
			Expect(cond).NotTo(BeNil(), "AnsibleReady condition should be present")
			Expect(cond.Status).To(Equal(metav1.ConditionFalse))
			Expect(cond.Reason).To(Equal("TokenSecretNotFound"))
		})

		It("A4: should set AnsibleReady=False/TokenKeyMissing when Secret lacks the expected key", func() {
			createBYOSecrets(ctx)
			createAnsibleSecret(ctx, ansibleSecretName, "wrong-key", "value")
			cr := newCRWithAnsibleEnabled(ansibleSecretName)
			Expect(k8sClient.Create(ctx, cr)).To(Succeed())

			reconcileToRunning(ctx)

			kn := &kubernautv1alpha2.Kubernaut{}
			Expect(k8sClient.Get(ctx, singletonKey(), kn)).To(Succeed())

			cond := findCondition(kn.Status.Conditions, kubernautv1alpha2.ConditionAnsibleReady)
			Expect(cond).NotTo(BeNil(), "AnsibleReady condition should be present")
			Expect(cond.Status).To(Equal(metav1.ConditionFalse))
			Expect(cond.Reason).To(Equal("TokenKeyMissing"))
		})

		It("A5: should set AnsibleReady=False/TokenSecretNotFound when tokenSecretRef is nil", func() {
			createBYOSecrets(ctx)
			cr := newMinimalCR()
			cr.Spec.WorkflowExecution.Ansible.Enabled = true
			cr.Spec.WorkflowExecution.Ansible.APIURL = testAwxAPIURL
			cr.Spec.WorkflowExecution.Ansible.TokenSecretRef = nil
			Expect(k8sClient.Create(ctx, cr)).To(Succeed())

			reconcileToRunning(ctx)

			kn := &kubernautv1alpha2.Kubernaut{}
			Expect(k8sClient.Get(ctx, singletonKey(), kn)).To(Succeed())

			cond := findCondition(kn.Status.Conditions, kubernautv1alpha2.ConditionAnsibleReady)
			Expect(cond).NotTo(BeNil(), "AnsibleReady condition should be present")
			Expect(cond.Status).To(Equal(metav1.ConditionFalse))
			Expect(cond.Reason).To(Equal("TokenSecretNotFound"))
		})

		It("A6: should recover AnsibleReady to True when Secret is created after initial failure", func() {
			createBYOSecrets(ctx)
			cr := newCRWithAnsibleEnabled(ansibleSecretName)
			Expect(k8sClient.Create(ctx, cr)).To(Succeed())

			r := reconcileToRunning(ctx)

			By("verifying initially False")
			kn := &kubernautv1alpha2.Kubernaut{}
			Expect(k8sClient.Get(ctx, singletonKey(), kn)).To(Succeed())
			cond := findCondition(kn.Status.Conditions, kubernautv1alpha2.ConditionAnsibleReady)
			Expect(cond).NotTo(BeNil())
			Expect(cond.Status).To(Equal(metav1.ConditionFalse))

			By("creating the Secret")
			createAnsibleSecret(ctx, ansibleSecretName, "token", "my-token")

			By("re-reconciling (simulates periodic requeue)")
			_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: singletonKey()})
			Expect(err).NotTo(HaveOccurred())

			By("verifying recovery")
			Expect(k8sClient.Get(ctx, singletonKey(), kn)).To(Succeed())
			cond = findCondition(kn.Status.Conditions, kubernautv1alpha2.ConditionAnsibleReady)
			Expect(cond).NotTo(BeNil())
			Expect(cond.Status).To(Equal(metav1.ConditionTrue))
			Expect(cond.Reason).To(Equal("Ready"))
		})

		It("A7: should reach PhaseRunning even when AnsibleReady=False (non-blocking)", func() {
			createBYOSecrets(ctx)
			cr := newCRWithAnsibleEnabled("nonexistent-secret")
			Expect(k8sClient.Create(ctx, cr)).To(Succeed())

			reconcileToRunning(ctx)

			kn := &kubernautv1alpha2.Kubernaut{}
			Expect(k8sClient.Get(ctx, singletonKey(), kn)).To(Succeed())
			Expect(kn.Status.Phase).To(Equal(kubernautv1alpha2.PhaseRunning),
				"PhaseRunning must be reached even when AnsibleReady is False")

			cond := findCondition(kn.Status.Conditions, kubernautv1alpha2.ConditionAnsibleReady)
			Expect(cond).NotTo(BeNil())
			Expect(cond.Status).To(Equal(metav1.ConditionFalse))
		})

		It("A6b: should flip AnsibleReady to False when a previously valid Secret is deleted", func() {
			createBYOSecrets(ctx)
			createAnsibleSecret(ctx, ansibleSecretName, "token", "my-token")
			cr := newCRWithAnsibleEnabled(ansibleSecretName)
			Expect(k8sClient.Create(ctx, cr)).To(Succeed())

			r := reconcileToRunning(ctx)

			By("verifying initially True/Ready")
			kn := &kubernautv1alpha2.Kubernaut{}
			Expect(k8sClient.Get(ctx, singletonKey(), kn)).To(Succeed())
			cond := findCondition(kn.Status.Conditions, kubernautv1alpha2.ConditionAnsibleReady)
			Expect(cond).NotTo(BeNil())
			Expect(cond.Status).To(Equal(metav1.ConditionTrue))

			By("deleting the Secret")
			deleteAnsibleSecret(ctx, ansibleSecretName)

			By("re-reconciling")
			_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: singletonKey()})
			Expect(err).NotTo(HaveOccurred())

			By("verifying condition flipped to False")
			Expect(k8sClient.Get(ctx, singletonKey(), kn)).To(Succeed())
			cond = findCondition(kn.Status.Conditions, kubernautv1alpha2.ConditionAnsibleReady)
			Expect(cond).NotTo(BeNil())
			Expect(cond.Status).To(Equal(metav1.ConditionFalse))
			Expect(cond.Reason).To(Equal("TokenSecretNotFound"))
		})

		It("A8: should emit AnsibleConfigInvalid event when Secret is missing", func() {
			createBYOSecrets(ctx)
			cr := newCRWithAnsibleEnabled("nonexistent-secret")
			Expect(k8sClient.Create(ctx, cr)).To(Succeed())

			r := reconcileToRunning(ctx)

			recorder := r.Recorder.(*events.FakeRecorder)
			var collected []string
		drain:
			for {
				select {
				case ev := <-recorder.Events:
					collected = append(collected, ev)
				default:
					break drain
				}
			}

			Expect(collected).To(ContainElement(ContainSubstring("AnsibleConfigInvalid")))
		})
	})

	// ======================================================================
	// 18. AlertManagerAuthConfigured Condition Lifecycle (#377)
	// ======================================================================

	Context("AlertManagerAuthConfigured Condition Lifecycle", func() {
		const amTokenSecretName = "alertmanager-gateway-token"

		AfterEach(func() {
			deleteAnsibleSecret(ctx, amTokenSecretName) // generic Secret delete-by-name helper
		})

		It("AM1 [CM-6]: sets AlertManagerAuthConfigured=False/SecretNameNotConfigured "+
			"when Gateway authentication is enabled and tokenSecretName is unset", func() {
			createBYOSecrets(ctx)
			cr := newMinimalCR()
			cr.Spec.Gateway.Auth.Enabled = ptr.To(true)
			Expect(cr.Spec.Gateway.Auth.AlertManager.TokenSecretName).To(BeEmpty())
			Expect(k8sClient.Create(ctx, cr)).To(Succeed())

			reconcileToRunning(ctx)

			kn := &kubernautv1alpha2.Kubernaut{}
			Expect(k8sClient.Get(ctx, singletonKey(), kn)).To(Succeed())

			cond := findCondition(kn.Status.Conditions, kubernautv1alpha2.ConditionAlertManagerAuthConfigured)
			Expect(cond).NotTo(BeNil(), "AlertManagerAuthConfigured condition should be present")
			Expect(cond.Status).To(Equal(metav1.ConditionFalse))
			Expect(cond.Reason).To(Equal("SecretNameNotConfigured"))
		})

		It("AM2 [CM-6]: sets AlertManagerAuthConfigured=True/Ready when the field is set "+
			"and the referenced Secret has a token key", func() {
			createBYOSecrets(ctx)
			createAnsibleSecret(ctx, amTokenSecretName, "token", "my-token-value")
			cr := newMinimalCR()
			cr.Spec.Gateway.Auth.Enabled = ptr.To(true)
			cr.Spec.Gateway.Auth.AlertManager.TokenSecretName = amTokenSecretName
			Expect(k8sClient.Create(ctx, cr)).To(Succeed())

			reconcileToRunning(ctx)

			kn := &kubernautv1alpha2.Kubernaut{}
			Expect(k8sClient.Get(ctx, singletonKey(), kn)).To(Succeed())

			cond := findCondition(kn.Status.Conditions, kubernautv1alpha2.ConditionAlertManagerAuthConfigured)
			Expect(cond).NotTo(BeNil())
			Expect(cond.Status).To(Equal(metav1.ConditionTrue))
			Expect(cond.Reason).To(Equal("Ready"))
		})

		It("AM3 [CM-6]: sets AlertManagerAuthConfigured=False/TokenSecretNotFound "+
			"when the referenced Secret does not exist", func() {
			createBYOSecrets(ctx)
			cr := newMinimalCR()
			cr.Spec.Gateway.Auth.Enabled = ptr.To(true)
			cr.Spec.Gateway.Auth.AlertManager.TokenSecretName = "nonexistent-secret"
			Expect(k8sClient.Create(ctx, cr)).To(Succeed())

			reconcileToRunning(ctx)

			kn := &kubernautv1alpha2.Kubernaut{}
			Expect(k8sClient.Get(ctx, singletonKey(), kn)).To(Succeed())

			cond := findCondition(kn.Status.Conditions, kubernautv1alpha2.ConditionAlertManagerAuthConfigured)
			Expect(cond).NotTo(BeNil())
			Expect(cond.Status).To(Equal(metav1.ConditionFalse))
			Expect(cond.Reason).To(Equal("TokenSecretNotFound"))
		})

		It("AM4 [CM-6]: sets AlertManagerAuthConfigured=False/TokenKeyMissing "+
			"when the Secret lacks the \"token\" key", func() {
			createBYOSecrets(ctx)
			createAnsibleSecret(ctx, amTokenSecretName, "wrong-key", "value")
			cr := newMinimalCR()
			cr.Spec.Gateway.Auth.Enabled = ptr.To(true)
			cr.Spec.Gateway.Auth.AlertManager.TokenSecretName = amTokenSecretName
			Expect(k8sClient.Create(ctx, cr)).To(Succeed())

			reconcileToRunning(ctx)

			kn := &kubernautv1alpha2.Kubernaut{}
			Expect(k8sClient.Get(ctx, singletonKey(), kn)).To(Succeed())

			cond := findCondition(kn.Status.Conditions, kubernautv1alpha2.ConditionAlertManagerAuthConfigured)
			Expect(cond).NotTo(BeNil())
			Expect(cond.Status).To(Equal(metav1.ConditionFalse))
			Expect(cond.Reason).To(Equal("TokenKeyMissing"))
		})

		It("AM5: reaches PhaseRunning with default-disabled Gateway authentication (non-blocking, CA-8)", func() {
			createBYOSecrets(ctx)
			cr := newMinimalCR()
			Expect(k8sClient.Create(ctx, cr)).To(Succeed())

			reconcileToRunning(ctx)

			kn := &kubernautv1alpha2.Kubernaut{}
			Expect(k8sClient.Get(ctx, singletonKey(), kn)).To(Succeed())
			Expect(kn.Status.Phase).To(Equal(kubernautv1alpha2.PhaseRunning),
				"PhaseRunning must be reached with the minimal default-disabled auth configuration")

			cond := findCondition(kn.Status.Conditions, kubernautv1alpha2.ConditionAlertManagerAuthConfigured)
			Expect(cond).NotTo(BeNil())
			Expect(cond.Status).To(Equal(metav1.ConditionTrue))
			Expect(cond.Reason).To(Equal(ReasonAlertManagerAuthDisabled))
		})

		It("IT-539-GW-AUTH-CONDITION [AC-3, CM-6; ASVS v5.0.0-V8.3.1, v5.0.0-V16.5.2]: exposes an explicit authentication disablement without a missing-credential warning", func() {
			createBYOSecrets(ctx)
			cr := newMinimalCR()
			enabled := false
			cr.Spec.Gateway.Auth.Enabled = &enabled
			cr.Spec.Gateway.Auth.AlertManager.TokenSecretName = amTokenSecretName
			Expect(k8sClient.Create(ctx, cr)).To(Succeed())

			reconcileToRunning(ctx)

			kn := &kubernautv1alpha2.Kubernaut{}
			Expect(k8sClient.Get(ctx, singletonKey(), kn)).To(Succeed())
			cond := findCondition(kn.Status.Conditions, kubernautv1alpha2.ConditionAlertManagerAuthConfigured)
			Expect(cond).NotTo(BeNil())
			Expect(cond.Status).To(Equal(metav1.ConditionTrue))
			Expect(cond.Reason).To(Equal(ReasonAlertManagerAuthDisabled))
			Expect(cond.Message).To(ContainSubstring("set spec.gateway.auth.enabled=true"))
		})
	})

	Context("Wiring Verification — Hostname Validation via Reconcile", func() {
		BeforeEach(func() {
			deleteCRIfExists(ctx)
			cleanupNamespacedResources(ctx)
		})
		AfterEach(func() {
			deleteCRIfExists(ctx)
			cleanupNamespacedResources(ctx)
		})

		It("should reject a CR with an invalid PostgreSQL hostname", func() {
			cr := newMinimalCR()
			cr.Spec.PostgreSQL.Host = "host;rm -rf /"
			Expect(k8sClient.Create(ctx, cr)).To(Succeed())
			createBYOSecrets(ctx)

			r := newReconciler()
			By("reconcile 1: add finalizer")
			_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: singletonKey()})
			Expect(err).NotTo(HaveOccurred())

			By("reconcile 2: validate — should fail on hostname")
			result, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: singletonKey()})
			Expect(err).NotTo(HaveOccurred())
			Expect(result.RequeueAfter).To(Equal(30 * time.Second))

			kn := &kubernautv1alpha2.Kubernaut{}
			Expect(k8sClient.Get(ctx, singletonKey(), kn)).To(Succeed())
			Expect(kn.Status.Phase).To(Equal(kubernautv1alpha2.PhaseError))

			cond := findCondition(kn.Status.Conditions, kubernautv1alpha2.ConditionBYOValidated)
			Expect(cond).NotTo(BeNil())
			Expect(cond.Status).To(Equal(metav1.ConditionFalse))
			Expect(cond.Reason).To(Equal("PostgreSQLHostInvalid"))
		})

		It("should reject a CR with an invalid Valkey hostname", func() {
			cr := newMinimalCR()
			cr.Spec.Valkey.Host = "host user=admin"
			Expect(k8sClient.Create(ctx, cr)).To(Succeed())
			createBYOSecrets(ctx)

			r := newReconciler()
			_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: singletonKey()})
			Expect(err).NotTo(HaveOccurred())

			result, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: singletonKey()})
			Expect(err).NotTo(HaveOccurred())
			Expect(result.RequeueAfter).To(Equal(30 * time.Second))

			kn := &kubernautv1alpha2.Kubernaut{}
			Expect(k8sClient.Get(ctx, singletonKey(), kn)).To(Succeed())
			Expect(kn.Status.Phase).To(Equal(kubernautv1alpha2.PhaseError))

			cond := findCondition(kn.Status.Conditions, kubernautv1alpha2.ConditionBYOValidated)
			Expect(cond).NotTo(BeNil())
			Expect(cond.Status).To(Equal(metav1.ConditionFalse))
			Expect(cond.Reason).To(Equal("ValkeyHostInvalid"))
		})
	})

	Context("Wiring Verification — APIServer Watch Handler", func() {
		BeforeEach(func() {
			deleteCRIfExists(ctx)
			cleanupNamespacedResources(ctx)
		})
		AfterEach(func() {
			deleteCRIfExists(ctx)
			cleanupNamespacedResources(ctx)
		})

		It("should return reconcile requests for existing Kubernaut CRs", func() {
			cr := newMinimalCR()
			Expect(k8sClient.Create(ctx, cr)).To(Succeed())

			r := newReconciler()
			reqs := r.apiServerToKubernaut(ctx, &configv1.APIServer{})
			Expect(reqs).To(HaveLen(1))
			Expect(reqs[0].NamespacedName).To(Equal(singletonKey()))
		})

		It("should return empty list when no Kubernaut CRs exist", func() {
			r := newReconciler()
			reqs := r.apiServerToKubernaut(ctx, &configv1.APIServer{})
			Expect(reqs).To(BeEmpty())
		})
	})

	Context("Wiring Verification — Event Recorder Assertions", func() {
		BeforeEach(func() {
			deleteCRIfExists(ctx)
			cleanupNamespacedResources(ctx)
			deleteBYOSecrets(ctx)
		})
		AfterEach(func() {
			deleteCRIfExists(ctx)
			cleanupNamespacedResources(ctx)
		})

		It("should emit MigrationComplete and ManifestsApplied events during reconcileToRunning", func() {
			createBYOSecrets(ctx)
			Expect(k8sClient.Create(ctx, newMinimalCR())).To(Succeed())

			r := reconcileToRunning(ctx)

			recorder := r.Recorder.(*events.FakeRecorder)
			var collected []string
		drain:
			for {
				select {
				case ev := <-recorder.Events:
					collected = append(collected, ev)
				default:
					break drain
				}
			}

			Expect(collected).To(ContainElement("Normal MigrationComplete Database migration job succeeded"))
			Expect(collected).To(ContainElement("Normal ManifestsApplied All service manifests applied"))
		})

		It("should emit CleanupComplete event on successful deletion", func() {
			createBYOSecrets(ctx)
			Expect(k8sClient.Create(ctx, newMinimalCR())).To(Succeed())

			r := reconcileToRunning(ctx)

			By("preventing namespace deletion for envtest stability")
			stripWorkflowNamespaceCreatedByAnnotation(ctx)

			kn := &kubernautv1alpha2.Kubernaut{}
			Expect(k8sClient.Get(ctx, singletonKey(), kn)).To(Succeed())
			Expect(k8sClient.Delete(ctx, kn)).To(Succeed())

			_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: singletonKey()})
			Expect(err).NotTo(HaveOccurred())

			recorder := r.Recorder.(*events.FakeRecorder)
			var collected []string
		drain:
			for {
				select {
				case ev := <-recorder.Events:
					collected = append(collected, ev)
				default:
					break drain
				}
			}

			Expect(collected).To(ContainElement("Normal CleanupComplete Cluster-scoped resources cleaned up"))
		})
	})

	Context("Wiring Verification — Finalizer Cleanup Retention", func() {
		BeforeEach(func() {
			deleteCRIfExists(ctx)
			cleanupNamespacedResources(ctx)
			deleteBYOSecrets(ctx)
		})
		AfterEach(func() {
			deleteCRIfExists(ctx)
			cleanupNamespacedResources(ctx)
		})

		It("IT-OWN-514-022 [AC-6, CM-3; SOC2 CC6.6] retains the finalizer and retries when cleanup fails", func() {
			createBYOSecrets(ctx)
			Expect(k8sClient.Create(ctx, newMinimalCR())).To(Succeed())

			r := newReconciler()

			By("reconcile 1: add finalizer")
			_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: singletonKey()})
			Expect(err).NotTo(HaveOccurred())

			By("creating an owned ClusterRole so the injected delete failure exercises cleanup")
			owned := resources.ClusterRoles(newMinimalCR(), newMinimalCR())[0]
			Expect(k8sClient.Create(ctx, owned)).To(Succeed())
			DeferCleanup(func() { Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, owned))).To(Succeed()) })

			By("swapping client to one that fails on Delete for ClusterRoles")
			r.Client = &deleteFailingClient{Client: k8sClient}

			By("deleting the CR")
			kn := &kubernautv1alpha2.Kubernaut{}
			Expect(k8sClient.Get(ctx, singletonKey(), kn)).To(Succeed())
			Expect(k8sClient.Delete(ctx, kn)).To(Succeed())
			stripWorkflowNamespaceCreatedByAnnotation(ctx)

			By("reconciling deletion — should retain the finalizer and return a retryable cleanup error")
			r.Client = &deleteFailingClient{Client: k8sClient}
			result, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: singletonKey()})
			Expect(err).To(MatchError(ContainSubstring("cluster-scoped cleanup")))
			Expect(result.RequeueAfter).To(BeNumerically(">", 0))

			By("verifying the CR and finalizer remain")
			Expect(k8sClient.Get(ctx, singletonKey(), kn)).To(Succeed())
			Expect(controllerutil.ContainsFinalizer(kn, kubernautv1alpha2.FinalizerName)).To(BeTrue())
			Expect(kn.DeletionTimestamp).NotTo(BeNil())

			By("verifying the cleanup failure warning event")
			recorder := r.Recorder.(*events.FakeRecorder)
			var collected []string
		drain:
			for {
				select {
				case ev := <-recorder.Events:
					collected = append(collected, ev)
				default:
					break drain
				}
			}
			Expect(collected).To(ContainElement(ContainSubstring("Warning CleanupFailed")))
		})
	})

	// ======================================================================
	// RBAC Condition Accuracy
	// ======================================================================

	Context("RBAC Condition Accuracy", func() {
		BeforeEach(func() {
			deleteCRIfExists(ctx)
			cleanupNamespacedResources(ctx)
			deleteBYOSecrets(ctx)
			cleanupClusterScoped(ctx)
		})
		AfterEach(func() {
			deleteCRIfExists(ctx)
			cleanupNamespacedResources(ctx)
			cleanupClusterScoped(ctx)
		})

		It("should set RBACProvisioned=False when RBAC apply fails", func() {
			createBYOSecrets(ctx)
			Expect(k8sClient.Create(ctx, newMinimalCR())).To(Succeed())

			r := newReconciler()
			By("reconcile 1: add finalizer")
			_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: singletonKey()})
			Expect(err).NotTo(HaveOccurred())

			By("reconcile 2: validate + start migration")
			_, err = r.Reconcile(ctx, reconcile.Request{NamespacedName: singletonKey()})
			Expect(err).NotTo(HaveOccurred())

			By("marking migration Job complete")
			markMigrationJobComplete(ctx)

			By("injecting a client that fails on ClusterRole create/update")
			r.Client = &rbacCreateFailingClient{Client: k8sClient}

			By("reconcile 3: migration complete + deploy — RBAC should fail")
			_, err = r.Reconcile(ctx, reconcile.Request{NamespacedName: singletonKey()})
			Expect(err).To(HaveOccurred())

			By("restoring real client to read status")
			r.Client = k8sClient
			kn := &kubernautv1alpha2.Kubernaut{}
			Expect(k8sClient.Get(ctx, singletonKey(), kn)).To(Succeed())

			cond := findCondition(kn.Status.Conditions, kubernautv1alpha2.ConditionRBACProvisioned)
			Expect(cond).NotTo(BeNil(), "RBACProvisioned condition should exist")
			Expect(cond.Status).To(Equal(metav1.ConditionFalse))
			Expect(cond.Reason).To(Equal(ReasonRBACApplyFailed))

			By("verifying Warning event was emitted")
			recorder := r.Recorder.(*events.FakeRecorder)
			var collected []string
		drainRBAC:
			for {
				select {
				case ev := <-recorder.Events:
					collected = append(collected, ev)
				default:
					break drainRBAC
				}
			}
			found := false
			for _, ev := range collected {
				if strings.Contains(ev, "RBACApplyFailed") && strings.Contains(ev, "Warning") {
					found = true
					break
				}
			}
			Expect(found).To(BeTrue(), "expected Warning RBACApplyFailed event, got: %v", collected)
		})

		It("should set AdditionalRBACBound=False when referenced ClusterRoles do not exist", func() {
			createBYOSecrets(ctx)
			cr := newMinimalCR()
			cr.Spec.AdditionalClusterRoles = []string{"nonexistent-cluster-role"}
			Expect(k8sClient.Create(ctx, cr)).To(Succeed())

			reconcileToDeployPhase(ctx)

			kn := &kubernautv1alpha2.Kubernaut{}
			Expect(k8sClient.Get(ctx, singletonKey(), kn)).To(Succeed())

			cond := findCondition(kn.Status.Conditions, kubernautv1alpha2.ConditionAdditionalRBACBound)
			Expect(cond).NotTo(BeNil(), "AdditionalRBACBound condition should exist")
			Expect(cond.Status).To(Equal(metav1.ConditionFalse))
			Expect(cond.Reason).To(Equal(ReasonAdditionalRBACPartialBound))
			Expect(cond.Message).To(ContainSubstring("nonexistent-cluster-role"))
		})

		It("should set AdditionalRBACBound=True when referenced ClusterRoles exist", func() {
			createBYOSecrets(ctx)
			existingCR := &rbacv1.ClusterRole{
				ObjectMeta: metav1.ObjectMeta{Name: "test-extra-role"},
				Rules:      []rbacv1.PolicyRule{{APIGroups: []string{""}, Resources: []string{"pods"}, Verbs: []string{"get"}}},
			}
			Expect(k8sClient.Create(ctx, existingCR)).To(Succeed())
			defer func() { _ = k8sClient.Delete(ctx, existingCR) }()

			cr := newMinimalCR()
			cr.Spec.AdditionalClusterRoles = []string{"test-extra-role"}
			Expect(k8sClient.Create(ctx, cr)).To(Succeed())

			reconcileToDeployPhase(ctx)

			kn := &kubernautv1alpha2.Kubernaut{}
			Expect(k8sClient.Get(ctx, singletonKey(), kn)).To(Succeed())

			cond := findCondition(kn.Status.Conditions, kubernautv1alpha2.ConditionAdditionalRBACBound)
			Expect(cond).NotTo(BeNil(), "AdditionalRBACBound condition should exist")
			Expect(cond.Status).To(Equal(metav1.ConditionTrue))
			Expect(cond.Reason).To(Equal(ReasonAdditionalRBACFullyBound))
		})
	})

	Context("Wiring Verification — Migration Max Retry Exhaustion", func() {
		BeforeEach(func() {
			deleteCRIfExists(ctx)
			cleanupNamespacedResources(ctx)
			deleteBYOSecrets(ctx)
		})
		AfterEach(func() {
			deleteCRIfExists(ctx)
			cleanupNamespacedResources(ctx)
		})

		It("should transition to PhaseError and retain a failed migration Job", func() {
			createBYOSecrets(ctx)
			Expect(k8sClient.Create(ctx, newMinimalCR())).To(Succeed())

			r := newReconciler()
			By("reconcile 1: add finalizer")
			_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: singletonKey()})
			Expect(err).NotTo(HaveOccurred())

			By("reconcile 2: validate + create migration Job")
			_, err = r.Reconcile(ctx, reconcile.Request{NamespacedName: singletonKey()})
			Expect(err).NotTo(HaveOccurred())

			By("patching migration Job status to failed with 10 attempts")
			job := &batchv1.Job{}
			key := types.NamespacedName{Name: "kubernaut-db-migration", Namespace: testNamespace}
			Eventually(func() error {
				return k8sClient.Get(ctx, key, job)
			}, timeout, interval).Should(Succeed())

			now := metav1.Now()
			job.Status.StartTime = &now
			job.Status.Failed = 10
			job.Status.Conditions = append(job.Status.Conditions,
				batchv1.JobCondition{
					Type:   "FailureTarget",
					Status: corev1.ConditionTrue,
				},
				batchv1.JobCondition{
					Type:   batchv1.JobFailed,
					Status: corev1.ConditionTrue,
				},
			)
			Expect(k8sClient.Status().Update(ctx, job)).To(Succeed())

			By("reconcile 3: should detect max retry exhaustion")
			result, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: singletonKey()})
			Expect(err).NotTo(HaveOccurred())
			Expect(result.RequeueAfter).To(Equal(30 * time.Second))

			kn := &kubernautv1alpha2.Kubernaut{}
			Expect(k8sClient.Get(ctx, singletonKey(), kn)).To(Succeed())
			Expect(kn.Status.Phase).To(Equal(kubernautv1alpha2.PhaseError))

			cond := findCondition(kn.Status.Conditions, kubernautv1alpha2.ConditionMigrationComplete)
			Expect(cond).NotTo(BeNil())
			Expect(cond.Status).To(Equal(metav1.ConditionFalse))
			Expect(cond.Reason).To(Equal("MigrationFailed"))
			Expect(cond.Message).To(ContainSubstring("correct the referenced PostgreSQL dependency"))
			Expect(k8sClient.Get(ctx, key, &batchv1.Job{})).To(Succeed())
		})
	})

	// ======================================================================
	// API Frontend Lifecycle
	// ======================================================================

	Context("API Frontend Lifecycle", func() {
		It("IT-AF-621-001 creates a one-replica Recreate AF Deployment without an AF HPA", func() {
			createBYOSecrets(ctx)
			Expect(k8sClient.Create(ctx, newMinimalCR())).To(Succeed())
			reconcileToDeployPhase(ctx)

			dep := &appsv1.Deployment{}
			err := k8sClient.Get(ctx, types.NamespacedName{
				Name: resources.DeploymentName(resources.ComponentAPIFrontend), Namespace: testNamespace,
			}, dep)
			Expect(err).NotTo(HaveOccurred(), "AF Deployment should be created")
			Expect(dep.Spec.Replicas).NotTo(BeNil())
			Expect(*dep.Spec.Replicas).To(Equal(int32(1)))
			Expect(dep.Spec.Strategy.Type).To(Equal(appsv1.RecreateDeploymentStrategyType))

			hpa := &autoscalingv2.HorizontalPodAutoscaler{}
			err = k8sClient.Get(ctx, types.NamespacedName{
				Name: resources.ComponentAPIFrontend + "-hpa", Namespace: testNamespace,
			}, hpa)
			Expect(errors.IsNotFound(err)).To(BeTrue(), "AF HPA should not be created")

			dsHPA := &autoscalingv2.HorizontalPodAutoscaler{}
			Expect(k8sClient.Get(ctx, types.NamespacedName{
				Name: resources.ComponentDataStorage + "-hpa", Namespace: testNamespace,
			}, dsHPA)).To(Succeed(), "DataStorage HPA should remain managed")
			Expect(dsHPA.Spec.MinReplicas).NotTo(BeNil())
			Expect(*dsHPA.Spec.MinReplicas).To(Equal(int32(1)))
			Expect(dsHPA.Spec.MaxReplicas).To(Equal(int32(5)))

			cm := &corev1.ConfigMap{}
			err = k8sClient.Get(ctx, types.NamespacedName{Name: "apifrontend-config", Namespace: testNamespace}, cm)
			Expect(err).NotTo(HaveOccurred(), "AF ConfigMap should be created")
			Expect(cm.Data).To(HaveKey("config.yaml"))

			rbacCM := &corev1.ConfigMap{}
			err = k8sClient.Get(ctx, types.NamespacedName{Name: "apifrontend-rbac-roles", Namespace: testNamespace}, rbacCM)
			Expect(errors.IsNotFound(err)).To(BeTrue(),
				"legacy apifrontend-rbac-roles ConfigMap should not be created (replaced by SAR)")

			cr := &rbacv1.ClusterRole{}
			crName := testNamespace + "-apifrontend-role"
			err = k8sClient.Get(ctx, types.NamespacedName{Name: crName}, cr)
			Expect(err).NotTo(HaveOccurred(), "AF ClusterRole should be created")
		})

		It("IT-AF-621-002 repairs hash-preserved AF Deployment drift through Reconcile", func() {
			createBYOSecrets(ctx)
			Expect(k8sClient.Create(ctx, newMinimalCR())).To(Succeed())
			r := reconcileToDeployPhase(ctx)

			key := types.NamespacedName{
				Name: resources.DeploymentName(resources.ComponentAPIFrontend), Namespace: testNamespace,
			}
			dep := &appsv1.Deployment{}
			Expect(k8sClient.Get(ctx, key, dep)).To(Succeed())
			originalSpecHash := dep.Annotations[resources.AnnotationSpecHash]
			Expect(originalSpecHash).NotTo(BeEmpty())
			dep.Spec.Replicas = ptr.To(int32(3))
			dep.Spec.Strategy.Type = appsv1.RollingUpdateDeploymentStrategyType
			dep.Annotations["platform.example/live-marker"] = preservedMetadataValue
			dep.Labels["platform.example/live-label"] = preservedMetadataValue
			dep.Spec.Template.Annotations["platform.example/live-pod-marker"] = preservedMetadataValue
			dep.Spec.Template.Labels["platform.example/live-pod-label"] = preservedMetadataValue
			dep.Finalizers = []string{"platform.example/finalizer"}
			revisionHistoryLimit := int32(7)
			progressDeadlineSeconds := int32(123)
			dep.Spec.RevisionHistoryLimit = &revisionHistoryLimit
			dep.Spec.ProgressDeadlineSeconds = &progressDeadlineSeconds
			DeferCleanup(func() {
				live := &appsv1.Deployment{}
				err := k8sClient.Get(ctx, key, live)
				if errors.IsNotFound(err) {
					return
				}
				Expect(err).NotTo(HaveOccurred())
				live.Finalizers = nil
				Expect(k8sClient.Update(ctx, live)).To(Succeed())
			})
			Expect(k8sClient.Update(ctx, dep)).To(Succeed())
			Expect(dep.Annotations[resources.AnnotationSpecHash]).To(Equal(originalSpecHash))

			_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: singletonKey()})
			Expect(err).NotTo(HaveOccurred())

			repaired := &appsv1.Deployment{}
			Eventually(func() error { return k8sClient.Get(ctx, key, repaired) }, timeout, interval).Should(Succeed())
			Expect(*repaired.Spec.Replicas).To(Equal(int32(1)))
			Expect(repaired.Spec.Strategy.Type).To(Equal(appsv1.RecreateDeploymentStrategyType))
			Expect(repaired.Annotations).To(HaveKeyWithValue("platform.example/live-marker", preservedMetadataValue))
			Expect(repaired.Labels).To(HaveKeyWithValue("platform.example/live-label", preservedMetadataValue))
			Expect(repaired.Spec.Template.Annotations).To(HaveKeyWithValue("platform.example/live-pod-marker", preservedMetadataValue))
			Expect(repaired.Spec.Template.Labels).To(HaveKeyWithValue("platform.example/live-pod-label", preservedMetadataValue))
			Expect(repaired.Finalizers).To(ConsistOf("platform.example/finalizer"))
			Expect(repaired.Spec.RevisionHistoryLimit).NotTo(BeNil())
			Expect(*repaired.Spec.RevisionHistoryLimit).To(Equal(revisionHistoryLimit))
			Expect(repaired.Spec.ProgressDeadlineSeconds).NotTo(BeNil())
			Expect(*repaired.Spec.ProgressDeadlineSeconds).To(Equal(progressDeadlineSeconds))
			repairedResourceVersion := repaired.ResourceVersion

			_, err = r.Reconcile(ctx, reconcile.Request{NamespacedName: singletonKey()})
			Expect(err).NotTo(HaveOccurred())
			unchanged := &appsv1.Deployment{}
			Expect(k8sClient.Get(ctx, key, unchanged)).To(Succeed())
			Expect(unchanged.ResourceVersion).To(Equal(repairedResourceVersion), "second reconcile should not update the repaired AF Deployment")
		})

		It("IT-AF-621-003 prunes an owned legacy AF HPA during enabled reconciliation", func() {
			createBYOSecrets(ctx)
			Expect(k8sClient.Create(ctx, newMinimalCR())).To(Succeed())
			r := reconcileToDeployPhase(ctx)

			kn := &kubernautv1alpha2.Kubernaut{}
			Expect(k8sClient.Get(ctx, singletonKey(), kn)).To(Succeed())
			Expect(k8sClient.Create(ctx, testAPIFrontendHPA(kn, true))).To(Succeed())

			_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: singletonKey()})
			Expect(err).NotTo(HaveOccurred())
			Eventually(func() error {
				return k8sClient.Get(ctx, types.NamespacedName{
					Name: resources.ComponentAPIFrontend + "-hpa", Namespace: testNamespace,
				}, &autoscalingv2.HorizontalPodAutoscaler{})
			}, timeout, interval).Should(MatchError(ContainSubstring("not found")))
		})

		It("IT-AF-621-004 preserves a foreign AF HPA and reports an ownership conflict", func() {
			createBYOSecrets(ctx)
			Expect(k8sClient.Create(ctx, newMinimalCR())).To(Succeed())
			r := reconcileToDeployPhase(ctx)

			kn := &kubernautv1alpha2.Kubernaut{}
			Expect(k8sClient.Get(ctx, singletonKey(), kn)).To(Succeed())
			foreign := testAPIFrontendHPA(kn, false)
			Expect(k8sClient.Create(ctx, foreign)).To(Succeed())
			foreignBefore := &autoscalingv2.HorizontalPodAutoscaler{}
			Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(foreign), foreignBefore)).To(Succeed())
			recorder := r.Recorder.(*events.FakeRecorder)
			for len(recorder.Events) > 0 {
				<-recorder.Events
			}

			_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: singletonKey()})
			Expect(err).NotTo(HaveOccurred())
			live := &autoscalingv2.HorizontalPodAutoscaler{}
			Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(foreign), live)).To(Succeed())
			Expect(live.ObjectMeta).To(Equal(foreignBefore.ObjectMeta))
			Expect(live.Spec).To(Equal(foreignBefore.Spec))
			Expect(live.Status).To(Equal(foreignBefore.Status))
			foundConflict := false
			for len(recorder.Events) > 0 {
				if strings.Contains(<-recorder.Events, "OwnershipConflict") {
					foundConflict = true
				}
			}
			Expect(foundConflict).To(BeTrue(), "foreign HPA cleanup should emit an OwnershipConflict warning event")
		})

		It("IT-AF-621-005 prunes an owned legacy AF HPA when AF is disabled after enablement", func() {
			createBYOSecrets(ctx)
			Expect(k8sClient.Create(ctx, newMinimalCR())).To(Succeed())
			r := reconcileToDeployPhase(ctx)

			kn := &kubernautv1alpha2.Kubernaut{}
			Expect(k8sClient.Get(ctx, singletonKey(), kn)).To(Succeed())
			Expect(k8sClient.Create(ctx, testAPIFrontendHPA(kn, true))).To(Succeed())
			foreign := testAPIFrontendHPA(kn, false)
			foreign.Name = "external-apifrontend-hpa"
			Expect(k8sClient.Create(ctx, foreign)).To(Succeed())
			foreignBefore := &autoscalingv2.HorizontalPodAutoscaler{}
			Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(foreign), foreignBefore)).To(Succeed())
			disabled := false
			kn.Spec.APIFrontend.Enabled = &disabled
			Expect(k8sClient.Update(ctx, kn)).To(Succeed())

			_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: singletonKey()})
			Expect(err).NotTo(HaveOccurred())
			Eventually(func() error {
				return k8sClient.Get(ctx, types.NamespacedName{
					Name: resources.ComponentAPIFrontend + "-hpa", Namespace: testNamespace,
				}, &autoscalingv2.HorizontalPodAutoscaler{})
			}, timeout, interval).Should(MatchError(ContainSubstring("not found")))
			foreignAfter := &autoscalingv2.HorizontalPodAutoscaler{}
			Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(foreign), foreignAfter)).To(Succeed())
			Expect(foreignAfter.ObjectMeta).To(Equal(foreignBefore.ObjectMeta))
			Expect(foreignAfter.Spec).To(Equal(foreignBefore.Spec))
			Expect(foreignAfter.Status).To(Equal(foreignBefore.Status))
		})

		// Proves Reconcile publishes the corrected role and binding.
		It("IT-RBAC-566-001 [AC-3, AC-6, CM-6; SOC2 CC6.1, CC6.6, CC8.1; ASVS v5.0.0-V8.2.1, v5.0.0-V8.3.1] reconciles AF InvestigationSession patch permissions", func() {
			createBYOSecrets(ctx)
			Expect(k8sClient.Create(ctx, newMinimalCR())).To(Succeed())
			reconcileToDeployPhase(ctx)

			crName := testNamespace + "-apifrontend-role"
			cr := &rbacv1.ClusterRole{}
			Expect(k8sClient.Get(ctx, types.NamespacedName{Name: crName}, cr)).To(Succeed())

			// findRule returns the reconciled API Frontend rule for one resource.
			baseVerbs := kubernautVerbs(cr, "investigationsessions")
			Expect(baseVerbs).To(ConsistOf("get", "list", "watch", "create", "update", "patch", "delete"))

			statusVerbs := kubernautVerbs(cr, "investigationsessions/status")
			Expect(statusVerbs).To(ConsistOf("get", "update", "patch"))

			crb := &rbacv1.ClusterRoleBinding{}
			Expect(k8sClient.Get(ctx, types.NamespacedName{Name: testNamespace + "-apifrontend-binding"}, crb)).To(Succeed())
			Expect(crb.RoleRef.Name).To(Equal(crName))
			Expect(crb.Subjects).To(ConsistOf(rbacv1.Subject{
				Kind:      rbacv1.ServiceAccountKind,
				Name:      resources.ServiceAccountName(resources.ComponentAPIFrontend),
				Namespace: testNamespace,
			}))
		})

		It("skips AF resources when AF is explicitly disabled", func() {
			createBYOSecrets(ctx)
			cr := newMinimalCR()
			disabled := false
			cr.Spec.APIFrontend.Enabled = &disabled
			Expect(k8sClient.Create(ctx, cr)).To(Succeed())
			reconcileToDeployPhase(ctx)

			dep := &appsv1.Deployment{}
			err := k8sClient.Get(ctx, types.NamespacedName{
				Name: resources.DeploymentName(resources.ComponentAPIFrontend), Namespace: testNamespace,
			}, dep)
			Expect(errors.IsNotFound(err)).To(BeTrue(), "AF Deployment should not be created when disabled")

			cm := &corev1.ConfigMap{}
			err = k8sClient.Get(ctx, types.NamespacedName{Name: "apifrontend-config", Namespace: testNamespace}, cm)
			Expect(errors.IsNotFound(err)).To(BeTrue(), "AF ConfigMap should not be created when disabled")
		})

		It("includes AF in per-service status when reaching Running", func() {
			createBYOSecrets(ctx)
			Expect(k8sClient.Create(ctx, newMinimalCR())).To(Succeed())
			reconcileToRunning(ctx)

			kn := &kubernautv1alpha2.Kubernaut{}
			Expect(k8sClient.Get(ctx, singletonKey(), kn)).To(Succeed())

			found := false
			for _, svc := range kn.Status.Services {
				if svc.Name == resources.ComponentAPIFrontend {
					found = true
					Expect(svc.Ready).To(BeTrue())
				}
			}
			Expect(found).To(BeTrue(), "AF should appear in per-service status")
		})

		It("cleans up AF ClusterRole and CRB on CR deletion", func() {
			createBYOSecrets(ctx)
			Expect(k8sClient.Create(ctx, newMinimalCR())).To(Succeed())
			r := reconcileToRunning(ctx)

			crName := testNamespace + "-apifrontend-role"
			cr := &rbacv1.ClusterRole{}
			Expect(k8sClient.Get(ctx, types.NamespacedName{Name: crName}, cr)).To(Succeed())

			By("deleting the CR")
			kn := &kubernautv1alpha2.Kubernaut{}
			Expect(k8sClient.Get(ctx, singletonKey(), kn)).To(Succeed())
			Expect(k8sClient.Delete(ctx, kn)).To(Succeed())
			stripWorkflowNamespaceCreatedByAnnotation(ctx)

			By("reconciling the finalizer")
			_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: singletonKey()})
			Expect(err).NotTo(HaveOccurred())

			err = k8sClient.Get(ctx, types.NamespacedName{Name: crName}, cr)
			Expect(errors.IsNotFound(err)).To(BeTrue(), "AF ClusterRole should be deleted by finalizer")
		})
	})

	Context("WorkflowExecution Controller RBAC Lifecycle", func() {
		It("IT-RBAC-599-001 [AC-6, CM-6]: reconciles read-only Pod access for verified cancellation", func() {
			createBYOSecrets(ctx)
			Expect(k8sClient.Create(ctx, newMinimalCR())).To(Succeed())
			reconcileToDeployPhase(ctx)

			roleName := testNamespace + "-workflowexecution-controller"
			role := &rbacv1.ClusterRole{}
			Expect(k8sClient.Get(ctx, types.NamespacedName{Name: roleName}, role)).To(Succeed())

			foundPodRule := false
			for _, rule := range role.Rules {
				if len(rule.APIGroups) == 1 && rule.APIGroups[0] == "" && slices.Contains(rule.Resources, "pods") {
					foundPodRule = true
					Expect(rule.Verbs).To(ConsistOf("get", "list", "watch"))
				}
			}
			Expect(foundPodRule).To(BeTrue(), "reconciled WorkflowExecution ClusterRole should grant read-only Pod access")

			binding := &rbacv1.ClusterRoleBinding{}
			Expect(k8sClient.Get(ctx, types.NamespacedName{
				Name: testNamespace + "-workflowexecution-controller-binding",
			}, binding)).To(Succeed())
			Expect(binding.RoleRef.Name).To(Equal(roleName))
			Expect(binding.Subjects).To(ConsistOf(rbacv1.Subject{
				Kind:      rbacv1.ServiceAccountKind,
				Name:      resources.ServiceAccountName(resources.ComponentWorkflowExecution),
				Namespace: testNamespace,
			}))
		})
	})

	Context("SAR Tool RBAC Lifecycle", func() {
		It("renders no persona tool ClusterRole and no user-facing CRB (roles-only model, #682/#684)", func() {
			createBYOSecrets(ctx)
			Expect(k8sClient.Create(ctx, newMinimalCR())).To(Succeed())
			reconcileToDeployPhase(ctx)

			By("no persona tool ClusterRole exists")
			roles := &rbacv1.ClusterRoleList{}
			Expect(k8sClient.List(ctx, roles)).To(Succeed())
			for _, role := range roles.Items {
				Expect(role.Name).NotTo(ContainSubstring("-tool-"),
					"persona tool ClusterRole %q must not be rendered (#682/#684)", role.Name)
			}

			By("the operator-rendered console roles do exist")
			for _, name := range []string{
				resources.ConsoleAccessClusterRoleName,
				resources.ConsoleReaderClusterRoleName,
				resources.ConsoleInventoryReaderClusterRoleName,
			} {
				Expect(k8sClient.Get(ctx, types.NamespacedName{Name: name}, &rbacv1.ClusterRole{})).To(Succeed(),
					"ClusterRole %q should exist after deploy", name)
			}

			By("no operator-managed ClusterRoleBinding carries a user-facing subject")
			crbs := &rbacv1.ClusterRoleBindingList{}
			Expect(k8sClient.List(ctx, crbs,
				client.MatchingLabels{"app.kubernetes.io/managed-by": "kubernaut-operator"})).To(Succeed())
			Expect(crbs.Items).NotTo(BeEmpty(), "precondition: the reconcile rendered CRBs")
			for _, crb := range crbs.Items {
				for _, subject := range crb.Subjects {
					Expect(subject.Kind).To(Equal(rbacv1.ServiceAccountKind),
						"operator-managed CRB %q must bind only ServiceAccounts, never %s %q (#682/#684)",
						crb.Name, subject.Kind, subject.Name)
				}
			}
		})

		It("deletes orphaned apifrontend-rbac-roles ConfigMap on upgrade", func() {
			createBYOSecrets(ctx)

			By("pre-creating the legacy RBAC CM")
			legacyCM := &corev1.ConfigMap{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "apifrontend-rbac-roles",
					Namespace: testNamespace,
					Labels:    resources.CommonLabels(newMinimalCR()),
				},
				Data: map[string]string{"rbac_roles.yaml": "roles:\n  admin: [\"*\"]"},
			}
			Expect(k8sClient.Create(ctx, legacyCM)).To(Succeed())

			Expect(k8sClient.Create(ctx, newMinimalCR())).To(Succeed())
			reconcileToDeployPhase(ctx)

			cm := &corev1.ConfigMap{}
			err := k8sClient.Get(ctx, types.NamespacedName{
				Name: "apifrontend-rbac-roles", Namespace: testNamespace,
			}, cm)
			Expect(errors.IsNotFound(err)).To(BeTrue(),
				"orphaned apifrontend-rbac-roles ConfigMap should be deleted on upgrade")
		})

		It("deletes the console roles by finalizer without ever creating a CRB (roles-only model)", func() {
			createBYOSecrets(ctx)
			Expect(k8sClient.Create(ctx, newMinimalCR())).To(Succeed())
			r := reconcileToRunning(ctx)

			crName := resources.ConsoleAccessClusterRoleName

			Expect(k8sClient.Get(ctx, types.NamespacedName{Name: crName}, &rbacv1.ClusterRole{})).To(Succeed())
			By("no console-access ClusterRoleBinding was ever created")
			crbs := &rbacv1.ClusterRoleBindingList{}
			Expect(k8sClient.List(ctx, crbs)).To(Succeed())
			for _, crb := range crbs.Items {
				Expect(crb.RoleRef.Name).NotTo(Equal(crName),
					"the operator must never render a console-access CRB (#682/#684)")
			}

			By("deleting the CR")
			kn := &kubernautv1alpha2.Kubernaut{}
			Expect(k8sClient.Get(ctx, singletonKey(), kn)).To(Succeed())
			Expect(k8sClient.Delete(ctx, kn)).To(Succeed())
			stripWorkflowNamespaceCreatedByAnnotation(ctx)

			By("reconciling the finalizer")
			_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: singletonKey()})
			Expect(err).NotTo(HaveOccurred())

			err = k8sClient.Get(ctx, types.NamespacedName{Name: crName}, &rbacv1.ClusterRole{})
			Expect(errors.IsNotFound(err)).To(BeTrue(), "console-access ClusterRole should be deleted by finalizer")
		})

		It("sweeps the retired pre-v1.6 persona ClusterRoles by finalizer", func() {
			createBYOSecrets(ctx)
			Expect(k8sClient.Create(ctx, newMinimalCR())).To(Succeed())
			r := reconcileToRunning(ctx)

			By("seeding pre-v1.6 upgrade leftovers (the retired persona roles)")
			kn := &kubernautv1alpha2.Kubernaut{}
			Expect(k8sClient.Get(ctx, singletonKey(), kn)).To(Succeed())
			retiredNames := resources.RetiredToolClusterRoleNames(kn)
			Expect(retiredNames).To(HaveLen(6))
			for _, name := range retiredNames {
				Expect(k8sClient.Create(ctx, &rbacv1.ClusterRole{ObjectMeta: metav1.ObjectMeta{
					Name:   name,
					Labels: resources.CommonLabels(kn),
				}})).To(Succeed(), "seeding pre-v1.6 leftover %q", name)
			}

			By("deleting the CR")
			Expect(k8sClient.Delete(ctx, kn)).To(Succeed())
			stripWorkflowNamespaceCreatedByAnnotation(ctx)

			By("reconciling the finalizer")
			_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: singletonKey()})
			Expect(err).NotTo(HaveOccurred())

			for _, name := range retiredNames {
				err = k8sClient.Get(ctx, types.NamespacedName{Name: name}, &rbacv1.ClusterRole{})
				Expect(errors.IsNotFound(err)).To(BeTrue(),
					"retired persona ClusterRole %q should be swept by the finalizer", name)
			}
		})

		It("AF Deployment uses plain ConfigMap volume after SAR migration", func() {
			createBYOSecrets(ctx)
			Expect(k8sClient.Create(ctx, newMinimalCR())).To(Succeed())
			reconcileToDeployPhase(ctx)

			dep := &appsv1.Deployment{}
			err := k8sClient.Get(ctx, types.NamespacedName{
				Name: resources.DeploymentName(resources.ComponentAPIFrontend), Namespace: testNamespace,
			}, dep)
			Expect(err).NotTo(HaveOccurred())

			for _, v := range dep.Spec.Template.Spec.Volumes {
				if v.Name == "config" {
					Expect(v.Projected).To(BeNil(),
						"AF config volume should be plain ConfigMap, not projected")
					Expect(v.ConfigMap).NotTo(BeNil())
					break
				}
			}
		})
	})

	// ======================================================================
	// Console Access RBAC Lifecycle (#289)
	// ======================================================================

	Context("Console Access RBAC Lifecycle", func() {
		It("IT-CONSOLE-001: creates the console-access ClusterRole during deploy phase", func() {
			createBYOSecrets(ctx)
			Expect(k8sClient.Create(ctx, newMinimalCR())).To(Succeed())
			reconcileToDeployPhase(ctx)

			cr := &rbacv1.ClusterRole{}
			err := k8sClient.Get(ctx, types.NamespacedName{Name: resources.ConsoleAccessClusterRoleName}, cr)
			Expect(err).NotTo(HaveOccurred(), "console-access ClusterRole should exist after deploy")
			Expect(cr.Rules).To(HaveLen(1))
			Expect(cr.Rules[0].APIGroups).To(ConsistOf("kubernaut.ai"))
			Expect(cr.Rules[0].Resources).To(ConsistOf("console"))
			Expect(cr.Rules[0].Verbs).To(ConsistOf("use"))
		})

		// IT-CONSOLE-002..004 covered the roleBindings/consoleAccessGroups CRB
		// lifecycle removed by #682/#684: the operator renders roles only, so
		// there is no console-access CRB lifecycle to exercise. The
		// roles-only contract (no user-facing CRB through a real reconcile)
		// is pinned in the "SAR Tool RBAC Lifecycle" context above.

		It("IT-CONSOLE-005: deletes the console-access ClusterRole by finalizer", func() {
			createBYOSecrets(ctx)
			Expect(k8sClient.Create(ctx, newMinimalCR())).To(Succeed())
			r := reconcileToRunning(ctx)

			crName := resources.ConsoleAccessClusterRoleName

			Expect(k8sClient.Get(ctx, types.NamespacedName{Name: crName}, &rbacv1.ClusterRole{})).To(Succeed())

			By("deleting the CR")
			kn := &kubernautv1alpha2.Kubernaut{}
			Expect(k8sClient.Get(ctx, singletonKey(), kn)).To(Succeed())
			Expect(k8sClient.Delete(ctx, kn)).To(Succeed())
			stripWorkflowNamespaceCreatedByAnnotation(ctx)

			By("reconciling the finalizer")
			_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: singletonKey()})
			Expect(err).NotTo(HaveOccurred())

			err = k8sClient.Get(ctx, types.NamespacedName{Name: crName}, &rbacv1.ClusterRole{})
			Expect(errors.IsNotFound(err)).To(BeTrue(), "console-access ClusterRole should be deleted by finalizer")
		})

		// ==================================================================
		// Console direct-action RBAC (#636)
		// ==================================================================
		// These prove the reconciliation path, not just the builder: the
		// console-reader capability role reaches the cluster through the
		// ClusterRoles() aggregator, is never implicitly bound, and is pruned
		// or finalized with the rest of the core cluster RBAC.

		It("IT-CONSOLE-006: renders the unbound console-reader capability role during deploy", func() {
			createBYOSecrets(ctx)
			Expect(k8sClient.Create(ctx, newMinimalCR())).To(Succeed())
			reconcileToDeployPhase(ctx)

			cr := &rbacv1.ClusterRole{}
			Expect(k8sClient.Get(ctx, types.NamespacedName{Name: resources.ConsoleReaderClusterRoleName}, cr)).
				To(Succeed(), "console-reader ClusterRole should exist after deploy")
			Expect(cr.Rules).To(HaveLen(1))
			Expect(cr.Rules[0].APIGroups).To(ConsistOf("kubernaut.ai"))
			Expect(cr.Rules[0].Resources).To(ConsistOf("tools"))
			Expect(cr.Rules[0].Verbs).To(ConsistOf("use"))
			Expect(cr.Rules[0].ResourceNames).To(ConsistOf(
				"kubernaut_read_policy_scope",
				"kubernaut_list_managed_resources",
				"kubernaut_get_managed_resource",
				// #697 (kubernaut#2750/#2753): fleet-registry cluster reads.
				"kubernaut_list_fleet_clusters",
				"kubernaut_get_fleet_cluster",
				// #699 (kubernaut#2751/#2752): workflow-catalog reads.
				"kubernaut_list_workflows",
				"kubernaut_get_workflow",
				// #704 (kubernaut#2772/#2775, DD-AF-021): policy-context
				// read; kubernaut_get_audit_trail (#2749) stays persona-only
				// (l3-audit, AC-6) and out of this role.
				"kubernaut_read_policy_context",
				// #706 (kubernaut#2757/#2763): remediation-cases reads
				// for the Console Investigations screen; read-only (AC-6).
				"kubernaut_list_remediation_cases",
				"kubernaut_get_remediation_case",
			))

			By("never binding the capability role implicitly (login grants no action)")
			crbs := &rbacv1.ClusterRoleBindingList{}
			Expect(k8sClient.List(ctx, crbs)).To(Succeed())
			for _, crb := range crbs.Items {
				Expect(crb.RoleRef.Name).NotTo(Equal(cr.Name),
					"console-reader must stay unbound after a default reconcile")
			}
		})

		It("IT-CONSOLE-010: keeps console-reader unbound after a real reconcile (#662/DD-662, #682 roles-only)", func() {
			createBYOSecrets(ctx)
			Expect(k8sClient.Create(ctx, newMinimalCR())).To(Succeed())
			reconcileToDeployPhase(ctx)

			By("no CRB in the cluster references the console-reader role")
			crbs := &rbacv1.ClusterRoleBindingList{}
			Expect(k8sClient.List(ctx, crbs)).To(Succeed())
			Expect(crbs.Items).NotTo(BeEmpty(), "precondition: the reconcile rendered CRBs")
			for _, crb := range crbs.Items {
				Expect(crb.RoleRef.Name).NotTo(Or(
					Equal(resources.ConsoleReaderClusterRoleName),
					HaveSuffix("-console-reader"),
				), "binding %q must not implicitly reference console-reader (DD-662)", crb.Name)
			}
		})

		It("IT-CONSOLE-008: prunes the console-reader role after AF is disabled", func() {
			createBYOSecrets(ctx)
			Expect(k8sClient.Create(ctx, newMinimalCR())).To(Succeed())
			r := reconcileToRunning(ctx)

			crName := resources.ConsoleReaderClusterRoleName
			Expect(k8sClient.Get(ctx, types.NamespacedName{Name: crName}, &rbacv1.ClusterRole{})).To(Succeed(),
				"precondition: console-reader ClusterRole should exist")

			By("disabling API Frontend")
			kn := &kubernautv1alpha2.Kubernaut{}
			Expect(k8sClient.Get(ctx, singletonKey(), kn)).To(Succeed())
			kn.Spec.APIFrontend.Enabled = ptr.To(false)
			Expect(k8sClient.Update(ctx, kn)).To(Succeed())

			By("reconciling to apply the prune")
			_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: singletonKey()})
			Expect(err).NotTo(HaveOccurred())

			err = k8sClient.Get(ctx, types.NamespacedName{Name: crName}, &rbacv1.ClusterRole{})
			Expect(errors.IsNotFound(err)).To(BeTrue(),
				"console-reader ClusterRole should be pruned when AF is disabled")
		})

		It("IT-CONSOLE-009: deletes the console-reader ClusterRole by finalizer", func() {
			createBYOSecrets(ctx)
			Expect(k8sClient.Create(ctx, newMinimalCR())).To(Succeed())
			r := reconcileToRunning(ctx)

			crName := resources.ConsoleReaderClusterRoleName
			Expect(k8sClient.Get(ctx, types.NamespacedName{Name: crName}, &rbacv1.ClusterRole{})).To(Succeed())

			By("deleting the CR")
			kn := &kubernautv1alpha2.Kubernaut{}
			Expect(k8sClient.Get(ctx, singletonKey(), kn)).To(Succeed())
			Expect(k8sClient.Delete(ctx, kn)).To(Succeed())
			stripWorkflowNamespaceCreatedByAnnotation(ctx)

			By("reconciling the finalizer")
			_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: singletonKey()})
			Expect(err).NotTo(HaveOccurred())

			err = k8sClient.Get(ctx, types.NamespacedName{Name: crName}, &rbacv1.ClusterRole{})
			Expect(errors.IsNotFound(err)).To(BeTrue(),
				"console-reader ClusterRole should be deleted by finalizer")
		})
	})

	// ======================================================================
	// Serving Cert Error Cleanup (migrated from serving_cert_test.go)
	// ======================================================================

	Context("Serving Cert Error Cleanup", func() {
		It("UT-SC-01 [CM-6, CC8.1]: services without serving-cert annotations are left untouched", func() {
			svc := &corev1.Service{
				ObjectMeta: metav1.ObjectMeta{Name: "plain-svc", Namespace: "default"},
				Spec:       corev1.ServiceSpec{Ports: []corev1.ServicePort{{Port: 80, Protocol: corev1.ProtocolTCP}}},
			}
			r := newFakeUnitReconciler(svc)
			Expect(r.clearStaleServingCertErrors(ctx, unitTestKubernautCR(), svc)).To(Succeed())
		})

		It("UT-SC-02 [SI-4, CC7.2]: clears stale error annotations when backing TLS secret is absent", func() {
			svc := &corev1.Service{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "stale-svc",
					Namespace: "default",
					Labels:    resources.CommonLabels(unitTestKubernautCR()),
					Annotations: map[string]string{
						resources.OCPServingCertAnnotation:                            "my-tls",
						"service.beta.openshift.io/serving-cert-generation-error":     "UID mismatch",
						"service.beta.openshift.io/serving-cert-generation-error-num": "5",
					},
				},
				Spec: corev1.ServiceSpec{Ports: []corev1.ServicePort{{Port: 443, Protocol: corev1.ProtocolTCP}}},
			}
			r := newFakeUnitReconciler(svc)
			Expect(r.clearStaleServingCertErrors(ctx, unitTestKubernautCR(), svc)).To(Succeed())

			updated := &corev1.Service{}
			Expect(r.Get(ctx, types.NamespacedName{Name: svc.Name, Namespace: svc.Namespace}, updated)).To(Succeed())
			Expect(updated.Annotations).NotTo(HaveKey("service.beta.openshift.io/serving-cert-generation-error"))
			Expect(updated.Annotations).NotTo(HaveKey("service.beta.openshift.io/serving-cert-generation-error-num"))
		})

		It("UT-SC-03 [SI-4, CC7.2]: preserves error annotations when TLS secret exists", func() {
			secret := &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{Name: "existing-tls", Namespace: "default"},
				Data:       map[string][]byte{"tls.crt": []byte("cert"), "tls.key": []byte("key")},
			}
			svc := &corev1.Service{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "ok-svc",
					Namespace: "default",
					Labels:    resources.CommonLabels(unitTestKubernautCR()),
					Annotations: map[string]string{
						resources.OCPServingCertAnnotation:                            "existing-tls",
						"service.beta.openshift.io/serving-cert-generation-error":     "some error",
						"service.beta.openshift.io/serving-cert-generation-error-num": "1",
					},
				},
				Spec: corev1.ServiceSpec{Ports: []corev1.ServicePort{{Port: 443, Protocol: corev1.ProtocolTCP}}},
			}
			r := newFakeUnitReconciler(svc, secret)
			Expect(r.clearStaleServingCertErrors(ctx, unitTestKubernautCR(), svc)).To(Succeed())

			updated := &corev1.Service{}
			Expect(r.Get(ctx, types.NamespacedName{Name: svc.Name, Namespace: svc.Namespace}, updated)).To(Succeed())
			Expect(updated.Annotations).To(HaveKey("service.beta.openshift.io/serving-cert-generation-error"))
		})
	})

	// ======================================================================
	// Workflow Namespace PSA Labels (#208)
	// ======================================================================

	Context("Workflow Namespace PSA Labels", func() {
		wfNsName := resources.DefaultWorkflowNamespace

		wfNamespace := func(labels map[string]string) *corev1.Namespace {
			return &corev1.Namespace{
				ObjectMeta: metav1.ObjectMeta{Name: wfNsName, Labels: labels},
			}
		}

		It("WNS-010 [AC-4]: patches an existing kubernaut-workflows namespace that is missing the restricted PSA labels, so upgrades of pre-existing clusters converge to the defense-in-depth backstop, not just fresh installs", func() {
			kn := unitTestKubernautCR()
			ns := wfNamespace(resources.CommonLabels(kn))
			r := newFakeUnitReconciler(ns)

			Expect(r.deployWorkflowNamespace(ctx, kn)).To(Succeed())

			updated := &corev1.Namespace{}
			Expect(r.Get(ctx, types.NamespacedName{Name: wfNsName}, updated)).To(Succeed())
			Expect(updated.Labels).To(HaveKeyWithValue("pod-security.kubernetes.io/enforce", "restricted"))
			Expect(updated.Labels).To(HaveKeyWithValue("pod-security.kubernetes.io/audit", "restricted"))
			Expect(updated.Labels).To(HaveKeyWithValue("pod-security.kubernetes.io/warn", "restricted"))
		})

		It("WNS-011 [CM-6]: performs no update when an existing namespace already has all 3 PSA labels set correctly, avoiding unnecessary writes on every reconcile", func() {
			ns := wfNamespace(map[string]string{
				"pod-security.kubernetes.io/enforce": "restricted",
				"pod-security.kubernetes.io/audit":   "restricted",
				"pod-security.kubernetes.io/warn":    "restricted",
			})
			kn := unitTestKubernautCR()
			r := newFakeUnitReconciler(ns)

			before := &corev1.Namespace{}
			Expect(r.Get(ctx, types.NamespacedName{Name: wfNsName}, before)).To(Succeed())

			Expect(r.deployWorkflowNamespace(ctx, kn)).To(Succeed())

			after := &corev1.Namespace{}
			Expect(r.Get(ctx, types.NamespacedName{Name: wfNsName}, after)).To(Succeed())
			Expect(after.ResourceVersion).To(Equal(before.ResourceVersion),
				"namespace should not be updated when the desired labels are already present")
		})

		It("WNS-012 [CM-6]: patching preserves pre-existing unrelated labels on the namespace", func() {
			kn := unitTestKubernautCR()
			ns := wfNamespace(resources.CommonLabels(kn))
			ns.Labels["custom-team-label"] = "sre"
			r := newFakeUnitReconciler(ns)

			Expect(r.deployWorkflowNamespace(ctx, kn)).To(Succeed())

			updated := &corev1.Namespace{}
			Expect(r.Get(ctx, types.NamespacedName{Name: wfNsName}, updated)).To(Succeed())
			Expect(updated.Labels).To(HaveKeyWithValue("custom-team-label", "sre"))
			Expect(updated.Labels).To(HaveKeyWithValue("pod-security.kubernetes.io/enforce", "restricted"))
		})
	})

})

// ---------------------------------------------------------------------------
// Shared helpers for unit tests migrated from testing.T files
// ---------------------------------------------------------------------------

func newFakeUnitReconciler(objs ...runtime.Object) *KubernautReconciler {
	scheme := runtime.NewScheme()
	_ = clientgoscheme.AddToScheme(scheme)
	builder := fake.NewClientBuilder().WithScheme(scheme)
	for _, o := range objs {
		builder = builder.WithRuntimeObjects(o)
	}
	return &KubernautReconciler{
		Client:   builder.Build(),
		Scheme:   scheme,
		Recorder: events.NewFakeRecorder(100),
	}
}

func newReconcilerWithCRDScheme(objs ...runtime.Object) *KubernautReconciler {
	s := runtime.NewScheme()
	_ = clientgoscheme.AddToScheme(s)
	_ = apiextensionsv1.AddToScheme(s)
	builder := fake.NewClientBuilder().WithScheme(s)
	for _, o := range objs {
		builder = builder.WithRuntimeObjects(o)
	}
	return &KubernautReconciler{
		Client:   builder.Build(),
		Scheme:   s,
		Recorder: events.NewFakeRecorder(100),
	}
}

func unitTestKubernautCR() *kubernautv1alpha2.Kubernaut {
	return &kubernautv1alpha2.Kubernaut{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "kubernaut",
			Namespace: testNamespace,
		},
	}
}
