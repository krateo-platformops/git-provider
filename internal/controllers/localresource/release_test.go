package localresource

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	commonv1 "github.com/krateo-platformops/provider-runtime/apis/common/v1"
)

// A LocalResource can be deleted when its Secret is gone, as happens when a whole namespace is
// deleted, and the deletion connects to nothing.
func TestDeletionDoesNotNeedTheSecret(t *testing.T) {
	for name, noticed := range map[string]bool{"deleted at once": false, "after the missing Secret was reported": true} {
		t.Run(name, func(t *testing.T) {
			l := newLifecycle(t, true)
			l.settle(8)
			require.Equal(t, commonv1.ReasonAvailable, l.cr().GetCondition(commonv1.TypeReady).Reason)

			require.NoError(t, l.kube.Delete(context.Background(), &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: "team-a", Name: "git-creds"}}))
			if noticed {
				l.settle(3)
			}
			requests := l.srv.Requests()
			l.deleteAndRequireGone()
			require.Equal(t, requests, l.srv.Requests())
		})
	}
}
