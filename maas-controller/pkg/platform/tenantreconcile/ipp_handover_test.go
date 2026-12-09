package tenantreconcile

import (
	"bytes"
	"context"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	gwapiv1 "sigs.k8s.io/gateway-api/apis/v1"

	maasv1alpha1 "github.com/opendatahub-io/models-as-a-service/maas-controller/api/maas/v1alpha1"
)

const (
	handoverTenantName = "handover-team"
	handoverAppNS      = "ai-tenant-handover-team"
	handoverGatewayNS  = "openshift-ingress"
	handoverConfigUID  = types.UID("cfg-uid")
)

var handoverStart = time.Date(2026, 12, 3, 10, 0, 0, 0, time.UTC)

// handoverFixture is a praxis tenant that the legacy IPP still serves.
type handoverFixture struct {
	t      *testing.T
	cl     client.Client
	tenant *maasv1alpha1.MaasTenantConfig
	config *maasv1alpha1.Config
	params PlatformParams
}

// newHandoverFixture seeds the legacy IPP of the tenant, with annotations on its tenant config
// and any extra objects. The clock reads handoverStart plus elapsed.
func newHandoverFixture(t *testing.T, annotations map[string]string, elapsed time.Duration, extra ...client.Object) *handoverFixture {
	t.Helper()
	previous := handoverNow
	handoverNow = func() time.Time { return handoverStart.Add(elapsed) }
	t.Cleanup(func() { handoverNow = previous })

	config := &maasv1alpha1.Config{ObjectMeta: metav1.ObjectMeta{Name: maasv1alpha1.ConfigInstanceName, UID: handoverConfigUID}}
	tenant := praxisTenantConfig(handoverAppNS, handoverTenantName)
	for key, value := range annotations {
		tenant.Annotations[key] = value
	}
	objects := []client.Object{config, tenant}
	for _, name := range []string{PayloadProcessingDeploymentName(handoverTenantName), PayloadPreProcessingDeploymentName(handoverTenantName)} {
		deployment := unstructuredIPPObject(GVKDeployment, handoverGatewayNS, name, nil)
		setConfigControllerOwnerRef(deployment, config.UID)
		objects = append(objects, deployment, ippService(name, map[string]any{"app": PayloadProcessingName, LabelTenantInstance: name}, config.UID))
	}
	objects = append(objects, extra...)
	return &handoverFixture{
		t:      t,
		cl:     newSSAFakeClientBuilder(praxisTestScheme(t)).WithReturnManagedFields().WithObjects(objects...).Build(),
		tenant: tenant,
		config: config,
		params: PlatformParams{
			SkipIPP: true, TenantIdentifier: handoverTenantName,
			GatewayNamespace: handoverGatewayNS, ModelNamespace: handoverAppNS,
		},
	}
}

func ippService(name string, selector map[string]any, cfgUID types.UID) *unstructured.Unstructured {
	service := unstructuredIPPObject(GVKService, handoverGatewayNS, name, nil)
	setConfigControllerOwnerRef(service, cfgUID)
	if err := unstructured.SetNestedMap(service.Object, selector, "spec", "selector"); err != nil {
		panic(err)
	}
	return service
}

// applyEnvoyFilter server-side applies the tenant's payload-processing EnvoyFilter as manager,
// the way maas-controller writes it and ai-gateway-controller takes it over.
func (f *handoverFixture) applyEnvoyFilter(manager string, priority int64) {
	f.t.Helper()
	ef := &unstructured.Unstructured{}
	ef.SetGroupVersionKind(GVKEnvoyFilter)
	ef.SetNamespace(handoverGatewayNS)
	ef.SetName(PayloadProcessingEnvoyFilterName(handoverTenantName))
	if manager == ssaFieldOwner {
		setConfigControllerOwnerRef(ef, f.config.UID)
		ef.SetLabels(map[string]string{"app.kubernetes.io/name": "maas-api"})
	}
	require.NoError(f.t, unstructured.SetNestedField(ef.Object, priority, "spec", "priority"))
	require.NoError(f.t, f.cl.Apply(context.Background(), client.ApplyConfigurationFromUnstructured(ef),
		client.FieldOwner(manager), client.ForceOwnership))
}

func handoverReaderBinding(cfgUID types.UID) *unstructured.Unstructured {
	binding := unstructuredIPPObject(GVKClusterRoleBinding, "", PayloadProcessingReaderClusterRoleBindingNameForTenant(handoverTenantName), nil)
	setConfigControllerOwnerRef(binding, cfgUID)
	return binding
}

func requestedAt(start time.Time, standby string) map[string]string {
	annotations := map[string]string{
		AnnotationPayloadProcessingHandover:     PayloadProcessingHandoverRequested,
		AnnotationPayloadProcessingHandoverTime: start.Format(time.RFC3339),
	}
	if standby != "" {
		annotations[AnnotationPraxisStandby] = standby
	}
	return annotations
}

func (f *handoverFixture) reconcile() payloadProcessingSwitchOutcome {
	f.t.Helper()
	return f.reconcileThrough(f.cl, f.cl)
}

// reconcileThrough runs a pass that writes through c and reads the API server through apiReader.
func (f *handoverFixture) reconcileThrough(c client.Client, apiReader client.Reader) payloadProcessingSwitchOutcome {
	f.t.Helper()
	current := f.stored()
	outcome, err := reconcilePayloadProcessingSwitch(context.Background(), c, apiReader, current, &f.params, f.config, logr.Discard())
	require.NoError(f.t, err)
	return outcome
}

// answerHandover writes ai-gateway-controller's answer to the handover request.
func (f *handoverFixture) answerHandover(ctx context.Context) {
	f.t.Helper()
	stored := &maasv1alpha1.MaasTenantConfig{}
	require.NoError(f.t, f.cl.Get(ctx, client.ObjectKeyFromObject(f.tenant), stored))
	stored.Annotations[AnnotationPraxisStandby] = "staging"
	require.NoError(f.t, f.cl.Update(ctx, stored))
}

func (f *handoverFixture) stored() *maasv1alpha1.MaasTenantConfig {
	f.t.Helper()
	stored := &maasv1alpha1.MaasTenantConfig{}
	require.NoError(f.t, f.cl.Get(context.Background(), client.ObjectKeyFromObject(f.tenant), stored))
	return stored
}

func (f *handoverFixture) exists(gvk schema.GroupVersionKind, namespace, name string) bool {
	f.t.Helper()
	obj := &unstructured.Unstructured{}
	obj.SetGroupVersionKind(gvk)
	err := f.cl.Get(context.Background(), types.NamespacedName{Namespace: namespace, Name: name}, obj)
	if apierrors.IsNotFound(err) {
		return false
	}
	require.NoError(f.t, err)
	return true
}

// watchClient returns the fixture's client as the kind an interceptor wraps.
func (f *handoverFixture) watchClient() client.WithWatch {
	f.t.Helper()
	watching, ok := f.cl.(client.WithWatch)
	require.True(f.t, ok)
	return watching
}

func (f *handoverFixture) ippDeploymentExists() bool {
	return f.exists(GVKDeployment, handoverGatewayNS, PayloadProcessingDeploymentName(handoverTenantName))
}

func TestHandoverRequestsStandbyAndKeepsLegacyIPP(t *testing.T) {
	// The marker of a migration that was blocked until the operator unblocked or forced it.
	f := newHandoverFixture(t, map[string]string{AnnotationPayloadProcessingMigration: PayloadProcessingMigrationBlocked}, 0)

	outcome := f.reconcile()

	assert.Contains(t, outcome.handoverDetail, "waiting for ai-gateway-controller to start a Praxis standby")
	assert.True(t, outcome.keepLegacyEnvoyFilter, "the legacy EnvoyFilter must stay maintained while IPP serves")
	assert.Zero(t, outcome.retryAfter, "ai-gateway-controller's answer is an annotation write, which starts the next pass")
	stored := f.stored()
	assert.Equal(t, PayloadProcessingHandoverRequested, stored.Annotations[AnnotationPayloadProcessingHandover])
	assert.Equal(t, handoverStart.Format(time.RFC3339), stored.Annotations[AnnotationPayloadProcessingHandoverTime])
	assert.Empty(t, stored.Annotations[AnnotationPayloadProcessingStatus], "IPP still serves, so no cleanup is signalled")
	assert.NotContains(t, stored.Annotations, AnnotationPayloadProcessingMigration, "the switch is no longer blocked")
	assert.True(t, f.ippDeploymentExists())
}

func TestHandoverSkippedWhenIPPServiceWouldSelectStandbyPods(t *testing.T) {
	f := newHandoverFixture(t, nil, 0)
	name := PayloadProcessingServiceName(handoverTenantName)
	service := &corev1.Service{}
	require.NoError(t, f.cl.Get(context.Background(), types.NamespacedName{Namespace: handoverGatewayNS, Name: name}, service))
	service.Spec.Selector = map[string]string{"app": PayloadProcessingName}
	require.NoError(t, f.cl.Update(context.Background(), service))

	outcome := f.reconcile()

	assert.Empty(t, outcome.handoverDetail)
	stored := f.stored()
	assert.Equal(t, PayloadProcessingStatusCleanupComplete, stored.Annotations[AnnotationPayloadProcessingStatus])
	assert.Empty(t, stored.Annotations[AnnotationPayloadProcessingHandover])
	assert.False(t, f.ippDeploymentExists(), "without a safe standby the switch deletes IPP first")
}

func TestHandoverWaitsForAnswerThenFallsBack(t *testing.T) {
	t.Run("inside the timeout IPP is kept", func(t *testing.T) {
		f := newHandoverFixture(t, requestedAt(handoverStart, ""), handoverAckTimeout-time.Second)

		outcome := f.reconcile()

		assert.True(t, outcome.keepLegacyEnvoyFilter)
		assert.True(t, f.ippDeploymentExists())
		assert.Equal(t, PayloadProcessingHandoverRequested, f.stored().Annotations[AnnotationPayloadProcessingHandover])
	})
	t.Run("an unanswered request deletes IPP first", func(t *testing.T) {
		f := newHandoverFixture(t, requestedAt(handoverStart, ""), handoverAckTimeout)

		outcome := f.reconcile()

		assert.Empty(t, outcome.handoverDetail)
		assert.False(t, f.ippDeploymentExists())
		stored := f.stored()
		assert.Equal(t, PayloadProcessingStatusCleanupComplete, stored.Annotations[AnnotationPayloadProcessingStatus])
		assert.NotContains(t, stored.Annotations, AnnotationPayloadProcessingHandover)
		assert.NotContains(t, stored.Annotations, AnnotationPayloadProcessingHandoverTime)
	})
}

// ai-gateway-controller can answer in the moment the request times out. Deleting IPP then would
// open the gap its standby is starting to close.
func TestHandoverKeepsIPPWhenTheAnswerArrivesAsTheRequestTimesOut(t *testing.T) {
	keepsIPP := func(t *testing.T, f *handoverFixture, outcome payloadProcessingSwitchOutcome) {
		t.Helper()
		assert.True(t, outcome.keepLegacyEnvoyFilter)
		assert.Zero(t, outcome.retryAfter, "the answer is an annotation write, which starts the next pass")
		assert.True(t, f.ippDeploymentExists())
		stored := f.stored()
		assert.Equal(t, PayloadProcessingHandoverRequested, stored.Annotations[AnnotationPayloadProcessingHandover])
		assert.Equal(t, "staging", stored.Annotations[AnnotationPraxisStandby])
		assert.Empty(t, stored.Annotations[AnnotationPayloadProcessingStatus])
	}
	t.Run("after this pass read the tenant config", func(t *testing.T) {
		f := newHandoverFixture(t, requestedAt(handoverStart, ""), handoverAckTimeout)
		answered := false
		apiReader := interceptor.NewClient(f.watchClient(), interceptor.Funcs{
			Get: func(ctx context.Context, cl client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
				err := cl.Get(ctx, key, obj, opts...)
				if _, isTenant := obj.(*maasv1alpha1.MaasTenantConfig); isTenant && !answered {
					answered = true
					f.answerHandover(ctx)
				}
				return err
			},
		})

		outcome := f.reconcileThrough(f.cl, apiReader)

		require.True(t, answered)
		keepsIPP(t, f, outcome)
	})
	t.Run("between the read and the write of the fallback", func(t *testing.T) {
		f := newHandoverFixture(t, requestedAt(handoverStart, ""), handoverAckTimeout)
		answered := false
		c := interceptor.NewClient(f.watchClient(), interceptor.Funcs{
			Patch: func(ctx context.Context, cl client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
				data, err := patch.Data(obj)
				require.NoError(t, err)
				if bytes.Contains(data, []byte(`"`+PayloadProcessingHandoverFallback+`"`)) {
					answered = true
					f.answerHandover(ctx)
				}
				return cl.Patch(ctx, obj, patch, opts...)
			},
		})

		outcome := f.reconcileThrough(c, f.cl)

		require.True(t, answered)
		keepsIPP(t, f, outcome)
	})
}

func TestHandoverWarnsWhenStandbyStaysUnavailable(t *testing.T) {
	f := newHandoverFixture(t, requestedAt(handoverStart, "staging"), handoverStalledAfter)

	outcome := f.reconcile()

	assert.True(t, outcome.keepLegacyEnvoyFilter)
	assert.True(t, f.ippDeploymentExists(), "a standby that never starts must not cost the tenant its IPP")
	// A pending tenant reports its detail only, so that is where the hint has to be.
	assert.Contains(t, outcome.pendingWith(""), "check the Praxis ExtProc Deployments in namespace "+handoverGatewayNS)
}

func TestHandoverStopsWritersOnceStandbyIsReady(t *testing.T) {
	binding := handoverReaderBinding(handoverConfigUID)
	f := newHandoverFixture(t, requestedAt(handoverStart, PraxisStandbyReady), time.Minute, binding)

	outcome := f.reconcile()

	assert.Contains(t, outcome.handoverDetail, "waiting for ai-gateway-controller to move the gateway")
	assert.False(t, outcome.keepLegacyEnvoyFilter, "ai-gateway-controller may replace the EnvoyFilter from here on")
	assert.False(t, f.exists(GVKClusterRoleBinding, "", binding.GetName()), "the IPP writers lose their grant")
	assert.True(t, f.ippDeploymentExists(), "the IPP pods keep serving ext_proc")
	stored := f.stored()
	assert.Equal(t, PayloadProcessingStatusCleanupComplete, stored.Annotations[AnnotationPayloadProcessingStatus])
	assert.Equal(t, PayloadProcessingHandoverRequested, stored.Annotations[AnnotationPayloadProcessingHandover])
}

// A reader binding that maas-controller does not manage is not deleted, so the IPP controllers
// keep their grant. The status must not tell ai-gateway-controller that they have stopped.
func TestHandoverWaitsWhileTheIPPWritersKeepTheirGrant(t *testing.T) {
	binding := unstructuredIPPObject(GVKClusterRoleBinding, "", PayloadProcessingReaderClusterRoleBindingNameForTenant(handoverTenantName), nil)
	f := newHandoverFixture(t, requestedAt(handoverStart, PraxisStandbyReady), time.Minute, binding)

	outcome := f.reconcile()

	assert.Contains(t, outcome.handoverDetail, "ClusterRoleBinding "+binding.GetName())
	assert.True(t, outcome.keepLegacyEnvoyFilter, "IPP serves with its own EnvoyFilter until the handover goes on")
	assert.True(t, f.exists(GVKClusterRoleBinding, "", binding.GetName()), "a binding maas-controller does not manage is left alone")
	assert.True(t, f.ippDeploymentExists())
	stored := f.stored()
	assert.Empty(t, stored.Annotations[AnnotationPayloadProcessingStatus], "the IPP writers still hold their grant")
	assert.Equal(t, PayloadProcessingHandoverRequested, stored.Annotations[AnnotationPayloadProcessingHandover])
}

func TestHandoverWaitsForTheTakeoverBeforeTheStatusIsClaimed(t *testing.T) {
	annotations := requestedAt(handoverStart, PraxisStandbyReady)
	annotations[AnnotationPayloadProcessingStatus] = PayloadProcessingStatusCleanupComplete
	f := newHandoverFixture(t, annotations, time.Minute)
	f.applyEnvoyFilter(ssaFieldOwner, 10)

	outcome := f.reconcile()

	assert.Contains(t, outcome.handoverDetail, "waiting for ai-gateway-controller to move the gateway")
	assert.Zero(t, outcome.retryAfter, "ai-gateway-controller's praxis-standby write after the takeover starts the next pass")
	assert.True(t, f.ippDeploymentExists(), "during a handover cleanup-complete does not mean IPP is gone")
	assert.Equal(t, PayloadProcessingHandoverRequested, f.stored().Annotations[AnnotationPayloadProcessingHandover])
}

func TestHandoverDeletesIPPFirstWhenItNoLongerServes(t *testing.T) {
	f := newHandoverFixture(t, requestedAt(handoverStart, "staging"), time.Minute)
	for _, name := range []string{PayloadProcessingDeploymentName(handoverTenantName), PayloadPreProcessingDeploymentName(handoverTenantName)} {
		deployment := unstructuredIPPObject(GVKDeployment, handoverGatewayNS, name, nil)
		require.NoError(t, f.cl.Delete(context.Background(), deployment))
	}

	outcome := f.reconcile()

	assert.Empty(t, outcome.pendingWith(""), "nothing is left to hand over")
	stored := f.stored()
	assert.Equal(t, PayloadProcessingStatusCleanupComplete, stored.Annotations[AnnotationPayloadProcessingStatus])
	assert.NotContains(t, stored.Annotations, AnnotationPayloadProcessingHandover)
}

func TestHandoverWaitsForEnvoyFilterTakeover(t *testing.T) {
	annotations := requestedAt(handoverStart, PraxisStandbyReady)
	annotations[AnnotationPayloadProcessingStatus] = PayloadProcessingStatusSteady
	f := newHandoverFixture(t, annotations, time.Minute)
	f.applyEnvoyFilter(ssaFieldOwner, 10)

	outcome := f.reconcile()

	assert.Contains(t, outcome.handoverDetail, "waiting for ai-gateway-controller to move the gateway")
	assert.False(t, outcome.keepLegacyEnvoyFilter)
	assert.True(t, f.ippDeploymentExists())
	assert.Equal(t, PayloadProcessingHandoverRequested, f.stored().Annotations[AnnotationPayloadProcessingHandover])
}

func TestHandoverWarnsWhenTheTakeoverDoesNotCome(t *testing.T) {
	annotations := requestedAt(handoverStart, PraxisStandbyReady)
	annotations[AnnotationPayloadProcessingStatus] = PayloadProcessingStatusSteady
	f := newHandoverFixture(t, annotations, handoverStalledAfter)
	f.applyEnvoyFilter(ssaFieldOwner, 10)

	outcome := f.reconcile()

	assert.Contains(t, outcome.handoverDetail, "waiting for ai-gateway-controller to move the gateway")
	assert.True(t, f.ippDeploymentExists())
	assert.Contains(t, outcome.pendingWith(""), "check the Praxis ExtProc Deployments in namespace "+handoverGatewayNS)
}

func TestHandoverStartsDrainAfterTakeover(t *testing.T) {
	const model = "external-model"
	annotations := requestedAt(handoverStart, "active")
	annotations[AnnotationPayloadProcessingStatus] = PayloadProcessingStatusSteady
	f := newHandoverFixture(t, annotations, time.Minute,
		ippExternalModel(handoverAppNS, model, types.UID("model-uid")),
		ippOwnedExternalModelRoute(handoverAppNS, model, types.UID("model-uid")))
	f.applyEnvoyFilter(ssaFieldOwner, 10)
	f.applyEnvoyFilter(aiGatewayControllerFieldOwner, 20)

	outcome := f.reconcile()

	assert.Empty(t, outcome.handoverDetail, "Praxis serves, so the tenant is no longer pending")
	assert.Equal(t, defaultHandoverDrain, outcome.retryAfter)
	stored := f.stored()
	assert.Equal(t, PayloadProcessingHandoverDraining, stored.Annotations[AnnotationPayloadProcessingHandover])
	assert.Equal(t, handoverStart.Add(time.Minute).Format(time.RFC3339), stored.Annotations[AnnotationPayloadProcessingHandoverTime])
	assert.True(t, f.ippDeploymentExists(), "IPP drains before it is deleted")
	assert.False(t, f.exists(GVKHTTPRoute, handoverAppNS, model), "the IPP route no longer has an ext_proc behind it")

	ef := &unstructured.Unstructured{}
	ef.SetGroupVersionKind(GVKEnvoyFilter)
	require.NoError(t, f.cl.Get(context.Background(), types.NamespacedName{
		Namespace: handoverGatewayNS, Name: PayloadProcessingEnvoyFilterName(handoverTenantName),
	}, ef))
	assert.Empty(t, ef.GetOwnerReferences(), "the Config must not garbage-collect the filter Praxis serves through")
	assert.Empty(t, ef.GetLabels(), "maas-controller's labels leave with it")
	assert.False(t, hasSSAFieldManager(ef, ssaFieldOwner), "maas-controller no longer manages the filter")
	priority, _, err := unstructured.NestedInt64(ef.Object, "spec", "priority")
	require.NoError(t, err)
	assert.Equal(t, int64(20), priority, "ai-gateway-controller's fields stay")
}

func TestHandoverDeletesIPPAfterDrain(t *testing.T) {
	draining := func(drain string) map[string]string {
		annotations := map[string]string{
			AnnotationPayloadProcessingStatus:       PayloadProcessingStatusSteady,
			AnnotationPayloadProcessingHandover:     PayloadProcessingHandoverDraining,
			AnnotationPayloadProcessingHandoverTime: handoverStart.Format(time.RFC3339),
			AnnotationPraxisStandby:                 "active",
		}
		if drain != "" {
			annotations[AnnotationPayloadProcessingHandoverDrain] = drain
		}
		return annotations
	}

	t.Run("inside the drain IPP runs on", func(t *testing.T) {
		f := newHandoverFixture(t, draining(""), defaultHandoverDrain-30*time.Second)

		outcome := f.reconcile()

		assert.Equal(t, 30*time.Second, outcome.retryAfter)
		assert.True(t, f.ippDeploymentExists())
	})
	t.Run("after the drain IPP is deleted and the handover ends", func(t *testing.T) {
		f := newHandoverFixture(t, draining(""), defaultHandoverDrain)
		f.applyEnvoyFilter(aiGatewayControllerFieldOwner, 20)

		outcome := f.reconcile()

		assert.Empty(t, outcome.handoverDetail)
		assert.Zero(t, outcome.retryAfter)
		assert.False(t, f.ippDeploymentExists())
		assert.False(t, f.exists(GVKService, handoverGatewayNS, PayloadProcessingServiceName(handoverTenantName)))
		assert.True(t, f.exists(GVKEnvoyFilter, handoverGatewayNS, PayloadProcessingEnvoyFilterName(handoverTenantName)),
			"the EnvoyFilter is ai-gateway-controller's now")
		stored := f.stored()
		assert.NotContains(t, stored.Annotations, AnnotationPayloadProcessingHandover)
		assert.NotContains(t, stored.Annotations, AnnotationPayloadProcessingHandoverTime)
		assert.Equal(t, PayloadProcessingStatusSteady, stored.Annotations[AnnotationPayloadProcessingStatus])
	})
	t.Run("the drain annotation shortens the wait", func(t *testing.T) {
		f := newHandoverFixture(t, draining("10s"), 10*time.Second)

		f.reconcile()

		assert.False(t, f.ippDeploymentExists())
	})
	ippPod := func() *corev1.Pod {
		return &corev1.Pod{ObjectMeta: metav1.ObjectMeta{
			Name: "ipp-pod", Namespace: handoverGatewayNS,
			Labels: map[string]string{LabelTenantInstance: PayloadProcessingDeploymentName(handoverTenantName), "app": PayloadProcessingName},
		}}
	}
	t.Run("terminating IPP pods are waited for, not reported as a failure", func(t *testing.T) {
		f := newHandoverFixture(t, draining(""), defaultHandoverDrain, ippPod())

		outcome := f.reconcile()

		assert.Equal(t, handoverPollInterval, outcome.retryAfter)
		assert.Empty(t, f.params.Warnings)
		assert.Equal(t, PayloadProcessingHandoverDraining, f.stored().Annotations[AnnotationPayloadProcessingHandover])
	})
	t.Run("IPP pods that do not terminate are reported", func(t *testing.T) {
		f := newHandoverFixture(t, draining(""), defaultHandoverDrain+handoverStalledAfter, ippPod())

		outcome := f.reconcile()

		assert.Empty(t, outcome.handoverDetail, "Praxis serves, so the tenant is not pending")
		require.Len(t, f.params.Warnings, 1)
		assert.Contains(t, f.params.Warnings[0], "the legacy IPP has not terminated")
		assert.Contains(t, f.params.Warnings[0], "ipp-pod")
		assert.Equal(t, stalledPollInterval, outcome.retryAfter)
		assert.Equal(t, PayloadProcessingHandoverDraining, f.stored().Annotations[AnnotationPayloadProcessingHandover])
	})
}

// A phase that starts late in a second must not lose that part of it: with the start rounded
// down to the second, a 500ms drain that began at .900 would be over 100ms later.
func TestHandoverTimestampKeepsTheFractionOfTheSecond(t *testing.T) {
	start := handoverStart.Add(900 * time.Millisecond)

	t.Run("written", func(t *testing.T) {
		f := newHandoverFixture(t, nil, 900*time.Millisecond)

		f.reconcile()

		stored := f.stored()
		require.Equal(t, PayloadProcessingHandoverRequested, stored.Annotations[AnnotationPayloadProcessingHandover])
		assert.Equal(t, "2026-12-03T10:00:00.9Z", stored.Annotations[AnnotationPayloadProcessingHandoverTime])
		assert.Equal(t, start, readHandover(stored.Annotations).since)
	})
	t.Run("a short drain runs its full length", func(t *testing.T) {
		f := newHandoverFixture(t, map[string]string{
			AnnotationPayloadProcessingStatus:        PayloadProcessingStatusSteady,
			AnnotationPayloadProcessingHandover:      PayloadProcessingHandoverDraining,
			AnnotationPayloadProcessingHandoverTime:  start.Format(time.RFC3339Nano),
			AnnotationPayloadProcessingHandoverDrain: "500ms",
			AnnotationPraxisStandby:                  "active",
		}, time.Second)

		outcome := f.reconcile()

		assert.Equal(t, 400*time.Millisecond, outcome.retryAfter)
		assert.True(t, f.ippDeploymentExists())
	})
}

func TestHandoverDrainAnnotation(t *testing.T) {
	for raw, want := range map[string]time.Duration{
		"":      defaultHandoverDrain,
		"0s":    0,
		"45s":   45 * time.Second,
		"30m":   maxHandoverDrain,
		"31m":   defaultHandoverDrain,
		"-1s":   defaultHandoverDrain,
		"later": defaultHandoverDrain,
	} {
		tenant := praxisTenantConfig(handoverAppNS, handoverTenantName)
		if raw != "" {
			tenant.Annotations[AnnotationPayloadProcessingHandoverDrain] = raw
		}
		params := PlatformParams{}
		assert.Equal(t, want, handoverDrain(tenant.Annotations, &params), "drain for %q", raw)
		invalid := raw == "31m" || raw == "-1s" || raw == "later"
		assert.Equal(t, invalid, len(params.Warnings) == 1, "warning for %q", raw)
	}
}

// switchBackToIPP selects IPP on the stored tenant config, as an operator does.
func (f *handoverFixture) switchBackToIPP(ctx context.Context) {
	f.t.Helper()
	live := &maasv1alpha1.MaasTenantConfig{}
	require.NoError(f.t, f.cl.Get(ctx, client.ObjectKeyFromObject(f.tenant), live))
	live.Annotations[AnnotationPayloadProcessingType] = PayloadProcessingTypeIPP
	require.NoError(f.t, f.cl.Update(ctx, live))
}

// A tenant switched back to IPP that the cache still shows on Praxis must be left as it is:
// the pass would otherwise act for a switch that is over.
func TestHandoverLeavesIPPAloneOnceTheTenantSwitchedBack(t *testing.T) {
	stalePass := func(t *testing.T, f *handoverFixture) payloadProcessingSwitchOutcome {
		t.Helper()
		cached := f.stored()
		f.switchBackToIPP(context.Background())
		outcome, err := reconcilePayloadProcessingSwitch(context.Background(), f.cl, f.cl, cached, &f.params, f.config, logr.Discard())
		require.NoError(t, err)
		assert.Contains(t, outcome.handoverDetail, "switch back to IPP")
		assert.True(t, outcome.keepLegacyEnvoyFilter, "IPP serves with its own EnvoyFilter")
		assert.Zero(t, outcome.retryAfter, "the switch back is an annotation write, which starts the next pass")
		assert.True(t, f.ippDeploymentExists())
		return outcome
	}
	t.Run("a ready standby does not stop the IPP writers", func(t *testing.T) {
		binding := handoverReaderBinding(handoverConfigUID)
		f := newHandoverFixture(t, requestedAt(handoverStart, PraxisStandbyReady), time.Minute, binding)

		stalePass(t, f)

		assert.True(t, f.exists(GVKClusterRoleBinding, "", binding.GetName()), "the IPP the tenant goes back to needs its grant")
		assert.Empty(t, f.stored().Annotations[AnnotationPayloadProcessingStatus], "the status would invite ai-gateway-controller in")
	})
	t.Run("a plugins ConfigMap the gate does not recognize blocks nothing", func(t *testing.T) {
		f := newHandoverFixture(t, requestedAt(handoverStart, "staging"), time.Minute, customizedPluginsConfigMap())

		outcome := stalePass(t, f)

		assert.Empty(t, outcome.blockedReason)
		stored := f.stored()
		assert.Empty(t, stored.Annotations[AnnotationPayloadProcessingMigration], "an IPP tenant has no migration to block")
		assert.Equal(t, PayloadProcessingHandoverRequested, stored.Annotations[AnnotationPayloadProcessingHandover], "the IPP pass ends the handover")
	})
}

// The switch back to IPP can also land after the pass read the tenant config from the API
// server. The fallback would then delete the IPP the tenant is going back to.
func TestHandoverKeepsIPPWhenTheTenantSwitchesBackAsTheRequestTimesOut(t *testing.T) {
	f := newHandoverFixture(t, requestedAt(handoverStart, ""), handoverAckTimeout)
	switchedBack := false
	apiReader := interceptor.NewClient(f.watchClient(), interceptor.Funcs{
		Get: func(ctx context.Context, cl client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			err := cl.Get(ctx, key, obj, opts...)
			if _, isTenant := obj.(*maasv1alpha1.MaasTenantConfig); isTenant && !switchedBack {
				switchedBack = true
				f.switchBackToIPP(ctx)
			}
			return err
		},
	})

	outcome := f.reconcileThrough(f.cl, apiReader)

	require.True(t, switchedBack)
	assert.True(t, outcome.keepLegacyEnvoyFilter)
	assert.True(t, f.ippDeploymentExists(), "the fallback must not delete the IPP the tenant is going back to")
	stored := f.stored()
	assert.Equal(t, PayloadProcessingHandoverRequested, stored.Annotations[AnnotationPayloadProcessingHandover], "no fallback is recorded")
	assert.Empty(t, stored.Annotations[AnnotationPayloadProcessingStatus])
}

func TestHandoverIgnoresStatusTheCacheHasNotSeen(t *testing.T) {
	f := newHandoverFixture(t, requestedAt(handoverStart, PraxisStandbyReady), handoverAckTimeout)
	cached := f.stored()
	live := f.stored()
	live.Annotations[AnnotationPayloadProcessingStatus] = PayloadProcessingStatusSteady
	require.NoError(t, f.cl.Update(context.Background(), live))

	outcome, err := reconcilePayloadProcessingSwitch(context.Background(), f.cl, f.cl, cached, &f.params, f.config, logr.Discard())

	require.NoError(t, err)
	assert.NotEmpty(t, outcome.handoverDetail)
	assert.Zero(t, outcome.retryAfter, "the status write reaches the cache as an annotation change, which starts the next pass")
	assert.True(t, f.ippDeploymentExists(), "a stale tenant must not delete IPP")
	assert.Equal(t, PayloadProcessingStatusSteady, f.stored().Annotations[AnnotationPayloadProcessingStatus],
		"a stale tenant must not overwrite the status ai-gateway-controller claimed")
}

// customizedPluginsConfigMap is a plugins ConfigMap the migration gate does not recognize.
func customizedPluginsConfigMap() *corev1.ConfigMap {
	return &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: PayloadProcessingPluginsConfigMapForTenant(handoverTenantName), Namespace: handoverGatewayNS},
		Data:       map[string]string{ippPreProcessingConfigKey: "plugins: [{type: an-operator-wrote-this}]"},
	}
}

func TestHandoverEndsWhenMigrationIsBlockedOrTenantReturnsToIPP(t *testing.T) {
	t.Run("blocked migration", func(t *testing.T) {
		f := newHandoverFixture(t, requestedAt(handoverStart, "staging"), time.Minute, customizedPluginsConfigMap())

		outcome := f.reconcile()

		assert.NotEmpty(t, outcome.blockedReason)
		stored := f.stored()
		assert.Equal(t, PayloadProcessingMigrationBlocked, stored.Annotations[AnnotationPayloadProcessingMigration])
		assert.NotContains(t, stored.Annotations, AnnotationPayloadProcessingHandover, "ai-gateway-controller removes its standby")
		assert.NotContains(t, stored.Annotations, AnnotationPayloadProcessingHandoverTime)
		assert.True(t, f.ippDeploymentExists())
	})
	t.Run("a block does not withdraw a handover whose status the cache has not seen", func(t *testing.T) {
		f := newHandoverFixture(t, requestedAt(handoverStart, PraxisStandbyReady), time.Minute, customizedPluginsConfigMap())
		cached := f.stored()
		live := f.stored()
		live.Annotations[AnnotationPayloadProcessingStatus] = PayloadProcessingStatusCleanupComplete
		require.NoError(t, f.cl.Update(context.Background(), live))

		outcome, err := reconcilePayloadProcessingSwitch(context.Background(), f.cl, f.cl, cached, &f.params, f.config, logr.Discard())

		require.NoError(t, err)
		assert.Empty(t, outcome.blockedReason, "the IPP writers are stopped: the handover has to finish")
		assert.NotEmpty(t, outcome.handoverDetail)
		stored := f.stored()
		assert.Equal(t, PayloadProcessingHandoverRequested, stored.Annotations[AnnotationPayloadProcessingHandover])
		assert.NotContains(t, stored.Annotations, AnnotationPayloadProcessingMigration)
	})
	t.Run("switch back to IPP", func(t *testing.T) {
		f := newHandoverFixture(t, requestedAt(handoverStart, "staging"), time.Minute)
		f.params.SkipIPP = false

		outcome := f.reconcile()

		assert.Empty(t, outcome.pendingDetail)
		assert.NotContains(t, f.stored().Annotations, AnnotationPayloadProcessingHandover)
		assert.True(t, f.ippDeploymentExists())
	})
}

// runPlatformDuringHandover runs the platform pipeline for a praxis tenant with a legacy IPP
// Deployment, the given handshake annotations and any extra objects, and returns what it applied.
func runPlatformDuringHandover(t *testing.T, annotations map[string]string, extra ...client.Object) (*RunResult, []appliedResource) {
	t.Helper()
	const gatewayName = "handover-gateway"
	previous := handoverNow
	handoverNow = func() time.Time { return handoverStart.Add(time.Minute) }
	t.Cleanup(func() { handoverNow = previous })

	scheme := praxisTestScheme(t)
	config := &maasv1alpha1.Config{ObjectMeta: metav1.ObjectMeta{Name: maasv1alpha1.ConfigInstanceName, UID: handoverConfigUID}}
	tenant := praxisTenantConfig(handoverAppNS, handoverTenantName)
	for key, value := range annotations {
		tenant.Annotations[key] = value
	}
	deployment := unstructuredIPPObject(GVKDeployment, handoverGatewayNS, PayloadProcessingDeploymentName(handoverTenantName), nil)
	setConfigControllerOwnerRef(deployment, config.UID)
	var applied []appliedResource
	cl := runPlatformTestClient(t, scheme, append([]client.Object{
		config, tenant, deployment, readyMaaSAPIDeployment(handoverAppNS, handoverTenantName),
		&gwapiv1.Gateway{ObjectMeta: metav1.ObjectMeta{Name: gatewayName, Namespace: handoverGatewayNS}},
	}, extra...), &applied)
	platformContext := PlatformContext{
		GatewayRef: maasv1alpha1.TenantGatewayRef{Namespace: handoverGatewayNS, Name: gatewayName},
		SkipIPP:    true, Source: "aitenant",
	}

	result, err := RunPlatform(context.Background(), logr.Discard(), cl, scheme, tenant, platformContext,
		platformOverlayManifestPath(t), handoverAppNS, "controller-ns", "https://kubernetes.default.svc", "opendatahub", config)

	require.NoError(t, err)
	return result, applied
}

func TestRunPlatformKeepsLegacyEnvoyFilterDuringHandover(t *testing.T) {
	legacyEnvoyFilter := appliedResource{
		gvk: GVKEnvoyFilter, namespace: handoverGatewayNS, name: PayloadProcessingEnvoyFilterName(handoverTenantName),
	}

	t.Run("while IPP serves", func(t *testing.T) {
		result, applied := runPlatformDuringHandover(t, nil)

		assert.True(t, result.DeploymentPending)
		assert.Contains(t, result.Detail, "the legacy IPP keeps serving")
		assert.Zero(t, result.RetryAfter)
		assert.Contains(t, applied, legacyEnvoyFilter, "the legacy EnvoyFilter stays applied while IPP serves")
		assert.NotContains(t, applied, appliedResource{
			gvk: GVKDeployment, namespace: handoverGatewayNS, name: PayloadProcessingDeploymentName(handoverTenantName),
		}, "the other IPP objects are left as they are")
	})

	t.Run("not once ai-gateway-controller may replace it", func(t *testing.T) {
		annotations := requestedAt(handoverStart, PraxisStandbyReady)
		annotations[AnnotationPayloadProcessingStatus] = PayloadProcessingStatusSteady

		result, applied := runPlatformDuringHandover(t, annotations)

		assert.True(t, result.DeploymentPending)
		assert.Contains(t, result.Detail, "waiting for ai-gateway-controller to move the gateway")
		assert.Zero(t, result.RetryAfter, "the takeover ends with an annotation write, so it is not polled for")
		assert.NotContains(t, applied, legacyEnvoyFilter, "applying it again would undo the takeover")
	})
}

// A handover deletes the IPP reader binding once the standby is ready. If the migration is then
// blocked before the status records it, the handover is withdrawn and the legacy IPP keeps
// serving, so it gets the binding back.
func TestRunPlatformRestoresIPPWritersWhenMigrationIsBlocked(t *testing.T) {
	readerBinding := appliedResource{
		gvk: GVKClusterRoleBinding, name: PayloadProcessingReaderClusterRoleBindingNameForTenant(handoverTenantName),
	}

	t.Run("the handover had stopped the writers", func(t *testing.T) {
		result, applied := runPlatformDuringHandover(t, requestedAt(handoverStart, PraxisStandbyReady), customizedPluginsConfigMap())

		assert.True(t, result.DeploymentPending)
		assert.Contains(t, result.Detail, "migration is not supported", "the migration is blocked")
		assert.Contains(t, applied, readerBinding)
	})
	t.Run("a binding that is still there is left as it is", func(t *testing.T) {
		result, applied := runPlatformDuringHandover(t, requestedAt(handoverStart, "staging"),
			customizedPluginsConfigMap(), handoverReaderBinding(handoverConfigUID))

		assert.Contains(t, result.Detail, "migration is not supported", "the migration is blocked")
		assert.NotContains(t, applied, readerBinding)
	})
	t.Run("not while the handover waits for the takeover", func(t *testing.T) {
		annotations := requestedAt(handoverStart, PraxisStandbyReady)
		annotations[AnnotationPayloadProcessingStatus] = PayloadProcessingStatusSteady

		_, applied := runPlatformDuringHandover(t, annotations)

		assert.NotContains(t, applied, readerBinding, "the writers stay stopped for ai-gateway-controller")
	})
}
