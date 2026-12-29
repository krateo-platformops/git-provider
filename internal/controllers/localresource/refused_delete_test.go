package localresource

import (
	"context"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"

	commonv1 "github.com/krateo-platformops/provider-runtime/apis/common/v1"
	localresourcev1alpha1 "github.com/krateoplatformops/git-provider/apis/localresource/v1alpha1"
	"github.com/krateoplatformops/git-provider/internal/clients/git/gittest"
	"github.com/krateoplatformops/git-provider/internal/tools/serverbind"
)

// Every kind of refused credential: the resource connects to nothing, says why, and can be deleted.

type refusal struct {
	spec    func(cr *localresourcev1alpha1.LocalResource)
	secret  func(s *corev1.Secret, srv *gittest.Server)
	url     func(t *testing.T, srv *gittest.Server) string
	require bool
}

func withUserInfo(_ *testing.T, srv *gittest.Server) string {
	return strings.Replace(srv.URL, "://", "://dummy-user:dummy-token@", 1)
}

// annotateServer names the test server in the Secret.
var annotateServer = annotateFor(func(entry string) string { return entry })

var refusals = map[string]refusal{
	"the token Secret of another namespace": {spec: otherNamespaceSecretRef},
	"the username Secret of another namespace": {spec: func(cr *localresourcev1alpha1.LocalResource) {
		cr.Spec.ToRepo.Credentials.AuthMethod = "basic"
		cr.Spec.ToRepo.Credentials.UsernameRef = secretRef("username")
		cr.Spec.ToRepo.Credentials.UsernameRef.Namespace = "team-b"
	}},
	"another server in the annotation": {secret: annotate("git.example.com")},
	"an empty annotation":              {secret: annotate("")},
	"user information in the url":      {secret: annotateServer, url: withUserInfo},
	"the certificate is not checked": {secret: annotateServer, spec: func(cr *localresourcev1alpha1.LocalResource) {
		cr.Spec.Insecure = true
	}},
	"no annotation while it is required": {require: true},
}

func (r refusal) options() lifecycleOptions {
	return lifecycleOptions{mutate: r.spec, secret: r.secret, url: r.url}
}

func TestRefusedCredentialSendsNothingAndIsReleasedOnDeletion(t *testing.T) {
	for name, r := range refusals {
		t.Run(name, func(t *testing.T) {
			defer func(old bool) { serverbind.RequireNamed = old }(serverbind.RequireNamed)
			serverbind.RequireNamed = r.require

			l := newLifecycleWith(t, true, r.options())
			l.settle(6)

			require.Zero(t, l.srv.Requests(), "a refused resource must not connect to the server")
			require.Zero(t, l.footers())
			require.Equal(t, blockedReason, l.cr().GetCondition(commonv1.TypeReady).Reason)
			require.NotContains(t, l.cr().GetCondition(commonv1.TypeReady).Message, "dummy-token")

			l.deleteAndRequireGone()
			require.Zero(t, l.srv.Requests())
		})
	}
}

// A resource that was Available and is refused afterwards, deleted before the refusal was reported.
func TestResourceRefusedLaterIsReleasedOnDeletion(t *testing.T) {
	for name, change := range map[string]func(t *testing.T, l *lifecycle){
		"the annotation names another server": func(t *testing.T, l *lifecycle) {
			s := &corev1.Secret{}
			require.NoError(t, l.kube.Get(context.Background(), types.NamespacedName{Namespace: "team-a", Name: "git-creds"}, s))
			s.Annotations = map[string]string{serverbind.AnnotationServerHost: "git.example.com"}
			require.NoError(t, l.kube.Update(context.Background(), s))
		},
		"the annotation becomes required": func(*testing.T, *lifecycle) { serverbind.RequireNamed = true },
	} {
		t.Run(name, func(t *testing.T) {
			defer func(old bool) { serverbind.RequireNamed = old }(serverbind.RequireNamed)

			l := newLifecycle(t, true)
			l.settle(8)
			require.Equal(t, commonv1.ReasonAvailable, l.cr().GetCondition(commonv1.TypeReady).Reason)

			change(t, l)
			requests := l.srv.Requests()
			l.deleteAndRequireGone()
			require.Equal(t, requests, l.srv.Requests())
		})
	}
}

// Adding the annotation to the Secret clears the refusal, with no change to the resource.
func TestAnnotatingTheSecretClearsTheRefusal(t *testing.T) {
	defer func(old bool) { serverbind.RequireNamed = old }(serverbind.RequireNamed)
	serverbind.RequireNamed = true

	l := newLifecycle(t, false)
	l.settle(4)
	require.Equal(t, blockedReason, l.cr().GetCondition(commonv1.TypeReady).Reason)

	s := &corev1.Secret{}
	require.NoError(t, l.kube.Get(context.Background(), types.NamespacedName{Namespace: "team-a", Name: "git-creds"}, s))
	annotateServer(s, l.srv)
	require.NoError(t, l.kube.Update(context.Background(), s))
	l.settle(8)

	require.Equal(t, 1, l.footers())
	require.Equal(t, commonv1.ReasonAvailable, l.cr().GetCondition(commonv1.TypeReady).Reason)
}
