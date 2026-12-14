/*
Copyright 2025.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package maas

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/go-logr/logr"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/sets"
	"sigs.k8s.io/controller-runtime/pkg/client"
	gatewayapiv1 "sigs.k8s.io/gateway-api/apis/v1"

	maasv1alpha1 "github.com/opendatahub-io/models-as-a-service/maas-controller/api/maas/v1alpha1"
	"github.com/opendatahub-io/models-as-a-service/maas-controller/pkg/modelnaming"
)

// routeConditionProgrammed is the "Programmed" condition type for route parent status.
// gateway-api v1.2.1 only defines this as a Gateway condition (GatewayConditionProgrammed),
// but gateway controllers commonly set it on route parent status as well.
const routeConditionProgrammed = "Programmed"

var inferenceExternalModelGVK = schema.GroupVersionKind{
	Group:   "inference.opendatahub.io",
	Version: "v1alpha1",
	Kind:    "ExternalModel",
}

//+kubebuilder:rbac:groups=inference.opendatahub.io,resources=externalmodels,verbs=get;list;watch

// externalModelHandler implements BackendHandler for kind "ExternalModel".
type externalModelHandler struct {
	r *MaaSModelRefReconciler

	// notReadyReason and notReadyMessage carry the gateway's rejection from
	// ReconcileRoute to the RuntimeReady condition.
	notReadyReason  maasv1alpha1.ConditionReason
	notReadyMessage string
}

// ReconcileRoute validates the HTTPRoute for an external model and populates status.
// The ExternalModel reconciler creates a MaaS-prefixed HTTPRoute in the
// model's namespace. This method validates that it exists and is accepted by the gateway.
func (h *externalModelHandler) ReconcileRoute(ctx context.Context, log logr.Logger, model *maasv1alpha1.MaaSModelRef) error {
	externalModelKey := types.NamespacedName{
		Name:      model.Spec.ModelRef.Name,
		Namespace: model.Namespace,
	}

	var externalModelName string
	var providerInfo string
	var routeName string
	routeNS := model.Namespace

	// Try inference.opendatahub.io/ExternalModel first (canonical), fall back to maas.opendatahub.io (legacy)
	inferenceEM := &unstructured.Unstructured{}
	inferenceEM.SetGroupVersionKind(inferenceExternalModelGVK)
	err := h.r.Get(ctx, externalModelKey, inferenceEM)
	if err == nil {
		externalModelName = inferenceEM.GetName()
		if refs, found, _ := unstructured.NestedSlice(inferenceEM.Object, "spec", "externalProviderRefs"); found && len(refs) > 0 {
			if ref, ok := refs[0].(map[string]any); ok {
				if refObj, ok := ref["ref"].(map[string]any); ok {
					if name, ok := refObj["name"].(string); ok {
						providerInfo = name
					}
				}
			}
		}
		if routes := externalModelGatewayRoutes(inferenceEM); routes != nil {
			// The route resolver for policies follows the gateway recorded here, so only
			// what this reconcile validates again may remain.
			clearRouteStatus(model)
			route, err := h.selectGatewayRoute(ctx, log, model, routes)
			if err != nil {
				return err
			}
			routeName, routeNS = route.Name, route.Namespace
		} else {
			routeName = ippExternalModelRouteName(inferenceEM)
		}
		if routeName == "" {
			log.Info("inference ExternalModel found but reports no route for this model yet, waiting for reconciler",
				"name", externalModelName, "namespace", model.Namespace)
			clearRouteStatus(model)
			return nil
		}
	} else if apierrors.IsNotFound(err) || apimeta.IsNoMatchError(err) {
		externalModel := &maasv1alpha1.ExternalModel{}
		if err := h.r.Get(ctx, externalModelKey, externalModel); err != nil {
			if apierrors.IsNotFound(err) {
				return fmt.Errorf("ExternalModel %s not found in namespace %s (checked inference.opendatahub.io and maas.opendatahub.io)",
					model.Spec.ModelRef.Name, model.Namespace)
			}
			return fmt.Errorf("failed to get maas ExternalModel %s: %w", model.Spec.ModelRef.Name, err)
		}
		externalModelName = externalModel.Name
		providerInfo = externalModel.Spec.Provider
		routeName = modelnaming.ExternalModelResourceName(model.Spec.ModelRef.Name)
		log.Info("resolved ExternalModel from legacy maas.opendatahub.io", "name", externalModelName, "namespace", model.Namespace)
	} else {
		return fmt.Errorf("failed to get ExternalModel %s: %w", model.Spec.ModelRef.Name, err)
	}

	route := &gatewayapiv1.HTTPRoute{}
	key := client.ObjectKey{Name: routeName, Namespace: routeNS}
	if err := h.r.Get(ctx, key, route); err != nil {
		if apierrors.IsNotFound(err) {
			log.Info("HTTPRoute not found for ExternalModel, waiting for ExternalModel reconciler to create it",
				"routeName", routeName, "namespace", routeNS, "model", model.Name)
			// Clear stale route status so the model stays NotReady without requeue hot-looping
			clearRouteStatus(model)
			return nil
		}
		return fmt.Errorf("failed to get HTTPRoute %s/%s: %w", routeNS, routeName, err)
	}

	// Resolve the expected gateway for this model (tenant-aware when spec.tenantRef is omitted).
	// This performs reverse lookup against AITenants to auto-resolve the tenant from the
	// HTTPRoute's gateway parentRef, leveraging the enforced 1:1 Gateway-to-Tenant mapping.
	expectedGatewayRef, err := h.r.resolveGatewayRef(ctx, log, model, route)
	if err != nil {
		return fmt.Errorf("failed to resolve gateway for ExternalModel: %w", err)
	}
	expectedGatewayName := expectedGatewayRef.Name
	expectedGatewayNamespace := expectedGatewayRef.Namespace
	gatewayFound := false
	gatewayAccepted := false
	var gatewayName string
	var gatewayNamespace string

	for _, parentRef := range route.Spec.ParentRefs {
		if !parentRefTargetsGateway(parentRef) {
			continue
		}
		refName := string(parentRef.Name)
		refNS := routeNS
		if parentRef.Namespace != nil {
			refNS = string(*parentRef.Namespace)
		}
		if refName == expectedGatewayName && refNS == expectedGatewayNamespace {
			gatewayFound = true
			gatewayName = refName
			gatewayNamespace = refNS
			break
		}
		if gatewayName == "" {
			gatewayName = refName
			gatewayNamespace = refNS
		}
	}

	// Only Accepted is checked. Any route status read here has to go through
	// acceptedRouteParents or routeRejections: the HTTPRoute watch drops every other
	// status write.
	if gatewayFound {
		gatewayAccepted = servingRouteParents(route).Has(types.NamespacedName{Name: expectedGatewayName, Namespace: expectedGatewayNamespace})
	}

	var hostnames []string
	for _, hostname := range route.Spec.Hostnames {
		hostnames = append(hostnames, string(hostname))
	}

	if !gatewayFound {
		log.Error(nil, "HTTPRoute does not reference configured gateway",
			"routeName", routeName, "routeNamespace", routeNS,
			"expectedGateway", fmt.Sprintf("%s/%s", expectedGatewayNamespace, expectedGatewayName),
			"foundGateway", fmt.Sprintf("%s/%s", gatewayNamespace, gatewayName))
		return fmt.Errorf("HTTPRoute %s/%s does not reference gateway %s/%s (found: %s/%s)",
			routeNS, routeName, expectedGatewayNamespace, expectedGatewayName, gatewayNamespace, gatewayName)
	}

	if !gatewayAccepted {
		gatewayKey := types.NamespacedName{Name: expectedGatewayName, Namespace: expectedGatewayNamespace}
		if rejected, ok := routeRejections(route)[gatewayKey]; ok {
			log = log.WithValues("gatewayReason", rejected.Reason, "gatewayMessage", rejected.Message)
			message := fmt.Sprintf("Gateway %s/%s has not accepted HTTPRoute %s/%s (%s)",
				expectedGatewayNamespace, expectedGatewayName, routeNS, routeName, rejected.Reason)
			if rejected.Message != "" {
				message += ": " + rejected.Message
			}
			h.notReadyReason = maasv1alpha1.ReasonNotAccepted
			h.notReadyMessage = truncateConditionMessage(message)
		} else {
			notServingMessage := "acceptance or route resolution is pending"
			for _, parent := range route.Status.Parents {
				if routeParentGateway(route, parent.ParentRef) == gatewayKey {
					notServingMessage = routeParentNotServingMessage(parent, route.Generation)
					break
				}
			}
			h.notReadyReason = maasv1alpha1.ReasonBackendNotReady
			h.notReadyMessage = truncateConditionMessage(fmt.Sprintf(
				"Gateway %s/%s has not made HTTPRoute %s/%s ready; %s",
				expectedGatewayNamespace, expectedGatewayName, routeNS, routeName, notServingMessage,
			))
		}
		log.V(1).Info("HTTPRoute references correct gateway but the gateway has not made it ready",
			"routeName", routeName, "routeNamespace", routeNS, "model", model.Name,
			"gateway", fmt.Sprintf("%s/%s", expectedGatewayNamespace, expectedGatewayName))
		model.Status.HTTPRouteName = routeName
		model.Status.HTTPRouteNamespace = routeNS
		// Clear what an earlier acceptance set: Status treats a gateway name as ready.
		model.Status.HTTPRouteGatewayName = ""
		model.Status.HTTPRouteGatewayNamespace = ""
		model.Status.HTTPRouteHostnames = nil
		return nil
	}

	model.Status.HTTPRouteName = routeName
	model.Status.HTTPRouteNamespace = routeNS
	model.Status.HTTPRouteGatewayName = gatewayName
	model.Status.HTTPRouteGatewayNamespace = gatewayNamespace
	model.Status.HTTPRouteHostnames = hostnames

	log.Info("HTTPRoute validated for ExternalModel",
		"routeName", routeName, "routeNamespace", routeNS, "model", model.Name,
		"externalModel", externalModelName, "provider", providerInfo,
		"gateway", fmt.Sprintf("%s/%s", gatewayNamespace, gatewayName), "hostnames", hostnames)

	return nil
}

// acceptedRouteParents returns the parents reporting Accepted=True in the route status.
// MaaSModelRef reconcile decides ExternalModel readiness on it, so the HTTPRoute watch
// filters on it as well.
func acceptedRouteParents(route *gatewayapiv1.HTTPRoute) sets.Set[types.NamespacedName] {
	accepted := sets.New[types.NamespacedName]()
	for _, parent := range route.Status.Parents {
		if !slices.ContainsFunc(parent.Conditions, func(c metav1.Condition) bool {
			return c.Type == string(gatewayapiv1.RouteConditionAccepted) && c.Status == metav1.ConditionTrue
		}) {
			continue
		}
		accepted.Insert(routeParentGateway(route, parent.ParentRef))
	}
	return accepted
}

func servingRouteParents(route *gatewayapiv1.HTTPRoute) sets.Set[types.NamespacedName] {
	serving := sets.New[types.NamespacedName]()
	for _, parent := range route.Status.Parents {
		if routeParentServing(parent, route.Generation) {
			serving.Insert(routeParentGateway(route, parent.ParentRef))
		}
	}
	return serving
}

func routeParentServing(parent gatewayapiv1.RouteParentStatus, routeGeneration int64) bool {
	accepted := apimeta.FindStatusCondition(parent.Conditions, string(gatewayapiv1.RouteConditionAccepted))
	if accepted == nil || accepted.Status != metav1.ConditionTrue || !routeConditionCurrent(accepted, routeGeneration) {
		return false
	}
	resolvedRefs := apimeta.FindStatusCondition(parent.Conditions, string(gatewayapiv1.RouteConditionResolvedRefs))
	if resolvedRefs == nil || resolvedRefs.Status != metav1.ConditionTrue ||
		!routeConditionCurrent(resolvedRefs, routeGeneration) {
		return false
	}
	programmed := apimeta.FindStatusCondition(parent.Conditions, routeConditionProgrammed)
	return programmed == nil ||
		(programmed.Status == metav1.ConditionTrue && routeConditionCurrent(programmed, routeGeneration))
}

func routeConditionCurrent(condition *metav1.Condition, routeGeneration int64) bool {
	return routeGeneration == 0 || condition.ObservedGeneration == 0 || condition.ObservedGeneration == routeGeneration
}

func routeParentNotServingMessage(parent gatewayapiv1.RouteParentStatus, routeGeneration int64) string {
	accepted := apimeta.FindStatusCondition(parent.Conditions, string(gatewayapiv1.RouteConditionAccepted))
	if accepted == nil || accepted.Status != metav1.ConditionTrue {
		return routeConditionNotServingMessage("acceptance", accepted)
	}
	if !routeConditionCurrent(accepted, routeGeneration) {
		return staleRouteConditionMessage("acceptance", accepted, routeGeneration)
	}
	resolvedRefs := apimeta.FindStatusCondition(parent.Conditions, string(gatewayapiv1.RouteConditionResolvedRefs))
	if resolvedRefs == nil || resolvedRefs.Status != metav1.ConditionTrue {
		return routeConditionNotServingMessage("route reference resolution", resolvedRefs)
	}
	if !routeConditionCurrent(resolvedRefs, routeGeneration) {
		return staleRouteConditionMessage("route references", resolvedRefs, routeGeneration)
	}
	programmed := apimeta.FindStatusCondition(parent.Conditions, routeConditionProgrammed)
	if programmed != nil && programmed.Status != metav1.ConditionTrue {
		return routeConditionNotServingMessage("route programming", programmed)
	}
	if programmed != nil && !routeConditionCurrent(programmed, routeGeneration) {
		return staleRouteConditionMessage("the route", programmed, routeGeneration)
	}
	return "acceptance or route resolution is pending"
}

func routeConditionNotServingMessage(subject string, condition *metav1.Condition) string {
	if condition == nil {
		return subject + " condition is missing"
	}
	detail := fmt.Sprintf("%s is %s", subject, strings.ToLower(string(condition.Status)))
	if condition.Reason != "" {
		detail += " (" + condition.Reason
		if condition.Message != "" {
			detail += ": " + condition.Message
		}
		detail += ")"
	}
	return detail
}

func staleRouteConditionMessage(subject string, condition *metav1.Condition, routeGeneration int64) string {
	return fmt.Sprintf(
		"%s status is stale (observed generation %d, current generation %d)",
		subject, condition.ObservedGeneration, routeGeneration)
}

// routeRejection is the reason and message of a gateway's Accepted=False condition.
type routeRejection struct {
	Reason, Message string
}

// routeRejections returns the gateways that reject the route and accept it on no other
// listener. Accepted=Unknown means the gateway has not decided yet, so it is not a
// rejection, and a gateway with several rejecting entries keeps the first. MaaSModelRef
// reconcile reports these on a not-ready model, so the HTTPRoute watch filters on them
// as well. Istio joins the messages of several rejecting listeners in no fixed order, so
// such a route can pass the watch on a status rewrite that changes nothing.
func routeRejections(route *gatewayapiv1.HTTPRoute) map[types.NamespacedName]routeRejection {
	accepted := acceptedRouteParents(route)
	rejections := map[types.NamespacedName]routeRejection{}
	for _, parent := range route.Status.Parents {
		cond := apimeta.FindStatusCondition(parent.Conditions, string(gatewayapiv1.RouteConditionAccepted))
		if cond == nil || cond.Status != metav1.ConditionFalse {
			continue
		}
		gateway := routeParentGateway(route, parent.ParentRef)
		if _, seen := rejections[gateway]; seen || accepted.Has(gateway) {
			continue
		}
		rejections[gateway] = routeRejection{Reason: cond.Reason, Message: cond.Message}
	}
	return rejections
}

// routeParentGateway returns the gateway a route parent status entry is for, with an
// omitted parentRef namespace defaulting to the route's.
func routeParentGateway(route *gatewayapiv1.HTTPRoute, ref gatewayapiv1.ParentReference) types.NamespacedName {
	ns := route.Namespace
	if ref.Namespace != nil {
		ns = string(*ref.Namespace)
	}
	return types.NamespacedName{Name: string(ref.Name), Namespace: ns}
}

// ippExternalModelRouteName returns the HTTPRoute name the inference ExternalModel
// reconciler records in status.httpRouteName, or "" until it does. MaaSModelRef reconcile
// reads it for an ExternalModel without status.gateways, so the ExternalModel watch filters
// on it as well.
func ippExternalModelRouteName(em *unstructured.Unstructured) string {
	name, _, _ := unstructured.NestedString(em.Object, "status", "httpRouteName")
	return name
}

// externalModelGatewayRoutes returns the gateways in status.gateways, each mapped to its
// HTTPRoute once the result reports Ready=True, or nil for an ExternalModel without
// per-gateway status. MaaSModelRef reconcile selects its route from it, so the
// ExternalModel watch filters on it as well.
func externalModelGatewayRoutes(em *unstructured.Unstructured) map[types.NamespacedName]types.NamespacedName {
	type objectRef struct {
		Name      string `json:"name"`
		Namespace string `json:"namespace"`
	}
	var status struct {
		Gateways []struct {
			Name         string             `json:"name"`
			Namespace    string             `json:"namespace"`
			HTTPRouteRef *objectRef         `json:"httpRouteRef"`
			Conditions   []metav1.Condition `json:"conditions"`
		} `json:"gateways"`
	}
	raw, _, _ := unstructured.NestedMap(em.Object, "status")
	if err := runtime.DefaultUnstructuredConverter.FromUnstructured(raw, &status); err != nil || len(status.Gateways) == 0 {
		return nil
	}
	routes := make(map[types.NamespacedName]types.NamespacedName, len(status.Gateways))
	for _, g := range status.Gateways {
		var route types.NamespacedName
		if g.HTTPRouteRef != nil && apimeta.IsStatusConditionTrue(g.Conditions, "Ready") {
			route = types.NamespacedName{Name: g.HTTPRouteRef.Name, Namespace: g.HTTPRouteRef.Namespace}
		}
		routes[types.NamespacedName{Name: g.Name, Namespace: g.Namespace}] = route
	}
	return routes
}

// selectGatewayRoute returns the route of the per-gateway result for the model's tenant:
// the spec.tenantRef tenant's gateway or, without tenantRef, the only attachment. Several
// attachments without tenantRef are ambiguous even when only one is ready. A missing or
// not-ready result selects no route and never falls back to another gateway.
func (h *externalModelHandler) selectGatewayRoute(ctx context.Context, log logr.Logger, model *maasv1alpha1.MaaSModelRef, routes map[types.NamespacedName]types.NamespacedName) (types.NamespacedName, error) {
	if model.Spec.TenantRef != "" {
		// resolveGatewayRef reads only the AITenant when spec.tenantRef is set.
		gateway, err := h.r.resolveGatewayRef(ctx, log, model, nil)
		if err != nil {
			return types.NamespacedName{}, err
		}
		return routes[types.NamespacedName{Name: gateway.Name, Namespace: gateway.Namespace}], nil
	}
	if len(routes) > 1 {
		gateways := make([]string, 0, len(routes))
		for gateway := range routes {
			gateways = append(gateways, gateway.String())
		}
		slices.Sort(gateways)
		return types.NamespacedName{}, fmt.Errorf("ExternalModel %s/%s is attached to several gateways %v; set spec.tenantRef to select the tenant",
			model.Namespace, model.Spec.ModelRef.Name, gateways)
	}
	for _, route := range routes {
		return route, nil
	}
	return types.NamespacedName{}, nil
}

// clearRouteStatus clears the route status of a model that has no validated route.
func clearRouteStatus(model *maasv1alpha1.MaaSModelRef) {
	model.Status.Endpoint = ""
	model.Status.HTTPRouteName = ""
	model.Status.HTTPRouteNamespace = ""
	model.Status.HTTPRouteGatewayName = ""
	model.Status.HTTPRouteGatewayNamespace = ""
	model.Status.HTTPRouteHostnames = nil
}

// Status returns the model endpoint URL and whether the model is ready.
// ExternalModel is considered ready once the HTTPRoute is validated (no backend readiness probe).
func (h *externalModelHandler) Status(ctx context.Context, log logr.Logger, model *maasv1alpha1.MaaSModelRef) (endpoint string, ready bool, err error) {
	if model.Status.HTTPRouteName == "" || model.Status.HTTPRouteGatewayName == "" {
		markOpenShiftRouteLookupNotEvaluated(
			model, "OpenShift Route lookup was not evaluated: the HTTPRoute is not ready")
		return "", false, nil
	}

	endpoint, err = h.GetModelEndpoint(ctx, log, model)
	if err != nil {
		if errors.Is(err, errOpenShiftRouteLookup) {
			return "", true, err
		}
		return "", false, err
	}

	return endpoint, true, nil
}

// NotReadyReason reports the gateway's rejection of the model's HTTPRoute, if ReconcileRoute found one.
func (h *externalModelHandler) NotReadyReason() (maasv1alpha1.ConditionReason, string) {
	return h.notReadyReason, h.notReadyMessage
}

// GetModelEndpoint returns the shared gateway base URL for the ExternalModel.
// Matches LLMInferenceService BBR catalog URLs (https://{gatewayHost}) so clients
// use one base_url and select the model via body.model / X-Gateway-Model-Name.
// Path-based HTTPRoute rules remain for backward-compatible clients.
func (h *externalModelHandler) GetModelEndpoint(ctx context.Context, log logr.Logger, model *maasv1alpha1.MaaSModelRef) (string, error) {
	extModelName := model.Spec.ModelRef.Name
	gatewayName := model.Status.HTTPRouteGatewayName
	gatewayNS := model.Status.HTTPRouteGatewayNamespace

	if len(model.Status.HTTPRouteHostnames) > 0 {
		markOpenShiftRouteLookupNotApplicable(
			model, "OpenShift Route lookup is not applicable: the HTTPRoute hostname is used directly")
		return fmt.Sprintf("https://%s", model.Status.HTTPRouteHostnames[0]), nil
	}

	gateway := &gatewayapiv1.Gateway{}
	key := client.ObjectKey{Name: gatewayName, Namespace: gatewayNS}
	if err := h.r.Get(ctx, key, gateway); err != nil {
		markOpenShiftRouteLookupNotEvaluated(
			model, "OpenShift Route lookup was not evaluated: the Gateway is unavailable")
		return "", fmt.Errorf("failed to get gateway %s/%s: %w", gatewayNS, gatewayName, err)
	}

	for _, listener := range gateway.Spec.Listeners {
		if listener.Hostname != nil {
			return h.r.withOpenShiftRouteFallback(
				ctx, log, model, fmt.Sprintf("https://%s", string(*listener.Hostname)), gatewayName, gatewayNS)
		}
	}

	for _, addr := range gateway.Status.Addresses {
		if addr.Type != nil && *addr.Type == gatewayapiv1.HostnameAddressType {
			return h.r.withOpenShiftRouteFallback(
				ctx, log, model, fmt.Sprintf("https://%s", addr.Value), gatewayName, gatewayNS)
		}
	}
	if len(gateway.Status.Addresses) > 0 {
		log.Info("Using IP-based gateway address; TLS hostname verification may fail",
			"address", gateway.Status.Addresses[0].Value, "model", extModelName)
		return h.r.withOpenShiftRouteFallback(
			ctx, log, model, fmt.Sprintf("https://%s", gateway.Status.Addresses[0].Value), gatewayName, gatewayNS)
	}

	markOpenShiftRouteLookupNotEvaluated(
		model, "OpenShift Route lookup was not evaluated: the Gateway has no hostname or addresses")
	return "", fmt.Errorf("unable to determine endpoint: gateway %s/%s has no hostname or addresses", gatewayNS, gatewayName)
}

// ResolveModelAlias returns the model identity clients use in requests: the
// ExternalModel's client-facing spec.modelName when set, otherwise the
// ExternalModel CR name. The gateway serves the model at
// /{namespace}/{client-facing name} and body-routed requests carry the same
// name, so the alias must match it. GET /v1/models returns the same identity.
func (h *externalModelHandler) ResolveModelAlias(ctx context.Context, log logr.Logger, model *maasv1alpha1.MaaSModelRef) (string, error) {
	key := types.NamespacedName{Name: model.Spec.ModelRef.Name, Namespace: model.Namespace}
	inferenceEM := &unstructured.Unstructured{}
	inferenceEM.SetGroupVersionKind(inferenceExternalModelGVK)
	err := h.r.Get(ctx, key, inferenceEM)
	if apierrors.IsNotFound(err) || apimeta.IsNoMatchError(err) {
		// Not-yet-created or legacy maas.opendatahub.io ExternalModel: there
		// is no client-facing name to honor, so the CR name is the identity.
		return model.Spec.ModelRef.Name, nil
	}
	if err != nil {
		return "", fmt.Errorf("failed to get ExternalModel %s: %w", model.Spec.ModelRef.Name, err)
	}
	if modelName, found, _ := unstructured.NestedString(inferenceEM.Object, "spec", "modelName"); found && modelName != "" {
		return modelName, nil
	}
	return model.Spec.ModelRef.Name, nil
}

// CleanupOnDelete is called when the MaaSModelRef is deleted.
// ExternalModel: the ExternalModel reconciler handles cleanup of all resources via finalizer.
func (h *externalModelHandler) CleanupOnDelete(ctx context.Context, log logr.Logger, model *maasv1alpha1.MaaSModelRef) error {
	return nil
}

// externalModelRouteResolver returns the HTTPRoute name/namespace for ExternalModel.
// Used by findHTTPRouteForModel and by AuthPolicy/Subscription controllers to attach policies.
type externalModelRouteResolver struct{}

func (externalModelRouteResolver) HTTPRouteForModel(ctx context.Context, c client.Reader, model *maasv1alpha1.MaaSModelRef) (routeName, routeNamespace string, err error) {
	routeNamespace = model.Namespace

	// Read route name from inference ExternalModel status if available.
	// If the inference ExternalModel exists but status.httpRouteName is not set yet,
	// signal not-ready rather than falling back to maas-<name>: that fallback only
	// applies to the legacy maas.opendatahub.io/ExternalModel flow where the MaaS
	// ExternalModel reconciler itself creates the maas-prefixed HTTPRoute.
	if c != nil {
		key := types.NamespacedName{Name: model.Spec.ModelRef.Name, Namespace: model.Namespace}
		inferenceEM := &unstructured.Unstructured{}
		inferenceEM.SetGroupVersionKind(inferenceExternalModelGVK)
		if err := c.Get(ctx, key, inferenceEM); err == nil {
			if routes := externalModelGatewayRoutes(inferenceEM); routes != nil {
				// Follow the gateway MaaSModelRef reconcile selected for the model's tenant: it
				// records the gateway only once the selected route is validated and accepted.
				gateway := types.NamespacedName{Name: model.Status.HTTPRouteGatewayName, Namespace: model.Status.HTTPRouteGatewayNamespace}
				if route := routes[gateway]; route.Name != "" {
					return route.Name, route.Namespace, nil
				}
				return "", routeNamespace, fmt.Errorf("%w: inference ExternalModel %s/%s has no ready route selected for MaaSModelRef %s",
					ErrHTTPRouteNotFound, routeNamespace, model.Spec.ModelRef.Name, model.Name)
			}
			if name := ippExternalModelRouteName(inferenceEM); name != "" {
				return name, routeNamespace, nil
			}
			return "", routeNamespace, fmt.Errorf("%w: inference ExternalModel %s/%s status.httpRouteName not set yet",
				ErrHTTPRouteNotFound, routeNamespace, model.Spec.ModelRef.Name)
		} else if !apierrors.IsNotFound(err) && !apimeta.IsNoMatchError(err) {
			return "", routeNamespace, fmt.Errorf("failed to get inference ExternalModel %s/%s: %w",
				model.Namespace, model.Spec.ModelRef.Name, err)
		}
	}

	// Inference ExternalModel not found — fall back to legacy maas.opendatahub.io naming.
	routeName = modelnaming.ExternalModelResourceName(model.Spec.ModelRef.Name)
	return routeName, routeNamespace, nil
}
