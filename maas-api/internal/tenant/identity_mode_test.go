package tenant_test

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"

	"github.com/opendatahub-io/models-as-a-service/maas-api/internal/tenant"
)

// aitenantGetter returns one result for the AITenant ai-tenants/redteam.
type aitenantGetter struct {
	aitenant *unstructured.Unstructured
	err      error
}

func (g aitenantGetter) Get(namespace, name string) (*unstructured.Unstructured, error) {
	if namespace != "ai-tenants" || name != "redteam" {
		return nil, apierrors.NewNotFound(schema.GroupResource{Group: "maas.opendatahub.io", Resource: "aitenants"}, name)
	}
	return g.aitenant, g.err
}

// TestUsesOIDCSubjectInSync runs the cases that maas-controller tests its own copy of the rule
// with. The controller lives in a separate Go module.
func TestUsesOIDCSubjectInSync(t *testing.T) {
	controller := filepath.Join("..", "..", "..", "maas-controller")
	if _, err := os.Stat(controller); os.IsNotExist(err) {
		t.Skip("maas-controller is not checked out alongside maas-api")
	}
	data, err := os.ReadFile(filepath.Join(controller, "pkg", "platform", "tenantreconcile", "testdata", "oidc_identity_mode.json"))
	require.NoError(t, err)
	var cases []struct {
		Name        string         `json:"name"`
		AITenant    map[string]any `json:"aitenant"`
		UsesSubject bool           `json:"usesSubject"`
	}
	require.NoError(t, json.Unmarshal(data, &cases))
	require.NotEmpty(t, cases)

	for _, tc := range cases {
		t.Run(tc.Name, func(t *testing.T) {
			getter := aitenantGetter{aitenant: &unstructured.Unstructured{Object: tc.AITenant}}

			got, err := tenant.UsesOIDCSubject(getter, "ai-tenants", "redteam")

			require.NoError(t, err)
			assert.Equal(t, tc.UsesSubject, got)
		})
	}
}

func TestUsesOIDCSubject_WithoutAITenant(t *testing.T) {
	got, err := tenant.UsesOIDCSubject(aitenantGetter{}, "ai-tenants", "legacy")

	require.NoError(t, err)
	assert.False(t, got)
}

func TestUsesOIDCSubject_Unreadable(t *testing.T) {
	errRead := errors.New("cache is not synced")
	for name, getter := range map[string]aitenantGetter{
		"read error":           {err: errRead},
		"malformed conditions": {aitenant: &unstructured.Unstructured{Object: map[string]any{"status": map[string]any{"conditions": "none"}}}},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := tenant.UsesOIDCSubject(getter, "ai-tenants", "redteam")

			require.Error(t, err)
			if getter.err != nil {
				assert.ErrorIs(t, err, errRead)
			}
		})
	}
}
