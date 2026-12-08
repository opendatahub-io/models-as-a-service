package maas

import (
	"fmt"

	corev1 "k8s.io/api/core/v1"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	maasv1alpha1 "github.com/opendatahub-io/models-as-a-service/maas-controller/api/maas/v1alpha1"
	"github.com/opendatahub-io/models-as-a-service/maas-controller/pkg/platform/tenantreconcile"
)

const (
	reasonIPPResponseProcessingOff          = "ResponseProcessingOff"
	reasonIPPResponseProcessingOn           = "ResponseProcessingOn"
	reasonIPPEnvoyFilterUnmanaged           = "EnvoyFilterUnmanaged"
	actionApplyPayloadProcessingEnvoyFilter = "ApplyPayloadProcessingEnvoyFilter"

	// eventNoteMaxLen is the events.k8s.io/v1 limit on an event note; a longer one is rejected.
	eventNoteMaxLen = 1024
	// ippReasonMaxLen bounds the decision reason, which can carry a YAML parse error, so the
	// message keeps its fixed text and the command at its end.
	ippReasonMaxLen = 512
)

// setIPPResponseModesCondition sets the IPPResponseModesApplied condition from the tenant's
// payload-processing EnvoyFilter. A frozen EnvoyFilter sets it False but leaves Ready, Degraded
// and the phase alone, since opendatahub.io/managed=false is a supported opt-out.
func setIPPResponseModesCondition(tenant *maasv1alpha1.MaasTenantConfig, state *tenantreconcile.IPPEnvoyFilterState) {
	switch {
	case state == nil:
		return
	case state.Name.Name == "":
		apimeta.RemoveStatusCondition(&tenant.Status.Conditions, tenantreconcile.ConditionTypeIPPResponseModesApplied)
		return
	}

	why := truncateMessage(state.Reason, ippReasonMaxLen)
	status, reason := metav1.ConditionTrue, reasonIPPResponseProcessingOff
	var message string
	switch {
	case state.Unmanaged:
		status, reason = metav1.ConditionFalse, reasonIPPEnvoyFilterUnmanaged
		message = fmt.Sprintf("EnvoyFilter %s has opendatahub.io/managed=false, so maas-controller applies neither its ipp response modes nor filter order changes; "+
			"it would turn ipp response processing %s (%s). Remove the annotation with: kubectl annotate envoyfilter %s -n %s opendatahub.io/managed-",
			state.Name, onOff(state.ResponseOff), why, state.Name.Name, state.Name.Namespace)
	case state.ResponseOff:
		message = fmt.Sprintf("ext_proc.ipp is off the response path in EnvoyFilter %s (%s).", state.Name, why)
	default:
		reason = reasonIPPResponseProcessingOn
		message = fmt.Sprintf("ext_proc.ipp processes responses in EnvoyFilter %s (%s). On Envoy 1.36, streamed ipp responses next to the EPP can come back empty "+
			"(envoyproxy/envoy#47449).", state.Name, why)
	}
	setTenantCondition(tenant, tenantreconcile.ConditionTypeIPPResponseModesApplied, status, reason, message)
}

// storedIPPResponseModesCondition returns a copy of the IPPResponseModesApplied condition as the
// reconcile read it, before setIPPResponseModesCondition changes it.
func storedIPPResponseModesCondition(tenant *maasv1alpha1.MaasTenantConfig) *metav1.Condition {
	cond := apimeta.FindStatusCondition(tenant.Status.Conditions, tenantreconcile.ConditionTypeIPPResponseModesApplied)
	if cond == nil {
		return nil
	}
	stored := *cond
	return &stored
}

// recordIPPResponseModesTransition records an event once a status write has stored an
// IPPResponseModesApplied status or reason other than the stored one the reconcile started
// with: the ipp response modes flipped, or the EnvoyFilter was frozen or released. Callers run it
// after the write, so a reconcile that fails to store the condition does not record the event a
// second time on its retry.
func (r *TenantReconciler) recordIPPResponseModesTransition(tenant *maasv1alpha1.MaasTenantConfig, stored *metav1.Condition) {
	cond := apimeta.FindStatusCondition(tenant.Status.Conditions, tenantreconcile.ConditionTypeIPPResponseModesApplied)
	if r.Recorder == nil || cond == nil || (stored != nil && stored.Status == cond.Status && stored.Reason == cond.Reason) {
		return
	}
	eventType, note := corev1.EventTypeNormal, cond.Message+" A change of these modes rebuilds the gateway listeners."
	if cond.Reason == reasonIPPEnvoyFilterUnmanaged {
		eventType, note = corev1.EventTypeWarning, cond.Message
	}
	r.Recorder.Eventf(tenant, nil, eventType, cond.Reason, actionApplyPayloadProcessingEnvoyFilter, "%s", truncateMessage(note, eventNoteMaxLen))
}

func onOff(off bool) string {
	if off {
		return "off"
	}
	return "on"
}
