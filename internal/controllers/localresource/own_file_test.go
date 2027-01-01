package localresource

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"

	commonv1 "github.com/krateo-platformops/provider-runtime/apis/common/v1"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	localresourcev1alpha1 "github.com/krateoplatformops/git-provider/apis/localresource/v1alpha1"
	"github.com/krateoplatformops/git-provider/internal/clients/git/gittest"
)

// A LocalResource with syncEnabled true and override false. The harness writes configmap.yaml
// with the content "kind: ConfigMap"; l.source changes what it copies.

const (
	ownFile     = "configmap.yaml"
	otherFile   = "other.yaml"
	otherText   = "written by a person\n"
	first       = "kind: ConfigMap"
	second      = "kind: Second"
	handEdited  = "kind: HandEdited"
	someoneElse = "kind: SomeoneElse"
)

func (l *lifecycle) change(change func(cr *localresourcev1alpha1.LocalResource)) {
	l.t.Helper()
	cr := l.cr()
	change(cr)
	require.NoError(l.t, l.kube.Update(context.Background(), cr))
}

func (l *lifecycle) requireFile(name, want string) {
	l.t.Helper()
	got, ok := l.target.File(name)
	require.True(l.t, ok, "%s is not on the branch", name)
	require.Equal(l.t, want, got, name)
}

// footerOf is a commit message carrying the footer of the named LocalResource.
func (l *lifecycle) footerOf(name string) string {
	l.t.Helper()
	b, err := json.Marshal(map[string]string{"namespace": l.req.Namespace, "name": name, "specHash": "0"})
	require.NoError(l.t, err)
	return "a commit\n\nManaged by git-provider LocalResource: " + string(b)
}

// requestsPerPass is what one reconcile of a resource with nothing to write asks of the server.
func (l *lifecycle) requestsPerPass() int {
	l.t.Helper()
	before := l.srv.Requests()
	l.settle(1)
	return l.srv.Requests() - before
}

// requireRefused checks that the branch is left as it is, that the resource says why, and that it
// downloads nothing from the branch while that holds.
func (l *lifecycle) requireRefused(file string) {
	l.t.Helper()
	before := l.snapshot()
	l.settle(6)
	require.Equal(l.t, before, l.snapshot(), "a refused update writes nothing")

	cr := l.cr()
	ready := cr.GetCondition(commonv1.TypeReady)
	require.Equal(l.t, metav1.ConditionFalse, ready.Status)
	require.Equal(l.t, blockedReason, ready.Reason)
	require.Contains(l.t, ready.Message, file+" on branch "+cr.Spec.ToRepo.Branch)
	require.Contains(l.t, ready.Message, "that this resource did not write")
	require.Equal(l.t, commonv1.ReasonReconcileError, cr.GetCondition(commonv1.TypeSynced).Reason)
	require.NotNil(l.t, cr.Status.Refused)
	// With every download refused the answer is the same: it needs the head of the branch only.
	l.srv.Refuse(http.StatusInternalServerError, nil, gittest.UploadPack)
	l.settle(4)
	l.srv.Healthy()
	after := l.cr().GetCondition(commonv1.TypeReady)
	require.Equal(l.t, ready.Reason, after.Reason)
	require.Equal(l.t, ready.Message, after.Message)
}

// The control of the check above: a resource that is not refused cannot do without the download.
func TestObserveDownloadsTheBranch(t *testing.T) {
	l := newLifecycle(t, true)
	l.converge()
	l.srv.Refuse(http.StatusInternalServerError, nil, gittest.UploadPack)
	l.settle(1)
	require.NotEqual(t, metav1.ConditionTrue, l.cr().GetCondition(commonv1.TypeReady).Status)
}

func TestRefusedResourceCanBeDeleted(t *testing.T) {
	l := newLifecycle(t, true)
	l.converge()
	l.target.WriteFile(ownFile, handEdited, "a person edits it")
	l.source(second)
	l.settle(2)
	l.requireRefused(ownFile)

	before := l.snapshot()
	l.deleteAndRequireGone()
	require.Equal(t, before, l.snapshot())
}

func TestUpdateReplacesOnlyItsOwnFile(t *testing.T) {
	for name, folder := range map[string]string{"at the root": "", "in a folder": "deploy/"} {
		t.Run(name, func(t *testing.T) {
			l := newLifecycleWith(t, true, lifecycleOptions{mutate: func(cr *localresourcev1alpha1.LocalResource) {
				if folder != "" {
					cr.Spec.ToRepo.Path = "deploy"
				}
			}})
			l.converge()
			l.target.WriteFile(folder+otherFile, otherText, "a person adds a file")

			// The control: with the source as it is, nothing is written.
			settled := l.snapshot()
			l.settle(4)
			require.Equal(t, settled, l.snapshot())

			l.source(second)
			l.settle(8)
			l.requireFile(folder+ownFile, second)
			l.requireFile(folder+otherFile, otherText)
			require.Equal(t, 2, l.footers())
			requireReady(t, l)

			l.source("kind: Third")
			l.settle(8)
			l.requireFile(folder+ownFile, "kind: Third")
			requireReady(t, l)
		})
	}
}

// Something that is not a folder where the path of the file has one, now or earlier in the history,
// means that the file was not there. The update is refused with its sentence, not with an error.
func TestUpdateWithSomethingElseInPlaceOfTheFolder(t *testing.T) {
	for name, prepare := range map[string]func(l *lifecycle){
		"a link to another folder with a file of that name": func(l *lifecycle) {
			l.target.WriteFile("plain/"+ownFile, handEdited, "a person adds a folder")
			l.target.ReplaceByLink("deploy", "plain", "a person links to it")
		},
		"a file in an earlier commit of this resource": func(l *lifecycle) {
			l.target.RemoveFile("deploy/"+ownFile, "a person removes it")
			l.target.WriteFile("deploy", "a file", l.footerOf(l.req.Name))
			l.target.RemoveFile("deploy", "a person removes that too")
			l.target.WriteFile("deploy/"+ownFile, handEdited, "a person adds it again")
		},
	} {
		t.Run(name, func(t *testing.T) {
			l := newLifecycleWith(t, true, lifecycleOptions{mutate: func(cr *localresourcev1alpha1.LocalResource) {
				cr.Spec.ToRepo.Path = "deploy"
			}})
			l.converge()
			prepare(l)
			l.source(second)
			l.settle(2)
			l.requireRefused("deploy/" + ownFile)
			require.NotContains(t, l.cr().Status.Refused.Message, l.srv.URL)
		})
	}
}

func TestUpdateLeavesAFileChangedByHand(t *testing.T) {
	for name, remedy := range map[string]func(l *lifecycle){
		"the file is removed": func(l *lifecycle) { l.target.RemoveFile(ownFile, "a person removes it") },
		"override is set": func(l *lifecycle) {
			l.change(func(cr *localresourcev1alpha1.LocalResource) { cr.Spec.Override = true })
		},
		"another file name": func(l *lifecycle) {
			l.change(func(cr *localresourcev1alpha1.LocalResource) { cr.Spec.FromResource.FileName = "new.yaml" })
		},
	} {
		t.Run(name, func(t *testing.T) {
			l := newLifecycle(t, true)
			l.converge()
			l.target.WriteFile(ownFile, handEdited, "a person edits it")

			// The control: a hand edit with the source unchanged is not looked at.
			l.settle(4)
			requireReady(t, l)

			l.source(second)
			l.settle(1)
			l.requireRefused(ownFile)
			l.requireFile(ownFile, handEdited)

			remedy(l)
			l.settle(8)
			requireReady(t, l)
			require.Nil(t, l.cr().Status.Refused)
			require.True(t, l.target.Contains(second))
		})
	}
}

func TestUpdateAfterAnotherWriterOfTheSameFile(t *testing.T) {
	for name, c := range map[string]struct {
		footer  string
		refused bool
	}{
		"another LocalResource": {footer: "another", refused: true},
		// The control: the same commit with the footer of this resource is its own.
		"this LocalResource": {footer: ""},
	} {
		t.Run(name, func(t *testing.T) {
			l := newLifecycle(t, true)
			l.converge()
			writer := c.footer
			if writer == "" {
				writer = l.req.Name
			}
			l.target.WriteFile(ownFile, someoneElse, l.footerOf(writer))
			l.source(second)
			l.settle(8)
			if c.refused {
				l.requireRefused(ownFile)
				l.requireFile(ownFile, someoneElse)
				return
			}
			l.requireFile(ownFile, second)
			requireReady(t, l)
		})
	}
}

// A person who puts back a content this resource once wrote loses nothing when it is replaced.
func TestUpdateOfAFileRestoredToAnEarlierContent(t *testing.T) {
	l := newLifecycle(t, true)
	l.converge()
	l.source(second)
	l.settle(8)
	l.target.WriteFile(ownFile, first, "a person restores the first content")

	l.source("kind: Third")
	l.settle(8)
	l.requireFile(ownFile, "kind: Third")
	requireReady(t, l)
}

func TestChangedFileName(t *testing.T) {
	rename := func(l *lifecycle, to string) {
		l.change(func(cr *localresourcev1alpha1.LocalResource) { cr.Spec.FromResource.FileName = to })
	}

	t.Run("to a free name", func(t *testing.T) {
		l := newLifecycle(t, true)
		l.converge()
		rename(l, "new.yaml")
		l.settle(8)
		l.requireFile("new.yaml", first)
		l.requireFile(ownFile, first)
		requireReady(t, l)
	})

	t.Run("to the name of a file this resource did not write", func(t *testing.T) {
		l := newLifecycle(t, true)
		l.converge()
		// The file is on the branch since before the latest commit of this resource, which
		// therefore carries it without having written it.
		l.target.WriteFile(otherFile, otherText, "a person adds a file")
		l.source(second)
		l.settle(8)
		requireReady(t, l)

		rename(l, otherFile)
		l.settle(1)
		l.requireRefused(otherFile)
		l.requireFile(otherFile, otherText)
		l.requireFile(ownFile, second)
	})
}

func TestUpdateAfterTheHistoryIsRewritten(t *testing.T) {
	rewrite := func(l *lifecycle, content, message string) {
		l.target.Rewrite("a new root")
		l.target.WriteFile(ownFile, content, message)
	}

	t.Run("without the footer and with other content", func(t *testing.T) {
		l := newLifecycle(t, true)
		l.converge()
		rewrite(l, someoneElse, "rewritten")
		l.settle(8)
		require.Equal(t, blockedReason, l.cr().GetCondition(commonv1.TypeReady).Reason)
		l.requireFile(ownFile, someoneElse)
	})

	// The control: the same rewrite leaving the content of the source needs no write at all.
	t.Run("without the footer and with the same content", func(t *testing.T) {
		l := newLifecycle(t, true)
		l.converge()
		rewrite(l, first, "rewritten")
		after := l.snapshot()
		l.settle(8)
		require.Equal(t, after, l.snapshot())
		requireReady(t, l)
	})

	t.Run("with the footer", func(t *testing.T) {
		l := newLifecycle(t, true)
		l.converge()
		rewrite(l, someoneElse, l.footerOf(l.req.Name))
		l.settle(8)
		l.requireFile(ownFile, first)
		requireReady(t, l)
	})
}

// A change of the source that leaves the file as it is commits nothing and ends Available.
func TestUpdateWithNothingToCommit(t *testing.T) {
	for name, override := range map[string]bool{"override false": false, "override true": true} {
		t.Run(name, func(t *testing.T) {
			l := newLifecycleWith(t, true, lifecycleOptions{mutate: func(cr *localresourcev1alpha1.LocalResource) {
				cr.Spec.Override = override
			}})
			l.converge()
			perPass := l.requestsPerPass()
			before := l.snapshot()

			l.change(func(cr *localresourcev1alpha1.LocalResource) {
				cr.Spec.PlaceholdersToOverride = []localresourcev1alpha1.Placeholder{{Name: "unused", Value: "x"}}
			})
			l.settle(1)
			requireReady(t, l)
			require.Equal(t, before, l.snapshot())
			l.settle(4)
			require.Equal(t, perPass, l.requestsPerPass(), "the update is not asked again")

			// The control: a change that does change the file is still written.
			l.source(second)
			l.settle(8)
			l.requireFile(ownFile, second)
			requireReady(t, l)
		})
	}
}

// What a first create does with a file that is already there. It is left as it is and the resource
// reports Available, until the source changes: that update is refused.
func TestCreateOverAnExistingFileWritesNothing(t *testing.T) {
	l := newLifecycle(t, true)
	l.target.WriteFile(ownFile, someoneElse, "a person adds the file first")
	before := l.snapshot()
	l.settle(8)
	requireReady(t, l)
	l.source(second)
	l.settle(1)
	l.requireRefused(ownFile)
	require.Equal(t, before, l.snapshot())
}
