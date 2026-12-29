package localresource

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"sync"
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

// toRepo.credentials can be edited on an existing LocalResource. These run the real reconciler and
// git client against a real git server.

// sentCredentials is a proxy in front of the git server that records the Authorization header of
// every request.
type sentCredentials struct {
	mu   sync.Mutex
	seen []string
	// wrong is an Authorization header the server answers 401 to.
	wrong string
}

func (s *sentCredentials) url(t *testing.T, srv *gittest.Server) string {
	t.Helper()
	u, err := url.Parse(srv.URL)
	require.NoError(t, err)
	proxy := httputil.NewSingleHostReverseProxy(&url.URL{Scheme: u.Scheme, Host: u.Host})
	front := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		s.seen = append(s.seen, r.Header.Get("Authorization"))
		wrong := s.wrong != "" && r.Header.Get("Authorization") == s.wrong
		s.mu.Unlock()
		if wrong {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		proxy.ServeHTTP(w, r)
	}))
	t.Cleanup(front.Close)
	return front.URL + u.Path
}

// take returns what was sent since the last call.
func (s *sentCredentials) take() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	seen := s.seen
	s.seen = nil
	return seen
}

func requireOnly(t *testing.T, sent []string, want string) {
	t.Helper()
	require.NotEmpty(t, sent, "nothing reached the server")
	for _, got := range sent {
		require.Equal(t, want, got)
	}
}

func otherSecret(annotations map[string]string) *corev1.Secret {
	return &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "other-creds", Namespace: "team-a", Annotations: annotations},
		Data:       map[string][]byte{"token": []byte("another-token")},
	}
}

func (l *lifecycle) edit(change func(c *localresourcev1alpha1.Credentials)) {
	l.t.Helper()
	cr := l.cr()
	change(&cr.Spec.ToRepo.Credentials)
	require.NoError(l.t, l.kube.Update(context.Background(), cr))
}

func useSecret(name, namespace string) func(c *localresourcev1alpha1.Credentials) {
	return func(c *localresourcev1alpha1.Credentials) {
		c.SecretRef.Name, c.SecretRef.Namespace = name, namespace
	}
}

func requireReady(t *testing.T, l *lifecycle) {
	t.Helper()
	cr := l.cr()
	require.Equal(t, commonv1.ReasonAvailable, cr.GetCondition(commonv1.TypeReady).Reason)
	require.Equal(t, metav1.ConditionTrue, cr.GetCondition(commonv1.TypeReady).Status)
	require.Equal(t, commonv1.ReasonReconcileSuccess, cr.GetCondition(commonv1.TypeSynced).Reason)
}

// A Ready resource whose credentials are changed stays Ready, writes nothing, and sends the new
// credential only.
func TestChangedCredentialsOfAReadyResource(t *testing.T) {
	for name, syncEnabled := range map[string]bool{"syncEnabled": true, "one shot": false} {
		t.Run(name, func(t *testing.T) {
			sent := &sentCredentials{}
			l := newLifecycleWith(t, syncEnabled, lifecycleOptions{url: sent.url, extra: []client.Object{otherSecret(nil)}})
			recorded := l.converge()
			requireOnly(t, sent.take(), "Bearer a-token")
			before := l.snapshot()

			l.edit(useSecret("other-creds", "team-a"))
			l.settle(6)

			requireReady(t, l)
			requireOnly(t, sent.take(), "Bearer another-token")
			require.Equal(t, before, l.snapshot())
			require.Equal(t, recorded, l.cr().Status.TargetCommitId)
		})
	}
}

// A refused resource whose reference is corrected becomes Ready. It has committed before, so
// nothing more is written.
func TestCorrectedReferenceOfARefusedResource(t *testing.T) {
	for name, syncEnabled := range map[string]bool{"syncEnabled": true, "one shot": false} {
		t.Run(name, func(t *testing.T) {
			sent := &sentCredentials{}
			l := newLifecycleWith(t, syncEnabled, lifecycleOptions{url: sent.url})
			recorded := l.converge()
			before := l.snapshot()
			sent.take()

			l.edit(useSecret("git-creds", "team-b"))
			reads := l.secretGets.Load()
			l.settle(4)
			require.Equal(t, blockedReason, l.cr().GetCondition(commonv1.TypeReady).Reason)
			require.Empty(t, sent.take(), "a refused resource connects to nothing")
			require.Equal(t, reads, l.secretGets.Load())

			l.edit(useSecret("git-creds", "team-a"))
			l.settle(6)

			requireReady(t, l)
			requireOnly(t, sent.take(), "Bearer a-token")
			require.Equal(t, before, l.snapshot())
			require.Equal(t, recorded, l.cr().Status.TargetCommitId)
		})
	}
}

// A resource refused from the start commits once after the correction.
func TestCorrectedReferenceOfANewResource(t *testing.T) {
	for name, syncEnabled := range map[string]bool{"syncEnabled": true, "one shot": false} {
		t.Run(name, func(t *testing.T) {
			l := newLifecycleWith(t, syncEnabled, lifecycleOptions{mutate: otherNamespaceSecretRef})
			l.settle(4)
			require.Equal(t, blockedReason, l.cr().GetCondition(commonv1.TypeReady).Reason)
			require.Zero(t, l.srv.Requests())

			l.edit(useSecret("git-creds", "team-a"))
			l.settle(8)

			requireReady(t, l)
			require.Equal(t, 1, l.footers())
		})
	}
}

// The server annotation and the namespace rule are applied to the new Secret before anything is
// sent with it.
func TestNewSecretIsCheckedBeforeItIsSent(t *testing.T) {
	cases := map[string]struct {
		secret func() *corev1.Secret
		change func(c *localresourcev1alpha1.Credentials)
	}{
		"a Secret that names another server": {
			secret: func() *corev1.Secret {
				return otherSecret(map[string]string{serverbind.AnnotationServerHost: "git.example.com"})
			},
			change: useSecret("other-creds", "team-a"),
		},
		"a Secret of another namespace": {
			secret: func() *corev1.Secret { return otherSecret(nil) },
			change: useSecret("other-creds", "team-b"),
		},
		"a username Secret that names another server": {
			secret: func() *corev1.Secret {
				s := otherSecret(map[string]string{serverbind.AnnotationServerHost: "git.example.com"})
				s.Data["username"] = []byte("a-user")
				return s
			},
			change: func(c *localresourcev1alpha1.Credentials) {
				c.AuthMethod = "basic"
				c.UsernameRef = secretRef("username")
				c.UsernameRef.Name = "other-creds"
			},
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			sent := &sentCredentials{}
			l := newLifecycleWith(t, true, lifecycleOptions{url: sent.url, extra: []client.Object{tc.secret()}})
			l.converge()
			before := l.snapshot()
			sent.take()

			l.edit(tc.change)
			l.settle(4)

			require.Equal(t, blockedReason, l.cr().GetCondition(commonv1.TypeReady).Reason)
			require.Empty(t, sent.take(), "nothing may be sent")
			require.Equal(t, before, l.snapshot())
		})
	}
}

// A Ready resource given a credential the server does not accept says so and writes nothing; with
// the reference corrected it is Ready again, without a new commit.
func TestWrongCredentialAndCorrection(t *testing.T) {
	for name, syncEnabled := range map[string]bool{"syncEnabled": true, "one shot": false} {
		t.Run(name, func(t *testing.T) {
			sent := &sentCredentials{wrong: "Bearer another-token"}
			l := newLifecycleWith(t, syncEnabled, lifecycleOptions{url: sent.url, extra: []client.Object{otherSecret(nil)}})
			recorded := l.converge()
			before := l.snapshot()

			l.edit(useSecret("other-creds", "team-a"))
			l.settle(4)

			cr := l.cr()
			ready, synced := cr.GetCondition(commonv1.TypeReady), cr.GetCondition(commonv1.TypeSynced)
			t.Logf("wrong credential: Ready=%s/%s %q Synced=%s/%s %q", ready.Status, ready.Reason, ready.Message, synced.Status, synced.Reason, synced.Message)
			require.NotEqual(t, metav1.ConditionTrue, ready.Status)
			require.Equal(t, metav1.ConditionFalse, synced.Status)
			require.Equal(t, before, l.snapshot())

			l.edit(useSecret("git-creds", "team-a"))
			l.settle(6)

			requireReady(t, l)
			require.Equal(t, before, l.snapshot())
			require.Equal(t, recorded, l.cr().Status.TargetCommitId)
		})
	}
}
