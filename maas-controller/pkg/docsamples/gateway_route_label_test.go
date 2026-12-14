package docsamples_test

import (
	"os"
	"path/filepath"

	routv1 "github.com/openshift/api/route/v1"
	"sigs.k8s.io/yaml"

	pkgtest "github.com/opendatahub-io/models-as-a-service/maas-controller/pkg/testing"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

var _ = Describe("Gateway Route sample", func() {
	It("carries the Gateway name label", func() {
		path := filepath.Join(
			pkgtest.ProjectRoot(),
			"docs", "samples", "gateway-patterns", "clusterip-route-reencrypt", "openshift-route.yaml",
		)
		raw, err := os.ReadFile(filepath.Clean(path))
		Expect(err).NotTo(HaveOccurred())

		route := &routv1.Route{}
		Expect(yaml.Unmarshal(raw, route)).To(Succeed())
		Expect(route.Labels).To(HaveKeyWithValue(
			"gateway.networking.k8s.io/gateway-name", "maas-default-gateway"))
	})
})
