package repo

import (
	"context"
	"testing"

	commonv1 "github.com/krateo-platformops/provider-runtime/apis/common/v1"
	"github.com/krateo-platformops/provider-runtime/pkg/ratelimit"
	"github.com/krateo-platformops/provider-runtime/pkg/reconciler"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	repov1alpha1 "github.com/krateoplatformops/git-provider/apis/repo/v1alpha1"
	"github.com/krateoplatformops/git-provider/internal/clients/git/gittest"
)

// A Repo can be deleted when its Secret is gone, as happens when a whole namespace is deleted, and
// the deletion connects to nothing. So can one with a ConfigMap reference that is refused.
func TestRepoDeletionDoesNotNeedTheSecret(t *testing.T) {
	cases := map[string]struct{ secretGone, noticed, configMapElsewhere bool }{
		"deleted at once":                       {secretGone: true},
		"after the missing Secret was reported": {secretGone: true, noticed: true},
		"with a refused ConfigMap reference":    {configMapElsewhere: true},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			repo := gittest.NewRepo(t, branch)
			repo.Commit("first commit")
			srv := gittest.Serve(t, repo)
			cr := repoBetween(remote(srv.URL, "gh-token"), remote(srv.URL, "gh-token"))
			cr.Spec.FromRepo.Path, cr.Spec.ToRepo.Path = "/", "/copied"

			g, err := ratelimit.New(ratelimit.Options{MaxConcurrentReconciles: 1})
			require.NoError(t, err)
			// The deletion follows the create at once, so the time in which the runtime does not yet
			// trust that nothing exists is switched off.
			r, kube := governedReconciler(t, cr, g, reconciler.WithCreationGracePeriod(0))
			key := types.NamespacedName{Namespace: cr.Namespace, Name: cr.Name}
			settle := func(n int) {
				for i := 0; i < n; i++ {
					_, _ = r.Reconcile(context.Background(), reconcile.Request{NamespacedName: key})
				}
			}
			settle(8)
			got := &repov1alpha1.Repo{}
			require.NoError(t, kube.Get(context.Background(), key, got))
			require.NotEmpty(t, got.Finalizers)

			if tc.configMapElsewhere {
				got.Spec.ConfigMapKeyRef = &commonv1.ConfigMapKeySelector{Reference: commonv1.Reference{Namespace: "team-b", Name: "values"}, Key: "k"}
				require.NoError(t, kube.Update(context.Background(), got))
			}
			if tc.secretGone {
				require.NoError(t, kube.Delete(context.Background(), &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: "team-a", Name: "gh-token"}}))
			}
			if tc.noticed {
				settle(3)
				require.NoError(t, kube.Get(context.Background(), key, got))
			}
			requests := srv.Requests()
			require.NoError(t, kube.Delete(context.Background(), got))
			settle(4)

			err = kube.Get(context.Background(), key, &repov1alpha1.Repo{})
			require.True(t, apierrors.IsNotFound(err), "the Repo must be gone: %v", err)
			require.Equal(t, requests, srv.Requests())
		})
	}
}
