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
	"testing"

	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// Test Suite: getRLPAcceptedCondition

func TestGetRLPAcceptedCondition_AcceptedTrue(t *testing.T) {
	rlp := &unstructured.Unstructured{
		Object: map[string]any{
			"status": map[string]any{
				"conditions": []any{
					map[string]any{
						"type":    "Accepted",
						"status":  "True",
						"message": "RLP is accepted",
					},
				},
			},
		},
	}

	accepted, message := getRLPAcceptedCondition(rlp)

	require.True(t, accepted)
	require.Equal(t, "RLP is accepted", message)
}

func TestGetRLPAcceptedCondition_AcceptedFalse(t *testing.T) {
	rlp := &unstructured.Unstructured{
		Object: map[string]any{
			"status": map[string]any{
				"conditions": []any{
					map[string]any{
						"type":    "Accepted",
						"status":  "False",
						"message": "RLP not ready",
					},
				},
			},
		},
	}

	accepted, message := getRLPAcceptedCondition(rlp)

	require.False(t, accepted)
	require.Equal(t, "RLP not ready", message)
}

func TestGetRLPAcceptedCondition_NoConditions(t *testing.T) {
	rlp := &unstructured.Unstructured{
		Object: map[string]any{
			"status": map[string]any{
				"conditions": []any{},
			},
		},
	}

	accepted, message := getRLPAcceptedCondition(rlp)

	require.False(t, accepted)
	require.Equal(t, "", message)
}

func TestGetRLPAcceptedCondition_NoStatus(t *testing.T) {
	rlp := &unstructured.Unstructured{
		Object: map[string]any{},
	}

	accepted, message := getRLPAcceptedCondition(rlp)

	require.False(t, accepted)
	require.Equal(t, "", message)
}

func TestGetRLPAcceptedCondition_MultipleConditions(t *testing.T) {
	rlp := &unstructured.Unstructured{
		Object: map[string]any{
			"status": map[string]any{
				"conditions": []any{
					map[string]any{
						"type":   "Ready",
						"status": "True",
					},
					map[string]any{
						"type":    "Accepted",
						"status":  "True",
						"message": "Policy is accepted",
					},
					map[string]any{
						"type":   "Available",
						"status": "True",
					},
				},
			},
		},
	}

	accepted, message := getRLPAcceptedCondition(rlp)

	require.True(t, accepted)
	require.Equal(t, "Policy is accepted", message)
}

// Test Suite: RLP Label Constants

func TestRLPLabelConstants(t *testing.T) {
	require.Equal(t, "maas.opendatahub.io/model", rlpLabelModel)
	require.Equal(t, "maas.opendatahub.io/model-namespace", rlpLabelModelNamespace)
	require.Equal(t, "maas.opendatahub.io/gateway-name", rlpLabelGatewayName)
	require.Equal(t, "maas.opendatahub.io/gateway-namespace", rlpLabelGatewayNamespace)
}
