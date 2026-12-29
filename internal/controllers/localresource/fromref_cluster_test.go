//go:build integration
// +build integration

package localresource

import (
	"context"
	"encoding/base64"
	"net/http"
	"strings"
	"sync"
	"testing"

	commonv1 "github.com/krateo-platformops/provider-runtime/apis/common/v1"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"

	localresourcev1alpha1 "github.com/krateoplatformops/git-provider/apis/localresource/v1alpha1"
)

// What a LocalResource's fromRef may name, against a real API server: a Secret is not copied,
// and a refused reference sends no request.

// The values below are dummies. The marker strings are what the tests look for in the repository.
const (
	markerConfigMap   = "dummy-configmap-marker-3f9a"
	markerClusterRole = "dummy-clusterrole-marker-7c21"
	markerSecretOwn   = "dummy-secret-own-marker-51d0"
)

// holds reports whether the repository holds marker, as text or as the base64 a Secret stores it in.
func holds(l *lifecycle, marker string) bool {
	return l.target.Contains(marker) || l.target.Contains(base64.StdEncoding.EncodeToString([]byte(marker)))
}

// requestLog records every request that reaches the API server through the provider's clients.
type requestLog struct {
	mu    sync.Mutex
	paths []string
}

func (l *requestLog) RoundTrip(next http.RoundTripper) http.RoundTripper {
	return roundTripFunc(func(req *http.Request) (*http.Response, error) {
		l.mu.Lock()
		l.paths = append(l.paths, req.Method+" "+req.URL.Path)
		l.mu.Unlock()
		return next.RoundTrip(req)
	})
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func (l *requestLog) all() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]string(nil), l.paths...)
}

// clusterFixture is the kind cluster with the dummy objects, and clients that log their requests.
type clusterFixture struct {
	requests *requestLog
	dynamic  dynamic.Interface
}

func newClusterFixture(t *testing.T) *clusterFixture {
	t.Helper()
	require.NotEmpty(t, kubeconfigFile, "the kind cluster is not up")
	cfg, err := clientcmd.BuildConfigFromFlags("", kubeconfigFile)
	require.NoError(t, err)

	// Objects are made with an unlogged client.
	cs, err := kubernetes.NewForConfig(cfg)
	require.NoError(t, err)
	ctx := context.Background()
	for _, ns := range []string{"team-a"} {
		_, err := cs.CoreV1().Namespaces().Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}}, metav1.CreateOptions{})
		if err != nil && !apierrors.IsAlreadyExists(err) {
			require.NoError(t, err)
		}
	}
	apply := func(err error) {
		if err != nil && !apierrors.IsAlreadyExists(err) {
			require.NoError(t, err)
		}
	}
	_, err = cs.CoreV1().ConfigMaps("team-a").Create(ctx, &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: "plain", Namespace: "team-a"}, Data: map[string]string{"k": markerConfigMap}}, metav1.CreateOptions{})
	apply(err)
	_, err = cs.RbacV1().ClusterRoles().Create(ctx, &rbacv1.ClusterRole{
		ObjectMeta: metav1.ObjectMeta{Name: "dummy-reader", Annotations: map[string]string{"marker": markerClusterRole}}}, metav1.CreateOptions{})
	apply(err)
	_, err = cs.CoreV1().Secrets("team-a").Create(ctx, &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "own", Namespace: "team-a"}, StringData: map[string]string{"k": markerSecretOwn}}, metav1.CreateOptions{})
	apply(err)
	// The provider's own clients, as Setup builds them, with a log in front.
	logged := rest.CopyConfig(cfg)
	log := &requestLog{}
	logged.Wrap(log.RoundTrip)
	dyn, err := dynamic.NewForConfig(logged)
	require.NoError(t, err)
	return &clusterFixture{
		requests: log,
		dynamic:  dyn,
	}
}

func (f *clusterFixture) lifecycle(t *testing.T, ref localresourcev1alpha1.ResourceRef, syncEnabled bool) *lifecycle {
	t.Helper()
	return newLifecycleWith(t, syncEnabled, lifecycleOptions{
		mutate: func(cr *localresourcev1alpha1.LocalResource) {
			cr.Spec.FromResource = localresourcev1alpha1.FromResource{FromRef: &ref, FileName: "copied.yaml"}
		},
		dynamic: f.dynamic,
	})
}

func ref(apiVersion, resource, namespace, name string) localresourcev1alpha1.ResourceRef {
	return localresourcev1alpha1.ResourceRef{ApiVersion: apiVersion, Resource: resource, Namespace: namespace, Name: name}
}

// The reference that is still copied: a ConfigMap in the own namespace. It is the control for
// everything refused below.
func TestFromRefStillCopiesAPlainResource(t *testing.T) {
	f := newClusterFixture(t)
	l := f.lifecycle(t, ref("v1", "configmaps", "team-a", "plain"), false)
	l.settle(8)
	require.Equal(t, 1, l.footers(), "the first sync must commit once")
	require.True(t, holds(l, markerConfigMap), "the referenced content must be in the repository")
	require.Equal(t, commonv1.ReasonAvailable, l.cr().GetCondition(commonv1.TypeReady).Reason)
}

// refusedRefs are the forms that are not copied.
var refusedRefs = map[string]struct {
	ref   localresourcev1alpha1.ResourceRef
	reads string // the object the reference would read, if it were allowed
}{
	"a Secret in the own namespace":            {ref("v1", "secrets", "team-a", "own"), markerSecretOwn},
	"a Secret, singular":                       {ref("v1", "secret", "team-a", "own"), markerSecretOwn},
	"a Secret, capitalised":                    {ref("v1", "Secrets", "team-a", "own"), markerSecretOwn},
	"a Secret, upper case":                     {ref("v1", "SECRETS", "team-a", "own"), markerSecretOwn},
	"a Secret, with another version":           {ref("v2", "secrets", "team-a", "own"), markerSecretOwn},
	"an upper case resource":                   {ref("v1", "ConfigMaps", "team-a", "plain"), markerConfigMap},
	"a blank in the name":                      {ref("v1", "configmaps", "team-a", "plain own"), markerConfigMap},
	"another namespace":                        {ref("v1", "configmaps", "team-b", "plain"), markerConfigMap},
	"an empty namespace for a namespaced kind": {ref("v1", "configmaps", "", "plain"), markerConfigMap},
	"a Namespace, which is not namespaced":     {ref("v1", "namespaces", "", "team-a"), "kubernetes.io/metadata.name"},
	"a ClusterRole, which is not namespaced":   {ref("rbac.authorization.k8s.io/v1", "clusterroles", "", "cluster-admin"), "cluster-admin"},
}

// A refused reference is not copied, nothing is written, Ready says why in a plain sentence, and
// the API server received no request at all.
func TestFromRefRefusedFormsAreNotCopiedAndSendNoRequest(t *testing.T) {
	f := newClusterFixture(t)
	for name, tc := range refusedRefs {
		t.Run(name, func(t *testing.T) {
			for _, syncEnabled := range []bool{false, true} {
				l := f.lifecycle(t, tc.ref, syncEnabled)
				before := len(f.requests.all())
				seedHead := l.target.Head()

				l.settle(6)

				require.Empty(t, f.requests.all()[before:], "a refused reference must send no request at all")
				require.Zero(t, l.footers())
				require.Equal(t, seedHead, l.target.Head(), "nothing may be written")
				require.False(t, holds(l, tc.reads))
				cr := l.cr()
				ready := cr.GetCondition(commonv1.TypeReady)
				require.Equal(t, blockedReason, ready.Reason)
				require.Equal(t, metav1.ConditionFalse, ready.Status)
				require.Empty(t, cr.Status.TargetCommitId)
				require.Equal(t, commonv1.ReasonReconcileError, cr.GetCondition(commonv1.TypeSynced).Reason)
			}
		})
	}
}

// The text of a refusal does not depend on whether the object exists.
func TestFromRefRefusalTextDoesNotDependOnTheObject(t *testing.T) {
	f := newClusterFixture(t)
	message := func(r localresourcev1alpha1.ResourceRef) string {
		l := f.lifecycle(t, r, false)
		l.settle(4)
		return l.cr().GetCondition(commonv1.TypeReady).Message
	}
	existing := message(ref("v1", "secrets", "team-a", "own"))
	missing := message(ref("v1", "secrets", "team-a", "does-not-exist"))
	require.Equal(t, existing, missing)
	require.Contains(t, existing, "A Secret is not copied into a repository.")
	require.Contains(t, existing, "fromYaml or fromString")
}

// A LocalResource made before the refusal, whose reference is now refused, is not read and its
// repository is not touched; the commit it recorded is kept.
func TestFromRefExistingResourceIsBlockedWithoutBeingRead(t *testing.T) {
	f := newClusterFixture(t)
	l := f.lifecycle(t, ref("v1", "configmaps", "team-a", "plain"), true)
	recorded := l.converge()
	before := l.snapshot()
	requests := len(f.requests.all())

	cr := l.cr()
	cr.Spec.FromResource.FromRef = &localresourcev1alpha1.ResourceRef{ApiVersion: "v1", Resource: "secrets", Namespace: "team-a", Name: "own"}
	require.NoError(t, l.kube.Update(context.Background(), cr))
	l.settle(6)

	require.Equal(t, before, l.snapshot())
	require.Len(t, f.requests.all(), requests, "no request may be sent for a refused reference")
	got := l.cr()
	require.Equal(t, recorded, got.Status.TargetCommitId)
	require.Equal(t, blockedReason, got.GetCondition(commonv1.TypeReady).Reason)
	require.False(t, strings.Contains(got.GetCondition(commonv1.TypeReady).Message, markerSecretOwn))

	// Back to a reference that is allowed (the API server does not allow editing fromRef; this
	// is the same resource as a new object would be): it is read and Available again.
	got.Spec.FromResource.FromRef = &localresourcev1alpha1.ResourceRef{ApiVersion: "v1", Resource: "configmaps", Namespace: "team-a", Name: "plain"}
	require.NoError(t, l.kube.Update(context.Background(), got))
	l.settle(6)
	require.Equal(t, commonv1.ReasonAvailable, l.cr().GetCondition(commonv1.TypeReady).Reason)
}
