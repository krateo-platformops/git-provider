package repo

import (
	"fmt"
	"net/http"
	"testing"

	"github.com/krateo-platformops/plumbing/conditions"
	commonv1 "github.com/krateo-platformops/provider-runtime/apis/common/v1"
	"github.com/krateo-platformops/provider-runtime/pkg/meta"
	"github.com/stretchr/testify/require"

	repov1alpha1 "github.com/krateoplatformops/git-provider/apis/repo/v1alpha1"
	"github.com/krateoplatformops/git-provider/internal/clients/git/gittest"
)

// A target branch that does not exist and is made from main.
const newBranch = "feature/new"

func toNewBranch(cr *repov1alpha1.Repo) {
	cr.Spec.ToRepo.Branch = newBranch
	cr.Spec.ToRepo.CloneFromBranch = branch
}

// newNothingToCommit is a Repo whose first sync has nothing to commit on the new branch: main has
// every file of the source, app.yaml with the content app. It returns the head of main too.
func newNothingToCommit(t *testing.T, app string, mutate func(cr *repov1alpha1.Repo)) (*lifecycle, string) {
	t.Helper()
	l := newLifecycle(t, func(cr *repov1alpha1.Repo) {
		toNewBranch(cr)
		if mutate != nil {
			mutate(cr)
		}
	})
	l.target.WriteFile(appFile, app, "a person adds the app")
	parent := l.target.WriteFile(configFile, firstText, "a person adds the configuration")
	l.target = l.target.OnBranch(newBranch)
	require.False(t, l.target.HasBranch())
	return l, parent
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
		require.Equal(l.t, newBranch, cr.Status.TargetBranch)
		require.Equal(l.t, commonv1.ReasonAvailable, cr.GetCondition(commonv1.TypeReady).Reason)
		require.Equal(l.t, commonv1.ReasonReconcileSuccess, cr.GetCondition(commonv1.TypeSynced).Reason)
	}
	check()
	l.toSrv.Refuse(http.StatusInternalServerError, nil, gittest.AdvertiseReceive, gittest.ReceivePack)
	l.settle(4)
	l.toSrv.Healthy()
	check()
}

func TestNewBranchWithNothingToCommitIsCreated(t *testing.T) {
	for _, tc := range []struct {
		content  string
		override bool
	}{
		{content: firstText, override: false},
		{content: firstText, override: true},
		// The first sync leaves a file that is there as it is.
		{content: handText, override: false},
	} {
		for _, enableUpdate := range []bool{false, true} {
			t.Run(fmt.Sprintf("enableUpdate=%t/override=%t/same content=%t", enableUpdate, tc.override, tc.content == firstText), func(t *testing.T) {
				l, parent := newNothingToCommit(t, tc.content, func(cr *repov1alpha1.Repo) {
					cr.Spec.EnableUpdate = enableUpdate
					cr.Spec.Override = tc.override
				})

				l.settle(8)

				l.requireSettledAt(parent)
				l.requireFile(appFile, tc.content)
				l.requireKept()
				require.Equal(t, l.origin.Head(), l.cr().Status.OriginCommitId)
			})
		}
	}
}

// The branch is deleted after its pull request was merged, so main has the files.
func TestDeletedBranchWithNothingToCommit(t *testing.T) {
	merged := func(t *testing.T, enableUpdate bool) (*lifecycle, *gittest.Repo) {
		l := newLifecycle(t, func(cr *repov1alpha1.Repo) {
			toNewBranch(cr)
			cr.Spec.EnableUpdate = enableUpdate
		})
		l.target = l.target.OnBranch(newBranch)
		l.synced()
		main := l.target.OnBranch(branch)
		main.Merge(newBranch)
		main.Delete(newBranch)
		return l, main
	}

	t.Run("enableUpdate true", func(t *testing.T) {
		l, main := merged(t, true)
		l.settle(8)
		l.requireSettledAt(main.Head())
		l.requireKept()
	})

	t.Run("enableUpdate true and a file changed by hand", func(t *testing.T) {
		l, main := merged(t, true)
		head := main.WriteFile(appFile, handText, "a person edits it")
		l.settle(8)
		l.requireSettledAt(head)
		l.requireFile(appFile, handText)
		l.requireKept(appFile)
	})

	// The control: without updates the branch stays deleted.
	t.Run("enableUpdate false", func(t *testing.T) {
		l, _ := merged(t, false)
		l.settle(8)
		require.False(t, l.target.HasBranch())
		require.Equal(t, commonv1.ConditionReason(conditions.ReasonBlockedUntilSpecChange), l.cr().GetCondition(commonv1.TypeReady).Reason)
	})
}

// Nothing is recorded before the branch is on the remote.
func TestNewBranchThatCannotBePushedIsNotRecorded(t *testing.T) {
	l, parent := newNothingToCommit(t, firstText, nil)
	l.toSrv.Refuse(http.StatusInternalServerError, nil, gittest.AdvertiseReceive)

	l.settle(4)

	cr := l.cr()
	require.False(t, l.target.HasBranch())
	require.Empty(t, cr.Status.TargetCommitId)
	require.Empty(t, meta.GetExternalName(cr))
	require.NotEqual(t, commonv1.ReasonAvailable, cr.GetCondition(commonv1.TypeReady).Reason)
	require.Equal(t, commonv1.ReasonReconcileError, cr.GetCondition(commonv1.TypeSynced).Reason)

	l.toSrv.Healthy()
	l.settle(8)
	l.requireSettledAt(parent)
}

// Another writer makes the branch between the clone and the push.
func TestNewBranchMadeByAnotherWriterMeanwhile(t *testing.T) {
	for name, tc := range map[string]struct {
		write  func(l *lifecycle) string
		failed bool
	}{
		"at the same commit": {write: func(l *lifecycle) string { return l.target.CreateBranch(branch) }},
		// The push is refused, and the next pass finds the branch.
		"with another commit": {write: func(l *lifecycle) string {
			l.target.CreateBranch(branch)
			return l.target.WriteFile(otherFile, handText, "a person adds a file")
		}, failed: true},
	} {
		t.Run(name, func(t *testing.T) {
			l, _ := newNothingToCommit(t, firstText, nil)
			var head string
			l.toSrv.Before(gittest.AdvertiseReceive, func() { head = tc.write(l) })

			l.settle(8)

			require.NotEmpty(t, head, "no push was tried")
			l.requireSettledAt(head)
			require.Equal(t, tc.failed, !meta.GetExternalCreateFailed(l.cr()).IsZero())
		})
	}
}
