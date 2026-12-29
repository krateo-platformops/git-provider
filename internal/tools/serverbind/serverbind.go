// Package serverbind decides whether a Secret may be sent to the server of a repository URL.
//
// A Secret may name the servers it may be sent to, in the annotation AnnotationServerHost: a comma
// separated list of exact hosts, with the port if it is not the default, and no wildcard. A host is
// the server of an https URL; the server of a plain http URL must be written with its scheme,
// http://host:port. Upper case and a trailing dot make no difference. A Secret that has the
// annotation is sent only to a server that is listed, and only to a URL without user information,
// with the certificate check on; one with an empty list is sent nowhere. A Secret without it is sent
// to the server the resource names, and the resource says, in a condition, that the Secret names no server.
package serverbind

import (
	"fmt"
	"net/url"
	"strings"

	commonv1 "github.com/krateo-platformops/provider-runtime/apis/common/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// AnnotationServerHost is the annotation on a Secret that names the servers it may be sent to.
const AnnotationServerHost = "git.krateo.io/server-host"

// RequireNamed is the one switch, set at start from GIT_PROVIDER_REQUIRE_SERVER_HOST: a Secret that names no server is refused when it is true, and
// used as before, with a hint, when it is false.
var RequireNamed = false

// Refusal is a Secret that is not sent to a server. Its text does not depend on the Secret's
// content, and carries no value.
type Refusal struct{ msg string }

func (r *Refusal) Error() string { return r.msg }

// Server is the entry that names the server of rawURL: host, with the port if it is not the
// default, and the scheme http:// in front for a plain http URL. ok is false for a URL that has no
// such server (no host, a scheme other than http and https). User information and the path are
// never part of it.
func Server(rawURL string) (entry string, ok bool) {
	u, err := url.Parse(rawURL)
	if err != nil || u.Hostname() == "" {
		return "", false
	}
	host := Host(u.Hostname())
	if host == "" {
		return "", false
	}
	if strings.Contains(host, ":") {
		host = "[" + host + "]" // an IPv6 address
	}
	port := u.Port()
	switch strings.ToLower(u.Scheme) {
	case "https":
		if port == "" || port == "443" {
			return host, true
		}
		return host + ":" + port, true
	case "http":
		if port == "" || port == "80" {
			return "http://" + host, true
		}
		return "http://" + host + ":" + port, true
	}
	return "", false
}

// Host is a host name as it is compared: in lower case, without the trailing dot.
func Host(name string) string { return strings.TrimSuffix(strings.ToLower(name), ".") }

// listed reports whether entry is one of the entries of the annotation value. An entry is a host,
// with its scheme and port if it has them, and nothing else.
func listed(value, entry string) bool {
	for _, e := range strings.Split(value, ",") {
		e = strings.ToLower(strings.TrimSpace(e))
		scheme, rest := "https://", e
		switch {
		case strings.HasPrefix(e, "http://"):
			scheme, rest = "http://", strings.TrimPrefix(e, "http://")
		case strings.HasPrefix(e, "https://"):
			rest = strings.TrimPrefix(e, "https://")
		}
		if rest == "" || strings.ContainsAny(rest, "*/?#@ ") {
			continue
		}
		// https:// in front of an entry says what a bare host already says.
		prefix, port := "", ":443"
		if scheme == "http://" {
			prefix, port = scheme, ":80"
		}
		rest = strings.TrimSuffix(rest, port)
		// The trailing dot of the host, before the port if there is one.
		if i := strings.LastIndex(rest, ":"); i > strings.LastIndex(rest, "]") {
			rest = strings.TrimSuffix(rest[:i], ".") + rest[i:]
		} else {
			rest = strings.TrimSuffix(rest, ".")
		}
		e = prefix + rest
		if e == entry {
			return true
		}
	}
	return false
}

// Hint is the sentence that says what to add to a Secret that names no server.
func Hint(secretName, rawURL string) string {
	entry, ok := Server(rawURL)
	if !ok {
		entry = "the host of the repository url"
	}
	return fmt.Sprintf("Secret %q doesn't say which server it may be sent to. Add the annotation %s: %q to it.",
		secretName, AnnotationServerHost, entry)
}

// Check decides whether the Secret named secretName, with the given annotations, may be sent to the
// server of rawURL; insecure says that the certificate of that server is not checked. named says
// that the Secret names its servers (the annotation is there); it is false when the Secret names
// none and RequireNamed is off. The error is a *Refusal.
func Check(secretName, rawURL string, insecure bool, annotations map[string]string) (named bool, err error) {
	value, present := annotations[AnnotationServerHost]
	if !present {
		if RequireNamed {
			return false, &Refusal{msg: Hint(secretName, rawURL)}
		}
		return false, nil
	}
	entry, ok := Server(rawURL)
	if ok && listed(value, entry) {
		if u, err := url.Parse(rawURL); err != nil || u.User != nil {
			return true, &Refusal{msg: fmt.Sprintf(
				"Secret %q is not used with a repository url that carries user information, because it has the annotation %s. "+
					"Take the user information out of the url.", secretName, AnnotationServerHost)}
		}
		if insecure {
			return true, &Refusal{msg: fmt.Sprintf(
				"Secret %q is not sent while the certificate of the server is not checked, because it has the annotation %s. "+
					"Set spec.insecure to false.", secretName, AnnotationServerHost)}
		}
		return true, nil
	}
	want := "the server of the repository url"
	if ok {
		want = fmt.Sprintf("%q", entry)
	}
	return true, &Refusal{msg: fmt.Sprintf(
		"Secret %q is not sent to the server of the repository url: its annotation %s doesn't list %s. "+
			"Add %s to the annotation, or use a Secret that names this server.",
		secretName, AnnotationServerHost, want, want)}
}

// ConditionType is the condition that says whether the Secrets a resource uses name their server.
// It never influences Ready or Synced: it is only there to be counted.
const ConditionType commonv1.ConditionType = "CredentialServerNamed"

const (
	// ReasonServerNamed: every Secret in use names its servers, and that is enforced.
	ReasonServerNamed commonv1.ConditionReason = "ServerNamed"
	// ReasonServerNotNamed: a Secret in use names no server. The message says what to add.
	ReasonServerNotNamed commonv1.ConditionReason = "ServerNotNamed"
	// ReasonSecretNotRead: a Secret of a refused resource was not read.
	ReasonSecretNotRead commonv1.ConditionReason = "SecretNotRead"
	// ReasonNoSecretInUse: the resource uses no Secret any more.
	ReasonNoSecretInUse commonv1.ConditionReason = "NoSecretInUse"
)

// Binding collects, for one pass of one resource, the Secrets that were checked.
type Binding struct {
	checked int
	// missing is, per Secret that names no server, the entries to add, in order of first use.
	missing map[string][]string
	order   []string
	// refusal is the first Secret that is not sent to its server.
	refusal error
	// unread says that a Secret of the resource could not be read.
	unread bool
}

// Add checks the Secret against rawURL and remembers whether it names a server. The error is a
// *Refusal; it is also kept for Err, so that a caller can go on with the other Secrets and the
// condition says what all of them are.
func (b *Binding) Add(secretName, rawURL string, insecure bool, annotations map[string]string) error {
	named, err := Check(secretName, rawURL, insecure, annotations)
	if err != nil && b.refusal == nil {
		b.refusal = err
	}
	b.checked++
	if named {
		return err
	}
	if b.missing == nil {
		b.missing = map[string][]string{}
	}
	entry, ok := Server(rawURL)
	if !ok {
		entry = "the host of the repository url"
	}
	if _, seen := b.missing[secretName]; !seen {
		b.order = append(b.order, secretName)
	}
	for _, e := range b.missing[secretName] {
		if e == entry {
			return err
		}
	}
	b.missing[secretName] = append(b.missing[secretName], entry)
	return err
}

// Err is the first refusal of the Secrets added, a *Refusal, or nil.
func (b *Binding) Err() error {
	if b == nil {
		return nil
	}
	return b.refusal
}

// Unread records that a Secret of the resource could not be read, so the condition does not speak
// for all of them.
func (b *Binding) Unread() { b.unread = true }

// conditioned is a resource that carries conditions.
type conditioned interface {
	GetCondition(commonv1.ConditionType) commonv1.Condition
	SetConditions(...commonv1.Condition)
}

// Report writes the condition of a pass of a resource that is not refused. A resource that has the
// condition and uses no Secret says so; one that never had it is not given it.
func (b *Binding) Report(cr conditioned) {
	if cond, ok := b.Condition(); ok {
		cr.SetConditions(cond)
		return
	}
	if cr.GetCondition(ConditionType).Reason == "" {
		return
	}
	cr.SetConditions(commonv1.Condition{
		Type:               ConditionType,
		Status:             metav1.ConditionTrue,
		Reason:             ReasonNoSecretInUse,
		Message:            "the resource uses no Secret",
		LastTransitionTime: metav1.Now(),
	})
}

// NotRead is the condition for a resource that is refused while a Secret of it was not read: what
// the Secrets of an earlier pass said is not about the resource as it is now.
func NotRead() commonv1.Condition {
	return commonv1.Condition{
		Type:               ConditionType,
		Status:             metav1.ConditionUnknown,
		Reason:             ReasonSecretNotRead,
		Message:            "the resource is refused, and not every Secret it names was read",
		LastTransitionTime: metav1.Now(),
	}
}

// Condition is the CredentialServerNamed condition for what was checked. ok is false when no Secret
// was used, so there is nothing to say. With a Secret that was not read it is SecretNotRead, unless
// one that was read already names no server.
func (b *Binding) Condition() (cond commonv1.Condition, ok bool) {
	if b == nil || b.checked == 0 {
		return commonv1.Condition{}, false
	}
	if b.unread && len(b.order) == 0 {
		return NotRead(), true
	}
	cond = commonv1.Condition{Type: ConditionType, LastTransitionTime: metav1.Now()}
	if len(b.order) == 0 {
		cond.Status = metav1.ConditionTrue
		cond.Reason = ReasonServerNamed
		cond.Message = "every Secret in use names the servers it may be sent to"
		return cond, true
	}
	var msgs []string
	for _, name := range b.order {
		msgs = append(msgs, fmt.Sprintf("Secret %q doesn't say which server it may be sent to. Add the annotation %s: %q to it.",
			name, AnnotationServerHost, strings.Join(b.missing[name], ",")))
	}
	cond.Status = metav1.ConditionFalse
	cond.Reason = ReasonServerNotNamed
	cond.Message = strings.Join(msgs, " ")
	return cond, true
}
