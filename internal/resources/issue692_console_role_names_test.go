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

	rbacv1 "k8s.io/api/rbac/v1"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	kubernautv1alpha2 "github.com/jordigilh/kubernaut-operator/api/v1alpha2"
)

// Issue #692: the three console ClusterRoles use fixed, prefix-free names.
//
// Business context: the roles-only model (#682/#684) leaves every console
// binding to the administrator. A namespace-derived name forced the
// administrator to derive the role name from the CR location before writing
// a ClusterRoleBinding, and a wrong guess failed silently as a SAR denial
// (login succeeds, then every console read/tool call 403s). Fixed documented
// constants make the provisioning step copy-paste from the docs and make a
// wrong binding name an obvious not-found error instead of a silent 403.
//
// Control mapping: predictable, documented role names are part of access
// provisioning (SOC 2 CC6.1) and least-privilege assignment (FedRAMP AC-6);
// OWASP ASVS V4.1 requires access control decisions to operate on defined
// structures, not guessed identifiers.
var _ = Describe("Issue 692: console role names", func() {
	consoleRoleNames := []string{
		ConsoleAccessClusterRoleName,
		ConsoleReaderClusterRoleName,
		ConsoleInventoryReaderClusterRoleName,
	}

	renderedNames := func(kn *kubernautv1alpha2.Kubernaut) []string {
		return []string{
			ConsoleAccessClusterRole(kn).GetName(),
			ConsoleReaderClusterRole(kn).GetName(),
			ConsoleInventoryReaderClusterRole(kn).GetName(),
		}
	}

	It("renders the documented fixed names [CC6.1, AC-6; ASVS V4.1]", func() {
		kn := testKubernautWithAF()
		Expect(renderedNames(kn)).To(Equal(consoleRoleNames))
	})

	It("derives no name component from the CR namespace [CC6.1, AC-6]", func() {
		for _, ns := range []string{"kubernaut-system", "custom-ns", "a"} {
			kn := testKubernautWithAF()
			kn.Namespace = ns
			for _, name := range renderedNames(kn) {
				Expect(strings.HasPrefix(name, ns+"-")).To(BeFalse(),
					"#692: console role %q must not carry the CR namespace prefix", name)
				Expect(name).To(HavePrefix("kubernaut-console-"),
					"#692: console role names are fixed kubernaut-console-* constants")
			}
		}
	})

	It("is namespace-independent for the whole singleton name space [CC6.1]", func() {
		// The webhook enforces one Kubernaut CR named "kubernaut" per
		// cluster, so the same fixed names are correct wherever the CR
		// lives. This pins that renaming the roles did not quietly keep
		// a per-instance disambiguator that could collide or drift.
		a := testKubernautWithAF()
		a.Namespace = "kubernaut-system"
		b := testKubernautWithAF()
		b.Namespace = "elsewhere"
		Expect(renderedNames(a)).To(Equal(renderedNames(b)))
	})

	It("stays a cluster-scoped ClusterRole so the cluster-scoped SAR checks keep working [AC-6]", func() {
		// The #692 spike: the console gate (kubernaut.ai/console use),
		// the three tools capability SARs and the default unfiltered
		// inventory list SAR are cluster-scoped; a namespaced Role bound
		// via RoleBinding can never satisfy them. The roles must remain
		// ClusterRoles (only their names changed).
		kn := testKubernautWithAF()
		for _, role := range []*rbacv1.ClusterRole{
			ConsoleAccessClusterRole(kn),
			ConsoleReaderClusterRole(kn),
			ConsoleInventoryReaderClusterRole(kn),
		} {
			Expect(role).NotTo(BeNil())
			Expect(role.Namespace).To(BeEmpty(), "console roles must stay cluster-scoped (#692 spike)")
		}
	})

	It("keeps the fixed names within the Kubernetes name length budget", func() {
		for _, name := range consoleRoleNames {
			Expect(len(name)).To(BeNumerically("<=", maxK8sNameLen))
		}
	})
})
