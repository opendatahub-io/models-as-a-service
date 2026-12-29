package maas

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/go-logr/logr"
	aigatewayv1alpha1 "github.com/opendatahub-io/ai-gateway-controller/api/aigateway/v1alpha1"
	aiguardrail "github.com/opendatahub-io/ai-gateway-controller/pkg/guardrail"
	corev1 "k8s.io/api/core/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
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
	for _, name := range []string{"gold", "silver"} {
		model := newMaaSModelRef(name, "llm", "ExternalModel", name)
		model.Status.ResolvedTenantRef = tenantreconcile.DefaultAITenantName
		subscription := newMaaSSubscription(name, startupTenantNS, "team", name, 100)
		subscription.Spec.ModelRefs[0].Namespace = "llm"
		subscription.Spec.Guardrails = testGuardrailAttachments(name)
		objs = append(objs, model, subscription, testGuardrailPolicy(startupTenantNS, name))
	}
	return objs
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

// goldRequest sends a request of the gold subscription through the policy. ai-gateway-controller
// runs the check only when the request carries the check's header with the value "true".
func goldRequest(t *testing.T, policy *unstructured.Unstructured, request gatewayRequest) (outcome gatewayOutcome, checked bool) {
	t.Helper()
	info := celTestSubscriptionInfo()
	info["selectedGuardrailChecks"] = map[string]any{aiguardrail.CheckID(startupTenantNS, "gold", "pii"): true}
	outcome = newAuthorinoGateway(t, requiredMap(policy.Object, "spec"), maasAPIReplies{
		validateEndpoint: celTestAPIKeyValidation("team"), selectEndpoint: info,
	}).evaluateUnchecked(t, request)
	return outcome, outcome.headers[aiguardrail.CheckHeaderName(startupTenantNS, "gold", "pii")] == "true"
}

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
	rendered := func(ctx context.Context, g Gomega, r *MaaSAuthPolicyReconciler) {
		_, err := r.reconcileGatewayAuthPolicy(ctx, logr.Discard(), nil, false, startupTenantNS, "", startupGatewayNS, startupGateway)
		g.Expect(err).NotTo(HaveOccurred())
	}
	withoutChecks := func(ctx context.Context, g Gomega, r *MaaSAuthPolicyReconciler) {
		_, err := r.reconcileGatewayAuthPolicyWithHeaders(ctx, logr.Discard(), nil, false, startupTenantNS, "", startupGatewayNS, startupGateway, nil)
		g.Expect(err).NotTo(HaveOccurred())
	}
	optedOut := func(ctx context.Context, g Gomega, r *MaaSAuthPolicyReconciler) {
		rendered(ctx, g, r)
		policy := startupGatewayPolicy(ctx, g, r.Client)
		policy.SetAnnotations(map[string]string{ManagedByODHOperator: "false"})
		g.Expect(r.Update(ctx, policy)).To(Succeed())
	}

	tests := []struct {
		name string
		// policy writes the gateway policy the previous controller left.
		policy func(context.Context, Gomega, *MaaSAuthPolicyReconciler)
		// silverMissing deletes the guardrail of the other subscription before the start.
		silverMissing bool
		// messagesModel adds an ExternalModel that needs the x-api-key header before the start.
		messagesModel bool

		wantErr       bool
		wantUnchanged bool
		wantXAPIKey   bool
	}{
		{name: "current policy", policy: rendered, wantUnchanged: true},
		{name: "current policy, another guardrail is missing", policy: rendered, silverMissing: true, wantErr: true, wantUnchanged: true},
		{name: "x-api-key is needed now", policy: rendered, messagesModel: true, wantXAPIKey: true},
		// Without the whole catalog the rules on the Gateway count more than the x-api-key change.
		{name: "x-api-key is needed now, another guardrail is missing", policy: rendered, silverMissing: true, messagesModel: true, wantErr: true, wantUnchanged: true},
		{name: "an earlier start removed the checks", policy: withoutChecks},
		{name: "opted out", policy: optedOut, messagesModel: true, wantUnchanged: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			g := NewWithT(t)
			ctx := t.Context()

			// given
			c := fake.NewClientBuilder().WithScheme(startupScheme()).WithObjects(startupObjects()...).Build()
			r := startupReconciler(c)
			tt.policy(ctx, g, r)
			if tt.silverMissing {
				g.Expect(c.Delete(ctx, testGuardrailPolicy(startupTenantNS, "silver"))).To(Succeed())
			}
			if tt.messagesModel {
				g.Expect(c.Create(ctx, externalModel())).To(Succeed())
			}
			before := startupGatewayPolicy(ctx, g, c)

			// when
			err := r.syncDefaultGatewayAuthPolicyForXAPIKeyDiscovery(ctx, logr.Discard())

			// then
			after := startupGatewayPolicy(ctx, g, c)
			outcome, checked := goldRequest(t, after, apiKeyRequest(celTestModelPath))
			g.Expect(outcome.allowed).To(BeTrue(), outcome.body)
			g.Expect(checked).To(BeTrue(), "the request is sent with the header of its check")
			outcome, _ = goldRequest(t, after, xAPIKeyRequest(celTestModelPath))
			g.Expect(outcome.allowed).To(Equal(tt.wantXAPIKey), "x-api-key is accepted")
			if tt.wantUnchanged {
				g.Expect(after.GetResourceVersion()).To(Equal(before.GetResourceVersion()), "the policy was written")
			}
			if tt.wantErr {
				g.Expect(err).To(HaveOccurred())
			} else {
				g.Expect(err).NotTo(HaveOccurred())
			}
		})
	}

	for _, silverMissing := range []bool{false, true} {
		name := "first install"
		if silverMissing {
			name += ", a guardrail is missing"
		}
		t.Run(name, func(t *testing.T) {
			g := NewWithT(t)
			ctx := t.Context()

			// given
			c := fake.NewClientBuilder().WithScheme(startupScheme()).WithObjects(startupObjects()...).Build()
			if silverMissing {
				g.Expect(c.Delete(ctx, testGuardrailPolicy(startupTenantNS, "silver"))).To(Succeed())
			}

			// when
			_ = startupReconciler(c).syncDefaultGatewayAuthPolicyForXAPIKeyDiscovery(ctx, logr.Discard())

			// then a request without access is denied
			policy := startupGatewayPolicy(ctx, g, c)
			info := celTestSubscriptionInfo()
			info["accessAllowed"] = false
			outcome := newAuthorinoGateway(t, requiredMap(policy.Object, "spec"), maasAPIReplies{
				validateEndpoint: celTestAPIKeyValidation("team"), selectEndpoint: info,
			}).evaluate(t, apiKeyRequest(celTestModelPath))
			g.Expect(outcome.allowed).To(BeFalse())
		})
	}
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
			r := startupReconciler(c)
			_, err := r.reconcileGatewayAuthPolicy(ctx, logr.Discard(), nil, false, startupTenantNS, "", startupGatewayNS, startupGateway)
			g.Expect(err).NotTo(HaveOccurred())
			policy := startupGatewayPolicy(ctx, g, c)
			policy.Object["status"] = newReadyGatewayAuthPolicy(startupGatewayNS, maasGatewayAuthPolicyName).Object["status"]
			g.Expect(unstructured.SetNestedField(policy.Object, policy.GetGeneration(), "status", "observedGeneration")).To(Succeed())
			g.Expect(c.Status().Update(ctx, policy)).To(Succeed())
			if tt.silverMissing {
				g.Expect(c.Delete(ctx, testGuardrailPolicy(startupTenantNS, "silver"))).To(Succeed())
			}

			// when the controller restarts and its sync runs after the first pass
			mgr, err := ctrl.NewManager(cfg, ctrl.Options{
				Scheme: s, Metrics: metricsserver.Options{BindAddress: "0"},
				Controller: config.Controller{SkipNameValidation: new(true)},
			})
			g.Expect(err).NotTo(HaveOccurred())
			release, returned := make(chan struct{}), make(chan error, 2)
			g.Expect(startupReconciler(mgr.GetClient()).SetupWithManager(heldManager{Manager: mgr, release: release, returned: returned})).To(Succeed())
			runCtx, stop := context.WithCancel(ctx)
			stopped := make(chan error, 1)
			go func() { stopped <- mgr.Start(runCtx) }()
			t.Cleanup(func() {
				stop()
				g.Eventually(stopped).WithTimeout(20 * time.Second).Should(Receive(BeNil()))
			})
			g.Eventually(func(g Gomega) {
				access := &maasv1alpha1.MaaSAuthPolicy{}
				g.Expect(c.Get(ctx, client.ObjectKey{Namespace: startupTenantNS, Name: "access"}, access)).To(Succeed())
				g.Expect(access.Status.Phase).To(Equal(tt.wantPhase))
			}).WithTimeout(20 * time.Second).WithPolling(50 * time.Millisecond).Should(Succeed())
			close(release)
			g.Eventually(returned).WithTimeout(20 * time.Second).Should(Receive())

			// then the policy was not written and the check still runs
			after := startupGatewayPolicy(ctx, g, c)
			_, checked := goldRequest(t, after, apiKeyRequest(celTestModelPath))
			g.Expect(checked).To(BeTrue(), "the request is sent with the header of its check")
			g.Expect(after.GetGeneration()).To(Equal(policy.GetGeneration()), "the policy was written")
		})
	}
}
