package maas

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-logr/logr"
	aigatewayv1alpha1 "github.com/opendatahub-io/ai-gateway-controller/api/aigateway/v1alpha1"
	aiguardrail "github.com/opendatahub-io/ai-gateway-controller/pkg/guardrail"
	corev1 "k8s.io/api/core/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/util/workqueue"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/config"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
	"sigs.k8s.io/controller-runtime/pkg/manager"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"
	gatewayapiv1 "sigs.k8s.io/gateway-api/apis/v1"

	maasv1alpha1 "github.com/opendatahub-io/models-as-a-service/maas-controller/api/maas/v1alpha1"
	"github.com/opendatahub-io/models-as-a-service/maas-controller/pkg/platform/tenantreconcile"

	. "github.com/onsi/gomega"
)

const (
	startupTenantNS  = tenantreconcile.DefaultAITenantName
	startupGatewayNS = "openshift-ingress"
	startupGateway   = "maas-default-gateway"
)

// startupObjects is a default tenant on the default Gateway. The gold subscription requires the
// check of the guardrail "gold", the silver one the check of the guardrail "silver".
func startupObjects() []client.Object {
	gateway := maasv1alpha1.TenantGatewayRef{Namespace: startupGatewayNS, Name: startupGateway}
	objs := []client.Object{
		&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: startupTenantNS, Labels: map[string]string{tenantreconcile.LabelManagedByAITenant: "true"}}},
		&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: tenantreconcile.DefaultAITenantNamespace}},
		&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: startupGatewayNS}},
		&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "llm"}},
		&gatewayapiv1.Gateway{ObjectMeta: metav1.ObjectMeta{Name: gateway.Name, Namespace: gateway.Namespace}},
		&maasv1alpha1.AITenant{
			ObjectMeta: metav1.ObjectMeta{Name: tenantreconcile.DefaultAITenantName, Namespace: tenantreconcile.DefaultAITenantNamespace},
			Status:     maasv1alpha1.AITenantStatus{Phase: "Active", TenantNamespace: startupTenantNS, GatewayRef: gateway},
		},
		&maasv1alpha1.MaasTenantConfig{ObjectMeta: metav1.ObjectMeta{
			Name: maasv1alpha1.MaasTenantConfigInstanceName, Namespace: startupTenantNS,
			Labels: map[string]string{
				tenantreconcile.LabelManagedByAITenant: "true",
				tenantreconcile.LabelTenantName:        tenantreconcile.DefaultAITenantName,
				tenantreconcile.LabelTenantNamespace:   startupTenantNS,
			},
			Annotations: map[string]string{
				tenantreconcile.AnnotationAITenantName:      tenantreconcile.DefaultAITenantName,
				tenantreconcile.AnnotationAITenantNamespace: tenantreconcile.DefaultAITenantNamespace,
			},
		}},
		newMaaSAuthPolicy("access", startupTenantNS, "team", maasv1alpha1.ModelRef{Name: "gold", Namespace: "llm"}),
	}
	return append(objs, append(subscriptionObjects("gold"), subscriptionObjects("silver")...)...)
}

// subscriptionObjects is a subscription that requires the check of the guardrail with its name.
func subscriptionObjects(name string) []client.Object {
	model := newMaaSModelRef(name, "llm", "ExternalModel", name)
	model.Status.ResolvedTenantRef = tenantreconcile.DefaultAITenantName
	subscription := newMaaSSubscription(name, startupTenantNS, "team", name, 100)
	subscription.Spec.ModelRefs[0].Namespace = "llm"
	subscription.Spec.Guardrails = testGuardrailAttachments(name)
	return []client.Object{model, subscription, testGuardrailPolicy(startupTenantNS, name)}
}

func startupScheme() *runtime.Scheme {
	s := runtime.NewScheme()
	utilruntime.Must(clientgoscheme.AddToScheme(s))
	utilruntime.Must(apiextensionsv1.AddToScheme(s))
	utilruntime.Must(gatewayapiv1.Install(s))
	utilruntime.Must(maasv1alpha1.AddToScheme(s))
	utilruntime.Must(aigatewayv1alpha1.AddToScheme(s))
	return s
}

func startupReconciler(c client.Client) *MaaSAuthPolicyReconciler {
	return &MaaSAuthPolicyReconciler{
		Client: c, Scheme: c.Scheme(), InfraNamespace: celTestInfraNamespace,
		GatewayNamespace: startupGatewayNS, GatewayName: startupGateway,
		TenantNamespace: startupTenantNS, TenantNamespaceDiscoveryEnabled: true,
	}
}

func startupGatewayPolicy(ctx context.Context, g Gomega, c client.Client) *unstructured.Unstructured {
	policy := &unstructured.Unstructured{}
	policy.SetGroupVersionKind(schema.GroupVersionKind{Group: "kuadrant.io", Version: "v1", Kind: "AuthPolicy"})
	g.Expect(c.Get(ctx, client.ObjectKey{Namespace: startupGatewayNS, Name: maasGatewayAuthPolicyName}, policy)).To(Succeed())
	return policy
}

// sendRequest sends a request of a subscription through the policy. ai-gateway-controller runs the
// check only when the request carries the check's header with the value "true".
func sendRequest(t *testing.T, policy *unstructured.Unstructured, subscription string, request gatewayRequest) (outcome gatewayOutcome, checked bool) {
	t.Helper()
	info := celTestSubscriptionInfo()
	info["selectedGuardrailChecks"] = map[string]any{aiguardrail.CheckID(startupTenantNS, subscription, "pii"): true}
	outcome = newAuthorinoGateway(t, requiredMap(policy.Object, "spec"), maasAPIReplies{
		validateEndpoint: celTestAPIKeyValidation("team"), selectEndpoint: info,
	}).evaluateUnchecked(t, request)
	return outcome, outcome.headers[aiguardrail.CheckHeaderName(startupTenantNS, subscription, "pii")] == "true"
}

func goldChecked(t *testing.T, policy *unstructured.Unstructured) bool {
	t.Helper()
	_, checked := sendRequest(t, policy, "gold", apiKeyRequest(celTestModelPath))
	return checked
}

func startupClient() client.WithWatch {
	return fake.NewClientBuilder().WithScheme(startupScheme()).WithObjects(startupObjects()...).
		WithStatusSubresource(&maasv1alpha1.MaaSAuthPolicy{}).Build()
}

// The states in which the silver guardrail doesn't resolve.
var (
	silverMissing = func(ctx context.Context, g Gomega, c client.WithWatch) client.Client {
		g.Expect(c.Delete(ctx, testGuardrailPolicy(startupTenantNS, "silver"))).To(Succeed())
		return c
	}
	silverRefused = func(ctx context.Context, g Gomega, c client.WithWatch) client.Client {
		updateSilver(ctx, g, c, func(silver *aigatewayv1alpha1.AIGuardrail) {
			silver.Status.Conditions[0].Status = metav1.ConditionFalse
		})
		return c
	}
	silverEdited = func(ctx context.Context, g Gomega, c client.WithWatch) client.Client {
		updateSilver(ctx, g, c, func(silver *aigatewayv1alpha1.AIGuardrail) { silver.Generation++ })
		return c
	}
	silverKindMissing = func(_ context.Context, _ Gomega, c client.WithWatch) client.Client {
		return failSilver(c, &apimeta.NoKindMatchError{GroupKind: aigatewayv1alpha1.GroupVersion.WithKind("AIGuardrail").GroupKind()})
	}
	silverUnreadable = func(_ context.Context, _ Gomega, c client.WithWatch) client.Client {
		return failSilver(c, errors.New("read timed out"))
	}
)

func failSilver(c client.WithWatch, err error) client.Client {
	return interceptor.NewClient(c, interceptor.Funcs{Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
		if _, ok := obj.(*aigatewayv1alpha1.AIGuardrail); ok && key.Name == "silver" {
			return err
		}
		return c.Get(ctx, key, obj, opts...)
	}})
}

func updateSilver(ctx context.Context, g Gomega, c client.Client, change func(*aigatewayv1alpha1.AIGuardrail)) {
	silver := &aigatewayv1alpha1.AIGuardrail{}
	g.Expect(c.Get(ctx, client.ObjectKey{Namespace: startupTenantNS, Name: "silver"}, silver)).To(Succeed())
	change(silver)
	g.Expect(c.Update(ctx, silver)).To(Succeed())
}

// The gateway policies that a previous controller can leave.
var (
	currentPolicy = func(ctx context.Context, g Gomega, r *MaaSAuthPolicyReconciler) {
		_, err := r.reconcileGatewayAuthPolicy(ctx, logr.Discard(), nil, false, startupTenantNS, "", startupGatewayNS, startupGateway)
		g.Expect(err).NotTo(HaveOccurred())
	}
	policyWithoutChecks = func(ctx context.Context, g Gomega, r *MaaSAuthPolicyReconciler) {
		_, err := r.reconcileGatewayAuthPolicyWithHeaders(ctx, logr.Discard(), nil, false, startupTenantNS, "", startupGatewayNS, startupGateway, nil)
		g.Expect(err).NotTo(HaveOccurred())
	}
	optedOutPolicy = func(ctx context.Context, g Gomega, r *MaaSAuthPolicyReconciler) {
		currentPolicy(ctx, g, r)
		policy := startupGatewayPolicy(ctx, g, r.Client)
		policy.SetAnnotations(map[string]string{ManagedByODHOperator: "false"})
		g.Expect(r.Update(ctx, policy)).To(Succeed())
	}
)

// Whatever happens to the silver guardrail, requests of the gold subscription keep their check.
func TestStartupSync(t *testing.T) {
	externalModel := func() client.Object {
		model := &unstructured.Unstructured{Object: map[string]any{"spec": map[string]any{
			"externalProviderRefs": []any{map[string]any{"apiFormat": "messages"}},
		}}}
		model.SetGroupVersionKind(inferenceExternalModelGVK)
		model.SetName("claude")
		model.SetNamespace("llm")
		return model
	}

	tests := []struct {
		name string
		// policy is what the previous controller left, nil for a first install.
		policy func(context.Context, Gomega, *MaaSAuthPolicyReconciler)
		// silver breaks the guardrail of the silver subscription before the start.
		silver func(context.Context, Gomega, client.WithWatch) client.Client
		// messagesModel adds an ExternalModel that needs the x-api-key header before the start.
		messagesModel bool

		wantUnchanged bool
		wantXAPIKey   bool
		// wantSilver is false when a request that selects the silver check is denied.
		wantSilver bool
	}{
		{name: "current policy", policy: currentPolicy, wantUnchanged: true, wantSilver: true},
		{name: "current policy, guardrail missing", policy: currentPolicy, silver: silverMissing},
		{name: "current policy, guardrail refused", policy: currentPolicy, silver: silverRefused},
		{name: "current policy, AIGuardrail not installed", policy: currentPolicy, silver: silverKindMissing},
		{name: "current policy, guardrail edited", policy: currentPolicy, silver: silverEdited, wantUnchanged: true, wantSilver: true},
		{name: "current policy, guardrail unreadable", policy: currentPolicy, silver: silverUnreadable, wantUnchanged: true, wantSilver: true},
		{name: "x-api-key is needed now", policy: currentPolicy, messagesModel: true, wantXAPIKey: true, wantSilver: true},
		{name: "x-api-key is needed now, guardrail missing", policy: currentPolicy, silver: silverMissing, messagesModel: true, wantXAPIKey: true},
		{name: "policy without checks", policy: policyWithoutChecks, wantSilver: true},
		{name: "policy without checks, guardrail missing", policy: policyWithoutChecks, silver: silverMissing},
		{name: "policy without checks, guardrail edited", policy: policyWithoutChecks, silver: silverEdited},
		{name: "policy without checks, guardrail unreadable", policy: policyWithoutChecks, silver: silverUnreadable},
		{name: "first install", wantSilver: true},
		{name: "first install, guardrail missing", silver: silverMissing},
		{name: "opted out", policy: optedOutPolicy, silver: silverMissing, messagesModel: true, wantUnchanged: true, wantSilver: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			g := NewWithT(t)
			ctx := t.Context()

			// given
			c := startupClient()
			r := startupReconciler(c)
			before := &unstructured.Unstructured{}
			if tt.policy != nil {
				tt.policy(ctx, g, r)
				before = startupGatewayPolicy(ctx, g, c)
			}
			if tt.silver != nil {
				r.Client = tt.silver(ctx, g, c)
			}
			if tt.messagesModel {
				g.Expect(c.Create(ctx, externalModel())).To(Succeed())
			}

			// when
			err := r.syncDefaultGatewayAuthPolicyForXAPIKeyDiscovery(ctx, logr.Discard())

			// then
			after := startupGatewayPolicy(ctx, g, c)
			outcome, checked := sendRequest(t, after, "gold", apiKeyRequest(celTestModelPath))
			g.Expect(outcome.allowed).To(BeTrue(), outcome.body)
			g.Expect(checked).To(BeTrue(), "a request of the gold subscription is sent with its check")
			outcome, _ = sendRequest(t, after, "silver", apiKeyRequest(celTestModelPath))
			g.Expect(outcome.allowed).To(Equal(tt.wantSilver), "a request that selects the silver check")
			if !tt.wantSilver {
				g.Expect(outcome.deniedBy).To(Equal("guardrail-checks-known"))
			}
			outcome, _ = sendRequest(t, after, "gold", xAPIKeyRequest(celTestModelPath))
			g.Expect(outcome.allowed).To(Equal(tt.wantXAPIKey), "x-api-key is accepted")
			if tt.wantUnchanged {
				g.Expect(after.GetResourceVersion()).To(Equal(before.GetResourceVersion()), "the policy was written")
			}
			switch {
			case tt.silver == nil:
				g.Expect(err).NotTo(HaveOccurred())
			case tt.policy != nil:
				g.Expect(err).To(MatchError(errGuardrailsUnresolved))
			}
		})
	}
}

// Without the tenant neither the guardrails nor the rest of the policy can be rendered.
func TestStartupSyncTenantUnreadable(t *testing.T) {
	for _, installed := range []bool{true, false} {
		t.Run(fmt.Sprintf("policy exists %v", installed), func(t *testing.T) {
			g := NewWithT(t)
			ctx := t.Context()

			// given
			c := startupClient()
			r := startupReconciler(c)
			if installed {
				currentPolicy(ctx, g, r)
			}
			g.Expect(c.Delete(ctx, &maasv1alpha1.AITenant{ObjectMeta: metav1.ObjectMeta{
				Name: tenantreconcile.DefaultAITenantName, Namespace: tenantreconcile.DefaultAITenantNamespace,
			}})).To(Succeed())

			// when
			err := r.syncDefaultGatewayAuthPolicyForXAPIKeyDiscovery(ctx, logr.Discard())

			// then an existing policy stays, and a new one denies requests that need a check
			if installed {
				g.Expect(err).To(MatchError(errGuardrailsUnresolved))
			}
			outcome, checked := sendRequest(t, startupGatewayPolicy(ctx, g, c), "gold", apiKeyRequest(celTestModelPath))
			g.Expect(outcome.allowed).To(Equal(installed))
			g.Expect(checked).To(Equal(installed))
		})
	}
}

// A MaaSAuthPolicy pass can write the policy while the sync collects the guardrails.
func TestStartupSyncDoesNotReplaceNewerPolicy(t *testing.T) {
	g := NewWithT(t)
	ctx := t.Context()

	// given a subscription that is added and rendered when the sync reads the first guardrail
	c := startupClient()
	currentPolicy(ctx, g, startupReconciler(c))
	added := false
	r := startupReconciler(interceptor.NewClient(c, interceptor.Funcs{Get: func(ctx context.Context, inner client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
		if _, ok := obj.(*aigatewayv1alpha1.AIGuardrail); ok && !added {
			added = true
			for _, obj := range subscriptionObjects("bronze") {
				g.Expect(c.Create(ctx, obj)).To(Succeed())
			}
			currentPolicy(ctx, g, startupReconciler(c))
		}
		return inner.Get(ctx, key, obj, opts...)
	}}))

	// when
	_ = r.syncDefaultGatewayAuthPolicyForXAPIKeyDiscovery(ctx, logr.Discard())

	// then
	g.Expect(added).To(BeTrue())
	policy := startupGatewayPolicy(ctx, g, c)
	_, checked := sendRequest(t, policy, "bronze", apiKeyRequest(celTestModelPath))
	g.Expect(checked).To(BeTrue(), "a request of the added subscription is sent with its check")
}

// ai-gateway-controller has to accept a guardrail again after every edit. Only its verdict, not the
// time until then, may rewrite the policy.
func TestGatewayPolicyWritesOnGuardrailChange(t *testing.T) {
	g := NewWithT(t)
	ctx := t.Context()

	// given
	c := startupClient()
	r := startupReconciler(c)
	currentPolicy(ctx, g, r)
	verdict := func(status metav1.ConditionStatus) func(*aigatewayv1alpha1.AIGuardrail) {
		return func(silver *aigatewayv1alpha1.AIGuardrail) {
			silver.Status.Conditions[0].Status = status
			silver.Status.Conditions[0].ObservedGeneration = silver.Generation
		}
	}
	edit := func(silver *aigatewayv1alpha1.AIGuardrail) { silver.Generation++ }

	for _, step := range []struct {
		name      string
		change    func(*aigatewayv1alpha1.AIGuardrail)
		wantWrite bool
	}{
		{name: "edited", change: edit},
		{name: "accepted again", change: verdict(metav1.ConditionTrue)},
		{name: "edited to a refused provider", change: edit},
		{name: "refused", change: verdict(metav1.ConditionFalse), wantWrite: true},
		{name: "still refused", change: func(*aigatewayv1alpha1.AIGuardrail) {}},
		{name: "edited back", change: edit},
		{name: "accepted", change: verdict(metav1.ConditionTrue), wantWrite: true},
	} {
		before := startupGatewayPolicy(ctx, g, c)

		// when
		updateSilver(ctx, g, c, step.change)
		_, _ = r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKey{Namespace: startupTenantNS, Name: "access"}})

		// then
		after := startupGatewayPolicy(ctx, g, c)
		written := after.GetResourceVersion() != before.GetResourceVersion()
		g.Expect(written).To(Equal(step.wantWrite), "%s: the policy was written", step.name)
		g.Expect(goldChecked(t, after)).To(BeTrue(), step.name)
	}
}

// The next MaaSAuthPolicy grants access before the controller has written the policy again.
func TestLastPolicyDeletionKeepsChecks(t *testing.T) {
	g := NewWithT(t)
	ctx := t.Context()

	// given
	c := startupClient()
	r := startupReconciler(c)
	key := client.ObjectKey{Namespace: startupTenantNS, Name: "access"}
	_, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: key})
	g.Expect(err).NotTo(HaveOccurred())
	silverMissing(ctx, g, c)
	g.Expect(c.Delete(ctx, newMaaSAuthPolicy(key.Name, key.Namespace, "team"))).To(Succeed())

	// when
	_, err = r.Reconcile(ctx, ctrl.Request{NamespacedName: key})

	// then
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(apierrors.IsNotFound(c.Get(ctx, key, &maasv1alpha1.MaaSAuthPolicy{}))).To(BeTrue())
	after := startupGatewayPolicy(ctx, g, c)
	g.Expect(goldChecked(t, after)).To(BeTrue())
}

// The tenant reconcile runs every 5 minutes and also replaces a policy that was deleted.
func TestTenantReconcileCreatesPolicyWithChecks(t *testing.T) {
	for _, broken := range []bool{false, true} {
		t.Run(fmt.Sprintf("guardrail missing %v", broken), func(t *testing.T) {
			g := NewWithT(t)
			ctx := t.Context()

			// given
			c := startupClient()
			if broken {
				silverMissing(ctx, g, c)
			}
			tenants := &TenantReconciler{
				Client: c, Scheme: c.Scheme(), GatewayName: startupGateway, GatewayNamespace: startupGatewayNS,
				TenantNamespace: startupTenantNS, TenantNamespaceDiscoveryEnabled: true,
			}
			tenant := &maasv1alpha1.MaasTenantConfig{}
			g.Expect(c.Get(ctx, client.ObjectKey{Namespace: startupTenantNS, Name: maasv1alpha1.MaasTenantConfigInstanceName}, tenant)).To(Succeed())

			// when
			err := tenants.ensureGatewayManagementAuth(ctx, logr.Discard(), tenant)

			// then
			if !broken {
				g.Expect(err).NotTo(HaveOccurred())
			}
			g.Expect(goldChecked(t, startupGatewayPolicy(ctx, g, c))).To(BeTrue())
		})
	}
}

// The default tenant has its own Gateway here, so only the queued sync writes the default one.
func TestFallbackNamespaceQueuesDefaultGatewaySync(t *testing.T) {
	g := NewWithT(t)
	ctx := t.Context()

	// given
	c := startupClient()
	tenant := &maasv1alpha1.AITenant{}
	g.Expect(c.Get(ctx, client.ObjectKey{Namespace: tenantreconcile.DefaultAITenantNamespace, Name: tenantreconcile.DefaultAITenantName}, tenant)).To(Succeed())
	tenant.Status.GatewayRef.Name = "own-gateway"
	g.Expect(c.Update(ctx, tenant)).To(Succeed())
	const fallback = "unmanaged-tenant"
	for _, obj := range []client.Object{
		newDiscoveredTenantNamespace(fallback, "unmanaged"),
		&maasv1alpha1.MaasTenantConfig{ObjectMeta: metav1.ObjectMeta{Name: maasv1alpha1.MaasTenantConfigInstanceName, Namespace: fallback}},
		newMaaSAuthPolicy("fallback", fallback, "team", maasv1alpha1.ModelRef{Name: "gold", Namespace: "llm"}),
	} {
		g.Expect(c.Create(ctx, obj)).To(Succeed())
	}
	r := startupReconciler(c)
	r.ippGatewaySyncQueue = workqueue.NewTypedRateLimitingQueue(workqueue.DefaultTypedControllerRateLimiter[struct{}]())
	t.Cleanup(r.ippGatewaySyncQueue.ShutDown)

	// when
	_, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKey{Namespace: fallback, Name: "fallback"}})

	// then
	g.Expect(err).NotTo(HaveOccurred())
	g.Eventually(r.ippGatewaySyncQueue.Len).Should(Equal(1))
	g.Expect(r.syncDefaultGatewayAuthPolicyForXAPIKeyDiscovery(ctx, logr.Discard())).To(Succeed())
	g.Expect(goldChecked(t, startupGatewayPolicy(ctx, g, c))).To(BeTrue())
}

// heldManager starts plain runnables, such as the startup sync, only after release.
type heldManager struct {
	manager.Manager

	release  <-chan struct{}
	returned chan<- error
}

func (m heldManager) Add(r manager.Runnable) error {
	run, ok := r.(manager.RunnableFunc)
	if !ok {
		return m.Manager.Add(r)
	}
	return m.Manager.Add(manager.RunnableFunc(func(ctx context.Context) error {
		select {
		case <-m.release:
		case <-ctx.Done():
			return nil
		}
		err := run(ctx)
		m.returned <- err
		return err
	}))
}

// conflictOnce fails the first update of a gateway policy.
type conflictOnce struct {
	client.Client

	failed atomic.Bool
}

func (c *conflictOnce) Update(ctx context.Context, obj client.Object, opts ...client.UpdateOption) error {
	if obj.GetObjectKind().GroupVersionKind().Kind == "AuthPolicy" && !c.failed.Swap(true) {
		return apierrors.NewConflict(schema.GroupResource{Group: "kuadrant.io", Resource: "authpolicies"}, obj.GetName(), errors.New("changed in the meantime"))
	}
	return c.Client.Update(ctx, obj, opts...)
}

// The startup sync and the MaaSAuthPolicy passes start together. Here the sync runs last. A write
// that removes the checks shows in the generation even when a pass repairs it right away.
func TestStartupSyncAfterReconcileEnvtest(t *testing.T) {
	if os.Getenv("KUBEBUILDER_ASSETS") == "" {
		t.Skip("KUBEBUILDER_ASSETS is not set; run through make test")
	}
	t.Setenv("USE_EXISTING_CLUSTER", "false")
	g := NewWithT(t)
	ctx := t.Context()

	s := startupScheme()
	authPolicy := schema.GroupVersionKind{Group: "kuadrant.io", Version: "v1", Kind: "AuthPolicy"}
	env := &envtest.Environment{Scheme: s, CRDInstallOptions: envtest.CRDInstallOptions{
		Scheme: s,
		Paths:  []string{filepath.Join("..", "..", "..", "..", "deployment", "base", "maas-controller", "crd", "bases")},
		CRDs: []*apiextensionsv1.CustomResourceDefinition{
			schemalessCRD(schema.GroupVersionKind{Group: gatewayapiv1.GroupName, Version: "v1", Kind: "Gateway"}, "gateways"),
			schemalessCRD(schema.GroupVersionKind{Group: gatewayapiv1.GroupName, Version: "v1", Kind: "HTTPRoute"}, "httproutes"),
			schemalessCRD(aigatewayv1alpha1.GroupVersion.WithKind("AIGuardrail"), "aiguardrails"),
			schemalessCRD(authPolicy, "authpolicies"),
		},
	}}
	cfg, err := env.Start()
	g.Expect(err).NotTo(HaveOccurred())
	t.Cleanup(func() { _ = env.Stop() })
	c, err := client.New(cfg, client.Options{Scheme: s})
	g.Expect(err).NotTo(HaveOccurred())
	for _, obj := range startupObjects() {
		withStatus, _ := obj.DeepCopyObject().(client.Object)
		g.Expect(c.Create(ctx, obj)).To(Succeed())
		switch obj.(type) {
		case *maasv1alpha1.AITenant, *maasv1alpha1.MaaSModelRef, *aigatewayv1alpha1.AIGuardrail:
			withStatus.SetResourceVersion(obj.GetResourceVersion())
			g.Expect(c.Status().Update(ctx, withStatus)).To(Succeed())
		}
	}

	// startController starts the controller again. Its sync waits for release.
	startController := func(t *testing.T, wrap func(client.Client) client.Client, release <-chan struct{}) <-chan error {
		t.Helper()
		g := NewWithT(t)
		mgr, err := ctrl.NewManager(cfg, ctrl.Options{
			Scheme: s, Metrics: metricsserver.Options{BindAddress: "0"},
			Controller: config.Controller{SkipNameValidation: new(true)},
		})
		g.Expect(err).NotTo(HaveOccurred())
		returned := make(chan error, 2)
		g.Expect(startupReconciler(wrap(mgr.GetClient())).SetupWithManager(heldManager{Manager: mgr, release: release, returned: returned})).To(Succeed())
		runCtx, stop := context.WithCancel(t.Context())
		stopped := make(chan error, 1)
		go func() { stopped <- mgr.Start(runCtx) }()
		t.Cleanup(func() {
			stop()
			g.Eventually(stopped).WithTimeout(20 * time.Second).Should(Receive(BeNil()))
		})
		return returned
	}

	t.Run("the first write of the sync fails", func(t *testing.T) {
		g := NewWithT(t)
		ctx := t.Context()

		// given a policy without checks and no MaaSAuthPolicy that would repair it
		access := newMaaSAuthPolicy("access", startupTenantNS, "team", maasv1alpha1.ModelRef{Name: "gold", Namespace: "llm"})
		g.Expect(c.Delete(ctx, access.DeepCopy())).To(Succeed())
		t.Cleanup(func() { g.Expect(c.Create(context.WithoutCancel(ctx), access)).To(Succeed()) })
		policyWithoutChecks(ctx, g, startupReconciler(c))
		before := startupGatewayPolicy(ctx, g, c).GetGeneration()

		// when
		release := make(chan struct{})
		close(release)
		returned := startController(t, func(c client.Client) client.Client { return &conflictOnce{Client: c} }, release)

		// then
		g.Eventually(returned).WithTimeout(20 * time.Second).Should(Receive())
		g.Eventually(func() int64 { return startupGatewayPolicy(ctx, g, c).GetGeneration() }).WithTimeout(10 * time.Second).Should(BeNumerically(">", before))
		g.Expect(goldChecked(t, startupGatewayPolicy(ctx, g, c))).To(BeTrue())
	})

	for _, tt := range []struct {
		name          string
		silverMissing bool
		wantPhase     maasv1alpha1.Phase
	}{
		{name: "healthy guardrails", wantPhase: maasv1alpha1.PhaseActive},
		{name: "another guardrail is missing", silverMissing: true, wantPhase: maasv1alpha1.PhaseFailed},
	} {
		t.Run(tt.name, func(t *testing.T) {
			g := NewWithT(t)
			ctx := t.Context()

			// given an enforced policy with the checks
			currentPolicy(ctx, g, startupReconciler(c))
			policy := startupGatewayPolicy(ctx, g, c)
			policy.Object["status"] = newReadyGatewayAuthPolicy(startupGatewayNS, maasGatewayAuthPolicyName).Object["status"]
			g.Expect(unstructured.SetNestedField(policy.Object, policy.GetGeneration(), "status", "observedGeneration")).To(Succeed())
			g.Expect(c.Status().Update(ctx, policy)).To(Succeed())
			if tt.silverMissing {
				g.Expect(c.Delete(ctx, testGuardrailPolicy(startupTenantNS, "silver"))).To(Succeed())
			}

			// when the controller restarts and its sync runs after the first pass
			release := make(chan struct{})
			returned := startController(t, func(c client.Client) client.Client { return c }, release)
			g.Eventually(func(g Gomega) {
				access := &maasv1alpha1.MaaSAuthPolicy{}
				g.Expect(c.Get(ctx, client.ObjectKey{Namespace: startupTenantNS, Name: "access"}, access)).To(Succeed())
				g.Expect(access.Status.Phase).To(Equal(tt.wantPhase))
			}).WithTimeout(20 * time.Second).WithPolling(50 * time.Millisecond).Should(Succeed())
			before := startupGatewayPolicy(ctx, g, c)
			close(release)
			g.Eventually(returned).WithTimeout(20 * time.Second).Should(Receive())

			// then the sync did not write the policy and the check still runs
			after := startupGatewayPolicy(ctx, g, c)
			g.Expect(goldChecked(t, after)).To(BeTrue(), "a request of the gold subscription is sent with its check")
			g.Expect(after.GetGeneration()).To(Equal(before.GetGeneration()), "the policy was written")
		})
	}

	t.Run("many subscriptions select a missing guardrail", func(t *testing.T) {
		g := NewWithT(t)
		ctx := t.Context()

		// given 150 pairs of subscription and model, and a MaaSAuthPolicy that was fine before
		models := make([]maasv1alpha1.ModelSubscriptionRef, 0, 10)
		for i := range 10 {
			model := newMaaSModelRef(fmt.Sprintf("bulk-%d", i), "llm", "ExternalModel", "bulk")
			g.Expect(c.Create(ctx, model)).To(Succeed())
			model.Status.ResolvedTenantRef = tenantreconcile.DefaultAITenantName
			g.Expect(c.Status().Update(ctx, model)).To(Succeed())
			models = append(models, maasv1alpha1.ModelSubscriptionRef{Name: model.Name, Namespace: model.Namespace, TokenRateLimits: []maasv1alpha1.TokenRateLimit{{Limit: 100, Window: "1m"}}})
		}
		for i := range 15 {
			subscription := newMaaSSubscription(fmt.Sprintf("bulk-%d", i), startupTenantNS, "team", "bulk", 100)
			subscription.Spec.ModelRefs = models
			subscription.Spec.Guardrails = testGuardrailAttachments("missing")
			g.Expect(c.Create(ctx, subscription)).To(Succeed())
		}
		key := client.ObjectKey{Namespace: startupTenantNS, Name: "access"}
		access := &maasv1alpha1.MaaSAuthPolicy{}
		g.Expect(c.Get(ctx, key, access)).To(Succeed())
		access.Status.Phase = maasv1alpha1.PhaseActive
		g.Expect(c.Status().Update(ctx, access)).To(Succeed())

		// when
		_, err := startupReconciler(c).Reconcile(ctx, ctrl.Request{NamespacedName: key})

		// then the status fits into the condition
		g.Expect(err).To(MatchError(errGuardrailsUnresolved))
		g.Expect(c.Get(ctx, key, access)).To(Succeed())
		g.Expect(access.Status.Phase).To(Equal(maasv1alpha1.PhaseFailed))
		g.Expect(apimeta.FindStatusCondition(access.Status.Conditions, "Ready").Message).To(ContainSubstring("more"))
	})

	t.Run("AIGuardrail is not installed", func(t *testing.T) {
		g := NewWithT(t)
		ctx := t.Context()

		// given
		_, err := startupReconciler(c).reconcileGatewayAuthPolicyWithHeaders(ctx, logr.Discard(), nil, false, startupTenantNS, "", startupGatewayNS, startupGateway,
			knownGuardrails(guardrailHeader{ID: "check-a", Name: "x-aigateway-guardrail-check-a"}))
		g.Expect(err).NotTo(HaveOccurred())
		before := startupGatewayPolicy(ctx, g, c).GetGeneration()
		g.Expect(envtest.UninstallCRDs(cfg, envtest.CRDInstallOptions{Scheme: s, CRDs: []*apiextensionsv1.CustomResourceDefinition{
			schemalessCRD(aigatewayv1alpha1.GroupVersion.WithKind("AIGuardrail"), "aiguardrails"),
		}})).To(Succeed())
		g.Eventually(func() bool {
			return apierrors.IsNotFound(c.Get(ctx, client.ObjectKey{Name: "aiguardrails.aigateway.opendatahub.io"}, &apiextensionsv1.CustomResourceDefinition{}))
		}).WithTimeout(20 * time.Second).Should(BeTrue())

		// when
		release := make(chan struct{})
		close(release)
		startController(t, func(c client.Client) client.Client { return c }, release)

		// then the policy still gets its updates
		g.Eventually(func() int64 { return startupGatewayPolicy(ctx, g, c).GetGeneration() }).WithTimeout(20 * time.Second).Should(BeNumerically(">", before))
	})
}
