package tenantreconcile

import (
	"context"
	"errors"
	"fmt"
	"math"
	"time"

	"github.com/go-logr/logr"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	maasv1alpha1 "github.com/opendatahub-io/models-as-a-service/maas-controller/api/maas/v1alpha1"
)

// The IPP to Praxis handover (RHAI-48850) keeps the legacy IPP serving until
// ai-gateway-controller has moved the gateway to a Praxis ExtProc that is already running.
// AnnotationPayloadProcessingHandover describes the protocol.

const (
	// handoverAckTimeout is how long a handover request waits for ai-gateway-controller to
	// answer before IPP is deleted first instead.
	handoverAckTimeout = 5 * time.Minute
	// handoverStalledAfter is how long an answered request may wait for the gateway to move to
	// the standby before the tenant says what to check. IPP keeps serving meanwhile.
	handoverStalledAfter = 10 * time.Minute
	// defaultHandoverDrain and maxHandoverDrain bound how long IPP runs after the gateway left it.
	defaultHandoverDrain = 2 * time.Minute
	maxHandoverDrain     = 30 * time.Minute
	// handoverPollInterval paces the wait for the IPP pods to terminate after the drain, which
	// no watched object ends. The other waits end with an annotation write on the tenant config,
	// which its watch admits: ai-gateway-controller's answer, and the praxis-standby value it
	// writes right after it has taken the EnvoyFilter over. Those waits leave the tenant pending,
	// and the tenant controller reconciles a pending tenant again on its own interval, so a
	// write that is missed delays them and does not end them.
	handoverPollInterval = 5 * time.Second
	// stalledPollInterval paces the same wait once it has taken longer than it should.
	stalledPollInterval = time.Minute
)

// handoverNow is the handover clock; tests replace it.
var handoverNow = time.Now

// handoverTimestamp is the handover clock as an annotation value. It keeps the fraction of the
// second: a start rounded down to the second ends a short drain, or the wait for an answer, up
// to a second early. readHandover reads both forms.
func handoverTimestamp() string {
	return handoverNow().UTC().Format(time.RFC3339Nano)
}

// handoverState is a tenant's handover as its annotations record it.
type handoverState struct {
	phase   string
	since   time.Time
	standby string
}

func readHandover(annotations map[string]string) handoverState {
	state := handoverState{
		phase:   annotations[AnnotationPayloadProcessingHandover],
		standby: annotations[AnnotationPraxisStandby],
	}
	if since, err := time.Parse(time.RFC3339, annotations[AnnotationPayloadProcessingHandoverTime]); err == nil {
		state.since = since
	}
	return state
}

// elapsed is how long the phase has lasted. A phase with no readable start has expired.
func (s handoverState) elapsed() time.Duration {
	if s.since.IsZero() {
		return math.MaxInt64
	}
	return handoverNow().Sub(s.since)
}

// stalledHint is what a wait that has lasted too long adds to its detail. A pending tenant
// reports its detail and none of its warnings, so the hint cannot be a warning.
func (s handoverState) stalledHint(gatewayNamespace string) string {
	if s.elapsed() < handoverStalledAfter {
		return ""
	}
	return fmt.Sprintf(". The handover has taken more than %s: check the Praxis ExtProc Deployments in namespace %s and the ai-gateway-controller logs",
		handoverStalledAfter, gatewayNamespace)
}

func handoverInProgress(tenant client.Object) bool {
	return tenant.GetAnnotations()[AnnotationPayloadProcessingHandover] != ""
}

func clearHandoverAnnotations(annotations map[string]string) {
	delete(annotations, AnnotationPayloadProcessingHandover)
	delete(annotations, AnnotationPayloadProcessingHandoverTime)
}

func setHandoverPhase(ctx context.Context, c client.Client, tenant client.Object, phase string) error {
	err := patchTenantAnnotations(ctx, c, tenant, func(annotations map[string]string) {
		if phase == "" {
			clearHandoverAnnotations(annotations)
			return
		}
		annotations[AnnotationPayloadProcessingHandover] = phase
		annotations[AnnotationPayloadProcessingHandoverTime] = handoverTimestamp()
	})
	if err != nil {
		return fmt.Errorf("set payload-processing handover %q: %w", phase, err)
	}
	return nil
}

// handoverDrain is how long the legacy IPP keeps running after the gateway left it, so that
// the requests it already took can finish.
func handoverDrain(annotations map[string]string, params *PlatformParams) time.Duration {
	raw := annotations[AnnotationPayloadProcessingHandoverDrain]
	if raw == "" {
		return defaultHandoverDrain
	}
	drain, err := time.ParseDuration(raw)
	if err != nil || drain < 0 || drain > maxHandoverDrain {
		params.Warnings = append(params.Warnings, fmt.Sprintf(
			"annotation %s=%q is not a duration from 0s to %s; draining the legacy IPP for the default %s",
			AnnotationPayloadProcessingHandoverDrain, raw, maxHandoverDrain, defaultHandoverDrain))
		return defaultHandoverDrain
	}
	return drain
}

// liveTenantAnnotations reads the tenant config's annotations from the API server. The handover
// acts on annotations both controllers write, and a cached copy can still show the state before
// the last write.
func liveTenantAnnotations(ctx context.Context, reader client.Reader, tenant client.Object) (map[string]string, error) {
	// A new object: decoding into a copy of the cached one would keep the annotations the
	// server no longer has.
	latest := &maasv1alpha1.MaasTenantConfig{}
	if err := reader.Get(ctx, client.ObjectKeyFromObject(tenant), latest); err != nil {
		return nil, fmt.Errorf("read tenant config for the payload-processing handover: %w", err)
	}
	return latest.GetAnnotations(), nil
}

// endHandover removes the handover annotations of a handover that is over. Without one it
// writes nothing.
func endHandover(ctx context.Context, c client.Client, tenant client.Object) error {
	if !handoverInProgress(tenant) {
		return nil
	}
	return setHandoverPhase(ctx, c, tenant, "")
}

// staleTenantOutcome is the pending outcome of a pass whose cached tenant predates a status
// write. Acting on it would block the migration, delete IPP or overwrite the status on behalf
// of a state that is already over. The write reaches the cache as an annotation change, which
// starts the next pass.
func staleTenantOutcome() payloadProcessingSwitchOutcome {
	return payloadProcessingSwitchOutcome{
		handoverDetail: "waiting to observe the latest payload-processing status",
	}
}

// switchedBackOutcome is the pending outcome of a pass whose cached tenant selects Praxis while
// the API server already has it back on IPP. Going on would block the migration, stop the IPP
// writers or delete IPP for a switch that is over. The switch back reaches the cache as an
// annotation change, which starts the next pass.
func switchedBackOutcome() payloadProcessingSwitchOutcome {
	return payloadProcessingSwitchOutcome{
		handoverDetail:        "waiting to observe the tenant's switch back to IPP; the legacy IPP keeps serving",
		keepLegacyEnvoyFilter: true,
	}
}

// handOverOrTearDown ends the switch of a praxis tenant whose migration gate allows it: by a
// handover that keeps the legacy IPP serving until Praxis runs, or by deleting IPP now.
func handOverOrTearDown(
	ctx context.Context,
	c client.Client,
	apiReader client.Reader,
	tenant client.Object,
	live map[string]string,
	params *PlatformParams,
	mcfg *maasv1alpha1.Config,
	log logr.Logger,
) (payloadProcessingSwitchOutcome, error) {
	handover, teardownNow, err := beginHandover(ctx, c, apiReader, tenant, live, params, configUID(mcfg), log)
	if err != nil {
		return payloadProcessingSwitchOutcome{}, fmt.Errorf("IPP to Praxis handover: %w", err)
	}
	if !teardownNow {
		return handover, nil
	}
	if err := cleanupIPPResources(ctx, c, *params, configUID(mcfg), log); err != nil {
		return payloadProcessingSwitchOutcome{}, fmt.Errorf("cleanup IPP resources: %w", err)
	}
	if err := setPayloadProcessingMigrationAnnotation(ctx, c, tenant, ""); err != nil {
		return payloadProcessingSwitchOutcome{}, fmt.Errorf("clear payload-processing migration annotation: %w", err)
	}
	if err := markPayloadProcessingCleanupComplete(ctx, c, tenant); err != nil {
		return payloadProcessingSwitchOutcome{}, fmt.Errorf("mark payload-processing cleanup complete: %w", err)
	}
	return payloadProcessingSwitchOutcome{}, nil
}

// beginHandover runs the handover for a praxis tenant whose migration gate allows the switch and
// whose status is absent in live, its annotations as the API server has them. teardownNow tells
// the caller to delete IPP and write cleanup-complete in this pass, as it did before the
// handover existed: the legacy IPP serves nothing that a standby could take over, or
// ai-gateway-controller did not answer.
func beginHandover(
	ctx context.Context,
	c client.Client,
	apiReader client.Reader,
	tenant client.Object,
	live map[string]string,
	params *PlatformParams,
	cfgUID types.UID,
	log logr.Logger,
) (outcome payloadProcessingSwitchOutcome, teardownNow bool, err error) {
	state := readHandover(live)
	if state.phase != "" && state.phase != PayloadProcessingHandoverRequested {
		return outcome, true, nil
	}
	serves, err := legacyIPPServes(ctx, apiReader, *params, cfgUID)
	if err != nil {
		return outcome, false, err
	}
	if !serves {
		return outcome, true, nil
	}
	waiting := func(detail string) payloadProcessingSwitchOutcome {
		return payloadProcessingSwitchOutcome{
			handoverDetail:        detail + "; the legacy IPP keeps serving",
			keepLegacyEnvoyFilter: true,
		}
	}
	if state.phase == "" {
		isolated, err := ippServicesSelectOnlyIPP(ctx, apiReader, *params)
		if err != nil {
			return outcome, false, err
		}
		if !isolated {
			log.Info("The legacy IPP Services would also select Praxis standby pods; deleting IPP before Praxis starts")
			return outcome, true, nil
		}
		log.Info("Requesting a Praxis standby before removing the legacy IPP")
		err = patchTenantAnnotations(ctx, c, tenant, func(annotations map[string]string) {
			annotations[AnnotationPayloadProcessingHandover] = PayloadProcessingHandoverRequested
			annotations[AnnotationPayloadProcessingHandoverTime] = handoverTimestamp()
			// The gate allowed this switch, as it did when IPP was deleted first.
			delete(annotations, AnnotationPayloadProcessingMigration)
		})
		if err != nil {
			return outcome, false, fmt.Errorf("request a Praxis standby: %w", err)
		}
		return waiting("waiting for ai-gateway-controller to start a Praxis standby"), false, nil
	}

	switch state.standby {
	case "":
		if state.elapsed() < handoverAckTimeout {
			return waiting("waiting for ai-gateway-controller to start a Praxis standby"), false, nil
		}
		fellBack, err := fallBackUnlessAnswered(ctx, c, apiReader, tenant)
		if err != nil {
			return outcome, false, err
		}
		if !fellBack {
			// The answer, or a switch back to IPP, is an annotation write, which starts the
			// next pass.
			return waiting("waiting to observe the change to the tenant config that arrived as the handover request timed out"), false, nil
		}
		log.Info("ai-gateway-controller did not answer the handover request; deleting the legacy IPP before Praxis starts",
			"waited", handoverAckTimeout.String())
		return outcome, true, nil
	case PraxisStandbyReady:
		// The writers stop before the status invites ai-gateway-controller's ExternalModel
		// reconciler in, so the two never write the same routes and status.
		stopped, err := revokeIPPWriters(ctx, c, apiReader, *params, cfgUID, log)
		if err != nil {
			return outcome, false, err
		}
		if !stopped {
			return waiting(fmt.Sprintf("the Praxis standby is ready, but ClusterRoleBinding %s still grants the IPP controllers their writes, "+
				"and maas-controller removes only a binding it manages: delete it to continue the handover",
				PayloadProcessingReaderClusterRoleBindingNameForTenant(params.TenantIdentifier))), false, nil
		}
		err = patchTenantAnnotations(ctx, c, tenant, func(annotations map[string]string) {
			annotations[AnnotationPayloadProcessingStatus] = PayloadProcessingStatusCleanupComplete
		})
		if err != nil {
			return outcome, false, fmt.Errorf("mark the IPP writers stopped for the handover: %w", err)
		}
		// From here the EnvoyFilter is ai-gateway-controller's to replace: do not apply it again.
		return waitingForTakeover(state, params.GatewayNamespace), false, nil
	default:
		return waiting("waiting for the Praxis standby to become available" + state.stalledHint(params.GatewayNamespace)), false, nil
	}
}

// fallBackUnlessAnswered records that ai-gateway-controller did not answer the handover request,
// so the legacy IPP is deleted first. An answer can arrive while the request times out, and
// deleting IPP then would open the gap the standby exists to close. The write therefore names
// the version of the tenant config it has just read from the API server: if the answer is in
// it, or lands before the write, nothing is recorded and the next pass acts on the answer.
// The same holds for a switch back to IPP that this pass has not seen: IPP is what the tenant
// then runs on.
func fallBackUnlessAnswered(ctx context.Context, c client.Client, apiReader client.Reader, tenant client.Object) (bool, error) {
	latest := &maasv1alpha1.MaasTenantConfig{}
	if err := apiReader.Get(ctx, client.ObjectKeyFromObject(tenant), latest); err != nil {
		return false, fmt.Errorf("read tenant config before the handover fallback: %w", err)
	}
	if state := readHandover(latest.GetAnnotations()); state.phase != PayloadProcessingHandoverRequested || state.standby != "" || !resolveSkipIPP(latest) {
		return false, nil
	}
	base := latest.DeepCopy()
	latest.Annotations[AnnotationPayloadProcessingHandover] = PayloadProcessingHandoverFallback
	latest.Annotations[AnnotationPayloadProcessingHandoverTime] = handoverTimestamp()
	err := c.Patch(ctx, latest, client.MergeFromWithOptions(base, client.MergeFromWithOptimisticLock{}))
	if apierrors.IsConflict(err) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("set payload-processing handover %q: %w", PayloadProcessingHandoverFallback, err)
	}
	return true, nil
}

// waitingForTakeover is the pending outcome until ai-gateway-controller has applied the tenant's
// EnvoyFilter over maas-controller's. It asks for no retry: ai-gateway-controller writes the
// next praxis-standby value right after that apply, and the annotation write starts the pass
// that finds its field manager on the EnvoyFilter.
func waitingForTakeover(state handoverState, gatewayNamespace string) payloadProcessingSwitchOutcome {
	return payloadProcessingSwitchOutcome{
		handoverDetail: "the Praxis standby is ready; waiting for ai-gateway-controller to move the gateway to it. " +
			"The legacy IPP keeps serving, and its controllers are stopped" + state.stalledHint(gatewayNamespace),
	}
}

// continueHandover runs the handover once the status is set: it waits for ai-gateway-controller
// to take the EnvoyFilter over, drains the legacy IPP, and deletes it. Without a handover in
// progress it does nothing and reads nothing.
func continueHandover(
	ctx context.Context,
	c client.Client,
	apiReader client.Reader,
	tenant client.Object,
	params *PlatformParams,
	cfgUID types.UID,
	log logr.Logger,
) (payloadProcessingSwitchOutcome, error) {
	if !handoverInProgress(tenant) {
		return payloadProcessingSwitchOutcome{}, nil
	}
	live, err := liveTenantAnnotations(ctx, apiReader, tenant)
	if err != nil {
		return payloadProcessingSwitchOutcome{}, err
	}
	state := readHandover(live)
	switch state.phase {
	case "":
		return payloadProcessingSwitchOutcome{}, nil
	case PayloadProcessingHandoverRequested:
		ef, err := liveIPPObject(ctx, apiReader, GVKEnvoyFilter, params.GatewayNamespace, PayloadProcessingEnvoyFilterName(params.TenantIdentifier))
		if err != nil {
			return payloadProcessingSwitchOutcome{}, err
		}
		if ef == nil || !hasSSAFieldManager(ef, aiGatewayControllerFieldOwner) {
			return waitingForTakeover(state, params.GatewayNamespace), nil
		}
		drain := handoverDrain(live, params)
		log.Info("Praxis serves the gateway; draining the legacy IPP", "drain", drain.String())
		if err := releaseEnvoyFilter(ctx, c, ef, cfgUID); err != nil {
			return payloadProcessingSwitchOutcome{}, err
		}
		// Nothing routes through these once ext_proc.ipp is out of the filter chain, and
		// ai-gateway-controller's routes and transport must not share a host with them.
		if err := cleanupIPPExternalModelRoutes(ctx, c, *params, log); err != nil {
			return payloadProcessingSwitchOutcome{}, err
		}
		if err := cleanupIPPExternalProviderTransport(ctx, c, *params, log); err != nil {
			return payloadProcessingSwitchOutcome{}, err
		}
		if err := setHandoverPhase(ctx, c, tenant, PayloadProcessingHandoverDraining); err != nil {
			return payloadProcessingSwitchOutcome{}, err
		}
		return payloadProcessingSwitchOutcome{retryAfter: drain}, nil
	case PayloadProcessingHandoverDraining:
		drain := handoverDrain(live, params)
		if remaining := drain - state.elapsed(); remaining > 0 {
			return payloadProcessingSwitchOutcome{retryAfter: remaining}, nil
		}
		if err := cleanupIPPResources(ctx, c, *params, cfgUID, log); err != nil {
			var writer *ippWriterPresentError
			if !errors.As(err, &writer) {
				return payloadProcessingSwitchOutcome{}, fmt.Errorf("cleanup IPP resources after the handover drain: %w", err)
			}
			// The IPP pods are terminating. Praxis serves, so this is not a failure unless it lasts.
			if state.elapsed()-drain < handoverStalledAfter {
				log.V(1).Info("Waiting for the legacy IPP to terminate", "reason", err.Error())
				return payloadProcessingSwitchOutcome{retryAfter: handoverPollInterval}, nil
			}
			params.Warnings = append(params.Warnings, fmt.Sprintf(
				"the legacy IPP has not terminated %s after the handover drain (%v); Praxis serves the tenant meanwhile",
				handoverStalledAfter, err))
			return payloadProcessingSwitchOutcome{retryAfter: stalledPollInterval}, nil
		}
		log.Info("Legacy IPP removed after the handover drain")
	default:
		// A fallback deleted IPP on the way to this status. A value this version does not
		// know has nothing to wait for either.
	}
	return payloadProcessingSwitchOutcome{}, setHandoverPhase(ctx, c, tenant, "")
}

// revokeIPPWriters deletes the tenant's payload-processing-reader ClusterRoleBinding, the only
// grant the IPP controllers write HTTPRoutes, provider transport and ExternalModel status
// through. The pods keep running and keep answering ext_proc calls from what they hold. It
// reports whether the binding is gone: one that maas-controller does not manage is left where
// it is, and the IPP controllers keep their grant.
func revokeIPPWriters(ctx context.Context, c client.Client, reader client.Reader, params PlatformParams, cfgUID types.UID, log logr.Logger) (bool, error) {
	name := PayloadProcessingReaderClusterRoleBindingNameForTenant(params.TenantIdentifier)
	if err := deleteIPPResourceIfManaged(ctx, c, ippResourceRef{gvk: GVKClusterRoleBinding, name: name}, cfgUID, log); err != nil {
		return false, err
	}
	binding, err := liveIPPObject(ctx, reader, GVKClusterRoleBinding, "", name)
	if err != nil {
		return false, err
	}
	return binding == nil, nil
}

// restoreIPPWriters returns the tenant's payload-processing-reader ClusterRoleBinding for the
// caller to apply when the migration is blocked and the live binding is missing, and nothing
// otherwise. A handover deletes the binding once the standby is ready (revokeIPPWriters). A
// migration that is blocked before the status records that withdraws the handover, and the
// legacy IPP that keeps serving needs the grant back to write ExternalModel routes and status.
// binding is the rendered one, not yet patched for the tenant.
func restoreIPPWriters(ctx context.Context, log logr.Logger, reader client.Reader, binding *unstructured.Unstructured, blocked bool, params PlatformParams) ([]unstructured.Unstructured, error) {
	if !blocked || binding == nil {
		return nil, nil
	}
	name := PayloadProcessingReaderClusterRoleBindingNameForTenant(params.TenantIdentifier)
	live, err := liveIPPObject(ctx, reader, GVKClusterRoleBinding, "", name)
	if err != nil || live != nil {
		return nil, err
	}
	if err := patchResource(log, binding, params); err != nil {
		return nil, err
	}
	log.Info("Migration is blocked and the legacy IPP keeps serving; restoring its reader binding", "name", name)
	return []unstructured.Unstructured{*binding}, nil
}

// ippServicesSelectOnlyIPP reports whether the legacy IPP Services select their pods by the
// tenant-instance label. A Service that selects on "app" alone would also send ext_proc calls
// to the standby pods, which carry the same "app" label.
func ippServicesSelectOnlyIPP(ctx context.Context, reader client.Reader, params PlatformParams) (bool, error) {
	for _, name := range []string{
		PayloadProcessingServiceName(params.TenantIdentifier),
		PayloadPreProcessingServiceName(params.TenantIdentifier),
	} {
		service, err := liveIPPObject(ctx, reader, GVKService, params.GatewayNamespace, name)
		if err != nil {
			return false, err
		}
		if service == nil {
			continue
		}
		selector, _, err := unstructured.NestedStringMap(service.Object, "spec", "selector")
		if err != nil {
			return false, fmt.Errorf("read selector of Service %s/%s: %w", params.GatewayNamespace, name, err)
		}
		if selector[LabelTenantInstance] == "" {
			return false, nil
		}
	}
	return true, nil
}

// releaseEnvoyFilter gives the EnvoyFilter ai-gateway-controller took over up to it. The Config
// owner reference goes, so that deleting the Config does not garbage-collect the filter Praxis
// serves through, and so do the fields only maas-controller applied, such as its labels, so that
// the filter is as ai-gateway-controller would have created it.
func releaseEnvoyFilter(ctx context.Context, c client.Client, ef *unstructured.Unstructured, cfgUID types.UID) error {
	if err := dropConfigOwnerReference(ctx, c, ef, cfgUID); err != nil {
		return err
	}
	if !hasSSAFieldManager(ef, ssaFieldOwner) {
		return nil
	}
	// An apply that names no field gives up every field maas-controller applied; the ones
	// ai-gateway-controller applies stay.
	release := &unstructured.Unstructured{}
	release.SetGroupVersionKind(GVKEnvoyFilter)
	release.SetNamespace(ef.GetNamespace())
	release.SetName(ef.GetName())
	if err := c.Apply(ctx, client.ApplyConfigurationFromUnstructured(release), client.FieldOwner(ssaFieldOwner)); err != nil {
		return fmt.Errorf("release EnvoyFilter %s/%s to ai-gateway-controller: %w", ef.GetNamespace(), ef.GetName(), err)
	}
	return nil
}

// dropConfigOwnerReference removes the Config owner reference from the EnvoyFilter
// ai-gateway-controller took over, however maas-controller set it.
func dropConfigOwnerReference(ctx context.Context, c client.Client, ef *unstructured.Unstructured, cfgUID types.UID) error {
	refs := ef.GetOwnerReferences()
	kept := refs[:0:0]
	for _, ref := range refs {
		if ref.Kind != "Config" || ref.UID != cfgUID {
			kept = append(kept, ref)
		}
	}
	if len(kept) == len(refs) {
		return nil
	}
	base := ef.DeepCopy()
	if len(kept) == 0 {
		kept = nil
	}
	ef.SetOwnerReferences(kept)
	if err := c.Patch(ctx, ef, client.MergeFromWithOptions(base, client.MergeFromWithOptimisticLock{})); err != nil {
		return fmt.Errorf("release EnvoyFilter %s/%s to ai-gateway-controller: %w", ef.GetNamespace(), ef.GetName(), err)
	}
	return nil
}
