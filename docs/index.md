---
type: Component
title: git-provider — index
description: The map of the git-provider docs — a Krateo provider that copies a Git repository (Repo) or content from the cluster (LocalResource) to a Git repository.
resource: oci://ghcr.io/krateo-platformops/charts/git-provider
tags: [krateo, git, templating, credentials]
timestamp: 2026-12-29T00:00:00Z
---

# git-provider

git-provider runs Git operations from a Kubernetes cluster. It has two kinds in the group `git.krateo.io`:

| Kind | What it does |
|------|--------------|
| `Repo` | Clones a repository, fills in templates if asked to, and pushes the result to another repository. |
| `LocalResource` | Writes a manifest, an object of its own namespace or a text to a file in a repository. |

It ships as two charts, `git-provider-crds` (the definitions) and `git-provider` (the controller). Update both in one step.

## Pages

- [Repo](./repo.md): templating, `enableUpdate` and `override`, branches, `.krateoignore`, an example.
- [LocalResource](./local-resource.md): the three sources, templating, file names, `syncEnabled` and `override`, examples.
- [Credentials and references](./credentials.md): where a Secret or a ConfigMap is read from, which ones git-provider may read (`secretAccess`), the servers a Secret may be sent to, redirects, upgrading.
- [llms.txt](./llms.txt): the same list for an assistant.

Installing the charts and the environment variables of the controller are in the [README](../README.md). The fields of both kinds are described in the definitions in [`crds/`](../crds/).
