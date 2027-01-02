// Package ownns reads the Secrets and ConfigMaps a resource names, from the resource's own
// namespace only.
//
// A reference carries a namespace. It is valid when it is equal to the namespace of the resource
// that holds it (an empty value counts as that one), and refused otherwise, before anything is read: the
// refusal says the same whether or not the object exists. Every read of a Secret or a ConfigMap
// named by a resource goes through here.
package ownns

import (
	"context"
	"errors"
	"fmt"

	commonv1 "github.com/krateo-platformops/provider-runtime/apis/common/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// Refusal is a reference that is not read. Its text is fixed per kind of object, and never depends
// on whether the object exists: nothing has been read when it is produced.
type Refusal struct{ msg string }

func (r *Refusal) Error() string { return r.msg }

func refusal(kind, name, own string) error {
	return &Refusal{msg: fmt.Sprintf(
		"%s %q can't be used from namespace %q: it doesn't exist there, or it is in another namespace. "+
			"Put the %s into namespace %q and name that namespace in the reference.",
		kind, name, own, kind, own)}
}

// Missing is a Secret that does not exist in the own namespace. Only that namespace was looked at,
// so the text says nothing about any other one.
type Missing struct {
	msg string
	err error
}

func (m *Missing) Error() string { return m.msg }

func (m *Missing) Unwrap() error { return m.err }

func missingSecret(name, own string, err error) error {
	return &Missing{err: err, msg: fmt.Sprintf(
		"Secret %q doesn't exist in namespace %q, and only Secrets of that namespace are used. "+
			"Create it there, or name another one in the reference.", name, own)}
}

// NotAllowed is a read that the rights of git-provider do not cover. The API server answers it
// without looking for the object, so the text says nothing about whether the object exists.
type NotAllowed struct {
	msg string
	err error
}

func (n *NotAllowed) Error() string { return n.msg }

func (n *NotAllowed) Unwrap() error { return n.err }

func notAllowed(kind, name, own string, err error) error {
	return &NotAllowed{err: err, msg: fmt.Sprintf(
		"git-provider isn't allowed to read the %s %q in namespace %q. An administrator has to give it that right.",
		kind, name, own)}
}

// Waits returns the error in err that somebody else clears, without a change of the resource: a
// *Missing or a *NotAllowed. It is nil for any other error.
func Waits(err error) error {
	var missing *Missing
	if errors.As(err, &missing) {
		return missing
	}
	var denied *NotAllowed
	if errors.As(err, &denied) {
		return denied
	}
	return nil
}

// Check validates the namespace of a reference to a Secret or a ConfigMap, without reading it. The
// error is a *Refusal.
func Check(kind, name, namespace, own string) error {
	if namespace == "" || namespace == own {
		return nil
	}
	return refusal(kind, name, own)
}

// CheckSecret and CheckConfigMap are Check for a selector; a nil selector is valid.
func CheckSecret(ref *commonv1.SecretKeySelector, own string) error {
	if ref == nil {
		return nil
	}
	return Check("Secret", ref.Name, ref.Namespace, own)
}

func CheckConfigMap(ref *commonv1.ConfigMapKeySelector, own string) error {
	if ref == nil {
		return nil
	}
	return Check("ConfigMap", ref.Name, ref.Namespace, own)
}

// SecretValue is a key of a Secret, with what the same read says about the Secret.
type SecretValue struct {
	Value       string
	Name        string
	Annotations map[string]string
}

// Secret reads the key ref names from the Secret of the same name in the own namespace. The
// namespace is checked first: a refused reference is not read. A Secret that is not there is a *Missing.
func Secret(ctx context.Context, kube client.Reader, own string, ref *commonv1.SecretKeySelector) (*SecretValue, error) {
	if ref == nil {
		return nil, fmt.Errorf("no credentials secret referenced")
	}
	if err := CheckSecret(ref, own); err != nil {
		return nil, err
	}
	s := &corev1.Secret{}
	err := kube.Get(ctx, types.NamespacedName{Namespace: own, Name: ref.Name}, s)
	if apierrors.IsNotFound(err) {
		return nil, missingSecret(ref.Name, own, err)
	}
	if apierrors.IsForbidden(err) {
		return nil, notAllowed("Secret", ref.Name, own, err)
	}
	if err != nil {
		return nil, fmt.Errorf("cannot get %s secret: %w", ref.Name, err)
	}
	return &SecretValue{Value: string(s.Data[ref.Key]), Name: s.Name, Annotations: s.Annotations}, nil
}

// ConfigMapValue reads the key ref names from the ConfigMap of the same name in the own namespace.
func ConfigMapValue(ctx context.Context, kube client.Reader, own string, ref *commonv1.ConfigMapKeySelector) (string, error) {
	if ref == nil {
		return "", fmt.Errorf("no configmap referenced")
	}
	if err := CheckConfigMap(ref, own); err != nil {
		return "", err
	}
	cm := &corev1.ConfigMap{}
	err := kube.Get(ctx, types.NamespacedName{Namespace: own, Name: ref.Name}, cm)
	if apierrors.IsForbidden(err) {
		return "", notAllowed("ConfigMap", ref.Name, own, err)
	}
	if err != nil {
		return "", fmt.Errorf("cannot get %s configmap: %w", ref.Name, err)
	}
	return string(cm.Data[ref.Key]), nil
}
