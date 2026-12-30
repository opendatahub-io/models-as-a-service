package maas

import (
	"context"
	"path/filepath"
	"sync/atomic"
	"time"

	corev1 "k8s.io/api/core/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/config"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"
	gatewayapiv1 "sigs.k8s.io/gateway-api/apis/v1"

	maasv1alpha1 "github.com/opendatahub-io/models-as-a-service/maas-controller/api/maas/v1alpha1"
	"github.com/opendatahub-io/models-as-a-service/maas-controller/pkg/platform/tenantreconcile"
	pkgtest "github.com/opendatahub-io/models-as-a-service/maas-controller/pkg/testing"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

// soon is shorter than the 30 seconds after which a waiting tenant tries again by itself.
const soon = 15 * time.Second

// envtest has no AITenant webhook. In a cluster it refuses a tenant that asks for a claimed
// Gateway, so only tenants that both exist already meet as they do here.
var _ = Describe("An AITenant that moves to another Gateway", Ordered, ContinueOnFailure, func() {
	var cluster *gatewayMoves

	BeforeAll(func(ctx SpecContext) { cluster = startGatewayMoves(ctx) })

	DescribeTable("keeps the previous Gateway until its maas-api route has left it",
		func(ctx SpecContext, name string, block, unblock func(ctx SpecContext, tenant string)) {
			previous, next, second := name+"-gw", name+"-next-gw", name+"-second"
			cluster.createTenant(ctx, name, previous)
			Eventually(ctx, cluster.routeGateway(name)).WithTimeout(soon).Should(Equal(previous))

			By("moving the tenant while something keeps its route in place")
			block(ctx, name)
			cluster.move(ctx, name, next)
			Eventually(ctx, cluster.claimsOf(name)).WithTimeout(soon).Should(ConsistOf(previous, next))
			Eventually(ctx, cluster.condition(name, maasv1alpha1.AITenantConditionGatewayClaimed)).WithTimeout(soon).Should(And(
				HaveField("Status", metav1.ConditionTrue), HaveField("Message", ContainSubstring("keeps gateway %s/%s until", cluster.gatewayNamespace, previous))))

			By("asking for the previous Gateway with a second tenant")
			cluster.createTenant(ctx, second, previous)
			namesTheRoute := HaveField("Message", Equal("gateway "+cluster.gatewayNamespace+"/"+previous+" is already claimed by AITenant "+cluster.aitenantNamespace+"/"+name+
				" and becomes free once HTTPRoute "+cluster.infraNamespace+"/"+tenantreconcile.MaaSAPIRouteName(name)+" has left it"))
			Eventually(ctx, cluster.condition(second, maasv1alpha1.AITenantConditionReady)).WithTimeout(soon).Should(And(
				HaveField("Status", metav1.ConditionFalse), HaveField("Reason", "GatewayClaimFailed"), namesTheRoute))
			Expect(cluster.condition(second, maasv1alpha1.AITenantConditionGatewayClaimed)(ctx)).To(And(
				HaveField("Status", metav1.ConditionFalse), HaveField("Reason", reasonClaimedByAnotherTenant), namesTheRoute))

			By("leaving both tenants alone while nothing changes")
			versions := cluster.versions(name, second)
			Eventually(ctx, func(g Gomega, ctx context.Context) {
				settled, err := versions(ctx)
				g.Expect(err).NotTo(HaveOccurred())
				attempts := cluster.claimAttempts.Load()
				g.Expect(cluster.reportRouteStatus(ctx, name)).To(Succeed())
				g.Consistently(ctx, versions).WithTimeout(time.Second).WithPolling(100 * time.Millisecond).Should(Equal(settled))
				g.Expect(cluster.claimAttempts.Load()).To(Equal(attempts), "AITenants reconcile without a reason")
			}).WithTimeout(soon).Should(Succeed())
			Expect(cluster.routeGateway(name)(ctx)).To(Equal(previous))
			Expect(cluster.claimsOf(second)(ctx)).To(BeEmpty())

			By("letting the route move")
			unblock(ctx, name)
			Eventually(ctx, cluster.routeGateway(name)).WithTimeout(soon).Should(Equal(next))
			Eventually(ctx, cluster.claimsOf(second)).WithTimeout(soon).Should(ConsistOf(previous))
			Eventually(ctx, cluster.routeGateway(second)).WithTimeout(soon).Should(Equal(previous))
			Expect(cluster.claimsOf(name)(ctx)).To(ConsistOf(next))
			Eventually(ctx, cluster.condition(name, maasv1alpha1.AITenantConditionGatewayClaimed)).WithTimeout(soon).Should(And(
				HaveField("Status", metav1.ConditionTrue), HaveField("Message", Not(ContainSubstring("keeps gateway")))))
		},
		Entry("when the API server rejects its maas-api Deployment", "rejected",
			func(ctx SpecContext, tenant string) {
				cluster.configureMaaSAPI(ctx, tenant, &maasv1alpha1.TenantMaasAPIConfig{Resources: &maasv1alpha1.TenantResourceRequirements{
					Requests: corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("2Gi")},
					Limits:   corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("1Gi")},
				}})
				Eventually(ctx, cluster.configReadyReason(tenant)).WithTimeout(soon).Should(Equal("PlatformReconcileFailed"))
			},
			func(ctx SpecContext, tenant string) { cluster.configureMaaSAPI(ctx, tenant, nil) },
		),
		Entry("when its MaasTenantConfig is Unmanaged", "unmanaged",
			func(ctx SpecContext, tenant string) {
				cluster.setManagementState(ctx, tenant, managementStateUnmanaged)
			},
			func(ctx SpecContext, tenant string) { cluster.setManagementState(ctx, tenant, managementStateManaged) },
		),
		Entry("when the route itself opted out and lost its labels, until somebody edits it", "opted-out",
			func(ctx SpecContext, tenant string) {
				cluster.editRoute(ctx, tenant, func(route *gatewayapiv1.HTTPRoute) {
					metav1.SetMetaDataAnnotation(&route.ObjectMeta, tenantreconcile.AnnotationManaged, "false")
					route.Labels = nil
				})
			},
			func(ctx SpecContext, tenant string) {
				cluster.editRoute(ctx, tenant, func(route *gatewayapiv1.HTTPRoute) {
					route.Spec.ParentRefs[0].Name = gatewayapiv1.ObjectName(tenant + "-next-gw")
				})
			},
		),
	)

	It("hands the previous Gateway to a waiting tenant once its route has moved", func(ctx SpecContext) {
		cluster.createTenant(ctx, "handing-over", "handing-over-gw")
		Eventually(ctx, cluster.routeGateway("handing-over")).WithTimeout(soon).Should(Equal("handing-over-gw"))
		cluster.createTenant(ctx, "taking-over", "handing-over-gw")
		Eventually(ctx, cluster.condition("taking-over", maasv1alpha1.AITenantConditionGatewayClaimed)).WithTimeout(soon).Should(And(
			HaveField("Status", metav1.ConditionFalse), HaveField("Message", Not(ContainSubstring("becomes free")))))

		cluster.move(ctx, "handing-over", "handing-over-next-gw")

		Eventually(ctx, cluster.routeGateway("handing-over")).WithTimeout(soon).Should(Equal("handing-over-next-gw"))
		Eventually(ctx, cluster.claimsOf("taking-over")).WithTimeout(soon).Should(ConsistOf("handing-over-gw"))
		Eventually(ctx, cluster.routeGateway("taking-over")).WithTimeout(soon).Should(Equal("handing-over-gw"))
		Expect(cluster.claimsOf("handing-over")(ctx)).To(ConsistOf("handing-over-next-gw"))
	})

	It("can move on and return while its route is still on the first Gateway", func(ctx SpecContext) {
		cluster.createTenant(ctx, "returning", "first-gw")
		Eventually(ctx, cluster.routeGateway("returning")).WithTimeout(soon).Should(Equal("first-gw"))
		cluster.setManagementState(ctx, "returning", managementStateUnmanaged)
		cluster.move(ctx, "returning", "second-gw")
		Eventually(ctx, cluster.claimsOf("returning")).WithTimeout(soon).Should(ConsistOf("first-gw", "second-gw"))
		cluster.createTenant(ctx, "queued", "first-gw")
		Eventually(ctx, cluster.condition("queued", maasv1alpha1.AITenantConditionGatewayClaimed)).WithTimeout(soon).Should(HaveField("Status", metav1.ConditionFalse))

		cluster.move(ctx, "returning", "third-gw")
		Eventually(ctx, cluster.claimsOf("returning")).WithTimeout(soon).Should(ConsistOf("first-gw", "third-gw"))

		cluster.move(ctx, "returning", "first-gw")
		Eventually(ctx, cluster.claimsOf("returning")).WithTimeout(soon).Should(ConsistOf("first-gw"))
		Eventually(ctx, cluster.condition("returning", maasv1alpha1.AITenantConditionGatewayClaimed)).WithTimeout(soon).Should(And(
			HaveField("Status", metav1.ConditionTrue), HaveField("Message", Not(ContainSubstring("keeps gateway")))))
		Expect(cluster.claimsOf("queued")(ctx)).To(BeEmpty())
	})

	DescribeTable("hands over the previous Gateway at once when its maas-api route isn't there",
		func(ctx SpecContext, name string, takeRouteAway func(ctx SpecContext, tenant string)) {
			previous, next, second := name+"-gw", name+"-next-gw", name+"-second"
			cluster.createTenant(ctx, name, previous)
			Eventually(ctx, cluster.routeGateway(name)).WithTimeout(soon).Should(Equal(previous))
			cluster.setManagementState(ctx, name, managementStateUnmanaged)
			takeRouteAway(ctx, name)
			cluster.createTenant(ctx, second, previous)
			Eventually(ctx, cluster.condition(second, maasv1alpha1.AITenantConditionGatewayClaimed)).WithTimeout(soon).Should(HaveField("Status", metav1.ConditionFalse))

			cluster.move(ctx, name, next)

			Eventually(ctx, cluster.claimsOf(second)).WithTimeout(soon).Should(ConsistOf(previous))
			Expect(cluster.claimsOf(name)(ctx)).To(ConsistOf(next))
		},
		Entry("because it is deleted", "routeless", func(ctx SpecContext, tenant string) {
			Expect(cluster.Delete(ctx, &gatewayapiv1.HTTPRoute{ObjectMeta: cluster.routeMeta(tenant)})).To(Succeed())
		}),
		Entry("because it is on an unrelated Gateway", "elsewhere", func(ctx SpecContext, tenant string) {
			cluster.editRoute(ctx, tenant, func(route *gatewayapiv1.HTTPRoute) { route.Spec.ParentRefs[0].Name = "unrelated" })
		}),
	)
})

// gatewayMoves runs AITenantReconciler and TenantReconciler, so claims and routes change hands as
// they do in a cluster. No maas-api pod starts here, so the tenants never get Ready.
type gatewayMoves struct {
	client.Client
	aitenantNamespace, infraNamespace, gatewayNamespace string
	// claimAttempts counts the passes of all AITenants that got as far as their claim.
	claimAttempts atomic.Int64
}

func startGatewayMoves(ctx SpecContext) *gatewayMoves {
	GinkgoHelper()
	_, err := envtest.InstallCRDs(envTest.Config, envtest.CRDInstallOptions{
		Paths: []string{filepath.Join(pkgtest.ModuleDir(ctx, "sigs.k8s.io/gateway-api"), "config", "crd", "standard")},
		CRDs: []*apiextensionsv1.CustomResourceDefinition{
			schemalessCRD(tenantreconcile.GVKAuthConfig, "authconfigs"),
			schemalessCRD(tenantreconcile.GVKAuthPolicy, "authpolicies"),
			schemalessCRD(tenantreconcile.GVKDestinationRule, "destinationrules"),
			schemalessCRD(tenantreconcile.GVKEnvoyFilter, "envoyfilters"),
			schemalessCRD(tenantreconcile.GVKIstioTelemetry, "telemetries"),
			schemalessCRD(tenantreconcile.GVKServiceMonitor, "servicemonitors"),
			schemalessCRD(tenantreconcile.GVKTelemetryPolicy, "telemetrypolicies"),
			schemalessCRD(tenantreconcile.GVKTokenRateLimitPolicy, "tokenratelimitpolicies"),
		},
	})
	Expect(err).NotTo(HaveOccurred())
	s := runtime.NewScheme()
	for _, addToScheme := range []func(*runtime.Scheme) error{
		clientgoscheme.AddToScheme, apiextensionsv1.AddToScheme, maasv1alpha1.AddToScheme, gatewayapiv1.Install,
	} {
		Expect(addToScheme(s)).To(Succeed())
	}
	c, err := client.New(envTest.Config, client.Options{Scheme: s})
	Expect(err).NotTo(HaveOccurred())
	cluster := &gatewayMoves{
		Client:            c,
		aitenantNamespace: pkgtest.NewTestNamespace(ctx, envTest, pkgtest.WithNameSuffix("aitenants")).Name,
		infraNamespace:    pkgtest.NewTestNamespace(ctx, envTest, pkgtest.WithNameSuffix("infra")).Name,
		gatewayNamespace:  pkgtest.NewTestNamespace(ctx, envTest, pkgtest.WithNameSuffix("gateways")).Name,
	}
	platformConfig := &maasv1alpha1.Config{ObjectMeta: metav1.ObjectMeta{Name: maasv1alpha1.ConfigInstanceName}}
	Expect(c.Create(ctx, platformConfig)).To(Succeed())
	DeferCleanup(func(ctx SpecContext) { Expect(c.Delete(ctx, platformConfig)).To(Succeed()) })
	Expect(c.Create(ctx, &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: tenantreconcile.MaaSDBSecretName, Namespace: cluster.infraNamespace},
		StringData: map[string]string{tenantreconcile.MaaSDBSecretKey: "postgres://db.example.com/maas"},
	})).To(Succeed())

	mgr, err := ctrl.NewManager(envTest.Config, ctrl.Options{
		Scheme: s, Metrics: metricsserver.Options{BindAddress: "0"}, HealthProbeBindAddress: "0",
		Controller: config.Controller{SkipNameValidation: ptr.To(true)},
		NewClient:  cluster.countingClient,
	})
	Expect(err).NotTo(HaveOccurred())
	const defaultTenantNamespace = "models-as-a-service"
	Expect((&AITenantReconciler{
		Client: mgr.GetClient(), APIReader: mgr.GetAPIReader(), Scheme: s, TenantNamespace: defaultTenantNamespace,
		AppNamespace: cluster.infraNamespace, AITenantNamespace: cluster.aitenantNamespace, GatewayNamespace: cluster.gatewayNamespace,
	}).SetupWithManager(mgr)).To(Succeed())
	Expect((&TenantReconciler{
		Client: mgr.GetClient(), APIReader: mgr.GetAPIReader(), Scheme: s, TenantNamespace: defaultTenantNamespace,
		AppNamespace: cluster.infraNamespace, AITenantNamespace: cluster.aitenantNamespace, GatewayNamespace: cluster.gatewayNamespace,
		ControllerNamespace:             cluster.infraNamespace,
		ManifestPath:                    filepath.Join(pkgtest.ProjectRoot(), "maas-api", "deploy", "overlays", "odh"),
		TenantNamespaceDiscoveryEnabled: true,
	}).SetupWithManager(mgr)).To(Succeed())

	// The context of BeforeAll ends before the first spec.
	runCtx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	stopped := make(chan error, 1)
	go func() { stopped <- mgr.Start(runCtx) }()
	DeferCleanup(func() {
		cancel()
		Eventually(stopped, 10*time.Second).Should(Receive(BeNil()))
	})
	return cluster
}

func (c *gatewayMoves) countingClient(cfg *rest.Config, options client.Options) (client.Client, error) {
	inner, err := client.NewWithWatch(cfg, options)
	if err != nil {
		return nil, err
	}
	return interceptor.NewClient(inner, interceptor.Funcs{
		Create: func(ctx context.Context, inner client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
			if obj.GetLabels()["maas.opendatahub.io/gateway-claim"] == "true" {
				c.claimAttempts.Add(1)
			}
			return inner.Create(ctx, obj, opts...)
		},
	}), nil
}

func (c *gatewayMoves) createGateway(ctx context.Context, name string) {
	GinkgoHelper()
	Expect(client.IgnoreAlreadyExists(c.Create(ctx, &gatewayapiv1.Gateway{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: c.gatewayNamespace},
		Spec: gatewayapiv1.GatewaySpec{
			GatewayClassName: "test",
			Listeners:        []gatewayapiv1.Listener{{Name: "http", Port: 80, Protocol: gatewayapiv1.HTTPProtocolType}},
		},
	}))).To(Succeed())
}

// createTenant brings the finalizer and the namespace along. AITenantReconciler would add them in
// passes of their own, a second apart.
func (c *gatewayMoves) createTenant(ctx context.Context, name, gateway string) {
	GinkgoHelper()
	c.createGateway(ctx, gateway)
	Expect(c.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: c.tenantConfig(name).Namespace}})).To(Succeed())
	Expect(c.Create(ctx, &maasv1alpha1.AITenant{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: c.aitenantNamespace, Finalizers: []string{aitenantFinalizer}},
		Spec:       maasv1alpha1.AITenantSpec{Gateway: &maasv1alpha1.AITenantGatewayRef{Name: gateway}},
	})).To(Succeed())
}

func (c *gatewayMoves) move(ctx context.Context, tenant, gateway string) {
	GinkgoHelper()
	c.createGateway(ctx, gateway)
	aitenant := &maasv1alpha1.AITenant{ObjectMeta: metav1.ObjectMeta{Name: tenant, Namespace: c.aitenantNamespace}}
	c.edit(ctx, aitenant, func() { aitenant.Spec.Gateway.Name = gateway })
}

func (c *gatewayMoves) edit(ctx context.Context, obj client.Object, change func()) {
	GinkgoHelper()
	Expect(c.Get(ctx, client.ObjectKeyFromObject(obj), obj)).To(Succeed())
	base, ok := obj.DeepCopyObject().(client.Object)
	Expect(ok).To(BeTrue())
	change()
	Expect(c.Patch(ctx, obj, client.MergeFrom(base))).To(Succeed())
}

func (c *gatewayMoves) tenantConfig(tenant string) *maasv1alpha1.MaasTenantConfig {
	return &maasv1alpha1.MaasTenantConfig{ObjectMeta: metav1.ObjectMeta{
		Name: maasv1alpha1.MaasTenantConfigInstanceName, Namespace: tenantreconcile.TenantNamespaceForAITenant(tenant, ""),
	}}
}

func (c *gatewayMoves) configureMaaSAPI(ctx context.Context, tenant string, maasAPI *maasv1alpha1.TenantMaasAPIConfig) {
	GinkgoHelper()
	config := c.tenantConfig(tenant)
	c.edit(ctx, config, func() { config.Spec.MaasAPI = maasAPI })
}

// setManagementState returns once TenantReconciler has stopped, if it has to.
func (c *gatewayMoves) setManagementState(ctx context.Context, tenant, state string) {
	GinkgoHelper()
	config := c.tenantConfig(tenant)
	c.edit(ctx, config, func() { metav1.SetMetaDataAnnotation(&config.ObjectMeta, managementStateAnnotation, state) })
	if state == managementStateUnmanaged {
		Eventually(ctx, c.configReadyReason(tenant)).WithTimeout(soon).Should(Equal("ManagementStateIdle"))
	}
}

func (c *gatewayMoves) configReadyReason(tenant string) func(context.Context) (string, error) {
	return func(ctx context.Context) (string, error) {
		config := c.tenantConfig(tenant)
		if err := c.Get(ctx, client.ObjectKeyFromObject(config), config); err != nil {
			return "", err
		}
		ready := ptr.Deref(apimeta.FindStatusCondition(config.Status.Conditions, tenantreconcile.ReadyConditionType), metav1.Condition{})
		return ready.Reason, nil
	}
}

func (c *gatewayMoves) routeMeta(tenant string) metav1.ObjectMeta {
	return metav1.ObjectMeta{Name: tenantreconcile.MaaSAPIRouteName(tenant), Namespace: c.infraNamespace}
}

func (c *gatewayMoves) editRoute(ctx context.Context, tenant string, change func(route *gatewayapiv1.HTTPRoute)) {
	GinkgoHelper()
	route := &gatewayapiv1.HTTPRoute{ObjectMeta: c.routeMeta(tenant)}
	c.edit(ctx, route, func() { change(route) })
}

// reportRouteStatus writes the status of the route as a gateway controller does, each time with
// another message.
func (c *gatewayMoves) reportRouteStatus(ctx context.Context, tenant string) error {
	route := &gatewayapiv1.HTTPRoute{ObjectMeta: c.routeMeta(tenant)}
	if err := c.Get(ctx, client.ObjectKeyFromObject(route), route); err != nil {
		return err
	}
	route.Status.Parents = []gatewayapiv1.RouteParentStatus{{
		ParentRef: route.Spec.ParentRefs[0], ControllerName: "example.com/controller",
		Conditions: []metav1.Condition{{
			Type: string(gatewayapiv1.RouteConditionAccepted), Status: metav1.ConditionTrue, Reason: "Accepted",
			Message: "seen at version " + route.ResourceVersion, LastTransitionTime: metav1.Now(),
		}},
	}}
	return c.Status().Update(ctx, route)
}

func (c *gatewayMoves) routeGateway(tenant string) func(context.Context) (string, error) {
	return func(ctx context.Context) (string, error) {
		route := &gatewayapiv1.HTTPRoute{ObjectMeta: c.routeMeta(tenant)}
		if err := c.Get(ctx, client.ObjectKeyFromObject(route), route); err != nil {
			return "", err
		}
		return string(route.Spec.ParentRefs[0].Name), nil
	}
}

func (c *gatewayMoves) claimsOf(tenant string) func(context.Context) ([]string, error) {
	return func(ctx context.Context) ([]string, error) {
		claims := &corev1.ConfigMapList{}
		if err := c.List(ctx, claims, client.InNamespace(c.aitenantNamespace), client.MatchingLabels{"maas.opendatahub.io/gateway-claim": "true"}); err != nil {
			return nil, err
		}
		var gateways []string
		for _, claim := range claims.Items {
			if claim.Annotations[aitenantNameAnnotation] == tenant {
				gateways = append(gateways, claim.Data["gatewayName"])
			}
		}
		return gateways, nil
	}
}

func (c *gatewayMoves) condition(tenant, conditionType string) func(context.Context) (metav1.Condition, error) {
	return func(ctx context.Context) (metav1.Condition, error) {
		aitenant := &maasv1alpha1.AITenant{}
		if err := c.Get(ctx, client.ObjectKey{Namespace: c.aitenantNamespace, Name: tenant}, aitenant); err != nil {
			return metav1.Condition{}, err
		}
		return ptr.Deref(apimeta.FindStatusCondition(aitenant.Status.Conditions, conditionType), metav1.Condition{}), nil
	}
}

// versions returns the resource versions of AITenants, which change with every status write.
func (c *gatewayMoves) versions(tenants ...string) func(context.Context) ([]string, error) {
	return func(ctx context.Context) ([]string, error) {
		var versions []string
		for _, tenant := range tenants {
			aitenant := &maasv1alpha1.AITenant{}
			if err := c.Get(ctx, client.ObjectKey{Namespace: c.aitenantNamespace, Name: tenant}, aitenant); err != nil {
				return nil, err
			}
			versions = append(versions, aitenant.ResourceVersion)
		}
		return versions, nil
	}
}
