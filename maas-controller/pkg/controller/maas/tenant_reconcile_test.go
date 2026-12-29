//nolint:testpackage
package maas

import (
	"context"
	"errors"
	"maps"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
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
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	gatewayapiv1 "sigs.k8s.io/gateway-api/apis/v1"

	maasv1alpha1 "github.com/opendatahub-io/models-as-a-service/maas-controller/api/maas/v1alpha1"
	"github.com/opendatahub-io/models-as-a-service/maas-controller/pkg/platform/tenantreconcile"

	. "github.com/onsi/gomega"
)

var (
	testTenantGatewayName      = "maas-default-gateway"
	testTenantGatewayNamespace = "openshift-ingress"
)

func tenantTestScheme(t *testing.T) *runtime.Scheme {
	t.Helper()
	s := runtime.NewScheme()
	utilruntime.Must(clientgoscheme.AddToScheme(s))
	utilruntime.Must(maasv1alpha1.AddToScheme(s))
	return s
}

func tenantTestNamespace(name string) client.Object {
	return &corev1.Namespace{
		ObjectMeta: metav1.ObjectMeta{
			Name: name,
		},
	}
}

func tenantTestUnstructured(gvk schema.GroupVersionKind, namespace, name string) *unstructured.Unstructured {
	obj := &unstructured.Unstructured{}
	obj.SetGroupVersionKind(gvk)
	obj.SetNamespace(namespace)
	obj.SetName(name)
	return obj
}

func TestTenantReconcile_DeletionIsNoOp(t *testing.T) {
	g := NewWithT(t)
	s := tenantTestScheme(t)

	const testNS = "models-as-a-service"
	now := metav1.NewTime(time.Now())
	tenant := &maasv1alpha1.MaasTenantConfig{
		ObjectMeta: metav1.ObjectMeta{
			Name:              maasv1alpha1.MaasTenantConfigInstanceName,
			Namespace:         testNS,
			UID:               types.UID("tenant-uid"),
			DeletionTimestamp: &now,
			Finalizers:        []string{"example.com/hold"},
		},
	}

	cl := fake.NewClientBuilder().
		WithScheme(s).
		WithStatusSubresource(&maasv1alpha1.MaasTenantConfig{}).
		WithObjects(tenant).
		Build()

	r := &TenantReconciler{
		Client:           cl,
		Scheme:           s,
		AppNamespace:     testNS,
		GatewayName:      testTenantGatewayName,
		GatewayNamespace: testTenantGatewayNamespace,
	}

	req := ctrl.Request{NamespacedName: types.NamespacedName{Name: tenant.Name, Namespace: testNS}}
	res, err := r.Reconcile(context.Background(), req)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(res).To(Equal(ctrl.Result{}))

	var updated maasv1alpha1.MaasTenantConfig
	g.Expect(cl.Get(context.Background(), client.ObjectKey{Name: tenant.Name, Namespace: testNS}, &updated)).To(Succeed())
	g.Expect(updated.Finalizers).To(ContainElement("example.com/hold"), "Tenant reconciler does not mutate finalizers on delete")
}

func TestTenantReconcile_NonSingletonNameIsNoOp(t *testing.T) {
	g := NewWithT(t)
	s := tenantTestScheme(t)

	const testNS = "models-as-a-service"
	tenant := &maasv1alpha1.MaasTenantConfig{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "not-default-tenant",
			Namespace: testNS,
		},
	}

	cl := fake.NewClientBuilder().
		WithScheme(s).
		WithStatusSubresource(&maasv1alpha1.MaasTenantConfig{}).
		WithObjects(tenant).
		Build()

	r := &TenantReconciler{
		Client:           cl,
		Scheme:           s,
		AppNamespace:     testNS,
		GatewayName:      testTenantGatewayName,
		GatewayNamespace: testTenantGatewayNamespace,
	}

	res, err := r.Reconcile(context.Background(), ctrl.Request{
		NamespacedName: types.NamespacedName{Name: "not-default-tenant", Namespace: testNS},
	})
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(res).To(Equal(ctrl.Result{}))

	var updated maasv1alpha1.MaasTenantConfig
	g.Expect(cl.Get(context.Background(), client.ObjectKey{Name: "not-default-tenant", Namespace: testNS}, &updated)).To(Succeed())
	g.Expect(updated.Finalizers).To(BeEmpty(), "non-singleton should not get a finalizer")
}

func TestTenantReconcile_DefaultTenantDoesNotAddCleanupFinalizer(t *testing.T) {
	g := NewWithT(t)
	s := tenantTestScheme(t)

	const testNS = "models-as-a-service"
	tenant := &maasv1alpha1.MaasTenantConfig{
		ObjectMeta: metav1.ObjectMeta{
			Name:      maasv1alpha1.MaasTenantConfigInstanceName,
			Namespace: testNS,
		},
	}

	cl := fake.NewClientBuilder().
		WithScheme(s).
		WithStatusSubresource(&maasv1alpha1.MaasTenantConfig{}).
		WithObjects(tenant, tenantTestNamespace(testNS)).
		Build()

	r := &TenantReconciler{
		Client:           cl,
		Scheme:           s,
		AppNamespace:     testNS,
		GatewayName:      testTenantGatewayName,
		GatewayNamespace: testTenantGatewayNamespace,
	}

	res, err := r.Reconcile(context.Background(), ctrl.Request{
		NamespacedName: types.NamespacedName{Name: maasv1alpha1.MaasTenantConfigInstanceName, Namespace: testNS},
	})
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(res.RequeueAfter).To(Equal(10 * time.Second))

	var updated maasv1alpha1.MaasTenantConfig
	g.Expect(cl.Get(context.Background(), client.ObjectKey{Name: maasv1alpha1.MaasTenantConfigInstanceName, Namespace: testNS}, &updated)).To(Succeed())
	g.Expect(updated.Finalizers).To(BeEmpty(), "default-tenant teardown is Config-driven; no tenant-cleanup finalizer")
}

func TestTenantReconcile_AITenantManagedDefaultAddsCleanupFinalizer(t *testing.T) {
	g := NewWithT(t)
	s := tenantTestScheme(t)

	const testNS = "models-as-a-service"
	tenant := &maasv1alpha1.MaasTenantConfig{
		ObjectMeta: metav1.ObjectMeta{
			Name:      maasv1alpha1.MaasTenantConfigInstanceName,
			Namespace: testNS,
			Labels: map[string]string{
				tenantreconcile.LabelManagedByAITenant: "true",
				tenantreconcile.LabelTenantName:        tenantreconcile.DefaultAITenantName,
				tenantreconcile.LabelTenantNamespace:   testNS,
			},
		},
	}

	cl := fake.NewClientBuilder().
		WithScheme(s).
		WithStatusSubresource(&maasv1alpha1.MaasTenantConfig{}).
		WithObjects(tenant, tenantTestNamespace(testNS)).
		Build()

	r := &TenantReconciler{
		Client:           cl,
		Scheme:           s,
		AppNamespace:     testNS,
		GatewayName:      testTenantGatewayName,
		GatewayNamespace: testTenantGatewayNamespace,
	}

	res, err := r.Reconcile(context.Background(), ctrl.Request{
		NamespacedName: types.NamespacedName{Name: maasv1alpha1.MaasTenantConfigInstanceName, Namespace: testNS},
	})
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(res.RequeueAfter).To(Equal(10 * time.Second))

	var updated maasv1alpha1.MaasTenantConfig
	g.Expect(cl.Get(context.Background(), client.ObjectKey{Name: maasv1alpha1.MaasTenantConfigInstanceName, Namespace: testNS}, &updated)).To(Succeed())
	g.Expect(updated.Finalizers).To(ContainElement(tenantFinalizer))
}

func TestTenantReconcile_DefaultTenantStripsLegacyCleanupFinalizer(t *testing.T) {
	g := NewWithT(t)
	s := tenantTestScheme(t)

	const testNS = "models-as-a-service"
	tenant := &maasv1alpha1.MaasTenantConfig{
		ObjectMeta: metav1.ObjectMeta{
			Name:       maasv1alpha1.MaasTenantConfigInstanceName,
			Namespace:  testNS,
			Finalizers: []string{"maas.opendatahub.io/tenant-cleanup"},
		},
	}

	cl := fake.NewClientBuilder().
		WithScheme(s).
		WithStatusSubresource(&maasv1alpha1.MaasTenantConfig{}).
		WithObjects(tenant, tenantTestNamespace(testNS)).
		Build()

	r := &TenantReconciler{
		Client:           cl,
		Scheme:           s,
		AppNamespace:     testNS,
		GatewayName:      testTenantGatewayName,
		GatewayNamespace: testTenantGatewayNamespace,
	}

	_, err := r.Reconcile(context.Background(), ctrl.Request{
		NamespacedName: types.NamespacedName{Name: maasv1alpha1.MaasTenantConfigInstanceName, Namespace: testNS},
	})
	g.Expect(err).NotTo(HaveOccurred())

	var updated maasv1alpha1.MaasTenantConfig
	g.Expect(cl.Get(context.Background(), client.ObjectKey{Name: maasv1alpha1.MaasTenantConfigInstanceName, Namespace: testNS}, &updated)).To(Succeed())
	g.Expect(updated.Finalizers).To(BeEmpty())
}

func TestTenantReconcile_AITenantManagedAddsCleanupFinalizer(t *testing.T) {
	g := NewWithT(t)
	s := tenantTestScheme(t)

	const testNS = "ai-tenant-redteam"
	tenant := &maasv1alpha1.MaasTenantConfig{
		ObjectMeta: metav1.ObjectMeta{
			Name:      maasv1alpha1.MaasTenantConfigInstanceName,
			Namespace: testNS,
			Labels: map[string]string{
				tenantreconcile.LabelManagedByAITenant: "true",
				tenantreconcile.LabelTenantName:        "redteam",
			},
		},
	}

	cl := fake.NewClientBuilder().
		WithScheme(s).
		WithStatusSubresource(&maasv1alpha1.MaasTenantConfig{}).
		WithObjects(tenant, tenantTestNamespace(testNS)).
		Build()

	r := &TenantReconciler{
		Client:                          cl,
		Scheme:                          s,
		AppNamespace:                    "opendatahub",
		TenantNamespace:                 "models-as-a-service",
		TenantNamespaceDiscoveryEnabled: true,
		GatewayName:                     testTenantGatewayName,
		GatewayNamespace:                testTenantGatewayNamespace,
	}

	_, err := r.Reconcile(context.Background(), ctrl.Request{
		NamespacedName: types.NamespacedName{Name: maasv1alpha1.MaasTenantConfigInstanceName, Namespace: testNS},
	})
	g.Expect(err).NotTo(HaveOccurred())

	var updated maasv1alpha1.MaasTenantConfig
	g.Expect(cl.Get(context.Background(), client.ObjectKey{Name: maasv1alpha1.MaasTenantConfigInstanceName, Namespace: testNS}, &updated)).To(Succeed())
	g.Expect(updated.Finalizers).To(ContainElement("maas.opendatahub.io/tenant-cleanup"))
}

func TestTenantReconcile_AITenantManagedDefaultDeletionCleansPlatformResources(t *testing.T) {
	g := NewWithT(t)
	s := tenantTestScheme(t)
	ctx := context.Background()
	now := metav1.NewTime(time.Now())

	const tenantNS = "models-as-a-service"
	const appNS = "odh-ai-gateway-infra"
	const gatewayNS = "openshift-ingress"

	tenant := &maasv1alpha1.MaasTenantConfig{
		ObjectMeta: metav1.ObjectMeta{
			Name:              maasv1alpha1.MaasTenantConfigInstanceName,
			Namespace:         tenantNS,
			DeletionTimestamp: &now,
			Finalizers:        []string{tenantFinalizer},
			Labels: map[string]string{
				tenantreconcile.LabelManagedByAITenant: "true",
				tenantreconcile.LabelTenantName:        tenantreconcile.DefaultAITenantName,
				tenantreconcile.LabelTenantNamespace:   tenantNS,
			},
		},
	}

	resources := []client.Object{
		tenant,
		tenantTestUnstructured(tenantreconcile.GVKDeployment, appNS, tenantreconcile.MaaSAPIDeploymentName("")),
		tenantTestUnstructured(tenantreconcile.GVKService, appNS, tenantreconcile.MaaSAPIServiceName("")),
		tenantTestUnstructured(tenantreconcile.GVKHTTPRoute, appNS, tenantreconcile.MaaSAPIRouteName("")),
		tenantTestUnstructured(tenantreconcile.GVKCronJob, appNS, tenantreconcile.MaaSAPIKeyCleanupCronJobName("")),
		tenantTestUnstructured(tenantreconcile.GVKTokenRateLimitPolicy, gatewayNS, tenantreconcile.GatewayTokenRateLimitDefaultDenyPolicyName("")),
		tenantTestUnstructured(tenantreconcile.GVKDestinationRule, gatewayNS, tenantreconcile.GatewayDestinationRuleName("")),
	}

	cl := fake.NewClientBuilder().
		WithScheme(s).
		WithStatusSubresource(&maasv1alpha1.MaasTenantConfig{}).
		WithObjects(resources...).
		Build()

	r := &TenantReconciler{
		Client:           cl,
		Scheme:           s,
		AppNamespace:     appNS,
		TenantNamespace:  tenantNS,
		GatewayName:      testTenantGatewayName,
		GatewayNamespace: gatewayNS,
	}

	res, err := r.Reconcile(ctx, ctrl.Request{
		NamespacedName: types.NamespacedName{Name: maasv1alpha1.MaasTenantConfigInstanceName, Namespace: tenantNS},
	})
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(res).To(Equal(ctrl.Result{}))

	for _, obj := range resources[1:] {
		err := cl.Get(ctx, client.ObjectKeyFromObject(obj), obj)
		g.Expect(apierrors.IsNotFound(err)).To(BeTrue(), "expected %s %s/%s to be deleted", obj.GetObjectKind().GroupVersionKind().Kind, obj.GetNamespace(), obj.GetName())
	}

	var updated maasv1alpha1.MaasTenantConfig
	err = cl.Get(ctx, client.ObjectKey{Name: maasv1alpha1.MaasTenantConfigInstanceName, Namespace: tenantNS}, &updated)
	if err == nil {
		g.Expect(updated.Finalizers).NotTo(ContainElement(tenantFinalizer))
	} else {
		g.Expect(apierrors.IsNotFound(err)).To(BeTrue())
	}
}

func TestTenantReconcile_AITenantManagedDefaultDeletionWaitsForMaaSCRFinalizers(t *testing.T) {
	g := NewWithT(t)
	s := tenantTestScheme(t)
	ctx := context.Background()
	now := metav1.NewTime(time.Now())

	const tenantNS = "models-as-a-service"
	tenant := &maasv1alpha1.MaasTenantConfig{
		ObjectMeta: metav1.ObjectMeta{
			Name:              maasv1alpha1.MaasTenantConfigInstanceName,
			Namespace:         tenantNS,
			DeletionTimestamp: &now,
			Finalizers:        []string{tenantFinalizer},
			Labels: map[string]string{
				tenantreconcile.LabelManagedByAITenant: "true",
				tenantreconcile.LabelTenantName:        tenantreconcile.DefaultAITenantName,
				tenantreconcile.LabelTenantNamespace:   tenantNS,
			},
		},
	}
	subscription := &maasv1alpha1.MaaSSubscription{
		ObjectMeta: metav1.ObjectMeta{
			Name:       "default-subscription",
			Namespace:  tenantNS,
			Finalizers: []string{maasSubscriptionFinalizer},
		},
	}
	policy := &maasv1alpha1.MaaSAuthPolicy{
		ObjectMeta: metav1.ObjectMeta{
			Name:       "default-auth-policy",
			Namespace:  tenantNS,
			Finalizers: []string{maasAuthPolicyFinalizer},
		},
	}
	deployment := tenantTestUnstructured(
		tenantreconcile.GVKDeployment,
		"odh-ai-gateway-infra",
		tenantreconcile.MaaSAPIDeploymentName(""),
	)

	cl := fake.NewClientBuilder().
		WithScheme(s).
		WithStatusSubresource(&maasv1alpha1.MaasTenantConfig{}).
		WithObjects(tenant, subscription, policy, deployment).
		Build()
	r := &TenantReconciler{
		Client:           cl,
		Scheme:           s,
		AppNamespace:     "odh-ai-gateway-infra",
		TenantNamespace:  tenantNS,
		GatewayName:      testTenantGatewayName,
		GatewayNamespace: testTenantGatewayNamespace,
	}
	key := types.NamespacedName{Name: tenant.Name, Namespace: tenant.Namespace}

	res, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: key})
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(res.RequeueAfter).To(Equal(5 * time.Second))

	var deletingSubscription maasv1alpha1.MaaSSubscription
	g.Expect(cl.Get(ctx, client.ObjectKeyFromObject(subscription), &deletingSubscription)).To(Succeed())
	g.Expect(deletingSubscription.DeletionTimestamp.IsZero()).To(BeFalse())
	var deletingPolicy maasv1alpha1.MaaSAuthPolicy
	g.Expect(cl.Get(ctx, client.ObjectKeyFromObject(policy), &deletingPolicy)).To(Succeed())
	g.Expect(deletingPolicy.DeletionTimestamp.IsZero()).To(BeFalse())
	var deletingTenant maasv1alpha1.MaasTenantConfig
	g.Expect(cl.Get(ctx, key, &deletingTenant)).To(Succeed())
	g.Expect(deletingTenant.Finalizers).To(ContainElement(tenantFinalizer))
	g.Expect(cl.Get(ctx, client.ObjectKeyFromObject(deployment), deployment)).To(Succeed())

	deletingSubscription.Finalizers = nil
	g.Expect(cl.Update(ctx, &deletingSubscription)).To(Succeed())
	deletingPolicy.Finalizers = nil
	g.Expect(cl.Update(ctx, &deletingPolicy)).To(Succeed())

	res, err = r.Reconcile(ctx, ctrl.Request{NamespacedName: key})
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(res).To(Equal(ctrl.Result{}))
	g.Expect(apierrors.IsNotFound(cl.Get(ctx, client.ObjectKeyFromObject(deployment), deployment))).To(BeTrue())
	err = cl.Get(ctx, key, &deletingTenant)
	if err == nil {
		g.Expect(deletingTenant.Finalizers).NotTo(ContainElement(tenantFinalizer))
	} else {
		g.Expect(apierrors.IsNotFound(err)).To(BeTrue())
	}
}

func TestTenantReconcile_ManagementStateRemovedWaitsForConfigTeardown(t *testing.T) {
	g := NewWithT(t)
	s := tenantTestScheme(t)

	const testNS = "models-as-a-service"
	ct := &maasv1alpha1.Config{
		ObjectMeta: metav1.ObjectMeta{
			Name: maasv1alpha1.ConfigInstanceName,
			UID:  types.UID("ct-uid"),
		},
	}
	tenant := &maasv1alpha1.MaasTenantConfig{
		ObjectMeta: metav1.ObjectMeta{
			Name:      maasv1alpha1.MaasTenantConfigInstanceName,
			Namespace: testNS,
			Annotations: map[string]string{
				managementStateAnnotation: managementStateRemoved,
			},
		},
	}

	cl := fake.NewClientBuilder().
		WithScheme(s).
		WithStatusSubresource(&maasv1alpha1.MaasTenantConfig{}).
		WithObjects(tenant, ct, tenantTestNamespace(testNS)).
		Build()

	r := &TenantReconciler{
		Client:           cl,
		Scheme:           s,
		AppNamespace:     testNS,
		GatewayName:      testTenantGatewayName,
		GatewayNamespace: testTenantGatewayNamespace,
	}

	res, err := r.Reconcile(context.Background(), ctrl.Request{
		NamespacedName: types.NamespacedName{Name: maasv1alpha1.MaasTenantConfigInstanceName, Namespace: testNS},
	})
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(res.RequeueAfter).To(Equal(10 * time.Second))

	var ctAfter maasv1alpha1.Config
	g.Expect(cl.Get(context.Background(), client.ObjectKey{Name: maasv1alpha1.ConfigInstanceName}, &ctAfter)).To(Succeed())

	var updated maasv1alpha1.MaasTenantConfig
	g.Expect(cl.Get(context.Background(), client.ObjectKey{Name: maasv1alpha1.MaasTenantConfigInstanceName, Namespace: testNS}, &updated)).To(Succeed())

	readyCond := apimeta.FindStatusCondition(updated.Status.Conditions, tenantreconcile.ReadyConditionType)
	g.Expect(readyCond).NotTo(BeNil())
	g.Expect(readyCond.Status).To(Equal(metav1.ConditionFalse))
	g.Expect(readyCond.Reason).To(Equal("WaitingForRemovedTeardown"))
}

func TestTenantReconcile_ManagementStateRemoved_ConfigTerminatingPatchesStatus(t *testing.T) {
	g := NewWithT(t)
	s := tenantTestScheme(t)

	const testNS = "models-as-a-service"
	now := metav1.NewTime(time.Now())
	ct := &maasv1alpha1.Config{
		ObjectMeta: metav1.ObjectMeta{
			Name:              maasv1alpha1.ConfigInstanceName,
			UID:               types.UID("ct-uid"),
			DeletionTimestamp: &now,
			Finalizers:        []string{"test/finalizer"},
		},
	}
	tenant := &maasv1alpha1.MaasTenantConfig{
		ObjectMeta: metav1.ObjectMeta{
			Name:      maasv1alpha1.MaasTenantConfigInstanceName,
			Namespace: testNS,
			Annotations: map[string]string{
				managementStateAnnotation: managementStateRemoved,
			},
		},
	}

	cl := fake.NewClientBuilder().
		WithScheme(s).
		WithStatusSubresource(&maasv1alpha1.MaasTenantConfig{}).
		WithObjects(tenant, ct, tenantTestNamespace(testNS)).
		Build()

	r := &TenantReconciler{
		Client:           cl,
		Scheme:           s,
		AppNamespace:     testNS,
		GatewayName:      testTenantGatewayName,
		GatewayNamespace: testTenantGatewayNamespace,
	}

	res, err := r.Reconcile(context.Background(), ctrl.Request{
		NamespacedName: types.NamespacedName{Name: maasv1alpha1.MaasTenantConfigInstanceName, Namespace: testNS},
	})
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(res.RequeueAfter).To(Equal(10 * time.Second))

	var updated maasv1alpha1.MaasTenantConfig
	g.Expect(cl.Get(context.Background(), client.ObjectKey{Name: maasv1alpha1.MaasTenantConfigInstanceName, Namespace: testNS}, &updated)).To(Succeed())
	readyCond := apimeta.FindStatusCondition(updated.Status.Conditions, tenantreconcile.ReadyConditionType)
	g.Expect(readyCond).NotTo(BeNil())
	g.Expect(readyCond.Reason).To(Equal("ConfigTerminating"))
}

func TestTenantReconcile_ManagementStateUnmanagedSetsIdle(t *testing.T) {
	g := NewWithT(t)
	s := tenantTestScheme(t)

	const testNS = "models-as-a-service"
	tenant := &maasv1alpha1.MaasTenantConfig{
		ObjectMeta: metav1.ObjectMeta{
			Name:      maasv1alpha1.MaasTenantConfigInstanceName,
			Namespace: testNS,
			Annotations: map[string]string{
				managementStateAnnotation: managementStateUnmanaged,
			},
		},
	}

	cl := fake.NewClientBuilder().
		WithScheme(s).
		WithStatusSubresource(&maasv1alpha1.MaasTenantConfig{}).
		WithObjects(tenant, tenantTestNamespace(testNS)).
		Build()

	r := &TenantReconciler{
		Client:           cl,
		Scheme:           s,
		AppNamespace:     testNS,
		GatewayName:      testTenantGatewayName,
		GatewayNamespace: testTenantGatewayNamespace,
	}

	res, err := r.Reconcile(context.Background(), ctrl.Request{
		NamespacedName: types.NamespacedName{Name: maasv1alpha1.MaasTenantConfigInstanceName, Namespace: testNS},
	})
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(res).To(Equal(ctrl.Result{}))

	var updated maasv1alpha1.MaasTenantConfig
	g.Expect(cl.Get(context.Background(), client.ObjectKey{Name: maasv1alpha1.MaasTenantConfigInstanceName, Namespace: testNS}, &updated)).To(Succeed())
	readyCond := apimeta.FindStatusCondition(updated.Status.Conditions, tenantreconcile.ReadyConditionType)
	g.Expect(readyCond).NotTo(BeNil())
	g.Expect(readyCond.Reason).To(Equal("ManagementStateIdle"))
}

func TestTenantReconcile_UnexpectedManagementStateSetsFailedPhase(t *testing.T) {
	g := NewWithT(t)
	s := tenantTestScheme(t)

	const testNS = "models-as-a-service"
	tenant := &maasv1alpha1.MaasTenantConfig{
		ObjectMeta: metav1.ObjectMeta{
			Name:      maasv1alpha1.MaasTenantConfigInstanceName,
			Namespace: testNS,
			Annotations: map[string]string{
				managementStateAnnotation: "InvalidState",
			},
		},
	}

	cl := fake.NewClientBuilder().
		WithScheme(s).
		WithStatusSubresource(&maasv1alpha1.MaasTenantConfig{}).
		WithObjects(tenant, tenantTestNamespace(testNS)).
		Build()

	r := &TenantReconciler{
		Client:           cl,
		Scheme:           s,
		AppNamespace:     testNS,
		GatewayName:      testTenantGatewayName,
		GatewayNamespace: testTenantGatewayNamespace,
	}

	res, err := r.Reconcile(context.Background(), ctrl.Request{
		NamespacedName: types.NamespacedName{Name: maasv1alpha1.MaasTenantConfigInstanceName, Namespace: testNS},
	})
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(res.RequeueAfter).To(Equal(30 * time.Second))

	var updated maasv1alpha1.MaasTenantConfig
	g.Expect(cl.Get(context.Background(), client.ObjectKey{Name: maasv1alpha1.MaasTenantConfigInstanceName, Namespace: testNS}, &updated)).To(Succeed())
	g.Expect(updated.Status.Phase).To(Equal("Failed"))
	g.Expect(updated.Status.InfraNamespace).To(Equal(testNS), "infraNamespace should be set even on error paths")
	readyCond := apimeta.FindStatusCondition(updated.Status.Conditions, tenantreconcile.ReadyConditionType)
	g.Expect(readyCond).NotTo(BeNil())
	g.Expect(readyCond.Reason).To(Equal("UnexpectedManagementState"))
}

func TestTenantReconcile_StopsOnStatusWriteError(t *testing.T) {
	for _, tt := range []struct {
		name       string
		state      string
		wantReason string
	}{
		{"invalid management state", "InvalidState", "UnexpectedManagementState"},
		{"missing AuthConfig CRD", managementStateManaged, "DependenciesNotAvailable"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			g := NewWithT(t)
			s := tenantTestScheme(t)
			utilruntime.Must(gatewayapiv1.Install(s))

			tenant := &maasv1alpha1.MaasTenantConfig{ObjectMeta: metav1.ObjectMeta{
				Name:        maasv1alpha1.MaasTenantConfigInstanceName,
				Namespace:   "models-as-a-service",
				Annotations: map[string]string{managementStateAnnotation: tt.state},
			}}
			config := &maasv1alpha1.Config{ObjectMeta: metav1.ObjectMeta{Name: maasv1alpha1.ConfigInstanceName, UID: "ct-uid"}}
			gateway := &gatewayapiv1.Gateway{ObjectMeta: metav1.ObjectMeta{Name: testTenantGatewayName, Namespace: testTenantGatewayNamespace}}

			writeErr := errors.New("tenant status update failed")
			var reasons []string
			cl := fake.NewClientBuilder().WithScheme(s).
				WithObjects(tenant, config, gateway).
				WithStatusSubresource(tenant).
				WithInterceptorFuncs(interceptor.Funcs{
					SubResourceUpdate: func(ctx context.Context, c client.Client, sub string, obj client.Object, opts ...client.SubResourceUpdateOption) error {
						attempt, ok := obj.(*maasv1alpha1.MaasTenantConfig)
						g.Expect(ok).To(BeTrue())
						ready := apimeta.FindStatusCondition(attempt.Status.Conditions, tenantreconcile.ReadyConditionType)
						g.Expect(ready).NotTo(BeNil())
						reasons = append(reasons, ready.Reason)
						if len(reasons) == 1 {
							g.Expect(ready.Status).To(Equal(metav1.ConditionFalse))
							return writeErr
						}
						return c.SubResource(sub).Update(ctx, obj, opts...)
					},
				}).Build()
			r := &TenantReconciler{
				Client: cl, Scheme: s, AppNamespace: tenant.Namespace, ManifestPath: t.TempDir(),
				GatewayName: gateway.Name, GatewayNamespace: gateway.Namespace,
			}

			res, err := r.Reconcile(t.Context(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(tenant)})
			g.Expect(reasons).To(Equal([]string{tt.wantReason}))
			g.Expect(err).To(MatchError(writeErr))
			g.Expect(res).To(BeZero())
		})
	}
}

func TestTenantReconcile_ConfigMissingSkipsPlatform(t *testing.T) {
	g := NewWithT(t)
	s := tenantTestScheme(t)

	const testNS = "models-as-a-service"
	tenant := &maasv1alpha1.MaasTenantConfig{
		ObjectMeta: metav1.ObjectMeta{
			Name:      maasv1alpha1.MaasTenantConfigInstanceName,
			Namespace: testNS,
		},
	}

	cl := fake.NewClientBuilder().
		WithScheme(s).
		WithStatusSubresource(&maasv1alpha1.MaasTenantConfig{}).
		WithObjects(tenant, tenantTestNamespace(testNS)).
		Build()

	r := &TenantReconciler{
		Client:           cl,
		Scheme:           s,
		AppNamespace:     testNS,
		GatewayName:      testTenantGatewayName,
		GatewayNamespace: testTenantGatewayNamespace,
	}

	res, err := r.Reconcile(context.Background(), ctrl.Request{
		NamespacedName: types.NamespacedName{Name: maasv1alpha1.MaasTenantConfigInstanceName, Namespace: testNS},
	})
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(res.RequeueAfter).To(Equal(10 * time.Second))

	var updated maasv1alpha1.MaasTenantConfig
	g.Expect(cl.Get(context.Background(), client.ObjectKey{Name: tenant.Name, Namespace: testNS}, &updated)).To(Succeed())
	ready := apimeta.FindStatusCondition(updated.Status.Conditions, tenantreconcile.ReadyConditionType)
	g.Expect(ready).NotTo(BeNil())
	g.Expect(ready.Reason).To(Equal("ConfigMissing"))
	g.Expect(updated.Status.InfraNamespace).To(Equal(testNS))
}

func TestTenantReconcile_InfraNamespaceSetInStatus(t *testing.T) {
	g := NewWithT(t)
	s := tenantTestScheme(t)

	const tenantNS = "models-as-a-service"
	const infraNS = "odh-ai-gateway-infra"
	tenant := &maasv1alpha1.MaasTenantConfig{
		ObjectMeta: metav1.ObjectMeta{
			Name:      maasv1alpha1.MaasTenantConfigInstanceName,
			Namespace: tenantNS,
		},
	}

	cl := fake.NewClientBuilder().
		WithScheme(s).
		WithStatusSubresource(&maasv1alpha1.MaasTenantConfig{}).
		WithObjects(tenant, tenantTestNamespace(tenantNS)).
		Build()

	r := &TenantReconciler{
		Client:           cl,
		Scheme:           s,
		AppNamespace:     infraNS,
		GatewayName:      testTenantGatewayName,
		GatewayNamespace: testTenantGatewayNamespace,
	}

	_, err := r.Reconcile(context.Background(), ctrl.Request{
		NamespacedName: types.NamespacedName{Name: maasv1alpha1.MaasTenantConfigInstanceName, Namespace: tenantNS},
	})
	g.Expect(err).NotTo(HaveOccurred())

	var updated maasv1alpha1.MaasTenantConfig
	g.Expect(cl.Get(context.Background(), client.ObjectKey{Name: maasv1alpha1.MaasTenantConfigInstanceName, Namespace: tenantNS}, &updated)).To(Succeed())
	g.Expect(updated.Status.InfraNamespace).To(Equal(infraNS), "status.infraNamespace should reflect the separated infrastructure namespace")
}

func TestTenantReconcile_ConfigEmptyUIDPatchesWaitingForConfigUID(t *testing.T) {
	g := NewWithT(t)
	s := tenantTestScheme(t)

	const testNS = "models-as-a-service"
	tenant := &maasv1alpha1.MaasTenantConfig{
		ObjectMeta: metav1.ObjectMeta{
			Name:      maasv1alpha1.MaasTenantConfigInstanceName,
			Namespace: testNS,
		},
	}
	ct := &maasv1alpha1.Config{
		ObjectMeta: metav1.ObjectMeta{
			Name: maasv1alpha1.ConfigInstanceName,
			UID:  "",
		},
	}

	cl := fake.NewClientBuilder().
		WithScheme(s).
		WithStatusSubresource(&maasv1alpha1.MaasTenantConfig{}).
		WithObjects(tenant, ct, tenantTestNamespace(testNS)).
		Build()

	r := &TenantReconciler{
		Client:           cl,
		Scheme:           s,
		AppNamespace:     testNS,
		GatewayName:      testTenantGatewayName,
		GatewayNamespace: testTenantGatewayNamespace,
	}

	res, err := r.Reconcile(context.Background(), ctrl.Request{
		NamespacedName: types.NamespacedName{Name: maasv1alpha1.MaasTenantConfigInstanceName, Namespace: testNS},
	})
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(res.RequeueAfter).To(Equal(5 * time.Second))

	var updated maasv1alpha1.MaasTenantConfig
	g.Expect(cl.Get(context.Background(), client.ObjectKey{Name: tenant.Name, Namespace: testNS}, &updated)).To(Succeed())
	ready := apimeta.FindStatusCondition(updated.Status.Conditions, tenantreconcile.ReadyConditionType)
	g.Expect(ready).NotTo(BeNil())
	g.Expect(ready.Reason).To(Equal("WaitingForConfigUID"))
}

func TestTenantReconcile_ConfigTerminatingSkipsPlatform(t *testing.T) {
	g := NewWithT(t)
	s := tenantTestScheme(t)

	const testNS = "models-as-a-service"
	now := metav1.NewTime(time.Now())
	tenant := &maasv1alpha1.MaasTenantConfig{
		ObjectMeta: metav1.ObjectMeta{
			Name:      maasv1alpha1.MaasTenantConfigInstanceName,
			Namespace: testNS,
		},
	}
	ct := &maasv1alpha1.Config{
		ObjectMeta: metav1.ObjectMeta{
			Name:              maasv1alpha1.ConfigInstanceName,
			UID:               types.UID("ct-uid"),
			DeletionTimestamp: &now,
			Finalizers:        []string{"test-finalizer"},
		},
	}

	cl := fake.NewClientBuilder().
		WithScheme(s).
		WithStatusSubresource(&maasv1alpha1.MaasTenantConfig{}).
		WithObjects(tenant, ct, tenantTestNamespace(testNS)).
		Build()

	r := &TenantReconciler{
		Client:           cl,
		Scheme:           s,
		AppNamespace:     testNS,
		GatewayName:      testTenantGatewayName,
		GatewayNamespace: testTenantGatewayNamespace,
	}

	res, err := r.Reconcile(context.Background(), ctrl.Request{
		NamespacedName: types.NamespacedName{Name: maasv1alpha1.MaasTenantConfigInstanceName, Namespace: testNS},
	})
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(res.RequeueAfter).To(Equal(10 * time.Second))

	var updated maasv1alpha1.MaasTenantConfig
	g.Expect(cl.Get(context.Background(), client.ObjectKey{Name: tenant.Name, Namespace: testNS}, &updated)).To(Succeed())
	ready := apimeta.FindStatusCondition(updated.Status.Conditions, tenantreconcile.ReadyConditionType)
	g.Expect(ready).NotTo(BeNil())
	g.Expect(ready.Reason).To(Equal("ConfigTerminating"))
}

func TestTenantReconcile_AppNamespaceUsesConfiguredAppNamespace(t *testing.T) {
	g := NewWithT(t)
	r := &TenantReconciler{AppNamespace: "opendatahub"}
	g.Expect(r.appNamespaceForTenant()).To(Equal("opendatahub"))
}

func TestTenantReconcile_AppNamespaceReturnsRHOAINamespace(t *testing.T) {
	g := NewWithT(t)
	r := &TenantReconciler{AppNamespace: "redhat-ods-applications"}
	g.Expect(r.appNamespaceForTenant()).To(Equal("redhat-ods-applications"))
}

func TestTenantReconcile_NotFoundIsNoOp(t *testing.T) {
	g := NewWithT(t)
	s := tenantTestScheme(t)

	cl := fake.NewClientBuilder().
		WithScheme(s).
		Build()

	r := &TenantReconciler{
		Client:           cl,
		Scheme:           s,
		AppNamespace:     "models-as-a-service",
		GatewayName:      testTenantGatewayName,
		GatewayNamespace: testTenantGatewayNamespace,
	}

	res, err := r.Reconcile(context.Background(), ctrl.Request{
		NamespacedName: types.NamespacedName{Name: maasv1alpha1.MaasTenantConfigInstanceName, Namespace: "models-as-a-service"},
	})
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(res).To(Equal(ctrl.Result{}))
}

func TestTenantReconcile_TeardownRequestedSkipsReconciliation(t *testing.T) {
	g := NewWithT(t)
	s := tenantTestScheme(t)

	const controllerNS = "opendatahub"
	const tenantNS = "models-as-a-service"

	dep := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "maas-controller",
			Namespace: controllerNS,
			Annotations: map[string]string{
				TeardownRequestedAnnotation: "true",
			},
		},
		Spec: appsv1.DeploymentSpec{
			Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"app": "maas-controller"}},
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{"app": "maas-controller"}},
				Spec:       corev1.PodSpec{Containers: []corev1.Container{{Name: "manager", Image: "test"}}},
			},
		},
	}

	tenant := &maasv1alpha1.MaasTenantConfig{
		ObjectMeta: metav1.ObjectMeta{
			Name:      maasv1alpha1.MaasTenantConfigInstanceName,
			Namespace: tenantNS,
		},
	}

	cl := fake.NewClientBuilder().
		WithScheme(s).
		WithStatusSubresource(&maasv1alpha1.MaasTenantConfig{}).
		WithObjects(dep, tenant).
		Build()

	r := &TenantReconciler{
		Client:              cl,
		Scheme:              s,
		ControllerNamespace: controllerNS,
		TenantNamespace:     tenantNS,
		AppNamespace:        tenantNS,
		GatewayName:         testTenantGatewayName,
		GatewayNamespace:    testTenantGatewayNamespace,
	}

	res, err := r.Reconcile(context.Background(), ctrl.Request{
		NamespacedName: types.NamespacedName{Name: tenant.Name, Namespace: tenantNS},
	})
	g.Expect(err).NotTo(HaveOccurred(), "should return immediately without error during teardown")
	g.Expect(res).To(Equal(ctrl.Result{}), "should return empty result (no requeue)")

	var updated maasv1alpha1.MaasTenantConfig
	g.Expect(cl.Get(context.Background(), client.ObjectKey{Name: tenant.Name, Namespace: tenantNS}, &updated)).To(Succeed())
	g.Expect(updated.Status.Conditions).To(BeEmpty(), "should not set any status conditions during teardown")
}

func TestTenantReconcile_TeardownRequestedStillHandlesDeletion(t *testing.T) {
	g := NewWithT(t)
	s := tenantTestScheme(t)

	const controllerNS = "opendatahub"
	const tenantNS = "models-as-a-service"
	now := metav1.NewTime(time.Now())

	dep := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "maas-controller",
			Namespace: controllerNS,
			Annotations: map[string]string{
				TeardownRequestedAnnotation: "true",
			},
		},
		Spec: appsv1.DeploymentSpec{
			Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"app": "maas-controller"}},
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{"app": "maas-controller"}},
				Spec:       corev1.PodSpec{Containers: []corev1.Container{{Name: "manager", Image: "test"}}},
			},
		},
	}

	tenant := &maasv1alpha1.MaasTenantConfig{
		ObjectMeta: metav1.ObjectMeta{
			Name:              maasv1alpha1.MaasTenantConfigInstanceName,
			Namespace:         tenantNS,
			DeletionTimestamp: &now,
			Finalizers:        []string{tenantFinalizer},
		},
	}

	cl := fake.NewClientBuilder().
		WithScheme(s).
		WithStatusSubresource(&maasv1alpha1.MaasTenantConfig{}).
		WithObjects(dep, tenant).
		Build()

	r := &TenantReconciler{
		Client:              cl,
		Scheme:              s,
		ControllerNamespace: controllerNS,
		TenantNamespace:     tenantNS,
		AppNamespace:        tenantNS,
		GatewayName:         testTenantGatewayName,
		GatewayNamespace:    testTenantGatewayNamespace,
	}

	res, err := r.Reconcile(context.Background(), ctrl.Request{
		NamespacedName: types.NamespacedName{Name: tenant.Name, Namespace: tenantNS},
	})
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(res).To(Equal(ctrl.Result{}))

	var updated maasv1alpha1.MaasTenantConfig
	err = cl.Get(context.Background(), client.ObjectKey{Name: tenant.Name, Namespace: tenantNS}, &updated)
	if apierrors.IsNotFound(err) {
		return
	}
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(updated.Finalizers).NotTo(ContainElement(tenantFinalizer), "deletion cleanup should run during teardown")
}

func TestTenantReconcile_DeletionDefersCleanupWhileAITenantRevocationPending(t *testing.T) {
	g := NewWithT(t)
	s := tenantTestScheme(t)
	ctx := context.Background()
	now := metav1.NewTime(time.Now())

	const tenantNS = "models-as-a-service"
	const appNS = "odh-ai-gateway-infra"

	// MaasTenantConfig owned by an AITenant that is deleting but has not
	// finished API-key revocation yet (finalizer present, no APIKeysRevoked condition).
	tenant := &maasv1alpha1.MaasTenantConfig{
		ObjectMeta: metav1.ObjectMeta{
			Name:              maasv1alpha1.MaasTenantConfigInstanceName,
			Namespace:         tenantNS,
			DeletionTimestamp: &now,
			Finalizers:        []string{tenantFinalizer},
			Labels: map[string]string{
				tenantreconcile.LabelManagedByAITenant: "true",
				tenantreconcile.LabelTenantName:        tenantreconcile.DefaultAITenantName,
				tenantreconcile.LabelTenantNamespace:   tenantNS,
			},
			Annotations: map[string]string{
				tenantreconcile.AnnotationAITenantName:      tenantreconcile.DefaultAITenantName,
				tenantreconcile.AnnotationAITenantNamespace: tenantreconcile.DefaultAITenantNamespace,
			},
		},
	}
	aitenant := &maasv1alpha1.AITenant{
		ObjectMeta: metav1.ObjectMeta{
			Name:              tenantreconcile.DefaultAITenantName,
			Namespace:         tenantreconcile.DefaultAITenantNamespace,
			DeletionTimestamp: &now,
			Finalizers:        []string{"maas.opendatahub.io/aitenant-cleanup"},
		},
	}
	maasAPIDep := tenantTestUnstructured(tenantreconcile.GVKDeployment, appNS, tenantreconcile.MaaSAPIDeploymentName(""))
	maasAPISvc := tenantTestUnstructured(tenantreconcile.GVKService, appNS, tenantreconcile.MaaSAPIServiceName(""))

	cl := fake.NewClientBuilder().
		WithScheme(s).
		WithStatusSubresource(&maasv1alpha1.MaasTenantConfig{}, &maasv1alpha1.AITenant{}).
		WithObjects(tenant, aitenant, maasAPIDep, maasAPISvc).
		Build()

	r := &TenantReconciler{
		Client:           cl,
		Scheme:           s,
		AppNamespace:     appNS,
		TenantNamespace:  tenantNS,
		GatewayName:      testTenantGatewayName,
		GatewayNamespace: testTenantGatewayNamespace,
	}

	res, err := r.Reconcile(ctx, ctrl.Request{
		NamespacedName: types.NamespacedName{Name: maasv1alpha1.MaasTenantConfigInstanceName, Namespace: tenantNS},
	})
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(res.RequeueAfter).To(Equal(10*time.Second), "should requeue while waiting for AITenant revocation")

	// maas-api resources must still exist — cleanup was deferred.
	g.Expect(cl.Get(ctx, client.ObjectKeyFromObject(maasAPIDep), maasAPIDep)).To(Succeed(),
		"maas-api Deployment must survive while AITenant revocation is pending")
	g.Expect(cl.Get(ctx, client.ObjectKeyFromObject(maasAPISvc), maasAPISvc)).To(Succeed(),
		"maas-api Service must survive while AITenant revocation is pending")
	// Finalizer must still be present.
	var updated maasv1alpha1.MaasTenantConfig
	g.Expect(cl.Get(ctx, client.ObjectKey{Name: maasv1alpha1.MaasTenantConfigInstanceName, Namespace: tenantNS}, &updated)).To(Succeed())
	g.Expect(updated.Finalizers).To(ContainElement(tenantFinalizer))
}

func TestTenantReconcile_DeletionProceedsAfterAITenantRevocationComplete(t *testing.T) {
	g := NewWithT(t)
	s := tenantTestScheme(t)
	ctx := context.Background()
	now := metav1.NewTime(time.Now())

	const tenantNS = "models-as-a-service"
	const appNS = "odh-ai-gateway-infra"

	tenant := &maasv1alpha1.MaasTenantConfig{
		ObjectMeta: metav1.ObjectMeta{
			Name:              maasv1alpha1.MaasTenantConfigInstanceName,
			Namespace:         tenantNS,
			DeletionTimestamp: &now,
			Finalizers:        []string{tenantFinalizer},
			Labels: map[string]string{
				tenantreconcile.LabelManagedByAITenant: "true",
				tenantreconcile.LabelTenantName:        tenantreconcile.DefaultAITenantName,
				tenantreconcile.LabelTenantNamespace:   tenantNS,
			},
			Annotations: map[string]string{
				tenantreconcile.AnnotationAITenantName:      tenantreconcile.DefaultAITenantName,
				tenantreconcile.AnnotationAITenantNamespace: tenantreconcile.DefaultAITenantNamespace,
			},
		},
	}
	// AITenant is deleting but revocation IS complete (annotation set).
	aitenant := &maasv1alpha1.AITenant{
		ObjectMeta: metav1.ObjectMeta{
			Name:              tenantreconcile.DefaultAITenantName,
			Namespace:         tenantreconcile.DefaultAITenantNamespace,
			DeletionTimestamp: &now,
			Finalizers:        []string{"maas.opendatahub.io/aitenant-cleanup"},
			Annotations: map[string]string{
				"maas.opendatahub.io/api-keys-revoked": "true",
			},
		},
	}
	maasAPIDep := tenantTestUnstructured(tenantreconcile.GVKDeployment, appNS, tenantreconcile.MaaSAPIDeploymentName(""))
	maasAPISvc := tenantTestUnstructured(tenantreconcile.GVKService, appNS, tenantreconcile.MaaSAPIServiceName(""))

	cl := fake.NewClientBuilder().
		WithScheme(s).
		WithStatusSubresource(&maasv1alpha1.MaasTenantConfig{}, &maasv1alpha1.AITenant{}).
		WithObjects(tenant, aitenant, maasAPIDep, maasAPISvc).
		Build()

	r := &TenantReconciler{
		Client:           cl,
		Scheme:           s,
		AppNamespace:     appNS,
		TenantNamespace:  tenantNS,
		GatewayName:      testTenantGatewayName,
		GatewayNamespace: testTenantGatewayNamespace,
	}

	res, err := r.Reconcile(ctx, ctrl.Request{
		NamespacedName: types.NamespacedName{Name: maasv1alpha1.MaasTenantConfigInstanceName, Namespace: tenantNS},
	})
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(res).To(Equal(ctrl.Result{}))

	// maas-api resources should be cleaned up now.
	err = cl.Get(ctx, client.ObjectKeyFromObject(maasAPIDep), maasAPIDep)
	g.Expect(apierrors.IsNotFound(err)).To(BeTrue(), "maas-api Deployment should be deleted after revocation completes")
}

func TestTenantReconcile_InvalidTenantIdentifierFailsAfterDeletionCheck(t *testing.T) {
	g := NewWithT(t)
	s := tenantTestScheme(t)

	const tenantNS = "broken-tenant-ns"

	tenant := &maasv1alpha1.MaasTenantConfig{
		ObjectMeta: metav1.ObjectMeta{
			Name:      maasv1alpha1.MaasTenantConfigInstanceName,
			Namespace: tenantNS,
			Labels: map[string]string{
				tenantreconcile.LabelManagedByAITenant: "true",
			},
		},
	}

	cl := fake.NewClientBuilder().
		WithScheme(s).
		WithStatusSubresource(&maasv1alpha1.MaasTenantConfig{}).
		WithObjects(tenant).
		Build()

	r := &TenantReconciler{
		Client:                          cl,
		Scheme:                          s,
		TenantNamespace:                 "models-as-a-service",
		TenantNamespaceDiscoveryEnabled: true,
		GatewayName:                     testTenantGatewayName,
		GatewayNamespace:                testTenantGatewayNamespace,
	}

	_, err := r.Reconcile(context.Background(), ctrl.Request{
		NamespacedName: types.NamespacedName{Name: tenant.Name, Namespace: tenantNS},
	})
	g.Expect(err).To(MatchError(ContainSubstring("tenant-name is missing")))
}

func TestAggregateWarningsAndSetDegraded(t *testing.T) {
	tests := []struct {
		name             string
		prereqWarnings   []string
		replicaWarnings  []string
		kuadrantWarning  string
		usageLogsWarning string
		wantReason       string
		wantStatus       metav1.ConditionStatus
		wantMessage      string
	}{
		{
			name:            "no warnings",
			prereqWarnings:  nil,
			replicaWarnings: nil,
			wantReason:      "NoWarnings",
			wantStatus:      metav1.ConditionFalse,
			wantMessage:     "",
		},
		{
			name:            "single prerequisite warning",
			prereqWarnings:  []string{"DSCI monitoring stack not available"},
			replicaWarnings: nil,
			wantReason:      "PrerequisitesWarning",
			wantStatus:      metav1.ConditionTrue,
			wantMessage:     "DSCI monitoring stack not available",
		},
		{
			name:            "multiple prerequisite warnings",
			prereqWarnings:  []string{"DSCI monitoring stack not available", "Perses not available"},
			replicaWarnings: nil,
			wantReason:      "PrerequisitesWarning",
			wantStatus:      metav1.ConditionTrue,
			wantMessage:     "DSCI monitoring stack not available; Perses not available",
		},
		{
			name:            "single replica warning",
			prereqWarnings:  nil,
			replicaWarnings: []string{"invalid replica annotation on maas-api"},
			wantReason:      "InvalidReplicaAnnotation",
			wantStatus:      metav1.ConditionTrue,
			wantMessage:     "invalid replica annotation on maas-api",
		},
		{
			name:            "multiple replica warnings",
			prereqWarnings:  nil,
			replicaWarnings: []string{"invalid replica annotation on maas-api", "invalid replica annotation on payload-processing"},
			wantReason:      "InvalidReplicaAnnotation",
			wantStatus:      metav1.ConditionTrue,
			wantMessage:     "invalid replica annotation on maas-api; invalid replica annotation on payload-processing",
		},
		{
			name:            "both prerequisite and replica warnings",
			prereqWarnings:  []string{"DSCI monitoring stack not available"},
			replicaWarnings: []string{"invalid replica annotation on maas-api"},
			wantReason:      "MultipleWarnings",
			wantStatus:      metav1.ConditionTrue,
			wantMessage:     "DSCI monitoring stack not available; invalid replica annotation on maas-api",
		},
		{
			name:            "multiple of both types",
			prereqWarnings:  []string{"DSCI monitoring stack not available", "Perses not available"},
			replicaWarnings: []string{"invalid replica annotation on maas-api", "invalid replica annotation on payload-processing"},
			wantReason:      "MultipleWarnings",
			wantStatus:      metav1.ConditionTrue,
			wantMessage:     "DSCI monitoring stack not available; Perses not available; invalid replica annotation on maas-api; invalid replica annotation on payload-processing",
		},
		{
			name:             "usage logging warning only",
			usageLogsWarning: "Usage-logs EnvoyFilter not deployed: manifest or CRD not available",
			wantReason:       "UsageLoggingNotProvided",
			wantStatus:       metav1.ConditionTrue,
			wantMessage:      "Usage-logs EnvoyFilter not deployed: manifest or CRD not available",
		},
		{
			name:             "usage logging warning with prerequisite warning",
			prereqWarnings:   []string{"DSCI monitoring stack not available"},
			usageLogsWarning: "Usage-logs EnvoyFilter not deployed: manifest or CRD not available",
			wantReason:       "MultipleWarnings",
			wantStatus:       metav1.ConditionTrue,
			wantMessage:      "DSCI monitoring stack not available; Usage-logs EnvoyFilter not deployed: manifest or CRD not available",
		},
		{
			name:            "kuadrant detection warning only",
			kuadrantWarning: "cannot get WasmPlugin openshift-ingress/kuadrant-maas-default-gateway",
			wantReason:      "KuadrantDetectionUnverified",
			wantStatus:      metav1.ConditionTrue,
			wantMessage:     "cannot get WasmPlugin openshift-ingress/kuadrant-maas-default-gateway",
		},
		{
			name:            "kuadrant detection warning with replica warning",
			replicaWarnings: []string{"invalid replica annotation on maas-api"},
			kuadrantWarning: "cannot get WasmPlugin openshift-ingress/kuadrant-maas-default-gateway",
			wantReason:      "MultipleWarnings",
			wantStatus:      metav1.ConditionTrue,
			wantMessage:     "invalid replica annotation on maas-api; cannot get WasmPlugin openshift-ingress/kuadrant-maas-default-gateway",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			g := NewWithT(t)
			s := tenantTestScheme(t)

			tenant := &maasv1alpha1.MaasTenantConfig{
				ObjectMeta: metav1.ObjectMeta{
					Name:       "default-tenant",
					Namespace:  "models-as-a-service",
					Generation: 1,
				},
			}

			prereqReport := tenantreconcile.PrerequisiteReport{
				Warnings: tt.prereqWarnings,
			}

			var runRes *tenantreconcile.RunResult
			if tt.replicaWarnings != nil || tt.kuadrantWarning != "" {
				runRes = &tenantreconcile.RunResult{
					Warnings:                 tt.replicaWarnings,
					KuadrantDetectionWarning: tt.kuadrantWarning,
				}
			}

			r := &TenantReconciler{
				Client: fake.NewClientBuilder().WithScheme(s).Build(),
				Scheme: s,
			}

			r.aggregateWarningsAndSetDegraded(tenant, prereqReport, runRes, tt.usageLogsWarning)

			degradedCond := apimeta.FindStatusCondition(tenant.Status.Conditions, tenantreconcile.ConditionTypeDegraded)
			g.Expect(degradedCond).NotTo(BeNil(), "Degraded condition should be set")
			g.Expect(degradedCond.Status).To(Equal(tt.wantStatus), "Degraded status mismatch")
			g.Expect(degradedCond.Reason).To(Equal(tt.wantReason), "Degraded reason mismatch")
			g.Expect(degradedCond.Message).To(Equal(tt.wantMessage), "Degraded message mismatch")
		})
	}
}

// The compressor/decompressor EnvoyFilter lives in the gateway namespace, where the
// tenant's owner references cannot reach it: deleting the tenant has to delete it.
func TestTenantCleanup_RemovesGatewayContentEncodingEnvoyFilter(t *testing.T) {
	g := NewWithT(t)
	s := tenantTestScheme(t)
	ctx := context.Background()

	const tenantName = "team-encoding-delete"
	tenant := newAITenantManagedTenantConfig("ai-tenant-"+tenantName, tenantName)
	key := client.ObjectKey{
		Name:      tenantreconcile.GatewayContentEncodingEnvoyFilterName(tenantName),
		Namespace: testTenantGatewayNamespace,
	}
	existing := &unstructured.Unstructured{}
	existing.SetGroupVersionKind(tenantreconcile.GVKEnvoyFilter)
	existing.SetName(key.Name)
	existing.SetNamespace(key.Namespace)

	cl := fake.NewClientBuilder().WithScheme(s).WithObjects(tenant, existing).Build()
	r := &TenantReconciler{
		Client:           cl,
		Scheme:           s,
		AppNamespace:     "opendatahub",
		GatewayNamespace: testTenantGatewayNamespace,
	}

	g.Expect(r.cleanupTenantResources(ctx, ctrl.Log, tenant)).To(Succeed())

	got := &unstructured.Unstructured{}
	got.SetGroupVersionKind(tenantreconcile.GVKEnvoyFilter)
	g.Expect(apierrors.IsNotFound(cl.Get(ctx, key, got))).To(BeTrue(), "EnvoyFilter %s should be deleted with its tenant", key)
}

// The operands of a tenant are owned by Config, so deleting the tenant deletes them by name.
// The names come from the render here, so an operand added to the manifests has to be added
// to cleanupTenantResources too.
func TestTenantCleanup_RemovesEveryOperandOfTheTenant(t *testing.T) {
	const tenantName = "team-red"
	render := func(t *testing.T, overlay string, tenant *maasv1alpha1.MaasTenantConfig, tenantID string) map[string]client.Object {
		t.Helper()
		rendered, err := tenantreconcile.RenderKustomize(
			filepath.Join("..", "..", "..", "..", "maas-api", "deploy", "overlays", overlay), "opendatahub")
		require.NoError(t, err)
		operands, err := tenantreconcile.PostRender(t.Context(), ctrl.Log, tenant, rendered, tenantreconcile.PlatformParams{
			AppNamespace:                    "opendatahub",
			ControllerNamespace:             "opendatahub-operator",
			GatewayNamespace:                testTenantGatewayNamespace,
			GatewayName:                     testTenantGatewayName,
			SubscriptionNamespace:           tenant.Namespace,
			TenantIdentifier:                tenantID,
			PayloadProcessingAutoscaling:    true,
			PayloadPreProcessingAutoscaling: true,
		})
		require.NoError(t, err)
		byKey := map[string]client.Object{}
		for i := range operands {
			obj := &operands[i]
			byKey[obj.GetKind()+" "+client.ObjectKeyFromObject(obj).String()] = obj
		}
		return byKey
	}

	for _, overlay := range []string{"odh", "xks"} {
		t.Run(overlay, func(t *testing.T) {
			// given the operands of two tenants
			tenant := newAITenantManagedTenantConfig("ai-tenant-"+tenantName, tenantName)
			operands := render(t, overlay, tenant, tenantName)
			remaining := render(t, overlay, newAITenantManagedTenantConfig("ai-tenant-team-blue", "team-blue"), "team-blue")
			objects := map[string]client.Object{}
			maps.Copy(objects, operands)
			maps.Copy(objects, remaining)
			require.Greater(t, len(objects), len(remaining))

			s := tenantTestScheme(t)
			cl := fake.NewClientBuilder().WithScheme(s).WithObjects(slices.Collect(maps.Values(objects))...).Build()
			r := &TenantReconciler{Client: cl, Scheme: s, AppNamespace: "opendatahub", GatewayNamespace: testTenantGatewayNamespace}

			// when one tenant is deleted
			require.NoError(t, r.cleanupTenantResources(t.Context(), ctrl.Log, tenant))

			// then only what the other tenant renders is left
			var left []string
			for key, obj := range objects {
				live := &unstructured.Unstructured{}
				live.SetGroupVersionKind(obj.GetObjectKind().GroupVersionKind())
				err := cl.Get(t.Context(), client.ObjectKeyFromObject(obj), live)
				require.NoError(t, client.IgnoreNotFound(err))
				if err == nil {
					left = append(left, key)
				}
			}
			assert.ElementsMatch(t, slices.Collect(maps.Keys(remaining)), left)
		})
	}
}

func TestTenantCleanup_SkipsKindsThatAreNotInstalled(t *testing.T) {
	g := NewWithT(t)
	s := tenantTestScheme(t)
	tenant := newAITenantManagedTenantConfig("ai-tenant-team-red", "team-red")
	filter := tenantTestUnstructured(tenantreconcile.GVKEnvoyFilter, testTenantGatewayNamespace,
		tenantreconcile.GatewayBodyBufferLimitEnvoyFilterName("team-red"))
	cl := fake.NewClientBuilder().WithScheme(s).WithObjects(filter).
		WithInterceptorFuncs(interceptor.Funcs{
			Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
				if gvk := obj.GetObjectKind().GroupVersionKind(); gvk == tenantreconcile.GVKCertificate {
					return &apimeta.NoKindMatchError{GroupKind: gvk.GroupKind(), SearchedVersions: []string{gvk.Version}}
				}
				return c.Delete(ctx, obj, opts...)
			},
		}).Build()
	r := &TenantReconciler{Client: cl, Scheme: s, AppNamespace: "opendatahub", GatewayNamespace: testTenantGatewayNamespace}

	g.Expect(r.cleanupTenantResources(t.Context(), ctrl.Log, tenant)).To(Succeed())

	g.Expect(apierrors.IsNotFound(cl.Get(t.Context(), client.ObjectKeyFromObject(filter), filter))).To(BeTrue(),
		"resources after the kind that isn't installed are still deleted")
}

func TestRequeueNoLaterThan(t *testing.T) {
	for name, tc := range map[string]struct {
		requeueAfter, retryAfter, want time.Duration
	}{
		"the platform run asks for nothing":  {requeueAfter: 20 * time.Second, want: 20 * time.Second},
		"sooner than the pending requeue":    {requeueAfter: 20 * time.Second, retryAfter: 5 * time.Second, want: 5 * time.Second},
		"later than the pending requeue":     {requeueAfter: 20 * time.Second, retryAfter: 2 * time.Minute, want: 20 * time.Second},
		"a ready tenant with a drain to end": {retryAfter: 2 * time.Minute, want: 2 * time.Minute},
		"a ready tenant with nothing to do":  {},
	} {
		t.Run(name, func(t *testing.T) {
			got := requeueNoLaterThan(ctrl.Result{RequeueAfter: tc.requeueAfter}, tc.retryAfter)
			NewWithT(t).Expect(got.RequeueAfter).To(Equal(tc.want))
		})
	}
}
