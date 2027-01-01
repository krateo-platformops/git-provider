# Repo

The `Repo` Custom Resource (CR) manages Git-to-Git operations. It clones a source repository, optionally applies templates to its contents, and pushes the result to a destination repository.

## Overview

`Repo` is designed for scenarios where you need to copy an entire repository (or a specific path within it) to another location. 

**Why use it?** 
A common use case is **project bootstrapping**. You might have a "golden path" or "skeleton" repository containing standard boilerplate code, CI/CD pipelines, and configuration files. When a developer requests a new project, you can use the `Repo` CR to clone this skeleton, inject project-specific values (like project name, ports, or namespaces) via templating, and push the customized result to a brand new Git repository for the developer to use.

## Templating

> **Engines.** `krateo.io/templating-engine` accepts `gotemplate`, `mustache` and `none`. Absent keeps the historical default, **mustache**. `none` is now honoured — it previously fell through and silently got mustache — and an unrecognised value is now rejected rather than silently switching engine.
>
> **`mustache` is legacy.** It also uses `{{ }}`, so it collides with Helm exactly as Go templates did; `AllowMissingVariables` defaults to true, so a key it cannot resolve renders as **empty with no error**; and it cannot be scanned, so `status.templatingErrors` carries no per-problem detail for it. Prefer `gotemplate`.
>
> **Delimiters.** Under `gotemplate`, placeholders use `{% %}`, not `{{ }}`, so they do not collide with Helm syntax in the files being copied. Override with `krateo.io/templating-delims: "left,right"`. See [local-resource.md](local-resource.md#delimiters) for the reasoning.
>
> **Failures.** `status.templatingErrors` lists every file that could not be rendered, with the renderer's message. A failed sync commits nothing.


The `git-provider` supports two templating engines to customize files copied from the source repository: **Mustache** (default) and **Go Templates**.

### Providing Values
Templating values are provided via a referenced `ConfigMap` defined in `spec.configMapKeyRef`. The referenced key in the `ConfigMap` must contain a valid JSON string representing the key-value pairs for the templates.

```yaml
spec:
  configMapKeyRef:
    name: my-template-values
    namespace: default
    key: values # This key in the ConfigMap contains the JSON string
```

### Mustache (Default)
By default, the provider uses the [Mustache](https://mustache.github.io) templating engine with `{{ }}` delimiters. 

> [!TIP]
> If you are templating files where `{{ }}` conflicts with the file's native syntax (e.g., Helm charts or GitHub Actions), you can specify custom delimiters in the **first line** of the file you want to template.
> 
> For example, to change the delimiters to `<% %>`, add this as the first line:
> ```text
> {{=<% %>=}}
> ```
> Then use `<% myValue %>` in the rest of the file. [See custom delimiter reference](https://github.com/janl/mustache.js/?tab=readme-ov-file#setting-in-templates).

### Go Templates
If you prefer [Go templates](https://pkg.go.dev/text/template), you can enable it by adding a specific annotation to your `Repo` CR:

```yaml
apiVersion: git.krateo.io/v1alpha1
kind: Repo
metadata:
  name: test-repo
  annotations:
    krateo.io/templating-engine: "gotemplate"
```

> [!NOTE]
> The Go template engine includes the [Sprig function library](http://masterminds.github.io/sprig/), providing a wide variety of template functions (e.g., string manipulation, math, default values).

### File Name Templating
Placeholders in the names of files and folders are filled in by the same engine and with the same delimiters as the content:

| Engine | Name in the source |
| :--- | :--- |
| `mustache` (default) | `{{ your-prop }}.yaml` |
| `gotemplate` | `{% .your_prop %}.yaml`, or the delimiters set in `krateo.io/templating-delims` |

With `mustache`, a name always uses `{{ }}`: delimiters changed in the first line of a file apply to its content only. With `gotemplate`, a name in `{{ }}` is copied as it is.

## Synchronization & Overrides

The behavior of how the `Repo` CR interacts with the destination repository over time is controlled by two key flags: `enableUpdate` and `override`.

### `enableUpdate`
*   **`false` (Default):** The provider performs a "one-shot" execution. It clones the source, templates it, and pushes it to the destination once. Subsequent commits to the source repository will **not** trigger a new push to the destination.
*   **`true`:** The provider continuously monitors the source repository. When newer commits are retrieved from the `fromRepo`, the provider performs updates on the repository specified in `toRepo`, re-applying templates and pushing the changes.

**When the pushed commit is gone from the target.** If the target repository is recreated or its branch history is rewritten, the commit this `Repo` recorded in `status.targetCommitId` no longer exists there.
*   With `enableUpdate: true` the provider pushes again. Until it has, `Ready` is `False` with reason `Unavailable` (the provider expects to clear it itself). A branch that was deleted is created again, also after a merged pull request. When there is nothing to commit on it, because `cloneFromBranch` already holds the files, it is created at the head of `cloneFromBranch`, and that commit is recorded.
*   With `enableUpdate: false` the provider does not push, because that is a decision for a person. `Ready` is `False` with reason `BlockedUntilSpecChange` and `Synced` is `False` with reason `ReconcileError`; both messages say what happened and the two ways out: set `enableUpdate: true`, or recreate the resource to pin the current history. Nothing but a change to the `Repo`'s own spec clears it, so tools that wait for `Ready` can treat this reason as a failure instead of waiting.

### `override`
*   **`false` (Default - Additive):** The provider adds the files that are not in the destination. With `enableUpdate: true`, an update also replaces the files that this `Repo` wrote itself. It leaves other pre-existing files untouched: see [below](#what-an-update-replaces-with-override-false).
*   **`true` (Destructive):** The provider will override the existing files in the destination repository with the files from the source repository. 

> [!WARNING]  
> Avoid using `override: true` if both `fromRepo.path` and `toRepo.path` are `/` (the root). This will override service files and folders like `.github`, `.gitignore`, etc., in the destination repository! (`.git` is kept by git for itself: it is never copied, and a file or folder with that name is an error.)

### Behavior Matrix

| `enableUpdate` | `override` | Behavior |
| :--- | :--- | :--- |
| `false` | `false` | **One-shot Add:** Copies and templates files once. Leaves other files in the destination directory intact. |
| `false` | `true` | **One-shot Replace:** Copies and templates files once, replacing files that have the same name. No file is deleted. |
| `true` | `false` | **Continuous Sync Add/Update:** Re-syncs whenever the source repo gets new commits, adding new files and replacing the files that hold what this resource wrote. Leaves other files in the destination directory intact. |
| `true` | `true` | **Continuous Sync Replace:** Re-syncs whenever the source repo gets new commits, replacing files that have the same name. No file is deleted, also not one removed from the source. |

### File modes

A repository records one thing about the mode of a file: whether it is executable (`100755`) or not (`100644`). A file that a `Repo` adds has the mode of the source file, also when its name or content is templated. Symbolic links of the source are not copied.

*   With `override: true`, a file that is written gets the mode of the source file, also when only the mode differs. A mode that was set by hand in the destination is replaced.
*   With `override: false`, the mode of a file that is there changes only when an update replaces the file, as described [below](#what-an-update-replaces-with-override-false).

**Files written by older versions.** Earlier versions added every file as not executable. Such a file is corrected at the next update, which takes `enableUpdate: true` and a new commit of the source: upgrading alone changes nothing. With `override: false` it is corrected when it is this `Repo`'s own; otherwise it is kept and named in `status.keptFiles`, as files committed by 0.19.0 and earlier are. With `enableUpdate: false` nothing is written again.

### What an update replaces with `override: false`

With `enableUpdate: true` and `override: false`, an update looks at every file of the source, after templating:

*   A file that is not in the destination is added.
*   A file that differs in content or in [mode](#file-modes) is replaced when it holds what this `Repo` wrote: a commit of this `Repo` put that content and that mode there.
*   Any other file that differs is **kept** as it is: someone changed its content or its mode, another resource or a person wrote it, or the history of the branch was rewritten. The same goes for a file whose place, or the place of its folder, is taken by something else, such as a link. The other files are still updated.

No file is deleted, and files that are not in the source are not touched.

`status.keptFiles` says which files the last update kept: `count` is their number, `files` the paths of the first 20 by name. The paths are shown with their placeholders filled in, so put no confidential value in a file name. The field is not there when no file was kept. `Ready` is not affected, and `status.originCommitId` moves on.

```yaml
status:
  keptFiles:
    count: 1
    files:
      - deploy/values.yaml
```

To have a kept file written, remove or rename it in the destination, or set `spec.override` to `true`, which replaces every file of the source that differs. Either takes effect with the next commit of the source.

**How a file is recognised.** Every commit of a `Repo` ends with a line that names it: `Managed by git-provider Repo: {"namespace":"...","name":"..."}`. An update reads these lines in the history of the branch. A squash merge whose message ends with that line counts as a commit of the `Repo`, and so does a commit of the `Repo` that someone amends: their change is then replaced by the next update. The line does not name the cluster: two `Repo` objects with the same namespace and name on two clusters count as one, so give them different names, files or branches.

**Files written by older versions.** Commits of 0.19.0 and earlier have no such line and do not say which `Repo` made them. Their files count as not written by this `Repo`: they are kept, and named in the status, once they differ from the source. This includes files with a placeholder in their name, which older versions replaced on each update. Set `override: true` to have them replaced. Each file that is written that way holds the line in its history and is recognised from then on, also with `override: false`; a file that did not differ was not written, and is not.

**A link in the path.** When `toRepo.path` goes through a symbolic link on the branch, new files are added, and a file that is already there counts as not written by this `Repo`.

**The first sync** with `override: false` leaves files that are already there as they are, except one whose source has a placeholder in its name: that one is replaced. It names no file in the status. Files that still differ at the next update are named then.

## Advanced Configuration

`secretRef`, `usernameRef` and `configMapKeyRef` are read only from the namespace of the `Repo`, and a Secret may name the server it may be sent to. See [credentials.md](credentials.md).

The `Repo` CR provides several advanced flags to handle complex Git environments.

### Authentication Methods
The `authMethod` field dictates how the provider authenticates with the remote Git servers (`fromRepo` and `toRepo`). Supported values are:
*   **`generic` (Default):** Basic authentication. Requires both `secretRef` (for the token/password) and `usernameRef`.
*   **`bearer`:** Token-based authentication. Requires only `secretRef`. `usernameRef` is ignored.
*   **`cookiefile`:** Authentication via a Git cookie file. Requires `secretRef` (containing the file contents). `usernameRef` is ignored.

### Branch Creation & Orphan Branches
When pushing to the destination repository (`toRepo`), if the target `branch` does not exist, the provider will create it. The behavior is controlled by the `cloneFromBranch` field:
*   **If `cloneFromBranch` is set:** The new branch will be derived from the specified parent branch (e.g., `main`). When there is nothing to commit on it, because the parent branch already has the files or they are kept, the new branch is created at the head of the parent branch, without a commit of its own.
*   **If `cloneFromBranch` is omitted:** The provider creates an **orphan branch** (a completely empty branch with no commit history).

### Azure DevOps Compatibility
Azure DevOps requires specific Git transport capabilities (`multi_ack` and `multi_ack_detailed`) that the underlying `go-git` library does not natively implement. 
To clone or push to Azure DevOps, you **must** set the following flag to `true`:
```yaml
spec:
  unsupportedCapabilities: true
```
This forces the library to bypass the capability check, allowing successful communication with Azure.

### Bypassing SSL Verification
If you are interacting with Git servers using self-signed or invalid SSL certificates (e.g., in a local or air-gapped environment), you can disable certificate validation:
```yaml
spec:
  insecure: true
```

### Files copied without templating (.krateoignore)
A file named `.krateoignore` in the source repository lists the files and folders whose content and names are copied as they are, without filling in placeholders. Use it for files that contain `{{ }}` of their own, such as Helm templates. It uses the syntax of `.gitignore`, and its patterns start at the root of the source repository, wherever the file is.

> [!IMPORTANT]
> A listed file is still copied. To leave files out, keep them outside `fromRepo.path`.

`krateoIgnorePath` is the **folder** that holds the file, not the file itself. The default is `/`, the root of the source repository. For a file at `config/.krateoignore`:
```yaml
spec:
  fromRepo:
    krateoIgnorePath: /config
```

## Examples

### Bootstrapping a Project with Go Templates

#### 1. ConfigMap Manifest
Create a ConfigMap containing the values for your templates:
```yaml 
apiVersion: v1
kind: ConfigMap
metadata:
  name: project-values
data:
  values: |
    { 
      "projectName": "my-awesome-api",
      "servicePort": "8080"
    }
```

#### 2. Repo Manifest
Create the `Repo` CR to initiate the project bootstrap:
```yaml
apiVersion: git.krateo.io/v1alpha1
kind: Repo
metadata:
  name: bootstrap-api
  annotations:
    krateo.io/templating-engine: "gotemplate"
spec:
  enableUpdate: false # We only want to bootstrap it once
  override: false
  configMapKeyRef:
    key: values
    name: project-values
    namespace: default
  fromRepo:
    authMethod: generic
    branch: main
    path: templates/go-api-skeleton
    url: https://github.com/my-org/golden-paths
    # ... secretRefs omitted for brevity ...
  toRepo:
    authMethod: generic
    branch: main
    path: /
    url: https://github.com/my-org/my-awesome-api
    # ... secretRefs omitted for brevity ...
```