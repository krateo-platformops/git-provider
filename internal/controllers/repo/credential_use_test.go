package repo

import (
	"context"
	"sync/atomic"
	"testing"

	commonv1 "github.com/krateo-platformops/provider-runtime/apis/common/v1"
	"github.com/krateo-platformops/provider-runtime/pkg/logging"
	"github.com/krateo-platformops/provider-runtime/pkg/reconciler"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	repov1alpha1 "github.com/krateoplatformops/git-provider/apis/repo/v1alpha1"
	"github.com/krateoplatformops/git-provider/internal/controllers/common/refused"
)

// What a Repo may use as a credential: Secrets and ConfigMaps of its own namespace.

const (
	ownNS    = "team-a"
	fromURL  = "https://github.com/org/source.git"
	toURL    = "https://git.example.com:8443/org/target.git"
	blockedR = commonv1.ConditionReason("BlockedUntilSpecChange")
)

func sel(namespace, name, key string) *commonv1.SecretKeySelector {
	return &commonv1.SecretKeySelector{Reference: commonv1.Reference{Namespace: namespace, Name: name}, Key: key}
}

func secret(name string, annotations map[string]string) *corev1.Secret {
	return &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ownNS, Annotations: annotations},
		Data:       map[string][]byte{"token": []byte("dummy-token"), "username": []byte("dummy-user")},
	}
}

func repoWith(from, to *commonv1.SecretKeySelector) *repov1alpha1.Repo {
	return &repov1alpha1.Repo{
		ObjectMeta: metav1.ObjectMeta{Name: "r", Namespace: ownNS},
		Spec: repov1alpha1.RepoSpec{
			FromRepo: repov1alpha1.FromRepoOpts{RepoOpts: repov1alpha1.RepoOpts{Url: fromURL, Branch: "main", AuthMethod: "bearer", SecretRef: from}},
			ToRepo:   repov1alpha1.RepoOpts{Url: toURL, Branch: "main", AuthMethod: "generic", SecretRef: to},
		},
	}
}

func counting(objs ...client.Object) (client.Client, *atomic.Int32) {
	var gets atomic.Int32
	return fake.NewClientBuilder().WithObjects(objs...).WithInterceptorFuncs(interceptor.Funcs{
		Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, o ...client.GetOption) error {
			gets.Add(1)
			return c.Get(ctx, key, obj, o...)
		},
	}).Build(), &gets
}

// observeRefused runs Connect for cr and, if the answer is a refusal, Observe of that client.
func observeRefused(t *testing.T, kube client.Client, cr *repov1alpha1.Repo) (reconciler.ExternalObservation, error) {
	t.Helper()
	c := &connector{kube: kube, log: logging.NewNopLogger()}
	ext, err := c.Connect(context.Background(), cr)
	require.NoError(t, err)
	rc, ok := ext.(*refused.Client)
	require.True(t, ok, "Connect must answer with the client that reports the refusal")
	return rc.Observe(context.Background(), cr)
}

func TestSecretOfAnotherNamespaceIsRefusedForEitherRepository(t *testing.T) {
	cases := map[string]func(cr *repov1alpha1.Repo){
		"the fromRepo token": func(cr *repov1alpha1.Repo) { cr.Spec.FromRepo.SecretRef.Namespace = "team-b" },
		"the toRepo token":   func(cr *repov1alpha1.Repo) { cr.Spec.ToRepo.SecretRef.Namespace = "team-b" },
		"the toRepo username": func(cr *repov1alpha1.Repo) {
			cr.Spec.ToRepo.UsernameRef = sel("team-b", "to", "username")
		},
		"the fromRepo username": func(cr *repov1alpha1.Repo) {
			cr.Spec.FromRepo.AuthMethod = "generic"
			cr.Spec.FromRepo.UsernameRef = sel("team-b", "from", "username")
		},
		"a cookie file": func(cr *repov1alpha1.Repo) {
			cr.Spec.ToRepo.AuthMethod = "cookiefile"
			cr.Spec.ToRepo.SecretRef.Namespace = "team-b"
		},
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			kube, gets := counting(secret("from", nil), secret("to", nil))
			cr := repoWith(sel("", "from", "token"), sel("", "to", "token"))
			mutate(cr)

			obs, err := observeRefused(t, kube, cr)

			require.Error(t, err)
			require.True(t, reconciler.IsReadyAssessed(err))
			require.Equal(t, reconciler.ExternalObservation{}, obs)
			require.Zero(t, gets.Load(), "a refused reference must not be read")
			ready := cr.GetCondition(commonv1.TypeReady)
			require.Equal(t, blockedR, ready.Reason)
			require.Equal(t, metav1.ConditionFalse, ready.Status)
			require.Contains(t, ready.Message, `can't be used from namespace "team-a"`)
			require.Contains(t, ready.Message, `Put the Secret into namespace "team-a"`)
			require.Equal(t, commonv1.ReasonReconcileError, cr.GetCondition(commonv1.TypeSynced).Reason)
		})
	}
}

// Controls: an empty namespace and the own one are read.
func TestSecretsOfTheOwnNamespaceAreRead(t *testing.T) {
	kube, gets := counting(secret("from", nil), secret("to", nil))
	for _, ns := range []string{"", ownNS} {
		gets.Store(0)
		cr := repoWith(sel(ns, "from", "token"), sel(ns, "to", "token"))
		opts, err := loadExternalClientOpts(context.Background(), kube, cr, nil)
		require.NoError(t, err)
		require.NotNil(t, opts.FromRepoCreds)
		require.NotNil(t, opts.ToRepoCreds)
		require.EqualValues(t, 2, gets.Load())
	}
}

// A deletion never waits on a refusal.
func TestDeletingARefusedRepoIsReleased(t *testing.T) {
	kube, _ := counting()
	cr := repoWith(sel("team-b", "from", "token"), nil)
	now := metav1.Now()
	cr.DeletionTimestamp = &now

	obs, err := observeRefused(t, kube, cr)

	require.NoError(t, err)
	require.Equal(t, reconciler.ExternalObservation{ResourceExists: false, ResourceUpToDate: true}, obs)
	require.Equal(t, commonv1.ReasonDeleting, cr.GetCondition(commonv1.TypeReady).Reason)
}

func TestConfigMapOfAnotherNamespaceIsRefusedBeforeItIsRead(t *testing.T) {
	kube, gets := counting()
	e := &external{kube: kube, log: logging.NewNopLogger(), cfg: &externalClientOpts{}}
	cr := repoWith(nil, nil)
	cr.Spec.ConfigMapKeyRef = &commonv1.ConfigMapKeySelector{Reference: commonv1.Reference{Namespace: "team-b", Name: "values"}, Key: "k"}

	obs, err := e.Observe(context.Background(), cr)

	require.Error(t, err)
	require.True(t, reconciler.IsReadyAssessed(err))
	require.Equal(t, reconciler.ExternalObservation{}, obs)
	require.Zero(t, gets.Load())
	ready := cr.GetCondition(commonv1.TypeReady)
	require.Equal(t, blockedR, ready.Reason)
	require.Contains(t, ready.Message, `Put the ConfigMap into namespace "team-a"`)

	// The read itself refuses too, whatever called it.
	_, err = e.loadValuesFromConfigMap(context.Background(), ownNS, cr.Spec.ConfigMapKeyRef)
	require.Error(t, err)
	require.Zero(t, gets.Load())
}
