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

var _ = Describe("MaasTenantConfig batch creation rate limit", func() {
	tenantConfig := func(ctx SpecContext, batch *maasv1alpha1.TenantBatchConfig) *maasv1alpha1.MaasTenantConfig {
		return &maasv1alpha1.MaasTenantConfig{
			ObjectMeta: metav1.ObjectMeta{
				Name:      maasv1alpha1.MaasTenantConfigInstanceName,
				Namespace: pkgtest.NewTestNamespace(ctx, envTest).Name,
			},
			Spec: maasv1alpha1.MaasTenantConfigSpec{Batch: batch},
		}
	}
	strict := client.FieldValidation(metav1.FieldValidationStrict)

	DescribeTable("accepts a limit and a window in range",
		func(ctx SpecContext, limit int32, window string) {
			config := tenantConfig(ctx, &maasv1alpha1.TenantBatchConfig{
				CreationRateLimit: &maasv1alpha1.BatchCreationRateLimit{Limit: limit, Window: window},
			})

			Expect(envTest.Create(ctx, config, strict)).To(Succeed())

			var stored maasv1alpha1.MaasTenantConfig
			Expect(envTest.Get(ctx, client.ObjectKeyFromObject(config), &stored)).To(Succeed())
			Expect(stored.Spec.Batch.CreationRateLimit).To(Equal(&maasv1alpha1.BatchCreationRateLimit{Limit: limit, Window: window}))
		},
		Entry("the smallest limit and window", int32(1), "1s"),
		Entry("the largest limit over a day", int32(1000000), "24h"),
	)

	DescribeTable("rejects a limit or a window out of range",
		func(ctx SpecContext, limit int32, window string, field string) {
			config := tenantConfig(ctx, &maasv1alpha1.TenantBatchConfig{
				CreationRateLimit: &maasv1alpha1.BatchCreationRateLimit{Limit: limit, Window: window},
			})

			err := envTest.Create(ctx, config, strict)

			Expect(apierrors.IsInvalid(err)).To(BeTrue(), "error: %v", err)
			Expect(err.Error()).To(ContainSubstring(field))
		},
		Entry("a zero limit", int32(0), "1m", "spec.batch.creationRateLimit.limit"),
		Entry("a limit above the maximum", int32(1000001), "1m", "spec.batch.creationRateLimit.limit"),
		Entry("a window in days", int32(20), "1d", "spec.batch.creationRateLimit.window"),
		Entry("a zero window", int32(20), "0m", "spec.batch.creationRateLimit.window"),
	)

	It("is optional, and so is the batch block", func(ctx SpecContext) {
		Expect(envTest.Create(ctx, tenantConfig(ctx, &maasv1alpha1.TenantBatchConfig{}), strict)).To(Succeed())
	})
})
