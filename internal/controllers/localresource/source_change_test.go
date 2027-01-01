package localresource

import (
	"context"
	"sync/atomic"
	"testing"

	commonv1 "github.com/krateo-platformops/provider-runtime/apis/common/v1"
	"github.com/krateo-platformops/provider-runtime/pkg/reconciler"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	clienttesting "k8s.io/client-go/testing"

	localresourcev1alpha1 "github.com/krateoplatformops/git-provider/apis/localresource/v1alpha1"
	"github.com/krateoplatformops/git-provider/internal/clients/git/gittest"
	"github.com/krateoplatformops/git-provider/internal/tools/fromref"
)

// A LocalResource whose first sync had nothing to commit: the file was there already, so no commit
// on the branch names the resource.

// onBothBranches runs f for a branch that exists and for one that the first sync makes from main.
func onBothBranches(t *testing.T, f func(t *testing.T, newBranch bool)) {
	t.Helper()
	for name, newBranch := range map[string]bool{"an existing branch": false, "a new branch": true} {
		t.Run(name, func(t *testing.T) { f(t, newBranch) })
	}
}

// notSynced is such a resource before its first sync, with content in the file, or without the file
// when content is "". It returns the head the branch has or gets.
func notSynced(t *testing.T, newBranch, syncEnabled bool, content string, opts lifecycleOptions) (*lifecycle, string) {
	t.Helper()
	mutate := opts.mutate
	opts.mutate = func(cr *localresourcev1alpha1.LocalResource) {
		if newBranch {
			cr.Spec.ToRepo.Branch = publishBranch
			cr.Spec.ToRepo.CloneFromBranch = branch
		}
		if mutate != nil {
			mutate(cr)
		}
	}
	l := newLifecycleWith(t, syncEnabled, opts)
	head := l.target.Head()
	if content != "" {
		head = l.target.WriteFile(ownFile, content, "a person adds the file")
	}
	if newBranch {
		l.target = l.target.OnBranch(publishBranch)
	}
	return l, head
}

// syncedWithoutCommit is notSynced after the first sync.
func syncedWithoutCommit(t *testing.T, newBranch, syncEnabled bool, content string, opts lifecycleOptions) *lifecycle {
	t.Helper()
	l, head := notSynced(t, newBranch, syncEnabled, content, opts)
	l.settle(8)
	requireReady(t, l)
	require.Equal(t, head, l.target.Head())
	require.Equal(t, head, l.cr().Status.TargetCommitId)
	require.NotEmpty(t, l.cr().Status.SyncedSpecHash)
	return l
}

func TestChangedSourceWithoutACommitIsWritten(t *testing.T) {
	onBothBranches(t, func(t *testing.T, newBranch bool) {
		l := syncedWithoutCommit(t, newBranch, true, first, lifecycleOptions{mutate: overrideOn})

		for i, content := range []string{second, "kind: Third", first} {
			l.source(content)
			l.settle(8)
			l.requireFile(ownFile, content)
			require.Equal(t, i+1, l.footers(), "each change is written once")
			requireReady(t, l)
			settled := l.snapshot()
			l.settle(4)
			require.Equal(t, settled, l.snapshot())
		}
	})
}

func TestChangedSourceWithoutACommitIsRefused(t *testing.T) {
	for name, content := range map[string]string{"the same content": first, "other content": someoneElse} {
		t.Run(name, func(t *testing.T) {
			onBothBranches(t, func(t *testing.T, newBranch bool) {
				for name, remedy := range map[string]struct {
					apply func(l *lifecycle)
					// file is where the changed source arrives, "" when it does not.
					file string
				}{
					"the source is changed back": {apply: func(l *lifecycle) { l.source(first) }},
					"the file is removed": {func(l *lifecycle) {
						l.target.RemoveFile(ownFile, "a person removes it")
					}, ownFile},
					"override is set": {func(l *lifecycle) { l.change(overrideOn) }, ownFile},
					"another file name": {func(l *lifecycle) {
						l.change(func(cr *localresourcev1alpha1.LocalResource) { cr.Spec.FromResource.FileName = "new.yaml" })
					}, "new.yaml"},
				} {
					t.Run(name, func(t *testing.T) {
						l := syncedWithoutCommit(t, newBranch, true, content, lifecycleOptions{})
						before := l.snapshot()

						l.source(second)
						l.settle(1)
						l.requireRefused(ownFile)
						require.Equal(t, before, l.snapshot())

						remedy.apply(l)
						l.settle(8)
						requireReady(t, l)
						require.Nil(t, l.cr().Status.Refused)
						if remedy.file == "" {
							require.Equal(t, before, l.snapshot())
							// The same change is refused again.
							l.source(second)
							l.settle(1)
							l.requireRefused(ownFile)
							return
						}
						l.requireFile(remedy.file, second)
						require.Equal(t, 1, l.footers())
					})
				}
			})
		})
	}
}

// A change that gives the same file is taken into account without a commit, once, and the
// observations that follow ask the server for as much as before.
func TestChangedSourceWithoutACommitThatGivesTheSameFile(t *testing.T) {
	onBothBranches(t, func(t *testing.T, newBranch bool) {
		for name, mutate := range map[string]func(cr *localresourcev1alpha1.LocalResource){"override false": nil, "override true": overrideOn} {
			t.Run(name, func(t *testing.T) {
				l := syncedWithoutCommit(t, newBranch, true, first, lifecycleOptions{mutate: mutate})
				before, hash, perPass := l.snapshot(), l.cr().Status.SyncedSpecHash, l.requestsPerPass()

				l.change(func(cr *localresourcev1alpha1.LocalResource) {
					cr.Spec.PlaceholdersToOverride = []localresourcev1alpha1.Placeholder{{Name: "unused", Value: "x"}}
				})
				l.settle(4)

				requireReady(t, l)
				require.Equal(t, before, l.snapshot())
				require.NotEqual(t, hash, l.cr().Status.SyncedSpecHash)
				require.Equal(t, perPass, l.requestsPerPass(), "the update is not asked again")
			})
		}
	})
}

// With syncEnabled off a changed source is not written. It is once syncEnabled is on.
func TestChangedSourceWithoutACommitWaitsForSync(t *testing.T) {
	onBothBranches(t, func(t *testing.T, newBranch bool) {
		l := syncedWithoutCommit(t, newBranch, false, first, lifecycleOptions{mutate: overrideOn})
		before, status, perPass := l.snapshot(), l.cr().Status, l.requestsPerPass()

		l.source(second)
		l.settle(6)
		requireReady(t, l)
		require.Equal(t, before, l.snapshot())
		require.Equal(t, status, l.cr().Status)
		require.Equal(t, perPass, l.requestsPerPass())

		l.change(func(cr *localresourcev1alpha1.LocalResource) { cr.Spec.SyncEnabled = true })
		l.settle(8)
		l.requireFile(ownFile, second)
		requireReady(t, l)
	})
}

// A resource of a version that did not record the source of its last sync, changed unnoticed and
// with a file that a person edited. The source as it is becomes the starting point, once, and
// nothing is written. The next change is noticed.
func TestChangedSourceWithoutACommitAndWithoutARecord(t *testing.T) {
	onBothBranches(t, func(t *testing.T, newBranch bool) {
		for name, mutate := range map[string]func(cr *localresourcev1alpha1.LocalResource){"override false": nil, "override true": overrideOn} {
			t.Run(name, func(t *testing.T) {
				l := syncedWithoutCommit(t, newBranch, true, first, lifecycleOptions{mutate: mutate})
				atFirst := l.cr().Status.SyncedSpecHash
				l.target.WriteFile(ownFile, handEdited, "a person edits it")
				before := l.snapshot()
				l.source(second)
				cr := l.cr()
				cr.Status.SyncedSpecHash = ""
				require.NoError(t, l.kube.Status().Update(context.Background(), cr))

				l.settle(1)
				requireReady(t, l)
				recorded := l.cr().Status
				require.NotEmpty(t, recorded.SyncedSpecHash)
				require.NotEqual(t, atFirst, recorded.SyncedSpecHash, "the record is the source as it is now")
				l.settle(4)
				requireReady(t, l)
				require.Equal(t, recorded, l.cr().Status, "recorded once")
				require.Equal(t, before, l.snapshot())

				l.source("kind: Third")
				if mutate == nil {
					l.settle(1)
					l.requireRefused(ownFile)
					return
				}
				l.settle(8)
				l.requireFile(ownFile, "kind: Third")
				requireReady(t, l)
			})
		}
	})
}

// The history was rewritten, or the branch deleted after a squash merge, and the commit of this
// resource went with it while its file stayed. The next change of the source is noticed.
func TestChangedSourceAfterTheCommitIsGone(t *testing.T) {
	onBothBranches(t, func(t *testing.T, newBranch bool) {
		var l *lifecycle
		if newBranch {
			l = onPublishBranch(t, true, false)
			l.converge()
			l.target.OnBranch(branch).WriteFile(ownFile, first, "squashed")
			l.target.Delete(publishBranch)
		} else {
			l = newLifecycle(t, true)
			l.converge()
			l.target.Rewrite("a new root")
			l.target.WriteFile(ownFile, first, "squashed")
		}
		l.settle(8)
		requireReady(t, l)
		require.Zero(t, l.footers())
		require.Equal(t, l.target.Head(), l.cr().Status.TargetCommitId)

		l.source(second)
		l.settle(1)
		l.requireRefused(ownFile)
	})
}

var configMaps = schema.GroupVersionResource{Version: "v1", Resource: "configmaps"}

func referenced(version string) *unstructured.Unstructured {
	u := &unstructured.Unstructured{}
	u.SetAPIVersion("v1")
	u.SetKind("ConfigMap")
	u.SetNamespace("team-a")
	u.SetName("source")
	u.SetResourceVersion(version)
	_ = unstructured.SetNestedField(u.Object, "content-"+version, "data", "k")
	return u
}

func fromConfigMap(cr *localresourcev1alpha1.LocalResource) {
	cr.Spec.FromResource = localresourcev1alpha1.FromResource{
		FromRef:  &localresourcev1alpha1.ResourceRef{ApiVersion: "v1", Resource: "configmaps", Namespace: "team-a", Name: "source"},
		FileName: ownFile,
	}
}

// A source that cannot be read is reported. It is not a change, and not an up-to-date target.
func TestUnreadableSourceWithoutACommit(t *testing.T) {
	onBothBranches(t, func(t *testing.T, newBranch bool) {
		for name, syncEnabled := range map[string]bool{"syncEnabled true": true, "syncEnabled false": false} {
			t.Run(name, func(t *testing.T) {
				cluster := dynamicfake.NewSimpleDynamicClient(runtime.NewScheme())
				source := cluster.Resource(configMaps).Namespace("team-a")
				create := func(version string) {
					_, err := source.Create(context.Background(), referenced(version), metav1.CreateOptions{})
					require.NoError(t, err)
				}
				create("1")
				l := syncedWithoutCommit(t, newBranch, syncEnabled, someoneElse, lifecycleOptions{mutate: fromConfigMap, dynamic: cluster})
				before, hash := l.snapshot(), l.cr().Status.SyncedSpecHash

				require.NoError(t, source.Delete(context.Background(), "source", metav1.DeleteOptions{}))
				l.settle(4)

				require.Equal(t, before, l.snapshot())
				cr := l.cr()
				require.Equal(t, hash, cr.Status.SyncedSpecHash)
				require.Nil(t, cr.Status.Refused)
				if !syncEnabled {
					// The control: the source is not needed any more.
					requireReady(t, l)
					return
				}
				require.Equal(t, metav1.ConditionUnknown, cr.GetCondition(commonv1.TypeReady).Status)
				synced := cr.GetCondition(commonv1.TypeSynced)
				require.Equal(t, commonv1.ReasonReconcileError, synced.Reason)
				require.Contains(t, synced.Message, "unable to tell whether the source changed")
				require.Contains(t, synced.Message, "team-a/source")

				// Readable again and as it was, then changed.
				create("1")
				l.settle(2)
				requireReady(t, l)
				_, err := source.Update(context.Background(), referenced("2"), metav1.UpdateOptions{})
				require.NoError(t, err)
				l.settle(1)
				l.requireRefused(ownFile)
			})
		}
	})
}

// The same for a resource that did commit its file: with syncEnabled off it is done.
func TestDeletedSourceOfAPublishedFile(t *testing.T) {
	onBothBranches(t, func(t *testing.T, newBranch bool) {
		cluster := dynamicfake.NewSimpleDynamicClient(runtime.NewScheme())
		source := cluster.Resource(configMaps).Namespace("team-a")
		_, err := source.Create(context.Background(), referenced("1"), metav1.CreateOptions{})
		require.NoError(t, err)
		l, _ := notSynced(t, newBranch, false, "", lifecycleOptions{mutate: fromConfigMap, dynamic: cluster})
		l.converge()
		before := l.snapshot()

		require.NoError(t, source.Delete(context.Background(), "source", metav1.DeleteOptions{}))
		l.settle(4)

		requireReady(t, l)
		require.Equal(t, before, l.snapshot())
	})
}

// The source changes while it is synced, after its first read. The newer content must not be taken
// for written when it is not.
func TestSourceChangesDuringTheSync(t *testing.T) {
	onBothBranches(t, func(t *testing.T, newBranch bool) {
		for name, content := range map[string]string{"with a commit": "", "without a commit": someoneElse} {
			t.Run(name, func(t *testing.T) {
				cluster := dynamicfake.NewSimpleDynamicClient(runtime.NewScheme())
				var reads atomic.Int32
				cluster.PrependReactor("get", "configmaps", func(clienttesting.Action) (bool, runtime.Object, error) {
					if reads.Add(1) == 1 {
						return true, referenced("1"), nil
					}
					return true, referenced("2"), nil
				})
				l, _ := notSynced(t, newBranch, true, content, lifecycleOptions{mutate: fromConfigMap, dynamic: cluster})

				l.settle(8)

				if content != "" {
					// The file is not this resource's, so the change is refused, not passed over.
					l.requireRefused(ownFile)
					l.requireFile(ownFile, content)
					return
				}
				requireReady(t, l)
				require.True(t, l.target.Contains("content-2"))
				require.False(t, l.target.Contains("content-1"))
				settled := l.snapshot()
				l.settle(4)
				require.Equal(t, settled, l.snapshot())
			})
		}
	})
}

// A deletion does not wait for a source that is gone.
func TestUnreadableSourceWhileDeleting(t *testing.T) {
	target := gittest.NewRepo(t, branch)
	cr := newObservedLocalResource(target.URL, "")
	cr.Namespace = "team-a"
	fromConfigMap(cr)
	cr.Spec.SyncEnabled = true
	cr.Status.TargetCommitId = target.Commit("content already there")
	cr.Status.SyncedSpecHash = "earlier"
	e := newObserveExternal()
	e.refs = &fromref.Reader{Dynamic: dynamicfake.NewSimpleDynamicClient(runtime.NewScheme())}

	_, err := e.Observe(context.Background(), cr.DeepCopy())
	require.Error(t, err)
	require.False(t, reconciler.IsReadyAssessed(err), "an Observe that could not tell must not claim it set Ready: %v", err)

	cr.DeletionTimestamp = &metav1.Time{Time: metav1.Now().Time}
	_, err = e.Observe(context.Background(), cr)
	require.NoError(t, err)
}
