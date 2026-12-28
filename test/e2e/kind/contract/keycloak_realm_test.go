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

package contract

import (
	"strconv"
	"strings"

	. "github.com/onsi/ginkgo/v2" //nolint:revive,staticcheck
	. "github.com/onsi/gomega"    //nolint:revive,staticcheck

	kind "github.com/jordigilh/kubernaut-operator/test/e2e/kind"
)

var _ = Describe("Keycloak realm fixture", func() {
	// #723: the console oauth2-proxy requests offline_access, and the
	// hand-authored realm import does not auto-seed Keycloak's standard
	// scopes, so every referenced scope must be defined in clientScopes or
	// the login request dies with invalid_scope.
	It("defines every client scope its clients reference", func() {
		Expect(kind.ValidateQualificationRealmScopeReferences()).To(Succeed())
	})

	// #723 follow-up: Keycloak's import batches ALL clientScope upserts
	// together, so one description over H2's 255-char DESCRIPTION limit
	// aborts the whole realm import and the Keycloak pod never becomes
	// ready (receipt: kubernaut#2945's first CI run failed every
	// Keycloak-deploying lane at rollout with a 443/478-char description).
	It("keeps every clientScope description under the H2 255-char limit", func() {
		Expect(kind.ValidateQualificationRealmScopeDescriptions()).To(Succeed())
	})

	// Boundary probes for the same limit: 255 chars passes, 256 fails, and
	// the failure names the offending scope. H2's VARCHAR limit counts
	// characters, not UTF-8 bytes, so the non-ASCII probes pin the
	// counting semantics (256 'é' are 512 bytes).
	It("rejects clientScope descriptions over the H2 255-char limit", func() {
		mk := func(description string) string {
			realm := `{"clientScopes":[{"name":"probe","description":` + strconv.Quote(description) + `}]}`
			return realm
		}

		Expect(kind.ValidateRealmScopeDescriptionLimits(mk(strings.Repeat("x", 255)))).To(Succeed())

		err := kind.ValidateRealmScopeDescriptionLimits(mk(strings.Repeat("x", 256)))
		Expect(err).To(MatchError(ContainSubstring(`client scope "probe" description is 256 chars`)))

		Expect(kind.ValidateRealmScopeDescriptionLimits(mk(strings.Repeat("é", 255)))).To(Succeed())

		err = kind.ValidateRealmScopeDescriptionLimits(mk(strings.Repeat("é", 256)))
		Expect(err).To(MatchError(ContainSubstring(`client scope "probe" description is 256 chars`)))

		// Astral-plane characters count 2 UTF-16 code units each (Java
		// String.length, H2's VARCHAR semantics): 128 = 256 units fails,
		// 127 = 254 units passes.
		Expect(kind.ValidateRealmScopeDescriptionLimits(mk(strings.Repeat("\U0001F600", 127)))).To(Succeed())

		err = kind.ValidateRealmScopeDescriptionLimits(mk(strings.Repeat("\U0001F600", 128)))
		Expect(err).To(MatchError(ContainSubstring(`client scope "probe" description is 256 chars`)))
	})

	// Keycloak realm-import creates users with NO default roles, so the
	// client scope grant alone is insufficient: a role-less sre-user gets
	// HTTP 400 not_allowed at the token endpoint and console login breaks.
	It("grants the offline_access realm role to every realm user", func() {
		Expect(kind.ValidateQualificationRealmUserOfflineRole()).To(Succeed())
	})

	// Failure-arm probe for the same invariant: a role-less user fails,
	// naming the user; an empty user list fails; the granted shape passes.
	It("rejects realm documents whose users lack the offline_access role", func() {
		mk := func(users string) string {
			return `{"users":[` + users + `]}`
		}

		granted := mk(`{"username":"sre-user","realmRoles":["offline_access"]}`)
		Expect(kind.ValidateRealmUserOfflineRole(granted)).To(Succeed())

		err := kind.ValidateRealmUserOfflineRole(mk(`{"username":"sre-user","realmRoles":[]}`))
		Expect(err).To(MatchError(ContainSubstring(`user "sre-user" lacks the offline_access realm role`)))

		err = kind.ValidateRealmUserOfflineRole(mk(`{"username":"sre-user"}`))
		Expect(err).To(MatchError(ContainSubstring(`user "sre-user" lacks the offline_access realm role`)))

		err = kind.ValidateRealmUserOfflineRole(mk(``))
		Expect(err).To(MatchError(ContainSubstring("realm document declares no users")))
	})
})
