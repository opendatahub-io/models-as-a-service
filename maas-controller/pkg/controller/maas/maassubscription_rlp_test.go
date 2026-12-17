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

package maas

import (
	"context"
	"testing"

	maasv1alpha1 "github.com/opendatahub-io/models-as-a-service/maas-controller/api/maas/v1alpha1"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/log"
)

// Test Suite: requestSubInfosForModelRef

func TestRequestSubInfosForModelRef_SingleSubscriptionWithRequestLimits(t *testing.T) {
	logger := log.FromContext(context.Background())

	sub := &maasv1alpha1.MaaSSubscription{
		ObjectMeta: metav1.ObjectMeta{Name: "sub-1", Namespace: "default"},
		Spec: maasv1alpha1.MaaSSubscriptionSpec{
			ModelRefs: []maasv1alpha1.ModelSubscriptionRef{
				{
					Name:      "model-1",
					Namespace: "models",
					RequestRateLimits: []maasv1alpha1.RequestRateLimit{
						{
							Limit:  10,
							Window: "1m",
						},
					},
				},
			},
		},
	}

	infos := requestSubInfosForModelRef(logger, []maasv1alpha1.MaaSSubscription{*sub}, "models", "model-1")

	require.Len(t, infos, 1)
	require.Equal(t, "default", infos[0].subNamespace)
	require.Equal(t, "sub-1", infos[0].subName)
	require.Equal(t, int64(10), infos[0].limit)
	require.Equal(t, "1m", infos[0].window)
	require.Equal(t, "10:1m", infos[0].groupKey)
	require.Equal(t, "default/sub-1@models/model-1", infos[0].modelScoped)
}

func TestRequestSubInfosForModelRef_MultipleSubscriptionsIdenticalLimits(t *testing.T) {
	logger := log.FromContext(context.Background())

	sub1 := &maasv1alpha1.MaaSSubscription{
		ObjectMeta: metav1.ObjectMeta{Name: "sub-1", Namespace: "default"},
		Spec: maasv1alpha1.MaaSSubscriptionSpec{
			ModelRefs: []maasv1alpha1.ModelSubscriptionRef{
				{
					Name:      "model-1",
					Namespace: "models",
					RequestRateLimits: []maasv1alpha1.RequestRateLimit{
						{
							Limit:  10,
							Window: "1m",
						},
					},
				},
			},
		},
	}

	sub2 := &maasv1alpha1.MaaSSubscription{
		ObjectMeta: metav1.ObjectMeta{Name: "sub-2", Namespace: "default"},
		Spec: maasv1alpha1.MaaSSubscriptionSpec{
			ModelRefs: []maasv1alpha1.ModelSubscriptionRef{
				{
					Name:      "model-1",
					Namespace: "models",
					RequestRateLimits: []maasv1alpha1.RequestRateLimit{
						{
							Limit:  10,
							Window: "1m",
						},
					},
				},
			},
		},
	}

	infos := requestSubInfosForModelRef(logger, []maasv1alpha1.MaaSSubscription{*sub1, *sub2}, "models", "model-1")

	require.Len(t, infos, 2)
	require.Equal(t, "sub-1", infos[0].subName)
	require.Equal(t, "sub-2", infos[1].subName)
	// Both should have same groupKey for grouping
	require.Equal(t, infos[0].groupKey, infos[1].groupKey)
	require.Equal(t, "10:1m", infos[0].groupKey)
}

func TestRequestSubInfosForModelRef_MultipleSubscriptionsDifferentLimits(t *testing.T) {
	logger := log.FromContext(context.Background())

	sub1 := &maasv1alpha1.MaaSSubscription{
		ObjectMeta: metav1.ObjectMeta{Name: "sub-1", Namespace: "default"},
		Spec: maasv1alpha1.MaaSSubscriptionSpec{
			ModelRefs: []maasv1alpha1.ModelSubscriptionRef{
				{
					Name:      "model-1",
					Namespace: "models",
					RequestRateLimits: []maasv1alpha1.RequestRateLimit{
						{
							Limit:  10,
							Window: "1m",
						},
					},
				},
			},
		},
	}

	sub2 := &maasv1alpha1.MaaSSubscription{
		ObjectMeta: metav1.ObjectMeta{Name: "sub-2", Namespace: "default"},
		Spec: maasv1alpha1.MaaSSubscriptionSpec{
			ModelRefs: []maasv1alpha1.ModelSubscriptionRef{
				{
					Name:      "model-1",
					Namespace: "models",
					RequestRateLimits: []maasv1alpha1.RequestRateLimit{
						{
							Limit:  100,
							Window: "1h",
						},
					},
				},
			},
		},
	}

	infos := requestSubInfosForModelRef(logger, []maasv1alpha1.MaaSSubscription{*sub1, *sub2}, "models", "model-1")

	require.Len(t, infos, 2)
	require.NotEqual(t, infos[0].groupKey, infos[1].groupKey)
	require.Equal(t, "10:1m", infos[0].groupKey)
	require.Equal(t, "100:1h", infos[1].groupKey)
}

func TestRequestSubInfosForModelRef_SkipsSubscriptionWithoutRequestLimits(t *testing.T) {
	logger := log.FromContext(context.Background())

	sub1 := &maasv1alpha1.MaaSSubscription{
		ObjectMeta: metav1.ObjectMeta{Name: "sub-1", Namespace: "default"},
		Spec: maasv1alpha1.MaaSSubscriptionSpec{
			ModelRefs: []maasv1alpha1.ModelSubscriptionRef{
				{
					Name:      "model-1",
					Namespace: "models",
					RequestRateLimits: []maasv1alpha1.RequestRateLimit{
						{
							Limit:  10,
							Window: "1m",
						},
					},
				},
			},
		},
	}

	sub2 := &maasv1alpha1.MaaSSubscription{
		ObjectMeta: metav1.ObjectMeta{Name: "sub-2", Namespace: "default"},
		Spec: maasv1alpha1.MaaSSubscriptionSpec{
			ModelRefs: []maasv1alpha1.ModelSubscriptionRef{
				{
					Name:      "model-1",
					Namespace: "models",
					// No RequestRateLimits
				},
			},
		},
	}

	infos := requestSubInfosForModelRef(logger, []maasv1alpha1.MaaSSubscription{*sub1, *sub2}, "models", "model-1")

	require.Len(t, infos, 1)
	require.Equal(t, "sub-1", infos[0].subName)
}

func TestRequestSubInfosForModelRef_SkipsInvalidLimits(t *testing.T) {
	logger := log.FromContext(context.Background())

	sub1 := &maasv1alpha1.MaaSSubscription{
		ObjectMeta: metav1.ObjectMeta{Name: "sub-1", Namespace: "default"},
		Spec: maasv1alpha1.MaaSSubscriptionSpec{
			ModelRefs: []maasv1alpha1.ModelSubscriptionRef{
				{
					Name:      "model-1",
					Namespace: "models",
					RequestRateLimits: []maasv1alpha1.RequestRateLimit{
						{
							Limit:  0, // Invalid: must be > 0
							Window: "1m",
						},
					},
				},
			},
		},
	}

	sub2 := &maasv1alpha1.MaaSSubscription{
		ObjectMeta: metav1.ObjectMeta{Name: "sub-2", Namespace: "default"},
		Spec: maasv1alpha1.MaaSSubscriptionSpec{
			ModelRefs: []maasv1alpha1.ModelSubscriptionRef{
				{
					Name:      "model-1",
					Namespace: "models",
					RequestRateLimits: []maasv1alpha1.RequestRateLimit{
						{
							Limit:  10,
							Window: "1m",
						},
					},
				},
			},
		},
	}

	infos := requestSubInfosForModelRef(logger, []maasv1alpha1.MaaSSubscription{*sub1, *sub2}, "models", "model-1")

	require.Len(t, infos, 1)
	require.Equal(t, "sub-2", infos[0].subName)
}

func TestRequestSubInfosForModelRef_SkipsDifferentModel(t *testing.T) {
	logger := log.FromContext(context.Background())

	sub := &maasv1alpha1.MaaSSubscription{
		ObjectMeta: metav1.ObjectMeta{Name: "sub-1", Namespace: "default"},
		Spec: maasv1alpha1.MaaSSubscriptionSpec{
			ModelRefs: []maasv1alpha1.ModelSubscriptionRef{
				{
					Name:      "model-2", // Different model
					Namespace: "models",
					RequestRateLimits: []maasv1alpha1.RequestRateLimit{
						{
							Limit:  10,
							Window: "1m",
						},
					},
				},
			},
		},
	}

	infos := requestSubInfosForModelRef(logger, []maasv1alpha1.MaaSSubscription{*sub}, "models", "model-1")

	require.Len(t, infos, 0)
}

// Test Suite: validateRequestLimit

func TestValidateRequestLimit_Valid(t *testing.T) {
	limit := &maasv1alpha1.RequestRateLimit{
		Limit:  10,
		Window: "1m",
	}

	err := validateRequestLimit(limit)
	require.NoError(t, err)
}

func TestValidateRequestLimit_InvalidZeroLimit(t *testing.T) {
	limit := &maasv1alpha1.RequestRateLimit{
		Limit:  0,
		Window: "1m",
	}

	err := validateRequestLimit(limit)
	require.Error(t, err)
	require.Contains(t, err.Error(), "limit must be > 0")
}

func TestValidateRequestLimit_InvalidEmptyWindow(t *testing.T) {
	limit := &maasv1alpha1.RequestRateLimit{
		Limit:  10,
		Window: "",
	}

	err := validateRequestLimit(limit)
	require.Error(t, err)
	require.Contains(t, err.Error(), "window must not be empty")
}

func TestValidateRequestLimit_NilLimits(t *testing.T) {
	err := validateRequestLimit(nil)
	require.Error(t, err)
}
