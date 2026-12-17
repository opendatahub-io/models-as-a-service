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
	"errors"
	"fmt"

	"github.com/go-logr/logr"
	maasv1alpha1 "github.com/opendatahub-io/models-as-a-service/maas-controller/api/maas/v1alpha1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// requestSubInfosForModelRef turns the subscriptions referencing one modelref
// with request limits into the (subscription, modelref) pairs the RLP builder
// groups by limit/window pair. Subscriptions with invalid request limits are
// skipped so they cannot poison the aggregated RLP.
func requestSubInfosForModelRef(log logr.Logger, subs []maasv1alpha1.MaaSSubscription, modelNamespace, modelName string) []requestSubInfo {
	var infos []requestSubInfo
	for _, sub := range subs {
		for _, mRef := range sub.Spec.ModelRefs {
			if mRef.Namespace != modelNamespace || mRef.Name != modelName {
				continue
			}

			// Skip if no requestRateLimits
			if len(mRef.RequestRateLimits) == 0 {
				continue
			}

			// Process each request limit in the slice
			for _, limit := range mRef.RequestRateLimits {
				// Validate request limits
				if err := validateRequestLimit(&limit); err != nil {
					log.Error(err, "Skipping subscription with invalid request limits - fix the spec to include it in RLP",
						"subscription", sub.Name, "model", modelNamespace+"/"+modelName)
					continue
				}

				infos = append(infos, requestSubInfo{
					subNamespace: sub.Namespace,
					subName:      sub.Name,
					limit:        limit.Limit,
					window:       limit.Window,
					modelScoped:  fmt.Sprintf("%s/%s@%s/%s", sub.Namespace, sub.Name, mRef.Namespace, mRef.Name),
					groupKey:     requestGroupKey(limit.Limit, limit.Window),
				})
			}
		}
	}
	return infos
}

// validateRequestLimit checks that a single request limit has valid values.
// Limit must be > 0, window must not be empty.
func validateRequestLimit(limit *maasv1alpha1.RequestRateLimit) error {
	if limit == nil {
		return errors.New("requestRateLimit is nil")
	}
	if limit.Limit <= 0 {
		return fmt.Errorf("requestRateLimit.limit must be > 0, got %d", limit.Limit)
	}
	if limit.Window == "" {
		return errors.New("requestRateLimit.window must not be empty")
	}
	return nil
}

// getRLPAcceptedCondition extracts the Accepted condition from a RateLimitPolicy status.
// Returns (accepted bool, message string). If the condition is not found or status is missing,
// returns (false, "").
func getRLPAcceptedCondition(rlp *unstructured.Unstructured) (accepted bool, message string) {
	conditions, _, err := unstructured.NestedSlice(rlp.Object, "status", "conditions")
	if err != nil || len(conditions) == 0 {
		return false, ""
	}

	for _, c := range conditions {
		cond, ok := c.(map[string]any)
		if !ok {
			continue
		}
		condType, ok := cond["type"].(string)
		if !ok || condType != "Accepted" {
			continue
		}
		status, _ := cond["status"].(string)
		msg, _ := cond["message"].(string)
		return status == "True", msg
	}
	return false, ""
}

// rlpLabelModel is the label key for the model name on a RateLimitPolicy.
const rlpLabelModel = "maas.opendatahub.io/model"

// rlpLabelModelNamespace is the label key for the model namespace on a RateLimitPolicy.
const rlpLabelModelNamespace = "maas.opendatahub.io/model-namespace"

// rlpLabelGatewayName is the label key for the gateway name on a RateLimitPolicy.
const rlpLabelGatewayName = "maas.opendatahub.io/gateway-name"

// rlpLabelGatewayNamespace is the label key for the gateway namespace on a RateLimitPolicy.
const rlpLabelGatewayNamespace = "maas.opendatahub.io/gateway-namespace"
