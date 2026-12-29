package tenantreconcile

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/kustomize/api/resource"
	kyaml "sigs.k8s.io/kustomize/kyaml/yaml"
)

func TestManifestPathForPlatform(t *testing.T) {
	t.Run("returns OCP overlay when isOCP is true", func(t *testing.T) {
		t.Setenv("MAAS_PLATFORM_MANIFESTS", "")
		path := ManifestPathForPlatform(true)
		assert.Equal(t, "/maas-api/deploy/overlays/odh", path)
	})

	t.Run("returns xKS overlay when isOCP is false", func(t *testing.T) {
		t.Setenv("MAAS_PLATFORM_MANIFESTS", "")
		path := ManifestPathForPlatform(false)
		assert.Equal(t, "/maas-api/deploy/overlays/xks", path)
	})

	t.Run("respects MAAS_PLATFORM_MANIFESTS override", func(t *testing.T) {
		t.Setenv("MAAS_PLATFORM_MANIFESTS", "/custom/path")
		path := ManifestPathForPlatform(true)
		assert.Equal(t, "/custom/path", path)
	})
}

// maas-api listens only after it has applied the database migrations. The startup probe has to reach
// the port of the overlay, and a migration needs more time than the liveness probe gives it.
func TestMaaSAPIStartupProbe(t *testing.T) {
	const defaultProgressDeadline int32 = 600 // of Kubernetes, when the Deployment sets none
	for _, overlay := range []string{"odh", "xks"} {
		t.Run(overlay, func(t *testing.T) {
			objects, err := RenderKustomize("../../../../maas-api/deploy/overlays/"+overlay, "opendatahub")
			require.NoError(t, err)

			var dep appsv1.Deployment
			for _, o := range objects {
				if o.GetKind() == "Deployment" && o.GetName() == MaaSAPIDeploymentName("") {
					require.NoError(t, runtime.DefaultUnstructuredConverter.FromUnstructured(o.Object, &dep))
				}
			}
			require.Len(t, dep.Spec.Template.Spec.Containers, 1)
			container := dep.Spec.Template.Spec.Containers[0]
			require.NotNil(t, container.StartupProbe)

			assert.Equal(t, container.LivenessProbe.HTTPGet, container.StartupProbe.HTTPGet)
			startLimit := container.StartupProbe.PeriodSeconds * container.StartupProbe.FailureThreshold
			assert.GreaterOrEqual(t, startLimit, int32(600))
			assert.Greater(t, ptr.Deref(dep.Spec.ProgressDeadlineSeconds, defaultProgressDeadline), startLimit)
			assert.Contains(t, container.Env, corev1.EnvVar{Name: "PGCONNECT_TIMEOUT", Value: "20"})
		})
	}
}

func TestRemapServiceMonitorServerName(t *testing.T) {
	t.Run("rewrites serverName for maas-api-metrics", func(t *testing.T) {
		node, err := kyaml.Parse(`apiVersion: monitoring.coreos.com/v1
kind: ServiceMonitor
metadata:
  name: maas-api-metrics
spec:
  endpoints:
    - tlsConfig:
        serverName: maas-api-metrics.opendatahub.svc
`)
		require.NoError(t, err)

		res := &resource.Resource{RNode: *node}
		require.NoError(t, remapServiceMonitorServerName(res, "odh-ai-gateway-infra"))

		m, err := res.Map()
		require.NoError(t, err)
		endpoints, found, err := unstructured.NestedSlice(m, "spec", "endpoints")
		require.NoError(t, err)
		require.True(t, found)
		require.NotEmpty(t, endpoints)
		ep, ok := endpoints[0].(map[string]any)
		require.True(t, ok)
		got, found, err := unstructured.NestedString(ep, "tlsConfig", "serverName")
		require.NoError(t, err)
		require.True(t, found)
		assert.Equal(t, "maas-api-metrics.odh-ai-gateway-infra.svc", got)
	})

	t.Run("ignores other ServiceMonitors", func(t *testing.T) {
		node, err := kyaml.Parse(`apiVersion: monitoring.coreos.com/v1
kind: ServiceMonitor
metadata:
  name: other-metrics
spec:
  endpoints:
    - tlsConfig:
        serverName: other-metrics.opendatahub.svc
`)
		require.NoError(t, err)

		res := &resource.Resource{RNode: *node}
		require.NoError(t, remapServiceMonitorServerName(res, "odh-ai-gateway-infra"))

		m, err := res.Map()
		require.NoError(t, err)
		endpoints, found, err := unstructured.NestedSlice(m, "spec", "endpoints")
		require.NoError(t, err)
		require.True(t, found)
		require.NotEmpty(t, endpoints)
		ep, ok := endpoints[0].(map[string]any)
		require.True(t, ok)
		got, found, err := unstructured.NestedString(ep, "tlsConfig", "serverName")
		require.NoError(t, err)
		require.True(t, found)
		assert.Equal(t, "other-metrics.opendatahub.svc", got)
	})
}
