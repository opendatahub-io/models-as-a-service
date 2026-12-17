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
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	maasv1alpha1 "github.com/opendatahub-io/models-as-a-service/maas-controller/api/maas/v1alpha1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func TestRateGroupKey(t *testing.T) {
	tests := []struct {
		name  string
		rates []any
		want  string
	}{
		{
			name:  "single rate",
			rates: []any{map[string]any{"limit": int64(1000), "window": "1h"}},
			want:  "1000/1h",
		},
		{
			name: "sorted lexicographically",
			rates: []any{
				map[string]any{"limit": int64(99999), "window": "1s"},
				map[string]any{"limit": int64(1000), "window": "1h"},
			},
			want: "1000/1h,99999/1s",
		},
		{
			name: "input order does not matter",
			rates: []any{
				map[string]any{"limit": int64(1000), "window": "1h"},
				map[string]any{"limit": int64(99999), "window": "1s"},
			},
			want: "1000/1h,99999/1s",
		},
		{
			name: "duplicates collapse",
			rates: []any{
				map[string]any{"limit": int64(100), "window": "1m"},
				map[string]any{"limit": int64(100), "window": "1m"},
			},
			want: "100/1m",
		},
		{
			name:  "windows are not normalized",
			rates: []any{map[string]any{"limit": int64(100), "window": "60s"}},
			want:  "100/60s",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := rateGroupKey(tc.rates); got != tc.want {
				t.Errorf("rateGroupKey(%v) = %q, want %q", tc.rates, got, tc.want)
			}
		})
	}
}

func TestRateGroupLimitName(t *testing.T) {
	tests := []struct{ key, want string }{
		{"1000/1h", "tokens-1000-per-1h"},
		{"1000/1h,99999/1s", "tokens-1000-per-1h-99999-per-1s"},
	}
	for _, tc := range tests {
		if got := rateGroupLimitName(tc.key); got != tc.want {
			t.Errorf("rateGroupLimitName(%q) = %q, want %q", tc.key, got, tc.want)
		}
	}
}

// TestMaaSSubscriptionReconciler_GroupByIdenticalRate is the core regression
// test for RHOAIENG-95277: N subscriptions sharing a rate must collapse into
// one TokenRateLimitPolicy limit instead of one each.
func TestMaaSSubscriptionReconciler_GroupByIdenticalRate(t *testing.T) {
	const (
		modelName     = "llm"
		namespace     = "default"
		httpRouteName = "maas-" + modelName
		trlpName      = "maas-trlp-" + modelName
	)

	model := newMaaSModelRef(modelName, namespace, "ExternalModel", modelName)
	route := newHTTPRoute(httpRouteName, namespace)
	// Three subscriptions at the identical rate, one at a different rate.
	subA := newMaaSSubscription("sub-a", namespace, "team-a", modelName, 500)
	subB := newMaaSSubscription("sub-b", namespace, "team-b", modelName, 500)
	subC := newMaaSSubscription("sub-c", namespace, "team-c", modelName, 500)
	subD := newMaaSSubscription("sub-d", namespace, "team-d", modelName, 900)

	c := fake.NewClientBuilder().
		WithScheme(scheme).
		WithRESTMapper(testRESTMapper()).
		WithObjects(model, route, subA, subB, subC, subD).
		WithStatusSubresource(&maasv1alpha1.MaaSSubscription{}).
		WithIndex(&maasv1alpha1.MaaSSubscription{}, "spec.modelRef", subscriptionModelRefIndexer).
		Build()

	r := &MaaSSubscriptionReconciler{Client: c, APIReader: c, Scheme: scheme}
	for _, name := range []string{"sub-a", "sub-b", "sub-c", "sub-d"} {
		req := ctrl.Request{NamespacedName: types.NamespacedName{Name: name, Namespace: namespace}}
		if _, err := r.Reconcile(t.Context(), req); err != nil {
			t.Fatalf("Reconcile %s: %v", name, err)
		}
	}

	trlp := &unstructured.Unstructured{}
	trlp.SetGroupVersionKind(schema.GroupVersionKind{Group: "kuadrant.io", Version: "v1alpha1", Kind: "TokenRateLimitPolicy"})
	if err := c.Get(t.Context(), types.NamespacedName{Name: trlpName, Namespace: namespace}, trlp); err != nil {
		t.Fatalf("Get TokenRateLimitPolicy: %v", err)
	}
	limitsMap, found, err := unstructured.NestedMap(trlp.Object, "spec", "limits")
	if err != nil || !found {
		t.Fatalf("spec.limits not found: found=%v err=%v", found, err)
	}

	// Two distinct rates -> two limits, not four.
	if len(limitsMap) != 2 {
		t.Fatalf("expected 2 limits (grouped by rate), got %d: %v", len(limitsMap), getKeys(limitsMap))
	}

	shared, ok := limitsMap["tokens-500-per-1m"].(map[string]any)
	if !ok {
		t.Fatalf("expected grouped limit %q not found, got keys: %v", "tokens-500-per-1m", getKeys(limitsMap))
	}
	whenSlice, _, _ := unstructured.NestedSlice(shared, "when")
	pred := predicateOf(t, whenSlice)

	for _, sub := range []string{"sub-a", "sub-b", "sub-c"} {
		id := SubscriptionRateLimitID(ModelScopedSubscriptionKey(namespace, sub, namespace, modelName))
		clause := fmt.Sprintf(`auth.identity.selected_subscription_id == "%s"`, id)
		if !containsString(pred, clause) {
			t.Errorf("grouped predicate is missing %s's clause: %s", sub, pred)
		}
	}
	subDID := SubscriptionRateLimitID(ModelScopedSubscriptionKey(namespace, "sub-d", namespace, modelName))
	if containsString(pred, subDID) {
		t.Errorf("grouped predicate must not reference sub-d (different rate): %s", pred)
	}

	counters, _, _ := unstructured.NestedSlice(shared, "counters")
	if len(counters) != 2 {
		t.Fatalf("expected 2 counters, got %d: %v", len(counters), counters)
	}
	c0, ok0 := counters[0].(map[string]any)
	c1, ok1 := counters[1].(map[string]any)
	if !ok0 || !ok1 || c0["expression"] != "auth.identity.selected_subscription_id" ||
		c1["expression"] != "auth.identity.userid" {
		t.Errorf("counters = %v, want [selected_subscription_id, userid]", counters)
	}

	// sub-d kept its own limit at its own rate.
	if _, ok := limitsMap["tokens-900-per-1m"]; !ok {
		t.Errorf("expected sub-d's own limit %q, got keys: %v", "tokens-900-per-1m", getKeys(limitsMap))
	}
}

func TestMaaSSubscriptionReconciler_ExistingSubKeepsKeyIdentity(t *testing.T) {
	const (
		modelName     = "llm"
		namespace     = "default"
		httpRouteName = "maas-" + modelName
		trlpName      = "maas-trlp-" + modelName
	)

	model := newMaaSModelRef(modelName, namespace, "ExternalModel", modelName)
	route := newHTTPRoute(httpRouteName, namespace)
	oldSub := newMaaSSubscription("old-sub", namespace, "team-a", modelName, 500)
	oldSub.Status.Phase = maasv1alpha1.PhaseActive
	newSub := newMaaSSubscription("new-sub", namespace, "team-b", modelName, 500)

	c := fake.NewClientBuilder().
		WithScheme(scheme).
		WithRESTMapper(testRESTMapper()).
		WithObjects(model, route, oldSub, newSub).
		WithStatusSubresource(&maasv1alpha1.MaaSSubscription{}).
		WithIndex(&maasv1alpha1.MaaSSubscription{}, "spec.modelRef", subscriptionModelRefIndexer).
		Build()

	r := &MaaSSubscriptionReconciler{Client: c, APIReader: c, Scheme: scheme}
	for _, name := range []string{"old-sub", "new-sub"} {
		req := ctrl.Request{NamespacedName: types.NamespacedName{Name: name, Namespace: namespace}}
		if _, err := r.Reconcile(t.Context(), req); err != nil {
			t.Fatalf("Reconcile %s: %v", name, err)
		}
	}

	var gotOld, gotNew maasv1alpha1.MaaSSubscription
	if err := c.Get(t.Context(), types.NamespacedName{Name: "old-sub", Namespace: namespace}, &gotOld); err != nil {
		t.Fatalf("Get old-sub: %v", err)
	}
	if err := c.Get(t.Context(), types.NamespacedName{Name: "new-sub", Namespace: namespace}, &gotNew); err != nil {
		t.Fatalf("Get new-sub: %v", err)
	}
	if gotOld.Status.RateLimitIdentity != RateLimitIdentityLegacy {
		t.Errorf("old-sub status.rateLimitIdentity = %q, want %q", gotOld.Status.RateLimitIdentity, RateLimitIdentityLegacy)
	}
	if gotNew.Status.RateLimitIdentity != RateLimitIdentityShort {
		t.Errorf("new-sub status.rateLimitIdentity = %q, want %q", gotNew.Status.RateLimitIdentity, RateLimitIdentityShort)
	}

	trlp := &unstructured.Unstructured{}
	trlp.SetGroupVersionKind(schema.GroupVersionKind{Group: "kuadrant.io", Version: "v1alpha1", Kind: "TokenRateLimitPolicy"})
	if err := c.Get(t.Context(), types.NamespacedName{Name: trlpName, Namespace: namespace}, trlp); err != nil {
		t.Fatalf("Get TokenRateLimitPolicy: %v", err)
	}
	limitsMap, found, err := unstructured.NestedMap(trlp.Object, "spec", "limits")
	if err != nil || !found {
		t.Fatalf("spec.limits not found: found=%v err=%v", found, err)
	}
	if _, ok := limitsMap["tokens-500-per-1m"]; !ok {
		t.Errorf("missing legacy limit tokens-500-per-1m, keys: %v", getKeys(limitsMap))
	}
	if _, ok := limitsMap["tokens-500-per-1m-id"]; !ok {
		t.Errorf("missing short-ID limit tokens-500-per-1m-id, keys: %v", getKeys(limitsMap))
	}
}

// TestMaaSSubscriptionReconciler_RateEditMovesGroup verifies that changing a
// subscription's rate moves it into a different limit's predicate rather than
// leaving a stale clause behind, and that a second reconcile with no changes
// is a no-op.
func TestMaaSSubscriptionReconciler_RateEditMovesGroup(t *testing.T) {
	const (
		modelName     = "llm"
		namespace     = "default"
		httpRouteName = "maas-" + modelName
		trlpName      = "maas-trlp-" + modelName
	)

	model := newMaaSModelRef(modelName, namespace, "ExternalModel", modelName)
	route := newHTTPRoute(httpRouteName, namespace)
	subA := newMaaSSubscription("sub-a", namespace, "team-a", modelName, 500)
	subB := newMaaSSubscription("sub-b", namespace, "team-b", modelName, 500)

	c := fake.NewClientBuilder().
		WithScheme(scheme).
		WithRESTMapper(testRESTMapper()).
		WithObjects(model, route, subA, subB).
		WithStatusSubresource(&maasv1alpha1.MaaSSubscription{}).
		WithIndex(&maasv1alpha1.MaaSSubscription{}, "spec.modelRef", subscriptionModelRefIndexer).
		Build()

	r := &MaaSSubscriptionReconciler{Client: c, APIReader: c, Scheme: scheme}
	reqA := ctrl.Request{NamespacedName: types.NamespacedName{Name: "sub-a", Namespace: namespace}}
	reqB := ctrl.Request{NamespacedName: types.NamespacedName{Name: "sub-b", Namespace: namespace}}
	for _, req := range []ctrl.Request{reqA, reqB} {
		if _, err := r.Reconcile(t.Context(), req); err != nil {
			t.Fatalf("Reconcile: %v", err)
		}
	}

	get := func() *unstructured.Unstructured {
		trlp := &unstructured.Unstructured{}
		trlp.SetGroupVersionKind(schema.GroupVersionKind{Group: "kuadrant.io", Version: "v1alpha1", Kind: "TokenRateLimitPolicy"})
		if err := c.Get(t.Context(), types.NamespacedName{Name: trlpName, Namespace: namespace}, trlp); err != nil {
			t.Fatalf("Get TokenRateLimitPolicy: %v", err)
		}
		return trlp
	}

	before := get()
	beforeLimits, _, _ := unstructured.NestedMap(before.Object, "spec", "limits")
	if len(beforeLimits) != 1 {
		t.Fatalf("expected 1 grouped limit before the edit, got %d: %v", len(beforeLimits), getKeys(beforeLimits))
	}

	// Reconciling sub-a again with no spec change must be a no-op.
	if _, err := r.Reconcile(t.Context(), reqA); err != nil {
		t.Fatalf("Reconcile (no-op): %v", err)
	}
	afterNoop := get()
	if afterNoop.GetResourceVersion() != before.GetResourceVersion() {
		t.Errorf("no-op reconcile changed resourceVersion: %s -> %s", before.GetResourceVersion(), afterNoop.GetResourceVersion())
	}

	// Edit sub-a's rate so it no longer matches sub-b's.
	var sub maasv1alpha1.MaaSSubscription
	if err := c.Get(t.Context(), types.NamespacedName{Name: "sub-a", Namespace: namespace}, &sub); err != nil {
		t.Fatalf("Get sub-a: %v", err)
	}
	sub.Spec.ModelRefs[0].TokenRateLimits[0].Limit = 700
	if err := c.Update(t.Context(), &sub); err != nil {
		t.Fatalf("Update sub-a: %v", err)
	}
	if _, err := r.Reconcile(t.Context(), reqA); err != nil {
		t.Fatalf("Reconcile after rate edit: %v", err)
	}

	after := get()
	afterLimits, _, _ := unstructured.NestedMap(after.Object, "spec", "limits")
	if len(afterLimits) != 2 {
		t.Fatalf("expected 2 limits after the rate diverges, got %d: %v", len(afterLimits), getKeys(afterLimits))
	}
	movedLimit, ok := afterLimits["tokens-700-per-1m"].(map[string]any)
	if !ok {
		t.Fatalf("expected sub-a's new limit %q, got keys: %v", "tokens-700-per-1m", getKeys(afterLimits))
	}
	idA := SubscriptionRateLimitID(ModelScopedSubscriptionKey(namespace, "sub-a", namespace, modelName))
	idB := SubscriptionRateLimitID(ModelScopedSubscriptionKey(namespace, "sub-b", namespace, modelName))

	movedWhen, _, _ := unstructured.NestedSlice(movedLimit, "when")
	movedPred := predicateOf(t, movedWhen)
	if containsString(movedPred, idB) {
		t.Errorf("sub-a's new limit must not reference sub-b: %s", movedPred)
	}
	if !containsString(movedPred, idA) {
		t.Errorf("sub-a's new limit must reference sub-a: %s", movedPred)
	}

	oldGroup, ok := afterLimits["tokens-500-per-1m"].(map[string]any)
	if !ok {
		t.Fatalf("expected sub-b's limit %q to remain, got keys: %v", "tokens-500-per-1m", getKeys(afterLimits))
	}
	oldWhen, _, _ := unstructured.NestedSlice(oldGroup, "when")
	oldPred := predicateOf(t, oldWhen)
	if containsString(oldPred, idA) {
		t.Errorf("sub-a's old clause must be gone from the 500/1m limit: %s", oldPred)
	}
	if !containsString(oldPred, idB) {
		t.Errorf("sub-b's clause must remain in the 500/1m limit: %s", oldPred)
	}
}

// TestMaaSSubscriptionReconciler_GroupingGrowsWithDistinctRates is the size
// guard for RHOAIENG-95277: the number of limits must depend on the number of
// distinct rates, not on the number of subscriptions, and the marshalled size
// must grow only by the added predicate clauses - not by repeating the fixed
// per-limit fields (rates/counters/service) once per subscription.
func TestMaaSSubscriptionReconciler_GroupingGrowsWithDistinctRates(t *testing.T) {
	const (
		modelName     = "llm"
		namespace     = "default"
		httpRouteName = "maas-" + modelName
		trlpName      = "maas-trlp-" + modelName
	)
	rates := []int64{500, 700, 900}

	build := func(t *testing.T, subCount int) *unstructured.Unstructured {
		t.Helper()
		model := newMaaSModelRef(modelName, namespace, "ExternalModel", modelName)
		route := newHTTPRoute(httpRouteName, namespace)
		objs := []client.Object{model, route}
		var names []string
		for i := 0; i < subCount; i++ {
			name := fmt.Sprintf("sub-%03d", i)
			names = append(names, name)
			objs = append(objs, newMaaSSubscription(name, namespace, fmt.Sprintf("team-%d", i), modelName, rates[i%len(rates)]))
		}

		c := fake.NewClientBuilder().
			WithScheme(scheme).
			WithRESTMapper(testRESTMapper()).
			WithObjects(objs...).
			WithStatusSubresource(&maasv1alpha1.MaaSSubscription{}).
			WithIndex(&maasv1alpha1.MaaSSubscription{}, "spec.modelRef", subscriptionModelRefIndexer).
			Build()
		r := &MaaSSubscriptionReconciler{Client: c, APIReader: c, Scheme: scheme}
		for _, name := range names {
			req := ctrl.Request{NamespacedName: types.NamespacedName{Name: name, Namespace: namespace}}
			if _, err := r.Reconcile(t.Context(), req); err != nil {
				t.Fatalf("Reconcile %s: %v", name, err)
			}
		}

		trlp := &unstructured.Unstructured{}
		trlp.SetGroupVersionKind(schema.GroupVersionKind{Group: "kuadrant.io", Version: "v1alpha1", Kind: "TokenRateLimitPolicy"})
		if err := c.Get(t.Context(), types.NamespacedName{Name: trlpName, Namespace: namespace}, trlp); err != nil {
			t.Fatalf("Get TokenRateLimitPolicy: %v", err)
		}
		return trlp
	}

	few := build(t, 3)
	many := build(t, 60)

	fewLimits, _, _ := unstructured.NestedMap(few.Object, "spec", "limits")
	manyLimits, _, _ := unstructured.NestedMap(many.Object, "spec", "limits")
	if len(fewLimits) != len(rates) || len(manyLimits) != len(rates) {
		t.Fatalf("expected %d limits regardless of subscription count, got %d (3 subs) and %d (60 subs)",
			len(rates), len(fewLimits), len(manyLimits))
	}

	fewSpec, _, _ := unstructured.NestedMap(few.Object, "spec")
	manySpec, _, _ := unstructured.NestedMap(many.Object, "spec")
	fewJSON, err := json.Marshal(fewSpec)
	if err != nil {
		t.Fatalf("marshal fewSpec: %v", err)
	}
	manyJSON, err := json.Marshal(manySpec)
	if err != nil {
		t.Fatalf("marshal manySpec: %v", err)
	}

	// Only the OR-clauses for the 57 extra subscriptions should account for the
	// size difference. One clause is `auth.identity.selected_subscription_id ==
	// "<16-hex>" || `, roughly 70-90 bytes; give generous headroom (200 B/clause)
	// so this catches a regression back to one full limit per subscription
	// (which costs several hundred bytes of fixed overhead per subscription on
	// top of the clause) without being flaky.
	grew := len(manyJSON) - len(fewJSON)
	extraSubs := 60 - 3
	maxExpected := extraSubs * 200
	t.Logf("spec grew by %d bytes for %d extra subscriptions (%.1f B/sub)", grew, extraSubs, float64(grew)/float64(extraSubs))
	if grew <= 0 {
		t.Fatalf("60 subscriptions produced a spec no bigger than 3 (%d vs %d bytes) - grouping key must be wrong", len(manyJSON), len(fewJSON))
	}
	if grew > maxExpected {
		t.Errorf("spec grew by %d bytes for %d extra subscriptions (%.0f B/sub), expected under %d B/sub - "+
			"looks like a full limit is being paid per subscription again, not just a predicate clause",
			grew, extraSubs, float64(grew)/float64(extraSubs), 200)
	}
}

// predicateOf extracts the single "when[0].predicate" string a limit built by
// reconcileTRLPForModel always has, failing the test on any shape mismatch.
func predicateOf(t *testing.T, whenSlice []any) string {
	t.Helper()
	if len(whenSlice) != 1 {
		t.Fatalf("expected 1 when predicate, got %d", len(whenSlice))
	}
	predMap, ok := whenSlice[0].(map[string]any)
	if !ok {
		t.Fatalf("whenSlice[0] is not map[string]any: %T", whenSlice[0])
	}
	pred, ok := predMap["predicate"].(string)
	if !ok {
		t.Fatalf("predicate is not a string: %T", predMap["predicate"])
	}
	return pred
}

// containsString and getKeys are defined in maassubscription_controller_test.go.

// TestBuildGroupedLimits_UnlimitedNextToGroups covers a model carrying both
// kinds of subscription: same-rate ones collapse into one rate group, unlimited
// ones share the rate-less unlimitedLimitName limit, and every subscription is
// listed in the tracking annotation.
func TestBuildGroupedLimits_UnlimitedNextToGroups(t *testing.T) {
	rated := []any{map[string]any{"limit": int64(500), "window": "1m"}}
	sub := func(name string, unlimited bool) subInfo {
		si := subInfo{
			subNamespace: "ns",
			subName:      name,
			unlimited:    unlimited,
			modelScoped:  "ns/" + name + "@models/llm",
		}
		if !unlimited {
			si.rates = rated
			si.groupKey = rateGroupKey(rated)
		}
		return si
	}

	limits, names := buildGroupedLimits([]subInfo{
		sub("b-rated", false), sub("z-free", true), sub("a-rated", false), sub("y-free", true),
	}, nil)

	if got := getKeys(limits); len(got) != 2 {
		t.Fatalf("expected one rate group and one unlimited limit, got %v", got)
	}
	grouped, ok := limits["tokens-500-per-1m"].(map[string]any)
	if !ok {
		t.Fatalf("rate group %q missing, got %v", "tokens-500-per-1m", getKeys(limits))
	}
	idA := SubscriptionRateLimitID("ns/a-rated@models/llm")
	idB := SubscriptionRateLimitID("ns/b-rated@models/llm")
	ratedIDs := []string{idA, idB}
	sort.Strings(ratedIDs)
	wantGrouped := `(auth.identity.selected_subscription_id == "` + ratedIDs[0] + `" || ` +
		`auth.identity.selected_subscription_id == "` + ratedIDs[1] + `") && !(request.method == "GET" && request.url_path.endsWith("/v1/models"))`
	groupedWhen, _, _ := unstructured.NestedSlice(grouped, "when")
	if got := predicateOf(t, groupedWhen); got != wantGrouped {
		t.Errorf("rate group predicate = %q, want %q", got, wantGrouped)
	}

	free, ok := limits[unlimitedLimitName].(map[string]any)
	if !ok {
		t.Fatalf("unlimited limit %q missing, got %v", unlimitedLimitName, getKeys(limits))
	}
	idY := SubscriptionRateLimitID("ns/y-free@models/llm")
	idZ := SubscriptionRateLimitID("ns/z-free@models/llm")
	freeIDs := []string{idY, idZ}
	sort.Strings(freeIDs)
	wantFree := `(auth.identity.selected_subscription_id == "` + freeIDs[0] + `" || ` +
		`auth.identity.selected_subscription_id == "` + freeIDs[1] + `") && !(request.method == "GET" && request.url_path.endsWith("/v1/models"))`
	freeWhen, _, _ := unstructured.NestedSlice(free, "when")
	if got := predicateOf(t, freeWhen); got != wantFree {
		t.Errorf("unlimited predicate = %q, want %q", got, wantFree)
	}
	if _, hasRates := free["rates"]; hasRates {
		t.Errorf("unlimited limit must not carry rates: %v", free)
	}

	wantNames := []string{"ns/a-rated", "ns/b-rated", "ns/y-free", "ns/z-free"}
	if len(names) != len(wantNames) {
		t.Fatalf("annotation names = %v, want %v", names, wantNames)
	}
	for i := range wantNames {
		if names[i] != wantNames[i] {
			t.Errorf("annotation names = %v, want %v", names, wantNames)
			break
		}
	}
}

func TestBuildGroupedLimits_LegacyKeepsKeyCounters(t *testing.T) {
	rated := []any{map[string]any{"limit": int64(500), "window": "1m"}}
	legacyA := subInfo{
		subNamespace: "ns", subName: "old-a", rates: rated, groupKey: rateGroupKey(rated),
		modelScoped: "ns/old-a@models/llm", legacy: true,
	}
	legacyB := subInfo{
		subNamespace: "ns", subName: "old-b", rates: rated, groupKey: rateGroupKey(rated),
		modelScoped: "ns/old-b@models/llm", legacy: true,
	}

	limits, _ := buildGroupedLimits([]subInfo{legacyA, legacyB}, nil)
	if got := getKeys(limits); len(got) != 1 {
		t.Fatalf("legacy-only group must stay one limit, got %v", got)
	}
	grouped, ok := limits["tokens-500-per-1m"].(map[string]any)
	if !ok {
		t.Fatalf("legacy group %q missing, got %v", "tokens-500-per-1m", getKeys(limits))
	}

	keys := []string{legacyA.modelScoped, legacyB.modelScoped}
	sort.Strings(keys)
	wantPred := `(auth.identity.selected_subscription_key == "` + keys[0] + `" || ` +
		`auth.identity.selected_subscription_key == "` + keys[1] + `") && !(request.method == "GET" && request.url_path.endsWith("/v1/models"))`
	when, _, _ := unstructured.NestedSlice(grouped, "when")
	if got := predicateOf(t, when); got != wantPred {
		t.Errorf("legacy predicate = %q, want %q", got, wantPred)
	}
	counters, _, _ := unstructured.NestedSlice(grouped, "counters")
	assertCounterExpressions(t, counters, "auth.identity.selected_subscription_key", "auth.identity.userid")
}

func TestBuildGroupedLimits_MixedRateGroupSplitsLimits(t *testing.T) {
	rated := []any{map[string]any{"limit": int64(500), "window": "1m"}}
	legacy := subInfo{
		subNamespace: "ns", subName: "old", rates: rated, groupKey: rateGroupKey(rated),
		modelScoped: "ns/old@models/llm", legacy: true,
	}
	fresh := subInfo{
		subNamespace: "ns", subName: "new", rates: rated, groupKey: rateGroupKey(rated),
		modelScoped: "ns/new@models/llm",
	}

	limits, _ := buildGroupedLimits([]subInfo{legacy, fresh}, nil)
	if got := getKeys(limits); len(got) != 2 {
		t.Fatalf("mixed group must split into two limits, got %v", got)
	}

	legacyLimit, ok := limits["tokens-500-per-1m"].(map[string]any)
	if !ok {
		t.Fatalf("legacy limit %q missing, got %v", "tokens-500-per-1m", getKeys(limits))
	}
	legacyWhen, _, _ := unstructured.NestedSlice(legacyLimit, "when")
	if got := predicateOf(t, legacyWhen); got != trlpRateLimitKeyPredicate("ns", "old", "models", "llm") {
		t.Errorf("legacy predicate = %q", got)
	}
	legacyCounters, _, _ := unstructured.NestedSlice(legacyLimit, "counters")
	assertCounterExpressions(t, legacyCounters, "auth.identity.selected_subscription_key", "auth.identity.userid")

	shortLimit, ok := limits["tokens-500-per-1m-id"].(map[string]any)
	if !ok {
		t.Fatalf("short-ID limit %q missing, got %v", "tokens-500-per-1m-id", getKeys(limits))
	}
	shortWhen, _, _ := unstructured.NestedSlice(shortLimit, "when")
	if got := predicateOf(t, shortWhen); got != trlpRateLimitPredicate("ns", "new", "models", "llm") {
		t.Errorf("short predicate = %q", got)
	}
	shortCounters, _, _ := unstructured.NestedSlice(shortLimit, "counters")
	assertCounterExpressions(t, shortCounters, "auth.identity.selected_subscription_id", "auth.identity.userid")
}

func assertCounterExpressions(t *testing.T, counters []any, want0, want1 string) {
	t.Helper()
	if len(counters) != 2 {
		t.Fatalf("expected 2 counters, got %d: %v", len(counters), counters)
	}
	c0, ok0 := counters[0].(map[string]any)
	c1, ok1 := counters[1].(map[string]any)
	if !ok0 || !ok1 || c0["expression"] != want0 || c1["expression"] != want1 {
		t.Errorf("counters = %v, want [%s, %s]", counters, want0, want1)
	}
}

// TestBuildGroupLimit_RatesRenderedCanonically covers members that list the
// same rate set in different orders, with a duplicate: whichever member comes
// first, the rendered limit must be identical, or List ordering between
// reconciles would flip the spec and force needless policy updates.
func TestBuildGroupLimit_RatesRenderedCanonically(t *testing.T) {
	hour := map[string]any{"limit": int64(1000), "window": "1h"}
	sec := map[string]any{"limit": int64(99999), "window": "1s"}
	a := subInfo{modelScoped: "ns/a@models/llm", rates: []any{sec, hour}}
	b := subInfo{modelScoped: "ns/b@models/llm", rates: []any{hour, sec, hour}}
	if rateGroupKey(a.rates) != rateGroupKey(b.rates) {
		t.Fatalf("members must share a group: %q vs %q", rateGroupKey(a.rates), rateGroupKey(b.rates))
	}

	ab, err := json.Marshal(buildGroupLimit([]subInfo{a, b}, nil))
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	ba, err := json.Marshal(buildGroupLimit([]subInfo{b, a}, nil))
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if string(ab) != string(ba) {
		t.Errorf("limit depends on member order:\n%s\n%s", ab, ba)
	}

	rates, _, _ := unstructured.NestedSlice(buildGroupLimit([]subInfo{b, a}, nil), "rates")
	want := []map[string]any{hour, sec}
	if len(rates) != len(want) {
		t.Fatalf("rates = %v, want %v (deduped, sorted)", rates, want)
	}
	for i := range want {
		got, ok := rates[i].(map[string]any)
		if !ok || got["limit"] != want[i]["limit"] || got["window"] != want[i]["window"] {
			t.Errorf("rates = %v, want %v (deduped, sorted)", rates, want)
			break
		}
	}
}

// TestBuildGroupLimit_E2E_RequestOnlyInclusion tests that request-only subscriptions
// are properly included in TRLP predicates alongside token-limited subscriptions.
func TestBuildGroupLimit_E2E_RequestOnlyInclusion(t *testing.T) {
	t.Log("Test: Request-only subscriptions included in TRLP predicates")

	tokenLimited := subInfo{
		subNamespace: "default",
		subName:      "token-tier",
		rates:        []any{map[string]any{"limit": 100, "window": "1m"}},
		modelScoped:  "default/token-tier@models/llm",
		groupKey:     "100-1m",
		legacy:       false,
	}

	requestOnlyNames := []string{"default/request-tier@models/llm"}
	limit := buildGroupLimit([]subInfo{tokenLimited}, requestOnlyNames)

	if limit == nil {
		t.Fatal("limit should not be nil")
	}

	whenClauses, ok := limit["when"].([]any)


	require.True(t, ok)


	whenSpec, ok := whenClauses[0].(map[string]any)


	require.True(t, ok)


	predicate, ok := whenSpec["predicate"].(string)


	require.True(t, ok)

	if !strings.Contains(predicate, "||") {
		t.Error("predicate should use OR operator to combine subscriptions")
	}

	if !strings.Contains(predicate, "auth.identity.selected_subscription_id") {
		t.Error("predicate should use selected_subscription_id")
	}

	if !strings.Contains(predicate, "request.method") {
		t.Error("predicate should include model discovery exemption")
	}

	t.Log("✓ Request-only subscriptions properly included in predicates")
}

// TestBuildGroupLimit_E2E_DeterministicOrdering verifies predicates are deterministic.
func TestBuildGroupLimit_E2E_DeterministicOrdering(t *testing.T) {
	t.Log("Test: Deterministic predicate ordering with mixed subscriptions")

	tokenA := subInfo{
		subNamespace: "default",
		subName:      "token-a",
		rates:        []any{map[string]any{"limit": 100, "window": "1m"}},
		modelScoped:  "default/token-a@models/llm",
		groupKey:     "100-1m",
		legacy:       false,
	}

	tokenB := subInfo{
		subNamespace: "default",
		subName:      "token-b",
		rates:        []any{map[string]any{"limit": 100, "window": "1m"}},
		modelScoped:  "default/token-b@models/llm",
		groupKey:     "100-1m",
		legacy:       false,
	}

	requestOnly := []string{"default/request@models/llm"}

	limit1 := buildGroupLimit([]subInfo{tokenA, tokenB}, requestOnly)
	limit2 := buildGroupLimit([]subInfo{tokenB, tokenA}, requestOnly)

	w1, ok := limit1["when"].([]any)


	require.True(t, ok)


	s1, ok := w1[0].(map[string]any)


	require.True(t, ok)


	predicate1, ok := s1["predicate"].(string)


	require.True(t, ok)
	w2, ok := limit2["when"].([]any)

	require.True(t, ok)

	s2, ok := w2[0].(map[string]any)

	require.True(t, ok)

	predicate2, ok := s2["predicate"].(string)

	require.True(t, ok)

	if predicate1 != predicate2 {
		t.Errorf("predicates should be deterministic:\nOrder1: %s\nOrder2: %s", predicate1, predicate2)
	}

	t.Log("✓ Predicates are deterministically ordered")
}

// TestBuildGroupedLimits_E2E_NoRegression tests backward compatibility.
func TestBuildGroupedLimits_E2E_NoRegression(t *testing.T) {
	t.Log("Test: No regression - token-limited only scenarios")

	tokenA := subInfo{
		subNamespace: "default",
		subName:      "token-a",
		rates:        []any{map[string]any{"limit": 100, "window": "1m"}},
		modelScoped:  "default/token-a@models/llm",
		groupKey:     "100-1m",
		legacy:       false,
	}

	tokenB := subInfo{
		subNamespace: "default",
		subName:      "token-b",
		rates:        []any{map[string]any{"limit": 100, "window": "1m"}},
		modelScoped:  "default/token-b@models/llm",
		groupKey:     "100-1m",
		legacy:       false,
	}

	var requestOnlyNames []string
	limitsMap, subNames := buildGroupedLimits([]subInfo{tokenA, tokenB}, requestOnlyNames)

	if len(limitsMap) == 0 {
		t.Fatal("should have at least one limit group")
	}

	if len(subNames) != 2 {
		t.Errorf("should have 2 subscription names, got %d", len(subNames))
	}

	var limitFound bool
	for _, limit := range limitsMap {
		limitMap, ok := limit.(map[string]any)
		if !ok {
			continue
		}
		if _, hasRates := limitMap["rates"]; hasRates {
			if _, hasWhen := limitMap["when"]; hasWhen {
				limitFound = true
				break
			}
		}
	}

	if !limitFound {
		t.Fatal("should have created at least one valid limit")
	}

	t.Log("✓ Token-limited only scenarios work correctly (backward compatible)")
}

// TestModelRefTokenRates_RequestOnly verifies that request-only subscriptions
// (RequestRateLimits > 0, TokenRateLimits == 0) are allowed and get unlimited tokens.
func TestModelRefTokenRates_RequestOnly(t *testing.T) {
	t.Log("Test: Request-only subscriptions with RequestRateLimits but no TokenRateLimits")

	// Request-only subscription
	mRef := maasv1alpha1.ModelSubscriptionRef{
		Namespace: "default",
		Name:      "request-only-model",
		RequestRateLimits: []maasv1alpha1.RequestRateLimit{
			{Limit: 10, Window: "1m"},
		},
		TokenRateLimits: []maasv1alpha1.TokenRateLimit{},
	}

	// Should succeed with unlimited=true (allowing gateway-default-deny to pass)
	rates, unlimited, err := modelRefTokenRates(mRef, true)

	require.NoError(t, err, "Request-only subscription should not error")
	require.True(t, unlimited, "Request-only subscription should have unlimited=true")
	require.Nil(t, rates, "Request-only subscription should have nil rates")

	t.Log("✓ Request-only subscriptions are allowed with unlimited tokens")
}

// TestModelRefTokenRates_RequestOnlyFlagFalse verifies that the requestOnly flag
// controls whether a subscription without TokenRateLimits is allowed.
func TestModelRefTokenRates_FlagControls(t *testing.T) {
	t.Log("Test: requestOnly flag controls subscription acceptance")

	mRef := maasv1alpha1.ModelSubscriptionRef{
		Namespace: "default",
		Name:      "model",
		TokenRateLimits: []maasv1alpha1.TokenRateLimit{},
	}

	// With flag=false, should error
	_, _, err := modelRefTokenRates(mRef, false)
	require.Error(t, err, "Should error when requestOnly=false and no TokenRateLimits")

	// With flag=true, should succeed
	_, unlimited, err := modelRefTokenRates(mRef, true)
	require.NoError(t, err, "Should succeed when requestOnly=true even without TokenRateLimits")
	require.True(t, unlimited, "Should have unlimited=true")

	t.Log("✓ requestOnly flag correctly controls subscription acceptance")
}

// TestBuildGroupLimit_E2E_RequestOnlyGetsUnlimitedTokens verifies that request-only
// subscriptions are included in TRLP predicates and get unlimited tokens for gateway pass-through.
func TestBuildGroupLimit_E2E_RequestOnlyGetsUnlimitedTokens(t *testing.T) {
	t.Log("Test: Request-only subscriptions get unlimited tokens for gateway pass-through")

	requestOnlySub := subInfo{
		subNamespace: "default",
		subName:      "request-only",
		rates:        nil,
		unlimited:    true,
		modelScoped:  "default/request-only@models/llm",
		groupKey:     "tokens-unlimited",
		legacy:       false,
	}

	tokenLimitedSub := subInfo{
		subNamespace: "default",
		subName:      "token-limited",
		rates:        []any{map[string]any{"limit": 1000, "window": "1h"}},
		unlimited:    false,
		modelScoped:  "default/token-limited@models/llm",
		groupKey:     "1000-1h",
		legacy:       false,
	}

	members := []subInfo{tokenLimitedSub, requestOnlySub}
	limitsMap, subNames := buildGroupedLimits(members, nil)

	require.NotEmpty(t, limitsMap, "Should have created grouped limits")
	require.NotEmpty(t, subNames, "Should have subscription names")

	require.Contains(t, subNames, "default/request-only", "Request-only should be in names")
	require.Contains(t, limitsMap, "tokens-unlimited", "Should have unlimited tokens limit")

	unlimitedLimit := limitsMap["tokens-unlimited"].(map[string]any)
	require.Contains(t, unlimitedLimit, "when", "Unlimited limit should have when")

	whenClauses := unlimitedLimit["when"].([]any)
	require.NotEmpty(t, whenClauses, "Should have when clause")

	whenSpec := whenClauses[0].(map[string]any)
	predicate, ok := whenSpec["predicate"].(string)
	require.True(t, ok, "Should have predicate string")
	require.NotEmpty(t, predicate, "Predicate should not be empty")
	require.Contains(t, predicate, "selected_subscription_id", "Predicate should check subscription ID")

	t.Log("✓ Request-only subscriptions correctly get unlimited tokens")
}
