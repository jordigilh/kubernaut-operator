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

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	rbacv1 "k8s.io/api/rbac/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	kubernautv1alpha2 "github.com/jordigilh/kubernaut-operator/api/v1alpha2"
	"github.com/jordigilh/kubernaut-operator/internal/resources"
)

// Business acceptance criteria (#341, SC-7/AC-6 least-privilege): a
// Kubernaut Agent, Fleet Gateway, or Fleet Metadata Cache ServiceAccount
// whose feature has been toggled off must not retain any cluster-scoped
// RBAC grant on the cluster after the next reconcile -- a leaked
// ClusterRole/ClusterRoleBinding is a standing over-privilege that no
// admission control catches, since it is never bound to the disabled
// feature's live workload again but remains bindable by anything that
// discovers its name. These tests assert the *absence* of the RBAC object,
// not any internal reconciler mechanism, so they hold regardless of how
// pruning is implemented.
var _ = Describe("Core cluster-scoped RBAC pruning on feature toggle-off (#341)", func() {
	ctx := context.Background()

	AfterEach(func() {
		cleanupNamespacedResources(ctx)
		deleteCRIfExists(ctx)
		deleteBYOSecrets(ctx)
		cleanupClusterScoped(ctx)
	})

	It("removes FMC's #1993 scope-check-client and auth-middleware RBAC once fleetMetadataCache is disabled (regression)", func() {
		createBYOSecrets(ctx)
		Expect(k8sClient.Create(ctx, newCRWithFMCEnabled())).To(Succeed())
		enableFleetMetadataCache(ctx)
		reconcileToRunning(ctx)

		By("sanity: the #1993 objects exist while FMC is enabled")
		authCR := &rbacv1.ClusterRole{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{
			Name: testNamespace + "-fleetmetadatacache-auth-middleware",
		}, authCR)).To(Succeed())

		scopeCR := &rbacv1.ClusterRole{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{
			Name: testNamespace + "-fmc-scope-check-client",
		}, scopeCR)).To(Succeed())

		By("disabling fleet (FMC deployment is derived from fleet.enabled+backend, no separate toggle)")
		existing := &kubernautv1alpha2.Kubernaut{}
		Expect(k8sClient.Get(ctx, singletonKey(), existing)).To(Succeed())
		f := false
		existing.Spec.Fleet.Enabled = &f
		Expect(k8sClient.Update(ctx, existing)).To(Succeed())

		r := newReconciler()
		for i := 0; i < 3; i++ {
			_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: singletonKey()})
			Expect(err).NotTo(HaveOccurred())
		}

		By("verifying the #1993 ClusterRoles are pruned, not just left behind")
		err := k8sClient.Get(ctx, types.NamespacedName{
			Name: testNamespace + "-fleetmetadatacache-auth-middleware",
		}, authCR)
		Expect(errors.IsNotFound(err)).To(BeTrue(),
			"fleetmetadatacache-auth-middleware ClusterRole should be pruned after fleetMetadataCache.enabled=false, got: %v", err)

		err = k8sClient.Get(ctx, types.NamespacedName{
			Name: testNamespace + "-fmc-scope-check-client",
		}, scopeCR)
		Expect(errors.IsNotFound(err)).To(BeTrue(),
			"fmc-scope-check-client ClusterRole should be pruned after fleetMetadataCache.enabled=false, got: %v", err)

		By("verifying the #1993 ClusterRoleBindings are pruned")
		authCRB := &rbacv1.ClusterRoleBinding{}
		err = k8sClient.Get(ctx, types.NamespacedName{
			Name: testNamespace + "-fleetmetadatacache-auth-middleware-binding",
		}, authCRB)
		Expect(errors.IsNotFound(err)).To(BeTrue(),
			"fleetmetadatacache-auth-middleware-binding CRB should be pruned after fleetMetadataCache.enabled=false, got: %v", err)

		roCRB := &rbacv1.ClusterRoleBinding{}
		err = k8sClient.Get(ctx, types.NamespacedName{
			Name: testNamespace + "-remediationorchestrator-fmc-scope-check-client",
		}, roCRB)
		Expect(errors.IsNotFound(err)).To(BeTrue(),
			"remediationorchestrator-fmc-scope-check-client CRB should be pruned after fleetMetadataCache.enabled=false, got: %v", err)
	})

	It("removes Gateway's ClusterRole and ClusterRoleBinding once gateway is disabled (pre-existing gap)", func() {
		createBYOSecrets(ctx)
		Expect(k8sClient.Create(ctx, newMinimalCR())).To(Succeed())
		reconcileToRunning(ctx)

		By("sanity: Gateway's cluster RBAC exists while enabled (the default)")
		gwCR := &rbacv1.ClusterRole{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{
			Name: testNamespace + "-gateway-role",
		}, gwCR)).To(Succeed())

		By("disabling gateway")
		existing := &kubernautv1alpha2.Kubernaut{}
		Expect(k8sClient.Get(ctx, singletonKey(), existing)).To(Succeed())
		f := false
		existing.Spec.Gateway.Enabled = &f
		Expect(k8sClient.Update(ctx, existing)).To(Succeed())

		r := newReconciler()
		for i := 0; i < 3; i++ {
			_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: singletonKey()})
			Expect(err).NotTo(HaveOccurred())
		}

		By("verifying Gateway's ClusterRole and CRB are pruned")
		err := k8sClient.Get(ctx, types.NamespacedName{Name: testNamespace + "-gateway-role"}, gwCR)
		Expect(errors.IsNotFound(err)).To(BeTrue(),
			"gateway-role ClusterRole should be pruned after gateway.enabled=false, got: %v", err)

		gwCRB := &rbacv1.ClusterRoleBinding{}
		err = k8sClient.Get(ctx, types.NamespacedName{Name: testNamespace + "-gateway-role-binding"}, gwCRB)
		Expect(errors.IsNotFound(err)).To(BeTrue(),
			"gateway-role-binding CRB should be pruned after gateway.enabled=false, got: %v", err)
	})

	It("removes the console-access ClusterRole once explicitly enabled apiFrontend is disabled", func() {
		createBYOSecrets(ctx)
		Expect(k8sClient.Create(ctx, newMinimalCR())).To(Succeed())
		reconcileToRunning(ctx)

		By("sanity: console-access ClusterRole exists while apiFrontend is explicitly enabled")
		caCR := &rbacv1.ClusterRole{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{
			Name: resources.ConsoleAccessClusterRoleName,
		}, caCR)).To(Succeed())

		By("disabling apiFrontend")
		existing := &kubernautv1alpha2.Kubernaut{}
		Expect(k8sClient.Get(ctx, singletonKey(), existing)).To(Succeed())
		f := false
		existing.Spec.APIFrontend.Enabled = &f
		Expect(k8sClient.Update(ctx, existing)).To(Succeed())

		r := newReconciler()
		for i := 0; i < 3; i++ {
			_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: singletonKey()})
			Expect(err).NotTo(HaveOccurred())
		}

		By("verifying the console-access ClusterRole is pruned")
		err := k8sClient.Get(ctx, types.NamespacedName{Name: resources.ConsoleAccessClusterRoleName}, caCR)
		Expect(errors.IsNotFound(err)).To(BeTrue(),
			"console-access ClusterRole should be pruned after apiFrontend.enabled=false, got: %v", err)
	})

	It("sweeps a pre-#692 namespace-prefixed console role on upgrade and renders the fixed name instead (#692)", func() {
		createBYOSecrets(ctx)
		Expect(k8sClient.Create(ctx, newMinimalCR())).To(Succeed())
		reconcileToRunning(ctx)

		By("seeding the pre-#692 prefixed leftover the way an older operator rendered it")
		kn := &kubernautv1alpha2.Kubernaut{}
		Expect(k8sClient.Get(ctx, singletonKey(), kn)).To(Succeed())
		leftoverLabels := resources.CommonLabels(kn)
		leftoverLabels[resources.LabelCoreClusterRBAC] = resources.LabelValueTrue
		for _, oldName := range []string{
			testNamespace + "-console-access",
			testNamespace + "-console-reader",
			testNamespace + "-console-inventory-reader",
		} {
			Expect(k8sClient.Create(ctx, &rbacv1.ClusterRole{ObjectMeta: metav1.ObjectMeta{
				Name:   oldName,
				Labels: leftoverLabels,
			}})).To(Succeed(), "seeding pre-#692 leftover %q", oldName)
		}

		By("reconciling")
		r := newReconciler()
		_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: singletonKey()})
		Expect(err).NotTo(HaveOccurred())

		By("the old prefixed names are gone and the fixed names remain")
		for _, oldName := range []string{
			testNamespace + "-console-access",
			testNamespace + "-console-reader",
			testNamespace + "-console-inventory-reader",
		} {
			Expect(errors.IsNotFound(k8sClient.Get(ctx, types.NamespacedName{Name: oldName}, &rbacv1.ClusterRole{}))).To(BeTrue(),
				"pre-#692 console role %q must be pruned by the generic label sweep", oldName)
		}
		for _, newName := range []string{
			resources.ConsoleAccessClusterRoleName,
			resources.ConsoleReaderClusterRoleName,
			resources.ConsoleInventoryReaderClusterRoleName,
		} {
			Expect(k8sClient.Get(ctx, types.NamespacedName{Name: newName}, &rbacv1.ClusterRole{})).To(Succeed(),
				"fixed console role %q must be rendered", newName)
		}
	})

	It("creates hub Fleet caller group RBAC and prunes it when Fleet remote access is disabled (#457)", func() {
		createBYOSecrets(ctx)
		Expect(k8sClient.Create(ctx, newCRWithFMCEnabled())).To(Succeed())
		enableFleetMetadataCache(ctx)
		reconcileToRunning(ctx)

		By("verifying the operator-created Fleet caller roles and group bindings")
		nodeRole := &rbacv1.ClusterRole{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{
			Name: testNamespace + "-fleet-caller-node-reader",
		}, nodeRole)).To(Succeed())
		executionRole := &rbacv1.ClusterRole{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{
			Name: testNamespace + "-fleet-caller-workflow-execution",
		}, executionRole)).To(Succeed())

		readViewBinding := &rbacv1.ClusterRoleBinding{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{
			Name: testNamespace + "-fleet-caller-read-view-binding",
		}, readViewBinding)).To(Succeed())
		Expect(readViewBinding.RoleRef.Name).To(Equal("view"))
		Expect(readViewBinding.Subjects).To(ConsistOf(rbacv1.Subject{
			Kind:     rbacv1.GroupKind,
			APIGroup: rbacv1.GroupName,
			Name:     resources.FleetReadGroup,
		}))

		readNodeBinding := &rbacv1.ClusterRoleBinding{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{
			Name: testNamespace + "-fleet-caller-read-node-reader-binding",
		}, readNodeBinding)).To(Succeed())
		Expect(readNodeBinding.RoleRef.Name).To(Equal(nodeRole.Name))

		executionBinding := &rbacv1.ClusterRoleBinding{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{
			Name: testNamespace + "-fleet-caller-execution-binding",
		}, executionBinding)).To(Succeed())
		Expect(executionBinding.RoleRef.Name).To(Equal(executionRole.Name))
		Expect(executionBinding.Subjects).To(ConsistOf(rbacv1.Subject{
			Kind:     rbacv1.GroupKind,
			APIGroup: rbacv1.GroupName,
			Name:     resources.FleetExecutionGroup,
		}))

		By("disabling Fleet remote access")
		existing := &kubernautv1alpha2.Kubernaut{}
		Expect(k8sClient.Get(ctx, singletonKey(), existing)).To(Succeed())
		f := false
		existing.Spec.Fleet.Enabled = &f
		Expect(k8sClient.Update(ctx, existing)).To(Succeed())

		r := newReconciler()
		for i := 0; i < 3; i++ {
			_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: singletonKey()})
			Expect(err).NotTo(HaveOccurred())
		}

		By("verifying the Fleet caller roles and bindings are pruned")
		for _, name := range []string{
			testNamespace + "-fleet-caller-node-reader",
			testNamespace + "-fleet-caller-workflow-execution",
		} {
			err := k8sClient.Get(ctx, types.NamespacedName{Name: name}, &rbacv1.ClusterRole{})
			Expect(errors.IsNotFound(err)).To(BeTrue(), "ClusterRole %s should be pruned", name)
		}
		for _, name := range []string{
			testNamespace + "-fleet-caller-read-view-binding",
			testNamespace + "-fleet-caller-read-node-reader-binding",
			testNamespace + "-fleet-caller-execution-binding",
		} {
			err := k8sClient.Get(ctx, types.NamespacedName{Name: name}, &rbacv1.ClusterRoleBinding{})
			Expect(errors.IsNotFound(err)).To(BeTrue(), "ClusterRoleBinding %s should be pruned", name)
		}
	})
})
