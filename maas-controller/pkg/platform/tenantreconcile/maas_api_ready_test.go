package tenantreconcile

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/go-logr/logr"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	gwapiv1 "sigs.k8s.io/gateway-api/apis/v1"

	maasv1alpha1 "github.com/opendatahub-io/models-as-a-service/maas-controller/api/maas/v1alpha1"

	. "github.com/onsi/gomega"
)

const testExitReason = "the database schema could not be applied"

func maasAPIPod(namespace, name, tenantID string, cs corev1.ContainerStatus) *corev1.Pod {
	if cs.Name == "" {
		cs.Name = "maas-api"
	}
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace, Labels: map[string]string{
			"app.kubernetes.io/name": "maas-api", // shared by all tenants, as in the Deployment selector
			LabelTenantInstance:      MaaSAPIDeploymentName(tenantID),
		}},
		Status: corev1.PodStatus{ContainerStatuses: []corev1.ContainerStatus{cs}},
	}
}

func restarted(count, exitCode int32, message string) corev1.ContainerStatus {
	return corev1.ContainerStatus{RestartCount: count, LastTerminationState: corev1.ContainerState{
		Terminated: &corev1.ContainerStateTerminated{ExitCode: exitCode, Message: message},
	}}
}

func TestCheckMaasAPIDeployment(t *testing.T) {
	notProgressing := func(status appsv1.DeploymentStatus, reason, message string) appsv1.DeploymentStatus {
		status.Conditions = []appsv1.DeploymentCondition{{
			Type: appsv1.DeploymentProgressing, Status: corev1.ConditionFalse, Reason: reason, Message: message,
		}}
		return status
	}
	timedOut := func(status appsv1.DeploymentStatus) appsv1.DeploymentStatus {
		return notProgressing(status, "ProgressDeadlineExceeded", "ReplicaSet has timed out progressing.")
	}
	rollingOut := []appsv1.DeploymentCondition{{
		Type: appsv1.DeploymentProgressing, Status: corev1.ConditionTrue,
		Reason: "ReplicaSetUpdated", Message: "ReplicaSet is progressing.",
	}}
	complete := appsv1.DeploymentStatus{Replicas: 1, UpdatedReplicas: 1, AvailableReplicas: 1, Conditions: rollingOut}
	// The old pod serves and the new one isn't available.
	surge := appsv1.DeploymentStatus{Replicas: 2, UpdatedReplicas: 1, AvailableReplicas: 1, UnavailableReplicas: 1, Conditions: rollingOut}
	firstOfFour := appsv1.DeploymentStatus{Replicas: 5, UpdatedReplicas: 1, AvailableReplicas: 4, UnavailableReplicas: 1, Conditions: rollingOut}

	pod := func(cs corev1.ContainerStatus) *corev1.Pod { return maasAPIPod("infra", "new", "", cs) }
	starting := pod(corev1.ContainerStatus{})
	crashing := pod(restarted(3, 1, testExitReason))
	const (
		crash   = "pod infra/new restarted and isn't ready, last exit code 1: " + testExitReason
		timeout = "deployment infra/maas-api: ReplicaSet has timed out progressing."
		serving = "the previous maas-api pods still serve, the new ones don't start: "
	)
	pending := func(detail string) RunResult { return RunResult{DeploymentPending: true, Detail: detail} }
	stuck := func(failure string) RunResult {
		return RunResult{RolloutFailure: serving + failure, RetryAfter: time.Minute}
	}
	progressing := RunResult{RetryAfter: 20 * time.Second}

	recovered := restarted(3, 1, testExitReason)
	recovered.Ready = true
	outOfMemory := restarted(3, 137, "")
	outOfMemory.LastTerminationState.Terminated.Reason = "OOMKilled"
	sidecar := restarted(3, 1, "sidecar")
	sidecar.Name = "sidecar"
	deleted := maasAPIPod("infra", "old", "", restarted(3, 1, testExitReason))
	deleted.DeletionTimestamp, deleted.Finalizers = new(metav1.Now()), []string{"test/keep"}

	evicted := maasAPIPod("infra", "old", "", restarted(3, 1, testExitReason))
	evicted.Status.Phase = corev1.PodFailed

	tests := []struct {
		name       string
		generation int64
		replicas   int32
		status     appsv1.DeploymentStatus
		pods       []client.Object
		want       RunResult
	}{
		{name: "rolled out", replicas: 1, status: complete},
		{
			name:     "changed Deployment isn't observed yet",
			replicas: 1, generation: 1, status: complete,
			want: pending("waiting for deployment spec to be observed"),
		},
		{
			name:     "first new pod isn't created yet",
			replicas: 1, status: appsv1.DeploymentStatus{Replicas: 1, AvailableReplicas: 1},
			want: pending("updated replicas 0/1"),
		},
		{
			name:     "new pod is starting, old one serves",
			replicas: 1, status: surge, pods: []client.Object{starting},
			want: progressing,
		},
		{
			name:     "new pod crashes, old one serves",
			replicas: 1, status: surge, pods: []client.Object{crashing},
			want: stuck(crash),
		},
		{
			name:     "more restarts don't change the message",
			replicas: 1, status: surge, pods: []client.Object{pod(restarted(9, 1, testExitReason))},
			want: stuck(crash),
		},
		{
			name:     "new pod of a release that writes no reason",
			replicas: 1, status: surge, pods: []client.Object{pod(restarted(3, 1, ""))},
			want: stuck("pod infra/new restarted and isn't ready, last exit code 1"),
		},
		{
			name:     "container runtime error is left out",
			replicas: 1, status: surge, pods: []client.Object{pod(restarted(3, 128, "failed to create task 0a1b2c"))},
			want: stuck("pod infra/new restarted and isn't ready, last exit code 128"),
		},
		{
			name:     "new pod recovered and the old one isn't deleted yet",
			replicas: 1, status: surge, pods: []client.Object{pod(recovered)},
			want: progressing,
		},
		{
			name:     "new pod restarted once",
			replicas: 1, status: surge, pods: []client.Object{pod(restarted(1, 1, testExitReason))},
			want: progressing,
		},
		{
			name:     "new pod runs out of memory",
			replicas: 1, status: surge, pods: []client.Object{pod(outOfMemory)},
			want: stuck("pod infra/new restarted and isn't ready, last exit code 137 (OOMKilled)"),
		},
		{
			name:     "liveness probe keeps stopping the new pod, which exits cleanly",
			replicas: 1, status: surge, pods: []client.Object{pod(restarted(3, 0, ""))},
			want: stuck("pod infra/new restarted and isn't ready, last exit code 0"),
		},
		{
			name:     "pod of another tenant crashes",
			replicas: 1, status: surge,
			pods: []client.Object{starting, maasAPIPod("infra", "other", "other", restarted(3, 1, testExitReason))},
			want: progressing,
		},
		{
			name:     "maas-api pod in another namespace crashes",
			replicas: 1, status: surge,
			pods: []client.Object{starting, maasAPIPod("other", "new", "", restarted(3, 1, testExitReason))},
			want: progressing,
		},
		{
			name:     "evicted pod crashed before",
			replicas: 1, status: surge, pods: []client.Object{starting, evicted},
			want: progressing,
		},
		{
			name:     "pod that is being deleted crashed",
			replicas: 1, status: surge, pods: []client.Object{starting, deleted},
			want: progressing,
		},
		{
			name:     "another container crashes",
			replicas: 1, status: surge, pods: []client.Object{pod(sidecar)},
			want: progressing,
		},
		{
			name:     "rollout timed out, old pod serves",
			replicas: 1, status: timedOut(surge), pods: []client.Object{starting},
			want: stuck(timeout),
		},
		{
			name:     "only pod crashes",
			replicas: 1, status: appsv1.DeploymentStatus{Replicas: 1, UpdatedReplicas: 1, UnavailableReplicas: 1},
			pods: []client.Object{crashing},
			want: pending("available replicas 0/1: " + crash),
		},
		{
			name:     "four replicas, first new pod is starting",
			replicas: 4, status: firstOfFour, pods: []client.Object{starting},
			want: pending("updated replicas 1/4"),
		},
		{
			name:     "four replicas, first new pod crashes",
			replicas: 4, status: firstOfFour, pods: []client.Object{crashing},
			want: pending("updated replicas 1/4: " + crash),
		},
		{
			name:     "four replicas, rollout timed out",
			replicas: 4, status: timedOut(firstOfFour), pods: []client.Object{starting},
			want: pending("updated replicas 1/4: " + timeout),
		},
		{
			name:     "API error of the deployment controller is left out",
			replicas: 4, status: notProgressing(firstOfFour, "ReplicaSetCreateError", "exceeded quota: 0a1b2c"),
			want: pending("updated replicas 1/4"),
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			g := NewWithT(t)
			dep := &appsv1.Deployment{
				ObjectMeta: metav1.ObjectMeta{Name: MaaSAPIDeploymentName(""), Namespace: "infra", Generation: tt.generation},
				Spec:       appsv1.DeploymentSpec{Replicas: &tt.replicas},
				Status:     tt.status,
			}
			c := fake.NewClientBuilder().WithScheme(scheme.Scheme).WithObjects(append(tt.pods, dep)...).Build()

			got, err := checkMaasAPIDeployment(t.Context(), c, "infra", "")

			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(got).To(Equal(tt.want))
		})
	}
}

func TestCheckMaasAPIDeployment_PodsNotReadable(t *testing.T) {
	g := NewWithT(t)
	dep := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Name: MaaSAPIDeploymentName(""), Namespace: "infra"},
		Status:     appsv1.DeploymentStatus{Replicas: 2, UpdatedReplicas: 1, AvailableReplicas: 1, UnavailableReplicas: 1},
	}
	c := fake.NewClientBuilder().WithScheme(scheme.Scheme).WithObjects(dep).WithInterceptorFuncs(interceptor.Funcs{
		List: func(context.Context, client.WithWatch, client.ObjectList, ...client.ListOption) error {
			return errors.New("connection reset")
		},
	}).Build()

	_, err := checkMaasAPIDeployment(t.Context(), c, "infra", "")

	g.Expect(err).To(MatchError(ContainSubstring("connection reset")))
}

func TestWithMigrationBlockedDetail(t *testing.T) {
	g := NewWithT(t)
	g.Expect(withMigrationBlockedDetail("", "")).To(BeEmpty())
	g.Expect(withMigrationBlockedDetail("available replicas 0/1", "")).To(Equal("available replicas 0/1"))
	g.Expect(withMigrationBlockedDetail("", "custom plugins")).To(Equal(MigrationBlockedPrefix + "custom plugins"))
	g.Expect(withMigrationBlockedDetail("available replicas 0/1", "custom plugins")).
		To(Equal("available replicas 0/1; " + MigrationBlockedPrefix + "custom plugins"))
}

func TestShorterRetry(t *testing.T) {
	g := NewWithT(t)
	g.Expect(shorterRetry(0, 0)).To(BeZero())
	g.Expect(shorterRetry(0, time.Minute)).To(Equal(time.Minute))
	g.Expect(shorterRetry(time.Minute, 0)).To(Equal(time.Minute))
	g.Expect(shorterRetry(time.Second, time.Minute)).To(Equal(time.Second))
	g.Expect(shorterRetry(time.Minute, time.Second)).To(Equal(time.Second))
}

// Only the cached client knows the previous Deployment here, as right after an apply. The state
// has to come from the API reader, and the recheck has to end with the rollout.
func TestRunPlatform_MaasAPIRollout(t *testing.T) {
	const (
		tenantID = "team"
		appNs    = "ai-tenant-team"
		gwNS     = "openshift-ingress"
		gwName   = "team-gateway"
	)
	g := NewWithT(t)
	ctx := t.Context()

	// given a tenant whose cached Deployment is healthy
	tenant := praxisTenantConfig(appNs, tenantID)
	tenant.Annotations[AnnotationPayloadProcessingStatus] = PayloadProcessingStatusCleanupComplete
	mcfg := &maasv1alpha1.Config{ObjectMeta: metav1.ObjectMeta{Name: maasv1alpha1.ConfigInstanceName, UID: types.UID("cfg-uid")}}
	envoyFilter := payloadProcessingEnvoyFilter(gwNS, PayloadProcessingEnvoyFilterName(tenantID), gwName, new(PayloadProcessingEnvoyFilterPriority))
	cached := runPlatformTestClient(t, praxisTestScheme(t), []client.Object{
		mcfg, tenant, envoyFilter, readyMaaSAPIDeployment(appNs, tenantID),
		&gwapiv1.Gateway{ObjectMeta: metav1.ObjectMeta{Name: gwName, Namespace: gwNS}},
	}, nil)

	run := func(status appsv1.DeploymentStatus, pods ...client.Object) *RunResult {
		dep := readyMaaSAPIDeployment(appNs, tenantID)
		status.ObservedGeneration = dep.Status.ObservedGeneration
		dep.Status = status
		live := fake.NewClientBuilder().WithScheme(praxisTestScheme(t)).WithObjects(append(pods, dep)...).Build()
		result, err := RunPlatformWithReader(ctx, logr.Discard(), cached, live, cached.Scheme(), tenant,
			PlatformContext{GatewayRef: maasv1alpha1.TenantGatewayRef{Namespace: gwNS, Name: gwName}, SkipIPP: true, Source: "aitenant"},
			platformOverlayManifestPath(t), appNs, "controller-ns", "https://kubernetes.default.svc", "opendatahub", mcfg)
		g.Expect(err).NotTo(HaveOccurred())
		return result
	}
	surge := appsv1.DeploymentStatus{Replicas: 2, UpdatedReplicas: 1, AvailableReplicas: 1, UnavailableReplicas: 1}

	// when the new pod is starting, then the tenant stays ready and is checked again soon
	result := run(surge, maasAPIPod(appNs, "new", tenantID, corev1.ContainerStatus{}))
	g.Expect(result.DeploymentPending).To(BeFalse(), result.Detail)
	g.Expect(result.RolloutFailure).To(BeEmpty())
	g.Expect(result.RetryAfter).To(Equal(20 * time.Second))

	// when it keeps crashing, then the failure is reported and the reconcile goes on
	const failure = "the previous maas-api pods still serve, the new ones don't start: " +
		"pod " + appNs + "/new restarted and isn't ready, last exit code 1: " + testExitReason
	result = run(surge, maasAPIPod(appNs, "new", tenantID, restarted(2, 1, testExitReason)))
	g.Expect(result.DeploymentPending).To(BeFalse(), result.Detail)
	g.Expect(result.RolloutFailure).To(Equal(failure))
	g.Expect(result.RetryAfter).To(Equal(time.Minute))

	// when the rollout is complete, then nothing asks for another check
	recovered := restarted(3, 1, testExitReason)
	recovered.Ready = true
	result = run(appsv1.DeploymentStatus{Replicas: 1, UpdatedReplicas: 1, AvailableReplicas: 1}, maasAPIPod(appNs, "new", tenantID, recovered))
	g.Expect(result.DeploymentPending).To(BeFalse(), result.Detail)
	g.Expect(result.RolloutFailure).To(BeEmpty())
	g.Expect(result.RetryAfter).To(BeZero())

	// when the EnvoyFilter is missing during a crash, then both are reported
	g.Expect(cached.Delete(ctx, envoyFilter)).To(Succeed())
	result = run(surge, maasAPIPod(appNs, "new", tenantID, restarted(2, 1, testExitReason)))
	g.Expect(result.DeploymentPending).To(BeTrue())
	g.Expect(result.Detail).To(And(HavePrefix(failure+"; "), ContainSubstring(envoyFilter.GetName())))
}
