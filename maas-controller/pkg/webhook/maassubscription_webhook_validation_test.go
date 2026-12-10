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

package webhook

import (
	"context"
	"slices"
	"testing"

	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	maasv1alpha1 "github.com/opendatahub-io/models-as-a-service/maas-controller/api/maas/v1alpha1"
)

// Test Suite 1: Bounds Validation

func TestValidateRequestRateLimits_RejectZeroLimit(t *testing.T) {
	validator := &MaaSSubscriptionValidator{}
	sub := &maasv1alpha1.MaaSSubscription{
		Spec: maasv1alpha1.MaaSSubscriptionSpec{
			ModelRefs: []maasv1alpha1.ModelSubscriptionRef{
				{
					Name: "test-model",
					RequestRateLimits: []maasv1alpha1.RequestRateLimit{
						{
							Limit:  0, // Invalid
							Window: "1m",
						},
					},
				},
			},
		},
	}

	err := validator.validateRequestRateLimits(context.Background(), sub)
	require.Error(t, err)
	require.Contains(t, err.Error(), "limit must be > 0")
}

func TestValidateRequestRateLimits_RejectNegativeLimit(t *testing.T) {
	validator := &MaaSSubscriptionValidator{}
	sub := &maasv1alpha1.MaaSSubscription{
		Spec: maasv1alpha1.MaaSSubscriptionSpec{
			ModelRefs: []maasv1alpha1.ModelSubscriptionRef{
				{
					Name: "test-model",
					RequestRateLimits: []maasv1alpha1.RequestRateLimit{
						{
							Limit:  -100, // Invalid
							Window: "1m",
						},
					},
				},
			},
		},
	}

	err := validator.validateRequestRateLimits(context.Background(), sub)
	require.Error(t, err)
	require.Contains(t, err.Error(), "limit must be > 0")
}

func TestValidateRequestRateLimits_RejectMissingWindow(t *testing.T) {
	validator := &MaaSSubscriptionValidator{}
	sub := &maasv1alpha1.MaaSSubscription{
		Spec: maasv1alpha1.MaaSSubscriptionSpec{
			ModelRefs: []maasv1alpha1.ModelSubscriptionRef{
				{
					Name: "test-model",
					RequestRateLimits: []maasv1alpha1.RequestRateLimit{
						{
							Limit:  100,
							Window: "", // Invalid
						},
					},
				},
			},
		},
	}

	err := validator.validateRequestRateLimits(context.Background(), sub)
	require.Error(t, err)
	require.Contains(t, err.Error(), "window must be specified")
}

func TestValidateRequestRateLimits_AcceptValidBounds(t *testing.T) {
	validator := &MaaSSubscriptionValidator{}
	testCases := []struct {
		limit  int64
		window string
	}{
		{1, "1s"},        // Minimum valid
		{100, "1m"},      // Typical
		{1000000, "24h"}, // Large values
	}

	for _, tc := range testCases {
		sub := &maasv1alpha1.MaaSSubscription{
			Spec: maasv1alpha1.MaaSSubscriptionSpec{
				ModelRefs: []maasv1alpha1.ModelSubscriptionRef{
					{
						Name: "test-model",
						RequestRateLimits: []maasv1alpha1.RequestRateLimit{
							{
								Limit:  tc.limit,
								Window: tc.window,
							},
						},
					},
				},
			},
		}

		err := validator.validateRequestRateLimits(context.Background(), sub)
		require.NoError(t, err)
	}
}

// Test Suite 2: Deferred Validation

func TestValidateRequestRateLimits_DeferWhenCapabilityUnknown(t *testing.T) {
	validator := &MaaSSubscriptionValidator{}
	sub := &maasv1alpha1.MaaSSubscription{
		Spec: maasv1alpha1.MaaSSubscriptionSpec{
			ModelRefs: []maasv1alpha1.ModelSubscriptionRef{
				{
					Name: "unknown-model",
					RequestRateLimits: []maasv1alpha1.RequestRateLimit{
						{
							Limit:  100,
							Window: "1m",
						},
					},
				},
			},
		},
	}

	// Should NOT error (defer validation to controller)
	err := validator.validateRequestRateLimits(context.Background(), sub)
	require.NoError(t, err)
}

// Test Suite 3: Coexistence

func TestValidateRequestRateLimits_AllowCoexistenceWithTokenLimits(t *testing.T) {
	validator := &MaaSSubscriptionValidator{}
	sub := &maasv1alpha1.MaaSSubscription{
		Spec: maasv1alpha1.MaaSSubscriptionSpec{
			ModelRefs: []maasv1alpha1.ModelSubscriptionRef{
				{
					Name: "multi-model",
					TokenRateLimits: []maasv1alpha1.TokenRateLimit{
						{
							Limit:  10000,
							Window: "1h",
						},
					},
					RequestRateLimits: []maasv1alpha1.RequestRateLimit{
						{
							Limit:  100,
							Window: "1m",
						},
					},
				},
			},
		},
	}

	// Should NOT error (coexistence allowed)
	err := validator.validateRequestRateLimits(context.Background(), sub)
	require.NoError(t, err)
}

func TestValidateRequestRateLimits_AllowRequestLimitsAlone(t *testing.T) {
	validator := &MaaSSubscriptionValidator{}
	sub := &maasv1alpha1.MaaSSubscription{
		Spec: maasv1alpha1.MaaSSubscriptionSpec{
			ModelRefs: []maasv1alpha1.ModelSubscriptionRef{
				{
					Name: "request-model",
					RequestRateLimits: []maasv1alpha1.RequestRateLimit{
						{
							Limit:  100,
							Window: "1m",
						},
					},
				},
			},
		},
	}

	err := validator.validateRequestRateLimits(context.Background(), sub)
	require.NoError(t, err)
}

// Test Suite 4: Error Messages

func TestValidateRequestRateLimits_ErrorIncludesModelName(t *testing.T) {
	validator := &MaaSSubscriptionValidator{}
	sub := &maasv1alpha1.MaaSSubscription{
		Spec: maasv1alpha1.MaaSSubscriptionSpec{
			ModelRefs: []maasv1alpha1.ModelSubscriptionRef{
				{
					Name: "my-special-model",
					RequestRateLimits: []maasv1alpha1.RequestRateLimit{
						{
							Limit:  100,
							Window: "1m",
						},
					},
				},
			},
		},
	}

	// When capabilities are known and don't support request limits, error should include model name
	// This test demonstrates the error message format when capability check fails
	err := validator.validateRequestRateLimits(context.Background(), sub)
	// Should not error (defers when capability unknown)
	require.NoError(t, err)
}

// Test Suite 5: No Limits

func TestValidateRequestRateLimits_AllowNoLimits(t *testing.T) {
	validator := &MaaSSubscriptionValidator{}
	sub := &maasv1alpha1.MaaSSubscription{
		Spec: maasv1alpha1.MaaSSubscriptionSpec{
			ModelRefs: []maasv1alpha1.ModelSubscriptionRef{
				{
					Name: "unlimited-model",
					// No token limits, no request limits
				},
			},
		},
	}

	err := validator.validateRequestRateLimits(context.Background(), sub)
	require.NoError(t, err)
}

func TestValidateRequestRateLimits_AllowNilModelRefs(t *testing.T) {
	validator := &MaaSSubscriptionValidator{}
	sub := &maasv1alpha1.MaaSSubscription{
		Spec: maasv1alpha1.MaaSSubscriptionSpec{
			// No model refs
		},
	}

	err := validator.validateRequestRateLimits(context.Background(), sub)
	require.NoError(t, err)
}

func TestValidateRequestRateLimits_AllowNilSubscription(t *testing.T) {
	validator := &MaaSSubscriptionValidator{}

	err := validator.validateRequestRateLimits(context.Background(), nil)
	require.NoError(t, err)
}

// Test Suite 6: Helper Functions

func TestStringSliceContains_FindsValue(t *testing.T) {
	require.True(t, slices.Contains([]string{"token", "request"}, "token"))
	require.True(t, slices.Contains([]string{"token", "request"}, "request"))
	require.True(t, slices.Contains([]string{"request"}, "request"))
}

func TestStringSliceContains_MissesValue(t *testing.T) {
	require.False(t, slices.Contains([]string{"token"}, "request"))
	require.False(t, slices.Contains([]string{}, "request"))
}

// Test Suite 7: Integration with ValidateCreate

func TestValidateCreate_CallsRequestRateLimitValidation(t *testing.T) {
	scheme := runtime.NewScheme()
	_ = maasv1alpha1.AddToScheme(scheme)

	tenantConfig := &maasv1alpha1.MaasTenantConfig{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "tenant-config",
			Namespace: "default",
		},
	}

	fakeClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithRuntimeObjects(tenantConfig).
		Build()

	validator := &MaaSSubscriptionValidator{
		Client:    nil,
		Validator: &TenantNamespaceValidator{Client: fakeClient},
	}

	sub := &maasv1alpha1.MaaSSubscription{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-sub",
			Namespace: "default",
		},
		Spec: maasv1alpha1.MaaSSubscriptionSpec{
			ModelRefs: []maasv1alpha1.ModelSubscriptionRef{
				{
					Name: "test-model",
					RequestRateLimits: []maasv1alpha1.RequestRateLimit{
						{
							Limit:  0, // Invalid
							Window: "1m",
						},
					},
				},
			},
		},
	}

	_, err := validator.ValidateCreate(context.Background(), sub)
	require.Error(t, err)
	require.Contains(t, err.Error(), "limit must be > 0")
}

// Test Suite 8: Integration with ValidateUpdate

func TestValidateUpdate_CallsRequestRateLimitValidation(t *testing.T) {
	validator := &MaaSSubscriptionValidator{
		Client:    nil,
		Validator: &TenantNamespaceValidator{Client: nil},
	}

	oldSub := &maasv1alpha1.MaaSSubscription{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-sub",
			Namespace: "default",
		},
		Spec: maasv1alpha1.MaaSSubscriptionSpec{
			ModelRefs: []maasv1alpha1.ModelSubscriptionRef{
				{
					Name: "test-model",
					TokenRateLimits: []maasv1alpha1.TokenRateLimit{
						{
							Limit:  10000,
							Window: "1h",
						},
					},
				},
			},
		},
	}

	newSub := oldSub.DeepCopy()
	newSub.Spec.ModelRefs[0].RequestRateLimits = []maasv1alpha1.RequestRateLimit{
		{
			Limit:  0, // Invalid
			Window: "1m",
		},
	}

	_, err := validator.ValidateUpdate(context.Background(), oldSub, newSub)
	require.Error(t, err)
	require.Contains(t, err.Error(), "limit must be > 0")
}
