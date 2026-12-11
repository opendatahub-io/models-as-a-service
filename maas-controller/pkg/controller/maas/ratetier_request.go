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
	"fmt"
	"sort"
	"strings"
)

// requestSubInfo is one (subscription, modelRef) pair with request-count limits
// that reconcileRLPForModel needs to place in the grouped RateLimitPolicy:
// the request limit/window, the subscription's identity for the RLP's predicate,
// the grouping key (identical (limit, window) pairs share one RLP limit),
// and the subscription's name for the RLP's tracking annotation.
type requestSubInfo struct {
	subNamespace, subName string
	limit                 int64         // maxRequests
	window                string        // window string (e.g., "1m", "1h")
	modelScoped           string        // {subNS}/{subName}@{modelNS}/{modelName}
	groupKey              string        // {limit}:{window}
}

// buildGroupedLimitsForRequests turns the valid (subscription, modelRef) pairs
// for one model with request limits into a RateLimitPolicy limits map:
// one limit per distinct (limit, window) pair.
//
// Output is fully deterministic (sorted group keys, sorted member refs) so an
// unchanged input reconciles to a byte-identical spec and never triggers a
// spurious update.
func buildGroupedLimitsForRequests(subs []requestSubInfo) (map[string]any, []string) {
	byGroup := map[string][]requestSubInfo{}
	var groupKeys []string
	seenSub := map[string]struct{}{}
	var subNames []string

	for _, si := range subs {
		name := qualifiedName(si.subNamespace, si.subName)
		if _, ok := seenSub[name]; !ok {
			seenSub[name] = struct{}{}
			subNames = append(subNames, name)
		}

		if _, ok := byGroup[si.groupKey]; !ok {
			groupKeys = append(groupKeys, si.groupKey)
		}
		byGroup[si.groupKey] = append(byGroup[si.groupKey], si)
	}
	sort.Strings(groupKeys)
	sort.Strings(subNames)

	limitsMap := make(map[string]any, len(groupKeys))
	for _, key := range groupKeys {
		limitsMap[requestGroupLimitName(key)] = buildGroupLimitForRequest(byGroup[key])
	}

	return limitsMap, subNames
}

// buildGroupLimitForRequest renders one request-limit group's members into a
// RateLimitPolicy limit. Members share identical (limit, window) but may be
// from different subscriptions, so a combined predicate allows all of them.
func buildGroupLimitForRequest(members []requestSubInfo) map[string]any {
	clauses := make([]string, len(members))
	for i, si := range members {
		clauses[i] = subscriptionSelectClause(subInfo{
			subNamespace: si.subNamespace,
			subName:      si.subName,
		})
	}
	sort.Strings(clauses)

	predicate := clauses[0]
	if len(clauses) > 1 {
		predicate = "(" + strings.Join(clauses, " || ") + ")"
	}

	// Convert window string (e.g., "1m", "1h") to duration in seconds
	durationSeconds := parseDurationToSeconds(members[0].window)

	return map[string]any{
		"rates": []any{
			map[string]any{
				"limit":    int(members[0].limit),
				"duration": fmt.Sprintf("%ds", durationSeconds),
			},
		},
		"when": []any{
			map[string]any{
				"predicate": predicate + " && " + modelDiscoveryExemption,
			},
		},
		"counters": []any{
			map[string]any{"expression": subscriptionCounterExpression(false)},
			map[string]any{"expression": "auth.identity.userid"},
		},
	}
}

// requestGroupLimitName turns a groupKey (limit:window) into a RateLimitPolicy
// limit name. E.g., "10:60" becomes "requests-10-60s".
func requestGroupLimitName(key string) string {
	parts := strings.Split(key, ":")
	if len(parts) == 2 {
		return fmt.Sprintf("requests-%s-%s", parts[0], parts[1])
	}
	return fmt.Sprintf("requests-%s", key)
}

// requestGroupKey creates a deterministic grouping key from request limit/window.
// Format: "{limit}:{window}" (e.g., "10:1m" or "100:1h")
func requestGroupKey(limit int64, window string) string {
	return fmt.Sprintf("%d:%s", limit, window)
}

// parseDurationToSeconds converts a window string like "1m" or "1h" to seconds.
// Supports: s (seconds), m (minutes), h (hours), d (days)
func parseDurationToSeconds(window string) int64 {
	window = strings.TrimSpace(window)
	if len(window) == 0 {
		return 60 // default to 1 minute
	}

	// Extract number and unit
	var numStr string
	var unit string
	for i, ch := range window {
		if ch >= '0' && ch <= '9' {
			numStr += string(ch)
		} else {
			unit = window[i:]
			break
		}
	}

	if numStr == "" {
		return 60 // default
	}

	var num int64
	_, _ = fmt.Sscanf(numStr, "%d", &num)

	switch strings.TrimSpace(unit) {
	case "s":
		return num
	case "m":
		return num * 60
	case "h":
		return num * 3600
	case "d":
		return num * 86400
	default:
		return num * 60 // default to minutes
	}
}
