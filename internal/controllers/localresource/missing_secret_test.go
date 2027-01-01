package localresource

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	commonv1 "github.com/krateo-platformops/provider-runtime/apis/common/v1"
	"github.com/krateoplatformops/git-provider/internal/clients/git/gittest"
)

// A Secret that is not in the namespace yet: the resource says which one and where, connects to
// nothing, and goes on by itself once the Secret is there.
func TestMissingSecretIsNamedAndTheResourceGoesOnOnceItIsThere(t *testing.T) {
	l := newLifecycleWith(t, true, lifecycleOptions{secret: func(s *corev1.Secret, _ *gittest.Server) { s.Name = "another" }})
	l.settle(4)
	ready, synced := l.cr().GetCondition(commonv1.TypeReady), l.cr().GetCondition(commonv1.TypeSynced)
	require.Equal(t, metav1.ConditionFalse, ready.Status)
	require.Equal(t, commonv1.ReasonUnavailable, ready.Reason)
	require.Contains(t, ready.Message, `Secret "git-creds" doesn't exist in namespace "team-a"`)
	require.Equal(t, commonv1.ReasonReconcileError, synced.Reason)
	require.Zero(t, l.srv.Requests(), "nothing may be connected to")

	require.NoError(t, l.kube.Create(context.Background(), &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "git-creds", Namespace: "team-a"},
		Data:       map[string][]byte{"token": []byte("a-token")},
	}))
	l.converge()
}
