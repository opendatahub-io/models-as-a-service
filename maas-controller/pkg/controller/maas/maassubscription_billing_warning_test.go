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
	"strings"
	"testing"

	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/events"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	maasv1alpha1 "github.com/opendatahub-io/models-as-a-service/maas-controller/api/maas/v1alpha1"
)

func TestMaaSSubscriptionStatus_BillingAttributionWarning(t *testing.T) {
	tests := []struct {
		name                 string
		organizationID       *string
		legacyOrganizationID string
		seedWarning          bool
		wantWarning          bool
		wantEvent            string
	}{
		{name: "legacy subscription without organization warns", wantWarning: true,
			wantEvent: "NoOrganization"},
		{
			name:           "organization attribution removes the warning",
			organizationID: ptr.To("grid-org-a"),
			seedWarning:    true,
			wantEvent:      "BillingAttributionRestored",
		},
		{
			name:                 "legacy token metadata does not clear the warning",
			legacyOrganizationID: "legacy-org-a",
			seedWarning:          true,
			wantWarning:          true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			subscription := newMaaSSubscription("billing-warning", "default", "team-a", "model-a", 100)
			if tt.organizationID != nil {
				subscription.Spec.Organization = &maasv1alpha1.SubscriptionOrganization{ID: *tt.organizationID}
			}
			if tt.legacyOrganizationID != "" {
				subscription.Spec.TokenMetadata = &maasv1alpha1.TokenMetadata{
					OrganizationID: tt.legacyOrganizationID,
				}
			}
			if tt.seedWarning {
				apimeta.SetStatusCondition(&subscription.Status.Conditions, metav1.Condition{
					Type:               maasv1alpha1.ConditionBillingAttributionWarning,
					Status:             metav1.ConditionTrue,
					Reason:             "NoOrganization",
					Message:            "stale warning",
					ObservedGeneration: subscription.GetGeneration(),
				})
			}
			statusSnapshot := subscription.Status

			client := fake.NewClientBuilder().
				WithScheme(scheme).
				WithRESTMapper(testRESTMapper()).
				WithObjects(subscription).
				WithStatusSubresource(&maasv1alpha1.MaaSSubscription{}).
				WithIndex(&maasv1alpha1.MaaSSubscription{}, "spec.modelRef", subscriptionModelRefIndexer).
				Build()
			recorder := events.NewFakeRecorder(1)
			reconciler := &MaaSSubscriptionReconciler{
				Client: client, APIReader: client, Scheme: scheme, Recorder: recorder,
			}

			if err := reconciler.updateStatus(context.Background(), subscription,
				maasv1alpha1.PhaseActive, "reconciled", &statusSnapshot); err != nil {
				t.Fatalf("updateStatus: %v", err)
			}

			condition := apimeta.FindStatusCondition(subscription.Status.Conditions,
				maasv1alpha1.ConditionBillingAttributionWarning)
			if tt.wantWarning {
				if condition == nil {
					t.Fatal("BillingAttributionWarning condition not found")
				}
				if condition.Status != metav1.ConditionTrue || condition.Reason != "NoOrganization" {
					t.Errorf("condition = %+v, want True/NoOrganization", condition)
				}
				if condition.Message == "" {
					t.Error("condition message is empty")
				}
			} else if condition != nil {
				t.Errorf("BillingAttributionWarning = %+v, want absent", condition)
			}
			var event string
			select {
			case event = <-recorder.Events:
			default:
			}
			if tt.wantEvent == "" {
				if event != "" {
					t.Errorf("recorded event = %q, want none", event)
				}
			} else if !strings.Contains(event, tt.wantEvent) {
				t.Errorf("recorded event = %q, want reason %q", event, tt.wantEvent)
			}
			if tt.wantWarning && condition != nil &&
				condition.Message != "spec.organization is not set; usage lacks a stable organization association for billing" {
				t.Errorf("condition message = %q, want stable-organization wording", condition.Message)
			}
		})
	}
}
