// Package fixture installs the AITenant admission webhook in envtest.
package fixture

import (
	"context"
	"encoding/pem"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"

	"github.com/onsi/ginkgo/v2"
	"github.com/onsi/gomega"
	admiv1 "k8s.io/api/admissionregistration/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/yaml"

	pkgtest "github.com/opendatahub-io/models-as-a-service/maas-controller/pkg/testing"
)

// InstallAITenantWebhook directs the deployed AITenant admission rules to a local server.
func InstallAITenantWebhook(ctx context.Context, c client.Client, handler http.Handler) {
	server := httptest.NewTLSServer(handler)
	ginkgo.DeferCleanup(server.Close)

	path := filepath.Join(pkgtest.ProjectRoot(), "deployment/base/maas-controller/webhook/validating_webhook_configuration.yaml")
	data, err := os.ReadFile(path)
	gomega.Expect(err).NotTo(gomega.HaveOccurred())
	var config admiv1.ValidatingWebhookConfiguration
	gomega.Expect(yaml.Unmarshal(data, &config)).To(gomega.Succeed())
	for _, hook := range config.Webhooks {
		if hook.Name == "vaitenant.kb.io" {
			hook.ClientConfig = admiv1.WebhookClientConfig{
				URL:      &server.URL,
				CABundle: pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw}),
			}
			config.Webhooks = []admiv1.ValidatingWebhook{hook}
			gomega.Expect(c.Create(ctx, &config)).To(gomega.Succeed())
			return
		}
	}
	ginkgo.Fail("AITenant webhook missing from validating webhook configuration")
}
