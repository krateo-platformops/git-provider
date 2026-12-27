package localresource

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	commonv1 "github.com/krateo-platformops/provider-runtime/apis/common/v1"
	localresourcev1alpha1 "github.com/krateoplatformops/git-provider/apis/localresource/v1alpha1"
	"github.com/krateoplatformops/git-provider/internal/tools/serverbind"
)

// The condition CredentialServerNamed is counted before credentials.requireServerHost is turned on,
// so it has to say what the Secret says at the last pass, whether the resource is refused or not.

// setAnnotation changes the annotation of a Secret of the lifecycle; nil removes it.
func (l *lifecycle) setAnnotation(name string, value *string) {
	l.t.Helper()
	s := &corev1.Secret{}
	require.NoError(l.t, l.kube.Get(context.Background(), types.NamespacedName{Namespace: "team-a", Name: name}, s))
	s.Annotations = nil
	if value != nil {
		s.Annotations = map[string]string{serverbind.AnnotationServerHost: *value}
	}
	require.NoError(l.t, l.kube.Update(context.Background(), s))
}

func (l *lifecycle) requireNamedCondition(status metav1.ConditionStatus, reason string) {
	l.t.Helper()
	cond := l.cr().GetCondition(serverbind.ConditionType)
	require.Equal(l.t, status, cond.Status, cond.Message)
	require.EqualValues(l.t, reason, cond.Reason)
}

// A resource that has nothing left to do is still looked at on every pass, and a pass that finds
// nothing new leaves the status as it was.
func TestConditionFollowsTheSecretOfAFinishedResource(t *testing.T) {
	l := newLifecycle(t, false)
	l.settle(8)
	l.requireNamedCondition(metav1.ConditionFalse, "ServerNotNamed")

	entry := serverEntry(t, l)
	l.setAnnotation("git-creds", &entry)
	l.settle(1)
	l.requireNamedCondition(metav1.ConditionTrue, "ServerNamed")

	// The status is compared, not the resourceVersion: the runtime writes the status on every
	// pass, and the fake client counts a write that changes nothing.
	before := l.cr().Status
	time.Sleep(1100 * time.Millisecond) // a condition made anew would carry a later time
	l.settle(3)
	require.Equal(t, before, l.cr().Status, "nothing changed, the status is the same")

	l.setAnnotation("git-creds", nil)
	l.settle(1)
	l.requireNamedCondition(metav1.ConditionFalse, "ServerNotNamed")
}

// The annotation is taken away while it is required.
func TestConditionOfARefusedResourceSaysTheSecretNamesNoServer(t *testing.T) {
	defer func(old bool) { serverbind.RequireNamed = old }(serverbind.RequireNamed)
	serverbind.RequireNamed = true

	l := newLifecycleWith(t, false, lifecycleOptions{secret: annotateServer})
	l.settle(8)
	l.requireNamedCondition(metav1.ConditionTrue, "ServerNamed")

	l.setAnnotation("git-creds", nil)
	l.settle(1)
	require.Equal(t, blockedReason, l.cr().GetCondition(commonv1.TypeReady).Reason)
	l.requireNamedCondition(metav1.ConditionFalse, "ServerNotNamed")
}

// The annotation is added, and names another server.
func TestConditionOfARefusedResourceSaysTheSecretNamesAServer(t *testing.T) {
	l := newLifecycle(t, false)
	l.settle(8)
	l.requireNamedCondition(metav1.ConditionFalse, "ServerNotNamed")

	other := "git.example.com"
	l.setAnnotation("git-creds", &other)
	l.settle(1)
	require.Equal(t, blockedReason, l.cr().GetCondition(commonv1.TypeReady).Reason)
	l.requireNamedCondition(metav1.ConditionTrue, "ServerNamed")
}

// A Secret that could not be read is not spoken for.
func TestConditionOfARefusedResourceWithAnUnreadableSecret(t *testing.T) {
	l := newLifecycleWith(t, false, lifecycleOptions{
		secret: annotate("git.example.com"),
		mutate: func(cr *localresourcev1alpha1.LocalResource) {
			cr.Spec.ToRepo.Credentials.AuthMethod = "basic"
			cr.Spec.ToRepo.Credentials.UsernameRef = secretRef("username")
			cr.Spec.ToRepo.Credentials.UsernameRef.Name = "not-there"
		},
	})

	l.settle(4)

	require.Equal(t, blockedReason, l.cr().GetCondition(commonv1.TypeReady).Reason)
	l.requireNamedCondition(metav1.ConditionUnknown, "SecretNotRead")
}
