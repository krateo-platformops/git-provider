package repo

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/events"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	commonv1 "github.com/krateo-platformops/provider-runtime/apis/common/v1"
	"github.com/krateo-platformops/provider-runtime/pkg/logging"
	"github.com/krateo-platformops/provider-runtime/pkg/reconciler"
	"github.com/krateo-platformops/provider-runtime/pkg/resource"
	resourcefake "github.com/krateo-platformops/provider-runtime/pkg/resource/fake"
	"github.com/krateoplatformops/git-provider/apis"
	repov1alpha1 "github.com/krateoplatformops/git-provider/apis/repo/v1alpha1"
	"github.com/krateoplatformops/git-provider/internal/clients/git/gittest"
)

// A Secret that is not in the namespace yet, for either repository: the Repo says which one and
// where, does not mention the one of that name in another namespace, connects to nothing, and goes
// on by itself once the Secret is there. Without the Secret it can also be deleted.
func TestMissingSecretIsNamedAndTheRepoGoesOnOnceItIsThere(t *testing.T) {
	for name, refs := range map[string][2]string{"fromRepo": {"late", "token"}, "toRepo": {"token", "late"}} {
		for _, deleted := range []bool{false, true} {
			title := name
			if deleted {
				title += ", deleted while it waits"
			}
			t.Run(title, func(t *testing.T) {
				origin, target := gittest.NewRepo(t, branch), gittest.NewRepo(t, branch)
				origin.Commit("origin content")
				target.Commit("first commit")
				fromSrv, toSrv := gittest.Serve(t, origin), gittest.Serve(t, target)
				cr := repoWith(sel("", refs[0], "token"), sel("", refs[1], "token"))
				cr.Spec.FromRepo.Url, cr.Spec.FromRepo.Branch = fromSrv.URL, branch
				cr.Spec.ToRepo.Url, cr.Spec.ToRepo.Branch = toSrv.URL, branch
				cr.Spec.ToRepo.AuthMethod = "bearer"
				elsewhere := secret("late", nil)
				elsewhere.Namespace = "team-b"

				scheme := runtime.NewScheme()
				require.NoError(t, corev1.AddToScheme(scheme))
				require.NoError(t, apis.AddToScheme(scheme))
				kube := fake.NewClientBuilder().WithScheme(scheme).WithObjects(cr, secret("token", nil), elsewhere).WithStatusSubresource(cr).Build()
				r := reconciler.NewReconciler(&resourcefake.Manager{Client: kube, Scheme: scheme},
					resource.ManagedKind(repov1alpha1.RepoGroupVersionKind),
					reconciler.WithExternalConnecter(&connector{kube: kube, log: logging.NewNopLogger(), recorder: events.NewFakeRecorder(1000)}),
					reconciler.WithTimeout(30*time.Second),
					reconciler.WithCreationGracePeriod(0))
				key := types.NamespacedName{Namespace: cr.Namespace, Name: cr.Name}
				settle := func(n int) *repov1alpha1.Repo {
					for i := 0; i < n; i++ {
						_, _ = r.Reconcile(context.Background(), reconcile.Request{NamespacedName: key})
					}
					got := &repov1alpha1.Repo{}
					if err := kube.Get(context.Background(), key, got); err != nil {
						require.True(t, apierrors.IsNotFound(err), "%v", err)
						return nil
					}
					return got
				}

				got := settle(4)
				ready := got.GetCondition(commonv1.TypeReady)
				require.Equal(t, metav1.ConditionFalse, ready.Status)
				require.Equal(t, commonv1.ReasonUnavailable, ready.Reason)
				require.Contains(t, ready.Message, `Secret "late" doesn't exist in namespace "`+ownNS+`"`)
				require.NotContains(t, ready.Message, "team-b")
				require.Equal(t, commonv1.ReasonReconcileError, got.GetCondition(commonv1.TypeSynced).Reason)
				require.Zero(t, fromSrv.Requests()+toSrv.Requests(), "nothing may be connected to")

				if deleted {
					require.NoError(t, kube.Delete(context.Background(), got))
					require.Nil(t, settle(4), "the Repo must be gone")
					return
				}
				require.NoError(t, kube.Create(context.Background(), secret("late", nil)))
				got = settle(8)
				require.Equal(t, commonv1.ReasonAvailable, got.GetCondition(commonv1.TypeReady).Reason, got.GetCondition(commonv1.TypeReady).Message)
				require.NotEmpty(t, got.Status.TargetCommitId)
			})
		}
	}
}

// The namespace of every reference is checked before the first Secret is read: a Secret of another
// namespace is refused as such, also when the other repository's Secret does not exist.
func TestSecretOfAnotherNamespaceIsRefusedBeforeAMissingOneIsReported(t *testing.T) {
	for name, refs := range map[string][2]*commonv1.SecretKeySelector{
		"fromRepo is missing": {sel("", "late", "token"), sel("team-b", "token", "token")},
		"toRepo is missing":   {sel("team-b", "token", "token"), sel("", "late", "token")},
	} {
		t.Run(name, func(t *testing.T) {
			kube, gets := counting(secret("token", nil))
			_, err := observeRefused(t, kube, repoWith(refs[0], refs[1]))
			require.ErrorContains(t, err, `Secret "token" can't be used from namespace`)
			require.NotContains(t, err.Error(), "late")
			require.Zero(t, gets.Load(), "nothing may be read")
		})
	}
}
