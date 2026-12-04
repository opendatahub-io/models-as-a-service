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
