package repo

import (
	"context"
	"fmt"
	"strings"

	"github.com/pkg/errors"

	githttp "github.com/go-git/go-git/v5/plumbing/transport/http"
	commonv1 "github.com/krateo-platformops/provider-runtime/apis/common/v1"
	repov1alpha1 "github.com/krateoplatformops/git-provider/apis/repo/v1alpha1"
	"github.com/krateoplatformops/git-provider/internal/tools/ownns"
	"github.com/krateoplatformops/git-provider/internal/tools/serverbind"

	"github.com/go-git/go-git/v5/plumbing/transport"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

type externalClientOpts struct {
	Insecure                bool
	UnsupportedCapabilities bool
	FromRepoCreds           transport.AuthMethod
	ToRepoCreds             transport.AuthMethod
	FromRepoCookieFile      []byte
	ToRepoCookieFile        []byte
}

// loadExternalClientOpts reads the credentials of both repositories. Every Secret is read from the
// namespace of the Repo only, and only if it may be sent to the server of the repository url it is
// used for; binding collects whether the Secrets name their server. A refusal is a *ownns.Refusal,
// after which nothing is read, or a *serverbind.Refusal, after which the other Secrets are still
// read, for binding only. Either way nothing is connected to.
func loadExternalClientOpts(ctx context.Context, kc client.Client, cr *repov1alpha1.Repo, binding *serverbind.Binding) (*externalClientOpts, error) {
	opts, err := readExternalClientOpts(ctx, kc, cr, binding)
	// A Secret that is not sent to its server is the answer, whatever was read after it.
	if refusal := binding.Err(); refusal != nil {
		if err != nil && !isRefusal(err) {
			binding.Unread()
		}
		return nil, refusal
	}
	return opts, err
}

func readExternalClientOpts(ctx context.Context, kc client.Client, cr *repov1alpha1.Repo, binding *serverbind.Binding) (*externalClientOpts, error) {
	var fromRepoCookie, toRepoCookie []byte
	// Every reference is checked before the first one is read.
	for _, o := range []repov1alpha1.RepoOpts{cr.Spec.FromRepo.RepoOpts, cr.Spec.ToRepo} {
		if err := ownns.CheckSecret(o.SecretRef, cr.GetNamespace()); err != nil {
			return nil, err
		}
		if usesUsername(o.AuthMethod) {
			if err := ownns.CheckSecret(o.UsernameRef, cr.GetNamespace()); err != nil {
				return nil, err
			}
		}
	}
	fromRepoCreds, err := getRepoCredentials(ctx, kc, cr.GetNamespace(), cr.Spec.FromRepo.RepoOpts, cr.Spec.Insecure, binding)
	if err != nil {
		return nil, wrapUnlessRefusal("retrieving .fromRepo credentials", err)
	}
	fromRepoCookie = nil
	if fromRepoCreds == nil {
		fromRepoCookie, err = getRepoCookies(ctx, kc, cr.GetNamespace(), cr.Spec.FromRepo.RepoOpts, cr.Spec.Insecure, binding)
		if err != nil {
			return nil, wrapUnlessRefusal("retrieving .fromRepo cookies", err)
		}
	}

	toRepoCreds, err := getRepoCredentials(ctx, kc, cr.GetNamespace(), cr.Spec.ToRepo, cr.Spec.Insecure, binding)
	if err != nil {
		return nil, wrapUnlessRefusal("retrieving .toRepo credentials", err)
	}
	if toRepoCreds == nil {
		toRepoCookie, err = getRepoCookies(ctx, kc, cr.GetNamespace(), cr.Spec.ToRepo, cr.Spec.Insecure, binding)
		if err != nil {
			return nil, wrapUnlessRefusal("retrieving .toRepo cookies", err)
		}
	}

	return &externalClientOpts{
		Insecure:                cr.Spec.Insecure,
		UnsupportedCapabilities: cr.Spec.UnsupportedCapabilities,
		FromRepoCreds:           fromRepoCreds,
		ToRepoCreds:             toRepoCreds,
		FromRepoCookieFile:      fromRepoCookie,
		ToRepoCookieFile:        toRepoCookie,
	}, nil
}

// usesUsername is whether getRepoCredentials reads the usernameRef for the auth method.
func usesUsername(authMethod string) bool {
	return !strings.EqualFold(authMethod, "bearer") && !strings.EqualFold(authMethod, "cookiefile")
}

// isRefusal reports whether err is a refusal of a reference or of a server, as opposed to a read
// that failed.
func isRefusal(err error) bool {
	var own *ownns.Refusal
	var server *serverbind.Refusal
	return errors.As(err, &own) || errors.As(err, &server)
}

// wrapUnlessRefusal adds context to a failed read. A refusal keeps its own sentence, which says
// what to do and is the same whether or not the Secret exists.
func wrapUnlessRefusal(context string, err error) error {
	if isRefusal(err) {
		return err
	}
	return fmt.Errorf("%s: %w", context, err)
}

// getSecret reads a Secret key of the Repo's namespace, and checks that the Secret may be sent to
// the server of rawURL.
func getSecret(ctx context.Context, k client.Client, own string, ref *commonv1.SecretKeySelector, rawURL string, insecure bool, binding *serverbind.Binding) (string, error) {
	sv, err := ownns.Secret(ctx, k, own, ref)
	if err != nil {
		return "", err
	}
	if binding != nil {
		// A refusal is kept in binding, which loadExternalClientOpts answers with.
		_ = binding.Add(sv.Name, rawURL, insecure, sv.Annotations)
	} else if _, err := serverbind.Check(sv.Name, rawURL, insecure, sv.Annotations); err != nil {
		return "", err
	}
	return sv.Value, nil
}

func getRepoCookies(ctx context.Context, k client.Client, own string, opts repov1alpha1.RepoOpts, insecure bool, binding *serverbind.Binding) ([]byte, error) {
	if opts.SecretRef == nil {
		return nil, nil
	}

	sec, err := getSecret(ctx, k, own, opts.SecretRef, opts.Url, insecure, binding)

	return []byte(sec), err
}

// getRepoCredentials returns the from repo credentials stored in a secret.
func getRepoCredentials(ctx context.Context, k client.Client, own string, opts repov1alpha1.RepoOpts, insecure bool, binding *serverbind.Binding) (transport.AuthMethod, error) {
	if opts.SecretRef == nil {
		return nil, nil
	}

	token, err := getSecret(ctx, k, own, opts.SecretRef, opts.Url, insecure, binding)
	if err != nil {
		return nil, err
	}

	if strings.EqualFold(opts.AuthMethod, "bearer") {
		return &githttp.TokenAuth{
			Token: token,
		}, nil
	}

	if strings.EqualFold(opts.AuthMethod, "cookiefile") {
		return nil, nil
	}

	username := "krateoctl"
	if opts.UsernameRef != nil {
		username, err = getSecret(ctx, k, own, opts.UsernameRef, opts.Url, insecure, binding)
		if err != nil {
			return nil, err
		}
	}

	return &githttp.BasicAuth{
		Username: username,
		Password: token,
	}, nil
}
