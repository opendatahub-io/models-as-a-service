/*
Copyright 2026.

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

package v1alpha1_test

import (
	"strings"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	maasv1alpha1 "github.com/opendatahub-io/models-as-a-service/maas-controller/api/maas/v1alpha1"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

// The generated AITenant CRD must reject an incomplete or invalid
// status.consumerPortal: an absent object means "not served", so a present one
// always carries both fields and an https URL.
var _ = Describe("AITenant status.consumerPortal schema", func() {
	const namespace = "aitenant-portal-status"

	BeforeEach(func(ctx SpecContext) {
		err := envTest.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: namespace}})
		if err != nil && !apierrors.IsAlreadyExists(err) {
			Expect(err).NotTo(HaveOccurred())
		}
	})

	newTenant := func(ctx SpecContext, name string) *maasv1alpha1.AITenant {
		tenant := &maasv1alpha1.AITenant{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace}}
		Expect(envTest.Create(ctx, tenant)).To(Succeed())
		return tenant
	}

	It("accepts a complete portal status and an absent one", func(ctx SpecContext) {
		tenant := newTenant(ctx, "complete")
		tenant.Status.ConsumerPortal = &maasv1alpha1.AITenantConsumerPortalStatus{
			URL: "https://maas.apps.example.com/maas-portal/", AuthMode: "OpenShift",
		}
		Expect(envTest.Status().Update(ctx, tenant)).To(Succeed())

		tenant.Status.ConsumerPortal = nil
		Expect(envTest.Status().Update(ctx, tenant)).To(Succeed())
	})

	DescribeTable("rejects incomplete or invalid portal status",
		func(ctx SpecContext, portal *maasv1alpha1.AITenantConsumerPortalStatus, want string) {
			tenant := newTenant(ctx, "invalid-"+strings.ToLower(strings.ReplaceAll(CurrentSpecReport().LeafNodeText, " ", "-")))
			tenant.Status.ConsumerPortal = portal
			err := envTest.Status().Update(ctx, tenant)
			Expect(apierrors.IsInvalid(err)).To(BeTrue(), "got %v", err)
			Expect(err.Error()).To(ContainSubstring(want))
		},
		Entry("empty object", &maasv1alpha1.AITenantConsumerPortalStatus{}, "consumerPortal.url"),
		Entry("url only", &maasv1alpha1.AITenantConsumerPortalStatus{URL: "https://maas.apps.example.com/maas-portal/"}, "consumerPortal.authMode"),
		Entry("auth mode only", &maasv1alpha1.AITenantConsumerPortalStatus{AuthMode: "OIDC"}, "consumerPortal.url"),
		Entry("plain http url", &maasv1alpha1.AITenantConsumerPortalStatus{URL: "http://maas.apps.example.com/maas-portal/", AuthMode: "OIDC"}, "consumerPortal.url"),
		Entry("unknown auth mode", &maasv1alpha1.AITenantConsumerPortalStatus{URL: "https://maas.apps.example.com/maas-portal/", AuthMode: "SAML"}, "consumerPortal.authMode"),
	)
})

// The generated AITenant CRD must reject a status.dataPlane that does not say
// what the mode was decided for.
var _ = Describe("AITenant status.dataPlane schema", func() {
	const namespace = "aitenant-dataplane-status"

	complete := func() *maasv1alpha1.AITenantDataPlaneStatus {
		return &maasv1alpha1.AITenantDataPlaneStatus{
			Mode:               maasv1alpha1.AITenantDataPlaneModePraxis,
			ObservedGeneration: 1,
			ObservedGateway:    maasv1alpha1.AITenantObservedGateway{Namespace: "openshift-ingress", Name: "acme-gw", UID: "33bf469a-f527-4b5d-b447-aef961365755"},
		}
	}

	BeforeEach(func(ctx SpecContext) {
		err := envTest.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: namespace}})
		if err != nil && !apierrors.IsAlreadyExists(err) {
			Expect(err).NotTo(HaveOccurred())
		}
	})

	newTenant := func(ctx SpecContext, name string) *maasv1alpha1.AITenant {
		tenant := &maasv1alpha1.AITenant{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace}}
		Expect(envTest.Create(ctx, tenant)).To(Succeed())
		return tenant
	}

	DescribeTable("stores a complete data plane status",
		func(ctx SpecContext, mode maasv1alpha1.AITenantDataPlaneMode) {
			tenant := newTenant(ctx, "complete-"+strings.ToLower(string(mode)))
			want := complete()
			want.Mode = mode
			tenant.Status.DataPlane = want.DeepCopy()
			Expect(envTest.Status().Update(ctx, tenant)).To(Succeed())

			stored := &maasv1alpha1.AITenant{}
			Expect(envTest.Get(ctx, client.ObjectKeyFromObject(tenant), stored)).To(Succeed())
			Expect(stored.Status.DataPlane).To(Equal(want))
		},
		Entry("EnvoyExtProc", maasv1alpha1.AITenantDataPlaneModeEnvoyExtProc),
		Entry("Praxis", maasv1alpha1.AITenantDataPlaneModePraxis),
	)

	It("keeps the Praxis mode once it is set", func(ctx SpecContext) {
		tenant := newTenant(ctx, "final")
		tenant.Status.DataPlane = complete()
		tenant.Status.DataPlane.Mode = maasv1alpha1.AITenantDataPlaneModeEnvoyExtProc
		Expect(envTest.Status().Update(ctx, tenant)).To(Succeed())
		tenant.Status.DataPlane.Mode = maasv1alpha1.AITenantDataPlaneModePraxis
		Expect(envTest.Status().Update(ctx, tenant)).To(Succeed())

		By("rejecting another mode")
		back := tenant.DeepCopy()
		back.Status.DataPlane.Mode = maasv1alpha1.AITenantDataPlaneModeEnvoyExtProc
		Expect(envTest.Status().Update(ctx, back)).To(MatchError(ContainSubstring("Praxis is final")))

		By("rejecting its removal")
		removed := tenant.DeepCopy()
		removed.Status.DataPlane = nil
		Expect(envTest.Status().Update(ctx, removed)).To(MatchError(ContainSubstring("Praxis is final")))

		By("rejecting the removal of the whole status")
		cleared := tenant.DeepCopy()
		Expect(envTest.Status().Patch(ctx, cleared, client.RawPatch(types.MergePatchType, []byte(`{"status":null}`)))).
			To(MatchError(ContainSubstring("status.dataPlane.mode: Forbidden: Praxis is final")))

		By("accepting a patch of another status field")
		terminating := tenant.DeepCopy()
		terminating.Status.Phase = "Terminating"
		Expect(envTest.Status().Patch(ctx, terminating, client.MergeFrom(tenant))).To(Succeed())
		tenant = terminating

		By("accepting the same mode for a newer generation")
		tenant.Status.DataPlane.ObservedGeneration = 2
		Expect(envTest.Status().Update(ctx, tenant)).To(Succeed())
	})

	It("does not default an absent data plane status", func(ctx SpecContext) {
		tenant := newTenant(ctx, "absent")
		tenant.Status.Phase = "Active"
		Expect(envTest.Status().Update(ctx, tenant)).To(Succeed())

		stored := &maasv1alpha1.AITenant{}
		Expect(envTest.Get(ctx, client.ObjectKeyFromObject(tenant), stored)).To(Succeed())
		Expect(stored.Status.DataPlane).To(BeNil())
	})

	DescribeTable("rejects incomplete or invalid data plane status",
		func(ctx SpecContext, change func(*maasv1alpha1.AITenantDataPlaneStatus), want string) {
			tenant := newTenant(ctx, "invalid-"+strings.ToLower(strings.ReplaceAll(CurrentSpecReport().LeafNodeText, " ", "-")))
			tenant.Status.DataPlane = complete()
			change(tenant.Status.DataPlane)
			err := envTest.Status().Update(ctx, tenant)
			Expect(apierrors.IsInvalid(err)).To(BeTrue(), "got %v", err)
			Expect(err.Error()).To(ContainSubstring(want))
		},
		Entry("no mode", func(s *maasv1alpha1.AITenantDataPlaneStatus) { s.Mode = "" }, "dataPlane.mode"),
		Entry("unknown mode", func(s *maasv1alpha1.AITenantDataPlaneStatus) { s.Mode = "praxis" }, "dataPlane.mode"),
		Entry("no generation", func(s *maasv1alpha1.AITenantDataPlaneStatus) { s.ObservedGeneration = 0 }, "dataPlane.observedGeneration"),
		Entry("no gateway namespace", func(s *maasv1alpha1.AITenantDataPlaneStatus) { s.ObservedGateway.Namespace = "" }, "dataPlane.observedGateway.namespace"),
		Entry("no gateway name", func(s *maasv1alpha1.AITenantDataPlaneStatus) { s.ObservedGateway.Name = "" }, "dataPlane.observedGateway.name"),
		Entry("no gateway uid", func(s *maasv1alpha1.AITenantDataPlaneStatus) { s.ObservedGateway.UID = "" }, "dataPlane.observedGateway.uid"),
	)
})
