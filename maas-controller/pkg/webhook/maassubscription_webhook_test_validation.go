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
	"testing"

	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	maasv1alpha1 "github.com/opendatahub-io/models-as-a-service/maas-controller/api/maas/v1alpha1"
)

// Test Suite 1: Bounds Validation

func TestValidateRequestRateLimits_RejectZeroMaxRequests(t *testing.T) {
	validator := &MaaSSubscriptionValidator{}
	sub := &maasv1alpha1.MaaSSubscription{
		Spec: maasv1alpha1.MaaSSubscriptionSpec{
			ModelRefs: []maasv1alpha1.ModelSubscriptionRef{
				{
					Name: "test-model",
					RequestRateLimits: []maasv1alpha1.RequestRateLimit{
						{
							MaxRequests:   0, // Invalid
							WindowSeconds: 60,
						},
					},
				},
			},
		},
	}

	err := validator.validateRequestRateLimits(context.Background(), sub)
	require.Error(t, err)
	require.Contains(t, err.Error(), "maxRequests must be > 0")
}

func TestValidateRequestRateLimits_RejectNegativeMaxRequests(t *testing.T) {
	validator := &MaaSSubscriptionValidator{}
	sub := &maasv1alpha1.MaaSSubscription{
		Spec: maasv1alpha1.MaaSSubscriptionSpec{
			ModelRefs: []maasv1alpha1.ModelSubscriptionRef{
				{
					Name: "test-model",
					RequestRateLimits: []maasv1alpha1.RequestRateLimit{
						{
							MaxRequests:   -100, // Invalid
							WindowSeconds: 60,
						},
					},
				},
			},
		},
	}

	err := validator.validateRequestRateLimits(context.Background(), sub)
	require.Error(t, err)
	require.Contains(t, err.Error(), "maxRequests must be > 0")
}

func TestValidateRequestRateLimits_RejectZeroWindowSeconds(t *testing.T) {
	validator := &MaaSSubscriptionValidator{}
	sub := &maasv1alpha1.MaaSSubscription{
		Spec: maasv1alpha1.MaaSSubscriptionSpec{
			ModelRefs: []maasv1alpha1.ModelSubscriptionRef{
				{
					Name: "test-model",
					RequestRateLimits: []maasv1alpha1.RequestRateLimit{
						{
							MaxRequests:   100,
							WindowSeconds: 0, // Invalid
						},
					},
				},
			},
		},
	}

	err := validator.validateRequestRateLimits(context.Background(), sub)
	require.Error(t, err)
	require.Contains(t, err.Error(), "windowSeconds must be > 0")
}

func TestValidateRequestRateLimits_RejectNegativeWindowSeconds(t *testing.T) {
	validator := &MaaSSubscriptionValidator{}
	sub := &maasv1alpha1.MaaSSubscription{
		Spec: maasv1alpha1.MaaSSubscriptionSpec{
			ModelRefs: []maasv1alpha1.ModelSubscriptionRef{
				{
					Name: "test-model",
					RequestRateLimits: []maasv1alpha1.RequestRateLimit{
						{
							MaxRequests:   100,
							WindowSeconds: -60, // Invalid
						},
					},
				},
			},
		},
	}

	err := validator.validateRequestRateLimits(context.Background(), sub)
	require.Error(t, err)
	require.Contains(t, err.Error(), "windowSeconds must be > 0")
}

func TestValidateRequestRateLimits_AcceptValidBounds(t *testing.T) {
	validator := &MaaSSubscriptionValidator{}
	testCases := []struct {
		maxRequests   int32
		windowSeconds int32
	}{
		{1, 1},          // Minimum valid
		{100, 60},       // Typical
		{1000000, 3600}, // Large values
	}

	for _, tc := range testCases {
		sub := &maasv1alpha1.MaaSSubscription{
			Spec: maasv1alpha1.MaaSSubscriptionSpec{
				ModelRefs: []maasv1alpha1.ModelSubscriptionRef{
					{
						Name: "test-model",
						RequestRateLimits: []maasv1alpha1.RequestRateLimit{
							{
								MaxRequests:   tc.maxRequests,
								WindowSeconds: tc.windowSeconds,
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
							MaxRequests:   100,
							WindowSeconds: 60,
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
							MaxTokens: 10000,
						},
					},
					RequestRateLimits: []maasv1alpha1.RequestRateLimit{
						{
							MaxRequests:   100,
							WindowSeconds: 60,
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
							MaxRequests:   100,
							WindowSeconds: 60,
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
	validator := &MaaSSubscriptionValidator{
		Client: nil,
		Validator: &TenantNamespaceValidator{
			Client: nil,
		},
	}
	// Override getSupportedRateLimitTypes to return known types
	originalFunc := validator.getSupportedRateLimitTypes
	validator.getSupportedRateLimitTypes = func(ctx context.Context, modelName string) []string {
		return []string{"token"} // Model supports only token
	}
	defer func() {
		validator.getSupportedRateLimitTypes = originalFunc
	}()

	sub := &maasv1alpha1.MaaSSubscription{
		Spec: maasv1alpha1.MaaSSubscriptionSpec{
			ModelRefs: []maasv1alpha1.ModelSubscriptionRef{
				{
					Name: "my-special-model",
					RequestRateLimits: []maasv1alpha1.RequestRateLimit{
						{
							MaxRequests:   100,
							WindowSeconds: 60,
						},
					},
				},
			},
		},
	}

	err := validator.validateRequestRateLimits(context.Background(), sub)
	require.Error(t, err)
	require.Contains(t, err.Error(), "my-special-model")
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

func TestContains_FindsValue(t *testing.T) {
	require.True(t, contains([]string{"token", "request"}, "token"))
	require.True(t, contains([]string{"token", "request"}, "request"))
	require.True(t, contains([]string{"request"}, "request"))
}

func TestContains_MissesValue(t *testing.T) {
	require.False(t, contains([]string{"token"}, "request"))
	require.False(t, contains([]string{}, "request"))
}

// Test Suite 7: Integration with ValidateCreate

func TestValidateCreate_CallsRequestRateLimitValidation(t *testing.T) {
	validator := &MaaSSubscriptionValidator{
		Client:    nil,
		Validator: &TenantNamespaceValidator{Client: nil},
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
							MaxRequests:   0, // Invalid
							WindowSeconds: 60,
						},
					},
				},
			},
		},
	}

	_, err := validator.ValidateCreate(context.Background(), sub)
	require.Error(t, err)
	require.Contains(t, err.Error(), "maxRequests must be > 0")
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
							MaxTokens: 10000,
						},
					},
				},
			},
		},
	}

	newSub := oldSub.DeepCopy()
	newSub.Spec.ModelRefs[0].RequestRateLimits = []maasv1alpha1.RequestRateLimit{
		{
			MaxRequests:   0, // Invalid
			WindowSeconds: 60,
		},
	}

	_, err := validator.ValidateUpdate(context.Background(), oldSub, newSub)
	require.Error(t, err)
	require.Contains(t, err.Error(), "maxRequests must be > 0")
}
