package localresource

import (
	"context"
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	commonv1 "github.com/krateo-platformops/provider-runtime/apis/common/v1"
	localresourcev1alpha1 "github.com/krateoplatformops/git-provider/apis/localresource/v1alpha1"
)

// What a LocalResource may use as a credential: a Secret of its own namespace. These run the real
// reconciler and git client against a real git server.

func otherNamespaceSecretRef(cr *localresourcev1alpha1.LocalResource) {
	cr.Spec.ToRepo.Credentials.SecretRef.Namespace = "team-b"
}

// A reference to a Secret of another namespace is refused before anything is read or connected to,
// and the resource says so in one sentence.
func TestSecretOfAnotherNamespaceIsRefused(t *testing.T) {
	cases := map[string]func(cr *localresourcev1alpha1.LocalResource){
		"the token": otherNamespaceSecretRef,
		"the username": func(cr *localresourcev1alpha1.LocalResource) {
			cr.Spec.ToRepo.Credentials.AuthMethod = "basic"
			cr.Spec.ToRepo.Credentials.UsernameRef = secretRef("username")
			cr.Spec.ToRepo.Credentials.UsernameRef.Namespace = "team-b"
		},
	}
	for name, mutate := range cases {
		for _, syncEnabled := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/syncEnabled=%v", name, syncEnabled), func(t *testing.T) {
				l := newLifecycleWith(t, syncEnabled, lifecycleOptions{mutate: mutate})
				seedHead := l.target.Head()

				l.settle(6)

				require.Zero(t, l.srv.Requests(), "a refused reference must not connect to the server")
				require.Zero(t, l.secretGets.Load(), "a refused reference must not be read")
				require.Zero(t, l.footers())
				require.Equal(t, seedHead, l.target.Head())
				cr := l.cr()
				ready := cr.GetCondition(commonv1.TypeReady)
				require.Equal(t, blockedReason, ready.Reason)
				require.Equal(t, metav1.ConditionFalse, ready.Status)
				require.Equal(t, `Secret "git-creds" can't be used from namespace "team-a": it doesn't exist there, or it is in another namespace. `+
					`Put the Secret into namespace "team-a" and name that namespace in the reference.`, ready.Message)
				require.Equal(t, commonv1.ReasonReconcileError, cr.GetCondition(commonv1.TypeSynced).Reason)
			})
		}
	}
}

// Controls: the namespace of the reference may be empty, and then it is the own one.
func TestSecretWithoutANamespaceIsTheOwnOne(t *testing.T) {
	l := newLifecycleWith(t, false, lifecycleOptions{mutate: func(cr *localresourcev1alpha1.LocalResource) {
		cr.Spec.ToRepo.Credentials.SecretRef.Namespace = ""
	}})
	l.settle(8)
	require.Equal(t, 1, l.footers())
	require.Equal(t, commonv1.ReasonAvailable, l.cr().GetCondition(commonv1.TypeReady).Reason)
	require.Positive(t, l.secretGets.Load())
}

// A deletion never waits on a refusal.
func TestDeletingARefusedResourceIsReleased(t *testing.T) {
	l := newLifecycleWith(t, false, lifecycleOptions{mutate: otherNamespaceSecretRef})
	l.settle(4)
	require.Equal(t, blockedReason, l.cr().GetCondition(commonv1.TypeReady).Reason)

	require.NoError(t, l.kube.Delete(context.Background(), l.cr()))
	l.settle(6)

	err := l.kube.Get(context.Background(), l.req.NamespacedName, &localresourcev1alpha1.LocalResource{})
	require.True(t, apierrors.IsNotFound(err), "the resource must be gone: %v", err)
	require.Zero(t, l.srv.Requests())
}
