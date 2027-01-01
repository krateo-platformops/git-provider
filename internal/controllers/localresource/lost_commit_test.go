package localresource

import (
	"context"
	"net/http"
	"sync/atomic"
	"testing"
	"time"

	"github.com/krateo-platformops/plumbing/conditions"
	plumbingevent "github.com/krateo-platformops/plumbing/kubeutil/event"
	commonv1 "github.com/krateo-platformops/provider-runtime/apis/common/v1"
	"github.com/krateo-platformops/provider-runtime/pkg/logging"
	"github.com/krateo-platformops/provider-runtime/pkg/meta"
	"github.com/krateo-platformops/provider-runtime/pkg/reconciler"
	"github.com/krateo-platformops/provider-runtime/pkg/resource"
	resourcefake "github.com/krateo-platformops/provider-runtime/pkg/resource/fake"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/tools/events"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	"github.com/krateoplatformops/git-provider/apis"
	localresourcev1alpha1 "github.com/krateoplatformops/git-provider/apis/localresource/v1alpha1"
	"github.com/krateoplatformops/git-provider/internal/clients/git/gittest"
	"github.com/krateoplatformops/git-provider/internal/controllers/common/footer"
)

// #29. A LocalResource that has committed once keeps reporting Available after its commit is gone
// from the target branch. These tests run the real reconciler and the real git client against a
// real git server, change the target the way a person does, and look at what the target holds and
// what the resource reports afterwards.

var blockedReason = commonv1.ConditionReason(conditions.ReasonBlockedUntilSpecChange)

// lifecycle is one LocalResource, reconciled by the real reconciler against a target repository
// served over HTTP.
type lifecycle struct {
	t      *testing.T
	target *gittest.Repo
	srv    *gittest.Server
	r      *reconciler.Reconciler
	kube   client.Client
	req    reconcile.Request
	// secretGets counts the reads of a Secret from the cluster.
	secretGets *atomic.Int32
	// events are those of the runtime, not those the controller sends itself.
	events chan string
}

// lifecycleOptions change what newLifecycle builds: the LocalResource, and the cluster it reads
// referenced resources from.
type lifecycleOptions struct {
	mutate  func(cr *localresourcev1alpha1.LocalResource)
	dynamic dynamic.Interface
	// secret changes the Secret the credentials are read from.
	secret func(s *corev1.Secret, srv *gittest.Server)
	// extra are more objects of the cluster.
	extra []client.Object
	// url gives the url of the target repository the LocalResource names, from the server that
	// holds it; by default it is the server's own.
	url func(t *testing.T, srv *gittest.Server) string
}

func newLifecycle(t *testing.T, syncEnabled bool) *lifecycle {
	t.Helper()
	return newLifecycleWith(t, syncEnabled, lifecycleOptions{})
}

func newLifecycleWith(t *testing.T, syncEnabled bool, opts lifecycleOptions) *lifecycle {
	t.Helper()
	target := gittest.NewRepo(t, branch)
	target.Commit("seed")
	srv := gittest.Serve(t, target)

	content := "kind: ConfigMap"
	url := srv.URL
	if opts.url != nil {
		url = opts.url(t, srv)
	}
	cr := localResourceFor(url, localresourcev1alpha1.Credentials{AuthMethod: "bearer", SecretRef: secretRef("token")})
	cr.Spec.ToRepo.Branch = branch
	cr.Spec.FromResource = localresourcev1alpha1.FromResource{FromString: &content, FileName: "configmap.yaml"}
	cr.Spec.CreateCommitMessage = "create"
	cr.Spec.UpdateCommitMessage = "update"
	cr.Spec.SyncEnabled = syncEnabled
	if opts.mutate != nil {
		opts.mutate(cr)
	}

	scheme := runtime.NewScheme()
	require.NoError(t, corev1.AddToScheme(scheme))
	require.NoError(t, apis.AddToScheme(scheme))
	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "git-creds", Namespace: "team-a"},
		Data:       map[string][]byte{"token": []byte("a-token")},
	}
	if opts.secret != nil {
		opts.secret(secret, srv)
	}
	gets := &atomic.Int32{}
	kube := fake.NewClientBuilder().WithScheme(scheme).WithObjects(append([]client.Object{cr, secret}, opts.extra...)...).WithStatusSubresource(cr).
		WithInterceptorFuncs(interceptor.Funcs{
			Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, o ...client.GetOption) error {
				if _, isSecret := obj.(*corev1.Secret); isSecret {
					gets.Add(1)
				}
				return c.Get(ctx, key, obj, o...)
			},
		}).Build()
	runtimeEvents := events.NewFakeRecorder(1000)
	r := reconciler.NewReconciler(&resourcefake.Manager{Client: kube, Scheme: scheme},
		resource.ManagedKind(localresourcev1alpha1.LocalResourceGroupVersionKind),
		reconciler.WithExternalConnecter(&connector{
			kube:     kube,
			log:      logging.NewNopLogger(),
			recorder: events.NewFakeRecorder(1000),
			homeDir:  t.TempDir(),
			dynamic:  opts.dynamic,
		}),
		reconciler.WithRecorder(plumbingevent.NewAPIRecorder(runtimeEvents)),
		reconciler.WithTimeout(60*time.Second),
	)
	return &lifecycle{t: t, target: target, srv: srv, r: r, kube: kube, secretGets: gets, events: runtimeEvents.Events,
		req: reconcile.Request{NamespacedName: types.NamespacedName{Name: cr.Name, Namespace: cr.Namespace}}}
}

// settle runs n reconcile passes, the way the controller does between events and resyncs.
func (l *lifecycle) settle(n int) {
	l.t.Helper()
	for i := 0; i < n; i++ {
		_, _ = l.r.Reconcile(context.Background(), l.req)
	}
}

func (l *lifecycle) cr() *localresourcev1alpha1.LocalResource {
	l.t.Helper()
	got := &localresourcev1alpha1.LocalResource{}
	require.NoError(l.t, l.kube.Get(context.Background(), l.req.NamespacedName, got))
	return got
}

// footers counts the commits on the target branch that name this LocalResource.
func (l *lifecycle) footers() int {
	l.t.Helper()
	n := 0
	for _, msg := range l.target.Messages() {
		ns, name, _, err := footer.ParseLocalResourceCommitFooter(msg)
		if err == nil && ns == l.req.Namespace && name == l.req.Name {
			n++
		}
	}
	return n
}

// snapshot is everything a write to the target would change.
type snapshot struct {
	head     string
	messages []string
}

func (l *lifecycle) snapshot() snapshot {
	l.t.Helper()
	return snapshot{head: l.target.Head(), messages: l.target.Messages()}
}

// converge creates the file and checks the resource is settled and that more passes write nothing:
// the control that makes "nothing was written" after a change mean something.
func (l *lifecycle) converge() (recorded string) {
	l.t.Helper()
	l.settle(8)
	cr := l.cr()
	recorded = cr.Status.TargetCommitId
	require.NotEmpty(l.t, recorded, "the first sync recorded no commit")
	require.Equal(l.t, 1, l.footers(), "the first sync must commit once")
	require.True(l.t, l.target.Reachable(recorded))
	require.Equal(l.t, metav1.ConditionTrue, cr.GetCondition(commonv1.TypeReady).Status)

	settled := l.snapshot()
	l.settle(4)
	require.Equal(l.t, settled, l.snapshot(), "a settled resource must write nothing")
	return recorded
}

// lose changes the target the ways #29 lists. Each leaves the recorded commit unreachable.
var losses = map[string]struct {
	change func(r *gittest.Repo)
	// commits is how many commits the branch holds once the provider has written the file again.
	commits int
	// absent is whether the remote says the branch does not exist after the change. With
	// syncEnabled off that is not a problem: it is what a merged pull request leaves.
	absent bool
}{
	"the history is rewritten": {func(r *gittest.Repo) { r.Rewrite("a new root") }, 2, false},
	"the branch is deleted":    {func(r *gittest.Repo) { r.DeleteBranch() }, 1, true},
	"the branch is deleted and made again by someone else": {func(r *gittest.Repo) {
		r.DeleteBranch()
		r.RecreateBranch("a new root")
	}, 2, false},
}

// With syncEnabled on, the file is written again, once, and the resource converges.
func TestLostCommitIsWrittenAgainOnceWhenSyncIsEnabled(t *testing.T) {
	for name, loss := range losses {
		t.Run(name, func(t *testing.T) {
			l := newLifecycle(t, true)
			recorded := l.converge()

			loss.change(l.target)
			require.False(t, l.target.Reachable(recorded), "the change must make the recorded commit unreachable")
			require.Zero(t, l.footers(), "the change must take the file away")

			l.settle(8)

			cr := l.cr()
			require.Equal(t, 1, l.footers(), "the file must be written again exactly once")
			require.Len(t, l.target.Messages(), loss.commits, "no commit besides the write")
			require.NotEqual(t, recorded, cr.Status.TargetCommitId, "the new commit must be recorded")
			require.Equal(t, l.target.Head(), cr.Status.TargetCommitId)
			require.True(t, l.target.Reachable(cr.Status.TargetCommitId))
			ready := cr.GetCondition(commonv1.TypeReady)
			require.Equal(t, metav1.ConditionTrue, ready.Status)
			require.Equal(t, commonv1.ReasonAvailable, ready.Reason)

			// Converged: more passes write nothing.
			settled := l.snapshot()
			l.settle(6)
			require.Equal(t, settled, l.snapshot(), "after the write, passes must not commit again")
		})
	}
}

// With syncEnabled off, nothing is written. A branch that no longer exists is normal and stays
// Available, with a message that says so; a branch that exists without the commit is a decision for
// a person, and Ready says so in plain words. Flipping syncEnabled is what writes the file.
func TestLostCommitIsNotWrittenWhenSyncIsDisabled(t *testing.T) {
	for name, loss := range losses {
		t.Run(name, func(t *testing.T) {
			l := newLifecycle(t, false)
			recorded := l.converge()

			loss.change(l.target)
			require.False(t, l.target.Reachable(recorded))
			require.Equal(t, loss.absent, !l.target.HasBranch(), "the change must leave the branch as the case says")
			lost := l.snapshot()

			l.settle(8)

			require.Equal(t, lost, l.snapshot(), "nothing may be written while syncEnabled is false")
			require.Equal(t, loss.absent, !l.target.HasBranch(), "the branch must not be created again")
			require.Zero(t, l.footers())
			cr := l.cr()
			require.Equal(t, recorded, cr.Status.TargetCommitId, "the record is kept")
			ready := cr.GetCondition(commonv1.TypeReady)
			synced := cr.GetCondition(commonv1.TypeSynced)
			if loss.absent {
				require.Equal(t, metav1.ConditionTrue, ready.Status)
				require.Equal(t, commonv1.ReasonAvailable, ready.Reason)
				require.Contains(t, ready.Message, "branch "+branch+" no longer exists on "+l.srv.URL)
				require.Contains(t, ready.Message, "normal after a merged pull request")
				require.Contains(t, ready.Message, recorded)
				require.Equal(t, metav1.ConditionTrue, synced.Status)
			} else {
				require.Equal(t, metav1.ConditionFalse, ready.Status)
				require.Equal(t, blockedReason, ready.Reason)
				require.Contains(t, ready.Message, "gone from branch "+branch)
				require.Contains(t, ready.Message, "spec.syncEnabled is false")
				require.Contains(t, ready.Message, "a person has to decide")
				require.Equal(t, metav1.ConditionFalse, synced.Status)
				require.Equal(t, commonv1.ReasonReconcileError, synced.Reason)
			}

			// The person decides: the file is written, once.
			cr.Spec.SyncEnabled = true
			require.NoError(t, l.kube.Update(context.Background(), cr))
			l.settle(8)
			cr = l.cr()
			require.Equal(t, 1, l.footers())
			require.Len(t, l.target.Messages(), loss.commits)
			require.Equal(t, metav1.ConditionTrue, cr.GetCondition(commonv1.TypeReady).Status)
			require.Equal(t, commonv1.ReasonAvailable, cr.GetCondition(commonv1.TypeReady).Reason)
		})
	}
}

// publishBranch is where the portal's builder-publish chart writes: a branch cut from main.
const publishBranch = "builder/x"

// newPublish is that flow: a LocalResource with syncEnabled false that commits its file to
// builder/x, cut from main.
func newPublish(t *testing.T) *lifecycle {
	t.Helper()
	l := newLifecycle(t, false)
	cr := l.cr()
	cr.Spec.ToRepo.Branch = publishBranch
	cr.Spec.ToRepo.CloneFromBranch = branch
	require.NoError(t, l.kube.Update(context.Background(), cr))
	l.target = l.target.OnBranch(publishBranch)
	return l
}

// The publish flow end to end: the file is committed on builder/x, the pull request is merged into
// main and builder/x is deleted. The resource stays Available and says why the branch is gone,
// nothing is written and the branch is not created again.
func TestPublishedBranchDeletedAfterMergeStaysAvailable(t *testing.T) {
	merges := map[string]func(main *gittest.Repo) string{
		"merge commit": func(main *gittest.Repo) string { return main.Merge(publishBranch) },
		"squash merge": func(main *gittest.Repo) string { return main.SquashMerge(publishBranch) },
	}
	for name, merge := range merges {
		t.Run(name, func(t *testing.T) {
			l := newPublish(t)
			recorded := l.converge()
			require.True(t, l.target.HasBranch(), "the publish must have created "+publishBranch)

			main := l.target.OnBranch(branch)
			mainHead := merge(main)
			l.target.Delete(publishBranch)
			require.False(t, l.target.HasBranch())
			mainBefore := main.Messages()

			l.settle(8)

			require.False(t, l.target.HasBranch(), "the branch must not be created again")
			require.Equal(t, mainHead, main.Head(), "main must not be touched")
			require.Equal(t, mainBefore, main.Messages())
			cr := l.cr()
			require.Equal(t, recorded, cr.Status.TargetCommitId)
			ready := cr.GetCondition(commonv1.TypeReady)
			require.Equal(t, metav1.ConditionTrue, ready.Status)
			require.Equal(t, commonv1.ReasonAvailable, ready.Reason)
			require.Contains(t, ready.Message, "branch "+publishBranch+" no longer exists on "+l.srv.URL)
			require.Contains(t, ready.Message, "normal after a merged pull request")
			require.Contains(t, ready.Message, recorded)
			require.Equal(t, metav1.ConditionTrue, cr.GetCondition(commonv1.TypeSynced).Status)
		})
	}
}

// Control for the case above: the same flow with the branch rewritten instead of deleted is a
// decision for a person, so it is Blocked and nothing is written. The difference is the remote's
// answer about the branch, nothing else.
func TestPublishedBranchRewrittenIsBlocked(t *testing.T) {
	l := newPublish(t)
	recorded := l.converge()
	l.target.Rewrite("a new root")
	before := l.snapshot()

	l.settle(8)

	require.Equal(t, before, l.snapshot())
	ready := l.cr().GetCondition(commonv1.TypeReady)
	require.Equal(t, blockedReason, ready.Reason)
	require.Equal(t, recorded, l.cr().Status.TargetCommitId)
}

// A squash or a rebase INTO the target branch replaces the recorded commit with another one whose
// message still carries the footer. The file is there, so the new commit is adopted: Available, the
// record moved to it, nothing written, with syncEnabled off and on.
func TestFooterSurvivingInAnotherCommitIsAdopted(t *testing.T) {
	for _, syncEnabled := range []bool{false, true} {
		l := newLifecycle(t, syncEnabled)
		recorded := l.converge()
		carried := l.target.Messages()[0]
		require.Contains(t, carried, "git-provider")
		adopted := l.target.Rewrite(carried)
		require.NotEqual(t, recorded, adopted)
		require.False(t, l.target.Reachable(recorded))
		before := l.snapshot()

		l.settle(8)

		require.Equal(t, before, l.snapshot(), "an adopted commit means nothing to write")
		cr := l.cr()
		require.Equal(t, adopted, cr.Status.TargetCommitId)
		ready := cr.GetCondition(commonv1.TypeReady)
		require.Equal(t, commonv1.ReasonAvailable, ready.Reason)
		require.NotContains(t, ready.Message, "no longer exists")
		require.Equal(t, metav1.ConditionTrue, cr.GetCondition(commonv1.TypeSynced).Status)
	}
}

// Control for the case above: the block belongs to a lost commit, not to every difference between
// the spec and the target. With syncEnabled off and the recorded commit still on the branch, a
// changed spec stays Available, as before, and nothing is written.
func TestChangedSpecWithSyncDisabledIsNotBlocked(t *testing.T) {
	l := newLifecycle(t, false)
	l.converge()

	cr := l.cr()
	changed := "kind: ConfigMap # changed"
	cr.Spec.FromResource.FromString = &changed
	require.NoError(t, l.kube.Update(context.Background(), cr))
	before := l.snapshot()

	l.settle(6)

	require.Equal(t, before, l.snapshot())
	ready := l.cr().GetCondition(commonv1.TypeReady)
	require.Equal(t, commonv1.ReasonAvailable, ready.Reason)
	require.NotEqual(t, blockedReason, ready.Reason)
}

// A read that fails is not an answer. Whatever the target looks like, a pass that could not read it
// neither writes nor reports the file as gone; it reports what it knows, that it could not tell.
// Once the read works again, the verdict is the target's.
func TestFailedReadIsNeverReportedAsLost(t *testing.T) {
	refusals := map[string]int{
		"unauthorized":   http.StatusUnauthorized,
		"forbidden":      http.StatusForbidden,
		"not found":      http.StatusNotFound,
		"server error":   http.StatusInternalServerError,
		"unavailable":    http.StatusServiceUnavailable,
		"rate limited":   http.StatusTooManyRequests,
		"gateway failed": http.StatusBadGateway,
	}
	for refusal, status := range refusals {
		for _, syncEnabled := range []bool{false, true} {
			name := refusal + "/syncEnabled=" + map[bool]string{true: "true", false: "false"}[syncEnabled]
			t.Run(name, func(t *testing.T) {
				l := newLifecycle(t, syncEnabled)
				recorded := l.converge()

				// The file really is gone, and the server refuses every request.
				l.target.Rewrite("a new root")
				gone := l.snapshot()
				l.srv.Refuse(status, nil, gittest.AllSteps...)
				requests := l.srv.Requests()

				l.settle(6)

				require.Greater(t, l.srv.Requests(), requests, "the passes must have tried to read")
				require.Equal(t, gone, l.snapshot(), "a failed read must not write")
				cr := l.cr()
				require.Equal(t, recorded, cr.Status.TargetCommitId)
				ready := cr.GetCondition(commonv1.TypeReady)
				require.NotEqual(t, blockedReason, ready.Reason, "a failed read must not report the file as lost: %s", ready.Message)
				require.NotContains(t, ready.Message, "gone from branch")
				require.NotContains(t, cr.GetCondition(commonv1.TypeSynced).Message, "gone from branch")
				require.NotEqual(t, commonv1.ReasonAvailable, ready.Reason)

				// The read works again, and now the verdict is the target's.
				l.srv.Healthy()
				l.settle(8)
				cr = l.cr()
				if syncEnabled {
					require.Equal(t, 1, l.footers())
					require.Equal(t, metav1.ConditionTrue, cr.GetCondition(commonv1.TypeReady).Status)
				} else {
					require.Zero(t, l.footers())
					require.Equal(t, blockedReason, cr.GetCondition(commonv1.TypeReady).Reason)
				}
			})
		}
	}
}

// Control for the case above: with the file where it was, a refused read and a healthy read leave
// the resource Available and the target untouched. A refusal that left a healthy resource Blocked,
// or wrote to it, would show here.
func TestFailedReadOfAnIntactTargetChangesNothing(t *testing.T) {
	for _, syncEnabled := range []bool{false, true} {
		l := newLifecycle(t, syncEnabled)
		recorded := l.converge()
		before := l.snapshot()

		l.srv.Refuse(http.StatusServiceUnavailable, nil, gittest.AllSteps...)
		l.settle(6)
		require.Equal(t, before, l.snapshot())
		require.NotEqual(t, blockedReason, l.cr().GetCondition(commonv1.TypeReady).Reason)
		require.NotContains(t, l.cr().GetCondition(commonv1.TypeReady).Message, "gone from branch")

		l.srv.Healthy()
		l.settle(6)
		require.Equal(t, before, l.snapshot())
		cr := l.cr()
		require.Equal(t, recorded, cr.Status.TargetCommitId)
		require.Equal(t, commonv1.ReasonAvailable, cr.GetCondition(commonv1.TypeReady).Reason)
	}
}

// An empty target repository is an error, as before: the clone fails, and Observe returns that
// error without a verdict. Control: the same resource against a repository that has the branch.
func TestEmptyTargetRepositoryStaysAnError(t *testing.T) {
	const recorded = "0000000000000000000000000000000000000001"
	for _, syncEnabled := range []bool{false, true} {
		empty := gittest.NewRepo(t, branch)
		cr := newObservedLocalResource(empty.URL, "kind: ConfigMap")
		cr.Spec.SyncEnabled = syncEnabled
		cr.Status.TargetCommitId = recorded

		_, err := newObserveExternal().Observe(context.Background(), cr)

		require.Error(t, err, "an empty target repository is an error")
		require.False(t, reconciler.IsReadyAssessed(err), "an error that could not tell must stay plain: %v", err)
		require.NotEqual(t, blockedReason, cr.GetCondition(commonv1.TypeReady).Reason)
	}

	// Control: with the branch present, the same recorded commit is a verdict (gone), so the error
	// above comes from the empty repository and not from the resource.
	target := gittest.NewRepo(t, branch)
	target.Commit("someone else's commit")
	cr := newObservedLocalResource(target.URL, "kind: ConfigMap")
	cr.Status.TargetCommitId = recorded
	_, err := newObserveExternal().Observe(context.Background(), cr)
	require.Error(t, err)
	require.True(t, reconciler.IsReadyAssessed(err), "with the branch present, the verdict is gone: %v", err)
	require.Equal(t, blockedReason, cr.GetCondition(commonv1.TypeReady).Reason)
}

// Update does nothing when the management policy forbids it, so a lost commit there is as
// permanent as with syncEnabled off, and Ready says which of the two it is.
func TestLostCommitWhenThePolicyForbidsUpdateIsBlocked(t *testing.T) {
	target := gittest.NewRepo(t, branch)
	target.Commit("someone else's commit")
	cr := newObservedLocalResource(target.URL, "kind: ConfigMap")
	cr.Spec.SyncEnabled = true
	cr.Status.TargetCommitId = "0000000000000000000000000000000000000001"
	meta.AddAnnotations(cr, map[string]string{meta.AnnotationKeyManagementPolicy: meta.ManagementPolicyObserve})

	_, err := newObserveExternal().Observe(context.Background(), cr)

	require.Error(t, err)
	require.True(t, reconciler.IsReadyAssessed(err))
	ready := cr.GetCondition(commonv1.TypeReady)
	require.Equal(t, blockedReason, ready.Reason)
	require.Contains(t, ready.Message, "the management policy does not allow Update")
	require.NotContains(t, ready.Message, "syncEnabled is false")
}

// While the resource is being deleted the runtime leaves a ReadyAssessed Ready alone, so Observe
// sets Deleting itself, as it does for Repo.
func TestLostCommitWhileDeletingSetsDeleting(t *testing.T) {
	target := gittest.NewRepo(t, branch)
	target.Commit("someone else's commit")
	cr := newObservedLocalResource(target.URL, "kind: ConfigMap")
	cr.Status.TargetCommitId = "0000000000000000000000000000000000000001"
	cr.DeletionTimestamp = &metav1.Time{Time: metav1.Now().Time}

	_, err := newObserveExternal().Observe(context.Background(), cr)

	require.Error(t, err)
	require.Equal(t, commonv1.ReasonDeleting, cr.GetCondition(commonv1.TypeReady).Reason)
}
