package fromref

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	clienttesting "k8s.io/client-go/testing"

	localResourcev1alpha1 "github.com/krateoplatformops/git-provider/apis/localresource/v1alpha1"
)

const crNamespace = "team-a"

func ref(apiVersion, resource, namespace, name string) *localResourcev1alpha1.ResourceRef {
	return &localResourcev1alpha1.ResourceRef{ApiVersion: apiVersion, Resource: resource, Namespace: namespace, Name: name}
}

// The forms that are refused from the fields alone, and the controls that are not.
var secretForms = map[string]*localResourcev1alpha1.ResourceRef{
	"secrets":            ref("v1", "secrets", crNamespace, "own"),
	"secret":             ref("v1", "secret", crNamespace, "own"),
	"Secrets":            ref("v1", "Secrets", crNamespace, "own"),
	"SECRETS":            ref("v1", "SECRETS", crNamespace, "own"),
	"Secret":             ref("v1", "Secret", crNamespace, "own"),
	"another version":    ref("v2", "secrets", crNamespace, "own"),
	"no namespace":       ref("v1", "secrets", "", "other"),
	"no version at all":  ref("", "secrets", crNamespace, "own"),
	"surrounding blanks": ref("v1", " secrets ", crNamespace, "own"),
}

var notPlain = map[string]*localResourcev1alpha1.ResourceRef{
	"an upper case resource":          ref("v1", "ConfigMaps", crNamespace, "plain"),
	"an empty resource":               ref("v1", "", crNamespace, "plain"),
	"a blank in the apiVersion":       ref("v1 ", "configmaps", crNamespace, "plain"),
	"an upper case version":           ref("V1", "configmaps", crNamespace, "plain"),
	"an empty apiVersion":             ref("", "configmaps", crNamespace, "plain"),
	"a blank in the name":             ref("v1", "configmaps", crNamespace, "plain own"),
	"an empty name":                   ref("v1", "configmaps", crNamespace, ""),
	"an upper case namespace":         ref("v1", "configmaps", "Team-A", "plain"),
	"a namespace that is not the own": ref("v1", "configmaps", "team-b", "plain"),
	"an empty namespace":              ref("v1", "configmaps", "", "plain"),
	"a cluster-scoped Namespace":      ref("v1", "namespaces", "", "kube-system"),
	"a cluster-scoped cluster role":   ref("rbac.authorization.k8s.io/v1", "clusterroles", "", "system:aggregate-to-admin"),
}

var plainForms = map[string]*localResourcev1alpha1.ResourceRef{
	"a ConfigMap in the own namespace":     ref("v1", "configmaps", crNamespace, "plain"),
	"a Deployment":                         ref("apps/v1", "deployments", crNamespace, "web"),
	"a custom resource":                    ref("example.com/v1alpha1", "widgets", crNamespace, "w-1"),
	"a name with dots":                     ref("v1", "configmaps", crNamespace, "kube-root-ca.crt"),
	"a resource that only starts like one": ref("v1", "secretstores", crNamespace, "s"),
	"a resource that ends like one":        ref("example.com/v1", "mysecrets", crNamespace, "s"),
}

func TestValidateRefusesSecretsInEveryForm(t *testing.T) {
	var first string
	for name, r := range secretForms {
		t.Run(name, func(t *testing.T) {
			err := Validate(r, crNamespace)
			var refusal *Refusal
			require.ErrorAs(t, err, &refusal)
			require.Contains(t, err.Error(), "A Secret is not copied into a repository.")
			// One text for every spelling, whatever else the reference says.
			if first == "" {
				first = err.Error()
			}
			require.Equal(t, first, err.Error())
		})
	}
}

func TestValidateRefusesWhatIsNotPlainNames(t *testing.T) {
	for name, r := range notPlain {
		t.Run(name, func(t *testing.T) {
			var refusal *Refusal
			require.ErrorAs(t, Validate(r, crNamespace), &refusal)
		})
	}
}

// The controls: every plain reference is accepted, including names that merely look like what is
// refused.
func TestValidateAcceptsPlainReferences(t *testing.T) {
	for name, r := range plainForms {
		t.Run(name, func(t *testing.T) {
			require.NoError(t, Validate(r, crNamespace))
		})
	}
}

// ---- the reader ----

func object(apiVersion, kind, namespace, name string) *unstructured.Unstructured {
	u := &unstructured.Unstructured{}
	u.SetAPIVersion(apiVersion)
	u.SetKind(kind)
	u.SetNamespace(namespace)
	u.SetName(name)
	return u
}

func newReader(t *testing.T) (*Reader, *dynamicfake.FakeDynamicClient) {
	t.Helper()
	dyn := dynamicfake.NewSimpleDynamicClient(runtime.NewScheme())
	return &Reader{Dynamic: dyn}, dyn
}

func seed(t *testing.T, dyn *dynamicfake.FakeDynamicClient, gvr schema.GroupVersionResource, u *unstructured.Unstructured) {
	t.Helper()
	_, err := dyn.Resource(gvr).Namespace(u.GetNamespace()).Create(context.Background(), u, metav1.CreateOptions{})
	require.NoError(t, err)
	dyn.ClearActions()
}

// A refused reference is not read: no request to the dynamic client, and Get returns the same
// refusal as Check.
func TestReaderRefusedFormsSendNothing(t *testing.T) {
	all := map[string]*localResourcev1alpha1.ResourceRef{}
	for k, v := range secretForms {
		all["secret: "+k] = v
	}
	for k, v := range notPlain {
		all["not plain: "+k] = v
	}
	for name, r := range all {
		t.Run(name, func(t *testing.T) {
			reader, dyn := newReader(t)

			checked := reader.Check(context.Background(), r, crNamespace)
			_, got := reader.Get(context.Background(), r, crNamespace)

			var refusal *Refusal
			require.ErrorAs(t, checked, &refusal)
			require.ErrorAs(t, got, &refusal)
			require.Equal(t, checked.Error(), got.Error())
			require.Empty(t, dyn.Actions(), "a refused reference must send no request")
		})
	}
}

// The controls: plain references are read.
func TestReaderReadsPlainReferences(t *testing.T) {
	cases := map[string]struct {
		ref *localResourcev1alpha1.ResourceRef
		gvr schema.GroupVersionResource
		obj *unstructured.Unstructured
	}{
		"a ConfigMap in the own namespace": {
			ref("v1", "configmaps", crNamespace, "plain"),
			schema.GroupVersionResource{Version: "v1", Resource: "configmaps"},
			object("v1", "ConfigMap", crNamespace, "plain"),
		},
		"a Deployment": {
			ref("apps/v1", "deployments", crNamespace, "web"),
			schema.GroupVersionResource{Group: "apps", Version: "v1", Resource: "deployments"},
			object("apps/v1", "Deployment", crNamespace, "web"),
		},
		"a custom resource": {
			ref("example.com/v1", "widgets", crNamespace, "w-1"),
			schema.GroupVersionResource{Group: "example.com", Version: "v1", Resource: "widgets"},
			object("example.com/v1", "Widget", crNamespace, "w-1"),
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			reader, dyn := newReader(t)
			seed(t, dyn, tc.gvr, tc.obj)

			u, err := reader.Get(context.Background(), tc.ref, crNamespace)

			require.NoError(t, err)
			require.Equal(t, tc.ref.Name, u.GetName())
			require.Len(t, dyn.Actions(), 1)
			get, ok := dyn.Actions()[0].(clienttesting.GetAction)
			require.True(t, ok)
			require.Equal(t, tc.gvr, get.GetResource())
			require.Equal(t, tc.ref.Namespace, get.GetNamespace())
			require.Equal(t, tc.ref.Name, get.GetName())
		})
	}
}

// A Secret of any group that comes back is not handed on.
// Kinds that only contain the word are returned.
func TestReaderRefusesTheKindSecretThatComesBack(t *testing.T) {
	reader, dyn := newReader(t)
	cm := schema.GroupVersionResource{Version: "v1", Resource: "configmaps"}

	for _, apiVersion := range []string{"v1", "example.com/v1"} {
		seed(t, dyn, cm, object(apiVersion, "Secret", crNamespace, "odd-"+map[string]string{"v1": "core", "example.com/v1": "group"}[apiVersion]))
	}
	for _, name := range []string{"odd-core", "odd-group"} {
		u, err := reader.Get(context.Background(), ref("v1", "configmaps", crNamespace, name), crNamespace)
		var refusal *Refusal
		require.ErrorAs(t, err, &refusal)
		require.Nil(t, u)
		require.Contains(t, err.Error(), "A Secret is not copied into a repository.")
	}

	// Controls: similarly named kinds are returned.
	for i, kind := range []string{"SecretStore", "ExternalSecret"} {
		name := []string{"store", "ext"}[i]
		seed(t, dyn, cm, object("example.com/v1", kind, crNamespace, name))
		u, err := reader.Get(context.Background(), ref("v1", "configmaps", crNamespace, name), crNamespace)
		require.NoError(t, err, kind)
		require.Equal(t, name, u.GetName())
	}
}

// An object that comes back without the namespace of the
// LocalResource, or without any, is not handed on.
func TestReaderRefusesAnObjectOutsideTheNamespaceThatComesBack(t *testing.T) {
	for name, namespace := range map[string]string{"not namespaced": "", "of another namespace": "team-b"} {
		t.Run(name, func(t *testing.T) {
			reader, dyn := newReader(t)
			dyn.PrependReactor("get", "configmaps", func(clienttesting.Action) (bool, runtime.Object, error) {
				return true, object("v1", "ConfigMap", namespace, "plain"), nil
			})

			u, err := reader.Get(context.Background(), ref("v1", "configmaps", crNamespace, "plain"), crNamespace)

			var refusal *Refusal
			require.ErrorAs(t, err, &refusal)
			require.Nil(t, u)
		})
	}
}

// A read that the rights do not cover: the message names the kind, the namespace and the chart values.
func TestReaderSaysWhichKindIsNotAllowed(t *testing.T) {
	r, dyn := newReader(t)
	dyn.PrependReactor("get", "deployments", func(clienttesting.Action) (bool, runtime.Object, error) {
		return true, nil, apierrors.NewForbidden(schema.GroupResource{Group: "apps", Resource: "deployments"}, "x", errors.New("no rule"))
	})
	_, err := r.Get(context.Background(), ref("apps/v1", "deployments", "team-a", "x"), "team-a")
	if err == nil || !apierrors.IsForbidden(err) {
		t.Fatalf("got %v, want a forbidden read", err)
	}
	for _, want := range []string{"deployments.apps", `namespace "team-a"`, "fromRef.resources", "secretAccess", "is forbidden"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("%q is not in %q", want, err)
		}
	}
}
