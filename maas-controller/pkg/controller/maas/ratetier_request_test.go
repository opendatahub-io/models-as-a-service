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
)

// Test Suite: buildGroupedLimitsForRequests

func TestBuildGroupedLimitsForRequests_SingleSubscription(t *testing.T) {
	subs := []requestSubInfo{
		{
			subNamespace: "default",
			subName:      "sub-a",
			limit:        10,
			window:       "1m",
			modelScoped:  "default/sub-a@models/model-1",
			groupKey:     "10:1m",
		},
	}

	limitsMap, subNames := buildGroupedLimitsForRequests(subs)

	// Should have 1 limit entry
	require.Len(t, limitsMap, 1)
	require.Contains(t, limitsMap, "requests-10-1m")

	// Should have 1 subscription name
	require.Len(t, subNames, 1)
	require.Equal(t, "default/sub-a", subNames[0])
}

func TestBuildGroupedLimitsForRequests_MultipleIdenticalLimits(t *testing.T) {
	subs := []requestSubInfo{
		{
			subNamespace: "default",
			subName:      "sub-a",
			limit:        10,
			window:       "1m",
			modelScoped:  "default/sub-a@models/model-1",
			groupKey:     "10:1m",
		},
		{
			subNamespace: "default",
			subName:      "sub-b",
			limit:        10,
			window:       "1m",
			modelScoped:  "default/sub-b@models/model-1",
			groupKey:     "10:1m",
		},
		{
			subNamespace: "default",
			subName:      "sub-c",
			limit:        10,
			window:       "1m",
			modelScoped:  "default/sub-c@models/model-1",
			groupKey:     "10:1m",
		},
	}

	limitsMap, subNames := buildGroupedLimitsForRequests(subs)

	// Should have 1 limit entry (all grouped together)
	require.Len(t, limitsMap, 1)
	require.Contains(t, limitsMap, "requests-10-1m")

	// Should have 3 subscription names, sorted
	require.Len(t, subNames, 3)
	require.Equal(t, "default/sub-a", subNames[0])
	require.Equal(t, "default/sub-b", subNames[1])
	require.Equal(t, "default/sub-c", subNames[2])
}

func TestBuildGroupedLimitsForRequests_MultipleDifferentLimits(t *testing.T) {
	subs := []requestSubInfo{
		{
			subNamespace: "default",
			subName:      "sub-a",
			limit:        10,
			window:       "1m",
			modelScoped:  "default/sub-a@models/model-1",
			groupKey:     "10:1m",
		},
		{
			subNamespace: "default",
			subName:      "sub-b",
			limit:        100,
			window:       "1h",
			modelScoped:  "default/sub-b@models/model-1",
			groupKey:     "100:1h",
		},
		{
			subNamespace: "default",
			subName:      "sub-c",
			limit:        10,
			window:       "1m",
			modelScoped:  "default/sub-c@models/model-1",
			groupKey:     "10:1m",
		},
	}

	limitsMap, subNames := buildGroupedLimitsForRequests(subs)

	// Should have 2 limit entries (different groups)
	require.Len(t, limitsMap, 2)
	require.Contains(t, limitsMap, "requests-10-1m")
	require.Contains(t, limitsMap, "requests-100-1h")

	// Should have 3 subscription names, sorted
	require.Len(t, subNames, 3)
	require.Equal(t, "default/sub-a", subNames[0])
	require.Equal(t, "default/sub-b", subNames[1])
	require.Equal(t, "default/sub-c", subNames[2])
}

func TestBuildGroupedLimitsForRequests_DeterministicSorting(t *testing.T) {
	// Create two inputs with different order
	subs1 := []requestSubInfo{
		{subNamespace: "default", subName: "sub-a", limit: 10, window: "1m", groupKey: "10:1m"},
		{subNamespace: "default", subName: "sub-b", limit: 10, window: "1m", groupKey: "10:1m"},
	}

	subs2 := []requestSubInfo{
		{subNamespace: "default", subName: "sub-b", limit: 10, window: "1m", groupKey: "10:1m"},
		{subNamespace: "default", subName: "sub-a", limit: 10, window: "1m", groupKey: "10:1m"},
	}

	limitsMap1, subNames1 := buildGroupedLimitsForRequests(subs1)
	limitsMap2, subNames2 := buildGroupedLimitsForRequests(subs2)

	// Both should produce identical results (sorted)
	require.Equal(t, len(limitsMap1), len(limitsMap2))
	require.Equal(t, subNames1, subNames2)

	// Check content is identical
	for key := range limitsMap1 {
		require.Contains(t, limitsMap2, key)
	}
}

func TestBuildGroupedLimitsForRequests_DeduplicateSubscriptions(t *testing.T) {
	subs := []requestSubInfo{
		{
			subNamespace: "default",
			subName:      "sub-a",
			limit:        10,
			window:       "1m",
			groupKey:     "10:1m",
		},
		{
			subNamespace: "default",
			subName:      "sub-a", // Duplicate
			limit:        10,
			window:       "1m",
			groupKey:     "10:1m",
		},
		{
			subNamespace: "default",
			subName:      "sub-b",
			limit:        10,
			window:       "1m",
			groupKey:     "10:1m",
		},
	}

	limitsMap, subNames := buildGroupedLimitsForRequests(subs)

	// Should deduplicate subscriptions
	require.Len(t, limitsMap, 1)
	require.Len(t, subNames, 2)
	require.Equal(t, "default/sub-a", subNames[0])
	require.Equal(t, "default/sub-b", subNames[1])
}

// Test Suite: buildGroupLimitForRequest

func TestBuildGroupLimitForRequest_ValidateStructure(t *testing.T) {
	members := []requestSubInfo{
		{
			subNamespace: "default",
			subName:      "sub-a",
			limit:        10,
			window:       "1m",
		},
	}

	limit := buildGroupLimitForRequest(members)

	// Should have rates, when, and counters
	require.Contains(t, limit, "rates")
	require.Contains(t, limit, "when")
	require.Contains(t, limit, "counters")

	// Rates should be a list
	rates, ok := limit["rates"].([]any)
	require.True(t, ok)
	require.Len(t, rates, 1)

	// When should be a list
	when, ok := limit["when"].([]any)
	require.True(t, ok)
	require.Len(t, when, 1)

	// Counters should be a list with 2 entries
	counters, ok := limit["counters"].([]any)
	require.True(t, ok)
	require.Len(t, counters, 2)
}

func TestBuildGroupLimitForRequest_ValidateRates(t *testing.T) {
	members := []requestSubInfo{
		{
			subNamespace: "default",
			subName:      "sub-a",
			limit:        10,
			window:       "1m",
		},
	}

	limit := buildGroupLimitForRequest(members)

	rates, ok := limit["rates"].([]any)
	require.True(t, ok)
	rateSpec, ok := rates[0].(map[string]any)
	require.True(t, ok)

	// Check limit value
	require.Equal(t, int64(10), rateSpec["limit"])

	// Check duration (1m = 60s)
	require.Equal(t, "60s", rateSpec["window"])
}

func TestBuildGroupLimitForRequest_ValidateRatesDifferentWindows(t *testing.T) {
	testCases := []struct {
		name     string
		window   string
		expected string
	}{
		{"1 second", "1s", "1s"},
		{"1 minute", "1m", "60s"},
		{"1 hour", "1h", "3600s"},
		{"2 hours", "2h", "7200s"},
		{"1 day", "1d", "86400s"},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			members := []requestSubInfo{
				{
					subNamespace: "default",
					subName:      "sub-a",
					limit:        100,
					window:       tc.window,
				},
			}

			limit := buildGroupLimitForRequest(members)
			rates, ok := limit["rates"].([]any)
	require.True(t, ok)
			rateSpec, ok := rates[0].(map[string]any)
	require.True(t, ok)

			require.Equal(t, tc.expected, rateSpec["window"])
		})
	}
}

func TestBuildGroupLimitForRequest_ValidatePredicate_SingleMember(t *testing.T) {
	members := []requestSubInfo{
		{
			subNamespace: "default",
			subName:      "sub-a",
			limit:        10,
			window:       "1m",
		},
	}

	limit := buildGroupLimitForRequest(members)

	when, ok := limit["when"].([]any)
	require.True(t, ok)
	whenSpec, ok := when[0].(map[string]any)
	require.True(t, ok)
	predicate, ok := whenSpec["predicate"].(string)
	require.True(t, ok)

	// Should contain subscription check and model discovery exemption
	require.Contains(t, predicate, "selected_subscription_id")
	require.Contains(t, predicate, "request.url_path.endsWith")
	require.NotContains(t, predicate, "||") // No OR operator for single member
}

func TestBuildGroupLimitForRequest_ValidatePredicate_MultipleMembersORed(t *testing.T) {
	members := []requestSubInfo{
		{
			subNamespace: "default",
			subName:      "sub-a",
			limit:        10,
			window:       "1m",
		},
		{
			subNamespace: "default",
			subName:      "sub-b",
			limit:        10,
			window:       "1m",
		},
	}

	limit := buildGroupLimitForRequest(members)

	when, ok := limit["when"].([]any)
	require.True(t, ok)
	whenSpec, ok := when[0].(map[string]any)
	require.True(t, ok)
	predicate, ok := whenSpec["predicate"].(string)
	require.True(t, ok)

	// Should OR the predicates together
	require.Contains(t, predicate, "||")
	require.Contains(t, predicate, "request.url_path.endsWith")
}

func TestBuildGroupLimitForRequest_ValidateCounters(t *testing.T) {
	members := []requestSubInfo{
		{
			subNamespace: "default",
			subName:      "sub-a",
			limit:        10,
			window:       "1m",
		},
	}

	limit := buildGroupLimitForRequest(members)

	counters, ok := limit["counters"].([]any)
	require.True(t, ok)
	require.Len(t, counters, 2)

	// First counter should be subscription ID
	counter1, ok := counters[0].(map[string]any)

	require.True(t, ok)
	expr1, ok := counter1["expression"].(string)

	require.True(t, ok)

	require.Contains(t, expr1, "selected_subscription_id")

	// Second counter should be user ID
	counter2, ok := counters[1].(map[string]any)

	require.True(t, ok)
	expr2, ok := counter2["expression"].(string)

	require.True(t, ok)

	require.Equal(t, "auth.identity.userid", expr2)
}

// Test Suite: requestGroupLimitName

func TestRequestGroupLimitName(t *testing.T) {
	testCases := []struct {
		key      string
		expected string
	}{
		{"10:1m", "requests-10-1m"},
		{"100:1h", "requests-100-1h"},
		{"1:1s", "requests-1-1s"},
		{"1000:1d", "requests-1000-1d"},
	}

	for _, tc := range testCases {
		t.Run(tc.key, func(t *testing.T) {
			name := requestGroupLimitName(tc.key)
			require.Equal(t, tc.expected, name)
		})
	}
}

// Test Suite: requestGroupKey

func TestRequestGroupKey(t *testing.T) {
	testCases := []struct {
		limit    int64
		window   string
		expected string
	}{
		{10, "1m", "10:1m"},
		{100, "1h", "100:1h"},
		{1, "1s", "1:1s"},
		{1000, "1d", "1000:1d"},
	}

	for _, tc := range testCases {
		t.Run(tc.expected, func(t *testing.T) {
			key := requestGroupKey(tc.limit, tc.window)
			require.Equal(t, tc.expected, key)
		})
	}
}

// Test Suite: parseDurationToSeconds

func TestParseDurationToSeconds(t *testing.T) {
	testCases := []struct {
		window   string
		expected int64
	}{
		{"1s", 1},
		{"30s", 30},
		{"1m", 60},
		{"5m", 300},
		{"1h", 3600},
		{"2h", 7200},
		{"1d", 86400},
		{"", 60},        // default
		{"invalid", 60}, // default
	}

	for _, tc := range testCases {
		t.Run(tc.window, func(t *testing.T) {
			secs := parseDurationToSeconds(tc.window)
			require.Equal(t, tc.expected, secs)
		})
	}
}
