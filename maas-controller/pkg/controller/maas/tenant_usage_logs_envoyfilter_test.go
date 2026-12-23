//nolint:testpackage
package maas

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	goruntime "runtime"
	"strings"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	"k8s.io/client-go/tools/events"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	gwapiv1 "sigs.k8s.io/gateway-api/apis/v1"

	maasv1alpha1 "github.com/opendatahub-io/models-as-a-service/maas-controller/api/maas/v1alpha1"
	"github.com/opendatahub-io/models-as-a-service/maas-controller/pkg/platform/tenantreconcile"

	. "github.com/onsi/gomega"
)

const (
	usageLogsTestGatewayNS          = "openshift-ingress"
	usageLogsTestDefaultGatewayName = "maas-default-gateway"
	usageLogsTestMonitoringNS       = "opendatahub"
	usageLogsTestAITenantNS         = tenantreconcile.DefaultAITenantNamespace
	usageLogsTestDefaultTenant      = "models-as-a-service"

	usageLogsDataScienceCollectorAddress = "data-science-usage-logs-collector-headless.opendatahub.svc.cluster.local"
	usageLogsServiceCAFile               = "/var/run/secrets/kubernetes.io/serviceaccount/service-ca.crt"
)

func testUsageLogsManifestPath(t *testing.T) string {
	t.Helper()
	_, testFile, _, ok := goruntime.Caller(0)
	if !ok {
		t.Fatal("cannot determine test file location")
	}
	return filepath.Join(filepath.Dir(testFile), "../../../../deployment/components/observability/usage-logs")
}

func TestTenantUsageLogsFailureUpdatesStatus(t *testing.T) {
	g := NewWithT(t)
	s := tenantTestScheme(t)

	cfg := usageLogsConfig(true)
	tenant := usageLogsTenantConfig(usageLogsTestDefaultTenant, tenantreconcile.DefaultAITenantName, usageLogsTestAITenantNS)
	tenant.Generation = 1
	tenant.Status.Phase = "Active"
	setTenantCondition(tenant, tenantreconcile.ReadyConditionType, metav1.ConditionTrue, "Reconciled", "stale success")
	setTenantCondition(tenant, tenantreconcile.ConditionTypeDegraded, metav1.ConditionFalse, "NoWarnings", "")

	cl := fake.NewClientBuilder().
		WithScheme(s).
		WithStatusSubresource(&maasv1alpha1.MaasTenantConfig{}).
		WithObjects(cfg, tenant).
		Build()

	manifestRoot := t.TempDir()
	g.Expect(os.WriteFile(filepath.Join(manifestRoot, "dsci-managed"), []byte("not a directory"), 0o600)).
		To(Succeed())
	r := newUsageLogsReconciler(t, s, cl, func(r *TenantReconciler) {
		r.UsageLogsManifestPath = manifestRoot
		r.Recorder = events.NewFakeRecorder(1)
	})

	warning, err := r.ensureUsageLogsAndSetFailureStatus(
		context.Background(), ctrl.Log, tenant, nil, defaultUsageLogsPlatformContext(), cfg,
	)
	g.Expect(err).To(MatchError(ContainSubstring("read EnvoyFilter manifest")))
	g.Expect(warning).To(BeEmpty())

	updated := &maasv1alpha1.MaasTenantConfig{}
	g.Expect(cl.Get(context.Background(), client.ObjectKeyFromObject(tenant), updated)).To(Succeed())
	g.Expect(updated.Status.Phase).To(Equal("Degraded"))
	deployments := apimeta.FindStatusCondition(updated.Status.Conditions, tenantreconcile.ConditionDeploymentsAvailable)
	g.Expect(deployments).NotTo(BeNil())
	g.Expect(deployments.Status).To(Equal(metav1.ConditionTrue))
	g.Expect(deployments.Reason).To(Equal("DeploymentsReady"))
	ready := apimeta.FindStatusCondition(updated.Status.Conditions, tenantreconcile.ReadyConditionType)
	g.Expect(ready).NotTo(BeNil())
	g.Expect(ready.Status).To(Equal(metav1.ConditionFalse))
	g.Expect(ready.Reason).To(Equal("UsageLogsReconcileFailed"))
	degraded := apimeta.FindStatusCondition(updated.Status.Conditions, tenantreconcile.ConditionTypeDegraded)
	g.Expect(degraded).NotTo(BeNil())
	g.Expect(degraded.Status).To(Equal(metav1.ConditionTrue))
	g.Expect(degraded.Reason).To(Equal("UsageLogsReconcileFailed"))
	usageLogs := apimeta.FindStatusCondition(updated.Status.Conditions, tenantreconcile.ConditionUsageLogsAvailable)
	g.Expect(usageLogs).NotTo(BeNil())
	g.Expect(usageLogs.Status).To(Equal(metav1.ConditionFalse))
	g.Expect(usageLogs.Reason).To(Equal("UsageLogsReconcileFailed"))
}

func TestPersistentUsageLogsFailureDoesNotEmitRepeatedTransitionEvent(t *testing.T) {
	g := NewWithT(t)
	s := tenantTestScheme(t)
	ctx := context.Background()

	cfg := usageLogsConfig(true)
	tenant := usageLogsTenantConfig(usageLogsTestDefaultTenant,
		tenantreconcile.DefaultAITenantName, usageLogsTestAITenantNS)
	tenant.Generation = 1
	setUsageLogsCondition(tenant, metav1.ConditionFalse, "UsageLogsReconcileFailed",
		"previous reconcile failed")
	stored := storedUsageLogsCondition(tenant)
	setUsageLogsCondition(tenant, metav1.ConditionUnknown, "UsageLogsReconciling",
		"usage-logs EnvoyFilter reconciliation is pending")

	cl := fake.NewClientBuilder().
		WithScheme(s).
		WithStatusSubresource(&maasv1alpha1.MaasTenantConfig{}).
		WithObjects(cfg, tenant).
		Build()
	recorder := events.NewFakeRecorder(1)
	r := newUsageLogsReconciler(t, s, cl, func(r *TenantReconciler) {
		manifestRoot := t.TempDir()
		g.Expect(os.WriteFile(filepath.Join(manifestRoot, "dsci-managed"), []byte("not a directory"), 0o600)).
			To(Succeed())
		r.UsageLogsManifestPath = manifestRoot
		r.Recorder = recorder
	})

	_, err := r.ensureUsageLogsAndSetFailureStatus(
		ctx, ctrl.Log, tenant, stored, defaultUsageLogsPlatformContext(), cfg)
	g.Expect(err).To(MatchError(ContainSubstring("read EnvoyFilter manifest")))

	updated := &maasv1alpha1.MaasTenantConfig{}
	g.Expect(cl.Get(ctx, client.ObjectKeyFromObject(tenant), updated)).To(Succeed())
	expectUsageLogsCondition(g, updated, metav1.ConditionFalse, "UsageLogsReconcileFailed")
	g.Consistently(func() string {
		select {
		case event := <-recorder.Events:
			return event
		default:
			return ""
		}
	}).Should(BeEmpty(), "a persistent failure must not emit a transition event on every retry")
}

func gatewayAuthRetryFixture(t *testing.T, hooks interceptor.Funcs) (*TenantReconciler, *maasv1alpha1.MaasTenantConfig, *maasv1alpha1.Config) {
	t.Helper()
	g := NewWithT(t)
	s := tenantTestScheme(t)
	utilruntime.Must(gwapiv1.Install(s))
	s.AddKnownTypeWithName(
		schema.GroupVersionKind{Group: "inference.opendatahub.io", Version: "v1alpha1", Kind: "ExternalModel"},
		&unstructured.Unstructured{})
	s.AddKnownTypeWithName(
		schema.GroupVersionKind{Group: "inference.opendatahub.io", Version: "v1alpha1", Kind: "ExternalModelList"},
		&unstructured.UnstructuredList{})
	s.AddKnownTypeWithName(
		schema.GroupVersionKind{Group: "inference.opendatahub.io", Version: "v1alpha1", Kind: "ExternalProvider"},
		&unstructured.Unstructured{})

	const appNS = "opendatahub"
	cfg := usageLogsConfig(true)
	tenant := usageLogsTenantConfig(usageLogsTestDefaultTenant,
		tenantreconcile.DefaultAITenantName, usageLogsTestAITenantNS)
	tenant.Generation = 1
	tenant.Spec.Telemetry = &maasv1alpha1.TenantTelemetryConfig{Enabled: ptr.To(false)}
	// Keep the praxis switch in its peer-claim branch so an empty rendered set
	// does not trigger migration reads unrelated to gateway-auth retries.
	tenant.Annotations[tenantreconcile.AnnotationPayloadProcessingStatus] = "peer-claim"
	gateway := &gwapiv1.Gateway{ObjectMeta: metav1.ObjectMeta{
		Name:      usageLogsTestDefaultGatewayName,
		Namespace: usageLogsTestGatewayNS,
	}}
	replicas := int32(1)
	deployment := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{
			Name:       tenantreconcile.MaaSAPIDeploymentName(""),
			Namespace:  appNS,
			Generation: 1,
		},
		Spec: appsv1.DeploymentSpec{
			Replicas: &replicas,
			Selector: &metav1.LabelSelector{
				MatchLabels: map[string]string{"app": tenantreconcile.MaaSAPIDeploymentName("")},
			},
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{
					Labels: map[string]string{"app": tenantreconcile.MaaSAPIDeploymentName("")},
				},
				Spec: corev1.PodSpec{Containers: []corev1.Container{{
					Name:  "maas-api",
					Image: "test",
				}}},
			},
		},
		Status: appsv1.DeploymentStatus{
			ObservedGeneration: 1,
			UpdatedReplicas:    1,
			AvailableReplicas:  1,
			ReadyReplicas:      1,
			Replicas:           1,
		},
	}
	envoyFilter := &unstructured.Unstructured{}
	envoyFilter.SetGroupVersionKind(tenantreconcile.GVKEnvoyFilter)
	envoyFilter.SetName(tenantreconcile.PayloadProcessingEnvoyFilterName(""))
	envoyFilter.SetNamespace(usageLogsTestGatewayNS)
	envoyFilter.Object["spec"] = map[string]any{
		"priority": int64(10),
		"workloadSelector": map[string]any{
			"labels": map[string]any{
				"gateway.networking.k8s.io/gateway-name": usageLogsTestDefaultGatewayName,
			},
		},
	}

	cl := fake.NewClientBuilder().
		WithScheme(s).
		WithInterceptorFuncs(hooks).
		WithStatusSubresource(tenant).
		WithObjects(cfg, tenant, gateway, deployment, envoyFilter).
		Build()
	r := newUsageLogsReconciler(t, s, cl, func(r *TenantReconciler) {
		r.AppNamespace = appNS
		manifestPath := t.TempDir()
		g.Expect(os.WriteFile(filepath.Join(manifestPath, "kustomization.yaml"), []byte(`apiVersion: kustomize.config.k8s.io/v1beta1
kind: Kustomization
resources: []
`), 0o600)).To(Succeed())
		r.ManifestPath = manifestPath
	})

	return r, tenant, cfg
}

func TestReconcilePlatformGatewayAuthRetryDoesNotPersistUsageLogsTransition(t *testing.T) {
	g := NewWithT(t)
	ctx := t.Context()
	refuseTenantConfigGet := interceptor.Funcs{
		Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey,
			obj client.Object, opts ...client.GetOption) error {
			if _, ok := obj.(*maasv1alpha1.MaasTenantConfig); ok &&
				key.Name == maasv1alpha1.MaasTenantConfigInstanceName {
				return errors.New("tenant config lookup refused")
			}
			return c.Get(ctx, key, obj, opts...)
		},
	}
	r, tenant, cfg := gatewayAuthRetryFixture(t, refuseTenantConfigGet)
	_, result, statusPersisted, err := r.reconcilePlatform(ctx, ctrl.Log, tenant,
		tenantreconcile.PlatformContext{
			GatewayRef: maasv1alpha1.TenantGatewayRef{
				Namespace: usageLogsTestGatewayNS,
				Name:      usageLogsTestDefaultGatewayName,
			},
			SkipIPP: true,
			Source:  "test",
		}, cfg, nil)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(result).NotTo(BeNil())
	g.Expect(result.RequeueAfter).To(Equal(45 * time.Second))
	g.Expect(statusPersisted).To(BeFalse(),
		"gateway-management-auth retry must not be treated as a persisted usage-logs transition")
}

func TestRecordUsageLogsTransition(t *testing.T) {
	tests := []struct {
		name          string
		initialStatus metav1.ConditionStatus
		initialReason string
		status        metav1.ConditionStatus
		reason        string
		wantEvent     string
	}{
		{
			name:          "applied",
			initialStatus: metav1.ConditionFalse,
			initialReason: "UsageLogsReconcileFailed",
			status:        metav1.ConditionTrue,
			reason:        "Applied",
			wantEvent:     "Normal Applied ",
		},
		{
			name:          "reconciling",
			initialStatus: metav1.ConditionTrue,
			initialReason: "Applied",
			status:        metav1.ConditionUnknown,
			reason:        "UsageLogsReconciling",
			wantEvent:     "Normal UsageLogsReconciling ",
		},
		{
			name:          "telemetry disabled",
			initialStatus: metav1.ConditionTrue,
			initialReason: "Applied",
			status:        metav1.ConditionFalse,
			reason:        "TelemetryDisabled",
			wantEvent:     "Normal TelemetryDisabled ",
		},
		{
			name:          "reconcile failed",
			initialStatus: metav1.ConditionTrue,
			initialReason: "Applied",
			status:        metav1.ConditionFalse,
			reason:        "UsageLogsReconcileFailed",
			wantEvent:     "Warning UsageLogsReconcileFailed ",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			g := NewWithT(t)
			tenant := usageLogsTenantConfig(usageLogsTestDefaultTenant,
				tenantreconcile.DefaultAITenantName, usageLogsTestAITenantNS)
			setUsageLogsCondition(tenant, tt.initialStatus, tt.initialReason, "previous state")
			stored := storedUsageLogsCondition(tenant)
			setUsageLogsCondition(tenant, tt.status, tt.reason, "transition")
			recorder := events.NewFakeRecorder(1)

			(&TenantReconciler{Recorder: recorder}).recordUsageLogsTransition(tenant, stored)
			g.Eventually(func() string {
				select {
				case event := <-recorder.Events:
					return event
				default:
					return ""
				}
			}).Should(HavePrefix(tt.wantEvent))

			current := storedUsageLogsCondition(tenant)
			(&TenantReconciler{Recorder: recorder}).recordUsageLogsTransition(tenant, current)
			g.Consistently(func() string {
				select {
				case event := <-recorder.Events:
					return event
				default:
					return ""
				}
			}).Should(BeEmpty())
		})
	}
}

func TestPreserveUsageLogsSteadyStateTransitionTime(t *testing.T) {
	g := NewWithT(t)
	tenant := usageLogsTenantConfig(usageLogsTestDefaultTenant, tenantreconcile.DefaultAITenantName, usageLogsTestAITenantNS)
	setUsageLogsCondition(tenant, metav1.ConditionTrue, "Applied", "usage-logs EnvoyFilter is applied")
	stored := storedUsageLogsCondition(tenant)
	stored.LastTransitionTime = metav1.NewTime(time.Now().Add(-time.Hour))

	setUsageLogsCondition(tenant, metav1.ConditionUnknown, "UsageLogsReconciling",
		"usage-logs EnvoyFilter reconciliation is pending")
	setUsageLogsCondition(tenant, metav1.ConditionTrue, "Applied", "usage-logs EnvoyFilter is applied")
	preserveUsageLogsSteadyState(tenant, stored)

	cond := storedUsageLogsCondition(tenant)
	g.Expect(cond).NotTo(BeNil())
	g.Expect(cond.Status).To(Equal(stored.Status))
	g.Expect(cond.Reason).To(Equal(stored.Reason))
	g.Expect(cond.LastTransitionTime).To(Equal(stored.LastTransitionTime))
}

func TestTenantReconcileUsageLogsCleanupFailureUpdatesStatus(t *testing.T) {
	g := NewWithT(t)
	s := tenantTestScheme(t)
	ctx := context.Background()

	const tenantName = "team-cleanup-fail"
	tenant := usageLogsTenantConfig("ai-tenant-"+tenantName, tenantName, tenantreconcile.DefaultAITenantNamespace)
	tenant.Generation = 1
	tenant.Spec.Telemetry = &maasv1alpha1.TenantTelemetryConfig{Enabled: ptr.To(false)}
	tenant.Status.Phase = "Active"
	setTenantCondition(tenant, tenantreconcile.ReadyConditionType, metav1.ConditionTrue, "Reconciled", "stale success")
	setTenantCondition(tenant, tenantreconcile.ConditionTypeDegraded, metav1.ConditionFalse, "NoWarnings", "")

	efName := tenantreconcile.UsageLogsEnvoyFilterName(tenantName)
	existingEF := &unstructured.Unstructured{}
	existingEF.SetGroupVersionKind(tenantreconcile.GVKEnvoyFilter)
	existingEF.SetName(efName)
	existingEF.SetNamespace(usageLogsTestGatewayNS)

	refuseDelete := interceptor.Funcs{
		Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
			if obj.GetName() == efName && obj.GetNamespace() == usageLogsTestGatewayNS {
				return errors.New("EnvoyFilter delete refused")
			}
			return c.Delete(ctx, obj, opts...)
		},
	}
	cl := fake.NewClientBuilder().
		WithScheme(s).
		WithStatusSubresource(&maasv1alpha1.MaasTenantConfig{}).
		WithInterceptorFuncs(refuseDelete).
		WithObjects(tenant, existingEF).
		Build()
	r := newUsageLogsReconciler(t, s, cl, func(r *TenantReconciler) {
		r.Recorder = events.NewFakeRecorder(1)
	})

	result, err := r.reconcile(ctx, reconcile.Request{
		NamespacedName: types.NamespacedName{Name: tenant.Name, Namespace: tenant.Namespace},
	})
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(result.RequeueAfter).To(Equal(30 * time.Second))

	updated := &maasv1alpha1.MaasTenantConfig{}
	g.Expect(cl.Get(ctx, client.ObjectKeyFromObject(tenant), updated)).To(Succeed())
	g.Expect(updated.Status.Phase).To(Equal("Degraded"))
	expectUsageLogsCondition(g, updated, metav1.ConditionFalse, "UsageLogsCleanupFailed")
	ready := apimeta.FindStatusCondition(updated.Status.Conditions, tenantreconcile.ReadyConditionType)
	g.Expect(ready).NotTo(BeNil())
	g.Expect(ready.Status).To(Equal(metav1.ConditionFalse))
	g.Expect(ready.Reason).To(Equal("UsageLogsCleanupFailed"))
	degraded := apimeta.FindStatusCondition(updated.Status.Conditions, tenantreconcile.ConditionTypeDegraded)
	g.Expect(degraded).NotTo(BeNil())
	g.Expect(degraded.Status).To(Equal(metav1.ConditionTrue))
	g.Expect(degraded.Reason).To(Equal("UsageLogsCleanupFailed"))
}

func TestTenantReconcileResetsUsageLogsConditionWhenTelemetryEnabled(t *testing.T) {
	g := NewWithT(t)
	s := tenantTestScheme(t)
	ctx := context.Background()

	tenant := usageLogsTenantConfig(usageLogsTestDefaultTenant, tenantreconcile.DefaultAITenantName, usageLogsTestAITenantNS)
	tenant.Generation = 1
	tenant.Spec.Telemetry = &maasv1alpha1.TenantTelemetryConfig{Enabled: ptr.To(true)}
	tenant.Status.Phase = "Active"
	setTenantCondition(tenant, tenantreconcile.ReadyConditionType, metav1.ConditionTrue, "Reconciled", "stale success")
	setTenantCondition(tenant, tenantreconcile.ConditionTypeDegraded, metav1.ConditionFalse, "NoWarnings", "")
	setUsageLogsCondition(tenant, metav1.ConditionFalse, "TelemetryDisabled",
		"usage-logs EnvoyFilter is not deployed because tenant telemetry is disabled")

	cl := fake.NewClientBuilder().
		WithScheme(s).
		WithStatusSubresource(&maasv1alpha1.MaasTenantConfig{}).
		WithObjects(tenant).
		Build()
	recorder := events.NewFakeRecorder(1)
	r := newUsageLogsReconciler(t, s, cl, func(r *TenantReconciler) {
		r.Recorder = recorder
	})

	result, err := r.reconcile(ctx, reconcile.Request{
		NamespacedName: types.NamespacedName{Name: tenant.Name, Namespace: tenant.Namespace},
	})
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(result.RequeueAfter).To(Equal(10 * time.Second))

	updated := &maasv1alpha1.MaasTenantConfig{}
	g.Expect(cl.Get(ctx, client.ObjectKeyFromObject(tenant), updated)).To(Succeed())
	g.Expect(updated.Status.Phase).To(Equal("Pending"))
	expectUsageLogsCondition(g, updated, metav1.ConditionUnknown, "UsageLogsReconciling")
	ready := apimeta.FindStatusCondition(updated.Status.Conditions, tenantreconcile.ReadyConditionType)
	g.Expect(ready).NotTo(BeNil())
	g.Expect(ready.Status).To(Equal(metav1.ConditionFalse))
	g.Expect(ready.Reason).To(Equal("ConfigMissing"))

	g.Eventually(func() string {
		select {
		case event := <-recorder.Events:
			return event
		default:
			return ""
		}
	}).Should(ContainSubstring("UsageLogsReconciling"))

	_, err = r.reconcile(ctx, reconcile.Request{
		NamespacedName: types.NamespacedName{Name: tenant.Name, Namespace: tenant.Namespace},
	})
	g.Expect(err).NotTo(HaveOccurred())
	g.Consistently(func() string {
		select {
		case event := <-recorder.Events:
			return event
		default:
			return ""
		}
	}).Should(BeEmpty())
}

func usageLogsTenantConfig(namespace string, tenantName string, aitenantNS string) *maasv1alpha1.MaasTenantConfig {
	return &maasv1alpha1.MaasTenantConfig{
		ObjectMeta: metav1.ObjectMeta{
			Name:      maasv1alpha1.MaasTenantConfigInstanceName,
			Namespace: namespace,
			Labels: map[string]string{
				tenantreconcile.LabelManagedByAITenant: "true",
				tenantreconcile.LabelTenantName:        tenantName,
				tenantreconcile.LabelAIGatewayTenant:   tenantName,
				tenantreconcile.LabelTenantNamespace:   namespace,
				tenantreconcile.LabelGatewayAccess:     "true",
				"app.kubernetes.io/managed-by":         "maas-controller",
				"app.kubernetes.io/part-of":            tenantreconcile.ComponentName,
			},
			Annotations: map[string]string{
				tenantreconcile.AnnotationAITenantName:      tenantName,
				tenantreconcile.AnnotationAITenantNamespace: aitenantNS,
			},
		},
		Spec: maasv1alpha1.MaasTenantConfigSpec{
			Telemetry: &maasv1alpha1.TenantTelemetryConfig{
				Enabled: ptr.To(true),
			},
		},
	}
}

func usageLogsConfig(enabled bool) *maasv1alpha1.Config {
	return &maasv1alpha1.Config{
		ObjectMeta: metav1.ObjectMeta{Name: maasv1alpha1.ConfigInstanceName, UID: types.UID("cfg-uid")},
		Spec:       maasv1alpha1.ConfigSpec{UsageLogging: ptr.To(enabled)},
	}
}

func newUsageLogsReconciler(t *testing.T, s *runtime.Scheme, cl client.Client, mutate func(*TenantReconciler)) *TenantReconciler {
	t.Helper()
	r := &TenantReconciler{
		Client:              cl,
		Scheme:              s,
		GatewayNamespace:    usageLogsTestGatewayNS,
		GatewayName:         usageLogsTestDefaultGatewayName,
		MonitoringNamespace: usageLogsTestMonitoringNS,
		ClusterAudience:     "https://kubernetes.default.svc",
	}
	if mutate != nil {
		mutate(r)
	}
	return r
}

func usageLogsCollectorAddressOf(ef *unstructured.Unstructured) (string, error) {
	patch, err := usageLogsClusterPatchOf(ef)
	if err != nil {
		return "", err
	}
	endpoints, found, err := unstructured.NestedSlice(patch, "patch", "value", "load_assignment", "endpoints")
	if err != nil {
		return "", err
	}
	if !found || len(endpoints) == 0 {
		return "", errors.New("endpoints not found")
	}
	ep0, ok := endpoints[0].(map[string]any)
	if !ok {
		return "", errors.New("endpoints[0] is not an object")
	}
	lbEndpoints, found, err := unstructured.NestedSlice(ep0, "lb_endpoints")
	if err != nil {
		return "", err
	}
	if !found || len(lbEndpoints) == 0 {
		return "", errors.New("lb_endpoints not found")
	}
	lbe0, ok := lbEndpoints[0].(map[string]any)
	if !ok {
		return "", errors.New("lb_endpoints[0] is not an object")
	}
	addr, found, err := unstructured.NestedString(lbe0, "endpoint", "address", "socket_address", "address")
	if err != nil {
		return "", err
	}
	if !found {
		return "", errors.New("collector address not found")
	}
	return addr, nil
}

func usageLogsClusterValueOf(ef *unstructured.Unstructured) (map[string]any, error) {
	patch, err := usageLogsClusterPatchOf(ef)
	if err != nil {
		return nil, err
	}
	value, found, err := unstructured.NestedMap(patch, "patch", "value")
	if err != nil {
		return nil, err
	}
	if !found {
		return nil, errors.New("cluster patch value not found")
	}
	return value, nil
}

func usageLogsClusterPatchOf(ef *unstructured.Unstructured) (map[string]any, error) {
	configPatches, found, err := unstructured.NestedSlice(ef.Object, "spec", "configPatches")
	if err != nil {
		return nil, err
	}
	if !found || len(configPatches) == 0 {
		return nil, errors.New("configPatches not found")
	}
	for _, cp := range configPatches {
		patch, ok := cp.(map[string]any)
		if !ok {
			continue
		}
		if applyTo, _, _ := unstructured.NestedString(patch, "applyTo"); applyTo == "CLUSTER" {
			return patch, nil
		}
	}
	return nil, errors.New("CLUSTER configPatch not found")
}

func expectUsageLogsClusterTLS(g Gomega, ef *unstructured.Unstructured, wantSNI string) {
	value, err := usageLogsClusterValueOf(ef)
	g.Expect(err).NotTo(HaveOccurred())

	name, _, _ := unstructured.NestedString(value, "transport_socket", "name")
	g.Expect(name).To(Equal("envoy.transport_sockets.tls"))

	sni, _, _ := unstructured.NestedString(value, "transport_socket", "typed_config", "sni")
	g.Expect(sni).To(Equal(wantSNI))

	minVersion, _, _ := unstructured.NestedString(value,
		"transport_socket", "typed_config", "common_tls_context", "tls_params", "tls_minimum_protocol_version")
	g.Expect(minVersion).To(Equal("TLSv1_2"))

	caFile, _, _ := unstructured.NestedString(value,
		"transport_socket", "typed_config", "common_tls_context", "validation_context", "trusted_ca", "filename")
	g.Expect(caFile).To(Equal(usageLogsServiceCAFile))
}

func expectUsageLogsCondition(g Gomega, tenant *maasv1alpha1.MaasTenantConfig, status metav1.ConditionStatus, reason string) {
	condition := apimeta.FindStatusCondition(tenant.Status.Conditions, tenantreconcile.ConditionUsageLogsAvailable)
	g.Expect(condition).NotTo(BeNil(), "UsageLogsAvailable condition missing")
	g.Expect(condition.Status).To(Equal(status), "UsageLogsAvailable status mismatch")
	g.Expect(condition.Reason).To(Equal(reason), "UsageLogsAvailable reason mismatch")
}

func expectUsageLogsClusterPlaintext(g Gomega, ef *unstructured.Unstructured) {
	value, err := usageLogsClusterValueOf(ef)
	g.Expect(err).NotTo(HaveOccurred())
	_, found, err := unstructured.NestedMap(value, "transport_socket")
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(found).To(BeFalse(), "self-hosted collector is plaintext and must not inherit the data-science TLS transport socket")
}

func expectUsageLogsEnvoyFilterOwnedByConfig(g Gomega, ef *unstructured.Unstructured, cfg *maasv1alpha1.Config) {
	refs := ef.GetOwnerReferences()
	g.Expect(refs).To(HaveLen(1))
	g.Expect(refs[0].APIVersion).To(Equal(maasv1alpha1.GroupVersion.String()))
	g.Expect(refs[0].Kind).To(Equal("Config"))
	g.Expect(refs[0].Name).To(Equal(cfg.Name))
	g.Expect(refs[0].UID).To(Equal(cfg.UID))
	g.Expect(refs[0].Controller).To(Equal(ptr.To(true)))
	g.Expect(refs[0].BlockOwnerDeletion).To(Equal(ptr.To(true)))
}

func defaultUsageLogsPlatformContext() tenantreconcile.PlatformContext {
	return tenantreconcile.PlatformContext{
		GatewayRef: maasv1alpha1.TenantGatewayRef{Name: usageLogsTestDefaultGatewayName, Namespace: usageLogsTestGatewayNS},
	}
}

func usageLogsResourceAttribute(ef *unstructured.Unstructured, key string) (string, error) {
	configPatches, _, err := unstructured.NestedSlice(ef.Object, "spec", "configPatches")
	if err != nil {
		return "", err
	}
	for _, cp := range configPatches {
		patch, ok := cp.(map[string]any)
		if !ok {
			continue
		}
		accessLog, found, err := unstructured.NestedSlice(patch, "patch", "value", "typed_config", "access_log")
		if err != nil {
			return "", err
		}
		if !found {
			continue
		}
		for _, entry := range accessLog {
			logEntry, ok := entry.(map[string]any)
			if !ok {
				continue
			}
			values, found, err := unstructured.NestedSlice(logEntry, "typed_config", "resource_attributes", "values")
			if err != nil {
				return "", err
			}
			if !found {
				continue
			}
			for _, value := range values {
				attr, ok := value.(map[string]any)
				if !ok {
					continue
				}
				if attrKey, _, _ := unstructured.NestedString(attr, "key"); attrKey == key {
					attrValue, _, _ := unstructured.NestedString(attr, "value", "string_value")
					return attrValue, nil
				}
			}
		}
	}
	return "", errors.New(key + " resource attribute not found in EnvoyFilter")
}

func usageLogsWasmPluginAnchors(ef *unstructured.Unstructured) ([]string, error) {
	anchors, err := usageLogsSubFilterAnchors(ef)
	if err != nil {
		return nil, err
	}
	var wasmPluginAnchors []string
	for _, anchor := range anchors {
		if strings.HasPrefix(anchor, "extensions.istio.io/wasmplugin/") {
			wasmPluginAnchors = append(wasmPluginAnchors, anchor)
		}
	}
	return wasmPluginAnchors, nil
}

func usageLogsSubFilterAnchors(ef *unstructured.Unstructured) ([]string, error) {
	configPatches, found, err := unstructured.NestedSlice(ef.Object, "spec", "configPatches")
	if err != nil {
		return nil, err
	}
	if !found {
		return nil, errors.New("configPatches not found")
	}

	var anchors []string
	for _, cp := range configPatches {
		patch, ok := cp.(map[string]any)
		if !ok {
			continue
		}
		anchor, found, err := unstructured.NestedString(
			patch, "match", "listener", "filterChain", "filter", "subFilter", "name")
		if err != nil {
			return nil, err
		}
		if found {
			anchors = append(anchors, anchor)
		}
	}
	return anchors, nil
}

func usageLogsAttribute(ef *unstructured.Unstructured, key string) (string, error) {
	configPatches, _, err := unstructured.NestedSlice(ef.Object, "spec", "configPatches")
	if err != nil {
		return "", err
	}
	for _, cp := range configPatches {
		patch, ok := cp.(map[string]any)
		if !ok {
			continue
		}
		accessLog, found, err := unstructured.NestedSlice(patch, "patch", "value", "typed_config", "access_log")
		if err != nil {
			return "", err
		}
		if !found {
			continue
		}
		for _, entry := range accessLog {
			logEntry, ok := entry.(map[string]any)
			if !ok {
				continue
			}
			values, found, err := unstructured.NestedSlice(logEntry, "typed_config", "attributes", "values")
			if err != nil {
				return "", err
			}
			if !found {
				continue
			}
			for _, value := range values {
				attr, ok := value.(map[string]any)
				if !ok {
					continue
				}
				if attrKey, _, _ := unstructured.NestedString(attr, "key"); attrKey == key {
					attrValue, _, _ := unstructured.NestedString(attr, "value", "string_value")
					return attrValue, nil
				}
			}
		}
	}
	return "", errors.New(key + " attribute not found in EnvoyFilter")
}

func TestTenantEnsureUsageLogsEnvoyFilter(t *testing.T) {
	usageLogsServiceNamespace := func(ef *unstructured.Unstructured) (string, error) {
		configPatches, found, err := unstructured.NestedSlice(ef.Object, "spec", "configPatches")
		if err != nil {
			return "", err
		}
		if found {
			for _, cp := range configPatches {
				patch, ok := cp.(map[string]any)
				if !ok {
					continue
				}
				accessLog, found, err := unstructured.NestedSlice(patch, "patch", "value", "typed_config", "access_log")
				if err != nil {
					return "", err
				}
				if found {
					for _, entry := range accessLog {
						logEntry, ok := entry.(map[string]any)
						if !ok {
							continue
						}
						values, found, err := unstructured.NestedSlice(logEntry, "typed_config", "resource_attributes", "values")
						if err != nil {
							return "", err
						}
						if found {
							for _, v := range values {
								attr, ok := v.(map[string]any)
								if !ok {
									continue
								}
								if k, _, _ := unstructured.NestedString(attr, "key"); k != "service.namespace" {
									continue
								}
								namespace, _, _ := unstructured.NestedString(attr, "value", "string_value")
								return namespace, nil
							}
						}
					}
				}
			}
		}
		return "", errors.New("service.namespace resource attribute not found in EnvoyFilter")
	}

	t.Run("creates filter when usageLogging is false", func(t *testing.T) {
		g := NewWithT(t)
		s := tenantTestScheme(t)

		cfg := usageLogsConfig(false)
		tenant := usageLogsTenantConfig(usageLogsTestDefaultTenant, tenantreconcile.DefaultAITenantName, usageLogsTestAITenantNS)

		cl := fake.NewClientBuilder().WithScheme(s).WithObjects(cfg, tenant).Build()
		r := newUsageLogsReconciler(t, s, cl, func(r *TenantReconciler) {
			r.UsageLogsManifestPath = testUsageLogsManifestPath(t)
		})

		warning, err := r.ensureUsageLogsEnvoyFilter(context.Background(), ctrl.Log, tenant, defaultUsageLogsPlatformContext(), cfg)
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(warning).To(BeEmpty())
		expectUsageLogsCondition(g, tenant, metav1.ConditionTrue, "Applied")

		ef := &unstructured.Unstructured{}
		ef.SetGroupVersionKind(tenantreconcile.GVKEnvoyFilter)
		g.Expect(cl.Get(context.Background(), client.ObjectKey{Name: tenantreconcile.UsageLogsEnvoyFilterName(""), Namespace: usageLogsTestGatewayNS}, ef)).
			To(Succeed())
		addr, err := usageLogsCollectorAddressOf(ef)
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(addr).To(Equal(usageLogsDataScienceCollectorAddress))
		expectUsageLogsClusterTLS(g, ef, usageLogsDataScienceCollectorAddress)
	})

	t.Run("usageLogging unset uses data-science collector", func(t *testing.T) {
		g := NewWithT(t)
		s := tenantTestScheme(t)

		cfg := &maasv1alpha1.Config{
			ObjectMeta: metav1.ObjectMeta{Name: maasv1alpha1.ConfigInstanceName, UID: types.UID("cfg-uid")},
		}
		tenant := usageLogsTenantConfig(usageLogsTestDefaultTenant, tenantreconcile.DefaultAITenantName, usageLogsTestAITenantNS)

		cl := fake.NewClientBuilder().WithScheme(s).WithObjects(cfg, tenant).Build()
		r := newUsageLogsReconciler(t, s, cl, func(r *TenantReconciler) {
			r.UsageLogsManifestPath = testUsageLogsManifestPath(t)
		})

		warning, err := r.ensureUsageLogsEnvoyFilter(context.Background(), ctrl.Log, tenant, defaultUsageLogsPlatformContext(), cfg)
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(warning).To(BeEmpty())

		ef := &unstructured.Unstructured{}
		ef.SetGroupVersionKind(tenantreconcile.GVKEnvoyFilter)
		g.Expect(cl.Get(context.Background(), client.ObjectKey{Name: tenantreconcile.UsageLogsEnvoyFilterName(""), Namespace: usageLogsTestGatewayNS}, ef)).
			To(Succeed())
		addr, err := usageLogsCollectorAddressOf(ef)
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(addr).To(Equal(usageLogsDataScienceCollectorAddress))
		expectUsageLogsClusterTLS(g, ef, usageLogsDataScienceCollectorAddress)
	})

	t.Run("empty monitoring namespace skips without warning", func(t *testing.T) {
		g := NewWithT(t)
		s := tenantTestScheme(t)

		cfg := usageLogsConfig(true)
		tenant := usageLogsTenantConfig(usageLogsTestDefaultTenant, tenantreconcile.DefaultAITenantName, usageLogsTestAITenantNS)

		cl := fake.NewClientBuilder().WithScheme(s).WithObjects(cfg, tenant).Build()
		r := newUsageLogsReconciler(t, s, cl, func(r *TenantReconciler) {
			r.MonitoringNamespace = ""
		})

		warning, err := r.ensureUsageLogsEnvoyFilter(context.Background(), ctrl.Log, tenant, defaultUsageLogsPlatformContext(), cfg)
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(warning).To(BeEmpty())
		expectUsageLogsCondition(g, tenant, metav1.ConditionFalse, "MonitoringNamespaceNotConfigured")
	})

	t.Run("monitoring namespace empty retains existing filter when usageLogging is false", func(t *testing.T) {
		g := NewWithT(t)
		s := tenantTestScheme(t)

		cfg := usageLogsConfig(false)
		tenant := usageLogsTenantConfig(usageLogsTestDefaultTenant, tenantreconcile.DefaultAITenantName, usageLogsTestAITenantNS)
		existingEF := &unstructured.Unstructured{}
		existingEF.SetGroupVersionKind(tenantreconcile.GVKEnvoyFilter)
		existingEF.SetName(tenantreconcile.UsageLogsEnvoyFilterName(""))
		existingEF.SetNamespace(usageLogsTestGatewayNS)

		cl := fake.NewClientBuilder().WithScheme(s).WithObjects(cfg, tenant, existingEF).Build()
		r := newUsageLogsReconciler(t, s, cl, func(r *TenantReconciler) {
			r.MonitoringNamespace = ""
		})

		warning, err := r.ensureUsageLogsEnvoyFilter(context.Background(), ctrl.Log, tenant, defaultUsageLogsPlatformContext(), cfg)
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(warning).To(BeEmpty())
		g.Expect(cl.Get(context.Background(), client.ObjectKey{Name: tenantreconcile.UsageLogsEnvoyFilterName(""), Namespace: usageLogsTestGatewayNS}, existingEF)).
			To(Succeed())
	})

	t.Run("monitoring namespace empty retains existing filter", func(t *testing.T) {
		g := NewWithT(t)
		s := tenantTestScheme(t)

		cfg := usageLogsConfig(true)
		tenant := usageLogsTenantConfig(usageLogsTestDefaultTenant, tenantreconcile.DefaultAITenantName, usageLogsTestAITenantNS)
		existingEF := &unstructured.Unstructured{}
		existingEF.SetGroupVersionKind(tenantreconcile.GVKEnvoyFilter)
		existingEF.SetName(tenantreconcile.UsageLogsEnvoyFilterName(""))
		existingEF.SetNamespace(usageLogsTestGatewayNS)

		cl := fake.NewClientBuilder().WithScheme(s).WithObjects(cfg, tenant, existingEF).Build()
		r := newUsageLogsReconciler(t, s, cl, func(r *TenantReconciler) {
			r.MonitoringNamespace = ""
		})

		warning, err := r.ensureUsageLogsEnvoyFilter(context.Background(), ctrl.Log, tenant, defaultUsageLogsPlatformContext(), cfg)
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(warning).To(BeEmpty())
		g.Expect(cl.Get(context.Background(), client.ObjectKey{Name: tenantreconcile.UsageLogsEnvoyFilterName(""), Namespace: usageLogsTestGatewayNS}, existingEF)).
			To(Succeed())
	})

	t.Run("enabled creates per-tenant filter for default tenant", func(t *testing.T) {
		g := NewWithT(t)
		s := tenantTestScheme(t)

		cfg := usageLogsConfig(true)
		tenant := usageLogsTenantConfig(usageLogsTestDefaultTenant, tenantreconcile.DefaultAITenantName, usageLogsTestAITenantNS)

		cl := fake.NewClientBuilder().WithScheme(s).WithObjects(cfg, tenant).Build()
		r := newUsageLogsReconciler(t, s, cl, func(r *TenantReconciler) {
			r.UsageLogsManifestPath = testUsageLogsManifestPath(t)
		})

		warning, err := r.ensureUsageLogsEnvoyFilter(context.Background(), ctrl.Log, tenant, defaultUsageLogsPlatformContext(), cfg)
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(warning).To(BeEmpty())

		ef := &unstructured.Unstructured{}
		ef.SetGroupVersionKind(tenantreconcile.GVKEnvoyFilter)
		g.Expect(cl.Get(context.Background(), client.ObjectKey{Name: tenantreconcile.UsageLogsEnvoyFilterName(""), Namespace: usageLogsTestGatewayNS}, ef)).
			To(Succeed())

		wsLabels, _, _ := unstructured.NestedStringMap(ef.Object, "spec", "workloadSelector", "labels")
		g.Expect(wsLabels["gateway.networking.k8s.io/gateway-name"]).To(Equal(usageLogsTestDefaultGatewayName))

		_, targetRefsFound, _ := unstructured.NestedSlice(ef.Object, "spec", "targetRefs")
		g.Expect(targetRefsFound).To(BeFalse())

		configPatches, found, err := unstructured.NestedSlice(ef.Object, "spec", "configPatches")
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(found).To(BeTrue())
		g.Expect(configPatches).NotTo(BeEmpty())
		clusterPatch, err := usageLogsClusterPatchOf(ef)
		g.Expect(err).NotTo(HaveOccurred())
		endpoints, found, err := unstructured.NestedSlice(clusterPatch, "patch", "value", "load_assignment", "endpoints")
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(found).To(BeTrue())
		g.Expect(endpoints).NotTo(BeEmpty())
		ep0, ok := endpoints[0].(map[string]any)
		g.Expect(ok).To(BeTrue())
		lbEndpoints, found, err := unstructured.NestedSlice(ep0, "lb_endpoints")
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(found).To(BeTrue())
		g.Expect(lbEndpoints).NotTo(BeEmpty())
		lbe0, ok := lbEndpoints[0].(map[string]any)
		g.Expect(ok).To(BeTrue())
		addr, found, err := unstructured.NestedString(lbe0, "endpoint", "address", "socket_address", "address")
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(found).To(BeTrue())
		g.Expect(addr).To(Equal("usage-logs-collector.opendatahub.svc.cluster.local"))
		expectUsageLogsClusterPlaintext(g, ef)

		g.Expect(ef.GetLabels()).To(HaveKeyWithValue(tenantreconcile.LabelManagedByAITenant, "true"))
		g.Expect(ef.GetLabels()).To(HaveKeyWithValue(tenantreconcile.LabelTenantName, tenantreconcile.DefaultAITenantName))
		g.Expect(ef.GetAnnotations()).To(HaveKeyWithValue(tenantreconcile.AnnotationAITenantName, tenantreconcile.DefaultAITenantName))
		g.Expect(ef.GetAnnotations()).To(HaveKeyWithValue(tenantreconcile.AnnotationAITenantNamespace, usageLogsTestAITenantNS))
		expectUsageLogsEnvoyFilterOwnedByConfig(g, ef, cfg)

		namespace, err := usageLogsServiceNamespace(ef)
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(namespace).To(Equal(usageLogsTestDefaultTenant))
	})

	t.Run("enabled rewrites WasmPlugin anchor for configured default gateway", func(t *testing.T) {
		g := NewWithT(t)
		s := tenantTestScheme(t)

		cfg := usageLogsConfig(true)
		tenant := usageLogsTenantConfig(usageLogsTestDefaultTenant, tenantreconcile.DefaultAITenantName, usageLogsTestAITenantNS)

		cl := fake.NewClientBuilder().WithScheme(s).WithObjects(cfg, tenant).Build()
		r := newUsageLogsReconciler(t, s, cl, func(r *TenantReconciler) {
			r.UsageLogsManifestPath = testUsageLogsManifestPath(t)
			r.GatewayNamespace = "custom-ingress"
			r.GatewayName = "custom-gateway"
		})

		warning, err := r.ensureUsageLogsEnvoyFilter(context.Background(), ctrl.Log, tenant, tenantreconcile.PlatformContext{
			GatewayRef: maasv1alpha1.TenantGatewayRef{
				Name:      r.GatewayName,
				Namespace: r.GatewayNamespace,
			},
		}, cfg)
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(warning).To(BeEmpty())

		ef := &unstructured.Unstructured{}
		ef.SetGroupVersionKind(tenantreconcile.GVKEnvoyFilter)
		g.Expect(cl.Get(context.Background(), client.ObjectKey{
			Name:      tenantreconcile.UsageLogsEnvoyFilterName(""),
			Namespace: "custom-ingress",
		}, ef)).To(Succeed())

		anchors, err := usageLogsWasmPluginAnchors(ef)
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(anchors).To(ContainElement("extensions.istio.io/wasmplugin/custom-ingress.kuadrant-custom-gateway"))
		g.Expect(anchors).NotTo(ContainElement(
			"extensions.istio.io/wasmplugin/openshift-ingress.kuadrant-maas-default-gateway"))
		allAnchors, err := usageLogsSubFilterAnchors(ef)
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(allAnchors).To(ContainElement("envoy.filters.http.wasm"),
			"patching the WasmPlugin anchor must preserve the fixed Envoy Wasm anchor")
	})

	t.Run("enabled creates filter in the resolved gateway namespace", func(t *testing.T) {
		g := NewWithT(t)
		s := tenantTestScheme(t)

		cfg := usageLogsConfig(true)
		tenant := usageLogsTenantConfig("ai-tenant-redteam", "redteam", usageLogsTestAITenantNS)

		staleEF := &unstructured.Unstructured{}
		staleEF.SetGroupVersionKind(tenantreconcile.GVKEnvoyFilter)
		staleEF.SetName(tenantreconcile.UsageLogsEnvoyFilterName("redteam"))
		staleEF.SetNamespace(usageLogsTestGatewayNS)

		cl := fake.NewClientBuilder().WithScheme(s).WithObjects(cfg, tenant, staleEF).Build()
		r := newUsageLogsReconciler(t, s, cl, func(r *TenantReconciler) {
			r.UsageLogsManifestPath = testUsageLogsManifestPath(t)
			r.GatewayNamespace = usageLogsTestGatewayNS
			r.GatewayName = usageLogsTestDefaultGatewayName
		})

		warning, err := r.ensureUsageLogsEnvoyFilter(context.Background(), ctrl.Log, tenant,
			tenantreconcile.PlatformContext{
				GatewayRef: maasv1alpha1.TenantGatewayRef{
					Name:      "redteam-gateway",
					Namespace: "redteam-ingress",
				},
			}, cfg)
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(warning).To(BeEmpty())

		ef := &unstructured.Unstructured{}
		ef.SetGroupVersionKind(tenantreconcile.GVKEnvoyFilter)
		g.Expect(cl.Get(context.Background(), client.ObjectKey{
			Name:      tenantreconcile.UsageLogsEnvoyFilterName("redteam"),
			Namespace: "redteam-ingress",
		}, ef)).To(Succeed())
		err = cl.Get(context.Background(), client.ObjectKey{
			Name:      tenantreconcile.UsageLogsEnvoyFilterName("redteam"),
			Namespace: usageLogsTestGatewayNS,
		}, ef)
		g.Expect(apierrors.IsNotFound(err)).To(BeTrue(),
			"the stale usage-log filter must be removed from the configured default gateway namespace")
	})

	t.Run("enabled creates per-tenant filter for named tenant", func(t *testing.T) {
		g := NewWithT(t)
		s := tenantTestScheme(t)

		cfg := usageLogsConfig(true)
		tenant := usageLogsTenantConfig("ai-tenant-redteam", "redteam", usageLogsTestAITenantNS)

		cl := fake.NewClientBuilder().WithScheme(s).WithObjects(cfg, tenant).Build()
		r := newUsageLogsReconciler(t, s, cl, func(r *TenantReconciler) {
			r.UsageLogsManifestPath = testUsageLogsManifestPath(t)
		})

		warning, err := r.ensureUsageLogsEnvoyFilter(context.Background(), ctrl.Log, tenant, tenantreconcile.PlatformContext{
			GatewayRef: maasv1alpha1.TenantGatewayRef{Name: "redteam", Namespace: usageLogsTestGatewayNS},
		}, cfg)
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(warning).To(BeEmpty())

		ef := &unstructured.Unstructured{}
		ef.SetGroupVersionKind(tenantreconcile.GVKEnvoyFilter)
		g.Expect(cl.Get(context.Background(), client.ObjectKey{Name: tenantreconcile.UsageLogsEnvoyFilterName("redteam"), Namespace: usageLogsTestGatewayNS}, ef)).
			To(Succeed())

		// service.namespace is injected by the patcher (the manifest only has service.name).
		namespace, err := usageLogsServiceNamespace(ef)
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(namespace).To(Equal("ai-tenant-redteam"))
		tenantName, err := usageLogsResourceAttribute(ef, "tenant_name")
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(tenantName).To(Equal("redteam"))
		anchors, err := usageLogsWasmPluginAnchors(ef)
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(anchors).To(ContainElement(
			"extensions.istio.io/wasmplugin/openshift-ingress.kuadrant-redteam"))
		g.Expect(anchors).NotTo(ContainElement(
			"extensions.istio.io/wasmplugin/openshift-ingress.kuadrant-maas-default-gateway"))
		allAnchors, err := usageLogsSubFilterAnchors(ef)
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(allAnchors).To(ContainElement("envoy.filters.http.wasm"),
			"patching the WasmPlugin anchor must preserve the fixed Envoy Wasm anchor")
		_, err = usageLogsAttribute(ef, "subscription_namespace")
		g.Expect(err).To(HaveOccurred())
	})

	t.Run("applies over existing filter when usageLogging is false", func(t *testing.T) {
		g := NewWithT(t)
		s := tenantTestScheme(t)

		cfg := usageLogsConfig(false)
		tenant := usageLogsTenantConfig(usageLogsTestDefaultTenant, tenantreconcile.DefaultAITenantName, usageLogsTestAITenantNS)
		existingEF := &unstructured.Unstructured{}
		existingEF.SetGroupVersionKind(tenantreconcile.GVKEnvoyFilter)
		existingEF.SetName(tenantreconcile.UsageLogsEnvoyFilterName(""))
		existingEF.SetNamespace(usageLogsTestGatewayNS)

		cl := fake.NewClientBuilder().WithScheme(s).WithObjects(cfg, tenant, existingEF).Build()
		r := newUsageLogsReconciler(t, s, cl, func(r *TenantReconciler) {
			r.UsageLogsManifestPath = testUsageLogsManifestPath(t)
		})

		warning, err := r.ensureUsageLogsEnvoyFilter(context.Background(), ctrl.Log, tenant, defaultUsageLogsPlatformContext(), cfg)
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(warning).To(BeEmpty())

		ef := &unstructured.Unstructured{}
		ef.SetGroupVersionKind(tenantreconcile.GVKEnvoyFilter)
		g.Expect(cl.Get(context.Background(), client.ObjectKey{Name: tenantreconcile.UsageLogsEnvoyFilterName(""), Namespace: usageLogsTestGatewayNS}, ef)).
			To(Succeed())
		expectUsageLogsEnvoyFilterOwnedByConfig(g, ef, cfg)
	})

	t.Run("returns warning when manifest not found", func(t *testing.T) {
		g := NewWithT(t)
		s := tenantTestScheme(t)

		cfg := usageLogsConfig(true)
		tenant := usageLogsTenantConfig(usageLogsTestDefaultTenant, tenantreconcile.DefaultAITenantName, usageLogsTestAITenantNS)

		cl := fake.NewClientBuilder().WithScheme(s).WithObjects(cfg, tenant).Build()
		r := newUsageLogsReconciler(t, s, cl, func(r *TenantReconciler) {
			r.UsageLogsManifestPath = "/nonexistent"
		})

		warning, err := r.ensureUsageLogsEnvoyFilter(context.Background(), ctrl.Log, tenant, defaultUsageLogsPlatformContext(), cfg)
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(warning).To(Equal("Usage-logs EnvoyFilter not deployed: manifest or CRD not available"))
		expectUsageLogsCondition(g, tenant, metav1.ConditionFalse, "UsageLogsNotDeployed")

		ef := &unstructured.Unstructured{}
		ef.SetGroupVersionKind(tenantreconcile.GVKEnvoyFilter)
		err = cl.Get(context.Background(), client.ObjectKey{Name: tenantreconcile.UsageLogsEnvoyFilterName(""), Namespace: usageLogsTestGatewayNS}, ef)
		g.Expect(apierrors.IsNotFound(err)).To(BeTrue())
	})
}

func TestTenantEnsureUsageLogsEnvoyFilter_CaptureUser(t *testing.T) {
	inspectCaptureUser := func(ef *unstructured.Unstructured) (hasUserIDAttr, hasUsernameRule bool) {
		identityWithUsername := 0
		patches, _, _ := unstructured.NestedSlice(ef.Object, "spec", "configPatches")
		for _, p := range patches {
			patch, ok := p.(map[string]any)
			if !ok {
				continue
			}
			switch patch["applyTo"] {
			case "NETWORK_FILTER":
				patchVal, _ := patch["patch"].(map[string]any)
				value, _ := patchVal["value"].(map[string]any)
				typedConfig, _ := value["typed_config"].(map[string]any)
				accessLogs, _ := typedConfig["access_log"].([]any)
				for _, al := range accessLogs {
					alMap, _ := al.(map[string]any)
					alTC, _ := alMap["typed_config"].(map[string]any)
					attrs, _ := alTC["attributes"].(map[string]any)
					values, _ := attrs["values"].([]any)
					for _, v := range values {
						entry, _ := v.(map[string]any)
						if entry["key"] == "user_id" {
							hasUserIDAttr = true
						}
					}
				}
			case "HTTP_FILTER":
				name, _, _ := unstructured.NestedString(patch, "patch", "value", "name")
				if name != "envoy.filters.http.header_to_metadata.identity" {
					continue
				}
				rules, _, _ := unstructured.NestedSlice(patch, "patch", "value", "typed_config", "request_rules")
				for _, r := range rules {
					rule, ok := r.(map[string]any)
					if !ok {
						continue
					}
					if rule["header"] == "X-MaaS-Username" {
						identityWithUsername++
						break
					}
				}
			}
		}
		return hasUserIDAttr, identityWithUsername > 0
	}
	findUserIDAttr := func(ef *unstructured.Unstructured) bool {
		hasUserIDAttr, hasUsernameRule := inspectCaptureUser(ef)
		return hasUserIDAttr && hasUsernameRule
	}

	t.Run("captureUser false omits user_id from filter", func(t *testing.T) {
		g := NewWithT(t)
		s := tenantTestScheme(t)

		cfg := usageLogsConfig(true)
		tenant := usageLogsTenantConfig(usageLogsTestDefaultTenant, tenantreconcile.DefaultAITenantName, usageLogsTestAITenantNS)
		// logs.captureUser omitted → defaults to false

		cl := fake.NewClientBuilder().WithScheme(s).WithObjects(cfg, tenant).Build()
		r := newUsageLogsReconciler(t, s, cl, func(r *TenantReconciler) {
			r.UsageLogsManifestPath = testUsageLogsManifestPath(t)
		})

		_, err := r.ensureUsageLogsEnvoyFilter(context.Background(), ctrl.Log, tenant, defaultUsageLogsPlatformContext(), cfg)
		g.Expect(err).NotTo(HaveOccurred())

		ef := &unstructured.Unstructured{}
		ef.SetGroupVersionKind(tenantreconcile.GVKEnvoyFilter)
		g.Expect(cl.Get(context.Background(), client.ObjectKey{Name: tenantreconcile.UsageLogsEnvoyFilterName(""), Namespace: usageLogsTestGatewayNS}, ef)).To(Succeed())
		hasUserIDAttr, hasUsernameRule := inspectCaptureUser(ef)
		g.Expect(hasUserIDAttr).To(BeFalse(), "user_id attribute should be absent when logs.captureUser is false")
		g.Expect(hasUsernameRule).To(BeFalse(), "X-MaaS-Username request_rule should be absent when logs.captureUser is false")
	})

	t.Run("metrics captureUser true does not enable log user_id", func(t *testing.T) {
		g := NewWithT(t)
		s := tenantTestScheme(t)

		cfg := usageLogsConfig(true)
		tenant := usageLogsTenantConfig(usageLogsTestDefaultTenant, tenantreconcile.DefaultAITenantName, usageLogsTestAITenantNS)
		tenant.Spec.Telemetry = &maasv1alpha1.TenantTelemetryConfig{
			Enabled: ptr.To(true),
			Metrics: &maasv1alpha1.TenantMetricsConfig{
				CaptureUser: ptr.To(true),
			},
		}

		cl := fake.NewClientBuilder().WithScheme(s).WithObjects(cfg, tenant).Build()
		r := newUsageLogsReconciler(t, s, cl, func(r *TenantReconciler) {
			r.UsageLogsManifestPath = testUsageLogsManifestPath(t)
		})

		_, err := r.ensureUsageLogsEnvoyFilter(context.Background(), ctrl.Log, tenant, defaultUsageLogsPlatformContext(), cfg)
		g.Expect(err).NotTo(HaveOccurred())

		ef := &unstructured.Unstructured{}
		ef.SetGroupVersionKind(tenantreconcile.GVKEnvoyFilter)
		g.Expect(cl.Get(context.Background(), client.ObjectKey{Name: tenantreconcile.UsageLogsEnvoyFilterName(""), Namespace: usageLogsTestGatewayNS}, ef)).To(Succeed())
		hasUserIDAttr, hasUsernameRule := inspectCaptureUser(ef)
		g.Expect(hasUserIDAttr).To(BeFalse(), "metrics.captureUser must not inject a user_id attribute into usage logs")
		g.Expect(hasUsernameRule).To(BeFalse(), "metrics.captureUser must not inject an X-MaaS-Username request_rule into usage logs")
	})

	t.Run("logs captureUser true includes user_id in filter", func(t *testing.T) {
		g := NewWithT(t)
		s := tenantTestScheme(t)

		cfg := usageLogsConfig(true)
		tenant := usageLogsTenantConfig(usageLogsTestDefaultTenant, tenantreconcile.DefaultAITenantName, usageLogsTestAITenantNS)
		tenant.Spec.Telemetry = &maasv1alpha1.TenantTelemetryConfig{
			Enabled: ptr.To(true),
			Logs: &maasv1alpha1.TenantLogsConfig{
				CaptureUser: ptr.To(true),
			},
		}

		cl := fake.NewClientBuilder().WithScheme(s).WithObjects(cfg, tenant).Build()
		r := newUsageLogsReconciler(t, s, cl, func(r *TenantReconciler) {
			r.UsageLogsManifestPath = testUsageLogsManifestPath(t)
		})

		_, err := r.ensureUsageLogsEnvoyFilter(context.Background(), ctrl.Log, tenant, defaultUsageLogsPlatformContext(), cfg)
		g.Expect(err).NotTo(HaveOccurred())

		ef := &unstructured.Unstructured{}
		ef.SetGroupVersionKind(tenantreconcile.GVKEnvoyFilter)
		g.Expect(cl.Get(context.Background(), client.ObjectKey{Name: tenantreconcile.UsageLogsEnvoyFilterName(""), Namespace: usageLogsTestGatewayNS}, ef)).To(Succeed())
		g.Expect(findUserIDAttr(ef)).To(BeTrue(), "user_id attribute and X-MaaS-Username request_rule should be present when logs.captureUser is true")
	})
}

func TestTenantEnsureUsageLogsEnvoyFilter_CaptureOrganization(t *testing.T) {
	inspectCaptureOrganization := func(ef *unstructured.Unstructured) (hasOrgAttr, hasOrgRule bool) {
		identityWithOrg := 0
		patches, _, _ := unstructured.NestedSlice(ef.Object, "spec", "configPatches")
		for _, p := range patches {
			patch, ok := p.(map[string]any)
			if !ok {
				continue
			}
			switch patch["applyTo"] {
			case "NETWORK_FILTER":
				patchVal, _ := patch["patch"].(map[string]any)
				value, _ := patchVal["value"].(map[string]any)
				typedConfig, _ := value["typed_config"].(map[string]any)
				accessLogs, _ := typedConfig["access_log"].([]any)
				for _, al := range accessLogs {
					alMap, _ := al.(map[string]any)
					alTC, _ := alMap["typed_config"].(map[string]any)
					attrs, _ := alTC["attributes"].(map[string]any)
					values, _ := attrs["values"].([]any)
					for _, v := range values {
						entry, _ := v.(map[string]any)
						if entry["key"] == "organization_id" {
							hasOrgAttr = true
						}
					}
				}
			case "HTTP_FILTER":
				name, _, _ := unstructured.NestedString(patch, "patch", "value", "name")
				if name != "envoy.filters.http.header_to_metadata.identity" {
					continue
				}
				rules, _, _ := unstructured.NestedSlice(patch, "patch", "value", "typed_config", "request_rules")
				for _, item := range rules {
					rule, ok := item.(map[string]any)
					if !ok {
						continue
					}
					if rule["header"] == "X-MaaS-Organization-Id" {
						identityWithOrg++
						break
					}
				}
			}
		}
		return hasOrgAttr, identityWithOrg > 0
	}
	hasCostCenter := func(ef *unstructured.Unstructured) (hasAttr, hasRule bool) {
		identityWithCost := 0
		patches, _, _ := unstructured.NestedSlice(ef.Object, "spec", "configPatches")
		for _, p := range patches {
			patch, ok := p.(map[string]any)
			if !ok {
				continue
			}
			switch patch["applyTo"] {
			case "NETWORK_FILTER":
				patchVal, _ := patch["patch"].(map[string]any)
				value, _ := patchVal["value"].(map[string]any)
				typedConfig, _ := value["typed_config"].(map[string]any)
				accessLogs, _ := typedConfig["access_log"].([]any)
				for _, al := range accessLogs {
					alMap, _ := al.(map[string]any)
					alTC, _ := alMap["typed_config"].(map[string]any)
					attrs, _ := alTC["attributes"].(map[string]any)
					values, _ := attrs["values"].([]any)
					for _, v := range values {
						entry, _ := v.(map[string]any)
						if entry["key"] == "cost_center" {
							hasAttr = true
						}
					}
				}
			case "HTTP_FILTER":
				name, _, _ := unstructured.NestedString(patch, "patch", "value", "name")
				if name != "envoy.filters.http.header_to_metadata.identity" {
					continue
				}
				rules, _, _ := unstructured.NestedSlice(patch, "patch", "value", "typed_config", "request_rules")
				for _, item := range rules {
					rule, ok := item.(map[string]any)
					if !ok {
						continue
					}
					if rule["header"] == "X-MaaS-Cost-Center" {
						identityWithCost++
						break
					}
				}
			}
		}
		return hasAttr, identityWithCost > 0
	}

	applyFilter := func(t *testing.T, tenant *maasv1alpha1.MaasTenantConfig) *unstructured.Unstructured {
		t.Helper()
		g := NewWithT(t)
		s := tenantTestScheme(t)
		cfg := usageLogsConfig(true)
		cl := fake.NewClientBuilder().WithScheme(s).WithObjects(cfg, tenant).Build()
		r := newUsageLogsReconciler(t, s, cl, func(r *TenantReconciler) {
			r.UsageLogsManifestPath = testUsageLogsManifestPath(t)
		})
		_, err := r.ensureUsageLogsEnvoyFilter(context.Background(), ctrl.Log, tenant, defaultUsageLogsPlatformContext(), cfg)
		g.Expect(err).NotTo(HaveOccurred())
		ef := &unstructured.Unstructured{}
		ef.SetGroupVersionKind(tenantreconcile.GVKEnvoyFilter)
		g.Expect(cl.Get(context.Background(), client.ObjectKey{Name: tenantreconcile.UsageLogsEnvoyFilterName(""), Namespace: usageLogsTestGatewayNS}, ef)).To(Succeed())
		return ef
	}

	t.Run("default includes organization_id in filter", func(t *testing.T) {
		g := NewWithT(t)
		tenant := usageLogsTenantConfig(usageLogsTestDefaultTenant, tenantreconcile.DefaultAITenantName, usageLogsTestAITenantNS)
		ef := applyFilter(t, tenant)
		hasOrgAttr, hasOrgRule := inspectCaptureOrganization(ef)
		g.Expect(hasOrgAttr).To(BeTrue(), "organization_id attribute should be present when logs.captureOrganization is unset")
		g.Expect(hasOrgRule).To(BeTrue(), "X-MaaS-Organization-Id request_rule should be present when logs.captureOrganization is unset")
		hasCostAttr, hasCostRule := hasCostCenter(ef)
		g.Expect(hasCostAttr).To(BeTrue(), "cost_center is not gated by captureOrganization")
		g.Expect(hasCostRule).To(BeTrue(), "X-MaaS-Cost-Center request_rule is not gated by captureOrganization")

		patches, _, _ := unstructured.NestedSlice(ef.Object, "spec", "configPatches")
		foundCEL := false
		for _, p := range patches {
			patch, ok := p.(map[string]any)
			if !ok || patch["applyTo"] != "NETWORK_FILTER" {
				continue
			}
			patchVal, _ := patch["patch"].(map[string]any)
			value, _ := patchVal["value"].(map[string]any)
			typedConfig, _ := value["typed_config"].(map[string]any)
			accessLogs, _ := typedConfig["access_log"].([]any)
			for _, al := range accessLogs {
				alMap, _ := al.(map[string]any)
				alTC, _ := alMap["typed_config"].(map[string]any)
				attrs, _ := alTC["attributes"].(map[string]any)
				values, _ := attrs["values"].([]any)
				for _, v := range values {
					entry, _ := v.(map[string]any)
					if entry["key"] != "organization_id" {
						continue
					}
					val, _ := entry["value"].(map[string]any)
					cel, _ := val["string_value"].(string)
					g.Expect(cel).To(HavePrefix("%CEL("))
					g.Expect(cel).To(HaveSuffix(")%"))
					g.Expect(cel).To(ContainSubstring(`["organization_id"]`))
					g.Expect(cel).To(ContainSubstring("response.code == 429"))
					g.Expect(cel).To(ContainSubstring(`request.headers["x-maas-organization-id"]`))
					foundCEL = true
				}
			}
		}
		g.Expect(foundCEL).To(BeTrue())
	})

	t.Run("logs captureOrganization false omits organization_id from filter", func(t *testing.T) {
		g := NewWithT(t)
		tenant := usageLogsTenantConfig(usageLogsTestDefaultTenant, tenantreconcile.DefaultAITenantName, usageLogsTestAITenantNS)
		tenant.Spec.Telemetry = &maasv1alpha1.TenantTelemetryConfig{
			Logs: &maasv1alpha1.TenantLogsConfig{
				CaptureOrganization: ptr.To(false),
			},
		}
		ef := applyFilter(t, tenant)
		hasOrgAttr, hasOrgRule := inspectCaptureOrganization(ef)
		g.Expect(hasOrgAttr).To(BeFalse(), "organization_id attribute should be absent when logs.captureOrganization is false")
		g.Expect(hasOrgRule).To(BeFalse(), "X-MaaS-Organization-Id request_rule should be absent when logs.captureOrganization is false")
		hasCostAttr, hasCostRule := hasCostCenter(ef)
		g.Expect(hasCostAttr).To(BeTrue(), "cost_center is not gated by captureOrganization")
		g.Expect(hasCostRule).To(BeTrue(), "X-MaaS-Cost-Center request_rule is not gated by captureOrganization")
	})

	t.Run("metrics captureOrganization false does not disable log organization_id", func(t *testing.T) {
		g := NewWithT(t)
		tenant := usageLogsTenantConfig(usageLogsTestDefaultTenant, tenantreconcile.DefaultAITenantName, usageLogsTestAITenantNS)
		tenant.Spec.Telemetry = &maasv1alpha1.TenantTelemetryConfig{
			Metrics: &maasv1alpha1.TenantMetricsConfig{
				CaptureOrganization: ptr.To(false),
			},
		}
		ef := applyFilter(t, tenant)
		hasOrgAttr, hasOrgRule := inspectCaptureOrganization(ef)
		g.Expect(hasOrgAttr).To(BeTrue(), "metrics.captureOrganization must not gate organization_id on usage logs")
		g.Expect(hasOrgRule).To(BeTrue(), "metrics.captureOrganization must not gate X-MaaS-Organization-Id on usage logs")
	})
}

func TestTenantCleanup_RemovesUsageLogsEnvoyFilter(t *testing.T) {
	g := NewWithT(t)
	s := tenantTestScheme(t)
	ctx := context.Background()

	tenant := usageLogsTenantConfig("ai-tenant-team-ef-delete", "team-ef-delete", tenantreconcile.DefaultAITenantNamespace)
	existingEF := &unstructured.Unstructured{}
	existingEF.SetGroupVersionKind(tenantreconcile.GVKEnvoyFilter)
	existingEF.SetName(tenantreconcile.UsageLogsEnvoyFilterName("team-ef-delete"))
	existingEF.SetNamespace("team-gateway-ns")

	cl := fake.NewClientBuilder().WithScheme(s).WithObjects(tenant, existingEF).Build()
	r := &TenantReconciler{
		Client:           cl,
		Scheme:           s,
		AppNamespace:     "opendatahub",
		GatewayNamespace: usageLogsTestGatewayNS,
	}

	g.Expect(r.cleanupTenantResources(ctx, ctrl.Log, tenant)).To(Succeed())

	ef := &unstructured.Unstructured{}
	ef.SetGroupVersionKind(tenantreconcile.GVKEnvoyFilter)
	err := cl.Get(ctx, client.ObjectKey{
		Name:      tenantreconcile.UsageLogsEnvoyFilterName("team-ef-delete"),
		Namespace: "team-gateway-ns",
	}, ef)
	g.Expect(apierrors.IsNotFound(err)).To(BeTrue())
}

func TestEnsureUsageLogsEnvoyFilterDeletesWhenTelemetryDisabled(t *testing.T) {
	g := NewWithT(t)
	s := tenantTestScheme(t)

	cfg := usageLogsConfig(false)
	tenant := usageLogsTenantConfig(usageLogsTestDefaultTenant, tenantreconcile.DefaultAITenantName, usageLogsTestAITenantNS)
	tenant.Spec.Telemetry = &maasv1alpha1.TenantTelemetryConfig{Enabled: ptr.To(false)}
	existingEF := &unstructured.Unstructured{}
	existingEF.SetGroupVersionKind(tenantreconcile.GVKEnvoyFilter)
	existingEF.SetName(tenantreconcile.UsageLogsEnvoyFilterName(""))
	existingEF.SetNamespace(usageLogsTestGatewayNS)

	cl := fake.NewClientBuilder().WithScheme(s).WithObjects(cfg, tenant, existingEF).Build()
	r := newUsageLogsReconciler(t, s, cl, func(r *TenantReconciler) {
		r.MonitoringNamespace = ""
	})

	warning, err := r.ensureUsageLogsEnvoyFilter(context.Background(), ctrl.Log, tenant, defaultUsageLogsPlatformContext(), cfg)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(warning).To(BeEmpty())
	expectUsageLogsCondition(g, tenant, metav1.ConditionFalse, "TelemetryDisabled")

	got := &unstructured.Unstructured{}
	got.SetGroupVersionKind(tenantreconcile.GVKEnvoyFilter)
	err = cl.Get(context.Background(), client.ObjectKey{Name: tenantreconcile.UsageLogsEnvoyFilterName(""), Namespace: usageLogsTestGatewayNS}, got)
	g.Expect(apierrors.IsNotFound(err)).To(BeTrue())
}

func TestTenantReconcile_ConfigChangeEnqueuesAllMaasTenantConfigs(t *testing.T) {
	g := NewWithT(t)
	s := tenantTestScheme(t)
	ctx := context.Background()

	cfg := usageLogsConfig(true)
	defaultTenant := usageLogsTenantConfig(usageLogsTestDefaultTenant, tenantreconcile.DefaultAITenantName, tenantreconcile.DefaultAITenantNamespace)
	otherTenant := usageLogsTenantConfig("ai-tenant-beta", "beta", tenantreconcile.DefaultAITenantNamespace)

	cl := fake.NewClientBuilder().
		WithScheme(s).
		WithObjects(cfg, defaultTenant, otherTenant).
		Build()
	r := &TenantReconciler{
		Client:                          cl,
		Scheme:                          s,
		TenantNamespace:                 usageLogsTestDefaultTenant,
		TenantNamespaceDiscoveryEnabled: true,
	}

	requests := r.mapConfigToMaasTenantConfigs(ctx, cfg)
	g.Expect(requests).To(ConsistOf(
		reconcile.Request{NamespacedName: types.NamespacedName{Name: maasv1alpha1.MaasTenantConfigInstanceName, Namespace: usageLogsTestDefaultTenant}},
		reconcile.Request{NamespacedName: types.NamespacedName{Name: maasv1alpha1.MaasTenantConfigInstanceName, Namespace: "ai-tenant-beta"}},
	))
}
