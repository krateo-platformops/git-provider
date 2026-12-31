//go:build integration
// +build integration

package localresource

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/tools/clientcmd"
)

const emptyPathMessage = "leave toRepo.path out for the root, or name a folder"

func localResourceWithPath(group, name string, path any) *unstructured.Unstructured {
	toRepo := map[string]any{
		"url":    "https://git.example.com/org/repo.git",
		"branch": "main",
		"credentials": map[string]any{
			"authMethod": "bearer",
			"secretRef":  map[string]any{"name": "creds", "namespace": "default", "key": "token"},
		},
	}
	if path != nil {
		toRepo["path"] = path
	}
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": group + "/v1alpha1",
		"kind":       "LocalResource",
		"metadata":   map[string]any{"name": name},
		"spec": map[string]any{
			"fromResource": map[string]any{"fromString": "text", "fileName": "a.txt"},
			"toRepo":       toRepo,
		},
	}}
}

// An empty toRepo.path is refused when the resource is created, and leaving it out gives "/".
func TestAPIServerEmptyPathAtCreation(t *testing.T) {
	const group = "path.test.krateo.io"
	resources := installLocalResourceCRD(t, group, nil)
	createLocalResource(t, resources, group, "root", nil)

	stored, err := resources.Get(context.Background(), "root", metav1.GetOptions{})
	require.NoError(t, err)
	path, _, err := unstructured.NestedString(stored.Object, "spec", "toRepo", "path")
	require.NoError(t, err)
	require.Equal(t, "/", path)

	_, err = resources.Create(context.Background(), localResourceWithPath(group, "empty", ""), metav1.CreateOptions{})
	require.ErrorContains(t, err, emptyPathMessage)
	require.ErrorContains(t, err, "spec.toRepo.path")

	_, err = resources.Create(context.Background(), localResourceWithPath(group, "folder", "a"), metav1.CreateOptions{})
	require.NoError(t, err)
}

// An object stored with an empty path, from before the rule, can still have its status written and
// be deleted: the server does not apply the rule to a value that an update leaves as it is.
func TestAPIServerStoredEmptyPath(t *testing.T) {
	const group = "stored.test.krateo.io"
	ctx := context.Background()
	resources := installLocalResourceCRD(t, group, nil)
	createLocalResource(t, resources, group, "ready", nil)

	// Take the rule out of the installed CRD, store the object, and put the rule back.
	cfg, err := clientcmd.BuildConfigFromFlags("", kubeconfigFile)
	require.NoError(t, err)
	dyn, err := dynamic.NewForConfig(cfg)
	require.NoError(t, err)
	crds := dyn.Resource(schema.GroupVersionResource{Group: "apiextensions.k8s.io", Version: "v1", Resource: "customresourcedefinitions"})
	setRule := func(rules apiextensionsv1.ValidationRules) apiextensionsv1.ValidationRules {
		obj, err := crds.Get(ctx, "localresources."+group, metav1.GetOptions{})
		require.NoError(t, err)
		crd := &apiextensionsv1.CustomResourceDefinition{}
		require.NoError(t, runtime.DefaultUnstructuredConverter.FromUnstructured(obj.Object, crd))
		spec := crd.Spec.Versions[0].Schema.OpenAPIV3Schema.Properties["spec"]
		toRepo := spec.Properties["toRepo"]
		path := toRepo.Properties["path"]
		before := path.XValidations
		path.XValidations = rules
		toRepo.Properties["path"] = path
		spec.Properties["toRepo"] = toRepo
		crd.Spec.Versions[0].Schema.OpenAPIV3Schema.Properties["spec"] = spec
		content, err := runtime.DefaultUnstructuredConverter.ToUnstructured(crd)
		require.NoError(t, err)
		_, err = crds.Update(ctx, &unstructured.Unstructured{Object: content}, metav1.UpdateOptions{})
		require.NoError(t, err)
		return before
	}
	createsEmpty := func(name string) error {
		_, err := resources.Create(ctx, localResourceWithPath(group, name, ""), metav1.CreateOptions{DryRun: []string{metav1.DryRunAll}})
		return err
	}

	rules := setRule(nil)
	require.Len(t, rules, 1, "the control: the installed CRD has the rule")
	// A change of a CRD is served a moment later.
	require.Eventually(t, func() bool { return createsEmpty("probe") == nil }, 30*time.Second, 500*time.Millisecond)
	_, err = resources.Create(ctx, localResourceWithPath(group, "old", ""), metav1.CreateOptions{})
	require.NoError(t, err)
	setRule(rules)
	require.Eventually(t, func() bool { return apierrors.IsInvalid(createsEmpty("probe")) }, 30*time.Second, 500*time.Millisecond)

	patch := func(body string, subresources ...string) {
		t.Helper()
		_, err := resources.Patch(ctx, "old", types.MergePatchType, []byte(body), metav1.PatchOptions{}, subresources...)
		require.NoError(t, err, body)
	}
	patch(`{"status":{"targetCommitId":"0123456789"}}`, "status")
	// An Update of the status from the Go type, which leaves the empty value out of what it sends.
	obj, err := resources.Get(ctx, "old", metav1.GetOptions{})
	require.NoError(t, err)
	unstructured.RemoveNestedField(obj.Object, "spec", "toRepo", "path")
	require.NoError(t, unstructured.SetNestedField(obj.Object, "abcdef0123", "status", "targetCommitId"))
	_, err = resources.UpdateStatus(ctx, obj, metav1.UpdateOptions{})
	require.NoError(t, err)

	patch(`{"metadata":{"finalizers":["test.krateo.io/finalizer"]}}`)
	patch(`{"spec":{"toRepo":{"credentials":{"authMethod":"cookiefile"}}}}`)
	require.NoError(t, resources.Delete(ctx, "old", metav1.DeleteOptions{}))
	patch(`{"metadata":{"finalizers":null}}`)
	_, err = resources.Get(ctx, "old", metav1.GetOptions{})
	require.True(t, apierrors.IsNotFound(err), "the resource must be gone: %v", err)
}
