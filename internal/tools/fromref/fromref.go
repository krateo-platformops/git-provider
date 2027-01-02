// Package fromref reads the resource a LocalResource's spec.fromResource.fromRef names.
//
// A fromRef is made of plain names: an apiVersion such as v1 or apps/v1, a lowercase plural
// resource such as configmaps, a name and a namespace. Validate checks that, and that the resource
// is not a Secret, from the fields alone, and that the namespace is the one of the LocalResource.
// Reader reads the object. Every reader of a fromRef goes through here, so a refused reference
// sends no request.
package fromref

import (
	"context"
	"fmt"
	"regexp"
	"strings"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/validation/path"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/client-go/dynamic"

	localResourcev1alpha1 "github.com/krateoplatformops/git-provider/apis/localresource/v1alpha1"
)

// Refusal is a fromRef this provider does not copy. Its text is fixed per class of reference, and
// never depends on whether the object exists: nothing has been read when it is produced.
type Refusal struct {
	// Reason says what is wrong, Remedy what to do about it.
	Reason, Remedy string
}

func (r *Refusal) Error() string { return r.Reason + " " + r.Remedy }

func refuse(reason, remedy string) error { return &Refusal{Reason: reason, Remedy: remedy} }

const remedyElsewhere = "Reference another resource, or put the content to publish in fromYaml or fromString."

func secretRefusal() error {
	return refuse("A Secret is not copied into a repository.", remedyElsewhere)
}

// plainName is what a name may be made of.
var plainName = regexp.MustCompile(`^[A-Za-z0-9][-A-Za-z0-9._:]*$`)

func plain(field, want string) error {
	return refuse(
		fmt.Sprintf("spec.fromResource.fromRef.%s is not a plain name: %s.", field, want),
		"Change it, then create the LocalResource again: fromRef cannot be edited once set.")
}

// Validate checks the reference from its fields alone, with no request: apiVersion, resource, name
// and namespace are plain names, the namespace is that of the LocalResource (an empty one is
// refused), and the resource is not a Secret. The error is a *Refusal.
func Validate(ref *localResourcev1alpha1.ResourceRef, crNamespace string) error {
	group, version := splitAPIVersion(ref.ApiVersion)
	if group == "" && isSecretName(ref.Resource) {
		return secretRefusal()
	}
	if strings.Count(ref.ApiVersion, "/") > 1 || (strings.Contains(ref.ApiVersion, "/") && group == "") ||
		(group != "" && len(validation.IsDNS1123Subdomain(group)) > 0) || len(validation.IsDNS1035Label(version)) > 0 {
		return plain("apiVersion", "a version such as v1, or a group and a version such as apps/v1")
	}
	if len(validation.IsDNS1035Label(ref.Resource)) > 0 {
		return plain("resource", "the lowercase plural name of a resource, such as configmaps")
	}
	if len(ref.Name) > 253 || !plainName.MatchString(ref.Name) || len(path.IsValidPathSegmentName(ref.Name)) > 0 {
		return plain("name", "letters, digits, '-', '.', '_' and ':', starting with a letter or a digit")
	}
	if ref.Namespace != "" && len(validation.IsDNS1123Label(ref.Namespace)) > 0 {
		return plain("namespace", "a namespace name")
	}
	// The namespace is always that of the LocalResource: an empty one is refused too, so a resource
	// that is not namespaced is not copied.
	if ref.Namespace != crNamespace {
		return namespaceRefusal(crNamespace)
	}
	return nil
}

func namespaceRefusal(crNamespace string) error {
	return refuse(
		fmt.Sprintf("spec.fromResource.fromRef.namespace must be the namespace of this LocalResource (%q).", crNamespace),
		"Set it to that namespace and reference a resource that is in it.")
}

func splitAPIVersion(apiVersion string) (group, version string) {
	if i := strings.Index(apiVersion, "/"); i >= 0 {
		return apiVersion[:i], apiVersion[i+1:]
	}
	return "", apiVersion
}

// isSecretName is true for every spelling of the core Secret resource the API could be asked for.
func isSecretName(resource string) bool {
	switch strings.ToLower(strings.TrimSpace(resource)) {
	case "secret", "secrets":
		return true
	}
	return false
}

// isSecretKind is true for the kind Secret, in any group. Kinds that only contain the word, such as
// SecretStore or ExternalSecret, are not Secrets.
func isSecretKind(kind string) bool { return strings.EqualFold(kind, "Secret") }

// Getter is what the controllers need: a check that sends no request, and the read.
type Getter interface {
	// Check validates the reference. The error is a *Refusal when it is refused.
	Check(ctx context.Context, ref *localResourcev1alpha1.ResourceRef, crNamespace string) error
	// Get checks the reference, reads the object, and refuses it if it is a Secret.
	Get(ctx context.Context, ref *localResourcev1alpha1.ResourceRef, crNamespace string) (*unstructured.Unstructured, error)
}

// Reader is the Getter on a cluster.
type Reader struct {
	Dynamic dynamic.Interface
}

var _ Getter = (*Reader)(nil)

// Check implements Getter.
func (r *Reader) Check(_ context.Context, ref *localResourcev1alpha1.ResourceRef, crNamespace string) error {
	return Validate(ref, crNamespace)
}

// Get implements Getter.
func (r *Reader) Get(ctx context.Context, ref *localResourcev1alpha1.ResourceRef, crNamespace string) (*unstructured.Unstructured, error) {
	if err := Validate(ref, crNamespace); err != nil {
		return nil, err
	}
	gv, version := splitAPIVersion(ref.ApiVersion)
	gvr := schema.GroupVersionResource{Group: gv, Version: version, Resource: ref.Resource}
	u, err := r.Dynamic.Resource(gvr).Namespace(ref.Namespace).Get(ctx, ref.Name, metav1.GetOptions{})
	if apierrors.IsForbidden(err) {
		return nil, fmt.Errorf("git-provider isn't allowed to read %s in namespace %q: an administrator has to give it that right in the values of the git-provider chart, "+
			"with fromRef.resources for the kind (ConfigMaps need no entry) and secretAccess for the namespace: %w",
			gvr.GroupResource(), ref.Namespace, err)
	}
	if err != nil {
		return nil, fmt.Errorf("unable to get referenced resource %s/%s: %w", ref.Namespace, ref.Name, err)
	}
	// A Secret of any group that comes back is not handed on.
	if isSecretKind(u.GetKind()) {
		return nil, secretRefusal()
	}
	// The same for the namespace: an object that is not in it, or is not namespaced, is not handed on.
	if u.GetNamespace() != crNamespace {
		return nil, namespaceRefusal(crNamespace)
	}
	return u, nil
}
