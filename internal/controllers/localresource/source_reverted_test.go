package localresource

import (
	"context"
	"testing"

	commonv1 "github.com/krateo-platformops/provider-runtime/apis/common/v1"
	"github.com/stretchr/testify/require"

	localresourcev1alpha1 "github.com/krateoplatformops/git-provider/apis/localresource/v1alpha1"
)

// source changes the text a LocalResource copies.
func (l *lifecycle) source(content string) {
	l.t.Helper()
	cr := l.cr()
	cr.Spec.FromResource.FromString = &content
	require.NoError(l.t, l.kube.Update(context.Background(), cr))
}

// A source that is changed back to an earlier value is written again: the commit that once carried
// that value does not say what the target holds now.
func TestSourceChangedBackIsWritten(t *testing.T) {
	l := newLifecycleWith(t, true, lifecycleOptions{mutate: overrideOn})
	l.converge()

	l.source("kind: Second")
	l.settle(8)
	require.Equal(t, 2, l.footers())
	require.True(t, l.target.Contains("kind: Second"))

	l.source("kind: ConfigMap")
	l.settle(8)
	require.Equal(t, 3, l.footers())
	require.True(t, l.target.Contains("kind: ConfigMap"))
	require.False(t, l.target.Contains("kind: Second"))
	require.Equal(t, commonv1.ReasonAvailable, l.cr().GetCondition(commonv1.TypeReady).Reason)

	// The control: with the source left as it is, nothing more is written.
	settled := l.snapshot()
	l.settle(4)
	require.Equal(t, settled, l.snapshot())
}

func overrideOn(cr *localresourcev1alpha1.LocalResource) { cr.Spec.Override = true }
