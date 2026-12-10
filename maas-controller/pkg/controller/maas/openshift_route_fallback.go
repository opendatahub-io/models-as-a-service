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
	"net/url"
	"sort"

	"github.com/go-logr/logr"
	routv1 "github.com/openshift/api/route/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/selection"
	"sigs.k8s.io/controller-runtime/pkg/client"

	maasv1alpha1 "github.com/opendatahub-io/models-as-a-service/maas-controller/api/maas/v1alpha1"
)

const gatewayNameLabel = "gateway.networking.k8s.io/gateway-name"

var errOpenShiftRouteLookup = errors.New("OpenShift Route lookup failed")

// GatewayNameLabelSelector is the label selector for the dedicated Gateway Route and Service cache.
func GatewayNameLabelSelector() labels.Selector { //nolint:ireturn // controller-runtime cache configuration requires the interface.
	requirement, err := labels.NewRequirement(gatewayNameLabel, selection.Exists, nil)
	if err != nil {
		panic(fmt.Sprintf("build Gateway resource label selector: %v", err))
	}
	return labels.NewSelector().Add(*requirement)
}

type openShiftRouteEndpoint struct {
	Protocol string
	Host     string
}

func (r *MaaSModelRefReconciler) withOpenShiftRouteFallback(
	ctx context.Context,
	log logr.Logger,
	model *maasv1alpha1.MaaSModelRef,
	endpoint string,
	gatewayName string,
	gatewayNamespace string,
) (string, error) {
	// The reconciler publishes spec.endpointOverride instead of this endpoint,
	// so a Route lookup could only fail the reconcile without changing it.
	if model.Spec.EndpointOverride != "" {
		markOpenShiftRouteLookupNotApplicable(
			model, "OpenShift Route lookup is not applicable: spec.endpointOverride is set")
		return endpoint, nil
	}
	parsed, err := url.Parse(endpoint)
	if err != nil {
		setOpenShiftRouteLookupCondition(
			model,
			metav1.ConditionUnknown,
			maasv1alpha1.ReasonUnknown,
			"OpenShift Route lookup was not evaluated: the model endpoint could not be parsed",
		)
		return "", fmt.Errorf("parse model endpoint %q: %w", endpoint, err)
	}
	if !isClusterLocalHostname(parsed.Hostname()) {
		markOpenShiftRouteLookupNotApplicable(
			model, "OpenShift Route fallback is not applicable: the model endpoint is not cluster-local")
		return endpoint, nil
	}

	routeEndpoint, found, err := r.openShiftRouteEndpoint(ctx, log, gatewayName, gatewayNamespace)
	if err != nil {
		return "", fmt.Errorf("%w: %w", errOpenShiftRouteLookup, err)
	}
	if !found {
		setOpenShiftRouteLookupCondition(
			model,
			metav1.ConditionFalse,
			maasv1alpha1.ReasonNotFound,
			fmt.Sprintf("no admitted secure OpenShift Route found for Gateway %s in namespace %s", gatewayName, gatewayNamespace),
		)
		return endpoint, nil
	}

	setOpenShiftRouteLookupCondition(model, metav1.ConditionTrue, maasv1alpha1.ReasonReconciled, "")
	parsed.Scheme = routeEndpoint.Protocol
	parsed.Host = routeEndpoint.Host
	return parsed.String(), nil
}

func (r *MaaSModelRefReconciler) openShiftRouteEndpoint(
	ctx context.Context,
	log logr.Logger,
	gatewayName string,
	gatewayNamespace string,
) (openShiftRouteEndpoint, bool, error) {
	services, err := r.listGatewayServices(ctx, gatewayNamespace, gatewayName, true)
	if err != nil {
		return openShiftRouteEndpoint{}, false, err
	}
	serviceNames := gatewayServiceNames(services, gatewayName)
	if len(serviceNames) == 0 {
		services, err = r.listGatewayServices(ctx, gatewayNamespace, gatewayName, false)
		if err != nil {
			return openShiftRouteEndpoint{}, false, err
		}
		serviceNames = gatewayServiceNames(services, gatewayName)
		if len(serviceNames) == 0 {
			return openShiftRouteEndpoint{}, false, nil
		}
	}

	routes, err := r.listGatewayRoutes(ctx, gatewayNamespace, gatewayName, true)
	if err != nil {
		return openShiftRouteEndpoint{}, false, err
	}
	endpoints := admittedHostOnlyRouteEndpoints(routes, serviceNames)
	if len(endpoints) == 0 || endpoints[0].Protocol == "http" {
		services, err = r.listGatewayServices(ctx, gatewayNamespace, gatewayName, false)
		if err != nil {
			return openShiftRouteEndpoint{}, false, err
		}
		apiServiceNames := gatewayServiceNames(services, gatewayName)
		serviceNames = apiServiceNames

		routes, err = r.listGatewayRoutes(ctx, gatewayNamespace, gatewayName, false)
		if err != nil {
			return openShiftRouteEndpoint{}, false, err
		}
		apiEndpoints := admittedHostOnlyRouteEndpoints(routes, serviceNames)
		if len(apiEndpoints) > 0 {
			endpoints = apiEndpoints
		}
	}

	if len(endpoints) == 0 {
		return openShiftRouteEndpoint{}, false, nil
	}

	return endpoints[0], true, nil
}

func admittedHostOnlyRouteEndpoints(
	routes *routv1.RouteList,
	serviceNames map[string]struct{},
) []openShiftRouteEndpoint {
	endpoints := make([]openShiftRouteEndpoint, 0)
	for i := range routes.Items {
		route := routes.Items[i]
		if endpoint, ok := admittedHostOnlyRouteEndpoint(route, serviceNames); ok {
			endpoints = append(endpoints, endpoint)
		}
	}
	sort.SliceStable(endpoints, func(left, right int) bool {
		if endpoints[left].Protocol != endpoints[right].Protocol {
			return endpoints[left].Protocol == "https"
		}
		return endpoints[left].Host < endpoints[right].Host
	})
	return endpoints
}

func (r *MaaSModelRefReconciler) listGatewayServices(
	ctx context.Context,
	gatewayNamespace string,
	gatewayName string,
	useCache bool,
) (*corev1.ServiceList, error) {
	services, err := listGatewayResources(
		r, ctx, &corev1.ServiceList{}, gatewayNamespace, gatewayName, useCache)
	if err != nil {
		return nil, fmt.Errorf("list Gateway Services in namespace %s: %w", gatewayNamespace, err)
	}
	return services, nil
}

func (r *MaaSModelRefReconciler) listGatewayRoutes(
	ctx context.Context,
	gatewayNamespace string,
	gatewayName string,
	useCache bool,
) (*routv1.RouteList, error) {
	routes, err := listGatewayResources(
		r, ctx, &routv1.RouteList{}, gatewayNamespace, gatewayName, useCache)
	if err != nil {
		return nil, fmt.Errorf("list Gateway Routes in namespace %s: %w", gatewayNamespace, err)
	}
	return routes, nil
}

func listGatewayResources[T client.ObjectList](
	r *MaaSModelRefReconciler,
	ctx context.Context,
	list T,
	gatewayNamespace string,
	gatewayName string,
	useCache bool,
) (T, error) {
	if useCache {
		if r.gatewayResourceCache == nil {
			return list, nil
		}
		options := []client.ListOption{
			client.InNamespace(gatewayNamespace),
			client.MatchingLabels{gatewayNameLabel: gatewayName},
		}
		if err := r.gatewayResourceCache.List(ctx, list, options...); err != nil {
			if optionalAPIUnavailable(err) {
				return list, nil
			}
			return list, err
		}
		return list, nil
	}

	if err := r.apiReader().List(ctx, list, client.InNamespace(gatewayNamespace)); err != nil {
		if optionalAPIUnavailable(err) {
			return list, nil
		}
		return list, err
	}
	return list, nil
}

func (r *MaaSModelRefReconciler) apiReader() client.Reader { //nolint:ireturn // controller-runtime provides the reader as an interface.
	if r.APIReader != nil {
		return r.APIReader
	}
	return r.Client
}

func optionalAPIUnavailable(err error) bool {
	return apierrors.IsNotFound(err) || apimeta.IsNoMatchError(err)
}

func gatewayServiceNames(services *corev1.ServiceList, gatewayName string) map[string]struct{} {
	serviceNames := make(map[string]struct{})
	for _, service := range services.Items {
		if service.Spec.Selector[gatewayNameLabel] == gatewayName {
			serviceNames[service.Name] = struct{}{}
		}
	}
	return serviceNames
}

func admittedHostOnlyRouteEndpoint(
	route routv1.Route,
	serviceNames map[string]struct{},
) (openShiftRouteEndpoint, bool) {
	if route.Spec.To.Kind != "" && route.Spec.To.Kind != "Service" {
		return openShiftRouteEndpoint{}, false
	}
	if _, targetsGateway := serviceNames[route.Spec.To.Name]; !targetsGateway {
		return openShiftRouteEndpoint{}, false
	}
	if route.Spec.To.Weight != nil && *route.Spec.To.Weight == 0 {
		return openShiftRouteEndpoint{}, false
	}
	if len(route.Spec.AlternateBackends) > 0 {
		return openShiftRouteEndpoint{}, false
	}
	if route.Spec.Path != "" {
		return openShiftRouteEndpoint{}, false
	}
	if !secureRouteTLS(route) {
		return openShiftRouteEndpoint{}, false
	}

	host := admittedRouteHost(route)
	if host == "" {
		return openShiftRouteEndpoint{}, false
	}
	return openShiftRouteEndpoint{Protocol: "https", Host: host}, true
}

// Reencrypt is the supported Route termination because the fallback cannot verify
// that a passthrough Route host is covered by the Gateway certificate.
func secureRouteTLS(route routv1.Route) bool {
	if route.Spec.TLS == nil {
		return false
	}
	if route.Spec.TLS.Termination != routv1.TLSTerminationReencrypt {
		return false
	}
	return route.Spec.TLS.InsecureEdgeTerminationPolicy != routv1.InsecureEdgeTerminationPolicyAllow
}
func admittedRouteHost(route routv1.Route) string {
	for _, ingress := range route.Status.Ingress {
		if ingress.Host == "" {
			continue
		}
		for _, condition := range ingress.Conditions {
			if condition.Type == routv1.RouteAdmitted && condition.Status == corev1.ConditionTrue {
				return ingress.Host
			}
		}
	}
	return ""
}
