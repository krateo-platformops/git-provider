package localresource

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
	apierrors "k8s.io/apimachinery/pkg/api/errors"

	commonv1 "github.com/krateo-platformops/provider-runtime/apis/common/v1"
	"github.com/krateo-platformops/provider-runtime/pkg/meta"
	localresourcev1alpha1 "github.com/krateoplatformops/git-provider/apis/localresource/v1alpha1"
)

// refusedFromRefs are references that are refused from their fields alone.
var refusedFromRefs = map[string]localresourcev1alpha1.ResourceRef{
	"a Secret":            {ApiVersion: "v1", Resource: "secrets", Namespace: "team-a", Name: "own"},
	"not a plain name":    {ApiVersion: "v1", Resource: "ConfigMaps", Namespace: "team-a", Name: "plain"},
	"another namespace":   {ApiVersion: "v1", Resource: "configmaps", Namespace: "team-b", Name: "plain"},
	"without a namespace": {ApiVersion: "v1", Resource: "namespaces", Name: "team-a"},
}

func (l *lifecycle) deleteAndRequireGone() {
	l.t.Helper()
	// For a short time after a create the runtime does not trust that nothing exists, and waits.
	// These tests delete at once, so that time is taken as over.
	cr := l.cr()
	delete(cr.Annotations, meta.AnnotationKeyExternalCreateSucceeded)
	require.NoError(l.t, l.kube.Update(context.Background(), cr))
	require.NoError(l.t, l.kube.Delete(context.Background(), l.cr()))
	l.settle(6)
	err := l.kube.Get(context.Background(), l.req.NamespacedName, &localresourcev1alpha1.LocalResource{})
	require.True(l.t, apierrors.IsNotFound(err), "the resource must be gone: %v", err)
}

// A deletion never waits on a refused fromRef, whether the refusal had been reported before the
// deletion or not.
func TestFromRefRefusedResourceIsReleasedOnDeletion(t *testing.T) {
	for name, r := range refusedFromRefs {
		t.Run(name, func(t *testing.T) {
			l := newLifecycleWith(t, false, lifecycleOptions{mutate: func(cr *localresourcev1alpha1.LocalResource) {
				cr.Spec.FromResource = localresourcev1alpha1.FromResource{FromRef: &r, FileName: "copied.yaml"}
			}})
			l.settle(4)
			require.Equal(t, blockedReason, l.cr().GetCondition(commonv1.TypeReady).Reason)
			l.deleteAndRequireGone()
		})

		t.Run(name+", deleted before it was reported", func(t *testing.T) {
			l := newLifecycle(t, false)
			l.settle(8)
			require.Equal(t, commonv1.ReasonAvailable, l.cr().GetCondition(commonv1.TypeReady).Reason)

			cr := l.cr()
			cr.Spec.FromResource = localresourcev1alpha1.FromResource{FromRef: &r, FileName: "copied.yaml"}
			require.NoError(t, l.kube.Update(context.Background(), cr))
			l.deleteAndRequireGone()
		})
	}
}
