package footer

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"

	localResourcev1alpha1 "github.com/krateoplatformops/git-provider/apis/localresource/v1alpha1"
	"github.com/krateoplatformops/git-provider/internal/tools/fromref"
)

// atVersion is a cluster whose every object has the given resourceVersion.
type atVersion struct {
	fromref.Getter
	version string
}

func (g atVersion) Get(context.Context, *localResourcev1alpha1.ResourceRef, string) (*unstructured.Unstructured, error) {
	u := &unstructured.Unstructured{}
	u.SetResourceVersion(g.version)
	return u, nil
}

// The hash is in the commits and in the status of existing resources. When it changes for a spec
// that did not, every one of them counts as changed after an upgrade: a new field of fromResource
// must be left out of the hash, or out of the JSON, while it is not set.
func TestSpecHashOfAFixedSpec(t *testing.T) {
	text := "kind: ConfigMap\n"
	for name, tc := range map[string]struct {
		source localResourcev1alpha1.FromResource
		want   string
	}{
		"fromString": {localResourcev1alpha1.FromResource{FileName: "config.yaml", FromString: &text}, "3f2406e251cdf3b3"},
		"fromYaml": {localResourcev1alpha1.FromResource{FileName: "config.yaml", FromYaml: &runtime.RawExtension{
			Raw: []byte(`{"apiVersion":"v1","kind":"ConfigMap","metadata":{"name":"a"}}`),
		}}, "b9907445fb3cf683"},
		"fromRef": {localResourcev1alpha1.FromResource{FileName: "config.yaml", FromRef: &localResourcev1alpha1.ResourceRef{
			ApiVersion: "v1", Resource: "configmaps", Namespace: "test-namespace", Name: "source",
		}}, "466f98189d88a1e6"},
	} {
		t.Run(name, func(t *testing.T) {
			cr := makeTestLocalResource()
			cr.Spec.FromResource = tc.source
			got, err := CalculateLocalResourceSpecHash(context.Background(), cr, atVersion{version: "42"})
			require.NoError(t, err)
			require.Equal(t, tc.want, got)
		})
	}
}
