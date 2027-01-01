package localresource

import (
	"context"
	"fmt"
	"testing"

	commonv1 "github.com/krateo-platformops/provider-runtime/apis/common/v1"
	"github.com/krateo-platformops/provider-runtime/pkg/meta"
	"github.com/stretchr/testify/require"

	localresourcev1alpha1 "github.com/krateoplatformops/git-provider/apis/localresource/v1alpha1"
)

// loseStatus leaves the resource as a restore without status does: the annotations are there.
func (l *lifecycle) loseStatus() {
	l.t.Helper()
	cr := l.cr()
	cr.Status = localresourcev1alpha1.LocalResourceStatus{}
	require.NoError(l.t, l.kube.Status().Update(context.Background(), cr))
	require.Empty(l.t, l.cr().Status.TargetCommitId)
}

// The commit of the first sync is kept as the external name, whether the sync made it or not.
func TestFirstSyncKeepsTheExternalName(t *testing.T) {
	onBothBranches(t, func(t *testing.T, newBranch bool) {
		for name, content := range map[string]string{"with a commit": "", "without a commit": first} {
			t.Run(name, func(t *testing.T) {
				l, _ := notSynced(t, newBranch, true, content, lifecycleOptions{})
				l.settle(8)
				requireReady(t, l)
				require.Equal(t, l.target.Head(), meta.GetExternalName(l.cr()))
			})
		}
	})
}

// The first sync had nothing to commit, so no commit names the resource, and a person edited the
// file since. Without the status, nothing is written, and the source as it is becomes the starting
// point.
func TestLostStatusWithoutACommit(t *testing.T) {
	onBothBranches(t, func(t *testing.T, newBranch bool) {
		for _, syncEnabled := range []bool{true, false} {
			for _, override := range []bool{true, false} {
				t.Run(fmt.Sprintf("syncEnabled=%t/override=%t", syncEnabled, override), func(t *testing.T) {
					l := syncedWithoutCommit(t, newBranch, syncEnabled, first, lifecycleOptions{
						mutate: func(cr *localresourcev1alpha1.LocalResource) { cr.Spec.Override = override },
					})
					recorded := l.cr().Status
					l.target.WriteFile(ownFile, handEdited, "a person edits it")
					before := l.snapshot()
					l.loseStatus()

					l.settle(8)

					require.Equal(t, before, l.snapshot())
					requireReady(t, l)
					require.Equal(t, recorded.TargetCommitId, l.cr().Status.TargetCommitId)
					if !syncEnabled {
						require.Empty(t, l.cr().Status.SyncedSpecHash, "the source is not read")
						return
					}
					require.Equal(t, recorded.SyncedSpecHash, l.cr().Status.SyncedSpecHash)

					// The next change is noticed.
					l.source(second)
					if !override {
						l.settle(1)
						l.requireRefused(ownFile)
						return
					}
					l.settle(8)
					l.requireFile(ownFile, second)
					requireReady(t, l)
				})
			}
		}
	})
}

// A commit on the branch names the resource: it is found as before.
func TestLostStatusWithACommit(t *testing.T) {
	onBothBranches(t, func(t *testing.T, newBranch bool) {
		for _, syncEnabled := range []bool{true, false} {
			t.Run(fmt.Sprintf("syncEnabled=%t", syncEnabled), func(t *testing.T) {
				l, _ := notSynced(t, newBranch, syncEnabled, "", lifecycleOptions{mutate: overrideOn})
				recorded := l.converge()
				l.target.WriteFile(ownFile, handEdited, "a person edits it")
				before := l.snapshot()
				l.loseStatus()

				l.settle(8)

				require.Equal(t, before, l.snapshot())
				requireReady(t, l)
				require.Equal(t, recorded, l.cr().Status.TargetCommitId)
			})
		}
	})
}

// The commit the annotation names is not on the branch: the same as with the status.
func TestLostStatusAndLostCommit(t *testing.T) {
	t.Run("rewritten, syncEnabled true", func(t *testing.T) {
		l := newLifecycle(t, true)
		l.converge()
		l.target.Rewrite("a new root")
		l.loseStatus()
		l.settle(8)
		require.Equal(t, 1, l.footers(), "the file is written again once")
		l.requireFile(ownFile, first)
		requireReady(t, l)
	})

	t.Run("rewritten, syncEnabled false", func(t *testing.T) {
		l := newLifecycle(t, false)
		l.converge()
		l.target.Rewrite("a new root")
		before := l.snapshot()
		l.loseStatus()
		l.settle(8)
		require.Equal(t, before, l.snapshot())
		require.Equal(t, blockedReason, l.cr().GetCondition(commonv1.TypeReady).Reason)
	})

	// A published file whose branch was deleted after the merge.
	t.Run("the branch is deleted, syncEnabled false", func(t *testing.T) {
		l := onPublishBranch(t, false, false)
		l.converge()
		l.target.OnBranch(branch).Merge(publishBranch)
		l.target.Delete(publishBranch)
		l.loseStatus()
		l.settle(8)
		require.False(t, l.target.HasBranch(), "the branch must not be created again")
		requireReady(t, l)
		require.Contains(t, l.cr().GetCondition(commonv1.TypeReady).Message, "no longer exists")
	})
}

// Without the annotation too, nothing says that the resource was synced, so it is new.
func TestLostStatusAndAnnotation(t *testing.T) {
	onBothBranches(t, func(t *testing.T, newBranch bool) {
		for name, tc := range map[string]struct {
			mutate func(cr *localresourcev1alpha1.LocalResource)
			want   string
		}{
			"override true":  {overrideOn, first},
			"override false": {nil, handEdited},
		} {
			t.Run(name, func(t *testing.T) {
				l := syncedWithoutCommit(t, newBranch, true, first, lifecycleOptions{mutate: tc.mutate})
				l.target.WriteFile(ownFile, handEdited, "a person edits it")
				cr := l.cr()
				delete(cr.Annotations, meta.AnnotationKeyExternalName)
				// The runtime waits for a short time after a create that these name.
				delete(cr.Annotations, meta.AnnotationKeyExternalCreatePending)
				delete(cr.Annotations, meta.AnnotationKeyExternalCreateSucceeded)
				require.NoError(t, l.kube.Update(context.Background(), cr))
				l.loseStatus()

				l.settle(8)

				l.requireFile(ownFile, tc.want)
				requireReady(t, l)
			})
		}
	})
}
