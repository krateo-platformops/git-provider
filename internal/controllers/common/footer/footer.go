package footer

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	localResourcev1alpha1 "github.com/krateoplatformops/git-provider/apis/localresource/v1alpha1"
	"github.com/krateoplatformops/git-provider/internal/tools/fromref"
	hasher "github.com/krateoplatformops/git-provider/internal/tools/hash"
)

type localResourceCommitFooter struct {
	Namespace string `json:"namespace"`
	Name      string `json:"name"`
	SpecHash  string `json:"specHash"`
}

const localResourceCommitFooterPrefix = "Managed by git-provider LocalResource:"

func CalculateLocalResourceSpecHash(ctx context.Context, cr *localResourcev1alpha1.LocalResource, refs fromref.Getter) (string, error) {
	hash := hasher.NewFNVObjectHash()
	err := hash.SumHash(
		cr.Spec.FromResource,
		cr.Spec.ToRepo.Url,
		cr.Spec.ToRepo.Path,
		cr.Spec.ToRepo.Branch,
		cr.Spec.ToRepo.CloneFromBranch,
		cr.Spec.PlaceholdersToOverride,
	)
	if err != nil {
		return "", fmt.Errorf("unable to compute LocalResource spec hash: %w", err)
	}

	if ref := cr.Spec.FromResource.FromRef; ref != nil {
		// A reference that is not plain names, or is a Secret, is refused before any request.
		if err := fromref.Validate(ref, cr.GetNamespace()); err != nil {
			return "", err
		}
		if refs != nil {
			// include the resource version of the referenced resource in the hash
			u, err := refs.Get(ctx, ref, cr.GetNamespace())
			if err != nil {
				return "", err
			}
			err = hash.SumHash(u.GetResourceVersion())
			if err != nil {
				return "", fmt.Errorf("unable to compute LocalResource spec hash: %w", err)
			}
		}
	}

	return hash.GetHash(), nil
}

func LocalResourceCommitFooter(ctx context.Context, cr *localResourcev1alpha1.LocalResource, refs fromref.Getter) (string, error) {
	hshString, err := CalculateLocalResourceSpecHash(ctx, cr, refs)
	if err != nil {
		return "", fmt.Errorf("unable to compute LocalResource spec hash: %w", err)
	}
	// small struct format for easy parsing
	footerStruct := localResourceCommitFooter{
		Namespace: cr.GetNamespace(),
		Name:      cr.GetName(),
		SpecHash:  hshString,
	}
	b, err := json.Marshal(footerStruct)
	if err != nil {
		return "", fmt.Errorf("unable to marshal LocalResource commit footer: %w", err)
	}
	return fmt.Sprintf("%s %s", localResourceCommitFooterPrefix, string(b)), nil
}

func ParseLocalResourceCommitFooter(footer string) (namespace, name, specHash string, err error) {
	// There could be other text before the footer, so we need to extract the footer part
	footerStart := strings.LastIndex(footer, localResourceCommitFooterPrefix)
	if footerStart == -1 {
		return "", "", "", fmt.Errorf("LocalResource commit footer not found")
	}
	footer = footer[footerStart+len(localResourceCommitFooterPrefix):] // +1 to skip the space
	footer = strings.TrimSpace(footer)
	var footerStruct localResourceCommitFooter
	err = json.Unmarshal([]byte(footer), &footerStruct)
	if err != nil {
		return "", "", "", fmt.Errorf("unable to unmarshal LocalResource commit footer: %w", err)
	}
	ns := footerStruct.Namespace
	nm := footerStruct.Name
	sh := footerStruct.SpecHash
	return ns, nm, sh, nil
}

// A Repo names itself in its commits too. There is no hash of the spec: a Repo reads its footer
// only to know which files are its own.

type repoCommitFooter struct {
	Namespace string `json:"namespace"`
	Name      string `json:"name"`
}

const repoCommitFooterPrefix = "Managed by git-provider Repo:"

func RepoCommitFooter(namespace, name string) (string, error) {
	b, err := json.Marshal(repoCommitFooter{Namespace: namespace, Name: name})
	if err != nil {
		return "", fmt.Errorf("unable to marshal Repo commit footer: %w", err)
	}
	return fmt.Sprintf("%s %s", repoCommitFooterPrefix, b), nil
}

// ParseRepoCommitFooter reads the Repo footer at the end of a commit message. A message that goes
// on after it is not one a Repo wrote, and has none.
func ParseRepoCommitFooter(message string) (namespace, name string, err error) {
	start := strings.LastIndex(message, repoCommitFooterPrefix)
	if start == -1 {
		return "", "", fmt.Errorf("Repo commit footer not found")
	}
	var f repoCommitFooter
	if err := json.Unmarshal([]byte(message[start+len(repoCommitFooterPrefix):]), &f); err != nil {
		return "", "", fmt.Errorf("unable to unmarshal Repo commit footer: %w", err)
	}
	return f.Namespace, f.Name, nil
}
