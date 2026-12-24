/*
Copyright 2026.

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

// Package selfmanifests_test guards the maas-controller deploy kustomize
// trees: the OpenShift-only RBAC lives in rbac/ocp and only the default
// kustomization pulls it in, and the XKS overlay inherits default without
// the OpenShift-specific resources, so it must not regress to shipping
// OpenShift-only RBAC, monitoring objects or service-ca wiring.
package selfmanifests_test

import (
	"fmt"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/kustomize/api/krusty"
	"sigs.k8s.io/kustomize/kyaml/filesys"
)

const (
	defaultDir    = "../../../deployment/base/maas-controller/default"
	xksDir        = "../../../deployment/base/maas-controller/overlays/xks"
	ocpRoleName   = "maas-controller-ocp-role"
	webhookCertNS = "opendatahub"
)

// openShiftAPIGroups are the apiGroups only a OpenShift cluster serves.
var openShiftAPIGroups = []string{"route.openshift.io", "oauth.openshift.io", "config.openshift.io"}

func render(t *testing.T, dir string) []unstructured.Unstructured {
	t.Helper()
	k := krusty.MakeKustomizer(krusty.MakeDefaultOptions())
	resMap, err := k.Run(filesys.MakeFsOnDisk(), dir)
	if err != nil {
		t.Fatalf("kustomize build %s: %v", dir, err)
	}
	resources := resMap.Resources()
	out := make([]unstructured.Unstructured, 0, len(resources))
	for i := range resources {
		m, err := resources[i].Map()
		if err != nil {
			t.Fatalf("resource map: %v", err)
		}
		normalizeJSONTypes(m)
		out = append(out, unstructured.Unstructured{Object: m})
	}
	return out
}

// normalizeJSONTypes converts kustomize's yaml-typed scalars to the types
// apimachinery's JSON round-trip (used by the unstructured accessors) expects.
func normalizeJSONTypes(obj map[string]any) {
	for k, v := range obj {
		obj[k] = normalizeValue(v)
	}
}

func normalizeValue(v any) any {
	switch val := v.(type) {
	case int:
		return int64(val)
	case map[string]any:
		normalizeJSONTypes(val)
		return val
	case []any:
		for i, item := range val {
			val[i] = normalizeValue(item)
		}
		return val
	default:
		return v
	}
}

func find(resources []unstructured.Unstructured, kind, name string) *unstructured.Unstructured {
	for i := range resources {
		if resources[i].GetKind() == kind && resources[i].GetName() == name {
			return &resources[i]
		}
	}
	return nil
}

func openShiftRuleKeys(t *testing.T, role unstructured.Unstructured) []string {
	t.Helper()
	var granted []string
	rules, _, _ := unstructured.NestedSlice(role.Object, "rules")
	for _, entry := range rules {
		rule, ok := entry.(map[string]any)
		if !ok {
			continue
		}
		groups, _, _ := unstructured.NestedStringSlice(rule, "apiGroups")
		for _, group := range groups {
			for _, want := range openShiftAPIGroups {
				if group == want {
					verbs, _, _ := unstructured.NestedStringSlice(rule, "verbs")
					resources, _, _ := unstructured.NestedStringSlice(rule, "resources")
					granted = append(granted, fmt.Sprintf("%v %v %v", group, resources, verbs))
				}
			}
		}
	}
	return granted
}

// The default kustomization carries the OpenShift-only RBAC, the
// ServiceMonitor, and renders the webhook Service into the target namespace.
func TestDefaultIncludesOpenShiftParts(t *testing.T) {
	resources := render(t, defaultDir)

	ocp := find(resources, "ClusterRole", ocpRoleName)
	if ocp == nil {
		t.Fatalf("default is missing the OpenShift-only ClusterRole %s", ocpRoleName)
	}
	if len(openShiftRuleKeys(t, *ocp)) == 0 {
		t.Errorf("%s grants no OpenShift-only rules; it should not be empty", ocpRoleName)
	}
	if find(resources, "ServiceMonitor", "maas-controller-metrics") == nil {
		t.Error("default is missing the ServiceMonitor maas-controller-metrics")
	}
	webhookService := find(resources, "Service", "maas-controller-webhook-service")
	if webhookService == nil {
		t.Fatal("default is missing the webhook Service")
	}
	if ns := webhookService.GetNamespace(); ns != webhookCertNS {
		t.Errorf("default webhook Service namespace = %q, want %q", ns, webhookCertNS)
	}
	webhookConfig := find(resources, "ValidatingWebhookConfiguration", "maas-validating-webhook-configuration")
	if webhookConfig == nil {
		t.Fatal("default is missing the ValidatingWebhookConfiguration")
	}
	if _, found, _ := unstructured.NestedString(webhookConfig.Object,
		"metadata", "annotations", "service.beta.openshift.io/inject-cabundle"); !found {
		t.Error("default webhook configuration lacks the OpenShift CA bundle injection annotation")
	}
}

// The XKS overlay inherits default and keeps maas-controller deployable and
// secure on a non-OpenShift cluster: no OpenShift-only RBAC or monitoring,
// no service-ca wiring, TLS from cert-manager driven by params, and ingress
// restricted to probes and webhook calls.
func TestXKSOverlayIsDeployableWithoutOpenShift(t *testing.T) {
	resources := render(t, xksDir)

	var (
		paramsNamespace  string
		xksIssuer        string
		sawIngressPolicy bool
	)
	for i := range resources {
		resource := resources[i]
		switch resource.GetKind() {
		case "ClusterRole":
			if resource.GetName() == ocpRoleName {
				t.Errorf("XKS overlay ships the OpenShift-only ClusterRole %s", ocpRoleName)
			}
		case "ClusterRoleBinding":
			if resource.GetName() == "maas-controller-ocp-rolebinding" {
				t.Error("XKS overlay ships the OpenShift-only ClusterRoleBinding maas-controller-ocp-rolebinding")
			}
		case "ServiceMonitor":
			t.Errorf("XKS overlay ships the ServiceMonitor %s", resource.GetName())
		case "NetworkPolicy":
			// Exactly one policy: probes (8081) and webhook calls (9443).
			// The base's monitoring policy (OpenShift monitoring namespace) must be gone.
			if resource.GetName() != "maas-controller-xks-ingress" {
				t.Errorf("XKS overlay ships unexpected NetworkPolicy %s", resource.GetName())
				continue
			}
			sawIngressPolicy = true
			ingress, _, _ := unstructured.NestedSlice(resource.Object, "spec", "ingress")
			var gotPorts []int64
			for _, entry := range ingress {
				rule, _ := entry.(map[string]any)
				rulePorts, _, _ := unstructured.NestedSlice(rule, "ports")
				// A rule without ports admits all ports; reject it.
				if len(rulePorts) == 0 {
					t.Error("XKS ingress policy has an ingress rule without ports; it would admit all traffic")
					continue
				}
				for _, p := range rulePorts {
					port, _ := p.(map[string]any)
					if protocol, _ := port["protocol"].(string); protocol != "TCP" {
						t.Errorf("XKS ingress policy port %v uses protocol %q, want TCP", port["port"], protocol)
					}
					portNum, _ := port["port"].(int64)
					gotPorts = append(gotPorts, portNum)
				}
			}
			// Exact port list: both ports present, no duplicates, no extras.
			wantPorts := []int64{8081, 9443}
			if len(gotPorts) != len(wantPorts) {
				t.Errorf("XKS ingress policy ports = %v, want exactly %v (duplicates count)", gotPorts, wantPorts)
			}
			gotSet := map[int64]bool{}
			for _, port := range gotPorts {
				gotSet[port] = true
			}
			for _, port := range wantPorts {
				if !gotSet[port] {
					t.Errorf("XKS ingress policy is missing port %d", port)
				}
			}
			for port := range gotSet {
				if port != 8081 && port != 9443 {
					t.Errorf("XKS ingress policy allows port %d, want only 8081 and 9443", port)
				}
			}
		case "ConfigMap":
			if resource.GetName() == "maas-parameters" {
				// The merged params carry both the inherited base keys and
				// the xKS-only keys; the empty monitoring-namespace override
				// disables the usage-logs path on xKS.
				for _, key := range []string{"maas-controller-image", "namespace", "ISSUER_REF_NAME", "gateway-namespace", "monitoring-namespace"} {
					if _, found, _ := unstructured.NestedString(resource.Object, "data", key); !found {
						t.Errorf("XKS maas-parameters ConfigMap lacks key %q (base params must be inherited, xKS params merged)", key)
					}
				}
				if v, _, _ := unstructured.NestedString(resource.Object, "data", "monitoring-namespace"); v != "" {
					t.Errorf("XKS maas-parameters monitoring-namespace = %q, want empty (disables the usage-logs path)", v)
				}
				paramsNamespace, _ = resource.Object["data"].(map[string]any)["namespace"].(string)
				xksIssuer, _ = resource.Object["data"].(map[string]any)["ISSUER_REF_NAME"].(string)
			}
		case "ValidatingWebhookConfiguration":
			if resource.GetName() != "maas-validating-webhook-configuration" {
				continue
			}
			if _, found, _ := unstructured.NestedString(resource.Object,
				"metadata", "annotations", "service.beta.openshift.io/inject-cabundle"); found {
				t.Error("XKS webhook configuration keeps the OpenShift CA bundle injection annotation")
			}
		}
	}

	webhookConfig := find(resources, "ValidatingWebhookConfiguration", "maas-validating-webhook-configuration")
	if webhookConfig == nil {
		t.Fatal("XKS overlay is missing the ValidatingWebhookConfiguration")
	}
	// The render order is not guaranteed, so assert params-derived fields
	// after collecting the whole render.
	caFrom, _, _ := unstructured.NestedString(webhookConfig.Object,
		"metadata", "annotations", "cert-manager.io/inject-ca-from")
	if want := paramsNamespace + "/maas-controller-webhook-server"; caFrom != want {
		t.Errorf("XKS webhook cert-manager.io/inject-ca-from = %q, want %q", caFrom, want)
	}

	for i := range resources {
		annotations, found, _ := unstructured.NestedMap(resources[i].Object, "metadata", "annotations")
		if !found {
			continue
		}
		for key := range annotations {
			if strings.HasPrefix(key, "service.beta.openshift.io/") {
				t.Errorf("XKS resource %s/%s keeps OpenShift annotation %q",
					resources[i].GetKind(), resources[i].GetName(), key)
			}
		}
	}

	metricsCert := find(resources, "Certificate", "maas-controller-metrics")
	webhookCert := find(resources, "Certificate", "maas-controller-webhook-server")
	if metricsCert == nil || webhookCert == nil {
		t.Fatal("XKS overlay is missing the cert-manager webhook or metrics Certificate")
	}
	assertCertificate(t, *metricsCert, "maas-controller-metrics-tls", paramsNamespace, xksIssuer)
	assertCertificate(t, *webhookCert, "maas-controller-webhook-cert", paramsNamespace, xksIssuer)

	deployment := find(resources, "Deployment", "maas-controller")
	if deployment == nil {
		t.Fatal("XKS overlay is missing the maas-controller Deployment")
	}
	assertDeployment(t, *deployment)

	if !sawIngressPolicy {
		t.Error("XKS overlay is missing the controller ingress NetworkPolicy")
	}
}

// assertCertificate pins the cert-manager Certificates: they must issue into
// the Secrets the base Deployment mounts, with names derived from the
// params namespace and the issuer from the xKS params.
func assertCertificate(t *testing.T, certificate unstructured.Unstructured, secretName, namespace, issuer string) {
	t.Helper()
	if ns := certificate.GetNamespace(); ns != namespace {
		t.Errorf("XKS Certificate %s is in namespace %q, want %q (overlay-owned resources must carry the target namespace)",
			certificate.GetName(), ns, namespace)
	}
	if got, _, _ := unstructured.NestedString(certificate.Object, "spec", "secretName"); got != secretName {
		t.Errorf("XKS Certificate %s issues into Secret %q, want %q",
			certificate.GetName(), got, secretName)
	}
	if got, _, _ := unstructured.NestedString(certificate.Object, "spec", "issuerRef", "name"); got != issuer {
		t.Errorf("XKS Certificate %s issuerRef.name = %q, want %q from params", certificate.GetName(), got, issuer)
	}
	dnsNames, _, _ := unstructured.NestedStringSlice(certificate.Object, "spec", "dnsNames")
	if len(dnsNames) == 0 {
		t.Fatalf("XKS Certificate %s has no dnsNames", certificate.GetName())
	}
	if !strings.Contains(dnsNames[0], "."+namespace+".svc") {
		t.Errorf("XKS Certificate %s dnsNames %v lack the params namespace %q", certificate.GetName(), dnsNames, namespace)
	}
}

func assertDeployment(t *testing.T, deployment unstructured.Unstructured) {
	t.Helper()
	containers, _, _ := unstructured.NestedSlice(deployment.Object, "spec", "template", "spec", "containers")
	if len(containers) == 0 {
		t.Fatal("XKS Deployment has no containers")
	}
	container, _ := containers[0].(map[string]any)
	args, _, _ := unstructured.NestedStringSlice(container, "args")
	secureMetrics := false
	for _, arg := range args {
		if arg == "--metrics-secure=false" {
			t.Error("XKS Deployment disables secure metrics; cert-manager provides the serving cert")
		}
		if arg == "--metrics-secure=true" {
			secureMetrics = true
		}
	}
	if !secureMetrics {
		t.Errorf("XKS Deployment args %v lack --metrics-secure=true", args)
	}
	env, _, _ := unstructured.NestedSlice(container, "env")
	for _, e := range env {
		entry, _ := e.(map[string]any)
		name, _ := entry["name"].(string)
		value, _ := entry["value"].(string)
		switch name {
		case "MAAS_PLATFORM_MANIFESTS":
			if value != "/maas-api/deploy/overlays/xks" {
				t.Errorf("XKS Deployment MAAS_PLATFORM_MANIFESTS = %q, want /maas-api/deploy/overlays/xks", value)
			}
		case "GATEWAY_NAMESPACE":
			if value != "redhat-ods-applications" {
				t.Errorf("XKS Deployment GATEWAY_NAMESPACE = %q, want the gateway-namespace param value", value)
			}
		}
	}
}
