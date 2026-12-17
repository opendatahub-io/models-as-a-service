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
	"filepath"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/runtime/serializer"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/apiutil"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	maasv1alpha1 "github.com/opendatahub-io/models-as-a-service/maas-controller/api/maas/v1alpha1"
	pkgtest "github.com/opendatahub-io/models-as-a-service/maas-controller/pkg/testing"
)

func TestMaaSSubscriptionOrganizationRoundTrip(t *testing.T) {
	RegisterFailHandler(Fail)
	RunSpecs(t, "MaaSSubscription Organization Suite")
}

var envTest *pkgtest.Client

var _ = BeforeSuite(func(ctx SpecContext) {
	crdBases := filepath.Join(pkgtest.ProjectRoot(), "deployment", "base", "maas-controller", "crd", "bases")
	envTest = pkgtest.Configure(
		pkgtest.WithScheme(clientgoscheme.AddToScheme, maasv1alpha1.AddToScheme),
		pkgtest.WithCRDs(
			filepath.Join(crdBases, "maas.opendatahub.io_maassubscriptions.yaml"),
			filepath.Join(crdBases, "maas.opendatahub.io_maasauthpolicies.yaml"),
			filepath.Join(crdBases, "maas.opendatahub.io_maastenantconfigs.yaml"),
			// The AITenant status schema checks share this API server.
			filepath.Join(crdBases, "maas.opendatahub.io_aitenants.yaml"),
		),
	).Start()
	Expect(envTest.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "maas-subscription-organization"}})).To(Succeed())
})

var _ = Describe("ConditionReason status admission boundaries", func() {
	const namespace = "maas-subscription-organization"

	It("validates subscription model and token-rate-limit reasons", func(ctx SpecContext) {
		strict := client.FieldValidation(metav1.FieldValidationStrict)
		updateReasons := func(name string, modelReason, rateLimitReason maasv1alpha1.ConditionReason) error {
			sub := organizationSubscription(name, "")
			Expect(envTest.Create(ctx, sub, strict)).To(Succeed())

			var current maasv1alpha1.MaaSSubscription
			Expect(envTest.Get(ctx, client.ObjectKeyFromObject(sub), &current)).To(Succeed())
			current.Status.ModelRefStatuses = []maasv1alpha1.ModelRefStatus{{
				ResourceRefStatus: maasv1alpha1.ResourceRefStatus{
					Name: "model", Namespace: namespace, Ready: true, Reason: modelReason,
				},
			}}
			current.Status.TokenRateLimitStatuses = []maasv1alpha1.TokenRateLimitStatus{{
				ResourceRefStatus: maasv1alpha1.ResourceRefStatus{
					Name: "model-trlp", Namespace: namespace, Ready: true, Reason: rateLimitReason,
				},
				Model: "model",
			}}
			return envTest.Status().Update(ctx, &current, strict)
		}

		Expect(updateReasons("subscription-reason-valid",
			maasv1alpha1.ReasonNotApplicable, maasv1alpha1.ReasonNotApplicable)).To(Succeed())

		err := updateReasons("subscription-model-reason-unknown", "VendorSpecificReason", maasv1alpha1.ReasonNotApplicable)
		Expect(apierrors.IsInvalid(err)).To(BeTrue(), "%v", err)
		Expect(err.Error()).To(ContainSubstring("status.modelRefStatuses[0].reason"))
		Expect(err.Error()).NotTo(ContainSubstring("status.tokenRateLimitStatuses[0].reason"))

		err = updateReasons("subscription-rate-limit-reason-unknown", maasv1alpha1.ReasonNotApplicable, "VendorSpecificReason")
		Expect(apierrors.IsInvalid(err)).To(BeTrue(), "%v", err)
		Expect(err.Error()).To(ContainSubstring("status.tokenRateLimitStatuses[0].reason"))
		Expect(err.Error()).NotTo(ContainSubstring("status.modelRefStatuses[0].reason"))
	})

	It("validates auth policy reasons", func(ctx SpecContext) {
		strict := client.FieldValidation(metav1.FieldValidationStrict)
		updateReason := func(name string, reason maasv1alpha1.ConditionReason) (*maasv1alpha1.MaaSAuthPolicy, error) {
			policy := authPolicyWithReason(name, reason)
			status := policy.Status
			Expect(envTest.Create(ctx, policy, strict)).To(Succeed())
			var current maasv1alpha1.MaaSAuthPolicy
			Expect(envTest.Get(ctx, client.ObjectKeyFromObject(policy), &current)).To(Succeed())
			current.Status = status
			return &current, envTest.Status().Update(ctx, &current, strict)
		}

		_, err := updateReason("auth-policy-reason-valid", maasv1alpha1.ReasonNotApplicable)
		Expect(err).To(Succeed())
		_, err = updateReason("auth-policy-reason-unknown", "VendorSpecificReason")
		Expect(apierrors.IsInvalid(err)).To(BeTrue())
		Expect(err.Error()).To(ContainSubstring("reason"))
	})

	It("rejects a raw empty subscription reason in each status list", func(ctx SpecContext) {
		dynamicClient, err := dynamic.NewForConfig(envTest.Config)
		Expect(err).NotTo(HaveOccurred())

		for _, tc := range []struct {
			name  string
			field string
			entry map[string]any
		}{
			{"subscription-empty-model-reason", "modelRefStatuses", map[string]any{
				"name": "model", "namespace": namespace, "ready": true, "reason": "",
			}},
			{"subscription-empty-rate-limit-reason", "tokenRateLimitStatuses", map[string]any{
				"name": "model-trlp", "namespace": namespace, "ready": true, "reason": "", "model": "model",
			}},
		} {
			By(tc.field)
			sub := organizationSubscription(tc.name, "")
			Expect(envTest.Create(ctx, sub)).To(Succeed())

			current := &unstructured.Unstructured{}
			current.SetGroupVersionKind(schema.GroupVersionKind{
				Group: "maas.opendatahub.io", Version: "v1alpha1", Kind: "MaaSSubscription",
			})
			Expect(envTest.Get(ctx, client.ObjectKeyFromObject(sub), current)).To(Succeed())
			Expect(unstructured.SetNestedSlice(current.Object, []any{tc.entry}, "status", tc.field)).To(Succeed())

			_, err = dynamicClient.Resource(schema.GroupVersionResource{
				Group: "maas.opendatahub.io", Version: "v1alpha1", Resource: "maassubscriptions",
			}).Namespace(namespace).UpdateStatus(ctx, current, metav1.UpdateOptions{})
			Expect(apierrors.IsInvalid(err)).To(BeTrue(), "%v", err)
			Expect(err.Error()).To(ContainSubstring("status." + tc.field + "[0].reason"))
		}
	})
})

var _ = Describe("MaaSSubscription organization association", func() {
	const namespace = "maas-subscription-organization"

	It("round-trips associations and supports multiple subscriptions per organization", func(ctx SpecContext) {
		strict := client.FieldValidation(metav1.FieldValidationStrict)
		marked := organizationSubscription("marked", "grid-org-a")
		shared := organizationSubscription("shared", "grid-org-a")
		unmarked := organizationSubscription("legacy", "")

		Expect(envTest.Create(ctx, marked, strict)).To(Succeed())
		Expect(envTest.Create(ctx, shared, strict)).To(Succeed())
		Expect(envTest.Create(ctx, unmarked, strict)).To(Succeed())

		for _, name := range []string{"marked", "shared"} {
			var got maasv1alpha1.MaaSSubscription
			Expect(envTest.Get(ctx, client.ObjectKey{Namespace: namespace, Name: name}, &got)).To(Succeed())
			Expect(got.Spec.OrganizationID()).To(Equal("grid-org-a"))
		}

		var legacy maasv1alpha1.MaaSSubscription
		Expect(envTest.Get(ctx, client.ObjectKey{Namespace: namespace, Name: "legacy"}, &legacy)).To(Succeed())
		Expect(legacy.Spec.OrganizationID()).To(BeEmpty())
	})

	It("safely adopts a legacy subscription once and then preserves the association", func(ctx SpecContext) {
		legacy := organizationSubscription("adopt-me", "")
		Expect(envTest.Create(ctx, legacy)).To(Succeed())

		legacy.Spec.Organization = &maasv1alpha1.SubscriptionOrganization{ID: "grid-org-a"}
		Expect(envTest.Update(ctx, legacy)).To(Succeed())

		var adopted maasv1alpha1.MaaSSubscription
		Expect(envTest.Get(ctx, client.ObjectKeyFromObject(legacy), &adopted)).To(Succeed())
		Expect(adopted.Spec.OrganizationID()).To(Equal("grid-org-a"))

		adopted.Spec.Organization = &maasv1alpha1.SubscriptionOrganization{ID: "grid-org-b"}
		err := envTest.Update(ctx, &adopted)
		Expect(apierrors.IsInvalid(err)).To(BeTrue())
		Expect(err.Error()).To(ContainSubstring("organization.id is immutable"))

		var current maasv1alpha1.MaaSSubscription
		Expect(envTest.Get(ctx, client.ObjectKeyFromObject(legacy), &current)).To(Succeed())
		current.Spec.Organization = nil
		err = envTest.Update(ctx, &current)
		Expect(apierrors.IsInvalid(err)).To(BeTrue())
		Expect(err.Error()).To(ContainSubstring("organization.id is immutable"))
	})

	It("rejects malformed organization identifiers", func(ctx SpecContext) {
		strict := client.FieldValidation(metav1.FieldValidationStrict)

		empty := organizationSubscription("empty-organization", "")
		empty.Spec.Organization = &maasv1alpha1.SubscriptionOrganization{ID: ""}
		err := envTest.Create(ctx, empty, strict)
		Expect(apierrors.IsInvalid(err)).To(BeTrue())
		Expect(err.Error()).To(ContainSubstring("spec.organization.id"))

		tooLong := organizationSubscription("long-organization", "")
		tooLong.Spec.Organization = &maasv1alpha1.SubscriptionOrganization{ID: strings.Repeat("a", 254)}
		err = envTest.Create(ctx, tooLong, strict)
		Expect(apierrors.IsInvalid(err)).To(BeTrue())
		Expect(err.Error()).To(ContainSubstring("spec.organization.id"))
	})

	It("defaults and validates the inference priority class", func(ctx SpecContext) {
		strict := client.FieldValidation(metav1.FieldValidationStrict)

		omitted := organizationSubscription("priority-class-default", "")
		Expect(envTest.Create(ctx, omitted, strict)).To(Succeed())
		critical := organizationSubscription("priority-class-critical", "")
		critical.Spec.InferencePriorityClass = maasv1alpha1.InferencePriorityClassCritical
		Expect(envTest.Create(ctx, critical, strict)).To(Succeed())
		sheddable := organizationSubscription("priority-class-sheddable", "")
		sheddable.Spec.InferencePriorityClass = maasv1alpha1.InferencePriorityClassSheddable
		Expect(envTest.Create(ctx, sheddable, strict)).To(Succeed())

		for name, want := range map[string]string{
			"priority-class-default":   maasv1alpha1.InferencePriorityClassCritical,
			"priority-class-critical":  maasv1alpha1.InferencePriorityClassCritical,
			"priority-class-sheddable": maasv1alpha1.InferencePriorityClassSheddable,
		} {
			var got maasv1alpha1.MaaSSubscription
			Expect(envTest.Get(ctx, client.ObjectKey{Namespace: namespace, Name: name}, &got)).To(Succeed())
			Expect(got.Spec.InferencePriorityClass).To(Equal(want))
		}

		for name, value := range map[string]string{
			"priority-class-urgent":  "urgent",
			"priority-class-capital": "Critical",
			"priority-class-upper":   "SHEDDABLE",
		} {
			invalid := organizationSubscription(name, "")
			invalid.Spec.InferencePriorityClass = value
			err := envTest.Create(ctx, invalid, strict)
			Expect(apierrors.IsInvalid(err)).To(BeTrue())
			Expect(err.Error()).To(ContainSubstring("spec.inferencePriorityClass"))
		}
	})

	It("keeps the association available for Pending, Failed, and Degraded subscriptions", func(ctx SpecContext) {
		sub := organizationSubscription("lifecycle", "grid-org-a")
		Expect(envTest.Create(ctx, sub)).To(Succeed())

		for _, phase := range []maasv1alpha1.Phase{
			maasv1alpha1.PhasePending,
			maasv1alpha1.PhaseFailed,
			maasv1alpha1.PhaseDegraded,
		} {
			var current maasv1alpha1.MaaSSubscription
			Expect(envTest.Get(ctx, client.ObjectKeyFromObject(sub), &current)).To(Succeed())
			current.Status.Phase = phase
			Expect(envTest.Status().Update(ctx, &current)).To(Succeed())

			var readBack maasv1alpha1.MaaSSubscription
			Expect(envTest.Get(ctx, client.ObjectKeyFromObject(sub), &readBack)).To(Succeed())
			Expect(readBack.Status.Phase).To(Equal(phase))
			Expect(readBack.Spec.OrganizationID()).To(Equal("grid-org-a"))
		}
	})
})

func organizationSubscription(name, organizationID string) *maasv1alpha1.MaaSSubscription {
	sub := &maasv1alpha1.MaaSSubscription{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "maas-subscription-organization"},
		Spec: maasv1alpha1.MaaSSubscriptionSpec{
			Owner: maasv1alpha1.OwnerSpec{
				Groups: []maasv1alpha1.GroupReference{{Name: "grid-users"}},
			},
			ModelRefs: []maasv1alpha1.ModelSubscriptionRef{{
				Name:      "model",
				Namespace: "maas-subscription-organization",
				Unlimited: true,
			}},
		},
	}
	if organizationID != "" {
		sub.Spec.Organization = &maasv1alpha1.SubscriptionOrganization{ID: organizationID}
	}
	return sub
}

func authPolicyWithReason(name string, reason maasv1alpha1.ConditionReason) *maasv1alpha1.MaaSAuthPolicy {
	const namespace = "maas-subscription-organization"
	return &maasv1alpha1.MaaSAuthPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace},
		Spec: maasv1alpha1.MaaSAuthPolicySpec{
			ModelRefs: []maasv1alpha1.ModelRef{{Name: "model", Namespace: namespace}},
			Subjects: maasv1alpha1.SubjectSpec{
				Groups: []maasv1alpha1.GroupReference{{Name: "grid-users"}},
			},
		},
		Status: maasv1alpha1.MaaSAuthPolicyStatus{
			AuthPolicies: []maasv1alpha1.AuthPolicyRefStatus{{
				ResourceRefStatus: maasv1alpha1.ResourceRefStatus{
					Name: name + "-kuadrant", Namespace: namespace, Ready: true, Reason: reason,
				},
				Model:          "model",
				ModelNamespace: namespace,
			}},
		},
	}
}
