//go:build integration
// +build integration

package localresource

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/yaml"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/tools/clientcmd"

	localresourcev1alpha1 "github.com/krateoplatformops/git-provider/apis/localresource/v1alpha1"
)

// What the API server accepts as an update of spec.toRepo. The CRD of this repository is installed
// under a group of its own, so the test does not depend on what else the cluster holds.

const oldToRepoRule = "!has(oldSelf.toRepo) || self.toRepo == oldSelf.toRepo"

// installLocalResourceCRD installs the CRD of crds/ under group, with its spec rules changed by
// rules, and returns a client for its resources in the namespace default.
func installLocalResourceCRD(t *testing.T, group string, rules func(apiextensionsv1.ValidationRules) apiextensionsv1.ValidationRules) dynamic.ResourceInterface {
	t.Helper()
	require.NotEmpty(t, kubeconfigFile, "the kind cluster is not up")
	cfg, err := clientcmd.BuildConfigFromFlags("", kubeconfigFile)
	require.NoError(t, err)
	dyn, err := dynamic.NewForConfig(cfg)
	require.NoError(t, err)

	raw, err := os.ReadFile(filepath.Join(crdPath, "git.krateo.io_localresources.yaml"))
	require.NoError(t, err)
	crd := &apiextensionsv1.CustomResourceDefinition{}
	require.NoError(t, yaml.Unmarshal(raw, crd))
	crd.Spec.Group = group
	crd.Name = crd.Spec.Names.Plural + "." + group
	spec := crd.Spec.Versions[0].Schema.OpenAPIV3Schema.Properties["spec"]
	if rules != nil {
		spec.XValidations = rules(spec.XValidations)
		crd.Spec.Versions[0].Schema.OpenAPIV3Schema.Properties["spec"] = spec
	}
	obj, err := runtime.DefaultUnstructuredConverter.ToUnstructured(crd)
	require.NoError(t, err)

	ctx := context.Background()
	crds := dyn.Resource(schema.GroupVersionResource{Group: "apiextensions.k8s.io", Version: "v1", Resource: "customresourcedefinitions"})
	// The server refuses a CRD whose rules are over the CEL cost limit.
	_, err = crds.Create(ctx, &unstructured.Unstructured{Object: obj}, metav1.CreateOptions{})
	require.NoError(t, err)
	t.Cleanup(func() { _ = crds.Delete(context.Background(), crd.Name, metav1.DeleteOptions{}) })

	return dyn.Resource(schema.GroupVersionResource{Group: group, Version: crd.Spec.Versions[0].Name, Resource: crd.Spec.Names.Plural}).Namespace("default")
}

// createLocalResource creates a resource whose toRepo is the minimum plus extra.
func createLocalResource(t *testing.T, resources dynamic.ResourceInterface, group, name string, extra map[string]any) {
	t.Helper()
	toRepo := map[string]any{
		"url":    "https://git.example.com/org/repo.git",
		"branch": "main",
		"credentials": map[string]any{
			"authMethod": "bearer",
			"secretRef":  map[string]any{"name": "creds", "namespace": "default", "key": "token"},
		},
	}
	for k, v := range extra {
		toRepo[k] = v
	}
	obj := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": group + "/v1alpha1",
		"kind":       "LocalResource",
		"metadata":   map[string]any{"name": name},
		"spec": map[string]any{
			"fromResource": map[string]any{"fromString": "text", "fileName": "a.txt"},
			"toRepo":       toRepo,
		},
	}}
	// A new CRD is served a moment after it is created.
	var err error
	require.Eventually(t, func() bool {
		_, err = resources.Create(context.Background(), obj, metav1.CreateOptions{})
		return err == nil
	}, 30*time.Second, 500*time.Millisecond, "creating %s: %v", name, err)
}

// update applies change to toRepo of the stored object, as a dry run: it is validated and not kept.
func update(t *testing.T, resources dynamic.ResourceInterface, name string, change func(toRepo map[string]any)) error {
	t.Helper()
	obj, err := resources.Get(context.Background(), name, metav1.GetOptions{})
	require.NoError(t, err)
	spec := obj.Object["spec"].(map[string]any)
	change(spec["toRepo"].(map[string]any))
	_, err = resources.Update(context.Background(), obj, metav1.UpdateOptions{DryRun: []string{metav1.DryRunAll}})
	return err
}

func set(key string, value any) func(map[string]any) {
	return func(m map[string]any) { m[key] = value }
}

func unset(key string) func(map[string]any) {
	return func(m map[string]any) { delete(m, key) }
}

func inCredentials(change func(map[string]any)) func(map[string]any) {
	return func(toRepo map[string]any) { change(toRepo["credentials"].(map[string]any)) }
}

var credentialChanges = map[string]func(map[string]any){
	"another Secret":      inCredentials(set("secretRef", map[string]any{"name": "other", "namespace": "default", "key": "token"})),
	"another key":         inCredentials(set("secretRef", map[string]any{"name": "creds", "namespace": "default", "key": "other"})),
	"another namespace":   inCredentials(set("secretRef", map[string]any{"name": "creds", "namespace": "other", "key": "token"})),
	"a username":          inCredentials(set("usernameRef", map[string]any{"name": "creds", "namespace": "default", "key": "user"})),
	"another auth method": inCredentials(set("authMethod", "cookiefile")),
	"no auth method":      inCredentials(unset("authMethod")),
}

func TestAPIServerAcceptsNewCredentials(t *testing.T) {
	const group = "new.test.krateo.io"
	resources := installLocalResourceCRD(t, group, nil)
	createLocalResource(t, resources, group, "plain", nil)
	createLocalResource(t, resources, group, "full", map[string]any{"path": "/a", "cloneFromBranch": "base",
		"credentials": map[string]any{
			"authMethod":  "basic",
			"secretRef":   map[string]any{"name": "creds", "namespace": "default", "key": "token"},
			"usernameRef": map[string]any{"name": "creds", "namespace": "default", "key": "user"},
		}})

	for name, change := range credentialChanges {
		t.Run(name, func(t *testing.T) {
			require.NoError(t, update(t, resources, "plain", change))
		})
	}
	t.Run("username removed", func(t *testing.T) {
		require.NoError(t, update(t, resources, "full", inCredentials(unset("usernameRef"))))
	})
	// "/" is the default of path: writing it, or leaving it out, changes nothing.
	t.Run("the default path written out", func(t *testing.T) {
		require.NoError(t, update(t, resources, "plain", set("path", "/")))
	})
	t.Run("the default path left out", func(t *testing.T) {
		require.NoError(t, update(t, resources, "plain", unset("path")))
	})

	// An empty cloneFromBranch is the same as none.
	t.Run("an empty cloneFromBranch written out", func(t *testing.T) {
		require.NoError(t, update(t, resources, "plain", set("cloneFromBranch", "")))
	})

	refused := map[string]struct {
		object  string
		change  func(map[string]any)
		message string
	}{
		"url":                     {"plain", set("url", "https://git.example.com/org/other.git"), "toRepo.url is immutable"},
		"branch":                  {"plain", set("branch", "other"), "toRepo.branch is immutable"},
		"path added":              {"plain", set("path", "/b"), "toRepo.path is immutable"},
		"path changed":            {"full", set("path", "/b"), "toRepo.path is immutable"},
		"path removed":            {"full", unset("path"), "toRepo.path is immutable"},
		"cloneFromBranch added":   {"plain", set("cloneFromBranch", "base"), "toRepo.cloneFromBranch is immutable"},
		"cloneFromBranch changed": {"full", set("cloneFromBranch", "other"), "toRepo.cloneFromBranch is immutable"},
		"cloneFromBranch removed": {"full", unset("cloneFromBranch"), "toRepo.cloneFromBranch is immutable"},
		"url with new credentials": {"plain", func(toRepo map[string]any) {
			set("url", "https://git.example.com/org/other.git")(toRepo)
			inCredentials(set("authMethod", "cookiefile"))(toRepo)
		}, "toRepo.url is immutable"},
		"no credentials": {"plain", unset("credentials"), "Required value"},
	}
	for name, tc := range refused {
		t.Run(name, func(t *testing.T) {
			require.ErrorContains(t, update(t, resources, tc.object, tc.change), tc.message)
		})
	}
}

// The control: with the single rule over the whole of toRepo, the same changes are refused.
func TestAPIServerRefusesNewCredentialsUnderTheWholeToRepoRule(t *testing.T) {
	const group = "old.test.krateo.io"
	resources := installLocalResourceCRD(t, group, func(rules apiextensionsv1.ValidationRules) apiextensionsv1.ValidationRules {
		kept := apiextensionsv1.ValidationRules{{Rule: oldToRepoRule, Message: "toRepo is immutable once set"}}
		for _, r := range rules {
			if r.Message != "toRepo.url is immutable" && r.Message != "toRepo.branch is immutable" &&
				r.Message != "toRepo.path is immutable" && r.Message != "toRepo.cloneFromBranch is immutable" {
				kept = append(kept, r)
			}
		}
		return kept
	})
	createLocalResource(t, resources, group, "plain", nil)

	for name, change := range credentialChanges {
		t.Run(name, func(t *testing.T) {
			require.ErrorContains(t, update(t, resources, "plain", change), "toRepo is immutable once set")
		})
	}
}

// An update that changes another field together with the credentials is refused as a whole.
func TestAPIServerRefusesAnotherFieldWithNewCredentials(t *testing.T) {
	const group = "mixed.test.krateo.io"
	resources := installLocalResourceCRD(t, group, nil)
	createLocalResource(t, resources, group, "full", map[string]any{"path": "/a", "cloneFromBranch": "base"})

	for field, value := range map[string]string{
		"url":             "https://git.example.com/org/other.git",
		"branch":          "other",
		"path":            "/b",
		"cloneFromBranch": "other",
	} {
		t.Run(field, func(t *testing.T) {
			obj, err := resources.Get(context.Background(), "full", metav1.GetOptions{})
			require.NoError(t, err)
			toRepo := obj.Object["spec"].(map[string]any)["toRepo"].(map[string]any)
			toRepo[field] = value
			inCredentials(set("authMethod", "cookiefile"))(toRepo)
			// Not a dry run: what is stored afterwards is checked.
			_, err = resources.Update(context.Background(), obj, metav1.UpdateOptions{})
			require.ErrorContains(t, err, "toRepo."+field+" is immutable")

			stored, err := resources.Get(context.Background(), "full", metav1.GetOptions{})
			require.NoError(t, err)
			method, _, err := unstructured.NestedString(stored.Object, "spec", "toRepo", "credentials", "authMethod")
			require.NoError(t, err)
			require.Equal(t, "bearer", method)
		})
	}
}

// typedUpdate stores the object after a round trip through the Go type, with a finalizer added:
// what an Update of the whole object by the controller sends. Fields with omitempty that are empty
// are not in it.
func typedUpdate(t *testing.T, resources dynamic.ResourceInterface, name string) error {
	t.Helper()
	obj, err := resources.Get(context.Background(), name, metav1.GetOptions{})
	require.NoError(t, err)
	typed := &localresourcev1alpha1.LocalResource{}
	require.NoError(t, runtime.DefaultUnstructuredConverter.FromUnstructured(obj.Object, typed))
	typed.Finalizers = []string{"test.krateo.io/finalizer"}
	content, err := runtime.DefaultUnstructuredConverter.ToUnstructured(typed)
	require.NoError(t, err)
	_, err = resources.Update(context.Background(), &unstructured.Unstructured{Object: content}, metav1.UpdateOptions{DryRun: []string{metav1.DryRunAll}})
	return err
}

func TestAPIServerEmptyCloneFromBranch(t *testing.T) {
	const group = "empty.test.krateo.io"
	resources := installLocalResourceCRD(t, group, nil)
	createLocalResource(t, resources, group, "empty", map[string]any{"cloneFromBranch": ""})
	createLocalResource(t, resources, group, "set", map[string]any{"cloneFromBranch": "main"})

	require.NoError(t, update(t, resources, "empty", unset("cloneFromBranch")), "empty to not set")
	require.NoError(t, typedUpdate(t, resources, "empty"), "an update of the whole object")
	require.ErrorContains(t, update(t, resources, "empty", set("cloneFromBranch", "main")), "toRepo.cloneFromBranch is immutable")
	require.ErrorContains(t, update(t, resources, "set", unset("cloneFromBranch")), "toRepo.cloneFromBranch is immutable")
	require.ErrorContains(t, update(t, resources, "set", set("cloneFromBranch", "")), "toRepo.cloneFromBranch is immutable")

	// An explicit empty path: what the same update does is only reported.
	createLocalResource(t, resources, group, "emptypath", map[string]any{"path": ""})
	t.Logf("empty path: update of the whole object: %v", typedUpdate(t, resources, "emptypath"))
}
