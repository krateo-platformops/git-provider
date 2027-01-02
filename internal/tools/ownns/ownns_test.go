package ownns

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"

	commonv1 "github.com/krateo-platformops/provider-runtime/apis/common/v1"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

const own = "team-a"

func secretRef(namespace, name string) *commonv1.SecretKeySelector {
	return &commonv1.SecretKeySelector{Reference: commonv1.Reference{Namespace: namespace, Name: name}, Key: "token"}
}

func configMapRef(namespace, name string) *commonv1.ConfigMapKeySelector {
	return &commonv1.ConfigMapKeySelector{Reference: commonv1.Reference{Namespace: namespace, Name: name}, Key: "k"}
}

// counted is a client that counts every read, so a test can say that a refusal read nothing.
func counted(t *testing.T, objs ...client.Object) (client.Client, *atomic.Int32) {
	t.Helper()
	var gets atomic.Int32
	c := fake.NewClientBuilder().WithObjects(objs...).WithInterceptorFuncs(interceptor.Funcs{
		Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			gets.Add(1)
			return c.Get(ctx, key, obj, opts...)
		},
	}).Build()
	return c, &gets
}

func TestSecretIsReadFromTheOwnNamespaceOnly(t *testing.T) {
	mine := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "creds", Namespace: own, Annotations: map[string]string{"a": "b"}},
		Data:       map[string][]byte{"token": []byte("dummy-token")},
	}

	// Controls: an empty namespace is the own one, and so is a namespace that equals it.
	for name, ns := range map[string]string{"an empty namespace": "", "the own namespace": own} {
		t.Run(name, func(t *testing.T) {
			kube, gets := counted(t, mine)
			got, err := Secret(context.Background(), kube, own, secretRef(ns, "creds"))
			require.NoError(t, err)
			require.Equal(t, "dummy-token", got.Value)
			require.Equal(t, "creds", got.Name)
			require.Equal(t, "b", got.Annotations["a"])
			require.EqualValues(t, 1, gets.Load())
		})
	}

	// Another namespace is refused, and nothing is read.
	kube, gets := counted(t, mine)
	got, err := Secret(context.Background(), kube, own, secretRef("team-b", "creds"))
	var refusal *Refusal
	require.ErrorAs(t, err, &refusal)
	require.Nil(t, got)
	require.Zero(t, gets.Load(), "a refused reference must not be read")
	require.Contains(t, err.Error(), `Put the Secret into namespace "team-a"`)
}

// A Secret that is missing from the own namespace is an ordinary failed read, not a refusal.
func TestMissingSecretInTheOwnNamespaceIsAFailedRead(t *testing.T) {
	kube, _ := counted(t)
	_, err := Secret(context.Background(), kube, own, secretRef("", "absent"))
	require.Error(t, err)
	var refusal *Refusal
	require.False(t, errors.As(err, &refusal))
	var missing *Missing
	require.ErrorAs(t, err, &missing)
	require.True(t, apierrors.IsNotFound(err))
	require.Contains(t, err.Error(), `Secret "absent" doesn't exist in namespace "team-a"`)

	// A Secret of that name in another namespace makes no difference, and is not mentioned.
	other, _ := counted(t, &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "absent", Namespace: "team-b"}})
	_, otherErr := Secret(context.Background(), other, own, secretRef("", "absent"))
	require.EqualError(t, otherErr, err.Error())
}

// CONTROL: a read that fails for another reason is not a missing Secret.
func TestSecretThatCannotBeReadIsNotMissing(t *testing.T) {
	kube := fake.NewClientBuilder().WithInterceptorFuncs(interceptor.Funcs{
		Get: func(context.Context, client.WithWatch, client.ObjectKey, client.Object, ...client.GetOption) error {
			return errors.New("the API server does not answer")
		},
	}).Build()
	_, err := Secret(context.Background(), kube, own, secretRef("", "creds"))
	require.ErrorContains(t, err, "does not answer")
	var missing *Missing
	require.False(t, errors.As(err, &missing))
}

func TestConfigMapIsReadFromTheOwnNamespaceOnly(t *testing.T) {
	mine := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "values", Namespace: own}, Data: map[string]string{"k": "v"}}

	for name, ns := range map[string]string{"an empty namespace": "", "the own namespace": own} {
		t.Run(name, func(t *testing.T) {
			kube, gets := counted(t, mine)
			v, err := ConfigMapValue(context.Background(), kube, own, configMapRef(ns, "values"))
			require.NoError(t, err)
			require.Equal(t, "v", v)
			require.EqualValues(t, 1, gets.Load())
		})
	}

	kube, gets := counted(t, mine)
	_, err := ConfigMapValue(context.Background(), kube, own, configMapRef("team-b", "values"))
	var refusal *Refusal
	require.ErrorAs(t, err, &refusal)
	require.Zero(t, gets.Load())
	require.Contains(t, err.Error(), `Put the ConfigMap into namespace "team-a"`)

	// Nil selectors are valid for Check: nothing is named.
	require.NoError(t, CheckSecret(nil, own))
	require.NoError(t, CheckConfigMap(nil, own))
}

// A read that the rights do not cover says who can change that, for both kinds, and is neither a
// missing object nor a refusal of the reference.
func TestReadThatIsNotAllowedSaysSo(t *testing.T) {
	kube := fake.NewClientBuilder().WithInterceptorFuncs(interceptor.Funcs{
		Get: func(_ context.Context, _ client.WithWatch, key client.ObjectKey, _ client.Object, _ ...client.GetOption) error {
			return apierrors.NewForbidden(schema.GroupResource{Resource: "things"}, key.Name, errors.New("no rule"))
		},
	}).Build()
	_, secretErr := Secret(context.Background(), kube, "team-a", secretRef("", "x"))
	_, cmErr := ConfigMapValue(context.Background(), kube, "team-a", configMapRef("", "x"))
	for kind, err := range map[string]error{"Secret": secretErr, "ConfigMap": cmErr} {
		var denied *NotAllowed
		if !errors.As(err, &denied) || Waits(err) == nil {
			t.Fatalf("%s: %v is not a *NotAllowed that waits", kind, err)
		}
		want := "git-provider isn't allowed to read the " + kind + ` "x" in namespace "team-a". An administrator has to give it that right.`
		if err.Error() != want || !apierrors.IsForbidden(err) {
			t.Fatalf("%s: got %q, want %q", kind, err, want)
		}
	}
	if Waits(errors.New("another error")) != nil {
		t.Fatal("another error does not wait")
	}
}
