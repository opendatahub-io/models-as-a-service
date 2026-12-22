//nolint:testpackage
package maas

import (
	"context"
	"errors"
	"io"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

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
	k8swatch "k8s.io/apimachinery/pkg/watch"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/util/retry"
	clocktesting "k8s.io/utils/clock/testing"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/config"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
	"sigs.k8s.io/controller-runtime/pkg/event"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"
	gatewayapiv1 "sigs.k8s.io/gateway-api/apis/v1"

	maasv1alpha1 "github.com/opendatahub-io/models-as-a-service/maas-controller/api/maas/v1alpha1"
	"github.com/opendatahub-io/models-as-a-service/maas-controller/pkg/platform/tenantreconcile"

	. "github.com/onsi/gomega"
)

const (
	accessGatewayNS = "openshift-ingress"
	// sharedTenantNS belongs to a tenant without a Gateway of its own. Its policies stay
	// Active and are not polled, so only an event can change their AccessEnforced.
	sharedTenantNS = "ai-tenant-shared"
	ownTenantNS    = "ai-tenant-own"
)

var (
	sharedGatewayPolicy = client.ObjectKey{Namespace: accessGatewayNS, Name: maasGatewayAuthPolicyName}
	ownGatewayPolicy    = client.ObjectKey{Namespace: accessGatewayNS, Name: "own-gateway-maas-auth"}
	ownGateway          = maasv1alpha1.TenantGatewayRef{Namespace: accessGatewayNS, Name: "own-gateway"}
)

// accessFixture returns a tenant that shares the default Gateway and a tenant with its
// own one, each with two policies for the same model.
func accessFixture() []client.Object {
	const modelNS = "models"
	objs := []client.Object{
		newMaaSModelRef("llm", modelNS, "ExternalModel", "llm"),
		newHTTPRoute("maas-llm", modelNS),
		&gatewayapiv1.Gateway{ObjectMeta: metav1.ObjectMeta{Name: "own-gateway", Namespace: accessGatewayNS}},
	}
	for ns, tenant := range map[string]struct{ name, gateway string }{
		sharedTenantNS: {name: "shared", gateway: "maas-default-gateway"},
		ownTenantNS:    {name: "own", gateway: "own-gateway"},
	} {
		objs = append(objs,
			&maasv1alpha1.AITenant{
				ObjectMeta: metav1.ObjectMeta{Name: tenant.name, Namespace: tenantreconcile.DefaultAITenantNamespace},
				Status: maasv1alpha1.AITenantStatus{
					TenantNamespace: ns,
					GatewayRef:      maasv1alpha1.TenantGatewayRef{Name: tenant.gateway, Namespace: accessGatewayNS},
				},
			},
			&maasv1alpha1.MaasTenantConfig{ObjectMeta: metav1.ObjectMeta{
				Name:      maasv1alpha1.MaasTenantConfigInstanceName,
				Namespace: ns,
				Labels: map[string]string{
					tenantreconcile.LabelManagedByAITenant: "true",
					tenantreconcile.LabelTenantName:        tenant.name,
					tenantreconcile.LabelTenantNamespace:   ns,
				},
				Annotations: map[string]string{
					tenantreconcile.AnnotationAITenantName:      tenant.name,
					tenantreconcile.AnnotationAITenantNamespace: tenantreconcile.DefaultAITenantNamespace,
				},
			}},
		)
		for _, name := range []string{"one", "two"} {
			policy := newMaaSAuthPolicy(name, ns, "team", maasv1alpha1.ModelRef{Name: "llm", Namespace: modelNS})
			policy.Generation = 7
			objs = append(objs, policy)
		}
	}
	return objs
}

func accessNamespaces() []client.Object {
	objs := make([]client.Object, 0, 5)
	for _, name := range []string{"models", accessGatewayNS, tenantreconcile.DefaultAITenantNamespace} {
		objs = append(objs, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: name}})
	}
	for _, name := range []string{sharedTenantNS, ownTenantNS} {
		objs = append(objs, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{
			Name: name, Labels: map[string]string{tenantreconcile.LabelManagedByAITenant: "true"},
		}})
	}
	return objs
}

func accessReconciler(c client.Client, scheme *runtime.Scheme) *MaaSAuthPolicyReconciler {
	return &MaaSAuthPolicyReconciler{
		Client:                          c,
		Scheme:                          scheme,
		MaxConcurrentReconciles:         5,
		InfraNamespace:                  "maas-system",
		GatewayNamespace:                accessGatewayNS,
		GatewayName:                     "maas-default-gateway",
		TenantNamespace:                 tenantreconcile.DefaultAITenantName,
		TenantNamespaceDiscoveryEnabled: true,
	}
}

// sharedGatewayAuthPolicy is enforced on the default Gateway. Its tenant is not in accessFixture.
func sharedGatewayAuthPolicy() *unstructured.Unstructured {
	policy := newReadyGatewayAuthPolicy(sharedGatewayPolicy.Namespace, sharedGatewayPolicy.Name)
	policy.Object["spec"] = map[string]any{"targetRef": targetRef(gatewayTarget(maasv1alpha1.TenantGatewayRef{Name: "maas-default-gateway"}))}
	return policy
}

func getGatewayPolicy(ctx context.Context, c client.Client, key client.ObjectKey) (*unstructured.Unstructured, error) {
	policy := &unstructured.Unstructured{}
	policy.SetGroupVersionKind(authPolicyGVK)
	return policy, c.Get(ctx, key, policy)
}

// TestMaaSAuthPolicyReconciler_GatewayPolicyEvents changes the gateway AuthPolicies of two
// tenants and expects the watches SetupWithManager registers to bring each change to every
// MaaSAuthPolicy of the tenant, whether the AuthPolicy CRD is there at start or appears later.
func TestMaaSAuthPolicyReconciler_GatewayPolicyEvents(t *testing.T) {
	if os.Getenv("KUBEBUILDER_ASSETS") == "" {
		t.Skip("KUBEBUILDER_ASSETS is not set; run through make test")
	}

	clock := clocktesting.NewFakeClock(time.Now().Truncate(time.Second))
	report := func(status reportedStatus) func(context.Context, client.Client, client.ObjectKey) error {
		return func(ctx context.Context, c client.Client, key client.ObjectKey) error {
			return retry.RetryOnConflict(retry.DefaultRetry, func() error {
				policy, err := getGatewayPolicy(ctx, c, key)
				if err != nil {
					return err
				}
				status.applyTo(policy, clock.Now())
				return c.Status().Update(ctx, policy)
			})
		}
	}
	patch := func(mutate func(*unstructured.Unstructured)) func(context.Context, client.Client, client.ObjectKey) error {
		return func(ctx context.Context, c client.Client, key client.ObjectKey) error {
			policy, err := getGatewayPolicy(ctx, c, key)
			if err != nil {
				return err
			}
			before := policy.DeepCopy()
			mutate(policy)
			return c.Patch(ctx, policy, client.MergeFrom(before))
		}
	}
	lost := reportedStatus{accepted: "True", enforced: "False", reason: "MissingResource"}
	steps := []struct {
		name         string
		change       func(context.Context, client.Client, client.ObjectKey) error
		wantStatus   metav1.ConditionStatus
		wantReason   string
		wantOwnPhase maasv1alpha1.Phase // of the tenant with its own Gateway, the other one stays Active
	}{
		{name: "enforced", change: report(reportedEnforced), wantStatus: "True", wantReason: "Enforced", wantOwnPhase: "Active"},
		{name: "edited", change: patch(func(policy *unstructured.Unstructured) {
			policy.Object["spec"].(map[string]any)["edited"] = true //nolint:forcetypeassert,errcheck
		}), wantStatus: "Unknown", wantReason: "EnforcementUnconfirmed", wantOwnPhase: "Pending"},
		{name: "generation acknowledged only", change: report(reportedEnforced), wantStatus: "True", wantReason: "Enforced", wantOwnPhase: "Active"},
		{name: "not enforced yet", change: report(reportedStatus{accepted: "True", enforced: "False", reason: "Unknown"}),
			wantStatus: "Unknown", wantReason: "EnforcementUnconfirmed", wantOwnPhase: "Pending"},
		{name: "reported as lost", change: report(lost), wantStatus: "False", wantReason: "NotEnforced", wantOwnPhase: "Pending"},
		{name: "back again", change: report(reportedEnforced), wantStatus: "True", wantReason: "Enforced", wantOwnPhase: "Active"},
		{name: "opted out", change: patch(func(policy *unstructured.Unstructured) {
			policy.SetAnnotations(map[string]string{ManagedByODHOperator: "false"})
		}), wantStatus: "True", wantReason: "Enforced", wantOwnPhase: "Pending"},
		{name: "managed again", change: patch(func(policy *unstructured.Unstructured) {
			policy.SetAnnotations(nil)
		}), wantStatus: "True", wantReason: "Enforced", wantOwnPhase: "Active"},
	}

	for _, crdAtStart := range []bool{true, false} {
		name := "AuthPolicy CRD appears later"
		if crdAtStart {
			name = "AuthPolicy CRD at start"
		}
		t.Run(name, func(t *testing.T) {
			g := NewWithT(t)
			ctx := t.Context()

			// given
			c, watch := startAccessManager(t, crdAtStart, clock)
			tenants := map[string]client.ObjectKey{sharedTenantNS: sharedGatewayPolicy, ownTenantNS: ownGatewayPolicy}
			for _, policy := range []*unstructured.Unstructured{sharedGatewayAuthPolicy(), newReadyGatewayAuthPolicy(ownGatewayPolicy.Namespace, ownGatewayPolicy.Name)} {
				g.Expect(client.IgnoreAlreadyExists(c.Create(ctx, policy))).To(Succeed())
			}
			// The controller has written the policy it owns, so no later write makes a status old.
			g.Eventually(func(g Gomega) {
				policy, err := getGatewayPolicy(ctx, c, ownGatewayPolicy)
				g.Expect(err).NotTo(HaveOccurred())
				g.Expect(policy.Object["spec"]).To(HaveKey("defaults"))
			}).WithTimeout(20 * time.Second).WithPolling(100 * time.Millisecond).Should(Succeed())

			expect := func(g Gomega, ns string, status metav1.ConditionStatus, reason string, ownPhase maasv1alpha1.Phase) map[client.ObjectKey]string {
				versions := make(map[client.ObjectKey]string)
				for _, name := range []string{"one", "two"} {
					// A watch that starts before its CRD is established tries again after 10 s.
					g.Eventually(func(g Gomega) {
						policy := &maasv1alpha1.MaaSAuthPolicy{}
						g.Expect(c.Get(ctx, client.ObjectKey{Namespace: ns, Name: name}, policy)).To(Succeed())
						condition := apimeta.FindStatusCondition(policy.Status.Conditions, "AccessEnforced")
						g.Expect(condition).NotTo(BeNil(), "%s/%s", ns, name)
						g.Expect(condition.ObservedGeneration).To(Equal(policy.Generation))
						g.Expect(condition.Status).To(Equal(status), "%s/%s", ns, name)
						g.Expect(condition.Reason).To(Equal(reason), "%s/%s", ns, name)
						wantPhase := maasv1alpha1.PhaseActive
						if ns != sharedTenantNS {
							wantPhase = ownPhase
						}
						g.Expect(policy.Status.Phase).To(Equal(wantPhase), "%s/%s", ns, name)
						versions[client.ObjectKeyFromObject(policy)] = policy.ResourceVersion
					}).WithTimeout(15 * time.Second).WithPolling(100 * time.Millisecond).Should(Succeed())
				}
				return versions
			}

			for _, step := range steps {
				t.Run(step.name, func(t *testing.T) {
					g := NewWithT(t)
					for ns, key := range tenants {
						// when
						g.Expect(step.change(ctx, c, key)).To(Succeed())

						// then
						expect(g, ns, step.wantStatus, step.wantReason, step.wantOwnPhase)
					}
				})
			}

			// Let the passes of the preceding change drain. A pass that is still queued can
			// hide a missing claim watch or stand in for the pass a step waits for.
			waitForIdle := func(g Gomega) {
				g.Eventually(func() bool {
					before := watch.policyReads.Load()
					time.Sleep(500 * time.Millisecond)
					return watch.policyReads.Load() == before
				}).WithTimeout(10 * time.Second).Should(BeTrue())
			}

			t.Run("lost and back before the cache has the first", func(t *testing.T) {
				g := NewWithT(t)

				// given
				release := watch.hold()
				t.Cleanup(release)
				g.Expect(report(lost)(ctx, c, ownGatewayPolicy)).To(Succeed())
				expect(g, ownTenantNS, metav1.ConditionFalse, "NotEnforced", maasv1alpha1.PhasePending)
				waitForIdle(g)
				reads := watch.policyReads.Load()

				// when
				g.Expect(report(reportedEnforced)(ctx, c, ownGatewayPolicy)).To(Succeed())
				g.Eventually(watch.policyReads.Load).WithTimeout(15 * time.Second).Should(BeNumerically(">", reads))
				release()

				// then
				expect(g, ownTenantNS, metav1.ConditionTrue, "Enforced", maasv1alpha1.PhaseActive)
			})

			t.Run("deadline without another policy event", func(t *testing.T) {
				g := NewWithT(t)
				// A shared tenant stays Active and has no readiness poll. Only the
				// enforcement deadline can turn this observation into False.
				waiting := reportedStatus{accepted: "True", enforced: "False", reason: "Unknown", since: enforcementConfirmTimeout - time.Second}
				g.Expect(report(waiting)(ctx, c, sharedGatewayPolicy)).To(Succeed())
				expect(g, sharedTenantNS, metav1.ConditionUnknown, "EnforcementUnconfirmed", "")
				clock.Step(time.Second)
				expect(g, sharedTenantNS, metav1.ConditionFalse, "NotEnforced", "")
				g.Expect(report(reportedEnforced)(ctx, c, sharedGatewayPolicy)).To(Succeed())
				expect(g, sharedTenantNS, metav1.ConditionTrue, "Enforced", "")
			})

			t.Run("claim changes without a policy event", func(t *testing.T) {
				g := NewWithT(t)
				claim := gatewayClaim(tenantreconcile.DefaultAITenantNamespace, ownGateway, "shared")
				waitForIdle(g)
				g.Expect(c.Create(ctx, claim)).To(Succeed())
				t.Cleanup(func() { g.Expect(client.IgnoreNotFound(c.Delete(ctx, claim))).To(Succeed()) })
				expect(g, ownTenantNS, metav1.ConditionUnknown, "ClaimedByAnotherTenant", maasv1alpha1.PhasePending)
				waitForIdle(g)
				claim.Annotations[aitenantNameAnnotation] = "own"
				g.Expect(c.Update(ctx, claim)).To(Succeed())
				expect(g, ownTenantNS, metav1.ConditionTrue, "Enforced", maasv1alpha1.PhaseActive)
				waitForIdle(g)
				claim.Annotations[aitenantNameAnnotation] = "shared"
				g.Expect(c.Update(ctx, claim)).To(Succeed())
				expect(g, ownTenantNS, metav1.ConditionUnknown, "ClaimedByAnotherTenant", maasv1alpha1.PhasePending)
				waitForIdle(g)
				g.Expect(c.Delete(ctx, claim)).To(Succeed())
				expect(g, ownTenantNS, metav1.ConditionTrue, "Enforced", maasv1alpha1.PhaseActive)
			})

			t.Run("deleted", func(t *testing.T) {
				g := NewWithT(t)
				checkWatch := watchForFailedPolicies(ctx, t, c)
				versions := make(map[client.ObjectKey]string)
				for ns, key := range tenants {
					// when
					policy, err := getGatewayPolicy(ctx, c, key)
					g.Expect(err).NotTo(HaveOccurred())
					g.Expect(c.Delete(ctx, policy)).To(Succeed())

					// then
					if ns == ownTenantNS {
						// The controller writes the policy again, the engine has not seen it yet.
						maps.Copy(versions, expect(g, ns, metav1.ConditionUnknown, "EnforcementUnconfirmed", maasv1alpha1.PhasePending))
						replacement, err := getGatewayPolicy(ctx, c, key)
						g.Expect(err).NotTo(HaveOccurred())
						g.Expect(replacement.GetUID()).NotTo(Equal(policy.GetUID()))
						continue
					}
					maps.Copy(versions, expect(g, ns, metav1.ConditionFalse, "NotFound", ""))
				}
				checkWatch(versions)
			})

			t.Run("recreated and enforced again", func(t *testing.T) {
				g := NewWithT(t)
				g.Expect(c.Create(ctx, sharedGatewayAuthPolicy())).To(Succeed())
				for ns, key := range tenants {
					g.Expect(report(reportedEnforced)(ctx, c, key)).To(Succeed())
					expect(g, ns, metav1.ConditionTrue, "Enforced", maasv1alpha1.PhaseActive)
				}
			})

			t.Run("default tenant and shared tenant follow one policy", func(t *testing.T) {
				g := NewWithT(t)
				const ns = tenantreconcile.DefaultAITenantName
				g.Expect(client.IgnoreAlreadyExists(c.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}}))).To(Succeed())
				for _, name := range []string{"one", "two"} {
					g.Expect(c.Create(ctx, newMaaSAuthPolicy(name, ns, "team", maasv1alpha1.ModelRef{Name: "llm", Namespace: "models"}))).To(Succeed())
				}
				g.Eventually(func(g Gomega) {
					policy, err := getGatewayPolicy(ctx, c, sharedGatewayPolicy)
					g.Expect(err).NotTo(HaveOccurred())
					g.Expect(policy.Object["spec"]).To(HaveKey("defaults"))
				}).WithTimeout(15 * time.Second).Should(Succeed())
				g.Expect(report(reportedEnforced)(ctx, c, sharedGatewayPolicy)).To(Succeed())
				expect(g, ns, metav1.ConditionTrue, "Enforced", maasv1alpha1.PhaseActive)
				expect(g, sharedTenantNS, metav1.ConditionTrue, "Enforced", maasv1alpha1.PhaseActive)
				g.Expect(report(lost)(ctx, c, sharedGatewayPolicy)).To(Succeed())
				expect(g, ns, metav1.ConditionFalse, "NotEnforced", maasv1alpha1.PhasePending)
				expect(g, sharedTenantNS, metav1.ConditionFalse, "NotEnforced", maasv1alpha1.PhaseActive)
			})
		})
	}
}

// watchForFailedPolicies checks every update through the versions seen by the final GETs.
func watchForFailedPolicies(ctx context.Context, t *testing.T, c client.WithWatch) func(map[client.ObjectKey]string) {
	t.Helper()
	g := NewWithT(t)
	before := &maasv1alpha1.MaaSAuthPolicyList{}
	g.Expect(c.List(ctx, before)).To(Succeed())
	watcher, err := c.Watch(ctx, &maasv1alpha1.MaaSAuthPolicyList{}, &client.ListOptions{
		Raw: &metav1.ListOptions{ResourceVersion: before.ResourceVersion},
	})
	g.Expect(err).NotTo(HaveOccurred())
	t.Cleanup(watcher.Stop)

	return func(versions map[client.ObjectKey]string) {
		t.Helper()
		ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
		defer cancel()
		for len(versions) > 0 {
			select {
			case event, open := <-watcher.ResultChan():
				g.Expect(open).To(BeTrue(), "watch closed before observing %v", versions)
				if event.Type == k8swatch.Error {
					t.Fatal(apierrors.FromObject(event.Object))
				}
				if event.Type == k8swatch.Bookmark {
					continue
				}
				policy, ok := event.Object.(*maasv1alpha1.MaaSAuthPolicy)
				g.Expect(ok).To(BeTrue())
				key := client.ObjectKeyFromObject(policy)
				g.Expect(policy.Status.Phase).NotTo(Equal(maasv1alpha1.PhaseFailed), "%s", key)
				if versions[key] == policy.ResourceVersion {
					delete(versions, key)
				}
			case <-ctx.Done():
				t.Fatalf("watch did not reach %v: %v", versions, ctx.Err())
			}
		}
	}
}

// heldWatch can stop the cache of the MaaSAuthPolicies from moving on, and counts the live reads
// of the own gateway policy.
type heldWatch struct {
	held        sync.RWMutex
	policyReads atomic.Int32
}

func (w *heldWatch) hold() (release func()) {
	w.held.Lock()
	return sync.OnceFunc(w.held.Unlock)
}

type heldTransport struct {
	http.RoundTripper

	watch *heldWatch
}

func (rt heldTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.Method == http.MethodGet && strings.HasSuffix(req.URL.Path, "/authpolicies/"+ownGatewayPolicy.Name) {
		rt.watch.policyReads.Add(1)
	}
	resp, err := rt.RoundTripper.RoundTrip(req)
	if err == nil && strings.HasSuffix(req.URL.Path, "/maasauthpolicies") && req.URL.Query().Has("watch") {
		resp.Body = heldBody{ReadCloser: resp.Body, held: &rt.watch.held}
	}
	return resp, err
}

type heldBody struct {
	io.ReadCloser

	held *sync.RWMutex
}

func (b heldBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	b.held.RLock()
	defer b.held.RUnlock()
	return n, err
}

// startAccessManager runs the controller against a new API server that holds accessFixture.
func startAccessManager(t *testing.T, authPolicyCRDAtStart bool, clock *clocktesting.FakeClock) (client.WithWatch, *heldWatch) {
	t.Helper()
	g := NewWithT(t)
	ctx := t.Context()

	testScheme := runtime.NewScheme()
	utilruntime.Must(clientgoscheme.AddToScheme(testScheme))
	utilruntime.Must(apiextensionsv1.AddToScheme(testScheme))
	utilruntime.Must(gatewayapiv1.Install(testScheme))
	utilruntime.Must(maasv1alpha1.AddToScheme(testScheme))

	env := &envtest.Environment{
		Scheme: testScheme,
		CRDInstallOptions: envtest.CRDInstallOptions{
			Scheme: testScheme,
			Paths:  []string{filepath.Join("..", "..", "..", "..", "deployment", "base", "maas-controller", "crd", "bases")},
			CRDs: []*apiextensionsv1.CustomResourceDefinition{
				schemalessCRD(schema.GroupVersionKind{Group: gatewayapiv1.GroupName, Version: "v1", Kind: "Gateway"}, "gateways"),
				schemalessCRD(schema.GroupVersionKind{Group: gatewayapiv1.GroupName, Version: "v1", Kind: "HTTPRoute"}, "httproutes"),
			},
		},
	}
	cfg, err := env.Start()
	g.Expect(err).NotTo(HaveOccurred())
	t.Cleanup(func() { _ = env.Stop() })
	installAuthPolicyCRD := func() {
		_, err := envtest.InstallCRDs(cfg, envtest.CRDInstallOptions{
			Scheme: testScheme,
			CRDs:   []*apiextensionsv1.CustomResourceDefinition{schemalessCRD(authPolicyGVK, "authpolicies")},
		})
		g.Expect(err).NotTo(HaveOccurred())
	}

	c, err := client.NewWithWatch(cfg, client.Options{Scheme: testScheme})
	g.Expect(err).NotTo(HaveOccurred())
	for _, obj := range append(accessNamespaces(), accessFixture()...) {
		tenant, isTenant := obj.DeepCopyObject().(*maasv1alpha1.AITenant)
		g.Expect(c.Create(ctx, obj)).To(Succeed())
		if isTenant {
			tenant.SetResourceVersion(obj.GetResourceVersion())
			g.Expect(c.Status().Update(ctx, tenant)).To(Succeed())
		}
	}

	if authPolicyCRDAtStart {
		installAuthPolicyCRD()
	}
	watch := &heldWatch{}
	mgrCfg := rest.CopyConfig(cfg)
	mgrCfg.Wrap(func(rt http.RoundTripper) http.RoundTripper { return heldTransport{RoundTripper: rt, watch: watch} })
	mgr, err := ctrl.NewManager(mgrCfg, ctrl.Options{
		Scheme:     testScheme,
		Metrics:    metricsserver.Options{BindAddress: "0"},
		Controller: config.Controller{SkipNameValidation: new(true)},
	})
	g.Expect(err).NotTo(HaveOccurred())
	reconciler := accessReconciler(mgr.GetClient(), testScheme)
	reconciler.clock = clock
	g.Expect(reconciler.SetupWithManager(mgr)).To(Succeed())

	mgrCtx, stop := context.WithCancel(ctx)
	stopped := make(chan error, 1)
	go func() { stopped <- mgr.Start(mgrCtx) }()
	t.Cleanup(func() {
		stop()
		g.Expect(<-stopped).To(Succeed())
	})
	if !authPolicyCRDAtStart {
		// A finalizer shows that the controller is running.
		g.Eventually(func(g Gomega) {
			policy := &maasv1alpha1.MaaSAuthPolicy{}
			g.Expect(c.Get(ctx, client.ObjectKey{Namespace: ownTenantNS, Name: "one"}, policy)).To(Succeed())
			g.Expect(policy.Finalizers).NotTo(BeEmpty())
		}).WithTimeout(20 * time.Second).WithPolling(100 * time.Millisecond).Should(Succeed())
		installAuthPolicyCRD()
	}
	return c, watch
}

func schemalessCRD(gvk schema.GroupVersionKind, plural string) *apiextensionsv1.CustomResourceDefinition {
	return &apiextensionsv1.CustomResourceDefinition{
		ObjectMeta: metav1.ObjectMeta{
			Name:        plural + "." + gvk.Group,
			Annotations: map[string]string{"api-approved.kubernetes.io": "unapproved, test only"},
		},
		Spec: apiextensionsv1.CustomResourceDefinitionSpec{
			Group: gvk.Group,
			Names: apiextensionsv1.CustomResourceDefinitionNames{Plural: plural, Kind: gvk.Kind, ListKind: gvk.Kind + "List"},
			Scope: apiextensionsv1.NamespaceScoped,
			Versions: []apiextensionsv1.CustomResourceDefinitionVersion{{
				Name: gvk.Version, Served: true, Storage: true,
				Subresources: &apiextensionsv1.CustomResourceSubresources{Status: &apiextensionsv1.CustomResourceSubresourceStatus{}},
				Schema: &apiextensionsv1.CustomResourceValidation{OpenAPIV3Schema: &apiextensionsv1.JSONSchemaProps{
					Type: "object", XPreserveUnknownFields: new(true),
				}},
			}},
		},
	}
}

// TestMaaSAuthPolicyReconciler_AccessEnforced covers what one pass does with the source's
// answer: the requeue, and Ready for a tenant with its own Gateway and for one without.
func TestMaaSAuthPolicyReconciler_AccessEnforced(t *testing.T) {
	const (
		pendingPoll = 10 * time.Second
		settledPoll = 5 * time.Minute
	)
	errRead := errors.New("no answer")

	tests := []struct {
		name        string
		namespace   string
		status      reportedStatus
		annotations map[string]string
		readErr     error
		claimedBy   string // holds the Gateway of the own tenant
		wantStatus  metav1.ConditionStatus
		wantReason  string
		wantPhase   maasv1alpha1.Phase
		wantRequeue time.Duration
	}{
		{name: "lost while Active", namespace: ownTenantNS, claimedBy: "own", status: reportedStatus{accepted: "True", enforced: "False", reason: "MissingResource"},
			wantStatus: metav1.ConditionFalse, wantReason: "NotEnforced", wantPhase: maasv1alpha1.PhasePending, wantRequeue: settledPoll},
		{name: "not enforced yet", namespace: ownTenantNS, status: reportedStatus{accepted: "True", enforced: "False", reason: "Unknown"},
			wantStatus: metav1.ConditionUnknown, wantReason: "EnforcementUnconfirmed", wantPhase: maasv1alpha1.PhasePending, wantRequeue: pendingPoll},
		{name: "deadline before next poll", namespace: ownTenantNS, status: reportedStatus{accepted: "True", enforced: "False", reason: "Unknown", since: 115 * time.Second},
			wantStatus: metav1.ConditionUnknown, wantReason: "EnforcementUnconfirmed", wantPhase: maasv1alpha1.PhasePending, wantRequeue: 5 * time.Second},
		{name: "deadline reached", namespace: ownTenantNS, status: reportedStatus{accepted: "True", enforced: "False", reason: "Unknown", since: 2 * time.Minute},
			wantStatus: metav1.ConditionFalse, wantReason: "NotEnforced", wantPhase: maasv1alpha1.PhasePending, wantRequeue: settledPoll},
		{name: "not enforced yet, shared Gateway", namespace: sharedTenantNS, status: reportedStatus{accepted: "True", enforced: "False", reason: "Unknown", since: 30 * time.Second},
			wantStatus: metav1.ConditionUnknown, wantReason: "EnforcementUnconfirmed", wantPhase: maasv1alpha1.PhaseActive, wantRequeue: 90 * time.Second},
		{name: "not enforced for too long, shared Gateway", namespace: sharedTenantNS, status: reportedStatus{accepted: "True", enforced: "False", reason: "Unknown", since: 3 * time.Minute},
			wantStatus: metav1.ConditionFalse, wantReason: "NotEnforced", wantPhase: maasv1alpha1.PhaseActive},
		{name: "enforced but opted out", namespace: ownTenantNS, status: reportedEnforced, annotations: map[string]string{"opendatahub.io/managed": "false"},
			wantStatus: metav1.ConditionTrue, wantReason: "Enforced", wantPhase: maasv1alpha1.PhasePending, wantRequeue: settledPoll},
		{name: "enforced, Gateway of another tenant", namespace: ownTenantNS, claimedBy: "shared", status: reportedEnforced,
			wantStatus: metav1.ConditionUnknown, wantReason: "ClaimedByAnotherTenant", wantPhase: maasv1alpha1.PhasePending},
		{name: "lost, Gateway of another tenant", namespace: ownTenantNS, claimedBy: "shared", status: reportedStatus{accepted: "True", enforced: "False", reason: "MissingResource"},
			wantStatus: metav1.ConditionUnknown, wantReason: "ClaimedByAnotherTenant", wantPhase: maasv1alpha1.PhasePending},
		{name: "read error", namespace: ownTenantNS, claimedBy: "own", status: reportedEnforced, readErr: errRead,
			wantStatus: metav1.ConditionUnknown, wantReason: "GetFailed", wantPhase: maasv1alpha1.PhaseFailed},
		{name: "read error, Gateway of another tenant", namespace: ownTenantNS, claimedBy: "shared", status: reportedEnforced, readErr: errRead,
			wantStatus: metav1.ConditionUnknown, wantReason: "ClaimedByAnotherTenant", wantPhase: maasv1alpha1.PhasePending},
		{name: "read error, shared Gateway", namespace: sharedTenantNS, status: reportedEnforced, readErr: errRead,
			wantStatus: metav1.ConditionUnknown, wantReason: "GetFailed", wantPhase: maasv1alpha1.PhaseActive},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			g := NewWithT(t)

			// given
			policy := newActiveAccessPolicy(t, tc.namespace)
			if tc.claimedBy != "" {
				g.Expect(policy.Create(t.Context(), gatewayClaim(tenantreconcile.DefaultAITenantNamespace, ownGateway, tc.claimedBy))).To(Succeed())
			}

			// when
			policy.report(tc.status, tc.annotations)
			policy.readErr = tc.readErr
			result, err := policy.Reconcile(t.Context(), policy.req)

			// then
			if tc.readErr != nil && tc.claimedBy != "shared" {
				g.Expect(err).To(MatchError(tc.readErr))
			} else {
				g.Expect(err).NotTo(HaveOccurred())
			}
			g.Expect(result.RequeueAfter).To(Equal(tc.wantRequeue))
			status := policy.status()
			g.Expect(status.Phase).To(Equal(tc.wantPhase))
			assertCondition(t, status.Conditions, "AccessEnforced", tc.wantStatus, tc.wantReason)
		})
	}
}

// TestMaaSAuthPolicyReconciler_GatewayPolicyWrittenByAnotherPass covers the passes that lose the
// race after an event has started one for every policy of the tenant.
func TestMaaSAuthPolicyReconciler_GatewayPolicyWrittenByAnotherPass(t *testing.T) {
	resource := schema.GroupResource{Group: authPolicyGVK.Group, Resource: "authpolicies"}
	for name, tc := range map[string]struct {
		change   func(context.Context, client.Client, client.Object) error
		writeErr error
	}{
		"created": {
			change:   func(ctx context.Context, c client.Client, policy client.Object) error { return c.Delete(ctx, policy) },
			writeErr: apierrors.NewAlreadyExists(resource, ownGatewayPolicy.Name),
		},
		"changed": {
			change: func(ctx context.Context, c client.Client, policy client.Object) error {
				policy.(*unstructured.Unstructured).Object["spec"] = map[string]any{} //nolint:forcetypeassert,errcheck
				return c.Update(ctx, policy)
			},
			writeErr: apierrors.NewConflict(resource, ownGatewayPolicy.Name, errors.New("changed")),
		},
	} {
		t.Run(name, func(t *testing.T) {
			g := NewWithT(t)

			// given
			policy := newActiveAccessPolicy(t, ownTenantNS)
			gatewayPolicy, err := getGatewayPolicy(t.Context(), policy.Client, ownGatewayPolicy)
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(tc.change(t.Context(), policy.Client, gatewayPolicy)).To(Succeed())

			// when
			policy.writeErr = tc.writeErr
			result, err := policy.Reconcile(t.Context(), policy.req)

			// then
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(result.RequeueAfter).To(Equal(10 * time.Second))
			g.Expect(policy.status().Phase).To(Equal(maasv1alpha1.PhasePending))
		})
	}
}

// TestMaaSAuthPolicyReconciler_GatewayPolicyMissing covers a gateway policy that is gone again
// when the pass reads it. The next pass has to write it, so the short poll stays.
func TestMaaSAuthPolicyReconciler_GatewayPolicyMissing(t *testing.T) {
	g := NewWithT(t)

	// given
	policy := newActiveAccessPolicy(t, ownTenantNS)
	gatewayPolicy, err := getGatewayPolicy(t.Context(), policy.Client, ownGatewayPolicy)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(policy.Delete(t.Context(), gatewayPolicy)).To(Succeed())

	// when
	policy.readErr = apierrors.NewNotFound(schema.GroupResource{Group: authPolicyGVK.Group, Resource: "authpolicies"}, ownGatewayPolicy.Name)
	result, err := policy.Reconcile(t.Context(), policy.req)

	// then
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(result.RequeueAfter).To(Equal(10 * time.Second))
	status := policy.status()
	g.Expect(status.Phase).To(Equal(maasv1alpha1.PhasePending))
	assertCondition(t, status.Conditions, "AccessEnforced", metav1.ConditionFalse, "NotFound")
}

// TestMaaSAuthPolicyReconciler_GatewayRefused covers a tenant on a Gateway that another tenant
// has claimed. Events of the gateway policy don't wake it, so its condition must not repeat what
// was reported about that policy.
func TestMaaSAuthPolicyReconciler_GatewayRefused(t *testing.T) {
	refused := ctrl.Request{NamespacedName: client.ObjectKey{Namespace: sharedTenantNS, Name: "one"}}
	for name, change := range map[string]func(*GomegaWithT, *accessPolicy){
		"policy lost": func(_ *GomegaWithT, holder *accessPolicy) {
			holder.report(reportedStatus{accepted: "True", enforced: "False", reason: "MissingResource"}, nil)
		},
		"policy written by the holder": func(g *GomegaWithT, holder *accessPolicy) {
			_, err := holder.Reconcile(t.Context(), holder.req)
			g.Expect(err).NotTo(HaveOccurred())
			holder.report(reportedEnforced, nil)
		},
	} {
		t.Run(name, func(t *testing.T) {
			g := NewWithT(t)

			// given
			holder := newActiveAccessPolicy(t, ownTenantNS)
			g.Expect(holder.Create(t.Context(), gatewayClaim(tenantreconcile.DefaultAITenantNamespace, ownGateway, "own"))).To(Succeed())
			tenant := &maasv1alpha1.AITenant{}
			g.Expect(holder.Get(t.Context(), client.ObjectKey{Namespace: tenantreconcile.DefaultAITenantNamespace, Name: "shared"}, tenant)).To(Succeed())
			tenant.Status.GatewayRef = ownGateway
			g.Expect(holder.Update(t.Context(), tenant)).To(Succeed())
			holder.writeErr = errors.New("refused tenant tried to write the holder's policy")
			_, err := holder.Reconcile(t.Context(), refused)
			g.Expect(err).NotTo(HaveOccurred())
			holder.writeErr = nil
			holder.report(reportedEnforced, nil)
			_, err = holder.Reconcile(t.Context(), refused)
			g.Expect(err).NotTo(HaveOccurred())

			// when
			change(g, holder)
			_, err = holder.Reconcile(t.Context(), refused)
			g.Expect(err).NotTo(HaveOccurred())
			for _, req := range holder.mapAuthPolicyToMaaSAuthPolicies(t.Context(), newReadyGatewayAuthPolicy(ownGatewayPolicy.Namespace, ownGatewayPolicy.Name)) {
				_, err := holder.Reconcile(t.Context(), req)
				g.Expect(err).NotTo(HaveOccurred())
			}

			// then
			policy := &maasv1alpha1.MaaSAuthPolicy{}
			g.Expect(holder.Get(t.Context(), refused.NamespacedName, policy)).To(Succeed())
			g.Expect(policy.Status.Phase).To(Equal(maasv1alpha1.PhasePending))
			assertCondition(t, policy.Status.Conditions, "Ready", metav1.ConditionUnknown, string(maasv1alpha1.ReasonUnknown))
			assertCondition(t, policy.Status.Conditions, "AccessEnforced", metav1.ConditionUnknown, "ClaimedByAnotherTenant")
		})
	}
}

func TestMaaSAuthPolicyReconciler_GatewayClaimTransferDuringWrite(t *testing.T) {
	g := NewWithT(t)
	policy := newActiveAccessPolicy(t, ownTenantNS)
	tenant := &maasv1alpha1.AITenant{}
	g.Expect(policy.Get(t.Context(), client.ObjectKey{Namespace: tenantreconcile.DefaultAITenantNamespace, Name: "shared"}, tenant)).To(Succeed())
	tenant.Status.GatewayRef = ownGateway
	g.Expect(policy.Update(t.Context(), tenant)).To(Succeed())
	claim := gatewayClaim(tenant.Namespace, ownGateway, tenant.Name)
	g.Expect(policy.Create(t.Context(), claim)).To(Succeed())
	_, err := policy.Reconcile(t.Context(), ctrl.Request{NamespacedName: client.ObjectKey{Namespace: sharedTenantNS, Name: "one"}})
	g.Expect(err).NotTo(HaveOccurred())
	current, err := getGatewayPolicy(t.Context(), policy.Client, ownGatewayPolicy)
	g.Expect(err).NotTo(HaveOccurred())

	// The cache still names the former holder. By the time it reads the policy,
	// the new holder has claimed the Gateway and installed its own callbacks.
	claim.Annotations[aitenantNameAnnotation] = "own"
	g.Expect(policy.Update(t.Context(), claim)).To(Succeed())
	policy.reads = nil
	regainClaim := false
	policy.apiReader = fake.NewClientBuilder().WithScheme(scheme).WithInterceptorFuncs(interceptor.Funcs{
		List: func(ctx context.Context, _ client.WithWatch, objs client.ObjectList, opts ...client.ListOption) error {
			return policy.List(ctx, objs, opts...)
		},
		Get: func(ctx context.Context, _ client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			switch obj.(type) {
			case *metav1.PartialObjectMetadata, *maasv1alpha1.MaaSAuthPolicy:
				return policy.Get(ctx, key, obj, opts...)
			}
			g.Expect(key.Name).To(Equal(gatewayClaimName(ownGateway)))
			holder := "shared"
			if len(policy.reads) == 0 || (regainClaim && len(policy.reads) >= 2) {
				holder = "own"
			}
			claim, ok := obj.(*corev1.ConfigMap)
			g.Expect(ok).To(BeTrue())
			gatewayClaim(key.Namespace, ownGateway, holder).DeepCopyInto(claim)
			return nil
		},
	}).Build()

	_, err = policy.Reconcile(t.Context(), policy.req)

	g.Expect(err).NotTo(HaveOccurred())
	after, err := getGatewayPolicy(t.Context(), policy.Client, ownGatewayPolicy)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(after.GetResourceVersion()).To(Equal(current.GetResourceVersion()))
	assertCondition(t, policy.status().Conditions, "AccessEnforced", metav1.ConditionUnknown, "ClaimedByAnotherTenant")
	g.Expect(policy.mapGatewayClaimToMaaSAuthPolicies(t.Context(), claim)).To(HaveLen(4))

	// Now the claim comes back between a skipped write and the readiness read.
	// The previous holder's ready policy still cannot authorize cutover.
	legacy := newPreexistingAuthPolicy("maas-auth-llm", "models", "llm", nil)
	g.Expect(policy.Create(t.Context(), legacy)).To(Succeed())
	g.Expect(policy.Create(t.Context(), newMaaSAPIEndpointSlice(policy.InfraNamespace, tenantreconcile.MaaSAPIServiceName("own"), true))).To(Succeed())
	policy.reads = nil
	regainClaim = true
	result, err := policy.Reconcile(t.Context(), policy.req)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(policy.Get(t.Context(), client.ObjectKeyFromObject(legacy), legacy)).To(Succeed())
	g.Expect(result.RequeueAfter).To(Equal(pendingPollInterval))
	assertCondition(t, policy.status().Conditions, "AccessEnforced", metav1.ConditionUnknown, "EnforcementUnconfirmed")
}

func TestMaaSAuthPolicyReconciler_ForeignClaimProtectsGateway(t *testing.T) {
	g := NewWithT(t)
	policy := newActiveAccessPolicy(t, ownTenantNS)
	policy.AITenantNamespace = "infra"
	g.Expect(policy.Create(t.Context(), gatewayClaim("infra", ownGateway, "shared"))).To(Succeed())
	current, err := getGatewayPolicy(t.Context(), policy.Client, ownGatewayPolicy)
	g.Expect(err).NotTo(HaveOccurred())

	// The former holder still sees a missing Gateway. Its stale cleanup must
	// leave the current holder's AuthPolicy alone.
	gateway := &gatewayapiv1.Gateway{ObjectMeta: metav1.ObjectMeta{Name: ownGateway.Name, Namespace: ownGateway.Namespace}}
	g.Expect(policy.Delete(t.Context(), gateway)).To(Succeed())
	_, err = policy.Reconcile(t.Context(), policy.req)
	g.Expect(err).NotTo(HaveOccurred())
	after, err := getGatewayPolicy(t.Context(), policy.Client, ownGatewayPolicy)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(after.GetResourceVersion()).To(Equal(current.GetResourceVersion()))

	// Bootstrap must also respect the configured claim namespace.
	g.Expect(policy.Create(t.Context(), gateway)).To(Succeed())
	g.Expect(policy.Delete(t.Context(), after)).To(Succeed())
	tenant := &maasv1alpha1.MaasTenantConfig{}
	g.Expect(policy.Get(t.Context(), client.ObjectKey{Namespace: ownTenantNS, Name: maasv1alpha1.MaasTenantConfigInstanceName}, tenant)).To(Succeed())
	r := &TenantReconciler{
		Client: policy.Client, APIReader: policy.Client, AITenantNamespace: policy.AITenantNamespace,
		GatewayNamespace: policy.GatewayNamespace, GatewayName: policy.GatewayName, TenantNamespace: policy.TenantNamespace,
		TenantNamespaceDiscoveryEnabled: true,
	}
	g.Expect(r.ensureGatewayManagementAuth(t.Context(), ctrl.LoggerFrom(t.Context()), tenant)).To(MatchError(ContainSubstring("another tenant")))
	_, err = getGatewayPolicy(t.Context(), policy.Client, ownGatewayPolicy)
	g.Expect(apierrors.IsNotFound(err)).To(BeTrue())
}

func TestTenantGatewayAuthClaimMovesBeforeWrite(t *testing.T) {
	for _, action := range []string{"create", "update"} {
		t.Run(action, func(t *testing.T) {
			g := NewWithT(t)
			ctx := t.Context()
			policy := newActiveAccessPolicy(t, ownTenantNS)
			gateway, err := getGatewayPolicy(ctx, policy.Client, ownGatewayPolicy)
			g.Expect(err).NotTo(HaveOccurred())
			if action == "create" {
				g.Expect(policy.Delete(ctx, gateway)).To(Succeed())
			} else {
				delete(gateway.Object, "spec")
				g.Expect(policy.Update(ctx, gateway)).To(Succeed())
			}
			// Ownership changes after bootstrap starts, just before the write.
			holder := "own"
			policy.apiReader = fake.NewClientBuilder().WithInterceptorFuncs(interceptor.Funcs{
				Get: func(ctx context.Context, _ client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
					if _, metadata := obj.(*metav1.PartialObjectMetadata); metadata {
						return policy.Get(ctx, key, obj, opts...)
					}
					claim, ok := obj.(*corev1.ConfigMap)
					g.Expect(ok).To(BeTrue())
					gatewayClaim(key.Namespace, ownGateway, holder).DeepCopyInto(claim)
					holder = "shared"
					return nil
				},
			}).Build()
			policy.writeErr = errors.New("former holder tried to write")
			err = policy.ensureGatewayAuthPolicy(ctx, ctrl.Log, nil, false, ownTenantNS, "own", ownGateway.Namespace, ownGateway.Name)
			g.Expect(err).To(MatchError(errGatewayClaimedByOther))
		})
	}
}

func TestReconcilePlatformGatewayAuthClaimTransfer(t *testing.T) {
	g := NewWithT(t)
	ctx := t.Context()
	r, tenant, cfg := gatewayAuthRetryFixture(t, interceptor.Funcs{})
	// The default tenant uses a dedicated Gateway for this test.
	r.GatewayName = "another-gateway"
	r.TenantNamespace = tenant.Namespace
	ref := maasv1alpha1.TenantGatewayRef{Namespace: usageLogsTestGatewayNS, Name: usageLogsTestDefaultGatewayName}
	platform := tenantreconcile.PlatformContext{GatewayRef: ref, SkipIPP: true, Source: "aitenant"}
	owner := &maasv1alpha1.AITenant{
		ObjectMeta: metav1.ObjectMeta{Namespace: usageLogsTestAITenantNS, Name: tenantreconcile.DefaultAITenantName},
		Status:     maasv1alpha1.AITenantStatus{GatewayRef: ref},
	}
	g.Expect(r.Create(ctx, owner)).To(Succeed())
	claim := gatewayClaim(owner.Namespace, ref, "other")
	g.Expect(r.Create(ctx, claim)).To(Succeed())
	g.Expect(r.Get(ctx, client.ObjectKeyFromObject(tenant), tenant)).To(Succeed())
	g.Expect(r.patchStatus(ctx, tenant, "Active", metav1.ConditionTrue, "Reconciled", "previously ready")).To(Succeed())
	g.Expect(r.ensureGatewayManagementAuth(ctx, ctrl.Log, tenant)).To(MatchError(errGatewayClaimedByOther))

	_, result, persisted, err := r.reconcilePlatform(ctx, ctrl.Log, tenant, platform, cfg, nil)

	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(result).NotTo(BeNil())
	g.Expect(result.RequeueAfter).To(Equal(45 * time.Second))
	g.Expect(persisted).To(BeTrue())
	g.Expect(r.Get(ctx, client.ObjectKeyFromObject(tenant), tenant)).To(Succeed())
	g.Expect(tenant.Status.Phase).To(Equal("Pending"))
	assertCondition(t, tenant.Status.Conditions, "Ready", metav1.ConditionFalse, "ClaimedByAnotherTenant")

	// Nobody holds the claim, and another tenant requests the same Gateway.
	contender := &maasv1alpha1.AITenant{
		ObjectMeta: metav1.ObjectMeta{Namespace: usageLogsTestAITenantNS, Name: "other"},
		Status:     maasv1alpha1.AITenantStatus{GatewayRef: ref},
	}
	g.Expect(r.Create(ctx, contender)).To(Succeed())
	g.Expect(r.Delete(ctx, claim)).To(Succeed())
	g.Expect(r.patchStatus(ctx, tenant, "Active", metav1.ConditionTrue, "Reconciled", "previously ready")).To(Succeed())
	_, result, persisted, err = r.reconcilePlatform(ctx, ctrl.Log, tenant, platform, cfg, nil)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(result).NotTo(BeNil())
	g.Expect(result.RequeueAfter).To(Equal(45 * time.Second))
	g.Expect(persisted).To(BeTrue())
	g.Expect(r.Get(ctx, client.ObjectKeyFromObject(tenant), tenant)).To(Succeed())
	g.Expect(tenant.Status.Phase).To(Equal("Pending"))
	assertCondition(t, tenant.Status.Conditions, "Ready", metav1.ConditionFalse, "ClaimPending")

	claim = gatewayClaim(owner.Namespace, ref, owner.Name)
	g.Expect(r.Create(ctx, claim)).To(Succeed())
	_, result, _, err = r.reconcilePlatform(ctx, ctrl.Log, tenant, platform, cfg, nil)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(result).To(BeNil(), "%v", tenant.Status.Conditions)
	_, err = getGatewayPolicy(ctx, r.Client, client.ObjectKey{Namespace: ref.Namespace, Name: ref.Name + "-maas-auth"})
	g.Expect(err).NotTo(HaveOccurred())
	_, err = r.setFinalStatus(ctx, tenant, nil)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(r.Get(ctx, client.ObjectKeyFromObject(tenant), tenant)).To(Succeed())
	assertCondition(t, tenant.Status.Conditions, "Ready", metav1.ConditionTrue, "Reconciled")
}

func TestMaaSAuthPolicyReconciler_LegacyCutoverChecksReferencedNamesOnly(t *testing.T) {
	g := NewWithT(t)
	policy := newActiveAccessPolicy(t, ownTenantNS)
	// Both existing policies reference the same model. Only one of the
	// sibling's references can name a legacy policy.
	g.Expect(policy.Create(t.Context(), newMaaSAuthPolicy("other", ownTenantNS, "team",
		maasv1alpha1.ModelRef{Name: "second", Namespace: "other-models"},
		maasv1alpha1.ModelRef{Name: "bad/name", Namespace: "models"},
		maasv1alpha1.ModelRef{Name: "third", Namespace: "bad/namespace"}))).To(Succeed())
	var reads []client.ObjectKey
	policy.apiReader = fake.NewClientBuilder().WithInterceptorFuncs(interceptor.Funcs{
		Get: func(_ context.Context, _ client.WithWatch, key client.ObjectKey, obj client.Object, _ ...client.GetOption) error {
			g.Expect(obj).To(BeAssignableToTypeOf(&metav1.PartialObjectMetadata{}))
			g.Expect(obj.GetObjectKind().GroupVersionKind()).To(Equal(authPolicyGVK))
			reads = append(reads, key)
			return apierrors.NewNotFound(schema.GroupResource{Group: authPolicyGVK.Group, Resource: "authpolicies"}, key.Name)
		},
		List: func(context.Context, client.WithWatch, client.ObjectList, ...client.ListOption) error {
			return errors.New("unexpected list for a single model in each namespace")
		},
	}).Build()

	found, err := policy.hasLegacyModelAuthPolicy(t.Context(), ownTenantNS, nil)

	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(found).To(BeFalse())
	g.Expect(reads).To(ConsistOf(
		client.ObjectKey{Namespace: "models", Name: "maas-auth-llm"},
		client.ObjectKey{Namespace: "other-models", Name: "maas-auth-second"},
	))
}

func TestMaaSAuthPolicyReconciler_LegacyCutoverChecksNextPage(t *testing.T) {
	g := NewWithT(t)
	policy := newActiveAccessPolicy(t, ownTenantNS)
	g.Expect(policy.Create(t.Context(), newMaaSAuthPolicy("other", ownTenantNS, "team",
		maasv1alpha1.ModelRef{Name: "second", Namespace: "models"}))).To(Succeed())
	pages := 0
	policy.apiReader = fake.NewClientBuilder().WithInterceptorFuncs(interceptor.Funcs{
		List: func(_ context.Context, _ client.WithWatch, objs client.ObjectList, opts ...client.ListOption) error {
			pages++
			options := (&client.ListOptions{}).ApplyOptions(opts)
			g.Expect(options.Namespace).To(Equal("models"))
			g.Expect(options.Limit).To(BeNumerically(">", 0))
			page, ok := objs.(*metav1.PartialObjectMetadataList)
			g.Expect(ok).To(BeTrue())
			if pages == 1 {
				page.SetContinue("next")
				return nil
			}
			g.Expect(options.Continue).To(Equal("next"))
			page.Items = []metav1.PartialObjectMetadata{{ObjectMeta: metav1.ObjectMeta{Namespace: "models", Name: "maas-auth-second"}}}
			return nil
		},
	}).Build()

	found, err := policy.hasLegacyModelAuthPolicy(t.Context(), ownTenantNS, nil)

	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(found).To(BeTrue())
	g.Expect(pages).To(Equal(2))
}

func TestMaaSAuthPolicyReconciler_LegacyCutoverBoundsPages(t *testing.T) {
	g := NewWithT(t)
	policy := newActiveAccessPolicy(t, ownTenantNS)
	g.Expect(policy.Create(t.Context(), newMaaSAuthPolicy("other", ownTenantNS, "team",
		maasv1alpha1.ModelRef{Name: "second", Namespace: "models"}))).To(Succeed())
	legacy := newPreexistingAuthPolicy("maas-auth-second", "models", "second", nil)
	g.Expect(policy.Create(t.Context(), legacy)).To(Succeed())
	pages := 0
	policy.metadataReads = nil
	policy.apiReader = fake.NewClientBuilder().WithInterceptorFuncs(interceptor.Funcs{
		List: func(_ context.Context, _ client.WithWatch, objs client.ObjectList, _ ...client.ListOption) error {
			pages++
			g.Expect(pages).To(BeNumerically("<=", 2))
			objs.SetContinue("more")
			return nil
		},
		Get: func(ctx context.Context, _ client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			return policy.Get(ctx, key, obj, opts...)
		},
	}).Build()

	found, err := policy.hasLegacyModelAuthPolicy(t.Context(), ownTenantNS, nil)

	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(found).To(BeTrue())
	g.Expect(pages).To(Equal(2))
	g.Expect(policy.metadataReads).To(ContainElement(client.ObjectKeyFromObject(legacy)))
}

func TestMaaSAuthPolicyReconciler_LegacyCutoverRequiresClaim(t *testing.T) {
	for _, tc := range []struct {
		holder  string
		readErr error
		reason  string
	}{
		{holder: "own", reason: "Enforced"},
		{holder: "shared", reason: "ClaimedByAnotherTenant"},
		{holder: "own", readErr: errors.New("cannot read claim"), reason: "GetFailed"},
	} {
		t.Run(tc.reason, func(t *testing.T) {
			g := NewWithT(t)
			policy := newActiveAccessPolicy(t, ownTenantNS)
			legacy := newPreexistingAuthPolicy("maas-auth-llm", "models", "llm", nil)
			g.Expect(policy.Create(t.Context(), legacy)).To(Succeed())
			g.Expect(policy.Create(t.Context(), newMaaSAPIEndpointSlice(policy.InfraNamespace, tenantreconcile.MaaSAPIServiceName("own"), true))).To(Succeed())
			g.Expect(policy.Create(t.Context(), gatewayClaim(tenantreconcile.DefaultAITenantNamespace, ownGateway, tc.holder))).To(Succeed())
			policy.claimErr = tc.readErr

			_, err := policy.Reconcile(t.Context(), policy.req)

			if tc.readErr != nil {
				g.Expect(err).To(MatchError(tc.readErr))
			} else {
				g.Expect(err).NotTo(HaveOccurred())
			}
			status := policy.status()
			err = policy.Get(t.Context(), client.ObjectKeyFromObject(legacy), legacy)
			if tc.reason == "Enforced" {
				g.Expect(status.Phase).To(Equal(maasv1alpha1.PhaseActive))
				assertCondition(t, status.Conditions, "AccessEnforced", metav1.ConditionTrue, tc.reason)
				g.Expect(apierrors.IsNotFound(err)).To(BeTrue())
			} else {
				g.Expect(status.Phase).To(Equal(maasv1alpha1.PhasePending))
				assertCondition(t, status.Conditions, "AccessEnforced", metav1.ConditionUnknown, tc.reason)
				g.Expect(err).NotTo(HaveOccurred())
			}
		})
	}
}

func TestMaaSAuthPolicyReconciler_GatewayClaimEvidence(t *testing.T) {
	for _, tc := range []struct {
		name    string
		uid     types.UID
		readErr error
	}{
		{name: "current holder", uid: "current"},
		{name: "recreated tenant", uid: "previous"},
		{name: "claim read failed", uid: "current", readErr: errors.New("cannot read claim")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := NewWithT(t)
			policy := newActiveAccessPolicy(t, ownTenantNS)
			tenant := &maasv1alpha1.AITenant{}
			g.Expect(policy.Get(t.Context(), client.ObjectKey{Namespace: tenantreconcile.DefaultAITenantNamespace, Name: "own"}, tenant)).To(Succeed())
			tenant.UID = "current"
			g.Expect(policy.Update(t.Context(), tenant)).To(Succeed())
			claim := gatewayClaim(tenant.Namespace, ownGateway, tenant.Name)
			owner := metav1.NewControllerRef(tenant, maasv1alpha1.GroupVersion.WithKind(maasv1alpha1.AITenantKind))
			owner.UID = tc.uid
			claim.OwnerReferences = []metav1.OwnerReference{*owner}
			g.Expect(policy.Create(t.Context(), claim)).To(Succeed())
			policy.claimErr = tc.readErr

			// A caller that already read the policy must still verify the claim.
			gatewayPolicy, err := getGatewayPolicy(t.Context(), policy.Client, ownGatewayPolicy)
			g.Expect(err).NotTo(HaveOccurred())
			access, accessErr := policy.gatewayAccess(t.Context(), ownTenantNS, ownGateway, gatewayPolicy)
			_, err = policy.Reconcile(t.Context(), policy.req)

			status := policy.status()
			if tc.readErr == nil && owner.UID == tenant.UID {
				g.Expect(status.Phase).To(Equal(maasv1alpha1.PhaseActive))
				g.Expect(accessErr).NotTo(HaveOccurred())
				g.Expect(access.Status).To(Equal(metav1.ConditionTrue))
				g.Expect(err).NotTo(HaveOccurred())
				assertCondition(t, status.Conditions, "AccessEnforced", metav1.ConditionTrue, "Enforced")
			} else {
				g.Expect(status.Phase).To(Equal(maasv1alpha1.PhasePending))
				g.Expect(accessErr).To(HaveOccurred())
				g.Expect(access.Status).To(Equal(metav1.ConditionUnknown))
				g.Expect(access.Reason).To(Equal("GetFailed"))
				g.Expect(err).To(HaveOccurred())
				assertCondition(t, status.Conditions, "AccessEnforced", metav1.ConditionUnknown, "GetFailed")
			}
		})
	}
}

func TestMaaSAuthPolicyReconciler_FailureDuringEnforcementWindow(t *testing.T) {
	g := NewWithT(t)
	policy := newActiveAccessPolicy(t, ownTenantNS)
	clock := clocktesting.NewFakeClock(policy.clock.Now())
	policy.clock = clock
	policy.report(reportedStatus{accepted: "True", enforced: "False", reason: "Unknown", since: enforcementConfirmTimeout - time.Second}, nil)
	policy.legacyErr = errors.New("cannot read legacy policy")

	result, err := policy.Reconcile(t.Context(), policy.req)

	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(result.RequeueAfter).To(Equal(time.Second))
	status := policy.status()
	g.Expect(status.Phase).To(Equal(maasv1alpha1.PhaseFailed))
	assertCondition(t, status.Conditions, "AccessEnforced", metav1.ConditionUnknown, "EnforcementUnconfirmed")

	// Once the deadline passes the original error can drive the retry again.
	clock.Step(time.Second)
	_, err = policy.Reconcile(t.Context(), policy.req)
	g.Expect(err).To(MatchError(policy.legacyErr))
	assertCondition(t, policy.status().Conditions, "AccessEnforced", metav1.ConditionFalse, "NotEnforced")
}

// TestMaaSAuthPolicyReconciler_WaitingPassReads checks that a waiting pass batches
// legacy policy reads for models in the same namespace.
func TestMaaSAuthPolicyReconciler_WaitingPassReads(t *testing.T) {
	g := NewWithT(t)

	// given
	policy := newActiveAccessPolicy(t, ownTenantNS)
	g.Expect(policy.Create(t.Context(), newMaaSModelRef("second", "models", "ExternalModel", "second"))).To(Succeed())
	g.Expect(policy.Create(t.Context(), newHTTPRoute("maas-second", "models"))).To(Succeed())
	parent := &maasv1alpha1.MaaSAuthPolicy{}
	g.Expect(policy.Get(t.Context(), policy.req.NamespacedName, parent)).To(Succeed())
	parent.Spec.ModelRefs = append(parent.Spec.ModelRefs, maasv1alpha1.ModelRef{Name: "second", Namespace: "models"})
	g.Expect(policy.Update(t.Context(), parent)).To(Succeed())
	policy.report(reportedStatus{accepted: "True", enforced: "False", reason: "Unknown"}, nil)
	policy.reads = nil
	policy.lists = nil
	policy.metadataReads = nil

	// when
	_, err := policy.Reconcile(t.Context(), policy.req)

	// then
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(policy.status().Phase).To(Equal(maasv1alpha1.PhasePending))
	g.Expect(policy.reads).To(HaveEach(ownGatewayPolicy))
	g.Expect(len(policy.reads)).To(BeNumerically("<=", 2))
	g.Expect(policy.lists).To(ConsistOf("models", "models"))
	g.Expect(policy.metadataReads).To(BeEmpty())
}

// TestMaaSAuthPolicyReconciler_AccessEnforcedRemoved covers a namespace that is no tenant any
// more: nothing would correct the condition there.
func TestMaaSAuthPolicyReconciler_AccessEnforcedRemoved(t *testing.T) {
	g := NewWithT(t)

	// given
	policy := newActiveAccessPolicy(t, ownTenantNS)
	g.Expect(policy.Update(t.Context(), &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ownTenantNS}})).To(Succeed())

	// when
	_, err := policy.Reconcile(t.Context(), policy.req)

	// then
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(apimeta.FindStatusCondition(policy.status().Conditions, "AccessEnforced")).To(BeNil())
}

// TestMaaSAuthPolicyReconciler_ConflictCheckedWhilePending keeps ConflictingAuthPolicy up to
// date while a policy waits for enforcement.
func TestMaaSAuthPolicyReconciler_ConflictCheckedWhilePending(t *testing.T) {
	g := NewWithT(t)

	// given
	policy := newActiveAccessPolicy(t, ownTenantNS)

	// when
	policy.report(reportedStatus{accepted: "True", enforced: "False", reason: "Overridden"}, nil)
	g.Expect(policy.Create(t.Context(), newRogueAuthPolicy("other", "models", "maas-llm"))).To(Succeed())
	_, err := policy.Reconcile(t.Context(), policy.req)

	// then
	g.Expect(err).NotTo(HaveOccurred())
	status := policy.status()
	g.Expect(status.Phase).To(Equal(maasv1alpha1.PhasePending))
	assertCondition(t, status.Conditions, ConditionConflictingAuthPolicy, metav1.ConditionTrue, "ConflictDetected")
}

// TestMaaSAuthPolicyReconciler_AccessEnforcedSource shows that AccessEnforced follows the
// injected source, and that Ready does not.
func TestMaaSAuthPolicyReconciler_AccessEnforcedSource(t *testing.T) {
	g := NewWithT(t)

	// given
	policy := newActiveAccessPolicy(t, sharedTenantNS)
	want := enforcement{Status: metav1.ConditionFalse, Reason: "FromSource", Message: "said the source", RetryAfter: time.Minute}
	var asked maasv1alpha1.TenantGatewayRef
	policy.accessEnforced = func(_ context.Context, gateway maasv1alpha1.TenantGatewayRef) (enforcement, error) {
		asked = gateway
		return want, nil
	}

	// when
	result, err := policy.Reconcile(t.Context(), policy.req)

	// then
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(asked).To(Equal(maasv1alpha1.TenantGatewayRef{Namespace: accessGatewayNS, Name: "maas-default-gateway"}))
	g.Expect(result.RequeueAfter).To(Equal(want.RetryAfter))
	status := policy.status()
	g.Expect(status.Phase).To(Equal(maasv1alpha1.PhaseActive))
	assertCondition(t, status.Conditions, "AccessEnforced", want.Status, want.Reason)
	access := apimeta.FindStatusCondition(status.Conditions, "AccessEnforced")
	g.Expect(access.Message).To(Equal(want.Message))
	g.Expect(access.ObservedGeneration).To(Equal(int64(7)))
}

// An informer that lost its watch reports a policy that was deleted and created again as an update.
func TestMaaSAuthPolicyChanged(t *testing.T) {
	for name, tc := range map[string]struct {
		mutate func(*maasv1alpha1.MaaSAuthPolicy)
		want   bool
	}{
		"status write":                 {mutate: func(p *maasv1alpha1.MaaSAuthPolicy) { p.Status.Phase = maasv1alpha1.PhaseActive }},
		"spec change":                  {mutate: func(p *maasv1alpha1.MaaSAuthPolicy) { p.Generation++ }, want: true},
		"deletion":                     {mutate: func(p *maasv1alpha1.MaaSAuthPolicy) { p.DeletionTimestamp = new(metav1.Now()) }, want: true},
		"replacement, same generation": {mutate: func(p *maasv1alpha1.MaaSAuthPolicy) { p.UID = "recreated" }, want: true},
	} {
		t.Run(name, func(t *testing.T) {
			before := &maasv1alpha1.MaaSAuthPolicy{ObjectMeta: metav1.ObjectMeta{Name: "one", UID: "original", Generation: 1}}
			after := before.DeepCopy()
			tc.mutate(after)
			NewWithT(t).Expect(maasAuthPolicyChanged(event.UpdateEvent{ObjectOld: before, ObjectNew: after})).To(Equal(tc.want))
		})
	}
}

// TestMaaSAuthPolicyReconciler_MapGatewayAuthPolicy limits an event to the tenants on the Gateway.
// The default tenant holds the claim on the default Gateway, and the others share it.
func TestMaaSAuthPolicyReconciler_MapGatewayAuthPolicy(t *testing.T) {
	for name, tc := range map[string]struct {
		policy        client.ObjectKey
		wantNamespace string
	}{
		"default Gateway":                  {policy: sharedGatewayPolicy, wantNamespace: sharedTenantNS},
		"tenant Gateway":                   {policy: ownGatewayPolicy, wantNamespace: ownTenantNS},
		"same name in another namespace":   {policy: client.ObjectKey{Namespace: "models", Name: ownGatewayPolicy.Name}},
		"another policy in that namespace": {policy: client.ObjectKey{Namespace: accessGatewayNS, Name: "other"}},
	} {
		t.Run(name, func(t *testing.T) {
			r := newActiveAccessPolicy(t, ownTenantNS)
			defaultGateway := maasv1alpha1.TenantGatewayRef{Namespace: r.GatewayNamespace, Name: r.GatewayName}
			NewWithT(t).Expect(r.Create(t.Context(), gatewayClaim(tenantreconcile.DefaultAITenantNamespace, defaultGateway, tenantreconcile.DefaultAITenantName))).To(Succeed())

			requests := r.mapAuthPolicyToMaaSAuthPolicies(t.Context(), newReadyGatewayAuthPolicy(tc.policy.Namespace, tc.policy.Name))

			var want []ctrl.Request
			if tc.wantNamespace != "" {
				want = []ctrl.Request{
					{NamespacedName: client.ObjectKey{Namespace: tc.wantNamespace, Name: "one"}},
					{NamespacedName: client.ObjectKey{Namespace: tc.wantNamespace, Name: "two"}},
				}
			}
			NewWithT(t).Expect(requests).To(ConsistOf(want))
		})
	}
}

func gatewayClaim(namespace string, gateway maasv1alpha1.TenantGatewayRef, holder string) *corev1.ConfigMap {
	return &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{
		Namespace:   namespace,
		Name:        gatewayClaimName(gateway),
		Annotations: map[string]string{aitenantNameAnnotation: holder, aitenantNamespaceAnnotation: namespace},
	}, Data: map[string]string{"gatewayNamespace": gateway.Namespace, "gatewayName": gateway.Name}}
}

// TestMaaSAuthPolicyReconciler_MapClaimedGatewayAuthPolicy covers two tenants on one Gateway. Each
// would answer the event with a write of its own.
func TestMaaSAuthPolicyReconciler_MapClaimedGatewayAuthPolicy(t *testing.T) {
	for name, tc := range map[string]struct {
		holder         string
		wantNamespaces []string
	}{
		"claimed by one":     {holder: "own", wantNamespaces: []string{ownTenantNS}},
		"claimed by another": {holder: "shared", wantNamespaces: []string{sharedTenantNS}},
		"not claimed":        {wantNamespaces: []string{ownTenantNS, sharedTenantNS}},
	} {
		t.Run(name, func(t *testing.T) {
			g := NewWithT(t)

			// given
			r := newActiveAccessPolicy(t, ownTenantNS)
			r.AITenantNamespace = "infra"
			tenant := &maasv1alpha1.AITenant{}
			g.Expect(r.Get(t.Context(), client.ObjectKey{Namespace: tenantreconcile.DefaultAITenantNamespace, Name: "shared"}, tenant)).To(Succeed())
			tenant.Status.GatewayRef.Name = "own-gateway"
			g.Expect(r.Update(t.Context(), tenant)).To(Succeed())
			if tc.holder != "" {
				g.Expect(r.Create(t.Context(), gatewayClaim("infra", tenant.Status.GatewayRef, tc.holder))).To(Succeed())
			}

			// when
			requests := r.mapAuthPolicyToMaaSAuthPolicies(t.Context(), newReadyGatewayAuthPolicy(ownGatewayPolicy.Namespace, ownGatewayPolicy.Name))

			// then
			var want []ctrl.Request
			for _, ns := range tc.wantNamespaces {
				want = append(want,
					ctrl.Request{NamespacedName: client.ObjectKey{Namespace: ns, Name: "one"}},
					ctrl.Request{NamespacedName: client.ObjectKey{Namespace: ns, Name: "two"}})
			}
			g.Expect(requests).To(ConsistOf(want))
		})
	}
}

// accessPolicy is one MaaSAuthPolicy of accessFixture with its reconciler on a fake client.
type accessPolicy struct {
	*MaaSAuthPolicyReconciler

	t             *testing.T
	req           ctrl.Request
	reads         []client.ObjectKey // full AuthPolicy reads
	metadataReads []client.ObjectKey
	lists         []string // namespaces of AuthPolicy lists
	legacyErr     error
	claimErr      error
	readErr       error // returned for every read of an AuthPolicy when set
	writeErr      error // returned for every create and update of one when set
}

func isAuthPolicy(obj client.Object) bool {
	return obj.GetObjectKind().GroupVersionKind() == authPolicyGVK
}

// newActiveAccessPolicy reconciles a policy until it is Active behind an enforced gateway policy.
func newActiveAccessPolicy(t *testing.T, namespace string) *accessPolicy {
	t.Helper()
	g := NewWithT(t)

	policy := &accessPolicy{t: t, req: ctrl.Request{NamespacedName: client.ObjectKey{Namespace: namespace, Name: "one"}}}
	policy.MaaSAuthPolicyReconciler = accessReconciler(fake.NewClientBuilder().
		WithScheme(scheme).
		WithRESTMapper(testRESTMapper()).
		WithObjects(append(accessNamespaces(), accessFixture()...)...).
		WithObjects(sharedGatewayAuthPolicy()).
		WithStatusSubresource(&maasv1alpha1.MaaSAuthPolicy{}).
		WithInterceptorFuncs(interceptor.Funcs{
			List: func(ctx context.Context, c client.WithWatch, objs client.ObjectList, opts ...client.ListOption) error {
				if objs.GetObjectKind().GroupVersionKind().Kind == "AuthPolicyList" {
					policy.lists = append(policy.lists, (&client.ListOptions{}).ApplyOptions(opts).Namespace)
				}
				return c.List(ctx, objs, opts...)
			},
			Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
				if key.Name == gatewayClaimName(ownGateway) && policy.claimErr != nil {
					return policy.claimErr
				}
				if _, metadata := obj.(*metav1.PartialObjectMetadata); metadata {
					policy.metadataReads = append(policy.metadataReads, key)
					if policy.legacyErr != nil {
						return policy.legacyErr
					}
					return c.Get(ctx, key, obj, opts...)
				}
				if isAuthPolicy(obj) {
					policy.reads = append(policy.reads, key)
					if policy.readErr != nil {
						return policy.readErr
					}
				}
				return c.Get(ctx, key, obj, opts...)
			},
			Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
				if isAuthPolicy(obj) && policy.writeErr != nil {
					return policy.writeErr
				}
				return c.Create(ctx, obj, opts...)
			},
			Update: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
				if isAuthPolicy(obj) && policy.writeErr != nil {
					return policy.writeErr
				}
				return c.Update(ctx, obj, opts...)
			},
		}).
		Build(), scheme)
	policy.clock = clocktesting.NewFakeClock(time.Now().Truncate(time.Second))

	_, err := policy.Reconcile(t.Context(), policy.req)
	g.Expect(err).NotTo(HaveOccurred())
	policy.report(reportedEnforced, nil)
	_, err = policy.Reconcile(t.Context(), policy.req)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(policy.status().Phase).To(Equal(maasv1alpha1.PhaseActive))
	return policy
}

// report writes status and annotations to the gateway policy of the tenant.
func (p *accessPolicy) report(status reportedStatus, annotations map[string]string) {
	p.t.Helper()
	g := NewWithT(p.t)

	key := ownGatewayPolicy
	if p.req.Namespace == sharedTenantNS {
		key = sharedGatewayPolicy
	}
	gatewayPolicy, err := getGatewayPolicy(p.t.Context(), p.Client, key)
	g.Expect(err).NotTo(HaveOccurred())
	gatewayPolicy.SetAnnotations(annotations)
	status.applyTo(gatewayPolicy, p.clock.Now())
	g.Expect(p.Update(p.t.Context(), gatewayPolicy)).To(Succeed())
}

func (p *accessPolicy) status() maasv1alpha1.MaaSAuthPolicyStatus {
	p.t.Helper()
	policy := &maasv1alpha1.MaaSAuthPolicy{}
	NewWithT(p.t).Expect(p.Get(p.t.Context(), p.req.NamespacedName, policy)).To(Succeed())
	return policy.Status
}
