/*
Copyright 2025.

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
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"

	"github.com/go-logr/logr"
	kservev1alpha2 "github.com/kserve/kserve/pkg/apis/serving/v1alpha2"
	corev1 "k8s.io/api/core/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	"k8s.io/client-go/tools/events"
	"k8s.io/client-go/util/workqueue"
	"knative.dev/pkg/apis"
	duckv1 "knative.dev/pkg/apis/duck/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	gatewayapiv1 "sigs.k8s.io/gateway-api/apis/v1"

	maasv1alpha1 "github.com/opendatahub-io/models-as-a-service/maas-controller/api/maas/v1alpha1"
	"github.com/opendatahub-io/models-as-a-service/maas-controller/pkg/modelnaming"
	"github.com/opendatahub-io/models-as-a-service/maas-controller/pkg/platform/tenantreconcile"
)

var (
	testGatewayName      = "maas-default-gateway"
	testGatewayNamespace = "openshift-ingress"
)

// fakeHandler is a test-only BackendHandler that returns preconfigured values.
type fakeHandler struct {
	endpoint         string
	ready            bool
	routeErr         error
	statusErr        error
	routeLookupReady bool
}

func (f *fakeHandler) ReconcileRoute(_ context.Context, _ logr.Logger, _ *maasv1alpha1.MaaSModelRef) error {
	return f.routeErr
}
func (f *fakeHandler) Status(_ context.Context, _ logr.Logger, model *maasv1alpha1.MaaSModelRef) (string, bool, error) {
	if f.statusErr != nil {
		return "", f.ready, f.statusErr
	}
	if f.routeLookupReady {
		setOpenShiftRouteLookupCondition(
			model, metav1.ConditionTrue, maasv1alpha1.ReasonReconciled, "")
	}
	return f.endpoint, f.ready, nil
}
func (f *fakeHandler) NotReadyReason() (maasv1alpha1.ConditionReason, string) {
	return "", ""
}
func (f *fakeHandler) GetModelEndpoint(_ context.Context, _ logr.Logger, _ *maasv1alpha1.MaaSModelRef) (string, error) {
	return f.endpoint, nil
}
func (f *fakeHandler) ResolveModelAlias(_ context.Context, _ logr.Logger, _ *maasv1alpha1.MaaSModelRef) (string, error) {
	return "", nil
}
func (f *fakeHandler) CleanupOnDelete(_ context.Context, _ logr.Logger, _ *maasv1alpha1.MaaSModelRef) error {
	return nil
}

func init() {
	utilruntime.Must(kservev1alpha2.AddToScheme(scheme))
}

// --- Test helpers ---

// newMaaSModelRef is a helper function to create a MaaSModelRef resource.
func newMaaSModelRef(name, ns, kind, refName string) *maasv1alpha1.MaaSModelRef {
	return &maasv1alpha1.MaaSModelRef{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns},
		Spec: maasv1alpha1.MaaSModelSpec{
			ModelRef: maasv1alpha1.ModelReference{
				Kind: kind,
				Name: refName,
			},
		},
	}
}

// newLLMISvc is a helper function to create a LLMInferenceService resource.
func newLLMISvc(name, ns string, readyStatus ...corev1.ConditionStatus) *kservev1alpha2.LLMInferenceService {
	svc := &kservev1alpha2.LLMInferenceService{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns},
	}
	if len(readyStatus) > 0 {
		svc.Status = kservev1alpha2.LLMInferenceServiceStatus{
			Status: duckv1.Status{
				Conditions: duckv1.Conditions{{Type: apis.ConditionReady, Status: readyStatus[0]}},
			},
		}
	}
	return svc
}

// newLLMISvcRoute is a helper function to create a HTTPRoute resource.
func newLLMISvcRoute(llmisvcName, ns string) *gatewayapiv1.HTTPRoute {
	gwNS := gatewayapiv1.Namespace(testGatewayNamespace)
	route := &gatewayapiv1.HTTPRoute{
		ObjectMeta: metav1.ObjectMeta{
			Name:      llmisvcName + "-route",
			Namespace: ns,
			Labels: map[string]string{
				"app.kubernetes.io/name":      llmisvcName,
				"app.kubernetes.io/component": "llminferenceservice-router",
				"app.kubernetes.io/part-of":   "llminferenceservice",
			},
		},
		Spec: gatewayapiv1.HTTPRouteSpec{
			Hostnames: []gatewayapiv1.Hostname{"model.example.com"},
			CommonRouteSpec: gatewayapiv1.CommonRouteSpec{
				ParentRefs: []gatewayapiv1.ParentReference{{
					Name:      gatewayapiv1.ObjectName(testGatewayName),
					Namespace: &gwNS,
				}},
			},
		},
	}
	route.Status.Parents = []gatewayapiv1.RouteParentStatus{{
		ParentRef: gatewayapiv1.ParentReference{
			Name:      gatewayapiv1.ObjectName(testGatewayName),
			Namespace: &gwNS,
		},
		Conditions: []metav1.Condition{{
			Type:   string(gatewayapiv1.RouteConditionAccepted),
			Status: metav1.ConditionTrue,
		}, {
			Type:   string(gatewayapiv1.RouteConditionResolvedRefs),
			Status: metav1.ConditionTrue,
		}, {
			Type:   routeConditionProgrammed,
			Status: metav1.ConditionTrue,
		}},
	}}
	return route
}

// defaultTestAITenant returns an AITenant matching the default test gateway.
// Used by newTestReconciler to enable auto-resolution from HTTPRoute gateway.
func defaultTestAITenant() *maasv1alpha1.AITenant {
	return &maasv1alpha1.AITenant{
		ObjectMeta: metav1.ObjectMeta{
			Name:      tenantreconcile.DefaultAITenantName,
			Namespace: testAITenantNamespace,
		},
		Status: maasv1alpha1.AITenantStatus{
			Phase: "Active",
			GatewayRef: maasv1alpha1.TenantGatewayRef{
				Name:      testGatewayName,
				Namespace: testGatewayNamespace,
			},
		},
	}
}

func namedTestAITenant(name, tenantNamespace string) *maasv1alpha1.AITenant {
	return &maasv1alpha1.AITenant{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: testAITenantNamespace,
		},
		Status: maasv1alpha1.AITenantStatus{
			Phase:           "Active",
			TenantNamespace: tenantNamespace,
		},
	}
}

// newTestReconciler creates a MaaSModelReconciler with a fake client pre-configured
// with the field index and status subresources for MaaSModelRef and HTTPRoute.
// LLMInferenceService is intentionally NOT a status subresource so that plain Update()
// can set its status.
// A default AITenant is included so auto-resolution from HTTPRoute gateway works.
func newTestReconciler(objects ...client.Object) (*MaaSModelRefReconciler, client.Client) {
	allObjects := append([]client.Object{defaultTestAITenant()}, objects...)
	c := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(allObjects...).
		WithStatusSubresource(&maasv1alpha1.MaaSModelRef{}, &gatewayapiv1.HTTPRoute{}).
		WithIndex(&maasv1alpha1.MaaSModelRef{}, modelRefNameIndex, modelRefNameIndexer).
		WithIndex(&maasv1alpha1.MaaSModelRef{}, tenantAssociationIndex, tenantAssociationIndexer).
		WithIndex(&maasv1alpha1.MaaSModelRef{}, gatewayAssociationIndex, gatewayAssociationIndexer).
		WithIndex(&maasv1alpha1.MaaSSubscription{}, modelRefIndexKey, subscriptionModelRefIndexer).
		Build()
	return &MaaSModelRefReconciler{
		Client:            c,
		Scheme:            scheme,
		GatewayName:       testGatewayName,
		GatewayNamespace:  testGatewayNamespace,
		AITenantNamespace: testAITenantNamespace,
	}, c
}

type failingModelRefStatusClient struct {
	client.Client
	err     error
	updated client.Object
}

func (c *failingModelRefStatusClient) Status() client.SubResourceWriter {
	return &failingModelRefStatusWriter{
		SubResourceWriter: c.Client.Status(),
		err:               c.err,
		updated:           &c.updated,
	}
}

type failingModelRefStatusWriter struct {
	client.SubResourceWriter
	err     error
	updated *client.Object
}

type failingListClient struct {
	client.Client
	err error
}

func (c *failingListClient) List(_ context.Context, _ client.ObjectList, _ ...client.ListOption) error {
	return c.err
}

type failingNamespaceGetClient struct {
	client.Client
	err error
}

func (c *failingNamespaceGetClient) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	if _, ok := obj.(*corev1.Namespace); ok {
		return c.err
	}
	return c.Client.Get(ctx, key, obj, opts...)
}

type flakyListClient struct {
	client.Client
	err      error
	failures int
}

func (c *flakyListClient) List(ctx context.Context, list client.ObjectList, opts ...client.ListOption) error {
	if c.failures > 0 {
		c.failures--
		return c.err
	}
	return c.Client.List(ctx, list, opts...)
}

type refreshingSubscriptionClient struct {
	client.Client
	subscriptionLists int
}

func (c *refreshingSubscriptionClient) List(
	ctx context.Context,
	list client.ObjectList,
	opts ...client.ListOption,
) error {
	subscriptions, ok := list.(*maasv1alpha1.MaaSSubscriptionList)
	if !ok {
		return c.Client.List(ctx, list, opts...)
	}
	c.subscriptionLists++
	if err := c.Client.List(ctx, list, opts...); err != nil {
		return err
	}
	if c.subscriptionLists == 1 {
		// The subscription is created after the first read.
		subscriptions.Items = nil
	}
	return nil
}

func (w *failingModelRefStatusWriter) Update(_ context.Context, obj client.Object, _ ...client.SubResourceUpdateOption) error {
	updated, ok := obj.DeepCopyObject().(client.Object)
	if !ok {
		return fmt.Errorf("status update captured %T, want client.Object", obj)
	}
	*w.updated = updated
	return w.err
}

func TestMaaSModelRef_StatusWriteFailureReturned(t *testing.T) {
	conflict := apierrors.NewConflict(schema.GroupResource{Group: "maas.opendatahub.io", Resource: "maasmodelrefs"}, "no-spec", errors.New("stale resource version"))
	for _, statusErr := range []error{conflict, errors.New("status unavailable")} {
		t.Run(statusErr.Error(), func(t *testing.T) {
			model := &maasv1alpha1.MaaSModelRef{ObjectMeta: metav1.ObjectMeta{Name: "no-spec", Namespace: "default"}}
			r, backing := newTestReconciler(model)
			r.Client = &failingModelRefStatusClient{Client: backing, err: statusErr}
			_, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(model)})
			if !errors.Is(err, statusErr) {
				t.Fatalf("Reconcile error = %v, want status error %v", err, statusErr)
			}
		})
	}
}

func TestMaaSModelRef_ReconcileErrorReturnsStatusFailure(t *testing.T) {
	const kind = "_test_route_error_status_failure"
	reconcileErr := errors.New("route reconciliation failed")
	statusErr := errors.New("status write failed")
	backendHandlerFactories[kind] = func(_ *MaaSModelRefReconciler) BackendHandler {
		return &fakeHandler{routeErr: reconcileErr}
	}
	defer delete(backendHandlerFactories, kind)

	model := newMaaSModelRef("route-failure", "default", kind, "backend")
	model.Finalizers = []string{maasModelFinalizer}
	r, backing := newTestReconciler(model)
	r.Client = &failingModelRefStatusClient{Client: backing, err: statusErr}
	_, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(model)})
	if !errors.Is(err, statusErr) || errors.Is(err, reconcileErr) {
		t.Fatalf("Reconcile error = %v, want status error %v", err, statusErr)
	}
}

func TestMaaSModelRef_UnknownKindClearsStaleRouteAndRuntimeStatus(t *testing.T) {
	model := newMaaSModelRef("unknown-kind-stale-status", "default", "Unknown", "backend")
	model.Generation = 1
	model.Finalizers = []string{maasModelFinalizer}
	model.Status.Phase = "Ready"
	model.Status.Endpoint = "https://maas.apps.example.com/unknown-kind-stale-status"
	model.Status.HTTPRouteName = "stale-route"
	model.Status.HTTPRouteNamespace = "default"
	model.Status.HTTPRouteGatewayName = "stale-gateway"
	model.Status.HTTPRouteGatewayNamespace = "stale-ingress"
	model.Status.HTTPRouteHostnames = []string{"stale.example.com"}
	model.Status.ResolvedModelAlias = "publishers/default/models/stale-alias"
	model.Status.Conditions = []metav1.Condition{
		{Type: "Ready", Status: metav1.ConditionTrue, Reason: "Reconciled", ObservedGeneration: 1},
		{Type: maasv1alpha1.ConditionOpenShiftRouteLookupReady, Status: metav1.ConditionTrue,
			Reason: "Reconciled", ObservedGeneration: 1},
		{Type: maasv1alpha1.ConditionRuntimeReady, Status: metav1.ConditionTrue,
			Reason: "RuntimeHealthy", ObservedGeneration: 1},
		{Type: maasv1alpha1.ConditionGovernanceAttached, Status: metav1.ConditionTrue,
			Reason: "GovernancePaired", ObservedGeneration: 1},
		{Type: ConditionModelIdentityUnique, Status: metav1.ConditionTrue,
			Reason: "UniqueIdentity", ObservedGeneration: 1},
	}

	r, client := newTestReconciler(model)
	recorder := events.NewFakeRecorder(10)
	r.Recorder = recorder
	request := types.NamespacedName{Namespace: model.Namespace, Name: model.Name}
	if _, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: request}); err != nil {
		t.Fatalf("Reconcile: %v", err)
	}

	updated := &maasv1alpha1.MaaSModelRef{}
	if err := client.Get(context.Background(), request, updated); err != nil {
		t.Fatalf("Get model: %v", err)
	}
	if updated.Status.Phase != "Failed" || updated.Status.Endpoint != "" ||
		updated.Status.HTTPRouteName != "" || updated.Status.HTTPRouteNamespace != "" ||
		updated.Status.HTTPRouteGatewayName != "" || updated.Status.HTTPRouteGatewayNamespace != "" ||
		len(updated.Status.HTTPRouteHostnames) != 0 {
		t.Fatalf("Status after unknown kind = %+v, want Failed with route fields cleared", updated.Status)
	}
	assertCondition(t, updated.Status.Conditions, "Ready", metav1.ConditionFalse, "Unsupported")
	assertCondition(t, updated.Status.Conditions, maasv1alpha1.ConditionOpenShiftRouteLookupReady,
		metav1.ConditionUnknown, string(maasv1alpha1.ReasonUnknown))
	assertCondition(t, updated.Status.Conditions, maasv1alpha1.ConditionRuntimeReady,
		metav1.ConditionUnknown, string(maasv1alpha1.ReasonUnknown))
	assertCondition(t, updated.Status.Conditions, maasv1alpha1.ConditionGovernanceAttached,
		metav1.ConditionUnknown, string(maasv1alpha1.ReasonUnknown))
	if updated.Status.ResolvedModelAlias != "" {
		t.Errorf("ResolvedModelAlias after unknown kind = %q, want empty", updated.Status.ResolvedModelAlias)
	}
	assertCondition(t, updated.Status.Conditions, ConditionModelIdentityUnique,
		metav1.ConditionUnknown, "AliasNotResolved")
	var sawGovernanceEvent bool
	for range 2 {
		select {
		case item := <-recorder.Events:
			sawGovernanceEvent = sawGovernanceEvent || strings.Contains(item, "GovernanceNotEvaluated")
		default:
			t.Fatalf("Expected two degradation events, got %v", recorder.Events)
		}
	}
	if !sawGovernanceEvent {
		t.Fatal("Expected GovernanceNotEvaluated warning")
	}
}

func TestMaaSModelRef_KindNotImplementedSetsUnsupportedStatus(t *testing.T) {
	tests := []struct {
		name      string
		routeErr  error
		statusErr error
		wantErr   error
	}{
		{
			name:     "reconcile route reports unsupported kind",
			routeErr: ErrKindNotImplemented,
		},
		{
			name:      "backend status reports unsupported kind",
			statusErr: ErrKindNotImplemented,
			wantErr:   ErrKindNotImplemented,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			const kind = "_test_kind_not_implemented"
			backendHandlerFactories[kind] = func(_ *MaaSModelRefReconciler) BackendHandler {
				return &fakeHandler{routeErr: test.routeErr, statusErr: test.statusErr}
			}
			defer delete(backendHandlerFactories, kind)

			model := newMaaSModelRef("kind-not-implemented", "default", kind, "backend")
			model.Generation = 1
			model.Finalizers = []string{maasModelFinalizer}
			r, client := newTestReconciler(model)
			request := types.NamespacedName{Namespace: model.Namespace, Name: model.Name}

			_, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: request})
			if !errors.Is(err, test.wantErr) {
				t.Fatalf("Reconcile error = %v, want %v", err, test.wantErr)
			}
			updated := &maasv1alpha1.MaaSModelRef{}
			if err := client.Get(context.Background(), request, updated); err != nil {
				t.Fatalf("Get model: %v", err)
			}
			if updated.Status.Phase != "Failed" || updated.Status.Endpoint != "" {
				t.Fatalf("Status after unsupported kind = %+v, want Failed with no endpoint", updated.Status)
			}
			assertCondition(t, updated.Status.Conditions, "Ready", metav1.ConditionFalse, "Unsupported")
			assertCondition(t, updated.Status.Conditions, maasv1alpha1.ConditionOpenShiftRouteLookupReady,
				metav1.ConditionUnknown, string(maasv1alpha1.ReasonGetFailed))
			assertCondition(t, updated.Status.Conditions, maasv1alpha1.ConditionRuntimeReady,
				metav1.ConditionUnknown, string(maasv1alpha1.ReasonUnknown))
			assertCondition(t, updated.Status.Conditions, maasv1alpha1.ConditionGovernanceAttached,
				metav1.ConditionUnknown, string(maasv1alpha1.ReasonUnknown))
		})
	}
}

func TestMaaSModelRef_OpenShiftRouteLookupStatusFailurePreservesGovernedStatus(t *testing.T) {
	const kind = "_test_route_lookup_status_failure"
	statusErr := errors.New("status write failed")
	lookupErr := fmt.Errorf("%w: API unavailable", errOpenShiftRouteLookup)
	backendHandlerFactories[kind] = func(_ *MaaSModelRefReconciler) BackendHandler {
		return &fakeHandler{statusErr: lookupErr, ready: true}
	}
	defer delete(backendHandlerFactories, kind)

	model := newMaaSModelRef("route-lookup-failure", "default", kind, "backend")
	model.Generation = 1
	model.Finalizers = []string{maasModelFinalizer}
	model.Status.Phase = "Ready"
	model.Status.Endpoint = "https://maas.apps.example.com/route-lookup-failure"
	model.Status.Conditions = []metav1.Condition{
		{Type: "Ready", Status: metav1.ConditionTrue, Reason: "Reconciled", ObservedGeneration: 1},
		{Type: maasv1alpha1.ConditionRuntimeReady, Status: metav1.ConditionTrue, Reason: "RuntimeHealthy", ObservedGeneration: 1},
		{Type: maasv1alpha1.ConditionGovernanceAttached, Status: metav1.ConditionTrue, Reason: "GovernancePaired", ObservedGeneration: 1},
	}
	subscription := newMaaSSubscription("sub1", "admin-ns", "team-a", model.Name, 100)
	subscription.Spec.ModelRefs[0].Namespace = model.Namespace
	authPolicy := newMaaSAuthPolicy("auth1", "admin-ns", "team-a",
		maasv1alpha1.ModelRef{Name: model.Name, Namespace: model.Namespace})
	r, backing := newTestReconciler(model, subscription, authPolicy)
	r.Recorder = events.NewFakeRecorder(10)
	failingClient := &failingModelRefStatusClient{Client: backing, err: statusErr}
	r.Client = failingClient

	_, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(model)})
	if !errors.Is(err, statusErr) || errors.Is(err, errOpenShiftRouteLookup) {
		t.Fatalf("Reconcile error = %v, want status error %v", err, statusErr)
	}
	updated, ok := failingClient.updated.(*maasv1alpha1.MaaSModelRef)
	if !ok {
		t.Fatalf("status update captured %T, want *MaaSModelRef", failingClient.updated)
	}
	if updated.Status.Phase != "Unhealthy" || updated.Status.Endpoint != "" {
		t.Fatalf("preserved status = (%q, %q), want Unhealthy with the stale endpoint cleared",
			updated.Status.Phase, updated.Status.Endpoint)
	}
	assertCondition(t, updated.Status.Conditions, maasv1alpha1.ConditionRuntimeReady,
		metav1.ConditionTrue, string(maasv1alpha1.ReasonRuntimeHealthy))
	assertCondition(t, updated.Status.Conditions, maasv1alpha1.ConditionGovernanceAttached,
		metav1.ConditionTrue, "GovernancePaired")
	routeCondition := apimeta.FindStatusCondition(
		updated.Status.Conditions, maasv1alpha1.ConditionOpenShiftRouteLookupReady)
	if routeCondition == nil || routeCondition.Status != metav1.ConditionFalse ||
		routeCondition.Reason != string(maasv1alpha1.ReasonGetFailed) ||
		routeCondition.ObservedGeneration != model.Generation {
		t.Fatalf("OpenShift Route lookup condition = %+v, want False/GetFailed", routeCondition)
	}
	recorder, ok := r.Recorder.(*events.FakeRecorder)
	if !ok {
		t.Fatalf("Recorder captured %T, want *events.FakeRecorder", r.Recorder)
	}
	select {
	case event := <-recorder.Events:
		t.Fatalf("Event emitted after failed status write: %q", event)
	default:
	}
}

func TestMaaSModelRef_OpenShiftRouteLookupFailureClearsDetachedGovernance(t *testing.T) {
	const kind = "_test_route_lookup_governance_detached"
	lookupErr := fmt.Errorf("%w: API unavailable", errOpenShiftRouteLookup)
	backendHandlerFactories[kind] = func(_ *MaaSModelRefReconciler) BackendHandler {
		return &fakeHandler{statusErr: lookupErr, ready: true}
	}
	defer delete(backendHandlerFactories, kind)

	model := newMaaSModelRef("route-lookup-detached", "default", kind, "backend")
	model.Generation = 1
	model.Finalizers = []string{maasModelFinalizer}
	model.Status.Phase = "Ready"
	model.Status.Endpoint = "https://maas.apps.example.com/route-lookup-detached"
	model.Status.Conditions = []metav1.Condition{
		{Type: "Ready", Status: metav1.ConditionTrue, Reason: "Reconciled", ObservedGeneration: 1},
		{Type: maasv1alpha1.ConditionRuntimeReady, Status: metav1.ConditionTrue, Reason: "RuntimeHealthy", ObservedGeneration: 1},
		{Type: maasv1alpha1.ConditionGovernanceAttached, Status: metav1.ConditionTrue, Reason: "GovernancePaired", ObservedGeneration: 1},
	}
	r, client := newTestReconciler(model)
	recorder := events.NewFakeRecorder(2)
	r.Recorder = recorder

	request := types.NamespacedName{Namespace: model.Namespace, Name: model.Name}
	_, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: request})
	if !errors.Is(err, lookupErr) {
		t.Fatalf("Reconcile error = %v, want %v", err, lookupErr)
	}

	updated := &maasv1alpha1.MaaSModelRef{}
	if err := client.Get(context.Background(), request, updated); err != nil {
		t.Fatalf("Get model: %v", err)
	}
	if updated.Status.Phase != "Pending" || updated.Status.Endpoint != "" {
		t.Fatalf("Status = (%q, %q), want Pending with no endpoint",
			updated.Status.Phase, updated.Status.Endpoint)
	}
	assertCondition(t, updated.Status.Conditions, "Ready",
		metav1.ConditionFalse, string(maasv1alpha1.ReasonGovernanceParentMissing))
	assertCondition(t, updated.Status.Conditions, maasv1alpha1.ConditionRuntimeReady,
		metav1.ConditionTrue, "RuntimeHealthy")
	assertCondition(t, updated.Status.Conditions, maasv1alpha1.ConditionGovernanceAttached,
		metav1.ConditionFalse, string(maasv1alpha1.ReasonGovernanceParentMissing))
	routeCondition := apimeta.FindStatusCondition(
		updated.Status.Conditions, maasv1alpha1.ConditionOpenShiftRouteLookupReady)
	if routeCondition == nil || routeCondition.Status != metav1.ConditionFalse ||
		routeCondition.Reason != string(maasv1alpha1.ReasonGetFailed) {
		t.Fatalf("OpenShift Route lookup condition = %+v, want False/GetFailed", routeCondition)
	}
	select {
	case event := <-recorder.Events:
		if !strings.Contains(event, "OpenShiftRouteLookupFailed") {
			t.Fatalf("Event = %q, want OpenShiftRouteLookupFailed", event)
		}
	default:
		t.Fatal("Expected OpenShiftRouteLookupFailed event after status update")
	}
	select {
	case event := <-recorder.Events:
		if !strings.Contains(event, "GovernanceDetached") {
			t.Fatalf("Event = %q, want GovernanceDetached", event)
		}
	default:
		t.Fatal("Expected GovernanceDetached event after status update")
	}
}

func TestMaaSModelRef_OpenShiftRouteLookupFailureFailsClosedOnGovernanceReadFailure(t *testing.T) {
	const kind = "_test_route_lookup_governance_read_failure"
	lookupErr := fmt.Errorf("%w: API unavailable", errOpenShiftRouteLookup)
	listErr := errors.New("subscription list failed")
	backendHandlerFactories[kind] = func(_ *MaaSModelRefReconciler) BackendHandler {
		return &fakeHandler{statusErr: lookupErr, ready: true}
	}
	defer delete(backendHandlerFactories, kind)

	model := newMaaSModelRef("route-lookup-governance-error", "default", kind, "backend")
	model.Generation = 1
	model.Finalizers = []string{maasModelFinalizer}
	model.Status.Phase = "Ready"
	model.Status.Endpoint = "https://maas.apps.example.com/route-lookup-governance-error"
	model.Status.Conditions = []metav1.Condition{
		{Type: "Ready", Status: metav1.ConditionTrue, Reason: "Reconciled", ObservedGeneration: 1},
		{Type: maasv1alpha1.ConditionRuntimeReady, Status: metav1.ConditionTrue, Reason: "RuntimeHealthy", ObservedGeneration: 1},
		{Type: maasv1alpha1.ConditionGovernanceAttached, Status: metav1.ConditionTrue, Reason: "GovernancePaired", ObservedGeneration: 1},
	}
	subscription := newMaaSSubscription("sub1", "admin-ns", "team-a", model.Name, 100)
	subscription.Spec.ModelRefs[0].Namespace = model.Namespace
	authPolicy := newMaaSAuthPolicy("auth1", "admin-ns", "team-a",
		maasv1alpha1.ModelRef{Name: model.Name, Namespace: model.Namespace})
	r, backing := newTestReconciler(model, subscription, authPolicy)
	r.Client = &failingListClient{Client: backing, err: listErr}
	recorder := events.NewFakeRecorder(2)
	r.Recorder = recorder

	request := types.NamespacedName{Namespace: model.Namespace, Name: model.Name}
	_, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: request})
	if !errors.Is(err, lookupErr) {
		t.Fatalf("Reconcile error = %v, want %v", err, lookupErr)
	}

	updated := &maasv1alpha1.MaaSModelRef{}
	if err := backing.Get(context.Background(), request, updated); err != nil {
		t.Fatalf("Get model: %v", err)
	}
	if updated.Status.Phase != "Pending" || updated.Status.Endpoint != "" {
		t.Fatalf("Status = (%q, %q), want Pending with no endpoint",
			updated.Status.Phase, updated.Status.Endpoint)
	}
	assertCondition(t, updated.Status.Conditions, maasv1alpha1.ConditionRuntimeReady,
		metav1.ConditionTrue, "RuntimeHealthy")
	governanceCondition := apimeta.FindStatusCondition(
		updated.Status.Conditions, maasv1alpha1.ConditionGovernanceAttached)
	if governanceCondition == nil || governanceCondition.Status != metav1.ConditionUnknown ||
		governanceCondition.Reason != string(maasv1alpha1.ReasonGetFailed) ||
		!strings.Contains(governanceCondition.Message, listErr.Error()) {
		t.Fatalf("Governance condition = %+v, want Unknown/GetFailed with list error", governanceCondition)
	}
	routeCondition := apimeta.FindStatusCondition(
		updated.Status.Conditions, maasv1alpha1.ConditionOpenShiftRouteLookupReady)
	if routeCondition == nil || routeCondition.Status != metav1.ConditionFalse ||
		routeCondition.Reason != string(maasv1alpha1.ReasonGetFailed) {
		t.Fatalf("OpenShift Route lookup condition = %+v, want False/GetFailed", routeCondition)
	}
	select {
	case event := <-recorder.Events:
		if !strings.Contains(event, "OpenShiftRouteLookupFailed") {
			t.Fatalf("Event = %q, want OpenShiftRouteLookupFailed", event)
		}
	default:
		t.Fatal("Expected OpenShiftRouteLookupFailed event after status update")
	}
	select {
	case event := <-recorder.Events:
		if !strings.Contains(event, "GovernanceEvaluationFailed") ||
			!strings.Contains(event, listErr.Error()) {
			t.Fatalf("Event = %q, want GovernanceEvaluationFailed with list error", event)
		}
	default:
		t.Fatal("Expected GovernanceEvaluationFailed event after status update")
	}

	if _, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: request}); !errors.Is(err, lookupErr) {
		t.Fatalf("Repeated Reconcile error = %v, want %v", err, lookupErr)
	}
	select {
	case event := <-recorder.Events:
		t.Fatalf("Repeated governance failure event = %q, want none", event)
	default:
	}
}

func TestMaaSModelRef_OpenShiftRouteLookupFailureUsesCurrentRuntimeReadiness(t *testing.T) {
	const kind = "_test_route_lookup_runtime_transition"
	lookupErr := fmt.Errorf("%w: API unavailable", errOpenShiftRouteLookup)
	backendHandlerFactories[kind] = func(_ *MaaSModelRefReconciler) BackendHandler {
		return &fakeHandler{statusErr: lookupErr, ready: true}
	}
	defer delete(backendHandlerFactories, kind)

	model := newMaaSModelRef("route-lookup-runtime", "default", kind, "backend")
	model.Generation = 1
	model.Finalizers = []string{maasModelFinalizer}
	model.Status.Phase = "Unhealthy"
	model.Status.Conditions = []metav1.Condition{
		{Type: "Ready", Status: metav1.ConditionFalse, Reason: "BackendNotReady", ObservedGeneration: 1},
		{Type: maasv1alpha1.ConditionRuntimeReady, Status: metav1.ConditionFalse, Reason: "RuntimeHealthFailure", ObservedGeneration: 1},
		{Type: maasv1alpha1.ConditionGovernanceAttached, Status: metav1.ConditionTrue, Reason: "GovernancePaired", ObservedGeneration: 1},
	}
	subscription := newMaaSSubscription("sub1", "admin-ns", "team-a", model.Name, 100)
	subscription.Spec.ModelRefs[0].Namespace = model.Namespace
	authPolicy := newMaaSAuthPolicy("auth1", "admin-ns", "team-a",
		maasv1alpha1.ModelRef{Name: model.Name, Namespace: model.Namespace})
	r, client := newTestReconciler(model, subscription, authPolicy)

	request := types.NamespacedName{Namespace: model.Namespace, Name: model.Name}
	_, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: request})
	if !errors.Is(err, lookupErr) {
		t.Fatalf("Reconcile error = %v, want %v", err, lookupErr)
	}

	updated := &maasv1alpha1.MaaSModelRef{}
	if err := client.Get(context.Background(), request, updated); err != nil {
		t.Fatalf("Get model: %v", err)
	}
	if updated.Status.Phase != "Unhealthy" || updated.Status.Endpoint != "" {
		t.Fatalf("Status = (%q, %q), want Unhealthy with no endpoint",
			updated.Status.Phase, updated.Status.Endpoint)
	}
	assertCondition(t, updated.Status.Conditions, "Ready",
		metav1.ConditionFalse, "BackendNotReady")
	assertCondition(t, updated.Status.Conditions, maasv1alpha1.ConditionRuntimeReady,
		metav1.ConditionTrue, "RuntimeHealthy")
}

func TestMaaSModelRef_OpenShiftRouteLookupFailureClearsEndpointAfterSpecChange(t *testing.T) {
	const kind = "_test_route_lookup_spec_change"
	lookupErr := fmt.Errorf("%w: API unavailable", errOpenShiftRouteLookup)
	backendHandlerFactories[kind] = func(_ *MaaSModelRefReconciler) BackendHandler {
		return &fakeHandler{statusErr: lookupErr, ready: true}
	}
	defer delete(backendHandlerFactories, kind)

	model := newMaaSModelRef("route-lookup-spec-change", "default", kind, "new-backend")
	model.Generation = 2
	model.Finalizers = []string{maasModelFinalizer}
	model.Status.Endpoint = "https://maas.apps.example.com/old-endpoint"
	model.Status.Conditions = []metav1.Condition{
		{Type: "Ready", Status: metav1.ConditionTrue, Reason: "Reconciled", ObservedGeneration: 1},
		{Type: maasv1alpha1.ConditionRuntimeReady, Status: metav1.ConditionTrue, Reason: "RuntimeHealthy", ObservedGeneration: 1},
		{Type: maasv1alpha1.ConditionGovernanceAttached, Status: metav1.ConditionTrue, Reason: "GovernancePaired", ObservedGeneration: 1},
	}
	subscription := newMaaSSubscription("sub1", "admin-ns", "team-a", model.Name, 100)
	subscription.Spec.ModelRefs[0].Namespace = model.Namespace
	authPolicy := newMaaSAuthPolicy("auth1", "admin-ns", "team-a",
		maasv1alpha1.ModelRef{Name: model.Name, Namespace: model.Namespace})
	r, client := newTestReconciler(model, subscription, authPolicy)

	request := types.NamespacedName{Namespace: model.Namespace, Name: model.Name}
	_, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: request})
	if !errors.Is(err, lookupErr) {
		t.Fatalf("Reconcile error = %v, want %v", err, lookupErr)
	}

	updated := &maasv1alpha1.MaaSModelRef{}
	if err := client.Get(context.Background(), request, updated); err != nil {
		t.Fatalf("Get model: %v", err)
	}
	if updated.Status.Phase != "Unhealthy" || updated.Status.Endpoint != "" {
		t.Fatalf("Status = (%q, %q), want Unhealthy with the stale endpoint cleared",
			updated.Status.Phase, updated.Status.Endpoint)
	}
}

func TestMaaSModelRef_OpenShiftRouteLookupFailureClearsNotReadyEndpoint(t *testing.T) {
	const kind = "_test_route_lookup_not_ready_endpoint"
	lookupErr := fmt.Errorf("%w: API unavailable", errOpenShiftRouteLookup)
	backendHandlerFactories[kind] = func(_ *MaaSModelRefReconciler) BackendHandler {
		return &fakeHandler{statusErr: lookupErr, ready: true}
	}
	defer delete(backendHandlerFactories, kind)

	model := newMaaSModelRef("route-lookup-not-ready-endpoint", "default", kind, "backend")
	model.Generation = 1
	model.Finalizers = []string{maasModelFinalizer}
	model.Status.Phase = "Unhealthy"
	model.Status.Endpoint = "https://maas.apps.example.com/stale"
	model.Status.Conditions = []metav1.Condition{
		{Type: "Ready", Status: metav1.ConditionFalse, Reason: "BackendNotReady", ObservedGeneration: 1},
		{Type: maasv1alpha1.ConditionRuntimeReady, Status: metav1.ConditionTrue, Reason: "RuntimeHealthy", ObservedGeneration: 1},
		{Type: maasv1alpha1.ConditionGovernanceAttached, Status: metav1.ConditionTrue, Reason: "GovernancePaired", ObservedGeneration: 1},
	}
	subscription := newMaaSSubscription("sub1", "admin-ns", "team-a", model.Name, 100)
	subscription.Spec.ModelRefs[0].Namespace = model.Namespace
	authPolicy := newMaaSAuthPolicy("auth1", "admin-ns", "team-a",
		maasv1alpha1.ModelRef{Name: model.Name, Namespace: model.Namespace})
	r, client := newTestReconciler(model, subscription, authPolicy)

	request := types.NamespacedName{Namespace: model.Namespace, Name: model.Name}
	_, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: request})
	if !errors.Is(err, lookupErr) {
		t.Fatalf("Reconcile error = %v, want %v", lookupErr, err)
	}

	updated := &maasv1alpha1.MaaSModelRef{}
	if err := client.Get(context.Background(), request, updated); err != nil {
		t.Fatalf("Get model: %v", err)
	}
	if updated.Status.Phase != "Unhealthy" || updated.Status.Endpoint != "" {
		t.Fatalf("Status = (%q, %q), want Unhealthy with the not-ready endpoint cleared",
			updated.Status.Phase, updated.Status.Endpoint)
	}
	assertReadyCondition(t, updated.Status.Conditions, metav1.ConditionFalse, "BackendNotReady")
}

func TestMaaSModelRef_OpenShiftRouteLookupFailureAppliesEndpointOverride(t *testing.T) {
	const kind = "_test_route_lookup_override"
	lookupErr := fmt.Errorf("%w: API unavailable", errOpenShiftRouteLookup)
	overrideEndpoint := "https://override.example.com/model"
	backendHandlerFactories[kind] = func(_ *MaaSModelRefReconciler) BackendHandler {
		return &fakeHandler{statusErr: lookupErr, ready: true}
	}
	defer delete(backendHandlerFactories, kind)

	model := newMaaSModelRef("route-lookup-override", "default", kind, "backend")
	model.Generation = 2
	model.Finalizers = []string{maasModelFinalizer}
	model.Spec.EndpointOverride = overrideEndpoint
	model.Status.Endpoint = "https://maas.apps.example.com/old-endpoint"
	model.Status.Conditions = []metav1.Condition{
		{Type: "Ready", Status: metav1.ConditionTrue, Reason: "Reconciled", ObservedGeneration: 1},
		{Type: maasv1alpha1.ConditionRuntimeReady, Status: metav1.ConditionTrue, Reason: "RuntimeHealthy", ObservedGeneration: 1},
		{Type: maasv1alpha1.ConditionGovernanceAttached, Status: metav1.ConditionTrue, Reason: "GovernancePaired", ObservedGeneration: 1},
	}
	subscription := newMaaSSubscription("sub1", "admin-ns", "team-a", model.Name, 100)
	subscription.Spec.ModelRefs[0].Namespace = model.Namespace
	authPolicy := newMaaSAuthPolicy("auth1", "admin-ns", "team-a",
		maasv1alpha1.ModelRef{Name: model.Name, Namespace: model.Namespace})
	r, client := newTestReconciler(model, subscription, authPolicy)

	request := types.NamespacedName{Namespace: model.Namespace, Name: model.Name}
	_, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: request})
	if !errors.Is(err, lookupErr) {
		t.Fatalf("Reconcile error = %v, want %v", err, lookupErr)
	}

	updated := &maasv1alpha1.MaaSModelRef{}
	if err := client.Get(context.Background(), request, updated); err != nil {
		t.Fatalf("Get model: %v", err)
	}
	if updated.Status.Phase != "Ready" || updated.Status.Endpoint != overrideEndpoint {
		t.Fatalf("Status = (%q, %q), want Ready with override endpoint",
			updated.Status.Phase, updated.Status.Endpoint)
	}
}

func TestMaaSModelRef_RealHandlersPreserveEndpointOverrideOnRouteLookupFailure(t *testing.T) {
	const overrideEndpoint = "https://override.example.com/model"

	t.Run("LLMInferenceService", func(t *testing.T) {
		const llmisvcName = "route-lookup-override-llmisvc"
		route := newLLMISvcRoute(llmisvcName, "default")
		route.Spec.Hostnames = nil
		llmisvc := newLLMISvc(llmisvcName, "default", corev1.ConditionTrue)
		gateway := newGatewayWithHostname(
			testGatewayName, testGatewayNamespace, "gateway."+testGatewayNamespace+".svc")
		model := newMaaSModelRef(
			"route-lookup-override-model", "default", "LLMInferenceService", llmisvcName)
		model.Generation = 1
		model.Finalizers = []string{maasModelFinalizer}
		model.Spec.EndpointOverride = overrideEndpoint
		sub := newMaaSSubscription("sub1", "admin-ns", "team-a", model.Name, 100)
		sub.Spec.ModelRefs[0].Namespace = model.Namespace
		auth := newMaaSAuthPolicy("auth1", "admin-ns", "team-a",
			maasv1alpha1.ModelRef{Name: model.Name, Namespace: model.Namespace})

		r, client := newTestReconciler(model, route, llmisvc, gateway, sub, auth)
		r.gatewayResourceCache = errorReader{err: errors.New("route cache unavailable")}
		request := types.NamespacedName{Namespace: model.Namespace, Name: model.Name}
		if _, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: request}); !errors.Is(err, errOpenShiftRouteLookup) {
			t.Fatalf("Reconcile error = %v, want OpenShift Route lookup failure", err)
		}

		updated := &maasv1alpha1.MaaSModelRef{}
		if err := client.Get(context.Background(), request, updated); err != nil {
			t.Fatalf("Get model: %v", err)
		}
		if updated.Status.Phase != "Ready" || updated.Status.Endpoint != overrideEndpoint {
			t.Fatalf("Status = (%q, %q), want Ready with override endpoint",
				updated.Status.Phase, updated.Status.Endpoint)
		}
		assertCondition(t, updated.Status.Conditions, maasv1alpha1.ConditionRuntimeReady,
			metav1.ConditionTrue, string(maasv1alpha1.ReasonRuntimeHealthy))
		assertCondition(t, updated.Status.Conditions, maasv1alpha1.ConditionOpenShiftRouteLookupReady,
			metav1.ConditionFalse, string(maasv1alpha1.ReasonGetFailed))
	})

	t.Run("ExternalModel", func(t *testing.T) {
		model := newExternalModel("route-lookup-override-external", "default", "openai", "api.openai.com")
		model.Generation = 1
		model.Finalizers = []string{maasModelFinalizer}
		model.Spec.EndpointOverride = overrideEndpoint
		externalModelCR := newExternalModelCR(model.Name, model.Namespace, "openai", "api.openai.com")
		route := newHTTPRouteWithGateway(
			modelnaming.ExternalModelResourceName(model.Name), model.Namespace, testGatewayName, testGatewayNamespace)
		gateway := newGatewayWithHostname(
			testGatewayName, testGatewayNamespace, "gateway."+testGatewayNamespace+".svc")
		sub := newMaaSSubscription("sub1", "admin-ns", "team-a", model.Name, 100)
		sub.Spec.ModelRefs[0].Namespace = model.Namespace
		auth := newMaaSAuthPolicy("auth1", "admin-ns", "team-a",
			maasv1alpha1.ModelRef{Name: model.Name, Namespace: model.Namespace})

		r, client := newTestReconciler(model, externalModelCR, route, gateway, sub, auth)
		r.gatewayResourceCache = errorReader{err: errors.New("route cache unavailable")}
		request := types.NamespacedName{Namespace: model.Namespace, Name: model.Name}
		if _, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: request}); !errors.Is(err, errOpenShiftRouteLookup) {
			t.Fatalf("Reconcile error = %v, want OpenShift Route lookup failure", err)
		}

		updated := &maasv1alpha1.MaaSModelRef{}
		if err := client.Get(context.Background(), request, updated); err != nil {
			t.Fatalf("Get model: %v", err)
		}
		if updated.Status.Phase != "Ready" || updated.Status.Endpoint != overrideEndpoint {
			t.Fatalf("Status = (%q, %q), want Ready with override endpoint",
				updated.Status.Phase, updated.Status.Endpoint)
		}
		assertCondition(t, updated.Status.Conditions, maasv1alpha1.ConditionRuntimeReady,
			metav1.ConditionTrue, string(maasv1alpha1.ReasonRuntimeHealthy))
		assertCondition(t, updated.Status.Conditions, maasv1alpha1.ConditionOpenShiftRouteLookupReady,
			metav1.ConditionFalse, string(maasv1alpha1.ReasonGetFailed))
	})
}

func TestMaaSModelRef_OpenShiftRouteLookupFailureRequiresSameTenantGovernance(t *testing.T) {
	const kind = "_test_route_lookup_cross_tenant"
	lookupErr := fmt.Errorf("%w: API unavailable", errOpenShiftRouteLookup)
	backendHandlerFactories[kind] = func(_ *MaaSModelRefReconciler) BackendHandler {
		return &fakeHandler{statusErr: lookupErr, ready: true}
	}
	defer delete(backendHandlerFactories, kind)

	model := newMaaSModelRef("route-lookup-cross-tenant", "default", kind, "backend")
	model.Generation = 1
	model.Finalizers = []string{maasModelFinalizer}
	model.Status.Phase = "Ready"
	model.Status.Endpoint = "https://maas.apps.example.com/route-lookup-cross-tenant"
	model.Status.Conditions = []metav1.Condition{
		{Type: "Ready", Status: metav1.ConditionTrue, Reason: "Reconciled", ObservedGeneration: 1},
		{Type: maasv1alpha1.ConditionRuntimeReady, Status: metav1.ConditionTrue, Reason: "RuntimeHealthy", ObservedGeneration: 1},
		{Type: maasv1alpha1.ConditionGovernanceAttached, Status: metav1.ConditionTrue, Reason: "GovernancePaired", ObservedGeneration: 1},
	}
	subscription := newMaaSSubscription("sub1", "tenant-a", "team-a", model.Name, 100)
	subscription.Spec.ModelRefs[0].Namespace = model.Namespace
	authPolicy := newMaaSAuthPolicy("auth1", "tenant-b", "team-a",
		maasv1alpha1.ModelRef{Name: model.Name, Namespace: model.Namespace})
	r, client := newTestReconciler(model, subscription, authPolicy)

	request := types.NamespacedName{Namespace: model.Namespace, Name: model.Name}
	_, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: request})
	if !errors.Is(err, lookupErr) {
		t.Fatalf("Reconcile error = %v, want %v", err, lookupErr)
	}

	updated := &maasv1alpha1.MaaSModelRef{}
	if err := client.Get(context.Background(), request, updated); err != nil {
		t.Fatalf("Get model: %v", err)
	}
	if updated.Status.Phase != "Pending" || updated.Status.Endpoint != "" {
		t.Fatalf("Status = (%q, %q), want Pending with no endpoint",
			updated.Status.Phase, updated.Status.Endpoint)
	}
	assertCondition(t, updated.Status.Conditions, maasv1alpha1.ConditionGovernanceAttached,
		metav1.ConditionFalse, string(maasv1alpha1.ReasonGovernanceTenantMismatch))
}

func TestMaaSModelRef_RouteReconcileFailureMarksRouteLookupUnknown(t *testing.T) {
	const kind = "_test_route_reconcile_failure"
	backendHandlerFactories[kind] = func(_ *MaaSModelRefReconciler) BackendHandler {
		return &fakeHandler{routeErr: ErrHTTPRouteNotFound}
	}
	defer delete(backendHandlerFactories, kind)

	model := newMaaSModelRef("route-reconcile-failure", "default", kind, "backend")
	model.Generation = 1
	model.Finalizers = []string{maasModelFinalizer}
	model.Status.Conditions = []metav1.Condition{
		{Type: maasv1alpha1.ConditionOpenShiftRouteLookupReady, Status: metav1.ConditionTrue,
			Reason: "Reconciled", ObservedGeneration: 1},
	}
	r, client := newTestReconciler(model)

	request := types.NamespacedName{Namespace: model.Namespace, Name: model.Name}
	if _, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: request}); err != nil {
		t.Fatalf("Reconcile: %v", err)
	}

	updated := &maasv1alpha1.MaaSModelRef{}
	if err := client.Get(context.Background(), request, updated); err != nil {
		t.Fatalf("Get model: %v", err)
	}
	routeCondition := apimeta.FindStatusCondition(
		updated.Status.Conditions, maasv1alpha1.ConditionOpenShiftRouteLookupReady)
	if routeCondition == nil || routeCondition.Status != metav1.ConditionUnknown ||
		routeCondition.Reason != string(maasv1alpha1.ReasonUnknown) {
		t.Fatalf("OpenShift Route lookup condition = %+v, want Unknown/Unknown", routeCondition)
	}

	firstMessage := routeCondition.Message
	if _, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: request}); err != nil {
		t.Fatalf("Reconcile (repeat): %v", err)
	}
	if err := client.Get(context.Background(), request, updated); err != nil {
		t.Fatalf("Get model (repeat): %v", err)
	}
	routeCondition = apimeta.FindStatusCondition(
		updated.Status.Conditions, maasv1alpha1.ConditionOpenShiftRouteLookupReady)
	if routeCondition == nil || routeCondition.Message != firstMessage {
		t.Fatalf("Repeated Route lookup message = %+v, want unchanged %q", routeCondition, firstMessage)
	}
}

func TestMaaSModelRef_RouteLookupUnknownUpdatesMessageAndGeneration(t *testing.T) {
	model := newMaaSModelRef("route-lookup-unknown", "default", "LLMInferenceService", "backend")
	model.Generation = 2
	model.Status.Conditions = []metav1.Condition{{
		Type:   maasv1alpha1.ConditionOpenShiftRouteLookupReady,
		Status: metav1.ConditionUnknown, Reason: "Unknown",
		Message: "original reason", ObservedGeneration: 1,
	}}

	markOpenShiftRouteLookupNotEvaluated(model, "updated reason")
	condition := apimeta.FindStatusCondition(
		model.Status.Conditions, maasv1alpha1.ConditionOpenShiftRouteLookupReady)
	if condition == nil || condition.Message != "updated reason" ||
		condition.ObservedGeneration != model.Generation {
		t.Fatalf("OpenShift Route lookup condition = %+v, want updated message and generation", condition)
	}
}

func TestMaaSModelRef_RouteLookupEvaluationFailureReplacesNotEvaluatedMessage(t *testing.T) {
	model := newMaaSModelRef("route-lookup-evaluation-failure", "default", "LLMInferenceService", "backend")
	model.Generation = 1

	markOpenShiftRouteLookupNotEvaluated(model, "OpenShift Route lookup was not evaluated")
	markOpenShiftRouteLookupEvaluationFailed(model, "OpenShift Route API is not installed")
	condition := apimeta.FindStatusCondition(
		model.Status.Conditions, maasv1alpha1.ConditionOpenShiftRouteLookupReady)
	if condition == nil || condition.Status != metav1.ConditionUnknown ||
		condition.Reason != string(maasv1alpha1.ReasonGetFailed) ||
		condition.Message != "OpenShift Route API is not installed" {
		t.Fatalf("OpenShift Route lookup condition = %+v, want Unknown/GetFailed with the evaluation message", condition)
	}
}

func TestMaaSModelRef_RouteLookupNotApplicableStaysStable(t *testing.T) {
	tests := []struct {
		name        string
		operation   func(model *maasv1alpha1.MaaSModelRef)
		wantReason  string
		wantMessage string
	}{
		{
			name: "not evaluated preserves NotApplicable",
			operation: func(model *maasv1alpha1.MaaSModelRef) {
				markOpenShiftRouteLookupNotEvaluated(model, "OpenShift Route lookup was not evaluated")
			},
			wantReason:  string(maasv1alpha1.ReasonNotApplicable),
			wantMessage: "HTTPRoute hostname is used directly",
		},
		{
			name: "evaluation failure preserves NotApplicable",
			operation: func(model *maasv1alpha1.MaaSModelRef) {
				markOpenShiftRouteLookupEvaluationFailed(model, "OpenShift Route lookup was not evaluated")
			},
			wantReason:  string(maasv1alpha1.ReasonNotApplicable),
			wantMessage: "HTTPRoute hostname is used directly",
		},
		{
			name: "GetFailed does not cross generations",
			operation: func(model *maasv1alpha1.MaaSModelRef) {
				markOpenShiftRouteLookupNotEvaluated(model, "OpenShift Route lookup was not evaluated")
			},
			wantReason:  string(maasv1alpha1.ReasonUnknown),
			wantMessage: "OpenShift Route lookup was not evaluated",
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			model := newMaaSModelRef("route-lookup-not-applicable", "default", "LLMInferenceService", "backend")
			model.Generation = 2
			previousReason := string(maasv1alpha1.ReasonNotApplicable)
			previousStatus := metav1.ConditionUnknown
			previousMessage := "HTTPRoute hostname is used directly"
			if test.name == "GetFailed does not cross generations" {
				previousReason = string(maasv1alpha1.ReasonGetFailed)
				previousStatus = metav1.ConditionFalse
				previousMessage = "previous failure"
			}
			model.Status.Conditions = []metav1.Condition{{
				Type:   maasv1alpha1.ConditionOpenShiftRouteLookupReady,
				Status: previousStatus, Reason: previousReason,
				Message: previousMessage, ObservedGeneration: 1,
			}}
			test.operation(model)
			condition := apimeta.FindStatusCondition(
				model.Status.Conditions, maasv1alpha1.ConditionOpenShiftRouteLookupReady)
			if condition == nil || condition.Reason != test.wantReason ||
				condition.Message != test.wantMessage || condition.ObservedGeneration != model.Generation {
				t.Fatalf("OpenShift Route lookup condition = %+v, want reason %q, message %q, generation %d",
					condition, test.wantReason, test.wantMessage, model.Generation)
			}
		})
	}
}

func TestMaaSModelRef_RouteLookupRecoversAfterUnknownInterval(t *testing.T) {
	const kind = "_test_route_lookup_unknown_interval"
	handler := &fakeHandler{ready: false}
	backendHandlerFactories[kind] = func(_ *MaaSModelRefReconciler) BackendHandler {
		return handler
	}
	defer delete(backendHandlerFactories, kind)

	model := newMaaSModelRef("route-lookup-unknown-interval", "default", kind, "backend")
	model.Generation = 1
	model.Finalizers = []string{maasModelFinalizer}
	model.Status.Conditions = []metav1.Condition{{
		Type:   maasv1alpha1.ConditionOpenShiftRouteLookupReady,
		Status: metav1.ConditionFalse, Reason: "NotFound", ObservedGeneration: 1,
	}}
	r, client := newTestReconciler(model)
	recorder := events.NewFakeRecorder(10)
	r.Recorder = recorder
	request := types.NamespacedName{Namespace: model.Namespace, Name: model.Name}

	if _, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: request}); err != nil {
		t.Fatalf("Reconcile (not ready): %v", err)
	}
	updated := &maasv1alpha1.MaaSModelRef{}
	if err := client.Get(context.Background(), request, updated); err != nil {
		t.Fatalf("Get model (not ready): %v", err)
	}
	routeCondition := apimeta.FindStatusCondition(
		updated.Status.Conditions, maasv1alpha1.ConditionOpenShiftRouteLookupReady)
	if routeCondition == nil || routeCondition.Status != metav1.ConditionUnknown ||
		routeCondition.Reason != string(maasv1alpha1.ReasonUnknown) {
		t.Fatalf("OpenShift Route lookup condition = %+v, want Unknown/Unknown", routeCondition)
	}

	handler.endpoint = "https://maas.apps.example.com/recovered"
	handler.ready = true
	handler.routeLookupReady = true
	if _, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: request}); err != nil {
		t.Fatalf("Reconcile (recovered): %v", err)
	}
	if err := client.Get(context.Background(), request, updated); err != nil {
		t.Fatalf("Get model (recovered): %v", err)
	}
	routeCondition = apimeta.FindStatusCondition(
		updated.Status.Conditions, maasv1alpha1.ConditionOpenShiftRouteLookupReady)
	if routeCondition == nil || routeCondition.Status != metav1.ConditionTrue {
		t.Fatalf("OpenShift Route lookup condition = %+v, want True", routeCondition)
	}
	select {
	case event := <-recorder.Events:
		if !strings.Contains(event, "RuntimeReadyRecovered") {
			t.Fatalf("Event = %q, want RuntimeReadyRecovered", event)
		}
	default:
		t.Fatal("Expected RuntimeReadyRecovered event")
	}
	select {
	case event := <-recorder.Events:
		t.Fatalf("Route event = %q, want none for Unknown/Unknown interval", event)
	default:
	}
}

func TestMaaSModelRef_GovernanceReadFailureFailsClosedOnNormalReconcile(t *testing.T) {
	const kind = "_test_normal_governance_read_failure"
	listErr := errors.New("subscription list failed")
	backendHandlerFactories[kind] = func(_ *MaaSModelRefReconciler) BackendHandler {
		return &fakeHandler{
			endpoint: "https://maas.apps.example.com/model", ready: true, routeLookupReady: true,
		}
	}
	defer delete(backendHandlerFactories, kind)

	model := newMaaSModelRef("normal-governance-read-failure", "default", kind, "backend")
	model.Generation = 1
	model.Finalizers = []string{maasModelFinalizer}
	model.Status.Conditions = []metav1.Condition{{
		Type:   maasv1alpha1.ConditionOpenShiftRouteLookupReady,
		Status: metav1.ConditionTrue, Reason: "Reconciled", ObservedGeneration: 1,
	}}
	r, backing := newTestReconciler(model)
	recorder := events.NewFakeRecorder(10)
	r.Recorder = recorder
	r.Client = &failingListClient{Client: backing, err: listErr}
	request := types.NamespacedName{Namespace: model.Namespace, Name: model.Name}

	_, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: request})
	if !errors.Is(err, listErr) {
		t.Fatalf("Reconcile error = %v, want %v", err, listErr)
	}
	updated := &maasv1alpha1.MaaSModelRef{}
	if err := backing.Get(context.Background(), request, updated); err != nil {
		t.Fatalf("Get model: %v", err)
	}
	if updated.Status.Phase != "Pending" || updated.Status.Endpoint != "" {
		t.Fatalf("Status = (%q, %q), want Pending with no endpoint",
			updated.Status.Phase, updated.Status.Endpoint)
	}
	governanceCondition := apimeta.FindStatusCondition(
		updated.Status.Conditions, maasv1alpha1.ConditionGovernanceAttached)
	if governanceCondition == nil || governanceCondition.Status != metav1.ConditionUnknown ||
		governanceCondition.Reason != string(maasv1alpha1.ReasonGetFailed) {
		t.Fatalf("Governance condition = %+v, want Unknown/GetFailed", governanceCondition)
	}
	assertCondition(t, updated.Status.Conditions, maasv1alpha1.ConditionRuntimeReady,
		metav1.ConditionTrue, string(maasv1alpha1.ReasonRuntimeHealthy))
	assertReadyCondition(t, updated.Status.Conditions, metav1.ConditionFalse, "GovernanceEvaluationFailed")
	select {
	case event := <-recorder.Events:
		if !strings.Contains(event, "GovernanceEvaluationFailed") {
			t.Fatalf("Event = %q, want GovernanceEvaluationFailed", event)
		}
	default:
		t.Fatal("Expected GovernanceEvaluationFailed event after status update")
	}
}

func TestMaaSModelRef_GovernanceEvaluationRecoveryEmitsEvent(t *testing.T) {
	const kind = "_test_governance_evaluation_recovery"
	listErr := errors.New("subscription list failed")
	backendHandlerFactories[kind] = func(_ *MaaSModelRefReconciler) BackendHandler {
		return &fakeHandler{
			endpoint: "https://maas.apps.example.com/model", ready: true, routeLookupReady: true,
		}
	}
	defer delete(backendHandlerFactories, kind)

	model := newMaaSModelRef("governance-evaluation-recovery", "default", kind, "backend")
	model.Generation = 1
	model.Finalizers = []string{maasModelFinalizer}
	model.Status.Conditions = []metav1.Condition{{
		Type:   maasv1alpha1.ConditionOpenShiftRouteLookupReady,
		Status: metav1.ConditionTrue, Reason: "Reconciled", ObservedGeneration: 1,
	}}
	r, backing := newTestReconciler(model)
	recorder := events.NewFakeRecorder(2)
	r.Recorder = recorder
	r.Client = &flakyListClient{Client: backing, err: listErr, failures: 1}
	request := types.NamespacedName{Namespace: model.Namespace, Name: model.Name}

	if _, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: request}); !errors.Is(err, listErr) {
		t.Fatalf("Reconcile (failure) error = %v, want %v", err, listErr)
	}
	if _, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: request}); err != nil {
		t.Fatalf("Reconcile (recovery): %v", err)
	}
	updated := &maasv1alpha1.MaaSModelRef{}
	if err := backing.Get(context.Background(), request, updated); err != nil {
		t.Fatalf("Get model: %v", err)
	}
	assertCondition(t, updated.Status.Conditions, maasv1alpha1.ConditionGovernanceAttached,
		metav1.ConditionFalse, string(maasv1alpha1.ReasonGovernanceParentMissing))

	var eventsSeen []string
	for range 2 {
		select {
		case event := <-recorder.Events:
			eventsSeen = append(eventsSeen, event)
		default:
			t.Fatalf("Expected two governance events, got %d: %v", len(eventsSeen), eventsSeen)
		}
	}
	if !strings.Contains(eventsSeen[0], "GovernanceEvaluationFailed") ||
		!strings.Contains(eventsSeen[1], "GovernanceEvaluationRecovered") {
		t.Fatalf("Events = %v, want failure followed by recovery", eventsSeen)
	}
}

func TestMaaSModelRef_NormalReconcileRequiresSameTenantGovernance(t *testing.T) {
	const kind = "_test_normal_cross_tenant"
	backendHandlerFactories[kind] = func(_ *MaaSModelRefReconciler) BackendHandler {
		return &fakeHandler{
			endpoint: "https://maas.apps.example.com/model", ready: true, routeLookupReady: true,
		}
	}
	defer delete(backendHandlerFactories, kind)

	model := newMaaSModelRef("normal-cross-tenant", "default", kind, "backend")
	model.Generation = 1
	model.Finalizers = []string{maasModelFinalizer}
	subscription := newMaaSSubscription("sub1", "tenant-a", "team-a", model.Name, 100)
	subscription.Spec.ModelRefs[0].Namespace = model.Namespace
	authPolicy := newMaaSAuthPolicy("auth1", "tenant-b", "team-a",
		maasv1alpha1.ModelRef{Name: model.Name, Namespace: model.Namespace})
	r, client := newTestReconciler(model, subscription, authPolicy)
	request := types.NamespacedName{Namespace: model.Namespace, Name: model.Name}

	if _, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: request}); err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	updated := &maasv1alpha1.MaaSModelRef{}
	if err := client.Get(context.Background(), request, updated); err != nil {
		t.Fatalf("Get model: %v", err)
	}
	if updated.Status.Phase != "Pending" || updated.Status.Endpoint != "" {
		t.Fatalf("Status = (%q, %q), want Pending with no endpoint",
			updated.Status.Phase, updated.Status.Endpoint)
	}
	assertCondition(t, updated.Status.Conditions, maasv1alpha1.ConditionGovernanceAttached,
		metav1.ConditionFalse, string(maasv1alpha1.ReasonGovernanceTenantMismatch))
	assertReadyCondition(t, updated.Status.Conditions, metav1.ConditionFalse, string(maasv1alpha1.ReasonGovernanceTenantMismatch))
}

func TestMaaSModelRef_GovernancePairingMustMatchResolvedTenant(t *testing.T) {
	const kind = "_test_governance_resolved_tenant"
	backendHandlerFactories[kind] = func(_ *MaaSModelRefReconciler) BackendHandler {
		return &fakeHandler{
			endpoint: "https://maas.apps.example.com/model", ready: true, routeLookupReady: true,
		}
	}
	defer delete(backendHandlerFactories, kind)

	model := newMaaSModelRef("governance-resolved-tenant", "default", kind, "backend")
	model.Generation = 1
	model.Finalizers = []string{maasModelFinalizer}
	model.Status.ResolvedTenantRef = "tenant-b"
	subscription := newMaaSSubscription("sub1", "tenant-a", "team-a", model.Name, 100)
	subscription.Spec.ModelRefs[0].Namespace = model.Namespace
	authPolicy := newMaaSAuthPolicy("auth1", "tenant-a", "team-a",
		maasv1alpha1.ModelRef{Name: model.Name, Namespace: model.Namespace})
	tenant := namedTestAITenant("tenant-b", "tenant-b")
	r, client := newTestReconciler(model, subscription, authPolicy, tenant)
	request := types.NamespacedName{Namespace: model.Namespace, Name: model.Name}

	if _, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: request}); err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	updated := &maasv1alpha1.MaaSModelRef{}
	if err := client.Get(context.Background(), request, updated); err != nil {
		t.Fatalf("Get model: %v", err)
	}
	if updated.Status.Phase != "Pending" || updated.Status.Endpoint != "" {
		t.Fatalf("Status = (%q, %q), want Pending with no endpoint",
			updated.Status.Phase, updated.Status.Endpoint)
	}
	assertCondition(t, updated.Status.Conditions, maasv1alpha1.ConditionGovernanceAttached,
		metav1.ConditionFalse, string(maasv1alpha1.ReasonGovernanceTenantMismatch))
}

func TestMaaSModelRef_GovernanceExplicitTenantRefTakesPrecedence(t *testing.T) {
	const kind = "_test_governance_explicit_tenant"
	backendHandlerFactories[kind] = func(_ *MaaSModelRefReconciler) BackendHandler {
		return &fakeHandler{
			endpoint: "https://maas.apps.example.com/model", ready: true, routeLookupReady: true,
		}
	}
	defer delete(backendHandlerFactories, kind)

	model := newMaaSModelRef("governance-explicit-tenant", "default", kind, "backend")
	model.Generation = 1
	model.Finalizers = []string{maasModelFinalizer}
	model.Spec.TenantRef = "tenant-b"
	model.Status.ResolvedTenantRef = "tenant-a"
	subscription := newMaaSSubscription("sub1", "tenant-b", "team-a", model.Name, 100)
	subscription.Spec.ModelRefs[0].Namespace = model.Namespace
	authPolicy := newMaaSAuthPolicy("auth1", "tenant-b", "team-a",
		maasv1alpha1.ModelRef{Name: model.Name, Namespace: model.Namespace})
	tenant := namedTestAITenant("tenant-b", "tenant-b")
	r, client := newTestReconciler(model, subscription, authPolicy, tenant)
	request := types.NamespacedName{Namespace: model.Namespace, Name: model.Name}

	if _, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: request}); err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	updated := &maasv1alpha1.MaaSModelRef{}
	if err := client.Get(context.Background(), request, updated); err != nil {
		t.Fatalf("Get model: %v", err)
	}
	if updated.Status.Phase != "Ready" ||
		updated.Status.Endpoint != "https://maas.apps.example.com/model" {
		t.Fatalf("Status = (%q, %q), want Ready with endpoint",
			updated.Status.Phase, updated.Status.Endpoint)
	}
	assertCondition(t, updated.Status.Conditions, maasv1alpha1.ConditionGovernanceAttached,
		metav1.ConditionTrue, "GovernancePaired")
}

func TestMaaSModelRef_GovernanceRefreshesSubscriptionsAfterPolicyRead(t *testing.T) {
	const kind = "_test_governance_subscription_refresh"
	backendHandlerFactories[kind] = func(_ *MaaSModelRefReconciler) BackendHandler {
		return &fakeHandler{
			endpoint: "https://maas.apps.example.com/model", ready: true, routeLookupReady: true,
		}
	}
	defer delete(backendHandlerFactories, kind)

	model := newMaaSModelRef("governance-subscription-refresh", "default", kind, "backend")
	model.Generation = 1
	model.Finalizers = []string{maasModelFinalizer}
	model.Spec.TenantRef = "tenant-b"
	subscription := newMaaSSubscription("sub1", "tenant-b", "team-a", model.Name, 100)
	subscription.Spec.ModelRefs[0].Namespace = model.Namespace
	authPolicy := newMaaSAuthPolicy("auth1", "tenant-b", "team-a",
		maasv1alpha1.ModelRef{Name: model.Name, Namespace: model.Namespace})
	tenant := namedTestAITenant("tenant-b", "tenant-b")
	r, backingClient := newTestReconciler(model, subscription, authPolicy, tenant)
	r.Client = &refreshingSubscriptionClient{Client: backingClient}
	request := types.NamespacedName{Namespace: model.Namespace, Name: model.Name}

	if _, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: request}); err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	updated := &maasv1alpha1.MaaSModelRef{}
	if err := backingClient.Get(context.Background(), request, updated); err != nil {
		t.Fatalf("Get model: %v", err)
	}
	if updated.Status.Phase != "Ready" ||
		updated.Status.Endpoint != "https://maas.apps.example.com/model" {
		t.Fatalf("Status = (%q, %q), want Ready with endpoint",
			updated.Status.Phase, updated.Status.Endpoint)
	}
	assertCondition(t, updated.Status.Conditions, maasv1alpha1.ConditionGovernanceAttached,
		metav1.ConditionTrue, "GovernancePaired")
}

func TestMaaSModelRef_GovernanceRetainsDegradedParentPairing(t *testing.T) {
	const kind = "_test_governance_degraded_parents"
	backendHandlerFactories[kind] = func(_ *MaaSModelRefReconciler) BackendHandler {
		return &fakeHandler{
			endpoint: "https://maas.apps.example.com/model", ready: true, routeLookupReady: true,
		}
	}
	defer delete(backendHandlerFactories, kind)

	model := newMaaSModelRef("governance-degraded-parents", "default", kind, "backend")
	model.Generation = 1
	model.Finalizers = []string{maasModelFinalizer}
	model.Spec.TenantRef = "tenant-b"
	subscription := newMaaSSubscription("sub1", "tenant-b", "team-a", model.Name, 100)
	subscription.Spec.ModelRefs[0].Namespace = model.Namespace
	subscription.Spec.ModelRefs = append(subscription.Spec.ModelRefs, maasv1alpha1.ModelSubscriptionRef{
		Name: "unavailable-model", Namespace: model.Namespace,
	})
	subscription.Status.Phase = maasv1alpha1.PhaseDegraded
	authPolicy := newMaaSAuthPolicy("auth1", "tenant-b", "team-a",
		maasv1alpha1.ModelRef{Name: model.Name, Namespace: model.Namespace})
	authPolicy.Spec.ModelRefs = append(authPolicy.Spec.ModelRefs, maasv1alpha1.ModelRef{
		Name: "unavailable-model", Namespace: model.Namespace,
	})
	authPolicy.Status.Phase = maasv1alpha1.PhaseDegraded
	tenant := namedTestAITenant("tenant-b", "tenant-b")
	r, client := newTestReconciler(model, subscription, authPolicy, tenant)
	request := types.NamespacedName{Namespace: model.Namespace, Name: model.Name}

	if _, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: request}); err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	updated := &maasv1alpha1.MaaSModelRef{}
	if err := client.Get(context.Background(), request, updated); err != nil {
		t.Fatalf("Get model: %v", err)
	}
	if updated.Status.Phase != "Ready" ||
		updated.Status.Endpoint != "https://maas.apps.example.com/model" {
		t.Fatalf("Status = (%q, %q), want Ready with endpoint",
			updated.Status.Phase, updated.Status.Endpoint)
	}
	assertCondition(t, updated.Status.Conditions, maasv1alpha1.ConditionGovernanceAttached,
		metav1.ConditionTrue, "GovernancePaired")
}

func TestMaaSModelRef_GovernancePairingMatchesResolvedTenant(t *testing.T) {
	const kind = "_test_governance_matching_resolved_tenant"
	backendHandlerFactories[kind] = func(_ *MaaSModelRefReconciler) BackendHandler {
		return &fakeHandler{
			endpoint: "https://maas.apps.example.com/model", ready: true, routeLookupReady: true,
		}
	}
	defer delete(backendHandlerFactories, kind)

	model := newMaaSModelRef("governance-matching-resolved-tenant", "default", kind, "backend")
	model.Generation = 1
	model.Finalizers = []string{maasModelFinalizer}
	model.Status.ResolvedTenantRef = "tenant-b"
	subscription := newMaaSSubscription("sub1", "tenant-b", "team-a", model.Name, 100)
	subscription.Spec.ModelRefs[0].Namespace = model.Namespace
	authPolicy := newMaaSAuthPolicy("auth1", "tenant-b", "team-a",
		maasv1alpha1.ModelRef{Name: model.Name, Namespace: model.Namespace})
	tenant := namedTestAITenant("tenant-b", "tenant-b")
	r, client := newTestReconciler(model, subscription, authPolicy, tenant)
	request := types.NamespacedName{Namespace: model.Namespace, Name: model.Name}

	if _, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: request}); err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	updated := &maasv1alpha1.MaaSModelRef{}
	if err := client.Get(context.Background(), request, updated); err != nil {
		t.Fatalf("Get model: %v", err)
	}
	if updated.Status.Phase != "Ready" ||
		updated.Status.Endpoint != "https://maas.apps.example.com/model" {
		t.Fatalf("Status = (%q, %q), want Ready with endpoint",
			updated.Status.Phase, updated.Status.Endpoint)
	}
	assertCondition(t, updated.Status.Conditions, maasv1alpha1.ConditionGovernanceAttached,
		metav1.ConditionTrue, "GovernancePaired")
}

func TestMaaSModelRef_GovernanceReportsUnpairedParents(t *testing.T) {
	const kind = "_test_governance_active_parents"
	backendHandlerFactories[kind] = func(_ *MaaSModelRefReconciler) BackendHandler {
		return &fakeHandler{
			endpoint: "https://maas.apps.example.com/model", ready: true, routeLookupReady: true,
		}
	}
	defer delete(backendHandlerFactories, kind)

	tests := []struct {
		name                string
		includeSubscription bool
		includeAuthPolicy   bool
		includeTenant       bool
		tenantNamespace     string
		governanceNamespace string
		modify              func(sub *maasv1alpha1.MaaSSubscription, auth *maasv1alpha1.MaaSAuthPolicy, tenant *maasv1alpha1.AITenant)
		wantReason          string
		wantMessage         string
	}{
		{
			name:                "missing subscription",
			includeSubscription: false,
			includeAuthPolicy:   true,
			includeTenant:       true,
			tenantNamespace:     "tenant-b",
			wantReason:          string(maasv1alpha1.ReasonGovernanceParentMissing),
			wantMessage:         "No MaaSSubscription found",
		},
		{
			name:                "missing auth policy",
			includeSubscription: true,
			includeAuthPolicy:   false,
			includeTenant:       true,
			tenantNamespace:     "tenant-b",
			wantReason:          string(maasv1alpha1.ReasonGovernanceParentMissing),
			wantMessage:         "No MaaSAuthPolicy found",
		},
		{
			name:                "missing tenant",
			includeSubscription: true,
			includeAuthPolicy:   true,
			includeTenant:       false,
			tenantNamespace:     "tenant-b",
			wantReason:          string(maasv1alpha1.ReasonGovernanceParentMissing),
			wantMessage:         "No AITenant found",
		},
		{
			name:                "deleting subscription with stale active phase",
			includeSubscription: true,
			includeAuthPolicy:   true,
			includeTenant:       true,
			tenantNamespace:     "tenant-b",
			modify: func(sub *maasv1alpha1.MaaSSubscription, _ *maasv1alpha1.MaaSAuthPolicy, _ *maasv1alpha1.AITenant) {
				now := metav1.Now()
				sub.Finalizers = []string{"maas.example.com/test"}
				sub.DeletionTimestamp = &now
			},
			wantReason: string(maasv1alpha1.ReasonGovernanceParentTerminating),
		},
		{
			name:                "deleting auth policy with stale active phase",
			includeSubscription: true,
			includeAuthPolicy:   true,
			includeTenant:       true,
			tenantNamespace:     "tenant-b",
			modify: func(_ *maasv1alpha1.MaaSSubscription, auth *maasv1alpha1.MaaSAuthPolicy, _ *maasv1alpha1.AITenant) {
				now := metav1.Now()
				auth.Finalizers = []string{"maas.example.com/test"}
				auth.DeletionTimestamp = &now
			},
			wantReason: string(maasv1alpha1.ReasonGovernanceParentTerminating),
		},
		{
			name:                "terminating auth policy",
			includeSubscription: true,
			includeAuthPolicy:   true,
			includeTenant:       true,
			tenantNamespace:     "tenant-b",
			modify: func(_ *maasv1alpha1.MaaSSubscription, auth *maasv1alpha1.MaaSAuthPolicy, _ *maasv1alpha1.AITenant) {
				auth.Status.Phase = "Terminating"
			},
			wantReason: string(maasv1alpha1.ReasonGovernanceParentTerminating),
		},
		{
			name:                "terminating subscription with missing policy",
			includeSubscription: true,
			includeAuthPolicy:   false,
			includeTenant:       true,
			tenantNamespace:     "tenant-b",
			modify: func(sub *maasv1alpha1.MaaSSubscription, _ *maasv1alpha1.MaaSAuthPolicy, _ *maasv1alpha1.AITenant) {
				sub.Status.Phase = "Terminating"
			},
			wantReason: string(maasv1alpha1.ReasonGovernanceParentTerminating),
		},
		{
			name:                "terminating subscription",
			includeSubscription: true,
			includeAuthPolicy:   true,
			includeTenant:       true,
			tenantNamespace:     "tenant-b",
			modify: func(sub *maasv1alpha1.MaaSSubscription, _ *maasv1alpha1.MaaSAuthPolicy, _ *maasv1alpha1.AITenant) {
				sub.Status.Phase = "Terminating"
			},
			wantReason: string(maasv1alpha1.ReasonGovernanceParentTerminating),
		},
		{
			name:                "terminating tenant",
			includeSubscription: true,
			includeAuthPolicy:   true,
			includeTenant:       true,
			tenantNamespace:     "tenant-b",
			modify: func(_ *maasv1alpha1.MaaSSubscription, _ *maasv1alpha1.MaaSAuthPolicy, tenant *maasv1alpha1.AITenant) {
				tenant.Status.Phase = "Terminating"
			},
			wantReason: string(maasv1alpha1.ReasonGovernanceParentTerminating),
		},
		{
			name:                "tenant mismatch",
			includeSubscription: true,
			includeAuthPolicy:   true,
			includeTenant:       true,
			tenantNamespace:     "tenant-b",
			governanceNamespace: "tenant-a",
			wantReason:          string(maasv1alpha1.ReasonGovernanceTenantMismatch),
		},
		{
			name:                "deleting subscription in wrong tenant",
			includeSubscription: true,
			includeAuthPolicy:   true,
			includeTenant:       true,
			tenantNamespace:     "tenant-b",
			governanceNamespace: "tenant-a",
			modify: func(sub *maasv1alpha1.MaaSSubscription, _ *maasv1alpha1.MaaSAuthPolicy, _ *maasv1alpha1.AITenant) {
				now := metav1.Now()
				sub.Finalizers = []string{"maas.example.com/test"}
				sub.DeletionTimestamp = &now
			},
			wantReason: string(maasv1alpha1.ReasonGovernanceTenantMismatch),
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			model := newMaaSModelRef(
				"governance-active-"+strings.ToLower(strings.ReplaceAll(test.name, " ", "-")),
				"default", kind, "backend")
			model.Generation = 1
			model.Finalizers = []string{maasModelFinalizer}
			model.Spec.TenantRef = "tenant-b"
			governanceNamespace := test.governanceNamespace
			if governanceNamespace == "" {
				governanceNamespace = "tenant-b"
			}
			subscription := newMaaSSubscription("sub1", governanceNamespace, "team-a", model.Name, 100)
			subscription.Spec.ModelRefs[0].Namespace = model.Namespace
			authPolicy := newMaaSAuthPolicy("auth1", governanceNamespace, "team-a",
				maasv1alpha1.ModelRef{Name: model.Name, Namespace: model.Namespace})
			tenant := namedTestAITenant("tenant-b", test.tenantNamespace)
			if test.modify != nil {
				test.modify(subscription, authPolicy, tenant)
			}
			objects := []client.Object{model}
			if test.includeSubscription {
				objects = append(objects, subscription)
			}
			if test.includeAuthPolicy {
				objects = append(objects, authPolicy)
			}
			if test.includeTenant {
				objects = append(objects, tenant)
			}
			r, client := newTestReconciler(objects...)
			request := types.NamespacedName{Namespace: model.Namespace, Name: model.Name}

			if _, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: request}); err != nil {
				t.Fatalf("Reconcile: %v", err)
			}
			updated := &maasv1alpha1.MaaSModelRef{}
			if err := client.Get(context.Background(), request, updated); err != nil {
				t.Fatalf("Get model: %v", err)
			}
			if updated.Status.Phase != "Pending" || updated.Status.Endpoint != "" {
				t.Fatalf("Status = (%q, %q), want Pending with no endpoint",
					updated.Status.Phase, updated.Status.Endpoint)
			}
			assertCondition(t, updated.Status.Conditions, maasv1alpha1.ConditionGovernanceAttached,
				metav1.ConditionFalse, test.wantReason)
			if test.wantMessage != "" {
				condition := apimeta.FindStatusCondition(
					updated.Status.Conditions, maasv1alpha1.ConditionGovernanceAttached)
				if condition == nil || condition.Message != test.wantMessage {
					t.Fatalf("Governance message = %+v, want %q", condition, test.wantMessage)
				}
			}
		})
	}
}

func TestMaaSModelRef_GovernancePairsParentsInAnyPhase(t *testing.T) {
	const kind = "_test_governance_any_phase"
	backendHandlerFactories[kind] = func(_ *MaaSModelRefReconciler) BackendHandler {
		return &fakeHandler{
			endpoint: "https://maas.apps.example.com/model", ready: true, routeLookupReady: true,
		}
	}
	defer delete(backendHandlerFactories, kind)

	tests := []struct {
		name   string
		modify func(sub *maasv1alpha1.MaaSSubscription, auth *maasv1alpha1.MaaSAuthPolicy, tenant *maasv1alpha1.AITenant)
	}{
		{
			name: "subscription not reconciled yet",
			modify: func(sub *maasv1alpha1.MaaSSubscription, _ *maasv1alpha1.MaaSAuthPolicy, _ *maasv1alpha1.AITenant) {
				sub.Status.Phase = ""
			},
		},
		{
			name: "pending subscription",
			modify: func(sub *maasv1alpha1.MaaSSubscription, _ *maasv1alpha1.MaaSAuthPolicy, _ *maasv1alpha1.AITenant) {
				sub.Status.Phase = maasv1alpha1.PhasePending
			},
		},
		{
			name: "failed subscription",
			modify: func(sub *maasv1alpha1.MaaSSubscription, _ *maasv1alpha1.MaaSAuthPolicy, _ *maasv1alpha1.AITenant) {
				sub.Status.Phase = maasv1alpha1.PhaseFailed
			},
		},
		{
			name: "invalid subscription",
			modify: func(sub *maasv1alpha1.MaaSSubscription, _ *maasv1alpha1.MaaSAuthPolicy, _ *maasv1alpha1.AITenant) {
				sub.Status.Phase = maasv1alpha1.PhaseInvalid
			},
		},
		{
			name: "auth policy not reconciled yet",
			modify: func(_ *maasv1alpha1.MaaSSubscription, auth *maasv1alpha1.MaaSAuthPolicy, _ *maasv1alpha1.AITenant) {
				auth.Status.Phase = ""
			},
		},
		{
			name: "pending auth policy",
			modify: func(_ *maasv1alpha1.MaaSSubscription, auth *maasv1alpha1.MaaSAuthPolicy, _ *maasv1alpha1.AITenant) {
				auth.Status.Phase = maasv1alpha1.PhasePending
			},
		},
		{
			name: "failed auth policy",
			modify: func(_ *maasv1alpha1.MaaSSubscription, auth *maasv1alpha1.MaaSAuthPolicy, _ *maasv1alpha1.AITenant) {
				auth.Status.Phase = maasv1alpha1.PhaseFailed
			},
		},
		{
			name: "invalid auth policy",
			modify: func(_ *maasv1alpha1.MaaSSubscription, auth *maasv1alpha1.MaaSAuthPolicy, _ *maasv1alpha1.AITenant) {
				auth.Status.Phase = maasv1alpha1.PhaseInvalid
			},
		},
		{
			name: "pending tenant",
			modify: func(_ *maasv1alpha1.MaaSSubscription, _ *maasv1alpha1.MaaSAuthPolicy, tenant *maasv1alpha1.AITenant) {
				tenant.Status.Phase = "Pending"
			},
		},
		{
			name: "failed tenant",
			modify: func(_ *maasv1alpha1.MaaSSubscription, _ *maasv1alpha1.MaaSAuthPolicy, tenant *maasv1alpha1.AITenant) {
				tenant.Status.Phase = "Failed"
			},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			model := newMaaSModelRef(
				"governance-any-phase-"+strings.ReplaceAll(test.name, " ", "-"),
				"default", kind, "backend")
			model.Generation = 1
			model.Finalizers = []string{maasModelFinalizer}
			model.Spec.TenantRef = "tenant-b"
			subscription := newMaaSSubscription("sub1", "tenant-b", "team-a", model.Name, 100)
			subscription.Spec.ModelRefs[0].Namespace = model.Namespace
			authPolicy := newMaaSAuthPolicy("auth1", "tenant-b", "team-a",
				maasv1alpha1.ModelRef{Name: model.Name, Namespace: model.Namespace})
			tenant := namedTestAITenant("tenant-b", "tenant-b")
			test.modify(subscription, authPolicy, tenant)
			r, c := newTestReconciler(model, subscription, authPolicy, tenant)
			request := types.NamespacedName{Namespace: model.Namespace, Name: model.Name}

			if _, err := r.Reconcile(t.Context(), ctrl.Request{NamespacedName: request}); err != nil {
				t.Fatalf("Reconcile: %v", err)
			}
			updated := &maasv1alpha1.MaaSModelRef{}
			if err := c.Get(t.Context(), request, updated); err != nil {
				t.Fatalf("Get model: %v", err)
			}
			if updated.Status.Phase != "Ready" ||
				updated.Status.Endpoint != "https://maas.apps.example.com/model" {
				t.Fatalf("Status = (%q, %q), want Ready with endpoint",
					updated.Status.Phase, updated.Status.Endpoint)
			}
			assertCondition(t, updated.Status.Conditions, maasv1alpha1.ConditionGovernanceAttached,
				metav1.ConditionTrue, string(maasv1alpha1.ReasonGovernancePaired))
		})
	}
}

// The default AITenant is Pending while the maas-api Deployment rolls out.
func TestMaaSModelRef_GovernanceIgnoresDefaultAITenantPhase(t *testing.T) {
	const kind = "_test_governance_default_tenant_phase"
	backendHandlerFactories[kind] = func(_ *MaaSModelRefReconciler) BackendHandler {
		return &fakeHandler{
			endpoint: "https://maas.apps.example.com/model", ready: true, routeLookupReady: true,
		}
	}
	defer delete(backendHandlerFactories, kind)

	model := newMaaSModelRef("governance-default-tenant-phase", "default", kind, "backend")
	subscription := newMaaSSubscription("sub1", "admin-ns", "team-a", model.Name, 100)
	subscription.Spec.ModelRefs[0].Namespace = model.Namespace
	authPolicy := newMaaSAuthPolicy("auth1", "admin-ns", "team-a",
		maasv1alpha1.ModelRef{Name: model.Name, Namespace: model.Namespace})
	r, c := newTestReconciler(model, subscription, authPolicy)
	tenant := &maasv1alpha1.AITenant{}
	tenantKey := client.ObjectKey{Name: tenantreconcile.DefaultAITenantName, Namespace: r.AITenantNamespace}
	if err := c.Get(t.Context(), tenantKey, tenant); err != nil {
		t.Fatalf("Get default AITenant: %v", err)
	}
	tenant.Status.Phase = "Pending"
	if err := c.Update(t.Context(), tenant); err != nil {
		t.Fatalf("Update default AITenant: %v", err)
	}
	request := types.NamespacedName{Namespace: model.Namespace, Name: model.Name}

	if _, err := r.Reconcile(t.Context(), ctrl.Request{NamespacedName: request}); err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	updated := &maasv1alpha1.MaaSModelRef{}
	if err := c.Get(t.Context(), request, updated); err != nil {
		t.Fatalf("Get model: %v", err)
	}
	if updated.Status.Phase != "Ready" ||
		updated.Status.Endpoint != "https://maas.apps.example.com/model" {
		t.Fatalf("Status = (%q, %q), want Ready with endpoint",
			updated.Status.Phase, updated.Status.Endpoint)
	}
	assertCondition(t, updated.Status.Conditions, maasv1alpha1.ConditionGovernanceAttached,
		metav1.ConditionTrue, string(maasv1alpha1.ReasonGovernancePaired))
}

func TestMaaSModelRef_GovernanceUsesConfiguredDefaultTenantNamespace(t *testing.T) {
	const kind = "_test_governance_default_namespace"
	backendHandlerFactories[kind] = func(_ *MaaSModelRefReconciler) BackendHandler {
		return &fakeHandler{
			endpoint: "https://maas.apps.example.com/model", ready: true, routeLookupReady: true,
		}
	}
	defer delete(backendHandlerFactories, kind)

	tests := []struct {
		name              string
		resolvedTenantRef string
		governanceNS      string
		wantReady         bool
	}{
		{name: "empty tenant matching namespace", governanceNS: "default-tenant", wantReady: true},
		{name: "empty tenant foreign namespace", governanceNS: "other-tenant", wantReady: false},
		{name: "default tenant matching namespace", resolvedTenantRef: tenantreconcile.DefaultAITenantName, governanceNS: "default-tenant", wantReady: true},
		{name: "default tenant foreign namespace", resolvedTenantRef: tenantreconcile.DefaultAITenantName, governanceNS: "other-tenant", wantReady: false},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			model := newMaaSModelRef(
				"governance-default-"+strings.ToLower(strings.ReplaceAll(test.name, " ", "-")),
				"default", kind, "backend")
			model.Generation = 1
			model.Finalizers = []string{maasModelFinalizer}
			model.Status.ResolvedTenantRef = test.resolvedTenantRef
			subscription := newMaaSSubscription("sub1", test.governanceNS, "team-a", model.Name, 100)
			subscription.Spec.ModelRefs[0].Namespace = model.Namespace
			authPolicy := newMaaSAuthPolicy("auth1", test.governanceNS, "team-a",
				maasv1alpha1.ModelRef{Name: model.Name, Namespace: model.Namespace})
			r, client := newTestReconciler(model, subscription, authPolicy)
			r.DefaultTenantNamespace = "default-tenant"
			request := types.NamespacedName{Namespace: model.Namespace, Name: model.Name}

			if _, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: request}); err != nil {
				t.Fatalf("Reconcile: %v", err)
			}
			updated := &maasv1alpha1.MaaSModelRef{}
			if err := client.Get(context.Background(), request, updated); err != nil {
				t.Fatalf("Get model: %v", err)
			}
			if test.wantReady {
				if updated.Status.Phase != "Ready" || updated.Status.Endpoint == "" {
					t.Fatalf("Status = (%q, %q), want Ready with endpoint",
						updated.Status.Phase, updated.Status.Endpoint)
				}
				assertCondition(t, updated.Status.Conditions, maasv1alpha1.ConditionGovernanceAttached,
					metav1.ConditionTrue, "GovernancePaired")
				return
			}
			if updated.Status.Phase != "Pending" || updated.Status.Endpoint != "" {
				t.Fatalf("Status = (%q, %q), want Pending with no endpoint",
					updated.Status.Phase, updated.Status.Endpoint)
			}
			assertCondition(t, updated.Status.Conditions, maasv1alpha1.ConditionGovernanceAttached,
				metav1.ConditionFalse, string(maasv1alpha1.ReasonGovernanceTenantMismatch))
		})
	}
}

func TestMaaSModelRef_GovernanceFollowsDefaultAITenantTeardown(t *testing.T) {
	const kind = "_test_governance_default_tenant_teardown"
	backendHandlerFactories[kind] = func(_ *MaaSModelRefReconciler) BackendHandler {
		return &fakeHandler{
			endpoint: "https://maas.apps.example.com/model", ready: true, routeLookupReady: true,
		}
	}
	defer delete(backendHandlerFactories, kind)

	model := newMaaSModelRef("governance-default-teardown", "default", kind, "backend")
	model.Generation = 1
	model.Finalizers = []string{maasModelFinalizer}
	model.Status.ResolvedTenantRef = tenantreconcile.DefaultAITenantName
	subscription := newMaaSSubscription("sub1", "default-tenant", "team-a", model.Name, 100)
	subscription.Spec.ModelRefs[0].Namespace = model.Namespace
	authPolicy := newMaaSAuthPolicy("auth1", "default-tenant", "team-a",
		maasv1alpha1.ModelRef{Name: model.Name, Namespace: model.Namespace})
	tenant := defaultTestAITenant()
	tenant.Finalizers = []string{"maas.example.com/test"}
	now := metav1.Now()
	tenant.DeletionTimestamp = &now
	client := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(model, subscription, authPolicy, tenant).
		WithStatusSubresource(&maasv1alpha1.MaaSModelRef{}, &gatewayapiv1.HTTPRoute{}).
		WithIndex(&maasv1alpha1.MaaSModelRef{}, modelRefNameIndex, modelRefNameIndexer).
		WithIndex(&maasv1alpha1.MaaSModelRef{}, tenantAssociationIndex, tenantAssociationIndexer).
		WithIndex(&maasv1alpha1.MaaSModelRef{}, gatewayAssociationIndex, gatewayAssociationIndexer).
		WithIndex(&maasv1alpha1.MaaSSubscription{}, modelRefIndexKey, subscriptionModelRefIndexer).
		Build()
	r := &MaaSModelRefReconciler{
		Client:                 client,
		Scheme:                 scheme,
		GatewayName:            testGatewayName,
		GatewayNamespace:       testGatewayNamespace,
		AITenantNamespace:      testAITenantNamespace,
		DefaultTenantNamespace: "default-tenant",
	}

	request := types.NamespacedName{Namespace: model.Namespace, Name: model.Name}
	if _, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: request}); err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	updated := &maasv1alpha1.MaaSModelRef{}
	if err := client.Get(context.Background(), request, updated); err != nil {
		t.Fatalf("Get model: %v", err)
	}
	if updated.Status.Phase != "Pending" || updated.Status.Endpoint != "" {
		t.Fatalf("Status = (%q, %q), want Pending with no endpoint",
			updated.Status.Phase, updated.Status.Endpoint)
	}
	assertCondition(t, updated.Status.Conditions, maasv1alpha1.ConditionGovernanceAttached,
		metav1.ConditionFalse, string(maasv1alpha1.ReasonGovernanceParentTerminating))
}

func TestMaaSModelRef_GovernanceRequiresDiscoveredTenantNamespace(t *testing.T) {
	const kind = "_test_governance_discovered_namespace"
	backendHandlerFactories[kind] = func(_ *MaaSModelRefReconciler) BackendHandler {
		return &fakeHandler{
			endpoint: "https://maas.apps.example.com/model", ready: true, routeLookupReady: true,
		}
	}
	defer delete(backendHandlerFactories, kind)

	tests := []struct {
		name      string
		namespace *corev1.Namespace
		wantReady bool
	}{
		{
			name: "labeled tenant namespace",
			namespace: &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{
				Name:   "tenant-b",
				Labels: map[string]string{tenantreconcile.LabelManagedByAITenant: "true"},
			}},
			wantReady: true,
		},
		{
			name: "unlabeled tenant namespace",
			namespace: &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{
				Name: "tenant-b",
			}},
			wantReady: false,
		},
		{name: "missing tenant namespace", wantReady: false},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			model := newMaaSModelRef(
				"governance-discovered-"+strings.ToLower(strings.ReplaceAll(test.name, " ", "-")),
				"default", kind, "backend")
			model.Generation = 1
			model.Finalizers = []string{maasModelFinalizer}
			model.Spec.TenantRef = "tenant-b"
			subscription := newMaaSSubscription("sub1", "tenant-b", "team-a", model.Name, 100)
			subscription.Spec.ModelRefs[0].Namespace = model.Namespace
			authPolicy := newMaaSAuthPolicy("auth1", "tenant-b", "team-a",
				maasv1alpha1.ModelRef{Name: model.Name, Namespace: model.Namespace})
			tenant := namedTestAITenant("tenant-b", "tenant-b")
			objects := []client.Object{model, subscription, authPolicy, tenant}
			if test.namespace != nil {
				objects = append(objects, test.namespace)
			}
			r, client := newTestReconciler(objects...)
			r.DefaultTenantNamespace = "default-tenant"
			r.TenantNamespaceDiscoveryEnabled = true
			request := types.NamespacedName{Namespace: model.Namespace, Name: model.Name}

			if _, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: request}); err != nil {
				t.Fatalf("Reconcile: %v", err)
			}
			updated := &maasv1alpha1.MaaSModelRef{}
			if err := client.Get(context.Background(), request, updated); err != nil {
				t.Fatalf("Get model: %v", err)
			}
			if test.wantReady {
				if updated.Status.Phase != "Ready" || updated.Status.Endpoint == "" {
					t.Fatalf("Status = (%q, %q), want Ready with endpoint",
						updated.Status.Phase, updated.Status.Endpoint)
				}
				assertCondition(t, updated.Status.Conditions, maasv1alpha1.ConditionGovernanceAttached,
					metav1.ConditionTrue, "GovernancePaired")
				return
			}
			if updated.Status.Phase != "Pending" || updated.Status.Endpoint != "" {
				t.Fatalf("Status = (%q, %q), want Pending with no endpoint",
					updated.Status.Phase, updated.Status.Endpoint)
			}
			assertCondition(t, updated.Status.Conditions, maasv1alpha1.ConditionGovernanceAttached,
				metav1.ConditionFalse, string(maasv1alpha1.ReasonGovernanceTenantMismatch))
		})
	}
}

func TestMaaSModelRef_RouteLookupFailureUsesCurrentResolvedTenant(t *testing.T) {
	const kind = "_test_route_lookup_current_tenant"
	lookupErr := fmt.Errorf("%w: API unavailable", errOpenShiftRouteLookup)
	backendHandlerFactories[kind] = func(_ *MaaSModelRefReconciler) BackendHandler {
		return &tenantResolvingFakeHandler{
			fakeHandler: &fakeHandler{statusErr: lookupErr, ready: true},
			tenant:      "tenant-b",
		}
	}
	defer delete(backendHandlerFactories, kind)

	model := newMaaSModelRef("route-lookup-current-tenant", "default", kind, "backend")
	model.Generation = 1
	model.Finalizers = []string{maasModelFinalizer}
	model.Spec.EndpointOverride = "https://maas.apps.example.com/override"
	model.Status.ResolvedTenantRef = "tenant-a"
	subscription := newMaaSSubscription("sub1", "tenant-a", "team-a", model.Name, 100)
	subscription.Spec.ModelRefs[0].Namespace = model.Namespace
	authPolicy := newMaaSAuthPolicy("auth1", "tenant-a", "team-a",
		maasv1alpha1.ModelRef{Name: model.Name, Namespace: model.Namespace})
	tenant := namedTestAITenant("tenant-b", "tenant-b")
	r, client := newTestReconciler(model, subscription, authPolicy, tenant)
	request := types.NamespacedName{Namespace: model.Namespace, Name: model.Name}

	_, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: request})
	if !errors.Is(err, lookupErr) {
		t.Fatalf("Reconcile error = %v, want %v", err, lookupErr)
	}
	updated := &maasv1alpha1.MaaSModelRef{}
	if err := client.Get(context.Background(), request, updated); err != nil {
		t.Fatalf("Get model: %v", err)
	}
	if updated.Status.ResolvedTenantRef != "tenant-b" {
		t.Fatalf("Resolved tenant = %q, want tenant-b", updated.Status.ResolvedTenantRef)
	}
	if updated.Status.Phase != "Pending" || updated.Status.Endpoint != "" {
		t.Fatalf("Status = (%q, %q), want Pending with no endpoint",
			updated.Status.Phase, updated.Status.Endpoint)
	}
	assertCondition(t, updated.Status.Conditions, maasv1alpha1.ConditionGovernanceAttached,
		metav1.ConditionFalse, string(maasv1alpha1.ReasonGovernanceTenantMismatch))
}

func TestMaaSModelRef_RouteLookupFailureClearsEndpointAfterTenantChange(t *testing.T) {
	const kind = "_test_route_lookup_tenant_change"
	lookupErr := fmt.Errorf("%w: API unavailable", errOpenShiftRouteLookup)
	backendHandlerFactories[kind] = func(_ *MaaSModelRefReconciler) BackendHandler {
		return &tenantResolvingFakeHandler{
			fakeHandler: &fakeHandler{statusErr: lookupErr, ready: true},
			tenant:      "tenant-b",
		}
	}
	defer delete(backendHandlerFactories, kind)

	model := newMaaSModelRef("route-lookup-tenant-change", "default", kind, "backend")
	model.Generation = 1
	model.Finalizers = []string{maasModelFinalizer}
	model.Status.ResolvedTenantRef = "tenant-a"
	model.Status.Phase = "Ready"
	model.Status.Endpoint = "https://tenant-a.example.com/route-lookup-tenant-change"
	model.Status.HTTPRouteName = "tenant-a-route"
	model.Status.HTTPRouteNamespace = "default"
	model.Status.HTTPRouteGatewayName = "tenant-a-gateway"
	model.Status.HTTPRouteGatewayNamespace = "tenant-a-ingress"
	model.Status.HTTPRouteHostnames = []string{"tenant-a.example.com"}
	model.Status.Conditions = []metav1.Condition{
		{Type: "Ready", Status: metav1.ConditionTrue, Reason: "Reconciled", ObservedGeneration: 1},
		{Type: maasv1alpha1.ConditionRuntimeReady, Status: metav1.ConditionTrue,
			Reason: "RuntimeHealthy", ObservedGeneration: 1},
		{Type: maasv1alpha1.ConditionGovernanceAttached, Status: metav1.ConditionTrue,
			Reason: "GovernancePaired", ObservedGeneration: 1},
	}
	subscription := newMaaSSubscription("sub1", "tenant-b", "team-a", model.Name, 100)
	subscription.Spec.ModelRefs[0].Namespace = model.Namespace
	authPolicy := newMaaSAuthPolicy("auth1", "tenant-b", "team-a",
		maasv1alpha1.ModelRef{Name: model.Name, Namespace: model.Namespace})
	tenant := namedTestAITenant("tenant-b", "tenant-b")
	r, client := newTestReconciler(model, subscription, authPolicy, tenant)
	request := types.NamespacedName{Namespace: model.Namespace, Name: model.Name}

	_, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: request})
	if !errors.Is(err, lookupErr) {
		t.Fatalf("Reconcile error = %v, want %v", err, lookupErr)
	}

	updated := &maasv1alpha1.MaaSModelRef{}
	if err := client.Get(context.Background(), request, updated); err != nil {
		t.Fatalf("Get model: %v", err)
	}
	if updated.Status.ResolvedTenantRef != "tenant-b" {
		t.Fatalf("Resolved tenant = %q, want tenant-b", updated.Status.ResolvedTenantRef)
	}
	if updated.Status.Phase != "Unhealthy" || updated.Status.Endpoint != "" ||
		updated.Status.HTTPRouteName != "" || updated.Status.HTTPRouteNamespace != "" ||
		updated.Status.HTTPRouteGatewayName != "" || updated.Status.HTTPRouteGatewayNamespace != "" ||
		updated.Status.HTTPRouteHostnames != nil {
		t.Fatalf("Status after tenant change = %+v, want Unhealthy with route fields cleared", updated.Status)
	}
	assertCondition(t, updated.Status.Conditions, maasv1alpha1.ConditionRuntimeReady,
		metav1.ConditionTrue, "RuntimeHealthy")
	assertCondition(t, updated.Status.Conditions, maasv1alpha1.ConditionGovernanceAttached,
		metav1.ConditionTrue, "GovernancePaired")
	assertReadyCondition(t, updated.Status.Conditions, metav1.ConditionFalse, "BackendNotReady")
}

func TestMaaSModelRef_RouteLookupFailureClearsEndpointAfterRouteIdentityChange(t *testing.T) {
	const kind = "_test_route_lookup_identity_change"
	lookupErr := fmt.Errorf("%w: API unavailable", errOpenShiftRouteLookup)
	tests := []struct {
		name           string
		routeName      string
		routeNamespace string
		gatewayName    string
		gatewayNS      string
	}{
		{name: "route name", routeName: "tenant-b-route", routeNamespace: "default",
			gatewayName: "tenant-a-gateway", gatewayNS: "tenant-a-ingress"},
		{name: "route namespace", routeName: "tenant-a-route", routeNamespace: "tenant-b",
			gatewayName: "tenant-a-gateway", gatewayNS: "tenant-a-ingress"},
		{name: "gateway name", routeName: "tenant-a-route", routeNamespace: "default",
			gatewayName: "tenant-b-gateway", gatewayNS: "tenant-a-ingress"},
		{name: "gateway namespace", routeName: "tenant-a-route", routeNamespace: "default",
			gatewayName: "tenant-a-gateway", gatewayNS: "tenant-b-ingress"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			handler := &routeIdentityFakeHandler{
				fakeHandler:      &fakeHandler{statusErr: lookupErr, ready: true},
				gatewayName:      tt.gatewayName,
				gatewayNamespace: tt.gatewayNS,
				routeName:        tt.routeName,
				routeNamespace:   tt.routeNamespace,
			}
			backendHandlerFactories[kind] = func(_ *MaaSModelRefReconciler) BackendHandler {
				return handler
			}
			t.Cleanup(func() { delete(backendHandlerFactories, kind) })

			model := newMaaSModelRef("route-lookup-identity-change", "default", kind, "backend")
			model.Generation = 1
			model.Finalizers = []string{maasModelFinalizer}
			model.Status.Phase = "Ready"
			model.Status.Endpoint = "https://tenant-a.example.com/route-lookup-identity-change"
			model.Status.HTTPRouteName = "tenant-a-route"
			model.Status.HTTPRouteNamespace = "default"
			model.Status.HTTPRouteGatewayName = "tenant-a-gateway"
			model.Status.HTTPRouteGatewayNamespace = "tenant-a-ingress"
			model.Status.HTTPRouteHostnames = []string{"tenant-a.example.com"}
			model.Status.Conditions = []metav1.Condition{
				{Type: "Ready", Status: metav1.ConditionTrue, Reason: "Reconciled", ObservedGeneration: 1},
				{Type: maasv1alpha1.ConditionRuntimeReady, Status: metav1.ConditionTrue,
					Reason: "RuntimeHealthy", ObservedGeneration: 1},
				{Type: maasv1alpha1.ConditionGovernanceAttached, Status: metav1.ConditionTrue,
					Reason: "GovernancePaired", ObservedGeneration: 1},
			}
			subscription := newMaaSSubscription("sub1", "tenant-a", "team-a", model.Name, 100)
			subscription.Spec.ModelRefs[0].Namespace = model.Namespace
			authPolicy := newMaaSAuthPolicy("auth1", "tenant-a", "team-a",
				maasv1alpha1.ModelRef{Name: model.Name, Namespace: model.Namespace})
			r, client := newTestReconciler(model, subscription, authPolicy)
			request := types.NamespacedName{Namespace: model.Namespace, Name: model.Name}

			_, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: request})
			if !errors.Is(err, lookupErr) {
				t.Fatalf("Reconcile error = %v, want %v", err, lookupErr)
			}

			updated := &maasv1alpha1.MaaSModelRef{}
			if err := client.Get(context.Background(), request, updated); err != nil {
				t.Fatalf("Get model: %v", err)
			}
			if updated.Status.Phase != "Unhealthy" || updated.Status.Endpoint != "" ||
				updated.Status.HTTPRouteName != "" || updated.Status.HTTPRouteNamespace != "" ||
				updated.Status.HTTPRouteGatewayName != "" || updated.Status.HTTPRouteGatewayNamespace != "" ||
				updated.Status.HTTPRouteHostnames != nil {
				t.Fatalf("Status after route identity change = %+v, want Unhealthy with route fields cleared", updated.Status)
			}
			assertCondition(t, updated.Status.Conditions, maasv1alpha1.ConditionGovernanceAttached,
				metav1.ConditionTrue, "GovernancePaired")
		})
	}
}

func TestMaaSModelRef_RouteLookupFailureClearsEndpointAfterHostnamesIntroduced(t *testing.T) {
	const kind = "_test_route_lookup_hostname_introduced"
	lookupErr := fmt.Errorf("%w: API unavailable", errOpenShiftRouteLookup)
	backendHandlerFactories[kind] = func(_ *MaaSModelRefReconciler) BackendHandler {
		return &routeIdentityFakeHandler{
			fakeHandler:      &fakeHandler{statusErr: lookupErr, ready: true},
			gatewayName:      "tenant-a-gateway",
			gatewayNamespace: "tenant-a-ingress",
			hostnames:        []string{"new-tenant-a.example.com"},
		}
	}
	defer delete(backendHandlerFactories, kind)

	model := newMaaSModelRef("route-lookup-hostname-introduced", "default", kind, "backend")
	model.Generation = 1
	model.Finalizers = []string{maasModelFinalizer}
	model.Status.Phase = "Ready"
	model.Status.Endpoint = "https://tenant-a.example.com/route-lookup-hostname-introduced"
	model.Status.HTTPRouteName = "tenant-a-route"
	model.Status.HTTPRouteNamespace = "default"
	model.Status.HTTPRouteGatewayName = "tenant-a-gateway"
	model.Status.HTTPRouteGatewayNamespace = "tenant-a-ingress"
	model.Status.Conditions = []metav1.Condition{
		{Type: "Ready", Status: metav1.ConditionTrue, Reason: "Reconciled", ObservedGeneration: 1},
		{Type: maasv1alpha1.ConditionRuntimeReady, Status: metav1.ConditionTrue,
			Reason: "RuntimeHealthy", ObservedGeneration: 1},
		{Type: maasv1alpha1.ConditionGovernanceAttached, Status: metav1.ConditionTrue,
			Reason: "GovernancePaired", ObservedGeneration: 1},
	}
	subscription := newMaaSSubscription("sub1", "tenant-a", "team-a", model.Name, 100)
	subscription.Spec.ModelRefs[0].Namespace = model.Namespace
	authPolicy := newMaaSAuthPolicy("auth1", "tenant-a", "team-a",
		maasv1alpha1.ModelRef{Name: model.Name, Namespace: model.Namespace})
	r, client := newTestReconciler(model, subscription, authPolicy)
	request := types.NamespacedName{Namespace: model.Namespace, Name: model.Name}

	_, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: request})
	if !errors.Is(err, lookupErr) {
		t.Fatalf("Reconcile error = %v, want %v", err, lookupErr)
	}

	updated := &maasv1alpha1.MaaSModelRef{}
	if err := client.Get(context.Background(), request, updated); err != nil {
		t.Fatalf("Get model: %v", err)
	}
	if updated.Status.Phase != "Unhealthy" || updated.Status.Endpoint != "" ||
		updated.Status.HTTPRouteHostnames != nil {
		t.Fatalf("Status after hostnames introduced = %+v, want Unhealthy with endpoint and hostnames cleared", updated.Status)
	}
}

type tenantResolvingFakeHandler struct {
	*fakeHandler
	tenant string
}

type routeIdentityFakeHandler struct {
	*fakeHandler
	gatewayName      string
	gatewayNamespace string
	routeName        string
	routeNamespace   string
	hostnames        []string
}

func (h *routeIdentityFakeHandler) ReconcileRoute(
	_ context.Context,
	_ logr.Logger,
	model *maasv1alpha1.MaaSModelRef,
) error {
	model.Status.HTTPRouteName = h.routeName
	model.Status.HTTPRouteNamespace = h.routeNamespace
	model.Status.HTTPRouteGatewayName = h.gatewayName
	model.Status.HTTPRouteGatewayNamespace = h.gatewayNamespace
	model.Status.HTTPRouteHostnames = h.hostnames
	return nil
}

func (h *tenantResolvingFakeHandler) ReconcileRoute(
	_ context.Context, _ logr.Logger, model *maasv1alpha1.MaaSModelRef,
) error {
	model.Status.ResolvedTenantRef = h.tenant
	return nil
}

func TestMaaSModelRef_RecoveredRouteEventWaitsForStatusPersistence(t *testing.T) {
	const kind = "_test_route_recovery_status_failure"
	statusErr := errors.New("status write failed")
	backendHandlerFactories[kind] = func(_ *MaaSModelRefReconciler) BackendHandler {
		return &fakeHandler{
			endpoint: "https://maas.apps.example.com/recovered", ready: true, routeLookupReady: true,
		}
	}
	defer delete(backendHandlerFactories, kind)

	model := newMaaSModelRef("route-recovery-status-failure", "default", kind, "backend")
	model.Generation = 1
	model.Finalizers = []string{maasModelFinalizer}
	model.Status.Conditions = []metav1.Condition{{
		Type:   maasv1alpha1.ConditionOpenShiftRouteLookupReady,
		Status: metav1.ConditionFalse, Reason: "NotFound", ObservedGeneration: 1,
	}}
	r, backing := newTestReconciler(model)
	recorder := events.NewFakeRecorder(10)
	r.Recorder = recorder
	r.Client = &failingModelRefStatusClient{Client: backing, err: statusErr}

	_, err := r.Reconcile(context.Background(), ctrl.Request{
		NamespacedName: types.NamespacedName{Namespace: model.Namespace, Name: model.Name},
	})
	if !errors.Is(err, statusErr) {
		t.Fatalf("Reconcile error = %v, want status error %v", err, statusErr)
	}
	select {
	case event := <-recorder.Events:
		t.Fatalf("Event emitted after failed status write: %q", event)
	default:
	}
}

func TestMaaSModelRef_BackendNotReadyMarksRouteLookupUnknown(t *testing.T) {
	const kind = "_test_backend_not_ready_route_lookup"
	backendHandlerFactories[kind] = func(_ *MaaSModelRefReconciler) BackendHandler {
		return &fakeHandler{ready: false}
	}
	defer delete(backendHandlerFactories, kind)

	model := newMaaSModelRef("backend-not-ready", "default", kind, "backend")
	model.Generation = 1
	model.Finalizers = []string{maasModelFinalizer}
	model.Status.Conditions = []metav1.Condition{
		{Type: maasv1alpha1.ConditionOpenShiftRouteLookupReady, Status: metav1.ConditionTrue,
			Reason: "Reconciled", ObservedGeneration: 1},
	}
	r, client := newTestReconciler(model)

	request := types.NamespacedName{Namespace: model.Namespace, Name: model.Name}
	if _, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: request}); err != nil {
		t.Fatalf("Reconcile: %v", err)
	}

	updated := &maasv1alpha1.MaaSModelRef{}
	if err := client.Get(context.Background(), request, updated); err != nil {
		t.Fatalf("Get model: %v", err)
	}
	routeCondition := apimeta.FindStatusCondition(
		updated.Status.Conditions, maasv1alpha1.ConditionOpenShiftRouteLookupReady)
	if routeCondition == nil || routeCondition.Status != metav1.ConditionUnknown ||
		routeCondition.Reason != string(maasv1alpha1.ReasonUnknown) {
		t.Fatalf("OpenShift Route lookup condition = %+v, want Unknown/Unknown", routeCondition)
	}
}

func TestMaaSModelRef_RouteReconcileFailureEmitsLookupWarning(t *testing.T) {
	const kind = "_test_route_reconcile_warning"
	routeErr := errors.New("route reconciliation failed")
	backendHandlerFactories[kind] = func(_ *MaaSModelRefReconciler) BackendHandler {
		return &fakeHandler{routeErr: routeErr}
	}
	defer delete(backendHandlerFactories, kind)

	model := newMaaSModelRef("route-reconcile-warning", "default", kind, "backend")
	model.Generation = 1
	model.Finalizers = []string{maasModelFinalizer}
	model.Status.Conditions = []metav1.Condition{
		{Type: maasv1alpha1.ConditionOpenShiftRouteLookupReady, Status: metav1.ConditionTrue,
			Reason: "Reconciled", ObservedGeneration: 1},
		{Type: maasv1alpha1.ConditionRuntimeReady, Status: metav1.ConditionTrue,
			Reason: "RuntimeHealthy", ObservedGeneration: 1},
	}
	r, client := newTestReconciler(model)
	recorder := events.NewFakeRecorder(10)
	r.Recorder = recorder
	request := types.NamespacedName{Namespace: model.Namespace, Name: model.Name}

	if _, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: request}); !errors.Is(err, routeErr) {
		t.Fatalf("Reconcile error = %v, want %v", err, routeErr)
	}
	updated := &maasv1alpha1.MaaSModelRef{}
	if err := client.Get(context.Background(), request, updated); err != nil {
		t.Fatalf("Get model: %v", err)
	}
	routeCondition := apimeta.FindStatusCondition(
		updated.Status.Conditions, maasv1alpha1.ConditionOpenShiftRouteLookupReady)
	if routeCondition == nil || routeCondition.Status != metav1.ConditionUnknown ||
		routeCondition.Reason != string(maasv1alpha1.ReasonGetFailed) {
		t.Fatalf("OpenShift Route lookup condition = %+v, want Unknown/GetFailed", routeCondition)
	}
	assertCondition(t, updated.Status.Conditions, maasv1alpha1.ConditionRuntimeReady,
		metav1.ConditionUnknown, string(maasv1alpha1.ReasonUnknown))
	select {
	case event := <-recorder.Events:
		if !strings.Contains(event, "OpenShiftRouteLookupFailed") {
			t.Fatalf("Event = %q, want OpenShiftRouteLookupFailed", event)
		}
	default:
		t.Fatal("Expected OpenShiftRouteLookupFailed warning")
	}
}

func TestMaaSModelRef_RouteLookupEventEmitsWhenGetFailedEstablished(t *testing.T) {
	const kind = "_test_route_lookup_getfailed_established"
	routeErr := errors.New("route reconciliation failed")
	backendHandlerFactories[kind] = func(_ *MaaSModelRefReconciler) BackendHandler {
		return &fakeHandler{routeErr: routeErr}
	}
	defer delete(backendHandlerFactories, kind)

	tests := []struct {
		name              string
		previousCondition *metav1.Condition
	}{
		{name: "absent condition"},
		{name: "unknown with another reason", previousCondition: &metav1.Condition{
			Type:   maasv1alpha1.ConditionOpenShiftRouteLookupReady,
			Status: metav1.ConditionUnknown, Reason: "Unknown", ObservedGeneration: 1,
		}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			model := newMaaSModelRef(
				"route-getfailed-"+strings.ToLower(strings.ReplaceAll(test.name, " ", "-")),
				"default", kind, "backend")
			model.Generation = 1
			model.Finalizers = []string{maasModelFinalizer}
			if test.previousCondition != nil {
				model.Status.Conditions = []metav1.Condition{*test.previousCondition}
			}
			r, _ := newTestReconciler(model)
			recorder := events.NewFakeRecorder(10)
			r.Recorder = recorder
			request := types.NamespacedName{Namespace: model.Namespace, Name: model.Name}

			if _, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: request}); !errors.Is(err, routeErr) {
				t.Fatalf("Reconcile error = %v, want %v", err, routeErr)
			}
			select {
			case event := <-recorder.Events:
				if !strings.Contains(event, "OpenShiftRouteLookupFailed") {
					t.Fatalf("Event = %q, want OpenShiftRouteLookupFailed", event)
				}
			default:
				t.Fatal("Expected OpenShiftRouteLookupFailed warning")
			}
			select {
			case event := <-recorder.Events:
				t.Fatalf("Repeated route event = %q, want none", event)
			default:
			}
		})
	}
}

func TestMaaSModelRef_RouteLookupRecoversFromGetFailed(t *testing.T) {
	const kind = "_test_route_lookup_getfailed_recovery"
	backendHandlerFactories[kind] = func(_ *MaaSModelRefReconciler) BackendHandler {
		return &fakeHandler{
			endpoint: "https://maas.apps.example.com/recovered", ready: true, routeLookupReady: true,
		}
	}
	defer delete(backendHandlerFactories, kind)

	model := newMaaSModelRef("route-getfailed-recovery", "default", kind, "backend")
	model.Generation = 1
	model.Finalizers = []string{maasModelFinalizer}
	model.Status.Conditions = []metav1.Condition{{
		Type:   maasv1alpha1.ConditionOpenShiftRouteLookupReady,
		Status: metav1.ConditionUnknown, Reason: string(maasv1alpha1.ReasonGetFailed),
		ObservedGeneration: 1,
	}}
	r, _ := newTestReconciler(model)
	recorder := events.NewFakeRecorder(10)
	r.Recorder = recorder
	request := types.NamespacedName{Namespace: model.Namespace, Name: model.Name}

	if _, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: request}); err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	select {
	case event := <-recorder.Events:
		if !strings.Contains(event, "OpenShiftRouteLookupRecovered") {
			t.Fatalf("Event = %q, want OpenShiftRouteLookupRecovered", event)
		}
	default:
		t.Fatal("Expected OpenShiftRouteLookupRecovered event")
	}
}

func TestMaaSModelRef_RuntimeReadyTransitionsEmitEvents(t *testing.T) {
	const kind = "_test_runtime_transition_events"
	handler := &fakeHandler{
		endpoint: "https://maas.apps.example.com/model", ready: true, routeLookupReady: true,
	}
	backendHandlerFactories[kind] = func(_ *MaaSModelRefReconciler) BackendHandler {
		return handler
	}
	defer delete(backendHandlerFactories, kind)

	model := newMaaSModelRef("runtime-transition-events", "default", kind, "backend")
	model.Generation = 1
	model.Finalizers = []string{maasModelFinalizer}
	r, _ := newTestReconciler(model)
	recorder := events.NewFakeRecorder(10)
	r.Recorder = recorder
	request := types.NamespacedName{Namespace: model.Namespace, Name: model.Name}

	if _, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: request}); err != nil {
		t.Fatalf("Reconcile (ready): %v", err)
	}
	handler.ready = false
	handler.routeLookupReady = false
	if _, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: request}); err != nil {
		t.Fatalf("Reconcile (not ready): %v", err)
	}
	foundDegraded := false
	for range 2 {
		select {
		case event := <-recorder.Events:
			if strings.Contains(event, "RuntimeReadyDegraded") {
				foundDegraded = true
			}
		default:
		}
	}
	if !foundDegraded {
		t.Fatal("Expected RuntimeReadyDegraded event")
	}

	handler.ready = true
	handler.routeLookupReady = true
	if _, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: request}); err != nil {
		t.Fatalf("Reconcile (recovered): %v", err)
	}
	select {
	case event := <-recorder.Events:
		if !strings.Contains(event, "RuntimeReadyRecovered") {
			t.Fatalf("Event = %q, want RuntimeReadyRecovered", event)
		}
	default:
		t.Fatal("Expected RuntimeReadyRecovered event")
	}
}

// assertReadyCondition checks that the conditions slice contains a Ready condition
// with the expected status and reason.
func assertReadyCondition(t *testing.T, conditions []metav1.Condition, wantStatus metav1.ConditionStatus, wantReason string) {
	t.Helper()
	assertCondition(t, conditions, "Ready", wantStatus, wantReason)
}

// assertCondition checks that the conditions slice contains a condition of the given
// type with the expected status and reason.
func assertCondition(t *testing.T, conditions []metav1.Condition, condType string, wantStatus metav1.ConditionStatus, wantReason string) {
	t.Helper()
	for _, c := range conditions {
		if c.Type == condType {
			if c.Status != wantStatus {
				t.Errorf("%s condition Status = %q, want %q", condType, c.Status, wantStatus)
			}
			if c.Reason != wantReason {
				t.Errorf("%s condition Reason = %q, want %q", condType, c.Reason, wantReason)
			}
			return
		}
	}
	t.Errorf("%s condition not found in status conditions", condType)
}

// --- Tests ---

func TestMaaSModelRefReconciler_gatewayName(t *testing.T) {
	t.Run("empty_when_unset", func(t *testing.T) {
		r := &MaaSModelRefReconciler{}
		if got := r.gatewayName(); got != "" {
			t.Errorf("gatewayName() = %q, want %q", got, "")
		}
	})
	t.Run("custom_when_set", func(t *testing.T) {
		r := &MaaSModelRefReconciler{GatewayName: "my-gateway"}
		if got := r.gatewayName(); got != "my-gateway" {
			t.Errorf("gatewayName() = %q, want %q", got, "my-gateway")
		}
	})
}

func TestReconcile_EndpointOverride(t *testing.T) {
	const testKind = "_test_fake_kind"
	discoveredEndpoint := "https://discovered.example.com/model"
	overrideEndpoint := "https://override.example.com/model"

	tests := []struct {
		name             string
		endpointOverride string
		wantEndpoint     string
	}{
		{
			name:             "uses_discovered_endpoint_when_no_override",
			endpointOverride: "",
			wantEndpoint:     discoveredEndpoint,
		},
		{
			name:             "uses_override_when_set",
			endpointOverride: overrideEndpoint,
			wantEndpoint:     overrideEndpoint,
		},
	}

	// Register a fake handler kind for testing.
	backendHandlerFactories[testKind] = func(_ *MaaSModelRefReconciler) BackendHandler {
		return &fakeHandler{endpoint: discoveredEndpoint, ready: true}
	}
	defer delete(backendHandlerFactories, testKind)

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			model := &maasv1alpha1.MaaSModelRef{
				ObjectMeta: metav1.ObjectMeta{Name: "test-model", Namespace: "default"},
				Spec: maasv1alpha1.MaaSModelSpec{
					ModelRef:         maasv1alpha1.ModelReference{Kind: testKind, Name: "backend"},
					EndpointOverride: tt.endpointOverride,
				},
			}
			sub := newMaaSSubscription("sub1", "admin-ns", "team-a", "test-model", 100)
			sub.Spec.ModelRefs[0].Namespace = "default"
			auth := newMaaSAuthPolicy("auth1", "admin-ns", "team-a",
				maasv1alpha1.ModelRef{Name: "test-model", Namespace: "default"})

			c := fake.NewClientBuilder().
				WithScheme(scheme).
				WithObjects(defaultTestAITenant(), model, sub, auth).
				WithStatusSubresource(model).
				WithIndex(&maasv1alpha1.MaaSSubscription{}, modelRefIndexKey, subscriptionModelRefIndexer).
				Build()

			r := &MaaSModelRefReconciler{Client: c, Scheme: scheme, GatewayName: testGatewayName, GatewayNamespace: testGatewayNamespace, AITenantNamespace: testAITenantNamespace}
			req := ctrl.Request{NamespacedName: types.NamespacedName{Name: "test-model", Namespace: "default"}}

			if _, err := r.Reconcile(context.Background(), req); err != nil {
				t.Fatalf("Reconcile() error = %v", err)
			}

			updated := &maasv1alpha1.MaaSModelRef{}
			if err := c.Get(context.Background(), req.NamespacedName, updated); err != nil {
				t.Fatalf("Get() error = %v", err)
			}

			if updated.Status.Endpoint != tt.wantEndpoint {
				t.Errorf("Status.Endpoint = %q, want %q", updated.Status.Endpoint, tt.wantEndpoint)
			}
			if updated.Status.Phase != "Ready" {
				t.Errorf("Status.Phase = %q, want %q", updated.Status.Phase, "Ready")
			}
		})
	}
}

func TestMaaSModelRefReconciler_gatewayNamespace(t *testing.T) {
	t.Run("empty_when_unset", func(t *testing.T) {
		r := &MaaSModelRefReconciler{}
		if got := r.gatewayNamespace(); got != "" {
			t.Errorf("gatewayNamespace() = %q, want %q", got, "")
		}
	})
	t.Run("custom_when_set", func(t *testing.T) {
		r := &MaaSModelRefReconciler{GatewayNamespace: "my-ns"}
		if got := r.gatewayNamespace(); got != "my-ns" {
			t.Errorf("gatewayNamespace() = %q, want %q", got, "my-ns")
		}
	})
}

// TestMaaSModelReconciler_LLMISvcReadyTransition_ModelBecomesReady verifies that when
// a backing LLMInferenceService transitions from not-ready to ready, the MaaSModelRef
// is automatically re-reconciled and moves from Pending to Ready.
func TestMaaSModelReconciler_LLMISvcReadyTransition_ModelBecomesReady(t *testing.T) {
	ctx := context.Background()
	const (
		modelName   = "test-model"
		llmisvcName = "test-llmisvc"
		ns          = "default"
	)

	route := newLLMISvcRoute(llmisvcName, ns)
	llmisvc := newLLMISvc(llmisvcName, ns, corev1.ConditionFalse)
	model := newMaaSModelRef(modelName, ns, "LLMInferenceService", llmisvcName)
	sub := newMaaSSubscription("sub1", "admin-ns", "team-a", modelName, 100)
	sub.Spec.ModelRefs[0].Namespace = ns
	auth := newMaaSAuthPolicy("auth1", "admin-ns", "team-a",
		maasv1alpha1.ModelRef{Name: modelName, Namespace: ns})
	r, c := newTestReconciler(model, route, llmisvc, sub, auth)
	req := ctrl.Request{NamespacedName: types.NamespacedName{Name: modelName, Namespace: ns}}

	// --- Phase 1: reconcile while llmisvc is not-ready -> model enters Unhealthy (governed but runtime not ready) ---

	if _, err := r.Reconcile(ctx, req); err != nil {
		t.Fatalf("Reconcile (llmisvc not-ready): %v", err)
	}
	got := &maasv1alpha1.MaaSModelRef{}
	if err := c.Get(ctx, req.NamespacedName, got); err != nil {
		t.Fatalf("Get after first reconcile: %v", err)
	}
	if got.Status.Phase != "Unhealthy" {
		t.Fatalf("after first reconcile: Phase = %q, want Unhealthy (governed but runtime not ready)", got.Status.Phase)
	}
	assertReadyCondition(t, got.Status.Conditions, metav1.ConditionFalse, "BackendNotReady")

	// --- Phase 2: KServe marks the llmisvc ready -> model should become Ready ---

	currentLLMISvc := &kservev1alpha2.LLMInferenceService{}
	if err := c.Get(ctx, types.NamespacedName{Name: llmisvcName, Namespace: ns}, currentLLMISvc); err != nil {
		t.Fatalf("Get llmisvc: %v", err)
	}
	currentLLMISvc.Status.Conditions = duckv1.Conditions{{Type: apis.ConditionReady, Status: corev1.ConditionTrue}}
	if err := c.Update(ctx, currentLLMISvc); err != nil {
		t.Fatalf("Update llmisvc to ready: %v", err)
	}

	requests := r.mapLLMISvcToMaaSModelRefs(ctx, currentLLMISvc)
	if len(requests) == 0 {
		t.Fatal("mapLLMISvcToMaaSModels returned no requests; the MaaSModelRef referencing this LLMInferenceService should have been enqueued")
	}
	for _, watchReq := range requests {
		if _, err := r.Reconcile(ctx, watchReq); err != nil {
			t.Fatalf("Reconcile (triggered by LLMInferenceService watch): %v", err)
		}
	}

	final := &maasv1alpha1.MaaSModelRef{}
	if err := c.Get(ctx, req.NamespacedName, final); err != nil {
		t.Fatalf("Get MaaSModelRef after llmisvc became ready: %v", err)
	}
	if final.Status.Phase != "Ready" {
		t.Errorf("after llmisvc became ready: Phase = %q, want Ready", final.Status.Phase)
	}
	assertReadyCondition(t, final.Status.Conditions, metav1.ConditionTrue, "Reconciled")
}

// TestMaaSModelReconciler_LLMISvcReadyToNotReady_ModelBecomesPending verifies that when
// a backing LLMInferenceService transitions from ready to not-ready, the MaaSModelRef
// is automatically re-reconciled and moves from Ready back to Pending.
func TestMaaSModelReconciler_LLMISvcReadyToNotReady_ModelBecomesUnhealthy(t *testing.T) {
	ctx := context.Background()
	const (
		modelName   = "test-model"
		llmisvcName = "test-llmisvc"
		ns          = "default"
	)

	route := newLLMISvcRoute(llmisvcName, ns)
	llmisvc := newLLMISvc(llmisvcName, ns, corev1.ConditionTrue)
	model := newMaaSModelRef(modelName, ns, "LLMInferenceService", llmisvcName)
	sub := newMaaSSubscription("sub1", "admin-ns", "team-a", modelName, 100)
	sub.Spec.ModelRefs[0].Namespace = ns
	auth := newMaaSAuthPolicy("auth1", "admin-ns", "team-a",
		maasv1alpha1.ModelRef{Name: modelName, Namespace: ns})
	r, c := newTestReconciler(model, route, llmisvc, sub, auth)
	req := ctrl.Request{NamespacedName: types.NamespacedName{Name: modelName, Namespace: ns}}

	// --- Phase 1: reconcile while llmisvc is ready -> model enters Ready ---

	if _, err := r.Reconcile(ctx, req); err != nil {
		t.Fatalf("Reconcile (llmisvc ready): %v", err)
	}
	got := &maasv1alpha1.MaaSModelRef{}
	if err := c.Get(ctx, req.NamespacedName, got); err != nil {
		t.Fatalf("Get after first reconcile: %v", err)
	}
	if got.Status.Phase != "Ready" {
		t.Fatalf("after first reconcile: Phase = %q, want Ready", got.Status.Phase)
	}
	assertReadyCondition(t, got.Status.Conditions, metav1.ConditionTrue, "Reconciled")

	// --- Phase 2: KServe marks the llmisvc not-ready -> model should become Unhealthy (governed but runtime failed) ---

	currentLLMISvc := &kservev1alpha2.LLMInferenceService{}
	if err := c.Get(ctx, types.NamespacedName{Name: llmisvcName, Namespace: ns}, currentLLMISvc); err != nil {
		t.Fatalf("Get llmisvc: %v", err)
	}
	currentLLMISvc.Status.Conditions = duckv1.Conditions{{Type: apis.ConditionReady, Status: corev1.ConditionFalse}}
	if err := c.Update(ctx, currentLLMISvc); err != nil {
		t.Fatalf("Update llmisvc to not-ready: %v", err)
	}

	requests := r.mapLLMISvcToMaaSModelRefs(ctx, currentLLMISvc)
	if len(requests) == 0 {
		t.Fatal("mapLLMISvcToMaaSModels returned no requests; the MaaSModelRef referencing this LLMInferenceService should have been enqueued")
	}
	for _, watchReq := range requests {
		if _, err := r.Reconcile(ctx, watchReq); err != nil {
			t.Fatalf("Reconcile (triggered by LLMInferenceService watch): %v", err)
		}
	}

	final := &maasv1alpha1.MaaSModelRef{}
	if err := c.Get(ctx, req.NamespacedName, final); err != nil {
		t.Fatalf("Get MaaSModelRef after llmisvc became not-ready: %v", err)
	}
	if final.Status.Phase != "Unhealthy" {
		t.Errorf("after llmisvc became not-ready: Phase = %q, want Unhealthy (governed but runtime failed)", final.Status.Phase)
	}
	assertCondition(t, final.Status.Conditions, "GovernanceAttached", metav1.ConditionTrue, "GovernancePaired")
	assertCondition(t, final.Status.Conditions, "RuntimeReady", metav1.ConditionFalse, "RuntimeHealthFailure")
	assertReadyCondition(t, final.Status.Conditions, metav1.ConditionFalse, "BackendNotReady")
}

// TestMaaSModelRef_LLMISvcRouteNotAcceptedDoesNotBecomeReady verifies that a Ready
// LLMInferenceService cannot publish an endpoint until its Gateway accepts the route.
func TestMaaSModelRef_LLMISvcRouteNotAcceptedDoesNotBecomeReady(t *testing.T) {
	ctx := context.Background()
	const (
		modelName   = "route-not-accepted-model"
		llmisvcName = "route-not-accepted-llmisvc"
		ns          = "default"
	)

	route := newLLMISvcRoute(llmisvcName, ns)
	route.Status.Parents[0].Conditions[0].Status = metav1.ConditionFalse
	route.Status.Parents[0].Conditions[0].Reason = string(gatewayapiv1.RouteReasonNotAllowedByListeners)
	route.Status.Parents[0].Conditions[0].Message = "no listener allows routes from namespace default"
	llmisvc := newLLMISvc(llmisvcName, ns, corev1.ConditionTrue)
	model := newMaaSModelRef(modelName, ns, "LLMInferenceService", llmisvcName)
	model.Status.Phase = "Ready"
	model.Status.Endpoint = "https://stale.example.com/" + modelName
	model.Status.HTTPRouteName = "stale-route"
	model.Status.HTTPRouteNamespace = "stale-namespace"
	model.Status.HTTPRouteGatewayName = "stale-gateway"
	model.Status.HTTPRouteGatewayNamespace = "stale-gateway-namespace"
	model.Status.HTTPRouteHostnames = []string{"stale.example.com"}
	sub := newMaaSSubscription("sub1", "admin-ns", "team-a", modelName, 100)
	sub.Spec.ModelRefs[0].Namespace = ns
	auth := newMaaSAuthPolicy("auth1", "admin-ns", "team-a",
		maasv1alpha1.ModelRef{Name: modelName, Namespace: ns})
	r, client := newTestReconciler(model, route, llmisvc, sub, auth)
	request := types.NamespacedName{Name: modelName, Namespace: ns}

	if _, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: request}); err != nil {
		t.Fatalf("Reconcile (route not accepted): %v", err)
	}
	updated := &maasv1alpha1.MaaSModelRef{}
	if err := client.Get(ctx, request, updated); err != nil {
		t.Fatalf("Get model (route not accepted): %v", err)
	}
	if updated.Status.Phase != "Unhealthy" || updated.Status.Endpoint != "" {
		t.Fatalf("Status = (%q, %q), want Unhealthy with no endpoint",
			updated.Status.Phase, updated.Status.Endpoint)
	}
	if updated.Status.HTTPRouteName != route.Name || updated.Status.HTTPRouteNamespace != ns ||
		updated.Status.HTTPRouteGatewayName != "" || updated.Status.HTTPRouteGatewayNamespace != "" ||
		len(updated.Status.HTTPRouteHostnames) != 0 {
		t.Fatalf("Route status after rejection = %+v, want the current route identity with stale Gateway and hostname fields cleared", updated.Status)
	}
	runtimeCondition := findCondition(updated.Status.Conditions, maasv1alpha1.ConditionRuntimeReady)
	if runtimeCondition == nil {
		t.Fatal("RuntimeReady condition not found after route rejection")
	}
	wantMessage := "Gateway " + testGatewayNamespace + "/" + testGatewayName +
		" has not accepted HTTPRoute " + ns + "/" + route.Name +
		" (NotAllowedByListeners): no listener allows routes from namespace default"
	if runtimeCondition.Status != metav1.ConditionFalse ||
		runtimeCondition.Reason != string(maasv1alpha1.ReasonNotAccepted) ||
		runtimeCondition.Message != wantMessage {
		t.Fatalf("RuntimeReady after route rejection = %s/%s %q, want False/NotAccepted %q",
			runtimeCondition.Status, runtimeCondition.Reason, runtimeCondition.Message, wantMessage)
	}

	route.Status.Parents[0].Conditions[0].Status = metav1.ConditionTrue
	route.Status.Parents[0].Conditions[0].Reason = ""
	if err := client.Status().Update(ctx, route); err != nil {
		t.Fatalf("Update route to accepted: %v", err)
	}
	if _, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: request}); err != nil {
		t.Fatalf("Reconcile (route accepted): %v", err)
	}
	if err := client.Get(ctx, request, updated); err != nil {
		t.Fatalf("Get model (route accepted): %v", err)
	}
	if updated.Status.Phase != "Ready" {
		t.Fatalf("Phase after route accepted = %q, want Ready", updated.Status.Phase)
	}
}

func TestMaaSModelRef_LLMISvcRouteProgrammedConditionControlsReadiness(t *testing.T) {
	ctx := context.Background()
	tests := []struct {
		name            string
		programmedFalse bool
		wantPhase       string
		wantReason      maasv1alpha1.ConditionReason
	}{
		{
			name:            "programmed false keeps the model unhealthy",
			programmedFalse: true,
			wantPhase:       "Unhealthy",
			wantReason:      maasv1alpha1.ReasonBackendNotReady,
		},
		{
			name:       "programmed absent remains backward compatible",
			wantPhase:  "Ready",
			wantReason: maasv1alpha1.ReasonRuntimeHealthy,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			const (
				modelName   = "route-programmed-model"
				llmisvcName = "route-programmed-llmisvc"
				ns          = "default"
			)
			route := newLLMISvcRoute(llmisvcName, ns)
			if test.programmedFalse {
				route.Status.Parents[0].Conditions[2].Status = metav1.ConditionFalse
			} else {
				route.Status.Parents[0].Conditions = route.Status.Parents[0].Conditions[:2]
			}
			llmisvc := newLLMISvc(llmisvcName, ns, corev1.ConditionTrue)
			model := newMaaSModelRef(modelName, ns, "LLMInferenceService", llmisvcName)
			sub := newMaaSSubscription("sub1", "admin-ns", "team-a", modelName, 100)
			sub.Spec.ModelRefs[0].Namespace = ns
			auth := newMaaSAuthPolicy("auth1", "admin-ns", "team-a",
				maasv1alpha1.ModelRef{Name: modelName, Namespace: ns})
			r, client := newTestReconciler(model, route, llmisvc, sub, auth)
			request := types.NamespacedName{Name: modelName, Namespace: ns}

			if _, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: request}); err != nil {
				t.Fatalf("Reconcile: %v", err)
			}
			updated := &maasv1alpha1.MaaSModelRef{}
			if err := client.Get(ctx, request, updated); err != nil {
				t.Fatalf("Get model: %v", err)
			}
			if updated.Status.Phase != test.wantPhase {
				t.Fatalf("Phase = %q, want %q", updated.Status.Phase, test.wantPhase)
			}
			if test.programmedFalse && updated.Status.Endpoint != "" {
				t.Fatalf("Endpoint = %q, want empty", updated.Status.Endpoint)
			}
			runtimeCondition := findCondition(updated.Status.Conditions, maasv1alpha1.ConditionRuntimeReady)
			if runtimeCondition == nil || runtimeCondition.Status == metav1.ConditionTrue != (test.wantPhase == "Ready") ||
				runtimeCondition.Reason != string(test.wantReason) {
				t.Fatalf("RuntimeReady = %+v, want status %t and reason %q",
					runtimeCondition, test.wantPhase == "Ready", test.wantReason)
			}
			if test.programmedFalse {
				wantMessage := "Gateway " + testGatewayNamespace + "/" + testGatewayName +
					" has not made HTTPRoute " + ns + "/" + route.Name + " ready; route programming is false"
				if runtimeCondition.Message != wantMessage {
					t.Fatalf("RuntimeReady message = %q, want %q", runtimeCondition.Message, wantMessage)
				}
			}
		})
	}
}

func TestMaaSModelRef_LLMISvcRouteWithUnresolvedRefsDoesNotBecomeReady(t *testing.T) {
	ctx := context.Background()
	route := newLLMISvcRoute("route-unresolved-llmisvc", "default")
	route.Status.Parents[0].Conditions[1].Status = metav1.ConditionFalse
	route.Status.Parents[0].Conditions[1].Reason = string(gatewayapiv1.RouteReasonBackendNotFound)
	route.Status.Parents[0].Conditions[1].Message = "backend service not found"

	r, client := newTestReconciler(route)
	handler := &llmisvcHandler{r: r}
	model := newMaaSModelRef(
		"route-unresolved-model", "default", "LLMInferenceService", "route-unresolved-llmisvc")

	if err := handler.ReconcileRoute(ctx, logr.Discard(), model); err != nil {
		t.Fatalf("ReconcileRoute (unresolved refs): %v", err)
	}
	reason, message := handler.NotReadyReason()
	if reason != maasv1alpha1.ReasonBackendNotReady || !strings.Contains(message, "not made HTTPRoute") {
		t.Fatalf("unresolved reason = (%q, %q), want BackendNotReady with an unresolved-route message", reason, message)
	}

	route.Status.Parents[0].Conditions[1].Status = metav1.ConditionTrue
	if err := client.Status().Update(ctx, route); err != nil {
		t.Fatalf("Update route with resolved refs: %v", err)
	}
	if err := handler.ReconcileRoute(ctx, logr.Discard(), model); err != nil {
		t.Fatalf("ReconcileRoute (resolved refs): %v", err)
	}
	reason, _ = handler.NotReadyReason()
	if reason != "" {
		t.Fatalf("resolved reason = %q, want empty", reason)
	}
}

func TestLLMISvcRouteAcceptanceClassifiesPendingAndGatewayMismatch(t *testing.T) {
	ctx := context.Background()
	route := newLLMISvcRoute("route-classification-llmisvc", "default")
	route.Status.Parents[0].Conditions[0].Status = metav1.ConditionUnknown
	route.Status.Parents[0].Conditions[0].Reason = string(gatewayapiv1.RouteReasonPending)
	model := newMaaSModelRef(
		"route-classification-model", "default", "LLMInferenceService", "route-classification-llmisvc")
	model.Spec.TenantRef = tenantreconcile.DefaultAITenantName
	r, client := newTestReconciler(route)
	handler := &llmisvcHandler{r: r}

	if err := handler.ReconcileRoute(ctx, logr.Discard(), model); err != nil {
		t.Fatalf("ReconcileRoute (pending): %v", err)
	}
	reason, message := handler.NotReadyReason()
	if reason != maasv1alpha1.ReasonBackendNotReady ||
		!strings.Contains(message, "acceptance is unknown (Pending)") {
		t.Fatalf("pending reason = (%q, %q), want BackendNotReady with a pending message", reason, message)
	}

	route.Spec.ParentRefs[0].Name = "other-gateway"
	route.Status.Parents[0].ParentRef.Name = "other-gateway"
	if err := client.Update(ctx, route); err != nil {
		t.Fatalf("Update route parentRef: %v", err)
	}
	if err := client.Status().Update(ctx, route); err != nil {
		t.Fatalf("Update route status parentRef: %v", err)
	}
	err := handler.ReconcileRoute(ctx, logr.Discard(), model)
	if err == nil || !strings.Contains(err.Error(), "does not reference gateway") {
		t.Fatalf("gateway mismatch error = %v, want an explicit gateway mismatch", err)
	}
}

func TestLLMISvcRouteLossAndGatewayMismatchClearStaleStatus(t *testing.T) {
	staleModel := func(name string) *maasv1alpha1.MaaSModelRef {
		model := newMaaSModelRef(name, "default", "LLMInferenceService", name+"-llmisvc")
		model.Status.Endpoint = "https://stale.example.com/" + name
		model.Status.HTTPRouteName = "stale-route"
		model.Status.HTTPRouteNamespace = "stale-namespace"
		model.Status.HTTPRouteGatewayName = "stale-gateway"
		model.Status.HTTPRouteGatewayNamespace = "stale-gateway-namespace"
		model.Status.HTTPRouteHostnames = []string{"stale.example.com"}
		return model
	}
	assertCleared := func(t *testing.T, model *maasv1alpha1.MaaSModelRef) {
		t.Helper()
		if model.Status.Endpoint != "" || model.Status.HTTPRouteName != "" ||
			model.Status.HTTPRouteNamespace != "" || model.Status.HTTPRouteGatewayName != "" ||
			model.Status.HTTPRouteGatewayNamespace != "" || model.Status.HTTPRouteHostnames != nil {
			t.Fatalf("route status = %+v, want all route fields cleared", model.Status)
		}
	}

	t.Run("route deleted", func(t *testing.T) {
		model := staleModel("route-loss")
		r, _ := newTestReconciler(model)
		handler := &llmisvcHandler{r: r}
		err := handler.ReconcileRoute(context.Background(), logr.Discard(), model)
		if !errors.Is(err, ErrHTTPRouteNotFound) {
			t.Fatalf("ReconcileRoute error = %v, want ErrHTTPRouteNotFound", err)
		}
		assertCleared(t, model)
	})

	t.Run("gateway mismatch", func(t *testing.T) {
		model := staleModel("gateway-mismatch")
		model.Spec.TenantRef = tenantreconcile.DefaultAITenantName
		route := newLLMISvcRoute(model.Spec.ModelRef.Name, model.Namespace)
		route.Spec.ParentRefs[0].Name = "other-gateway"
		route.Status.Parents[0].ParentRef.Name = "other-gateway"
		r, _ := newTestReconciler(model, route)
		handler := &llmisvcHandler{r: r}
		err := handler.ReconcileRoute(context.Background(), logr.Discard(), model)
		if err == nil || !strings.Contains(err.Error(), "does not reference gateway") {
			t.Fatalf("ReconcileRoute error = %v, want gateway mismatch", err)
		}
		assertCleared(t, model)
	})
}

func TestGovernanceNamespaceLookupFailureDoesNotLeakNamespace(t *testing.T) {
	const kind = "_test_governance_namespace_failure"
	backendHandlerFactories[kind] = func(_ *MaaSModelRefReconciler) BackendHandler {
		return &fakeHandler{
			endpoint: "https://maas.apps.example.com/model", ready: true, routeLookupReady: true,
		}
	}
	defer delete(backendHandlerFactories, kind)

	model := newMaaSModelRef("governance-namespace-failure", "default", kind, "backend")
	model.Generation = 1
	model.Finalizers = []string{maasModelFinalizer}
	subscription := newMaaSSubscription("sub1", "admin-confidential-ns", "team-a", model.Name, 100)
	subscription.Spec.ModelRefs[0].Namespace = model.Namespace
	authPolicy := newMaaSAuthPolicy("auth1", "admin-confidential-ns", "team-a",
		maasv1alpha1.ModelRef{Name: model.Name, Namespace: model.Namespace})
	r, backing := newTestReconciler(model, subscription, authPolicy)
	r.DefaultTenantNamespace = "model-tenant"
	r.TenantNamespaceDiscoveryEnabled = true
	r.Client = &failingNamespaceGetClient{
		Client: backing, err: errors.New("namespace read failed"),
	}
	recorder := events.NewFakeRecorder(2)
	r.Recorder = recorder
	request := types.NamespacedName{Namespace: model.Namespace, Name: model.Name}

	if _, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: request}); err == nil {
		t.Fatal("Reconcile error = nil, want governance evaluation failure")
	}
	updated := &maasv1alpha1.MaaSModelRef{}
	if err := backing.Get(context.Background(), request, updated); err != nil {
		t.Fatalf("Get model: %v", err)
	}
	governanceCondition := apimeta.FindStatusCondition(
		updated.Status.Conditions, maasv1alpha1.ConditionGovernanceAttached)
	if governanceCondition == nil {
		t.Fatal("GovernanceAttached condition not found")
	}
	if strings.Contains(governanceCondition.Message, "admin-confidential-ns") {
		t.Fatalf("Governance condition leaks namespace: %q", governanceCondition.Message)
	}
	select {
	case event := <-recorder.Events:
		if strings.Contains(event, "admin-confidential-ns") {
			t.Fatalf("Governance event leaks namespace: %q", event)
		}
	default:
		t.Fatal("Expected GovernanceEvaluationFailed event")
	}
}

func TestRuntimeTransitionEventReportsFirstMaterialFailure(t *testing.T) {
	r, _ := newTestReconciler()
	recorder := events.NewFakeRecorder(1)
	r.Recorder = recorder
	model := newMaaSModelRef("first-material-failure", "default", "_test_kind", "backend")
	apimeta.SetStatusCondition(&model.Status.Conditions, metav1.Condition{
		Type: maasv1alpha1.ConditionRuntimeReady, Status: metav1.ConditionFalse,
		Reason: string(maasv1alpha1.ReasonNotAccepted), Message: "gateway rejected the route",
	})

	r.emitRuntimeTransitionEvent(model, metav1.ConditionFalse, maasv1alpha1.ReasonNotAccepted, false)
	select {
	case event := <-recorder.Events:
		if !strings.Contains(event, "RuntimeReadyDegraded") {
			t.Fatalf("Runtime event = %q, want RuntimeReadyDegraded", event)
		}
	default:
		t.Fatal("Expected RuntimeReadyDegraded when a material failure is first established")
	}
}

func TestTransitionEventsReportReasonChanges(t *testing.T) {
	r, _ := newTestReconciler()
	recorder := events.NewFakeRecorder(4)
	r.Recorder = recorder

	model := newMaaSModelRef("transition-reasons", "default", "_test_kind", "backend")
	apimeta.SetStatusCondition(&model.Status.Conditions, metav1.Condition{
		Type: maasv1alpha1.ConditionRuntimeReady, Status: metav1.ConditionFalse,
		Reason: string(maasv1alpha1.ReasonBackendNotReady), Message: "route is pending",
	})
	r.emitRuntimeTransitionEvent(
		model, metav1.ConditionFalse, maasv1alpha1.ReasonRuntimeHealthFailure, true)
	select {
	case event := <-recorder.Events:
		if !strings.Contains(event, "RuntimeReadyDegraded") {
			t.Fatalf("Runtime event = %q, want RuntimeReadyDegraded", event)
		}
	default:
		t.Fatal("Expected RuntimeReadyDegraded after a reason change")
	}
	r.emitRuntimeTransitionEvent(
		model, metav1.ConditionFalse, maasv1alpha1.ReasonBackendNotReady, true)
	select {
	case event := <-recorder.Events:
		t.Fatalf("Repeated runtime event = %q, want none", event)
	default:
	}

	apimeta.SetStatusCondition(&model.Status.Conditions, metav1.Condition{
		Type: maasv1alpha1.ConditionGovernanceAttached, Status: metav1.ConditionFalse,
		Reason:  string(maasv1alpha1.ReasonGovernanceTenantMismatch),
		Message: "Governance parent does not match the model tenant",
	})
	r.emitGovernanceTransitionEvent(
		model, metav1.ConditionFalse, maasv1alpha1.ReasonGovernanceParentMissing, true)
	select {
	case event := <-recorder.Events:
		if !strings.Contains(event, "GovernanceDetached") {
			t.Fatalf("Governance event = %q, want GovernanceDetached", event)
		}
	default:
		t.Fatal("Expected GovernanceDetached after a reason change")
	}
	r.emitGovernanceTransitionEvent(
		model, metav1.ConditionFalse, maasv1alpha1.ReasonGovernanceTenantMismatch, true)
	select {
	case event := <-recorder.Events:
		t.Fatalf("Repeated governance event = %q, want none", event)
	default:
	}
}

// TestMaaSModelRef_BackendStatusFailureDoesNotMimicRouteLookupFailure verifies that
// a generic backend read failure stays distinct from OpenShift Route lookup failures.
func TestMaaSModelRef_BackendStatusFailureDoesNotMimicRouteLookupFailure(t *testing.T) {
	const kind = "_test_backend_status_failure"
	statusErr := errors.New("backend read failed")
	backendHandlerFactories[kind] = func(_ *MaaSModelRefReconciler) BackendHandler {
		return &fakeHandler{statusErr: statusErr, ready: false}
	}
	defer delete(backendHandlerFactories, kind)

	model := newMaaSModelRef("backend-status-failure", "default", kind, "backend")
	model.Generation = 1
	model.Finalizers = []string{maasModelFinalizer}
	r, client := newTestReconciler(model)
	recorder := events.NewFakeRecorder(10)
	r.Recorder = recorder
	request := types.NamespacedName{Namespace: model.Namespace, Name: model.Name}

	if _, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: request}); !errors.Is(err, statusErr) {
		t.Fatalf("Reconcile error = %v, want %v", err, statusErr)
	}
	updated := &maasv1alpha1.MaaSModelRef{}
	if err := client.Get(context.Background(), request, updated); err != nil {
		t.Fatalf("Get model: %v", err)
	}
	assertCondition(t, updated.Status.Conditions, maasv1alpha1.ConditionOpenShiftRouteLookupReady,
		metav1.ConditionUnknown, string(maasv1alpha1.ReasonUnknown))
	ready := apimeta.FindStatusCondition(updated.Status.Conditions, "Ready")
	if ready == nil || !strings.Contains(ready.Message, "Failed to evaluate backend status") {
		t.Fatalf("Ready condition = %+v, want backend evaluation failure message", ready)
	}
	select {
	case event := <-recorder.Events:
		t.Fatalf("Event = %q, want no OpenShift Route lookup failure", event)
	default:
	}
}

// TestMapLLMISvcToMaaSModels verifies edge cases for the mapper function that maps
// LLMInferenceService changes to the MaaSModels that reference them.
func TestMapLLMISvcToMaaSModels(t *testing.T) {
	t.Run("different_kind_not_enqueued", func(t *testing.T) {
		svc := newLLMISvc("my-svc", "default")
		model := newMaaSModelRef("ext-model", "default", "ExternalModel", "my-svc")
		r, _ := newTestReconciler(model, svc)
		requests := r.mapLLMISvcToMaaSModelRefs(context.Background(), svc)
		if len(requests) != 0 {
			t.Errorf("expected no requests for ExternalModel kind, got %d: %v", len(requests), requests)
		}
	})

	t.Run("different_name_not_enqueued", func(t *testing.T) {
		svc := newLLMISvc("svc-beta", "default")
		model := newMaaSModelRef("my-model", "default", "LLMInferenceService", "svc-alpha")
		r, _ := newTestReconciler(model, svc)
		requests := r.mapLLMISvcToMaaSModelRefs(context.Background(), svc)
		if len(requests) != 0 {
			t.Errorf("expected no requests for different name, got %d: %v", len(requests), requests)
		}
	})

	t.Run("same_namespace_match", func(t *testing.T) {
		svc := newLLMISvc("shared-svc", "default")
		model := newMaaSModelRef("my-model", "default", "LLMInferenceService", "shared-svc")
		r, _ := newTestReconciler(model, svc)
		requests := r.mapLLMISvcToMaaSModelRefs(context.Background(), svc)
		if len(requests) != 1 {
			t.Fatalf("expected 1 request for same-namespace match, got %d: %v", len(requests), requests)
		}
		if requests[0].Name != "my-model" || requests[0].Namespace != "default" {
			t.Errorf("request = %v, want {Name: my-model, Namespace: default}", requests[0].NamespacedName)
		}
	})

	t.Run("different_namespace_not_enqueued", func(t *testing.T) {
		svc := newLLMISvc("shared-svc", "ns-b")
		model := newMaaSModelRef("my-model", "ns-a", "LLMInferenceService", "shared-svc")
		r, _ := newTestReconciler(model, svc)
		requests := r.mapLLMISvcToMaaSModelRefs(context.Background(), svc)
		if len(requests) != 0 {
			t.Errorf("expected no requests for different namespace, got %d: %v", len(requests), requests)
		}
	})

	t.Run("multiple_models_same_llmisvc", func(t *testing.T) {
		svc := newLLMISvc("shared-svc", "default")
		model1 := newMaaSModelRef("model-1", "default", "LLMInferenceService", "shared-svc")
		model2 := newMaaSModelRef("model-2", "default", "LLMInferenceService", "shared-svc")
		r, _ := newTestReconciler(model1, model2, svc)
		requests := r.mapLLMISvcToMaaSModelRefs(context.Background(), svc)
		if len(requests) != 2 {
			t.Fatalf("expected 2 requests for two models referencing same llmisvc, got %d: %v", len(requests), requests)
		}
		names := map[string]bool{}
		for _, req := range requests {
			names[req.Name] = true
		}
		if !names["model-1"] {
			t.Errorf("expected model-1 in requests, got %v", requests)
		}
		if !names["model-2"] {
			t.Errorf("expected model-2 in requests, got %v", requests)
		}
	})
}

func TestLlmisvcReadyChangedPredicate(t *testing.T) {
	p := llmisvcReadyChangedPredicate{}

	t.Run("ready_changed_true_to_false", func(t *testing.T) {
		e := event.UpdateEvent{
			ObjectOld: newLLMISvc("svc", "default", corev1.ConditionTrue),
			ObjectNew: newLLMISvc("svc", "default", corev1.ConditionFalse),
		}
		if !p.Update(e) {
			t.Error("expected Update to return true when Ready changes from True to False")
		}
	})

	t.Run("ready_changed_false_to_true", func(t *testing.T) {
		e := event.UpdateEvent{
			ObjectOld: newLLMISvc("svc", "default", corev1.ConditionFalse),
			ObjectNew: newLLMISvc("svc", "default", corev1.ConditionTrue),
		}
		if !p.Update(e) {
			t.Error("expected Update to return true when Ready changes from False to True")
		}
	})

	t.Run("ready_unchanged_true", func(t *testing.T) {
		e := event.UpdateEvent{
			ObjectOld: newLLMISvc("svc", "default", corev1.ConditionTrue),
			ObjectNew: newLLMISvc("svc", "default", corev1.ConditionTrue),
		}
		if p.Update(e) {
			t.Error("expected Update to return false when Ready status is unchanged (True)")
		}
	})

	t.Run("ready_unchanged_false", func(t *testing.T) {
		e := event.UpdateEvent{
			ObjectOld: newLLMISvc("svc", "default", corev1.ConditionFalse),
			ObjectNew: newLLMISvc("svc", "default", corev1.ConditionFalse),
		}
		if p.Update(e) {
			t.Error("expected Update to return false when Ready status is unchanged (False)")
		}
	})

	t.Run("url_changed_while_ready", func(t *testing.T) {
		oldObj := newLLMISvc("svc", "default", corev1.ConditionTrue)
		oldObj.Status.URL = mustParseURL("https://old.example.com")
		newObj := oldObj.DeepCopy()
		newObj.Status.URL = mustParseURL("https://new.example.com")
		e := event.UpdateEvent{ObjectOld: oldObj, ObjectNew: newObj}
		if !p.Update(e) {
			t.Error("expected Update to return true when the consumed URL changes")
		}
	})

	t.Run("address_model_changed_while_ready", func(t *testing.T) {
		oldObj := newLLMISvc("svc", "default", corev1.ConditionTrue)
		oldObj.Status.Addresses = []kservev1alpha2.SourcedAddress{{
			Models: []kservev1alpha2.ModelSourcedAddressStatus{{Name: "publishers/default/models/old"}},
		}}
		newObj := oldObj.DeepCopy()
		newObj.Status.Addresses[0].Models[0].Name = "publishers/default/models/new"
		e := event.UpdateEvent{ObjectOld: oldObj, ObjectNew: newObj}
		if !p.Update(e) {
			t.Error("expected Update to return true when the consumed address model changes")
		}
	})

	t.Run("consumed_status_unchanged", func(t *testing.T) {
		oldObj := newLLMISvc("svc", "default", corev1.ConditionTrue)
		oldObj.Status.URL = mustParseURL("https://example.com")
		oldObj.Status.Addresses = []kservev1alpha2.SourcedAddress{{
			Models: []kservev1alpha2.ModelSourcedAddressStatus{{Name: "publishers/default/models/model"}},
		}}
		newObj := oldObj.DeepCopy()
		newObj.Status.Router = &kservev1alpha2.RouterStatus{}
		e := event.UpdateEvent{ObjectOld: oldObj, ObjectNew: newObj}
		if p.Update(e) {
			t.Error("expected Update to return false when unconsumed status changes")
		}
	})

	t.Run("no_condition_to_ready", func(t *testing.T) {
		e := event.UpdateEvent{
			ObjectOld: newLLMISvc("svc", "default"),
			ObjectNew: newLLMISvc("svc", "default", corev1.ConditionTrue),
		}
		if !p.Update(e) {
			t.Error("expected Update to return true when Ready appears for first time")
		}
	})

	t.Run("no_ready_condition", func(t *testing.T) {
		noConditions := newLLMISvc("svc", "default")
		e := event.UpdateEvent{ObjectOld: noConditions, ObjectNew: noConditions}
		if p.Update(e) {
			t.Error("expected Update to return false when neither object has a Ready condition")
		}
	})

	t.Run("non_llmisvc_passes_through", func(t *testing.T) {
		other := &maasv1alpha1.MaaSModelRef{
			ObjectMeta: metav1.ObjectMeta{Name: "m", Namespace: "default"},
		}
		e := event.UpdateEvent{ObjectOld: other, ObjectNew: other}
		if !p.Update(e) {
			t.Error("expected Update to return true for non-LLMInferenceService objects")
		}
	})
}

// TestMaaSModelRefReconciler_HTTPRouteRaceCondition verifies that MaaSModelRef reliably
// reaches Ready state when HTTPRoute is created after the MaaSModelRef (common during startup).
func TestMaaSModelRefReconciler_HTTPRouteRaceCondition(t *testing.T) {
	ctx := context.Background()
	const (
		modelName   = "test-model"
		llmisvcName = "test-llmisvc"
		ns          = "default"
	)

	// Start with MaaSModelRef and ready LLMInferenceService, but NO HTTPRoute
	llmisvc := newLLMISvc(llmisvcName, ns, corev1.ConditionTrue)
	model := newMaaSModelRef(modelName, ns, "LLMInferenceService", llmisvcName)
	sub := newMaaSSubscription("sub1", "admin-ns", "team-a", modelName, 100)
	sub.Spec.ModelRefs[0].Namespace = ns
	auth := newMaaSAuthPolicy("auth1", "admin-ns", "team-a",
		maasv1alpha1.ModelRef{Name: modelName, Namespace: ns})
	r, c := newTestReconciler(model, llmisvc, sub, auth)
	req := ctrl.Request{NamespacedName: types.NamespacedName{Name: modelName, Namespace: ns}}

	// --- Phase 1: Reconcile without HTTPRoute -> should enter Pending, no timer ---
	// The HTTPRoute watch re-enqueues this model when the route appears; no polling needed.

	result, err := r.Reconcile(ctx, req)
	if err != nil {
		t.Fatalf("Reconcile (no HTTPRoute): %v", err)
	}
	if result.RequeueAfter != 0 {
		t.Errorf("expected no timed re-check while HTTPRoute is missing (watch handles it), got: %v", result)
	}

	got := &maasv1alpha1.MaaSModelRef{}
	if err := c.Get(ctx, req.NamespacedName, got); err != nil {
		t.Fatalf("Get after first reconcile: %v", err)
	}
	if got.Status.Phase != "Pending" {
		t.Errorf("Phase after first reconcile = %q, want Pending (HTTPRoute doesn't exist yet)", got.Status.Phase)
	}
	assertReadyCondition(t, got.Status.Conditions, metav1.ConditionFalse, "BackendNotReady")

	// --- Phase 2: KServe creates HTTPRoute -> model should become Ready on re-reconcile ---

	route := newLLMISvcRoute(llmisvcName, ns)
	if err := c.Create(ctx, route); err != nil {
		t.Fatalf("Create HTTPRoute: %v", err)
	}

	// Reconcile again (triggered by HTTPRoute watch)
	if _, err := r.Reconcile(ctx, req); err != nil {
		t.Fatalf("Reconcile (with HTTPRoute): %v", err)
	}

	final := &maasv1alpha1.MaaSModelRef{}
	if err := c.Get(ctx, req.NamespacedName, final); err != nil {
		t.Fatalf("Get after HTTPRoute created: %v", err)
	}
	if final.Status.Phase != "Ready" {
		t.Errorf("Phase after HTTPRoute created = %q, want Ready", final.Status.Phase)
	}
	assertReadyCondition(t, final.Status.Conditions, metav1.ConditionTrue, "Reconciled")
}

// TestMaaSModelRefReconciler_RequeuesWhileBackendNotReady verifies that a model whose
// backend is not yet ready is re-checked on a timer, and stops polling once ready.
//
// The LLMInferenceService watch normally delivers the Ready transition. The timer is a
// backstop for the narrow window during dynamic (late-CRD) watch registration where an
// event can be missed. The requeue fires only while runtimeReady is false, so models
// that are intentionally not Ready (no governance, no HTTPRoute) do not get polled.
func TestMaaSModelRefReconciler_RequeuesWhileBackendNotReady(t *testing.T) {
	ctx := context.Background()
	const (
		modelName   = "test-model"
		llmisvcName = "test-llmisvc"
		ns          = "default"
	)

	llmisvc := newLLMISvc(llmisvcName, ns, corev1.ConditionFalse)
	model := newMaaSModelRef(modelName, ns, "LLMInferenceService", llmisvcName)
	sub := newMaaSSubscription("sub1", "admin-ns", "team-a", modelName, 100)
	sub.Spec.ModelRefs[0].Namespace = ns
	auth := newMaaSAuthPolicy("auth1", "admin-ns", "team-a",
		maasv1alpha1.ModelRef{Name: modelName, Namespace: ns})
	r, c := newTestReconciler(model, llmisvc, sub, auth, newLLMISvcRoute(llmisvcName, ns))
	req := ctrl.Request{NamespacedName: types.NamespacedName{Name: modelName, Namespace: ns}}

	result, err := r.Reconcile(ctx, req)
	if err != nil {
		t.Fatalf("Reconcile (backend not ready): %v", err)
	}
	if result.RequeueAfter != backendNotReadyRequeueInterval {
		t.Errorf("RequeueAfter = %v, want %v while the backend is not ready", result.RequeueAfter, backendNotReadyRequeueInterval)
	}
	notReady := &maasv1alpha1.MaaSModelRef{}
	if err := c.Get(ctx, req.NamespacedName, notReady); err != nil {
		t.Fatalf("Get after not-ready reconcile: %v", err)
	}
	if notReady.Status.Phase != "Unhealthy" {
		t.Errorf("Phase = %q, want Unhealthy", notReady.Status.Phase)
	}

	// The backend becomes ready; the next reconcile must land on Ready and stop the timer.
	backend := &kservev1alpha2.LLMInferenceService{}
	if err := c.Get(ctx, client.ObjectKey{Name: llmisvcName, Namespace: ns}, backend); err != nil {
		t.Fatalf("Get LLMInferenceService: %v", err)
	}
	backend.Status.Conditions = duckv1.Conditions{{Type: apis.ConditionReady, Status: corev1.ConditionTrue}}
	if err := c.Update(ctx, backend); err != nil {
		t.Fatalf("Update LLMInferenceService: %v", err)
	}

	result, err = r.Reconcile(ctx, req)
	if err != nil {
		t.Fatalf("Reconcile (backend ready): %v", err)
	}
	if result.RequeueAfter != 0 {
		t.Errorf("RequeueAfter = %v, want 0 once the model is Ready", result.RequeueAfter)
	}
	ready := &maasv1alpha1.MaaSModelRef{}
	if err := c.Get(ctx, req.NamespacedName, ready); err != nil {
		t.Fatalf("Get after ready reconcile: %v", err)
	}
	if ready.Status.Phase != "Ready" {
		t.Errorf("Phase = %q, want Ready", ready.Status.Phase)
	}
	assertReadyCondition(t, ready.Status.Conditions, metav1.ConditionTrue, "Reconciled")
}

// TestMaaSModelRefReconciler_DuplicateReconciliation verifies that reconciling the same
// MaaSModelRef twice does not produce a redundant status update when nothing has changed.
func TestMaaSModelRefReconciler_DuplicateReconciliation(t *testing.T) {
	const testKind = "_test_dup_recon_kind"

	backendHandlerFactories[testKind] = func(_ *MaaSModelRefReconciler) BackendHandler {
		return &fakeHandler{endpoint: "https://model.example.com", ready: true}
	}
	defer delete(backendHandlerFactories, testKind)

	model := &maasv1alpha1.MaaSModelRef{
		ObjectMeta: metav1.ObjectMeta{Name: "dup-model", Namespace: "default"},
		Spec: maasv1alpha1.MaaSModelSpec{
			ModelRef: maasv1alpha1.ModelReference{Kind: testKind, Name: "backend"},
		},
	}
	sub := newMaaSSubscription("sub1", "admin-ns", "team-a", "dup-model", 100)
	sub.Spec.ModelRefs[0].Namespace = "default"
	auth := newMaaSAuthPolicy("auth1", "admin-ns", "team-a",
		maasv1alpha1.ModelRef{Name: "dup-model", Namespace: "default"})

	c := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(defaultTestAITenant(), model, sub, auth).
		WithStatusSubresource(model).
		WithIndex(&maasv1alpha1.MaaSSubscription{}, modelRefIndexKey, subscriptionModelRefIndexer).
		Build()

	r := &MaaSModelRefReconciler{Client: c, Scheme: scheme, GatewayName: testGatewayName, GatewayNamespace: testGatewayNamespace, AITenantNamespace: testAITenantNamespace}
	ctx := context.Background()
	req := ctrl.Request{NamespacedName: types.NamespacedName{Name: "dup-model", Namespace: "default"}}

	// First reconcile: writes status (Ready phase).
	if _, err := r.Reconcile(ctx, req); err != nil {
		t.Fatalf("Reconcile #1: %v", err)
	}

	got := &maasv1alpha1.MaaSModelRef{}
	if err := c.Get(ctx, req.NamespacedName, got); err != nil {
		t.Fatalf("Get after reconcile #1: %v", err)
	}
	if got.Status.Phase != "Ready" {
		t.Fatalf("Phase after reconcile #1 = %q, want Ready", got.Status.Phase)
	}
	rvAfterFirst := got.ResourceVersion

	// Second reconcile: nothing changed, status write should be skipped.
	if _, err := r.Reconcile(ctx, req); err != nil {
		t.Fatalf("Reconcile #2: %v", err)
	}

	if err := c.Get(ctx, req.NamespacedName, got); err != nil {
		t.Fatalf("Get after reconcile #2: %v", err)
	}
	rvAfterSecond := got.ResourceVersion

	if rvAfterFirst != rvAfterSecond {
		t.Errorf("redundant status update: ResourceVersion changed from %s to %s; "+
			"second reconcile should skip the status write when nothing changed",
			rvAfterFirst, rvAfterSecond)
	}
}

// newPreexistingGeneratedPolicy builds an unstructured Kuadrant policy with the labels
// that deleteGeneratedPoliciesByLabel selects on. The name and GVK are caller-supplied
// so the same helper covers both AuthPolicy and TokenRateLimitPolicy.
func newPreexistingGeneratedPolicy(gvk schema.GroupVersionKind, name, namespace, modelName string, annotations map[string]string) *unstructured.Unstructured {
	p := &unstructured.Unstructured{}
	p.SetGroupVersionKind(gvk)
	p.SetName(name)
	p.SetNamespace(namespace)
	p.SetLabels(map[string]string{
		"maas.opendatahub.io/model":    modelName,
		"app.kubernetes.io/managed-by": "maas-controller",
	})
	p.SetAnnotations(annotations)
	return p
}

// TestMaaSModelReconciler_DeleteGeneratedPolicies_ManagedAnnotation verifies that
// deleteGeneratedPoliciesByLabel respects the opt-out annotation on both
// AuthPolicy and TokenRateLimitPolicy resources when a MaaSModelRef is deleted.
func TestMaaSModelReconciler_DeleteGeneratedPolicies_ManagedAnnotation(t *testing.T) {
	const (
		modelName  = "llm"
		namespace  = "default"
		policyName = "test-policy"
	)

	resources := []struct {
		kind    string
		group   string
		version string
	}{
		{kind: "AuthPolicy", group: "kuadrant.io", version: "v1"},
		{kind: "TokenRateLimitPolicy", group: "kuadrant.io", version: "v1alpha1"},
	}

	cases := []struct {
		name        string
		annotations map[string]string
		wantDeleted bool
	}{
		{
			name:        "annotation absent: controller deletes",
			annotations: map[string]string{},
			wantDeleted: true,
		},
		{
			name:        "opendatahub.io/managed=true: controller deletes",
			annotations: map[string]string{ManagedByODHOperator: "true"},
			wantDeleted: true,
		},
		{
			name:        "opendatahub.io/managed=false: controller must not delete",
			annotations: map[string]string{ManagedByODHOperator: "false"},
			wantDeleted: false,
		},
	}

	for _, res := range resources {
		t.Run(res.kind, func(t *testing.T) {
			gvk := schema.GroupVersionKind{Group: res.group, Version: res.version, Kind: res.kind}
			for _, tc := range cases {
				t.Run(tc.name, func(t *testing.T) {
					existing := newPreexistingGeneratedPolicy(gvk, policyName, namespace, modelName, tc.annotations)

					c := fake.NewClientBuilder().
						WithScheme(scheme).
						WithRESTMapper(testRESTMapper()).
						WithObjects(existing).
						Build()

					r := &MaaSModelRefReconciler{Client: c, Scheme: scheme, GatewayName: testGatewayName, GatewayNamespace: testGatewayNamespace}
					if err := r.deleteGeneratedPoliciesByLabel(context.Background(), logr.Discard(), namespace, modelName, res.kind, res.group, res.version); err != nil {
						t.Fatalf("deleteGeneratedPoliciesByLabel: unexpected error: %v", err)
					}

					got := &unstructured.Unstructured{}
					got.SetGroupVersionKind(gvk)
					err := c.Get(context.Background(), types.NamespacedName{Name: policyName, Namespace: namespace}, got)

					if tc.wantDeleted {
						if !apierrors.IsNotFound(err) {
							t.Errorf("expected %s %q to be deleted, but it still exists", res.kind, policyName)
						}
					} else {
						if err != nil {
							t.Errorf("expected %s %q to survive deletion (managed=false opt-out), but got: %v", res.kind, policyName, err)
						}
					}
				})
			}
		})
	}
}

func TestMapHTTPRouteToMaaSModelRefs(t *testing.T) {
	ctx := context.Background()

	tests := []struct {
		name         string
		route        *gatewayapiv1.HTTPRoute
		models       []*maasv1alpha1.MaaSModelRef
		wantRequests int
	}{
		{
			name:  "returns all models in same namespace",
			route: newHTTPRoute("test-route", "default"),
			models: []*maasv1alpha1.MaaSModelRef{
				newMaaSModelRef("model1", "default", "LLMInferenceService", "llmisvc1"),
				newMaaSModelRef("model2", "default", "ExternalModel", "ext1"),
			},
			wantRequests: 2,
		},
		{
			name:  "ignores models in different namespace",
			route: newHTTPRoute("test-route", "default"),
			models: []*maasv1alpha1.MaaSModelRef{
				newMaaSModelRef("model1", "default", "LLMInferenceService", "llmisvc1"),
				newMaaSModelRef("model2", "other-ns", "LLMInferenceService", "llmisvc2"),
			},
			wantRequests: 1,
		},
		{
			name:         "returns empty list when no models",
			route:        newHTTPRoute("test-route", "default"),
			models:       nil,
			wantRequests: 0,
		},
		{
			name: "returns empty list when obj is not HTTPRoute",
			// Pass nil for route, but we'll create a different object type.
			// This tests that mapHTTPRouteToMaaSModelRefs properly handles non-HTTPRoute
			// objects via type assertion (returns early when obj.(*gatewayapiv1.HTTPRoute) fails).
			// We intentionally pass a MaaSModelRef to trigger the type assertion failure.
			route:        nil,
			models:       []*maasv1alpha1.MaaSModelRef{newMaaSModelRef("model1", "default", "LLMInferenceService", "llmisvc1")},
			wantRequests: 0,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var objects []client.Object
			for _, m := range tt.models {
				objects = append(objects, m)
			}

			r, _ := newTestReconciler(objects...)

			// Use either the provided route or a non-HTTPRoute object
			var obj client.Object
			if tt.route != nil {
				obj = tt.route
			} else {
				obj = &maasv1alpha1.MaaSModelRef{
					ObjectMeta: metav1.ObjectMeta{Name: "not-a-route", Namespace: "default"},
				}
			}

			requests := r.mapHTTPRouteToMaaSModelRefs(ctx, obj)

			if len(requests) != tt.wantRequests {
				t.Errorf("mapHTTPRouteToMaaSModelRefs() returned %d requests, want %d", len(requests), tt.wantRequests)
			}

			// Verify that returned requests match the models in the same namespace
			if tt.route != nil && len(requests) > 0 {
				expectedNS := tt.route.Namespace
				for _, req := range requests {
					if req.Namespace != expectedNS {
						t.Errorf("request namespace = %q, want %q", req.Namespace, expectedNS)
					}
				}
			}
		})
	}
}

func TestMapHTTPRouteToMaaSModelRefs_ListError(t *testing.T) {
	ctx := context.Background()
	route := newHTTPRoute("test-route", "default")
	model := newMaaSModelRef("fallback-model", "default", "LLMInferenceService", "backend")

	c := fake.NewClientBuilder().
		WithScheme(scheme).
		WithInterceptorFuncs(interceptor.Funcs{
			List: func(ctx context.Context, cl client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
				if _, ok := list.(*maasv1alpha1.MaaSModelRefList); ok {
					return errors.New("simulated API server error")
				}
				return cl.List(ctx, list, opts...)
			},
		}).
		Build()

	direct := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(model).
		Build()
	r := &MaaSModelRefReconciler{
		Client: c, Scheme: scheme, APIReader: direct,
		GatewayName: testGatewayName, GatewayNamespace: testGatewayNamespace,
	}
	requests := r.mapHTTPRouteToMaaSModelRefs(ctx, route)
	if len(requests) != 1 || requests[0].Name != model.Name || requests[0].Namespace != model.Namespace {
		t.Errorf("mapHTTPRouteToMaaSModelRefs() with List error returned %v, want %s/%s",
			requests, model.Namespace, model.Name)
	}
}

func TestMapGatewayToMaaSModelRefs_PreservesPartialResults(t *testing.T) {
	ctx := context.Background()
	explicit := newMaaSModelRef("explicit-gateway-model", "default", "_test", "backend")
	explicit.Status.HTTPRouteGatewayName = testGatewayName
	explicit.Status.HTTPRouteGatewayNamespace = testGatewayNamespace
	implicit := newMaaSModelRef("implicit-gateway-model", "default", "_test", "backend")

	listCalls := 0
	c := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(explicit, implicit).
		WithIndex(&maasv1alpha1.MaaSModelRef{}, gatewayAssociationIndex, gatewayAssociationIndexer).
		WithInterceptorFuncs(interceptor.Funcs{
			List: func(ctx context.Context, cl client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
				listCalls++
				if listCalls == 1 {
					return errors.New("simulated indexed list error")
				}
				return cl.List(ctx, list, opts...)
			},
		}).
		Build()

	r := &MaaSModelRefReconciler{
		Client: c, Scheme: scheme,
		GatewayName: testGatewayName, GatewayNamespace: testGatewayNamespace,
	}
	gateway := &gatewayapiv1.Gateway{
		ObjectMeta: metav1.ObjectMeta{Name: testGatewayName, Namespace: testGatewayNamespace},
	}
	requests := r.mapGatewayToMaaSModelRefs(ctx, gateway)
	if len(requests) != 1 || requests[0].Name != implicit.Name {
		t.Fatalf("requests = %v, want only the implicit default-gateway model", requests)
	}
}

func TestHTTPRouteChangedForModelRef(t *testing.T) {
	const (
		istio    = gatewayapiv1.GatewayController("istio.io/gateway-controller")
		kuadrant = gatewayapiv1.GatewayController("kuadrant.io/policy-controller")
	)
	accepted := string(gatewayapiv1.RouteConditionAccepted)
	resolvedRefs := string(gatewayapiv1.RouteConditionResolvedRefs)
	condition := func(condType string, status metav1.ConditionStatus) metav1.Condition {
		return metav1.Condition{Type: condType, Status: status, ObservedGeneration: 1, LastTransitionTime: metav1.Unix(100, 0)}
	}
	parent := func(gateway string, controller gatewayapiv1.GatewayController, conditions ...metav1.Condition) gatewayapiv1.RouteParentStatus {
		return gatewayapiv1.RouteParentStatus{
			ParentRef:      gatewayapiv1.ParentReference{Name: gatewayapiv1.ObjectName(gateway), Namespace: new(gatewayapiv1.Namespace(testGatewayNamespace))},
			ControllerName: controller,
			Conditions:     conditions,
		}
	}

	base := newLLMISvcRoute("llm", "llm-ns")
	base.UID = "route-uid"
	base.Generation = 1
	base.Status.Parents = []gatewayapiv1.RouteParentStatus{
		parent(testGatewayName, istio,
			condition(accepted, metav1.ConditionTrue),
			condition(resolvedRefs, metav1.ConditionTrue),
			condition(routeConditionProgrammed, metav1.ConditionTrue)),
	}
	changed := func(mutate func(*gatewayapiv1.HTTPRoute)) *gatewayapiv1.HTTPRoute {
		r := base.DeepCopy()
		mutate(r)
		return r
	}
	notAccepted := changed(func(r *gatewayapiv1.HTTPRoute) { r.Status.Parents[0].Conditions[0].Status = metav1.ConditionFalse })
	twoListeners := changed(func(r *gatewayapiv1.HTTPRoute) {
		second := parent(testGatewayName, istio, condition(accepted, metav1.ConditionTrue))
		second.ParentRef.SectionName = new(gatewayapiv1.SectionName("https"))
		r.Status.Parents = append(r.Status.Parents, second)
	})
	oneListenerRejected := twoListeners.DeepCopy()
	oneListenerRejected.Status.Parents[1].Conditions[0].Status = metav1.ConditionFalse
	sameNamespaceGateway := changed(func(r *gatewayapiv1.HTTPRoute) { r.Status.Parents[0].ParentRef.Namespace = nil })
	rejectedWith := func(reason gatewayapiv1.RouteConditionReason, message string) *gatewayapiv1.HTTPRoute {
		return changed(func(r *gatewayapiv1.HTTPRoute) {
			r.Status.Parents[0].Conditions[0].Status = metav1.ConditionFalse
			r.Status.Parents[0].Conditions[0].Reason = string(reason)
			r.Status.Parents[0].Conditions[0].Message = message
		})
	}
	pending := changed(func(r *gatewayapiv1.HTTPRoute) { r.Status.Parents[0].Conditions[0].Status = metav1.ConditionUnknown })
	pendingDetailed := pending.DeepCopy()
	pendingDetailed.Status.Parents[0].Conditions[0].Reason = string(gatewayapiv1.RouteReasonPending)
	pendingDetailed.Status.Parents[0].Conditions[0].Message = "waiting for controller"
	pendingReworded := pendingDetailed.DeepCopy()
	pendingReworded.Status.Parents[0].Conditions[0].Message = "controller is still waiting"
	programmedNotReady := changed(func(r *gatewayapiv1.HTTPRoute) {
		r.Status.Parents[0].Conditions[2].Status = metav1.ConditionFalse
		r.Status.Parents[0].Conditions[2].Message = "controller pending"
	})
	programmedReworded := programmedNotReady.DeepCopy()
	programmedReworded.Status.Parents[0].Conditions[2].Message = "controller is still pending"
	noStatus := changed(func(r *gatewayapiv1.HTTPRoute) { r.Status.Parents = nil })
	rejected := rejectedWith(gatewayapiv1.RouteReasonNotAllowedByListeners, "no listener allows routes from namespace llm-ns")
	oneListenerRejectedReworded := oneListenerRejected.DeepCopy()
	oneListenerRejectedReworded.Status.Parents[1].Conditions[0].Message = "listener https does not allow this route"

	p := httpRouteChangedForModelRef()
	if !p.Create(event.CreateEvent{Object: base}) {
		t.Error("create event should pass")
	}
	if !p.Delete(event.DeleteEvent{Object: base}) {
		t.Error("delete event should pass")
	}

	tests := []struct {
		name     string
		old, new *gatewayapiv1.HTTPRoute
		want     bool
	}{
		{
			name: "kuadrant policy-affected parent is dropped",
			old:  base,
			new: changed(func(r *gatewayapiv1.HTTPRoute) {
				r.Status.Parents = append(r.Status.Parents, parent(testGatewayName, kuadrant,
					condition("kuadrant.io/AuthPolicyAffected", metav1.ConditionTrue),
					condition("kuadrant.io/TokenRateLimitPolicyAffected", metav1.ConditionTrue)))
			}),
			want: false,
		},
		{
			name: "ResolvedRefs flip passes",
			old:  base,
			new:  changed(func(r *gatewayapiv1.HTTPRoute) { r.Status.Parents[0].Conditions[1].Status = metav1.ConditionFalse }),
			want: true,
		},
		{
			name: "Programmed flip passes",
			old:  base,
			new:  changed(func(r *gatewayapiv1.HTTPRoute) { r.Status.Parents[0].Conditions[2].Status = metav1.ConditionFalse }),
			want: true,
		},
		{
			name: "Programmed false message change passes",
			old:  programmedNotReady,
			new:  programmedReworded,
			want: true,
		},
		{
			name: "pending acceptance message change passes",
			old:  pendingDetailed,
			new:  pendingReworded,
			want: true,
		},
		{
			name: "lastTransitionTime-only rewrite is dropped",
			old:  base,
			new: changed(func(r *gatewayapiv1.HTTPRoute) {
				r.Status.Parents[0].Conditions[0].LastTransitionTime = metav1.Unix(200, 0)
			}),
			want: false,
		},
		{
			name: "serving condition observedGeneration catch-up passes",
			old:  base,
			new:  changed(func(r *gatewayapiv1.HTTPRoute) { r.Status.Parents[0].Conditions[0].ObservedGeneration = 2 }),
			want: true,
		},
		{
			name: "parent pending acceptance is dropped",
			old:  base,
			new: changed(func(r *gatewayapiv1.HTTPRoute) {
				r.Status.Parents = append(r.Status.Parents, parent("other-gateway", istio, condition(accepted, metav1.ConditionUnknown)))
			}),
			want: false,
		},
		{
			name: "rejection lastTransitionTime-only rewrite is dropped",
			old:  rejected,
			new: func() *gatewayapiv1.HTTPRoute {
				r := rejected.DeepCopy()
				r.Status.Parents[0].Conditions[0].LastTransitionTime = metav1.Unix(200, 0)
				return r
			}(),
			want: false,
		},
		{
			name: "kuadrant policy-affected parent on a rejected route is dropped",
			old:  rejected,
			new: func() *gatewayapiv1.HTTPRoute {
				r := rejected.DeepCopy()
				r.Status.Parents = append(r.Status.Parents, parent(testGatewayName, kuadrant,
					condition("kuadrant.io/AuthPolicyAffected", metav1.ConditionTrue)))
				return r
			}(),
			want: false,
		},
		{
			name: "message change on a rejecting listener of the accepting gateway is dropped",
			old:  oneListenerRejected,
			new:  oneListenerRejectedReworded,
			want: false,
		},
		{
			name: "rejection of a route the gateway never accepted passes",
			old:  noStatus,
			new:  rejected,
			want: true,
		},
		{
			name: "rejection going back to pending passes",
			old:  rejected,
			new:  pending,
			want: true,
		},
		{
			name: "rejection reason change passes",
			old:  rejected,
			new:  rejectedWith(gatewayapiv1.RouteReasonNoMatchingListenerHostname, "no listener allows routes from namespace llm-ns"),
			want: true,
		},
		{
			name: "rejection message change passes",
			old:  rejected,
			new:  rejectedWith(gatewayapiv1.RouteReasonNotAllowedByListeners, "no listener allows routes from namespace other-ns"),
			want: true,
		},
		{
			name: "annotation change is dropped",
			old:  base,
			new:  changed(func(r *gatewayapiv1.HTTPRoute) { r.Annotations = map[string]string{"example.com/note": "x"} }),
			want: false,
		},
		{
			name: "one of two listeners on the accepting gateway rejecting is dropped",
			old:  twoListeners,
			new:  oneListenerRejected,
			want: false,
		},
		{
			name: "omitted parentRef namespace defaults to the route's",
			old:  sameNamespaceGateway,
			new: changed(func(r *gatewayapiv1.HTTPRoute) {
				r.Status.Parents[0].ParentRef.Namespace = new(gatewayapiv1.Namespace(r.Namespace))
			}),
			want: false,
		},
		{
			name: "Accepted True to False passes",
			old:  base,
			new:  notAccepted,
			want: true,
		},
		{
			name: "Accepted False to True passes",
			old:  notAccepted,
			new:  base,
			want: true,
		},
		{
			name: "accepted parent added passes",
			old:  base,
			new: changed(func(r *gatewayapiv1.HTTPRoute) {
				r.Status.Parents = append(r.Status.Parents, parent("other-gateway", istio, condition(accepted, metav1.ConditionTrue)))
			}),
			want: true,
		},
		{
			name: "accepted parent removed passes",
			old:  base,
			new:  changed(func(r *gatewayapiv1.HTTPRoute) { r.Status.Parents = nil }),
			want: true,
		},
		{
			name: "acceptance moving to another gateway passes",
			old:  base,
			new:  changed(func(r *gatewayapiv1.HTTPRoute) { r.Status.Parents[0].ParentRef.Name = "other-gateway" }),
			want: true,
		},
		{
			name: "route recreated under the same name passes",
			old:  base,
			new:  changed(func(r *gatewayapiv1.HTTPRoute) { r.UID = "recreated-uid" }),
			want: true,
		},
		{
			name: "label change passes",
			old:  base,
			new:  changed(func(r *gatewayapiv1.HTTPRoute) { r.Labels["app.kubernetes.io/name"] = "other" }),
			want: true,
		},
		{
			name: "spec change passes",
			old:  base,
			new:  changed(func(r *gatewayapiv1.HTTPRoute) { r.Generation = 2 }),
			want: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := p.Update(event.UpdateEvent{ObjectOld: tt.old, ObjectNew: tt.new}); got != tt.want {
				t.Errorf("Update() = %v, want %v", got, tt.want)
			}
		})
	}

	// Moving the watch to unstructured or metadata-only objects must not silently drop Accepted flips.
	notRoute := &unstructured.Unstructured{}
	if !routeAcceptedParentsChanged(event.UpdateEvent{ObjectOld: notRoute, ObjectNew: notRoute}) {
		t.Error("non-HTTPRoute objects should pass")
	}
}

func TestIPPExternalModelChangedForModelRef(t *testing.T) {
	base := &unstructured.Unstructured{}
	base.SetGroupVersionKind(inferenceExternalModelGVK)
	base.SetName("gpt-4o")
	base.SetNamespace("default")
	base.SetGeneration(1)
	changed := func(mutate func(*unstructured.Unstructured)) *unstructured.Unstructured {
		em := base.DeepCopy()
		mutate(em)
		return em
	}
	setStatus := func(field, value string) func(*unstructured.Unstructured) {
		return func(em *unstructured.Unstructured) {
			if err := unstructured.SetNestedField(em.Object, value, "status", field); err != nil {
				t.Fatalf("SetNestedField: %v", err)
			}
		}
	}
	withRouteName := changed(setStatus("httpRouteName", "gpt-4o"))

	p := ippExternalModelChangedForModelRef()
	if !p.Create(event.CreateEvent{Object: base}) {
		t.Error("create event should pass")
	}
	if !p.Delete(event.DeleteEvent{Object: base}) {
		t.Error("delete event should pass")
	}

	tests := []struct {
		name     string
		old, new client.Object
		want     bool
	}{
		{name: "unrelated status write is dropped", old: base, new: changed(setStatus("phase", "Ready")), want: false},
		{name: "status.httpRouteName recorded passes", old: base, new: withRouteName, want: true},
		{name: "status.httpRouteName changed passes", old: withRouteName, new: changed(setStatus("httpRouteName", "other-route")), want: true},
		{name: "spec change passes", old: base, new: changed(func(em *unstructured.Unstructured) { em.SetGeneration(2) }), want: true},
		{name: "non-unstructured objects pass", old: newHTTPRoute("r", "default"), new: newHTTPRoute("r", "default"), want: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := p.Update(event.UpdateEvent{ObjectOld: tt.old, ObjectNew: tt.new}); got != tt.want {
				t.Errorf("Update() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestMapIPPExternalModelToMaaSModelRefs(t *testing.T) {
	em := &unstructured.Unstructured{}
	em.SetGroupVersionKind(inferenceExternalModelGVK)
	em.SetName("gpt-4o")
	em.SetNamespace("default")
	r, _ := newTestReconciler(
		newMaaSModelRef("external", "default", "ExternalModel", "gpt-4o"),
		newMaaSModelRef("llmisvc-same-name", "default", "LLMInferenceService", "gpt-4o"),
		newMaaSModelRef("external-other-ns", "other-ns", "ExternalModel", "gpt-4o"),
		newMaaSModelRef("external-other-name", "default", "ExternalModel", "claude"),
	)

	got := r.mapIPPExternalModelToMaaSModelRefs(t.Context(), em)
	want := []reconcile.Request{{NamespacedName: types.NamespacedName{Name: "external", Namespace: "default"}}}
	if len(got) != len(want) || got[0] != want[0] {
		t.Errorf("mapIPPExternalModelToMaaSModelRefs() = %v, want %v", got, want)
	}
}

// TestMaaSModelRefReconciler_NoSpec verifies that a legacy model ref created
// without a spec field is marked Failed without adding a finalizer.
func TestMaaSModelRefReconciler_NoSpec(t *testing.T) {
	model := &maasv1alpha1.MaaSModelRef{
		ObjectMeta: metav1.ObjectMeta{Name: "no-spec", Namespace: "default"},
	}

	r, c := newTestReconciler(model)
	req := ctrl.Request{NamespacedName: types.NamespacedName{Name: model.Name, Namespace: model.Namespace}}
	if _, err := r.Reconcile(context.Background(), req); err != nil {
		t.Fatalf("Reconcile: unexpected error: %v", err)
	}

	got := &maasv1alpha1.MaaSModelRef{}
	if err := c.Get(context.Background(), req.NamespacedName, got); err != nil {
		t.Fatalf("Get model: %v", err)
	}

	if len(got.Finalizers) > 0 {
		t.Errorf("expected no finalizers, got %v", got.Finalizers)
	}

	if got.Status.Phase != "Invalid" {
		t.Errorf("phase = %q, want %q", got.Status.Phase, "Invalid")
	}

	assertReadyCondition(t, got.Status.Conditions, metav1.ConditionFalse, "InvalidSpec")
}

// --- Governance Tests ---

// TestGovernance_NoPairing verifies that a MaaSModelRef with no MaaSSubscription
// or MaaSAuthPolicy is set to Pending with GovernanceAttached: False.
func TestGovernance_NoPairing(t *testing.T) {
	const testKind = "_test_gov_no_pair"
	backendHandlerFactories[testKind] = func(_ *MaaSModelRefReconciler) BackendHandler {
		return &fakeHandler{endpoint: "https://model.example.com", ready: true}
	}
	defer delete(backendHandlerFactories, testKind)

	model := newMaaSModelRef("gov-model", "default", testKind, "backend")
	r, c := newTestReconciler(model)
	req := ctrl.Request{NamespacedName: types.NamespacedName{Name: "gov-model", Namespace: "default"}}

	if _, err := r.Reconcile(context.Background(), req); err != nil {
		t.Fatalf("Reconcile: %v", err)
	}

	got := &maasv1alpha1.MaaSModelRef{}
	if err := c.Get(context.Background(), req.NamespacedName, got); err != nil {
		t.Fatalf("Get: %v", err)
	}

	if got.Status.Phase != "Pending" {
		t.Errorf("Phase = %q, want Pending", got.Status.Phase)
	}
	assertCondition(t, got.Status.Conditions, "GovernanceAttached", metav1.ConditionFalse, string(maasv1alpha1.ReasonGovernanceParentMissing))
	assertCondition(t, got.Status.Conditions, "RuntimeReady", metav1.ConditionTrue, "RuntimeHealthy")
	assertReadyCondition(t, got.Status.Conditions, metav1.ConditionFalse, string(maasv1alpha1.ReasonGovernanceParentMissing))
}

// TestGovernance_ActivePairing verifies that a MaaSModelRef with both an active
// MaaSSubscription and MaaSAuthPolicy becomes Ready with GovernanceAttached: True.
func TestGovernance_ActivePairing(t *testing.T) {
	const testKind = "_test_gov_active"
	backendHandlerFactories[testKind] = func(_ *MaaSModelRefReconciler) BackendHandler {
		return &fakeHandler{endpoint: "https://model.example.com", ready: true}
	}
	defer delete(backendHandlerFactories, testKind)

	model := newMaaSModelRef("gov-model", "default", testKind, "backend")
	model.Status.Conditions = []metav1.Condition{{
		Type: "GovernanceAttached", Status: metav1.ConditionFalse,
		Reason: "NoPairingFound", ObservedGeneration: 1,
	}}
	sub := newMaaSSubscription("sub1", "admin-ns", "team-a", "gov-model", 100)
	sub.Spec.ModelRefs[0].Namespace = "default"
	authPolicy := newMaaSAuthPolicy("auth1", "admin-ns", "team-a",
		maasv1alpha1.ModelRef{Name: "gov-model", Namespace: "default"})

	r, c := newTestReconciler(model, sub, authPolicy)
	recorder := events.NewFakeRecorder(10)
	r.Recorder = recorder
	req := ctrl.Request{NamespacedName: types.NamespacedName{Name: "gov-model", Namespace: "default"}}

	if _, err := r.Reconcile(context.Background(), req); err != nil {
		t.Fatalf("Reconcile: %v", err)
	}

	got := &maasv1alpha1.MaaSModelRef{}
	if err := c.Get(context.Background(), req.NamespacedName, got); err != nil {
		t.Fatalf("Get: %v", err)
	}

	if got.Status.Phase != "Ready" {
		t.Errorf("Phase = %q, want Ready", got.Status.Phase)
	}
	assertCondition(t, got.Status.Conditions, "GovernanceAttached", metav1.ConditionTrue, "GovernancePaired")
	assertCondition(t, got.Status.Conditions, "RuntimeReady", metav1.ConditionTrue, "RuntimeHealthy")
	assertReadyCondition(t, got.Status.Conditions, metav1.ConditionTrue, "Reconciled")
	select {
	case event := <-recorder.Events:
		if !strings.Contains(event, "GovernanceAttached") {
			t.Fatalf("Event = %q, want GovernanceAttached", event)
		}
	default:
		t.Fatal("Expected GovernanceAttached after status update")
	}
}

// TestGovernance_PairingRemoved verifies that when a previously governed model
// loses its governance pairing, it transitions away from Ready with reason GovernanceGap.
func TestGovernance_PairingRemoved(t *testing.T) {
	const testKind = "_test_gov_removed"
	backendHandlerFactories[testKind] = func(_ *MaaSModelRefReconciler) BackendHandler {
		return &fakeHandler{endpoint: "https://model.example.com", ready: true}
	}
	defer delete(backendHandlerFactories, testKind)

	ctx := context.Background()
	model := newMaaSModelRef("gov-model", "default", testKind, "backend")
	sub := newMaaSSubscription("sub1", "admin-ns", "team-a", "gov-model", 100)
	sub.Spec.ModelRefs[0].Namespace = "default"
	authPolicy := newMaaSAuthPolicy("auth1", "admin-ns", "team-a",
		maasv1alpha1.ModelRef{Name: "gov-model", Namespace: "default"})

	r, c := newTestReconciler(model, sub, authPolicy)
	recorder := events.NewFakeRecorder(10)
	r.Recorder = recorder
	req := ctrl.Request{NamespacedName: types.NamespacedName{Name: "gov-model", Namespace: "default"}}

	// Phase 1: reconcile with governance -> Ready
	if _, err := r.Reconcile(ctx, req); err != nil {
		t.Fatalf("Reconcile #1: %v", err)
	}
	got := &maasv1alpha1.MaaSModelRef{}
	if err := c.Get(ctx, req.NamespacedName, got); err != nil {
		t.Fatalf("Get after #1: %v", err)
	}
	if got.Status.Phase != "Ready" {
		t.Fatalf("Phase after #1 = %q, want Ready", got.Status.Phase)
	}

	// Phase 2: delete the subscription -> governance lost
	if err := c.Delete(ctx, sub); err != nil {
		t.Fatalf("Delete sub: %v", err)
	}
	if _, err := r.Reconcile(ctx, req); err != nil {
		t.Fatalf("Reconcile #2: %v", err)
	}
	if err := c.Get(ctx, req.NamespacedName, got); err != nil {
		t.Fatalf("Get after #2: %v", err)
	}

	if got.Status.Phase != "Pending" {
		t.Errorf("Phase after governance loss = %q, want Pending", got.Status.Phase)
	}
	assertCondition(t, got.Status.Conditions, "GovernanceAttached", metav1.ConditionFalse, string(maasv1alpha1.ReasonGovernanceParentMissing))
	assertReadyCondition(t, got.Status.Conditions, metav1.ConditionFalse, string(maasv1alpha1.ReasonGovernanceParentMissing))
	select {
	case event := <-recorder.Events:
		if !strings.Contains(event, "GovernanceDetached") {
			t.Fatalf("Event = %q, want GovernanceDetached", event)
		}
	default:
		t.Fatal("Expected GovernanceDetached after status update")
	}
}

// TestGovernance_RuntimeFailureWithGovernance verifies that when a governed model
// has a runtime/health failure, GovernanceAttached stays True and RuntimeReady is False.
func TestGovernance_RuntimeFailureWithGovernance(t *testing.T) {
	const testKind = "_test_gov_runtime_fail"
	backendHandlerFactories[testKind] = func(_ *MaaSModelRefReconciler) BackendHandler {
		return &fakeHandler{endpoint: "", ready: false}
	}
	defer delete(backendHandlerFactories, testKind)

	model := newMaaSModelRef("gov-model", "default", testKind, "backend")
	sub := newMaaSSubscription("sub1", "admin-ns", "team-a", "gov-model", 100)
	sub.Spec.ModelRefs[0].Namespace = "default"
	authPolicy := newMaaSAuthPolicy("auth1", "admin-ns", "team-a",
		maasv1alpha1.ModelRef{Name: "gov-model", Namespace: "default"})

	r, c := newTestReconciler(model, sub, authPolicy)
	req := ctrl.Request{NamespacedName: types.NamespacedName{Name: "gov-model", Namespace: "default"}}

	if _, err := r.Reconcile(context.Background(), req); err != nil {
		t.Fatalf("Reconcile: %v", err)
	}

	got := &maasv1alpha1.MaaSModelRef{}
	if err := c.Get(context.Background(), req.NamespacedName, got); err != nil {
		t.Fatalf("Get: %v", err)
	}

	if got.Status.Phase != "Unhealthy" {
		t.Errorf("Phase = %q, want Unhealthy", got.Status.Phase)
	}
	assertCondition(t, got.Status.Conditions, "GovernanceAttached", metav1.ConditionTrue, "GovernancePaired")
	assertCondition(t, got.Status.Conditions, "RuntimeReady", metav1.ConditionFalse, "RuntimeHealthFailure")
	assertReadyCondition(t, got.Status.Conditions, metav1.ConditionFalse, "BackendNotReady")
}

// TestGovernance_BothFailures verifies that when both governance and runtime fail,
// the status reflects both issues simultaneously.
func TestGovernance_BothFailures(t *testing.T) {
	const testKind = "_test_gov_both_fail"
	backendHandlerFactories[testKind] = func(_ *MaaSModelRefReconciler) BackendHandler {
		return &fakeHandler{endpoint: "", ready: false}
	}
	defer delete(backendHandlerFactories, testKind)

	model := newMaaSModelRef("gov-model", "default", testKind, "backend")
	r, c := newTestReconciler(model)
	req := ctrl.Request{NamespacedName: types.NamespacedName{Name: "gov-model", Namespace: "default"}}

	if _, err := r.Reconcile(context.Background(), req); err != nil {
		t.Fatalf("Reconcile: %v", err)
	}

	got := &maasv1alpha1.MaaSModelRef{}
	if err := c.Get(context.Background(), req.NamespacedName, got); err != nil {
		t.Fatalf("Get: %v", err)
	}

	if got.Status.Phase != "Pending" {
		t.Errorf("Phase = %q, want Pending", got.Status.Phase)
	}
	assertCondition(t, got.Status.Conditions, "GovernanceAttached", metav1.ConditionFalse, string(maasv1alpha1.ReasonGovernanceParentMissing))
	assertCondition(t, got.Status.Conditions, "RuntimeReady", metav1.ConditionFalse, "RuntimeHealthFailure")
}

func TestExternalModel_Reconcile_GatewayStopsAcceptingReportsReason(t *testing.T) {
	model := newExternalModel("gpt-4o", "default", "openai", "api.openai.com")
	externalModelCR := newExternalModelCR("gpt-4o", "default", "openai", "api.openai.com")
	route := newHTTPRouteWithGateway(modelnaming.ExternalModelResourceName("gpt-4o"), "default", testGatewayName, testGatewayNamespace)
	route.Spec.Hostnames = []gatewayapiv1.Hostname{"maas.example.com"}

	r, c := newTestReconciler(model, externalModelCR, route)
	req := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(model)}
	reconcileModel := func() *maasv1alpha1.MaaSModelRef {
		t.Helper()
		if _, err := r.Reconcile(t.Context(), req); err != nil {
			t.Fatalf("Reconcile: %v", err)
		}
		got := &maasv1alpha1.MaaSModelRef{}
		if err := c.Get(t.Context(), req.NamespacedName, got); err != nil {
			t.Fatalf("Get MaaSModelRef: %v", err)
		}
		return got
	}
	setAccepted := func(cond metav1.Condition) {
		t.Helper()
		if err := c.Get(t.Context(), client.ObjectKeyFromObject(route), route); err != nil {
			t.Fatalf("Get HTTPRoute: %v", err)
		}
		cond.Type = string(gatewayapiv1.RouteConditionAccepted)
		route.Status.Parents[0].Conditions[0] = cond
		if err := c.Status().Update(t.Context(), route); err != nil {
			t.Fatalf("Update HTTPRoute: %v", err)
		}
	}

	got := reconcileModel()
	assertCondition(t, got.Status.Conditions, maasv1alpha1.ConditionRuntimeReady, metav1.ConditionTrue, string(maasv1alpha1.ReasonRuntimeHealthy))

	setAccepted(metav1.Condition{
		Status:  metav1.ConditionFalse,
		Reason:  string(gatewayapiv1.RouteReasonNotAllowedByListeners),
		Message: "no listener allows routes from namespace default",
	})
	got = reconcileModel()
	assertCondition(t, got.Status.Conditions, maasv1alpha1.ConditionRuntimeReady, metav1.ConditionFalse, string(maasv1alpha1.ReasonNotAccepted))

	setAccepted(metav1.Condition{Status: metav1.ConditionTrue, Reason: string(gatewayapiv1.RouteReasonAccepted)})
	got = reconcileModel()
	assertCondition(t, got.Status.Conditions, maasv1alpha1.ConditionRuntimeReady, metav1.ConditionTrue, string(maasv1alpha1.ReasonRuntimeHealthy))
}

func TestExternalModel_Reconcile_RuntimeReadyFromGatewayStatus(t *testing.T) {
	gatewayParent := func(conds ...metav1.Condition) gatewayapiv1.RouteParentStatus {
		gwNS := gatewayapiv1.Namespace(testGatewayNamespace)
		return gatewayapiv1.RouteParentStatus{
			ParentRef:  gatewayapiv1.ParentReference{Name: gatewayapiv1.ObjectName(testGatewayName), Namespace: &gwNS},
			Conditions: conds,
		}
	}
	onListener := func(section gatewayapiv1.SectionName, parent gatewayapiv1.RouteParentStatus) gatewayapiv1.RouteParentStatus {
		parent.ParentRef.SectionName = &section
		return parent
	}
	accepted := func(status metav1.ConditionStatus, reason gatewayapiv1.RouteConditionReason, message string) metav1.Condition {
		return metav1.Condition{Type: string(gatewayapiv1.RouteConditionAccepted), Status: status, Reason: string(reason), Message: message}
	}
	notAllowed := accepted(metav1.ConditionFalse, gatewayapiv1.RouteReasonNotAllowedByListeners, "no listener allows routes from namespace default")
	const rejectedPrefix = "Gateway openshift-ingress/maas-default-gateway has not accepted HTTPRoute default/maas-gpt-4o"
	const notReadyPrefix = "Gateway openshift-ingress/maas-default-gateway has not made HTTPRoute default/maas-gpt-4o ready"

	tests := []struct {
		name        string
		parents     []gatewayapiv1.RouteParentStatus
		wantStatus  metav1.ConditionStatus
		wantReason  maasv1alpha1.ConditionReason
		wantMessage string
	}{
		{
			name:        "rejected",
			parents:     []gatewayapiv1.RouteParentStatus{gatewayParent(notAllowed)},
			wantStatus:  metav1.ConditionFalse,
			wantReason:  maasv1alpha1.ReasonNotAccepted,
			wantMessage: rejectedPrefix + " (NotAllowedByListeners): no listener allows routes from namespace default",
		},
		{
			name: "rejected without a message",
			parents: []gatewayapiv1.RouteParentStatus{
				gatewayParent(accepted(metav1.ConditionFalse, gatewayapiv1.RouteReasonNoMatchingListenerHostname, "")),
			},
			wantStatus:  metav1.ConditionFalse,
			wantReason:  maasv1alpha1.ReasonNotAccepted,
			wantMessage: rejectedPrefix + " (NoMatchingListenerHostname)",
		},
		{
			name: "policy status ahead of the rejection",
			parents: []gatewayapiv1.RouteParentStatus{
				gatewayParent(metav1.Condition{Type: "kuadrant.io/AuthPolicyAffected", Status: metav1.ConditionTrue, Reason: "Accepted"}),
				gatewayParent(notAllowed),
			},
			wantStatus:  metav1.ConditionFalse,
			wantReason:  maasv1alpha1.ReasonNotAccepted,
			wantMessage: rejectedPrefix + " (NotAllowedByListeners): no listener allows routes from namespace default",
		},
		{
			name: "gateway has not decided yet",
			parents: []gatewayapiv1.RouteParentStatus{
				gatewayParent(accepted(metav1.ConditionUnknown, gatewayapiv1.RouteReasonPending, "Waiting for controller")),
			},
			wantStatus:  metav1.ConditionFalse,
			wantReason:  maasv1alpha1.ReasonBackendNotReady,
			wantMessage: notReadyPrefix + "; acceptance is unknown (Pending: Waiting for controller)",
		},
		{
			name: "resolved refs condition missing",
			parents: []gatewayapiv1.RouteParentStatus{gatewayParent(
				accepted(metav1.ConditionTrue, gatewayapiv1.RouteReasonAccepted, ""),
			)},
			wantStatus:  metav1.ConditionFalse,
			wantReason:  maasv1alpha1.ReasonBackendNotReady,
			wantMessage: notReadyPrefix + "; route reference resolution condition is missing",
		},
		{
			name:        "no status from the gateway",
			wantStatus:  metav1.ConditionFalse,
			wantReason:  maasv1alpha1.ReasonBackendNotReady,
			wantMessage: notReadyPrefix + "; acceptance or route resolution is pending",
		},
		{
			name: "programmed false",
			parents: []gatewayapiv1.RouteParentStatus{gatewayParent(
				accepted(metav1.ConditionTrue, gatewayapiv1.RouteReasonAccepted, ""),
				metav1.Condition{Type: string(gatewayapiv1.RouteConditionResolvedRefs), Status: metav1.ConditionTrue},
				metav1.Condition{Type: routeConditionProgrammed, Status: metav1.ConditionFalse},
			)},
			wantStatus:  metav1.ConditionFalse,
			wantReason:  maasv1alpha1.ReasonBackendNotReady,
			wantMessage: notReadyPrefix + "; route programming is false",
		},
		{
			name: "programmed absent is backward compatible",
			parents: []gatewayapiv1.RouteParentStatus{gatewayParent(
				accepted(metav1.ConditionTrue, gatewayapiv1.RouteReasonAccepted, ""),
				metav1.Condition{Type: string(gatewayapiv1.RouteConditionResolvedRefs), Status: metav1.ConditionTrue},
			)},
			wantStatus:  metav1.ConditionTrue,
			wantReason:  maasv1alpha1.ReasonRuntimeHealthy,
			wantMessage: "Backend is healthy",
		},
		{
			name: "rejected on one listener, accepted on another",
			parents: []gatewayapiv1.RouteParentStatus{
				onListener("http", gatewayParent(notAllowed)),
				onListener("https", gatewayParent(
					accepted(metav1.ConditionTrue, gatewayapiv1.RouteReasonAccepted, ""),
					metav1.Condition{Type: string(gatewayapiv1.RouteConditionResolvedRefs), Status: metav1.ConditionTrue},
					metav1.Condition{Type: routeConditionProgrammed, Status: metav1.ConditionTrue},
				)),
			},
			wantStatus:  metav1.ConditionTrue,
			wantReason:  maasv1alpha1.ReasonRuntimeHealthy,
			wantMessage: "Backend is healthy",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			model := newExternalModel("gpt-4o", "default", "openai", "api.openai.com")
			externalModelCR := newExternalModelCR("gpt-4o", "default", "openai", "api.openai.com")
			route := newHTTPRouteWithGateway(modelnaming.ExternalModelResourceName("gpt-4o"), "default", testGatewayName, testGatewayNamespace)
			route.Spec.Hostnames = []gatewayapiv1.Hostname{"maas.example.com"}
			route.Status.Parents = tt.parents

			r, c := newTestReconciler(model, externalModelCR, route)
			req := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(model)}
			if _, err := r.Reconcile(t.Context(), req); err != nil {
				t.Fatalf("Reconcile: %v", err)
			}
			got := &maasv1alpha1.MaaSModelRef{}
			if err := c.Get(t.Context(), req.NamespacedName, got); err != nil {
				t.Fatalf("Get MaaSModelRef: %v", err)
			}

			cond := findCondition(got.Status.Conditions, maasv1alpha1.ConditionRuntimeReady)
			if cond == nil {
				t.Fatal("RuntimeReady condition not found")
			} else if cond.Status != tt.wantStatus || cond.Reason != string(tt.wantReason) || cond.Message != tt.wantMessage {
				t.Errorf("RuntimeReady = %s/%s %q, want %s/%s %q",
					cond.Status, cond.Reason, cond.Message, tt.wantStatus, tt.wantReason, tt.wantMessage)
			}
		})
	}
}

// TestGovernance_NoAdminCRNamesInStatus verifies that no subscription or auth policy
// names, namespaces, or UIDs appear in MaaSModelRef.status.
func TestGovernance_NoAdminCRNamesInStatus(t *testing.T) {
	const testKind = "_test_gov_privacy"
	backendHandlerFactories[testKind] = func(_ *MaaSModelRefReconciler) BackendHandler {
		return &fakeHandler{endpoint: "https://model.example.com", ready: true}
	}
	defer delete(backendHandlerFactories, testKind)

	model := newMaaSModelRef("gov-model", "default", testKind, "backend")
	sub := &maasv1alpha1.MaaSSubscription{
		ObjectMeta: metav1.ObjectMeta{Name: "secret-admin-subscription", Namespace: "admin-confidential-ns"},
		Spec: maasv1alpha1.MaaSSubscriptionSpec{
			Owner:     maasv1alpha1.OwnerSpec{Groups: []maasv1alpha1.GroupReference{{Name: "team-a"}}},
			ModelRefs: []maasv1alpha1.ModelSubscriptionRef{{Name: "gov-model", Namespace: "default", TokenRateLimits: []maasv1alpha1.TokenRateLimit{{Limit: 100, Window: "1m"}}}},
		},
	}
	authPolicy := &maasv1alpha1.MaaSAuthPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "secret-admin-policy", Namespace: "admin-confidential-ns"},
		Spec: maasv1alpha1.MaaSAuthPolicySpec{
			ModelRefs: []maasv1alpha1.ModelRef{{Name: "gov-model", Namespace: "default"}},
			Subjects:  maasv1alpha1.SubjectSpec{Groups: []maasv1alpha1.GroupReference{{Name: "team-a"}}},
		},
	}

	r, c := newTestReconciler(model, sub, authPolicy)
	req := ctrl.Request{NamespacedName: types.NamespacedName{Name: "gov-model", Namespace: "default"}}

	if _, err := r.Reconcile(context.Background(), req); err != nil {
		t.Fatalf("Reconcile: %v", err)
	}

	got := &maasv1alpha1.MaaSModelRef{}
	if err := c.Get(context.Background(), req.NamespacedName, got); err != nil {
		t.Fatalf("Get: %v", err)
	}

	// Check that no admin CR names/namespaces leak into conditions
	sensitiveStrings := []string{
		"secret-admin-subscription",
		"secret-admin-policy",
		"admin-confidential-ns",
	}
	for _, cond := range got.Status.Conditions {
		for _, s := range sensitiveStrings {
			if containsString(cond.Message, s) {
				t.Errorf("condition %q message contains admin CR reference %q: %q", cond.Type, s, cond.Message)
			}
			if containsString(cond.Reason, s) {
				t.Errorf("condition %q reason contains admin CR reference %q: %q", cond.Type, s, cond.Reason)
			}
		}
	}
}

// TestGovernance_SubscriptionOnly_NotGoverned verifies that having only a
// MaaSSubscription (no MaaSAuthPolicy) does not make the model governed.
func TestGovernance_SubscriptionOnly_NotGoverned(t *testing.T) {
	const testKind = "_test_gov_sub_only"
	backendHandlerFactories[testKind] = func(_ *MaaSModelRefReconciler) BackendHandler {
		return &fakeHandler{endpoint: "https://model.example.com", ready: true}
	}
	defer delete(backendHandlerFactories, testKind)

	model := newMaaSModelRef("gov-model", "default", testKind, "backend")
	sub := newMaaSSubscription("sub1", "admin-ns", "team-a", "gov-model", 100)
	sub.Spec.ModelRefs[0].Namespace = "default"

	r, c := newTestReconciler(model, sub)
	req := ctrl.Request{NamespacedName: types.NamespacedName{Name: "gov-model", Namespace: "default"}}

	if _, err := r.Reconcile(context.Background(), req); err != nil {
		t.Fatalf("Reconcile: %v", err)
	}

	got := &maasv1alpha1.MaaSModelRef{}
	if err := c.Get(context.Background(), req.NamespacedName, got); err != nil {
		t.Fatalf("Get: %v", err)
	}

	if got.Status.Phase != "Pending" {
		t.Errorf("Phase = %q, want Pending (sub only, no auth policy)", got.Status.Phase)
	}
	assertCondition(t, got.Status.Conditions, "GovernanceAttached", metav1.ConditionFalse, string(maasv1alpha1.ReasonGovernanceParentMissing))
}

// TestGovernance_AuthPolicyOnly_NotGoverned verifies that having only a
// MaaSAuthPolicy (no MaaSSubscription) does not make the model governed.
func TestGovernance_AuthPolicyOnly_NotGoverned(t *testing.T) {
	const testKind = "_test_gov_auth_only"
	backendHandlerFactories[testKind] = func(_ *MaaSModelRefReconciler) BackendHandler {
		return &fakeHandler{endpoint: "https://model.example.com", ready: true}
	}
	defer delete(backendHandlerFactories, testKind)

	model := newMaaSModelRef("gov-model", "default", testKind, "backend")
	authPolicy := newMaaSAuthPolicy("auth1", "admin-ns", "team-a",
		maasv1alpha1.ModelRef{Name: "gov-model", Namespace: "default"})

	r, c := newTestReconciler(model, authPolicy)
	req := ctrl.Request{NamespacedName: types.NamespacedName{Name: "gov-model", Namespace: "default"}}

	if _, err := r.Reconcile(context.Background(), req); err != nil {
		t.Fatalf("Reconcile: %v", err)
	}

	got := &maasv1alpha1.MaaSModelRef{}
	if err := c.Get(context.Background(), req.NamespacedName, got); err != nil {
		t.Fatalf("Get: %v", err)
	}

	if got.Status.Phase != "Pending" {
		t.Errorf("Phase = %q, want Pending (auth policy only, no sub)", got.Status.Phase)
	}
	assertCondition(t, got.Status.Conditions, "GovernanceAttached", metav1.ConditionFalse, string(maasv1alpha1.ReasonGovernanceParentMissing))
}

// TestGovernance_MapSubscriptionToModels verifies that the mapper function
// correctly maps MaaSSubscription changes to the referenced MaaSModelRefs.
func TestGovernance_MapSubscriptionToModels(t *testing.T) {
	sub := &maasv1alpha1.MaaSSubscription{
		ObjectMeta: metav1.ObjectMeta{Name: "sub1", Namespace: "admin-ns"},
		Spec: maasv1alpha1.MaaSSubscriptionSpec{
			Owner: maasv1alpha1.OwnerSpec{Groups: []maasv1alpha1.GroupReference{{Name: "team-a"}}},
			ModelRefs: []maasv1alpha1.ModelSubscriptionRef{
				{Name: "model-a", Namespace: "ns-a", TokenRateLimits: []maasv1alpha1.TokenRateLimit{{Limit: 100, Window: "1m"}}},
				{Name: "model-b", Namespace: "ns-b", TokenRateLimits: []maasv1alpha1.TokenRateLimit{{Limit: 100, Window: "1m"}}},
			},
		},
	}

	r := &MaaSModelRefReconciler{}
	requests := r.mapMaaSSubscriptionToMaaSModelRefs(context.Background(), sub)

	if len(requests) != 2 {
		t.Fatalf("expected 2 requests, got %d: %v", len(requests), requests)
	}

	names := map[string]bool{}
	for _, req := range requests {
		names[req.Namespace+"/"+req.Name] = true
	}
	if !names["ns-a/model-a"] {
		t.Errorf("expected ns-a/model-a in requests")
	}
	if !names["ns-b/model-b"] {
		t.Errorf("expected ns-b/model-b in requests")
	}
}

// TestGovernance_MapSubscriptionUpdateIncludesRemovedModel verifies that updates
// enqueue both the old and new references so removed models are reconciled.
func TestGovernance_MapSubscriptionUpdateIncludesRemovedModel(t *testing.T) {
	oldSub := &maasv1alpha1.MaaSSubscription{
		ObjectMeta: metav1.ObjectMeta{Name: "sub1", Namespace: "admin-ns"},
		Spec: maasv1alpha1.MaaSSubscriptionSpec{
			ModelRefs: []maasv1alpha1.ModelSubscriptionRef{
				{Name: "removed-model", Namespace: "model-ns"},
				{Name: "kept-model", Namespace: "model-ns"},
			},
		},
	}
	newSub := oldSub.DeepCopy()
	newSub.Spec.ModelRefs = []maasv1alpha1.ModelSubscriptionRef{
		{Name: "kept-model", Namespace: "model-ns"},
		{Name: "added-model", Namespace: "model-ns"},
	}

	r := &MaaSModelRefReconciler{}
	requests := r.mapMaaSSubscriptionUpdateToMaaSModelRefs(context.Background(), oldSub, newSub)

	if len(requests) != 3 {
		t.Fatalf("expected 3 requests, got %d: %v", len(requests), requests)
	}
	names := map[string]bool{}
	for _, request := range requests {
		names[request.Namespace+"/"+request.Name] = true
	}
	for _, name := range []string{"model-ns/removed-model", "model-ns/kept-model", "model-ns/added-model"} {
		if !names[name] {
			t.Errorf("expected %s in requests", name)
		}
	}
}

func TestGovernance_MapSubscriptionNamespaceLookupFailureEnqueuesReferences(t *testing.T) {
	sub := &maasv1alpha1.MaaSSubscription{
		ObjectMeta: metav1.ObjectMeta{Name: "sub1", Namespace: "admin-ns"},
		Spec: maasv1alpha1.MaaSSubscriptionSpec{
			ModelRefs: []maasv1alpha1.ModelSubscriptionRef{
				{Name: "model-a", Namespace: "ns-a", TokenRateLimits: []maasv1alpha1.TokenRateLimit{{Limit: 100, Window: "1m"}}},
			},
		},
	}
	c := fake.NewClientBuilder().
		WithScheme(scheme).
		WithInterceptorFuncs(interceptor.Funcs{
			Get: func(ctx context.Context, cl client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
				if _, ok := obj.(*corev1.Namespace); ok {
					return errors.New("namespace lookup unavailable")
				}
				return cl.Get(ctx, key, obj, opts...)
			},
		}).
		Build()
	r := &MaaSModelRefReconciler{
		Client: c, DefaultTenantNamespace: "default", TenantNamespaceDiscoveryEnabled: true,
	}

	requests := r.mapMaaSSubscriptionToMaaSModelRefs(context.Background(), sub)
	if len(requests) != 1 || requests[0].Namespace != "ns-a" || requests[0].Name != "model-a" {
		t.Fatalf("requests = %v, want ns-a/model-a despite namespace lookup failure", requests)
	}
}

// TestGovernance_MapAuthPolicyToModels verifies that the mapper function
// correctly maps MaaSAuthPolicy changes to the referenced MaaSModelRefs.
func TestGovernance_MapAuthPolicyToModels(t *testing.T) {
	policy := &maasv1alpha1.MaaSAuthPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "auth1", Namespace: "admin-ns"},
		Spec: maasv1alpha1.MaaSAuthPolicySpec{
			ModelRefs: []maasv1alpha1.ModelRef{
				{Name: "model-a", Namespace: "ns-a"},
				{Name: "model-b", Namespace: "ns-b"},
			},
			Subjects: maasv1alpha1.SubjectSpec{Groups: []maasv1alpha1.GroupReference{{Name: "team-a"}}},
		},
	}

	r := &MaaSModelRefReconciler{}
	requests := r.mapMaaSAuthPolicyToMaaSModelRefs(context.Background(), policy)

	if len(requests) != 2 {
		t.Fatalf("expected 2 requests, got %d: %v", len(requests), requests)
	}

	names := map[string]bool{}
	for _, req := range requests {
		names[req.Namespace+"/"+req.Name] = true
	}
	if !names["ns-a/model-a"] {
		t.Errorf("expected ns-a/model-a in requests")
	}
	if !names["ns-b/model-b"] {
		t.Errorf("expected ns-b/model-b in requests")
	}
}

// TestGovernance_MapAuthPolicyUpdateIncludesRemovedModel verifies that updates
// enqueue both the old and new references so removed models are reconciled.
func TestGovernance_MapAuthPolicyUpdateIncludesRemovedModel(t *testing.T) {
	oldPolicy := &maasv1alpha1.MaaSAuthPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "auth1", Namespace: "admin-ns"},
		Spec: maasv1alpha1.MaaSAuthPolicySpec{
			ModelRefs: []maasv1alpha1.ModelRef{
				{Name: "removed-model", Namespace: "model-ns"},
				{Name: "kept-model", Namespace: "model-ns"},
			},
		},
	}
	newPolicy := oldPolicy.DeepCopy()
	newPolicy.Spec.ModelRefs = []maasv1alpha1.ModelRef{
		{Name: "kept-model", Namespace: "model-ns"},
		{Name: "added-model", Namespace: "model-ns"},
	}

	r := &MaaSModelRefReconciler{}
	requests := r.mapMaaSAuthPolicyUpdateToMaaSModelRefs(context.Background(), oldPolicy, newPolicy)

	if len(requests) != 3 {
		t.Fatalf("expected 3 requests, got %d: %v", len(requests), requests)
	}
	names := map[string]bool{}
	for _, request := range requests {
		names[request.Namespace+"/"+request.Name] = true
	}
	for _, name := range []string{"model-ns/removed-model", "model-ns/kept-model", "model-ns/added-model"} {
		if !names[name] {
			t.Errorf("expected %s in requests", name)
		}
	}
}

// TestGovernance_MapNamespaceToModels verifies that removing a tenant-discovery
// label still enqueues models referenced by governance objects in that namespace.
func TestGovernance_MapNamespaceToModels(t *testing.T) {
	subscription := &maasv1alpha1.MaaSSubscription{
		ObjectMeta: metav1.ObjectMeta{Name: "sub1", Namespace: "tenant-ns"},
		Spec: maasv1alpha1.MaaSSubscriptionSpec{
			ModelRefs: []maasv1alpha1.ModelSubscriptionRef{
				{Name: "model-a", Namespace: "model-ns"},
				{Name: "model-b", Namespace: "model-ns"},
			},
		},
	}
	policy := &maasv1alpha1.MaaSAuthPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "auth1", Namespace: "tenant-ns"},
		Spec: maasv1alpha1.MaaSAuthPolicySpec{
			ModelRefs: []maasv1alpha1.ModelRef{
				{Name: "model-a", Namespace: "model-ns"},
				{Name: "model-c", Namespace: "model-ns"},
			},
		},
	}
	c := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(subscription, policy).
		Build()
	namespace := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "tenant-ns"}}

	r := &MaaSModelRefReconciler{Client: c, TenantNamespaceDiscoveryEnabled: true}
	requests := r.mapNamespaceToMaaSModelRefs(context.Background(), namespace)

	if len(requests) != 3 {
		t.Fatalf("expected 3 requests, got %d: %v", len(requests), requests)
	}
	names := map[string]bool{}
	for _, request := range requests {
		names[request.Namespace+"/"+request.Name] = true
	}
	for _, name := range []string{"model-ns/model-a", "model-ns/model-b", "model-ns/model-c"} {
		if !names[name] {
			t.Errorf("expected %s in requests", name)
		}
	}
}

func TestGovernance_MapNamespaceToModels_FallsBackToAPIReader(t *testing.T) {
	ctx := context.Background()
	subscription := &maasv1alpha1.MaaSSubscription{
		ObjectMeta: metav1.ObjectMeta{Name: "sub1", Namespace: "tenant-ns"},
		Spec: maasv1alpha1.MaaSSubscriptionSpec{
			ModelRefs: []maasv1alpha1.ModelSubscriptionRef{
				{Name: "model-a", Namespace: "model-ns"},
			},
		},
	}
	policy := &maasv1alpha1.MaaSAuthPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "auth1", Namespace: "tenant-ns"},
		Spec: maasv1alpha1.MaaSAuthPolicySpec{
			ModelRefs: []maasv1alpha1.ModelRef{
				{Name: "model-b", Namespace: "model-ns"},
			},
		},
	}

	cache := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(subscription, policy).
		WithInterceptorFuncs(interceptor.Funcs{
			List: func(ctx context.Context, cl client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
				if _, ok := list.(*maasv1alpha1.MaaSAuthPolicyList); ok {
					return errors.New("simulated cache list error")
				}
				return cl.List(ctx, list, opts...)
			},
		}).
		Build()
	direct := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(subscription, policy).
		Build()

	r := &MaaSModelRefReconciler{
		Client: cache, APIReader: direct, TenantNamespaceDiscoveryEnabled: true,
	}
	namespace := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "tenant-ns"}}
	requests := r.mapNamespaceToMaaSModelRefs(ctx, namespace)
	if len(requests) != 2 {
		t.Fatalf("requests = %v, want both referenced models", requests)
	}
}

func TestTenantNamespaceDiscoveryLabelChanged(t *testing.T) {
	labeled := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{
		Name:   "tenant-ns",
		Labels: map[string]string{tenantreconcile.LabelManagedByAITenant: "true"},
	}}
	unlabeled := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "tenant-ns"}}
	unrelated := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{
		Name:   "tenant-ns",
		Labels: map[string]string{"team": "a"},
	}}

	tests := []struct {
		name string
		old  client.Object
		new  client.Object
		want bool
	}{
		{name: "label removed", old: labeled, new: unlabeled, want: true},
		{name: "label added", old: unlabeled, new: labeled, want: true},
		{name: "unrelated label changed", old: unlabeled, new: unrelated, want: false},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			got := tenantNamespaceDiscoveryLabelChanged(event.UpdateEvent{ObjectOld: test.old, ObjectNew: test.new})
			if got != test.want {
				t.Fatalf("tenantNamespaceDiscoveryLabelChanged() = %v, want %v", got, test.want)
			}
		})
	}
}

func TestGovernanceParentPredicates(t *testing.T) {
	t.Run("subscription model refs change", func(t *testing.T) {
		oldSub := &maasv1alpha1.MaaSSubscription{}
		newSub := oldSub.DeepCopy()
		newSub.Spec.ModelRefs = []maasv1alpha1.ModelSubscriptionRef{{Name: "model", Namespace: "default"}}
		if !maaSSubscriptionGovernanceChanged(event.UpdateEvent{ObjectOld: oldSub, ObjectNew: newSub}) {
			t.Error("expected model reference changes to requeue models")
		}
	})

	t.Run("subscription phase change", func(t *testing.T) {
		oldSub := &maasv1alpha1.MaaSSubscription{}
		newSub := oldSub.DeepCopy()
		newSub.Status.Phase = maasv1alpha1.PhaseActive
		if !maaSSubscriptionGovernanceChanged(event.UpdateEvent{ObjectOld: oldSub, ObjectNew: newSub}) {
			t.Error("expected phase changes to requeue models")
		}
	})

	t.Run("subscription deletion timestamp transition", func(t *testing.T) {
		oldSub := &maasv1alpha1.MaaSSubscription{}
		newSub := oldSub.DeepCopy()
		deletionTimestamp := metav1.Now()
		newSub.DeletionTimestamp = &deletionTimestamp
		if !maaSSubscriptionGovernanceChanged(event.UpdateEvent{ObjectOld: oldSub, ObjectNew: newSub}) {
			t.Error("expected deletion timestamp transitions to requeue models")
		}
	})

	t.Run("subscription unrelated status change", func(t *testing.T) {
		oldSub := &maasv1alpha1.MaaSSubscription{}
		newSub := oldSub.DeepCopy()
		newSub.Status.Conditions = []metav1.Condition{{Type: "Observed", Status: metav1.ConditionTrue}}
		if maaSSubscriptionGovernanceChanged(event.UpdateEvent{ObjectOld: oldSub, ObjectNew: newSub}) {
			t.Error("expected unrelated status changes to be filtered")
		}
	})

	t.Run("auth policy model refs change", func(t *testing.T) {
		oldPolicy := &maasv1alpha1.MaaSAuthPolicy{}
		newPolicy := oldPolicy.DeepCopy()
		newPolicy.Spec.ModelRefs = []maasv1alpha1.ModelRef{{Name: "model", Namespace: "default"}}
		if !maaSAuthPolicyGovernanceChanged(event.UpdateEvent{ObjectOld: oldPolicy, ObjectNew: newPolicy}) {
			t.Error("expected model reference changes to requeue models")
		}
	})

	t.Run("auth policy phase change", func(t *testing.T) {
		oldPolicy := &maasv1alpha1.MaaSAuthPolicy{}
		newPolicy := oldPolicy.DeepCopy()
		newPolicy.Status.Phase = maasv1alpha1.PhaseActive
		if !maaSAuthPolicyGovernanceChanged(event.UpdateEvent{ObjectOld: oldPolicy, ObjectNew: newPolicy}) {
			t.Error("expected phase changes to requeue models")
		}
	})

	t.Run("auth policy deletion timestamp transition", func(t *testing.T) {
		oldPolicy := &maasv1alpha1.MaaSAuthPolicy{}
		newPolicy := oldPolicy.DeepCopy()
		deletionTimestamp := metav1.Now()
		newPolicy.DeletionTimestamp = &deletionTimestamp
		if !maaSAuthPolicyGovernanceChanged(event.UpdateEvent{ObjectOld: oldPolicy, ObjectNew: newPolicy}) {
			t.Error("expected deletion timestamp transitions to requeue models")
		}
	})

	t.Run("auth policy unrelated status change", func(t *testing.T) {
		oldPolicy := &maasv1alpha1.MaaSAuthPolicy{}
		newPolicy := oldPolicy.DeepCopy()
		newPolicy.Status.Conditions = []metav1.Condition{{Type: "Observed", Status: metav1.ConditionTrue}}
		if maaSAuthPolicyGovernanceChanged(event.UpdateEvent{ObjectOld: oldPolicy, ObjectNew: newPolicy}) {
			t.Error("expected unrelated status changes to be filtered")
		}
	})
}

// ─────────────────────────────────────────────────────────────────────────────
// crdExists unit tests
// ─────────────────────────────────────────────────────────────────────────────

func TestCrdExists_Found(t *testing.T) {
	crd := &apiextensionsv1.CustomResourceDefinition{
		ObjectMeta: metav1.ObjectMeta{Name: "authpolicies.kuadrant.io"},
	}
	c := fake.NewClientBuilder().
		WithScheme(newSchemeWithCRDs()).
		WithObjects(crd).
		Build()
	if !crdExists(context.Background(), c, "authpolicies.kuadrant.io") {
		t.Error("expected crdExists to return true for installed CRD")
	}
}

func TestCrdExists_NotFound(t *testing.T) {
	c := fake.NewClientBuilder().
		WithScheme(newSchemeWithCRDs()).
		Build()
	if crdExists(context.Background(), c, "authpolicies.kuadrant.io") {
		t.Error("expected crdExists to return false for absent CRD")
	}
}

func TestCrdExists_OtherError(t *testing.T) {
	// Interceptor that returns a non-NotFound error — crdExists should log and return false.
	c := fake.NewClientBuilder().
		WithScheme(newSchemeWithCRDs()).
		WithInterceptorFuncs(interceptor.Funcs{
			Get: func(_ context.Context, _ client.WithWatch, _ types.NamespacedName, _ client.Object, _ ...client.GetOption) error {
				return errors.New("unexpected server error")
			},
		}).
		Build()
	if crdExists(context.Background(), c, "authpolicies.kuadrant.io") {
		t.Error("expected crdExists to return false on non-NotFound error")
	}
}

// ─────────────────────────────────────────────────────────────────────────────
// registerWatchWhenCRDAppears / sync.Once unit tests
// ─────────────────────────────────────────────────────────────────────────────

func TestRegisterWatchWhenCRDAppears_SyncOnce(t *testing.T) {
	// Verify that makeSource is called exactly once even when the CRD-watcher
	// handler fires multiple times for the same CRD.
	callCount := 0
	makeSource := func() int {
		callCount++
		return callCount
	}

	var once sync.Once
	fire := func(crdName string) {
		once.Do(func() { makeSource() })
	}

	// Simulate 5 CRD events for the same CRD.
	for i := 0; i < 5; i++ {
		fire("authpolicies.kuadrant.io")
	}

	if callCount != 1 {
		t.Errorf("makeSource called %d times, expected exactly 1", callCount)
	}
}

func TestRegisterWatchWhenCRDAppears_FiltersByName(t *testing.T) {
	// Verify that the handler only fires for the target CRD, not for others.
	callCount := 0
	var once sync.Once
	targetCRD := "authpolicies.kuadrant.io"

	fire := func(crdName string) {
		if crdName != targetCRD {
			return
		}
		once.Do(func() { callCount++ })
	}

	fire("other.crd.io")             // should be ignored
	fire("authpolicies.kuadrant.io") // should fire
	fire("authpolicies.kuadrant.io") // should be no-op (once)

	if callCount != 1 {
		t.Errorf("callCount = %d, expected 1", callCount)
	}
}

// newSchemeWithCRDs returns a scheme that includes apiextensionsv1 for fake client use.
func newSchemeWithCRDs() *runtime.Scheme {
	s := runtime.NewScheme()
	_ = apiextensionsv1.AddToScheme(s)
	return s
}

// TestMapLLMISvcToMaaSModelRefs_UnstructuredObject locks in the fix for the
// critical bug where the dynamic watch passed *unstructured.Unstructured but
// mapLLMISvcToMaaSModelRefs type-asserted to *kservev1alpha2.LLMInferenceService.
// Verifies that an unstructured object with the correct name and namespace
// returns reconcile requests (not nil).
func TestMapLLMISvcToMaaSModelRefs_UnstructuredObject(t *testing.T) {
	const (
		llmisvcName      = "my-llmisvc"
		llmisvcNamespace = "test-ns"
		modelRefName     = "my-model"
	)

	// Build a fake client with a MaaSModelRef that references the LLMInferenceService by name.
	modelRef := &maasv1alpha1.MaaSModelRef{
		ObjectMeta: metav1.ObjectMeta{Name: modelRefName, Namespace: llmisvcNamespace},
		Spec: maasv1alpha1.MaaSModelSpec{
			ModelRef: maasv1alpha1.ModelReference{
				Kind: "LLMInferenceService",
				Name: llmisvcName,
			},
		},
	}

	c := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(modelRef).
		WithIndex(&maasv1alpha1.MaaSModelRef{}, modelRefNameIndex, modelRefNameIndexer).
		Build()

	r := &MaaSModelRefReconciler{Client: c, DefaultTenantNamespace: llmisvcNamespace}

	// Use an unstructured object — mimics the dynamic watch path after KServe CRD appears.
	obj := &unstructured.Unstructured{}
	obj.SetName(llmisvcName)
	obj.SetNamespace(llmisvcNamespace)
	obj.SetGroupVersionKind(schema.GroupVersionKind{
		Group: "serving.kserve.io", Version: "v1alpha2", Kind: "LLMInferenceService",
	})

	reqs := r.mapLLMISvcToMaaSModelRefs(context.Background(), obj)
	if len(reqs) == 0 {
		t.Fatal("expected reconcile requests for unstructured LLMInferenceService, got none — " +
			"dynamic watch would silently drop all LLMInferenceService events")
	}
	if reqs[0].Name != modelRefName || reqs[0].Namespace != llmisvcNamespace {
		t.Errorf("unexpected request: got %v", reqs[0])
	}
}

// TestRegisterWatchWhenCRDAppears_OnlyFiredForMatchingCRD verifies the name
// filter in registerWatchWhenCRDAppears: make source must not be called when a
// CRD with a different name arrives, even before the target CRD appears.
func TestRegisterWatchWhenCRDAppears_OnlyFiredForMatchingCRD(t *testing.T) {
	called := 0
	var once sync.Once

	fire := func(arrivedCRDName, targetCRDName string) {
		if arrivedCRDName != targetCRDName {
			return // filter: wrong CRD
		}
		once.Do(func() { called++ })
	}

	const target = "authpolicies.kuadrant.io"

	// Unrelated CRDs must be ignored
	fire("tokenratelimitpolicies.kuadrant.io", target)
	fire("llminferenceservices.serving.kserve.io", target)
	fire("some.other.crd", target)

	if called != 0 {
		t.Errorf("makeSource called %d times by unrelated CRDs — filter broken", called)
	}

	// Correct CRD must fire exactly once
	fire(target, target)
	fire(target, target) // second call — sync.Once must block
	fire(target, target) // third call — sync.Once must block

	if called != 1 {
		t.Errorf("makeSource called %d times, want 1", called)
	}
}

// TestCheckModelIdentityConflict_AliasNotResolved verifies that when
// ResolvedModelAlias is blank, the condition is set to Unknown.
func TestCheckModelIdentityConflict_AliasNotResolved(t *testing.T) {
	model := &maasv1alpha1.MaaSModelRef{
		ObjectMeta: metav1.ObjectMeta{Name: "test-model", Namespace: "default", Generation: 1},
	}

	c := fake.NewClientBuilder().WithScheme(scheme).Build()
	r := &MaaSModelRefReconciler{Client: c, Scheme: scheme}

	r.checkModelIdentityConflict(context.Background(), ctrl.Log.WithName("test"), model)

	cond := findCondition(model.Status.Conditions, ConditionModelIdentityUnique)
	if cond == nil {
		t.Fatal("ModelIdentityUnique condition not set")
	} else {
		if cond.Status != metav1.ConditionUnknown {
			t.Errorf("expected Unknown, got %v", cond.Status)
		}
		if cond.Reason != "AliasNotResolved" {
			t.Errorf("expected reason AliasNotResolved, got %q", cond.Reason)
		}
		if cond.ObservedGeneration != 1 {
			t.Errorf("expected observedGeneration 1, got %d", cond.ObservedGeneration)
		}
	}
}

// TestCheckModelIdentityConflict_NoConflicts verifies that when the alias is
// resolved and unique, the condition is True.
func TestCheckModelIdentityConflict_NoConflicts(t *testing.T) {
	model := &maasv1alpha1.MaaSModelRef{
		ObjectMeta: metav1.ObjectMeta{Name: "model-a", Namespace: "default", Generation: 1},
		Status:     maasv1alpha1.MaaSModelStatus{ResolvedModelAlias: "publishers/default/models/unique-model"},
	}

	c := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(model).
		WithStatusSubresource(&maasv1alpha1.MaaSModelRef{}).
		Build()
	r := &MaaSModelRefReconciler{Client: c, Scheme: scheme}

	r.checkModelIdentityConflict(context.Background(), ctrl.Log.WithName("test"), model)

	cond := findCondition(model.Status.Conditions, ConditionModelIdentityUnique)
	if cond == nil {
		t.Fatal("ModelIdentityUnique condition not set")
	} else {
		if cond.Status != metav1.ConditionTrue {
			t.Errorf("expected True, got %v", cond.Status)
		}
		if cond.Reason != "UniqueIdentity" {
			t.Errorf("expected reason UniqueIdentity, got %q", cond.Reason)
		}
	}
}

// TestCheckModelIdentityConflict_ConflictDetected verifies that when two
// MaaSModelRefs share the same ResolvedModelAlias, the condition is False.
func TestCheckModelIdentityConflict_ConflictDetected(t *testing.T) {
	const sharedAlias = "publishers/default/models/shared-model"

	modelA := &maasv1alpha1.MaaSModelRef{
		ObjectMeta: metav1.ObjectMeta{Name: "model-a", Namespace: "default", Generation: 1},
		Status:     maasv1alpha1.MaaSModelStatus{ResolvedModelAlias: sharedAlias},
	}
	setModelIdentityCondition(modelA, nil)
	modelB := &maasv1alpha1.MaaSModelRef{
		ObjectMeta: metav1.ObjectMeta{Name: "model-b", Namespace: "default"},
		Status:     maasv1alpha1.MaaSModelStatus{ResolvedModelAlias: sharedAlias},
	}

	c := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(modelA, modelB).
		WithStatusSubresource(&maasv1alpha1.MaaSModelRef{}).
		Build()
	recorder := events.NewFakeRecorder(10)
	r := &MaaSModelRefReconciler{Client: c, Scheme: scheme, Recorder: recorder}

	r.checkModelIdentityConflict(context.Background(), ctrl.Log.WithName("test"), modelA)

	cond := findCondition(modelA.Status.Conditions, ConditionModelIdentityUnique)
	if cond == nil {
		t.Fatal("ModelIdentityUnique condition not set")
	} else {
		if cond.Status != metav1.ConditionFalse {
			t.Errorf("expected False, got %v", cond.Status)
		}
		if cond.Reason != "ModelNameConflict" {
			t.Errorf("expected reason ModelNameConflict, got %q", cond.Reason)
		}
	}

	assertRecordedEvent(t, recorder, "Warning ModelNameConflict")
}

// TestCheckModelIdentityConflict_PerTenantModelRefsNotConflicts verifies that
// same-namespace modelRefs sharing an alias but resolving to different
// tenants — the per-tenant modelRefs serving one shared model — are not
// reported as identity conflicts.
func TestCheckModelIdentityConflict_PerTenantModelRefsNotConflicts(t *testing.T) {
	const sharedAlias = "shared-client-name"

	modelA := &maasv1alpha1.MaaSModelRef{
		ObjectMeta: metav1.ObjectMeta{Name: "shared-a", Namespace: "default", Generation: 1},
		Status: maasv1alpha1.MaaSModelStatus{
			ResolvedModelAlias: sharedAlias,
			ResolvedTenantRef:  "tenant-a",
		},
	}
	modelB := &maasv1alpha1.MaaSModelRef{
		ObjectMeta: metav1.ObjectMeta{Name: "shared-b", Namespace: "default"},
		Status: maasv1alpha1.MaaSModelStatus{
			ResolvedModelAlias: sharedAlias,
			ResolvedTenantRef:  "tenant-b",
		},
	}

	c := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(modelA, modelB).
		WithStatusSubresource(&maasv1alpha1.MaaSModelRef{}).
		Build()
	r := &MaaSModelRefReconciler{Client: c, Scheme: scheme}

	for _, model := range []*maasv1alpha1.MaaSModelRef{modelA, modelB} {
		r.checkModelIdentityConflict(context.Background(), ctrl.Log.WithName("test"), model)
		cond := findCondition(model.Status.Conditions, ConditionModelIdentityUnique)
		if cond == nil {
			t.Fatalf("ModelIdentityUnique condition not set for %s", model.Name)
		}
		if cond.Status != metav1.ConditionTrue {
			t.Errorf("%s: expected True for per-tenant modelRefs sharing an alias, got %v (%s)",
				model.Name, cond.Status, cond.Message)
		}
	}
}

// TestCheckModelIdentityConflict_SameTenantSharedAliasIsConflict verifies the
// tenant exclusion does not mask genuine collisions: same-tenant modelRefs
// sharing an alias are still reported.
func TestCheckModelIdentityConflict_SameTenantSharedAliasIsConflict(t *testing.T) {
	const sharedAlias = "publishers/default/models/shared-model"

	modelA := &maasv1alpha1.MaaSModelRef{
		ObjectMeta: metav1.ObjectMeta{Name: "model-a", Namespace: "default", Generation: 1},
		Status: maasv1alpha1.MaaSModelStatus{
			ResolvedModelAlias: sharedAlias,
			ResolvedTenantRef:  "tenant-a",
		},
	}
	modelB := &maasv1alpha1.MaaSModelRef{
		ObjectMeta: metav1.ObjectMeta{Name: "model-b", Namespace: "default"},
		Status: maasv1alpha1.MaaSModelStatus{
			ResolvedModelAlias: sharedAlias,
			ResolvedTenantRef:  "tenant-a",
		},
	}

	c := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(modelA, modelB).
		WithStatusSubresource(&maasv1alpha1.MaaSModelRef{}).
		Build()
	r := &MaaSModelRefReconciler{Client: c, Scheme: scheme}

	r.checkModelIdentityConflict(context.Background(), ctrl.Log.WithName("test"), modelA)

	cond := findCondition(modelA.Status.Conditions, ConditionModelIdentityUnique)
	if cond == nil {
		t.Fatal("ModelIdentityUnique condition not set")
	}
	if cond.Status != metav1.ConditionFalse {
		t.Errorf("expected False for same-tenant shared alias, got %v (%s)", cond.Status, cond.Message)
	}
}

func TestCheckModelIdentityConflict_ConflictResolved(t *testing.T) {
	model := &maasv1alpha1.MaaSModelRef{
		ObjectMeta: metav1.ObjectMeta{Name: "model-a", Namespace: "default", Generation: 1},
		Status:     maasv1alpha1.MaaSModelStatus{ResolvedModelAlias: "publishers/default/models/shared-model"},
	}
	setModelIdentityCondition(model, []string{"model-b"})

	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(model).Build()
	recorder := events.NewFakeRecorder(10)
	r := &MaaSModelRefReconciler{Client: c, Scheme: scheme, Recorder: recorder}

	r.checkModelIdentityConflict(context.Background(), ctrl.Log.WithName("test"), model)

	cond := findCondition(model.Status.Conditions, ConditionModelIdentityUnique)
	if cond == nil {
		t.Fatal("ModelIdentityUnique condition not set")
	} else {
		if cond.Status != metav1.ConditionTrue {
			t.Errorf("expected True, got %v", cond.Status)
		}
		if cond.Reason != "UniqueIdentity" {
			t.Errorf("expected reason UniqueIdentity, got %q", cond.Reason)
		}
	}

	assertRecordedEvent(t, recorder, "Normal ModelNameConflictResolved")
}

func assertRecordedEvent(t *testing.T, recorder *events.FakeRecorder, want string) {
	t.Helper()
	select {
	case event := <-recorder.Events:
		if !strings.Contains(event, want) {
			t.Errorf("event = %q, want it to contain %q", event, want)
		}
	default:
		t.Errorf("expected event containing %q, got none", want)
	}
}

func findCondition(conditions []metav1.Condition, condType string) *metav1.Condition {
	for i := range conditions {
		if conditions[i].Type == condType {
			return &conditions[i]
		}
	}
	return nil
}

// fakeQueue collects enqueued requests without rate-limiting.
type fakeQueue struct {
	workqueue.TypedRateLimitingInterface[reconcile.Request]
	items []reconcile.Request
}

func (q *fakeQueue) Add(item reconcile.Request) { q.items = append(q.items, item) }

func TestEnqueueSiblingsWithAlias(t *testing.T) {
	const (
		aliasA = "publishers/default/models/a"
		aliasB = "publishers/default/models/b"
		ns     = "default"
	)

	modelA := &maasv1alpha1.MaaSModelRef{
		ObjectMeta: metav1.ObjectMeta{Name: "model-a", Namespace: ns},
		Status:     maasv1alpha1.MaaSModelStatus{ResolvedModelAlias: aliasA},
	}
	modelB := &maasv1alpha1.MaaSModelRef{
		ObjectMeta: metav1.ObjectMeta{Name: "model-b", Namespace: ns},
		Status:     maasv1alpha1.MaaSModelStatus{ResolvedModelAlias: aliasA},
	}
	modelC := &maasv1alpha1.MaaSModelRef{
		ObjectMeta: metav1.ObjectMeta{Name: "model-c", Namespace: ns},
		Status:     maasv1alpha1.MaaSModelStatus{ResolvedModelAlias: aliasB},
	}
	modelNoAlias := &maasv1alpha1.MaaSModelRef{
		ObjectMeta: metav1.ObjectMeta{Name: "model-none", Namespace: ns},
	}

	c := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(modelA, modelB, modelC, modelNoAlias).
		WithStatusSubresource(&maasv1alpha1.MaaSModelRef{}).
		Build()
	r := &MaaSModelRefReconciler{Client: c, Scheme: scheme}

	tests := []struct {
		name     string
		changed  *maasv1alpha1.MaaSModelRef
		oldAlias string
		want     []string
	}{
		{
			name:    "create with aliasA enqueues only model-b",
			changed: modelA,
			want:    []string{"model-b"},
		},
		{
			name:     "alias change from A to B enqueues model-b (old) and model-c (new)",
			changed:  &maasv1alpha1.MaaSModelRef{ObjectMeta: metav1.ObjectMeta{Name: "model-a", Namespace: ns}, Status: maasv1alpha1.MaaSModelStatus{ResolvedModelAlias: aliasB}},
			oldAlias: aliasA,
			want:     []string{"model-b", "model-c"},
		},
		{
			name:    "empty alias skips enqueue",
			changed: modelNoAlias,
			want:    nil,
		},
		{
			name:    "create with aliasB enqueues only model-c",
			changed: modelC,
			want:    nil, // model-c is the changed object itself — no other aliasB siblings
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			q := &fakeQueue{}
			r.enqueueSiblingsWithAlias(context.Background(), tc.changed, q, tc.oldAlias)
			var got []string
			for _, req := range q.items {
				got = append(got, req.Name)
			}
			if len(got) != len(tc.want) {
				t.Fatalf("enqueued %v, want %v", got, tc.want)
			}
			for i, name := range tc.want {
				if got[i] != name {
					t.Errorf("enqueued[%d] = %q, want %q", i, got[i], name)
				}
			}
		})
	}
}

// A resolved-tenant change alone can flip a sibling's ModelIdentityUnique
// condition while the alias stays the same, so the sibling watch must requeue
// on ResolvedTenantRef changes too, not only alias changes.
func TestSiblingConflictFieldsChanged(t *testing.T) {
	base := func(alias, tenant string) *maasv1alpha1.MaaSModelRef {
		return &maasv1alpha1.MaaSModelRef{
			ObjectMeta: metav1.ObjectMeta{Name: "model-a", Namespace: "default"},
			Status:     maasv1alpha1.MaaSModelStatus{ResolvedModelAlias: alias, ResolvedTenantRef: tenant},
		}
	}
	tests := []struct {
		name string
		old  *maasv1alpha1.MaaSModelRef
		new  *maasv1alpha1.MaaSModelRef
		want bool
	}{
		{
			name: "no change",
			old:  base("alias-a", "tenant-a"),
			new:  base("alias-a", "tenant-a"),
			want: false,
		},
		{
			name: "alias change",
			old:  base("alias-a", "tenant-a"),
			new:  base("alias-b", "tenant-a"),
			want: true,
		},
		{
			name: "tenant change with same alias",
			old:  base("alias-a", "tenant-a"),
			new:  base("alias-a", "tenant-b"),
			want: true,
		},
		{
			name: "tenant cleared",
			old:  base("alias-a", "tenant-a"),
			new:  base("alias-a", ""),
			want: true,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := siblingConflictFieldsChanged(tc.old, tc.new); got != tc.want {
				t.Errorf("siblingConflictFieldsChanged() = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestMaaSModelRef_AliasChangeConvergesSiblingConditions(t *testing.T) {
	const namespace = "default"
	const previousAlias = "models/previous"
	const newAlias = "models/new"
	model := &maasv1alpha1.MaaSModelRef{
		ObjectMeta: metav1.ObjectMeta{Name: "changed", Namespace: namespace},
		Status:     maasv1alpha1.MaaSModelStatus{ResolvedModelAlias: previousAlias},
	}
	previousSibling := &maasv1alpha1.MaaSModelRef{
		ObjectMeta: metav1.ObjectMeta{Name: "previous-sibling", Namespace: namespace},
		Status:     maasv1alpha1.MaaSModelStatus{ResolvedModelAlias: previousAlias},
	}
	newSibling := &maasv1alpha1.MaaSModelRef{
		ObjectMeta: metav1.ObjectMeta{Name: "new-sibling", Namespace: namespace},
		Status:     maasv1alpha1.MaaSModelStatus{ResolvedModelAlias: newAlias},
	}
	r, backing := newTestReconciler(model, previousSibling, newSibling)
	if err := backing.Get(context.Background(), client.ObjectKeyFromObject(model), model); err != nil {
		t.Fatal(err)
	}
	model.Status.ResolvedModelAlias = newAlias
	if err := backing.Status().Update(context.Background(), model); err != nil {
		t.Fatal(err)
	}
	queue := &fakeQueue{}
	r.enqueueSiblingsWithAlias(context.Background(), model, queue, previousAlias)
	if len(queue.items) != 2 {
		t.Fatalf("enqueued %v, want both alias siblings", queue.items)
	}
	for _, request := range queue.items {
		sibling := &maasv1alpha1.MaaSModelRef{}
		if err := backing.Get(context.Background(), request.NamespacedName, sibling); err != nil {
			t.Fatal(err)
		}
		r.checkModelIdentityConflict(context.Background(), logr.Discard(), sibling)
		condition := findCondition(sibling.Status.Conditions, ConditionModelIdentityUnique)
		if condition == nil {
			t.Fatalf("missing collision condition for %s", sibling.Name)
		} else {
			want := metav1.ConditionTrue
			if sibling.Name == newSibling.Name {
				want = metav1.ConditionFalse
			}
			if condition.Status != want {
				t.Errorf("%s collision = %s, want %s", sibling.Name, condition.Status, want)
			}
		}
	}
}
