package localresource

import (
	"context"
	"fmt"
	"net/http"
	"sync"
	"testing"

	commonv1 "github.com/krateo-platformops/provider-runtime/apis/common/v1"
	"github.com/krateo-platformops/provider-runtime/pkg/meta"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	localresourcev1alpha1 "github.com/krateoplatformops/git-provider/apis/localresource/v1alpha1"
	"github.com/krateoplatformops/git-provider/internal/clients/git/gittest"
)

// onPublishBranch is a LocalResource whose target branch does not exist and is made from main.
func onPublishBranch(t *testing.T, syncEnabled, override bool) *lifecycle {
	t.Helper()
	l := newLifecycleWith(t, syncEnabled, lifecycleOptions{mutate: func(cr *localresourcev1alpha1.LocalResource) {
		cr.Spec.ToRepo.Branch = publishBranch
		cr.Spec.ToRepo.CloneFromBranch = branch
		cr.Spec.Override = override
	}})
	l.target = l.target.OnBranch(publishBranch)
	require.False(t, l.target.HasBranch())
	return l
}

// newNothingToCommit is onPublishBranch with a main that has the file already, with the given
// content. It returns the head of main too.
func newNothingToCommit(t *testing.T, syncEnabled, override bool, content string) (*lifecycle, string) {
	t.Helper()
	l := onPublishBranch(t, syncEnabled, override)
	return l, l.target.OnBranch(branch).WriteFile(ownFile, content, "a person adds the file")
}

// requireSettledAt checks that the new branch is at commit, that the resource records it and is
// Available, and that more passes push nothing: the server refuses every push meanwhile.
func (l *lifecycle) requireSettledAt(commit string) {
	l.t.Helper()
	check := func() {
		l.t.Helper()
		require.Equal(l.t, commit, l.target.Head())
		cr := l.cr()
		require.Equal(l.t, commit, cr.Status.TargetCommitId)
		require.Equal(l.t, publishBranch, cr.Status.TargetBranch)
		requireReady(l.t, l)
	}
	check()
	l.srv.Refuse(http.StatusInternalServerError, nil, gittest.AdvertiseReceive, gittest.ReceivePack)
	l.settle(4)
	l.srv.Healthy()
	check()
}

func TestNewBranchWithNothingToCommitIsCreated(t *testing.T) {
	for _, tc := range []struct {
		content  string
		override bool
	}{
		{content: first, override: false},
		{content: first, override: true},
		// The first sync leaves a file that is there as it is.
		{content: someoneElse, override: false},
	} {
		for _, syncEnabled := range []bool{false, true} {
			t.Run(fmt.Sprintf("syncEnabled=%t/override=%t/same content=%t", syncEnabled, tc.override, tc.content == first), func(t *testing.T) {
				l, parent := newNothingToCommit(t, syncEnabled, tc.override, tc.content)

				l.settle(8)

				l.requireSettledAt(parent)
				l.requireFile(ownFile, tc.content)
				require.NotContains(t, l.cr().GetCondition(commonv1.TypeReady).Message, "no longer exists")
			})
		}
	}
}

// With syncEnabled off, a branch that was created without a commit and then deleted stays deleted,
// as one with a commit does.
func TestNewBranchWithNothingToCommitStaysDeleted(t *testing.T) {
	l, parent := newNothingToCommit(t, false, false, first)
	l.settle(8)
	l.requireSettledAt(parent)
	l.target.Delete(publishBranch)

	l.settle(8)

	require.False(t, l.target.HasBranch(), "the branch must not be created again")
	requireReady(t, l)
	require.Contains(t, l.cr().GetCondition(commonv1.TypeReady).Message, "branch "+publishBranch+" no longer exists")
}

// With syncEnabled on, the branch is made again after its pull request was merged, at the head of
// main, which has the file.
func TestDeletedBranchWithNothingToCommit(t *testing.T) {
	merged := func(t *testing.T) (*lifecycle, *gittest.Repo) {
		l := onPublishBranch(t, true, false)
		l.converge()
		main := l.target.OnBranch(branch)
		main.Merge(publishBranch)
		main.Delete(publishBranch)
		return l, main
	}

	// The commit that wrote the file is in the history of main, and the resource records it again.
	t.Run("the source as it was", func(t *testing.T) {
		l, main := merged(t)
		written := l.cr().Status.TargetCommitId
		l.settle(8)
		require.Equal(t, main.Head(), l.target.Head())
		require.Equal(t, written, l.cr().Status.TargetCommitId)
		requireReady(t, l)
		settled := l.snapshot()
		l.srv.Refuse(http.StatusInternalServerError, nil, gittest.AdvertiseReceive, gittest.ReceivePack)
		l.settle(4)
		requireReady(t, l)
		require.Equal(t, settled, l.snapshot())
	})

	// The commit in the history is for an earlier source, which gave the same file.
	t.Run("a changed source that gives the same file", func(t *testing.T) {
		l, main := merged(t)
		l.change(func(cr *localresourcev1alpha1.LocalResource) {
			cr.Spec.PlaceholdersToOverride = []localresourcev1alpha1.Placeholder{{Name: "unused", Value: "x"}}
		})
		l.settle(8)
		l.requireSettledAt(main.Head())
	})

	// A refused update creates no branch.
	t.Run("a file changed by hand", func(t *testing.T) {
		l, main := merged(t)
		head := main.WriteFile(ownFile, handEdited, "a person edits it")
		l.settle(8)
		require.False(t, l.target.HasBranch(), "a refused update writes nothing")
		require.Equal(t, head, main.Head())
		cr := l.cr()
		require.Equal(t, blockedReason, cr.GetCondition(commonv1.TypeReady).Reason)
		require.NotNil(t, cr.Status.Refused)
		require.Empty(t, cr.Status.Refused.Commit)
	})
}

// Nothing is recorded before the branch is on the remote.
func TestNewBranchThatCannotBePushedIsNotRecorded(t *testing.T) {
	l, parent := newNothingToCommit(t, false, false, first)
	l.srv.Refuse(http.StatusInternalServerError, nil, gittest.AdvertiseReceive)

	l.settle(4)

	cr := l.cr()
	require.False(t, l.target.HasBranch())
	require.Empty(t, cr.Status.TargetCommitId)
	require.Empty(t, cr.Status.SyncedSpecHash)
	require.Empty(t, meta.GetExternalName(cr))
	require.NotEqual(t, commonv1.ReasonAvailable, cr.GetCondition(commonv1.TypeReady).Reason)
	require.Equal(t, commonv1.ReasonReconcileError, cr.GetCondition(commonv1.TypeSynced).Reason)

	l.srv.Healthy()
	l.settle(8)
	l.requireSettledAt(parent)
}

// Another writer makes the branch between the clone and the push. Neither case is a failed create:
// a branch with another commit is cloned again within the same pass.
func TestNewBranchMadeByAnotherWriterMeanwhile(t *testing.T) {
	for name, write := range map[string]func(l *lifecycle) string{
		"at the same commit": func(l *lifecycle) string { return l.target.CreateBranch(branch) },
		"with another commit": func(l *lifecycle) string {
			l.target.CreateBranch(branch)
			return l.target.WriteFile(otherFile, otherText, "a person adds a file")
		},
	} {
		t.Run(name, func(t *testing.T) {
			l, _ := newNothingToCommit(t, false, false, first)
			var head string
			l.srv.Before(gittest.AdvertiseReceive, func() { head = write(l) })

			l.settle(8)

			require.NotEmpty(t, head, "no push was tried")
			l.requireSettledAt(head)
			require.True(t, meta.GetExternalCreateFailed(l.cr()).IsZero())
		})
	}
}

// Several resources publish to one new branch at once, and one of them has nothing to commit.
// Whoever comes first, each file is committed once and the branch holds them all.
func TestSeveralResourcesOnOneNewBranch(t *testing.T) {
	const writers = 4
	l, parent := newNothingToCommit(t, false, false, first)
	requests := []reconcile.Request{l.req}
	for i := 0; i < writers; i++ {
		cr := l.cr()
		content := fmt.Sprintf("kind: Writer%d", i)
		cr.ObjectMeta = metav1.ObjectMeta{Name: fmt.Sprintf("writer-%d", i), Namespace: l.req.Namespace}
		cr.Spec.FromResource.FromString = &content
		cr.Spec.FromResource.FileName = fmt.Sprintf("writer-%d.yaml", i)
		require.NoError(t, l.kube.Create(context.Background(), cr))
		requests = append(requests, reconcile.Request{NamespacedName: types.NamespacedName{Namespace: cr.Namespace, Name: cr.Name}})
	}

	passes := func(req reconcile.Request) {
		for i := 0; i < 4; i++ {
			_, _ = l.r.Reconcile(context.Background(), req)
		}
	}
	start := make(chan struct{})
	var all sync.WaitGroup
	for _, req := range requests {
		all.Add(1)
		go func() {
			defer all.Done()
			<-start
			passes(req)
		}()
	}
	close(start)
	all.Wait()
	// A push that lost the race may have left a resource for its next pass.
	for _, req := range requests {
		passes(req)
	}

	require.True(t, l.target.Reachable(parent))
	require.Len(t, l.target.Messages(), len(l.target.OnBranch(branch).Messages())+writers, "one commit for each file that was not there")
	l.requireFile(ownFile, first)
	for i := 0; i < writers; i++ {
		l.requireFile(fmt.Sprintf("writer-%d.yaml", i), fmt.Sprintf("kind: Writer%d", i))
	}
	for _, req := range requests {
		one := *l
		one.req = req
		requireReady(t, &one)
		require.True(t, l.target.Reachable(one.cr().Status.TargetCommitId), req.Name)
	}
}
