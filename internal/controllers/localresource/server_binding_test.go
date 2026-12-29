package localresource

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	commonv1 "github.com/krateo-platformops/provider-runtime/apis/common/v1"
	localresourcev1alpha1 "github.com/krateoplatformops/git-provider/apis/localresource/v1alpha1"
	"github.com/krateoplatformops/git-provider/internal/clients/git/gittest"
	"github.com/krateoplatformops/git-provider/internal/tools/serverbind"
)

// ---- the server a Secret may be sent to ----

func annotate(v string) func(s *corev1.Secret, srv *gittest.Server) {
	return func(s *corev1.Secret, _ *gittest.Server) {
		s.Annotations = map[string]string{serverbind.AnnotationServerHost: v}
	}
}

// annotateFor annotates the Secret with a value made from the entry that names the test server.
func annotateFor(value func(entry string) string) func(s *corev1.Secret, srv *gittest.Server) {
	return func(s *corev1.Secret, srv *gittest.Server) {
		entry, _ := serverbind.Server(srv.URL)
		s.Annotations = map[string]string{serverbind.AnnotationServerHost: value(entry)}
	}
}

// serverEntry is the entry that names the test server.
func serverEntry(t *testing.T, l *lifecycle) string {
	t.Helper()
	e, ok := serverbind.Server(l.srv.URL)
	require.True(t, ok)
	return e
}

// A Secret that names no server is used as before, and the resource says what to add, in a
// condition of its own that does not touch Ready or Synced.
func TestSecretThatNamesNoServerIsUsedAndTheResourceSaysSo(t *testing.T) {
	l := newLifecycle(t, false)
	l.settle(8)

	require.Equal(t, 1, l.footers(), "a Secret that names no server is used")
	cr := l.cr()
	require.Equal(t, commonv1.ReasonAvailable, cr.GetCondition(commonv1.TypeReady).Reason)
	require.Equal(t, metav1.ConditionTrue, cr.GetCondition(commonv1.TypeSynced).Status)
	cond := cr.GetCondition(serverbind.ConditionType)
	require.Equal(t, metav1.ConditionFalse, cond.Status)
	require.EqualValues(t, "ServerNotNamed", cond.Reason)
	require.Equal(t, fmt.Sprintf(`Secret "git-creds" doesn't say which server it may be sent to. Add the annotation git.krateo.io/server-host: %q to it.`, serverEntry(t, l)), cond.Message)

	// The hint is not rewritten on every pass: its time stays.
	before := cond.LastTransitionTime
	l.settle(6)
	require.Equal(t, before, l.cr().GetCondition(serverbind.ConditionType).LastTransitionTime)
}

func TestSecretThatNamesItsServerIsUsedAndEnforced(t *testing.T) {
	// Listed, among others: used, and the condition says it is enforced.
	l := newLifecycleWith(t, false, lifecycleOptions{secret: annotateFor(func(entry string) string { return "gitlab.com, " + entry })})
	l.settle(8)
	require.Equal(t, 1, l.footers())
	cond := l.cr().GetCondition(serverbind.ConditionType)
	require.Equal(t, metav1.ConditionTrue, cond.Status)
	require.EqualValues(t, "ServerNamed", cond.Reason)
	require.Equal(t, commonv1.ReasonAvailable, l.cr().GetCondition(commonv1.TypeReady).Reason)
}

// Every way the annotation can say no: the credential is not read into a connection, and nothing
// reaches the server.
func TestSecretIsNotSentToAServerItDoesNotName(t *testing.T) {
	cases := map[string]func(entry string) string{
		"another server":                   func(string) string { return "git.example.com" },
		"present but empty":                func(string) string { return "" },
		"blanks and commas only":           func(string) string { return " , " },
		"a wildcard":                       func(string) string { return "*" },
		"the host without the scheme":      func(entry string) string { return strings.TrimPrefix(entry, "http://") },
		"an entry that is not only a host": func(entry string) string { return entry + "/org" },
		"the same host, another port":      func(entry string) string { return entry + "0" },
	}
	for name, value := range cases {
		for _, syncEnabled := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/syncEnabled=%v", name, syncEnabled), func(t *testing.T) {
				l := newLifecycleWith(t, syncEnabled, lifecycleOptions{secret: annotateFor(value)})
				seedHead := l.target.Head()

				l.settle(6)

				require.Zero(t, l.srv.Requests(), "no connection may be made")
				require.Zero(t, l.footers())
				require.Equal(t, seedHead, l.target.Head())
				ready := l.cr().GetCondition(commonv1.TypeReady)
				require.Equal(t, blockedReason, ready.Reason)
				require.Contains(t, ready.Message, `Secret "git-creds" is not sent to the server of the repository url`)
				require.Contains(t, ready.Message, serverbind.AnnotationServerHost)
				require.Equal(t, commonv1.ReasonReconcileError, l.cr().GetCondition(commonv1.TypeSynced).Reason)
			})
		}
	}

	// Control: the entry itself is used.
	l := newLifecycleWith(t, false, lifecycleOptions{secret: annotateFor(func(entry string) string { return entry })})
	l.settle(8)
	require.Equal(t, 1, l.footers())
}

// The one switch: when a Secret that names no server is refused, the sentence says what to add.
func TestRequireNamedRefusesASecretThatNamesNoServer(t *testing.T) {
	defer func(old bool) { serverbind.RequireNamed = old }(serverbind.RequireNamed)
	serverbind.RequireNamed = true

	l := newLifecycle(t, false)
	l.settle(6)
	require.Zero(t, l.srv.Requests())
	ready := l.cr().GetCondition(commonv1.TypeReady)
	require.Equal(t, blockedReason, ready.Reason)
	require.Equal(t, fmt.Sprintf(`Secret "git-creds" doesn't say which server it may be sent to. Add the annotation git.krateo.io/server-host: %q to it.`, serverEntry(t, l)), ready.Message)

	// Control: a Secret that names the server is used.
	l = newLifecycleWith(t, false, lifecycleOptions{secret: annotateFor(func(entry string) string { return entry })})
	l.settle(8)
	require.Equal(t, 1, l.footers())
}

// The username Secret is bound to the server as well.
func TestUsernameSecretIsBoundToTheServerToo(t *testing.T) {
	user := func(srv *gittest.Server, value func(entry string) (string, bool)) client.Object {
		s := &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: "git-user", Namespace: "team-a"},
			Data:       map[string][]byte{"username": []byte("dummy-user")},
		}
		entry, _ := serverbind.Server(srv.URL)
		if v, ok := value(entry); ok {
			s.Annotations = map[string]string{serverbind.AnnotationServerHost: v}
		}
		return s
	}
	basic := func(cr *localresourcev1alpha1.LocalResource) {
		cr.Spec.ToRepo.Credentials.AuthMethod = "basic"
		cr.Spec.ToRepo.Credentials.UsernameRef = &commonv1.SecretKeySelector{
			Reference: commonv1.Reference{Name: "git-user", Namespace: "team-a"}, Key: "username"}
	}
	build := func(t *testing.T, value func(entry string) (string, bool)) *lifecycle {
		t.Helper()
		// The username Secret needs the address of the server, which exists only once the lifecycle
		// does: it is added to the cluster afterwards, before the first pass.
		l := newLifecycleWith(t, false, lifecycleOptions{mutate: basic, secret: annotateFor(func(entry string) string { return entry })})
		require.NoError(t, l.kube.Create(context.Background(), user(l.srv, value)))
		return l
	}

	// The token Secret names the server and the username Secret names another: refused.
	l := build(t, func(string) (string, bool) { return "git.example.com", true })
	l.settle(6)
	require.Zero(t, l.srv.Requests())
	require.Contains(t, l.cr().GetCondition(commonv1.TypeReady).Message, `Secret "git-user" is not sent to the server`)

	// Both name it: used.
	l = build(t, func(entry string) (string, bool) { return entry, true })
	l.settle(8)
	require.Equal(t, 1, l.footers())

	// The username Secret names no server: used, and the hint names that Secret only.
	l = build(t, func(string) (string, bool) { return "", false })
	l.settle(8)
	require.Equal(t, 1, l.footers())
	cond := l.cr().GetCondition(serverbind.ConditionType)
	require.Equal(t, metav1.ConditionFalse, cond.Status)
	require.Contains(t, cond.Message, `Secret "git-user"`)
	require.NotContains(t, cond.Message, `Secret "git-creds"`)
}
