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
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	maasv1alpha1 "github.com/opendatahub-io/models-as-a-service/maas-controller/api/maas/v1alpha1"
	pkgtest "github.com/opendatahub-io/models-as-a-service/maas-controller/pkg/testing"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

var _ = Describe("MaasTenantConfig Responses web search", func() {
	tenantConfig := func(ctx SpecContext, responses *maasv1alpha1.TenantResponsesConfig) *maasv1alpha1.MaasTenantConfig {
		return &maasv1alpha1.MaasTenantConfig{
			ObjectMeta: metav1.ObjectMeta{
				Name:      maasv1alpha1.MaasTenantConfigInstanceName,
				Namespace: pkgtest.NewTestNamespace(ctx, envTest).Name,
			},
			Spec: maasv1alpha1.MaasTenantConfigSpec{Responses: responses},
		}
	}
	webSearch := func(provider, name, key string) *maasv1alpha1.TenantResponsesConfig {
		return &maasv1alpha1.TenantResponsesConfig{WebSearch: &maasv1alpha1.TenantWebSearchConfig{
			Provider:            provider,
			CredentialSecretRef: maasv1alpha1.SecretKeyReference{Name: name, Key: key},
		}}
	}
	strict := client.FieldValidation(metav1.FieldValidationStrict)

	DescribeTable("accepts each provider",
		func(ctx SpecContext, provider string) {
			config := tenantConfig(ctx, webSearch(provider, "web-search", "api-key"))

			Expect(envTest.Create(ctx, config, strict)).To(Succeed())

			var stored maasv1alpha1.MaasTenantConfig
			Expect(envTest.Get(ctx, client.ObjectKeyFromObject(config), &stored)).To(Succeed())
			Expect(stored.Spec.Responses).To(Equal(config.Spec.Responses))
		},
		Entry("Brave", "Brave"),
		Entry("Tavily", "Tavily"),
		Entry("You", "You"),
	)

	DescribeTable("rejects invalid web search config",
		func(ctx SpecContext, responses *maasv1alpha1.TenantResponsesConfig, field string) {
			err := envTest.Create(ctx, tenantConfig(ctx, responses), strict)

			Expect(apierrors.IsInvalid(err)).To(BeTrue(), "error: %v", err)
			Expect(err.Error()).To(ContainSubstring(field))
		},
		Entry("an unknown provider", webSearch("Google", "web-search", "api-key"), "spec.responses.webSearch.provider"),
		Entry("a missing provider", webSearch("", "web-search", "api-key"), "spec.responses.webSearch.provider"),
		Entry("a missing Secret name", webSearch("Brave", "", "api-key"), "spec.responses.webSearch.credentialSecretRef.name"),
		Entry("an invalid Secret name", webSearch("Brave", "Web_Search", "api-key"), "spec.responses.webSearch.credentialSecretRef.name"),
		Entry("a missing Secret key", webSearch("Brave", "web-search", ""), "spec.responses.webSearch.credentialSecretRef.key"),
	)

	It("is optional, and so is the responses block", func(ctx SpecContext) {
		Expect(envTest.Create(ctx, tenantConfig(ctx, &maasv1alpha1.TenantResponsesConfig{}), strict)).To(Succeed())
	})
})
