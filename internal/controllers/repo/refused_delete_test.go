package repo

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/events"
	"sigs.k8s.io/controller-runtime/pkg/client"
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
	"github.com/krateoplatformops/git-provider/internal/tools/serverbind"
)

// Every kind of refused reference or credential: a Repo can be deleted, whether the refusal had been
// reported before the deletion or not.

type repoRefusal struct {
	change  func(cr *repov1alpha1.Repo, token *corev1.Secret)
	require bool
}

var repoRefusals = map[string]repoRefusal{
	"a token of another namespace": {change: func(cr *repov1alpha1.Repo, _ *corev1.Secret) {
		cr.Spec.FromRepo.SecretRef.Namespace = "team-b"
	}},
	"a username of another namespace": {change: func(cr *repov1alpha1.Repo, _ *corev1.Secret) {
		cr.Spec.ToRepo.AuthMethod = "generic"
		cr.Spec.ToRepo.UsernameRef = sel("team-b", "token", "username")
	}},
	"a ConfigMap of another namespace": {change: func(cr *repov1alpha1.Repo, _ *corev1.Secret) {
		cr.Spec.ConfigMapKeyRef = &commonv1.ConfigMapKeySelector{Reference: commonv1.Reference{Namespace: "team-b", Name: "values"}, Key: "k"}
	}},
	"another server in the annotation": {change: func(_ *repov1alpha1.Repo, s *corev1.Secret) {
		s.Annotations = map[string]string{serverbind.AnnotationServerHost: "git.example.com"}
	}},
	"user information in the url": {change: func(cr *repov1alpha1.Repo, s *corev1.Secret) {
		entry, _ := serverbind.Server(cr.Spec.FromRepo.Url)
		other, _ := serverbind.Server(cr.Spec.ToRepo.Url)
		s.Annotations = map[string]string{serverbind.AnnotationServerHost: entry + "," + other}
		cr.Spec.ToRepo.Url = strings.Replace(cr.Spec.ToRepo.Url, "://", "://dummy-user:dummy-token@", 1)
	}},
	"the certificate is not checked": {change: func(cr *repov1alpha1.Repo, s *corev1.Secret) {
		entry, _ := serverbind.Server(cr.Spec.FromRepo.Url)
		other, _ := serverbind.Server(cr.Spec.ToRepo.Url)
		s.Annotations = map[string]string{serverbind.AnnotationServerHost: entry + "," + other}
		cr.Spec.Insecure = true
	}},
	"no annotation while it is required": {require: true},
}

func TestRefusedRepoIsReleasedOnDeletion(t *testing.T) {
	for name, tc := range repoRefusals {
		for _, reported := range []bool{true, false} {
			title := name
			if !reported {
				title += ", deleted before it was reported"
			}
			t.Run(title, func(t *testing.T) {
				defer func(old bool) { serverbind.RequireNamed = old }(serverbind.RequireNamed)
				serverbind.RequireNamed = false

				origin, target := gittest.NewRepo(t, branch), gittest.NewRepo(t, branch)
				origin.Commit("origin content")
				target.Commit("first commit")
				fromSrv, toSrv := gittest.Serve(t, origin), gittest.Serve(t, target)
				cr := repoWith(sel("", "token", "token"), sel("", "token", "token"))
				cr.Spec.FromRepo.Url, cr.Spec.FromRepo.Branch = fromSrv.URL, branch
				cr.Spec.ToRepo.Url, cr.Spec.ToRepo.Branch = toSrv.URL, branch
				cr.Spec.FromRepo.AuthMethod, cr.Spec.ToRepo.AuthMethod = "bearer", "bearer"
				token := secret("token", nil)

				scheme := runtime.NewScheme()
				require.NoError(t, corev1.AddToScheme(scheme))
				require.NoError(t, apis.AddToScheme(scheme))
				kube := fake.NewClientBuilder().WithScheme(scheme).WithObjects(cr, token).WithStatusSubresource(cr).Build()
				r := reconciler.NewReconciler(&resourcefake.Manager{Client: kube, Scheme: scheme},
					resource.ManagedKind(repov1alpha1.RepoGroupVersionKind),
					reconciler.WithExternalConnecter(&connector{kube: kube, log: logging.NewNopLogger(), recorder: events.NewFakeRecorder(1000)}),
					reconciler.WithTimeout(30*time.Second),
					// The deletion follows the create at once: see release_test.go.
					reconciler.WithCreationGracePeriod(0))
				key := types.NamespacedName{Namespace: cr.Namespace, Name: cr.Name}
				settle := func(n int) {
					for i := 0; i < n; i++ {
						_, _ = r.Reconcile(context.Background(), reconcile.Request{NamespacedName: key})
					}
				}
				get := func(obj client.Object, k types.NamespacedName) {
					require.NoError(t, kube.Get(context.Background(), k, obj))
				}
				refuse := func() {
					got, s := &repov1alpha1.Repo{}, &corev1.Secret{}
					get(got, key)
					get(s, types.NamespacedName{Namespace: ownNS, Name: "token"})
					if tc.change != nil {
						tc.change(got, s)
					}
					require.NoError(t, kube.Update(context.Background(), got))
					require.NoError(t, kube.Update(context.Background(), s))
					serverbind.RequireNamed = tc.require
				}

				// The Repo has worked once, so it holds its finalizer and a commit of its own.
				settle(8)
				got := &repov1alpha1.Repo{}
				get(got, key)
				require.NotEmpty(t, got.Finalizers)
				require.Equal(t, metav1.ConditionTrue, got.GetCondition(commonv1.TypeSynced).Status, got.GetCondition(commonv1.TypeSynced).Message)

				refuse()
				requests := fromSrv.Requests() + toSrv.Requests()
				if reported {
					settle(4)
					get(got, key)
					require.Equal(t, blockedR, got.GetCondition(commonv1.TypeReady).Reason)
					require.Equal(t, requests, fromSrv.Requests()+toSrv.Requests(), "a refused resource must not connect")
				}

				require.NoError(t, kube.Delete(context.Background(), got))
				settle(6)
				err := kube.Get(context.Background(), key, &repov1alpha1.Repo{})
				require.True(t, apierrors.IsNotFound(err), "the Repo must be gone: %v", err)
				require.Equal(t, requests, fromSrv.Requests()+toSrv.Requests())
			})
		}
	}
}
