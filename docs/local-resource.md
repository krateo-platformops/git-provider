# LocalResource

The `LocalResource` Custom Resource (CR) allows you to export content to a Git repository. The source content can be a Kubernetes manifest (either as a raw string or an embedded object) or a reference to an existing resource within the cluster.

## Overview

Unlike the `Repo` CR, which handles Git-to-Git cloning and templating, `LocalResource` focuses on the **K8s-to-Git** (or String-to-Git) workflow. It takes a defined source, optionally applies placeholder substitutions, and commits the result to a specified branch in a target Git repository.

**Why use it?**
*   **GitOps Backup/Export:** Automatically back up specific Kubernetes resources (like a `ConfigMap`) directly into a Git repository. Secrets are not copied.
*   **Dynamic Documentation/Files:** Generate a `README.md`, an environment-specific configuration file, or any arbitrary file on the fly using the `fromString` capability and push it to a repository, injecting real-time cluster data via placeholders.

## Sources (`FromResource`)

You must define exactly one source type within the `spec.fromResource` block. 

### 1. `FromYaml`
Provides a valid Kubernetes manifest directly embedded in the CR. It is considered valid if it contains `kind`, `apiVersion`, and either `name` or `generateName`.

```yaml
fromResource:
  fromYaml:
    apiVersion: v1
    kind: ConfigMap
    metadata:
      name: my-config
    data:
      key: value
```

### 2. `FromRef`
References an existing resource within the same cluster to copy from. A Secret is not copied into a repository. Everything else is copied as it is, so don't reference an object that holds a password.

```yaml
fromResource:
  fromRef:
    apiVersion: v1
    resource: configmaps
    name: my-existing-config
    namespace: default # Always the namespace of this LocalResource
```

`fromRef` takes plain names: `apiVersion` is a version (`v1`) or a group and a version (`apps/v1`), `resource` is the lowercase plural name of the resource (`configmaps`, not `ConfigMap`), `name` is made of letters, digits, `-`, `.`, `_` and `:`, and `namespace` is a namespace name. The namespace is required and must be the one of the LocalResource: a resource that is not namespaced (a ClusterRole, a Namespace) is not copied.

git-provider may read ConfigMaps. To copy another kind, list it in the values of the `git-provider` chart:

```yaml
fromRef:
  resources:
    - apiGroup: apps # leave it out for the core group
      resource: deployments
```

Whoever may create a LocalResource can publish every object of a listed kind in its namespace. Secrets, wildcards and subresources can't be listed. Kinds that are not namespaced are never copied; don't list them.

With the chart value `secretAccess.mode: listed`, ConfigMaps and the listed kinds are read only in the namespaces that are listed: see [credentials.md](credentials.md#which-secrets-git-provider-may-read).

As long as git-provider may not read a kind in the namespace:

- A LocalResource that hasn't published yet, or that has `syncEnabled: true`, is no longer synced: its `Synced` condition names the kind and the namespace and says that an administrator has to give the right, and nothing is committed. Once the right is there, it continues by itself.
- One that has already published and has `syncEnabled: false` stays as it is, without a message.

To find the LocalResources that copy another kind:

```sh
kubectl get localresources.git.krateo.io -A -o json | jq -r '.items[]
  | select(.spec.fromResource.fromRef | . != null and (.apiVersion != "v1" or .resource != "configmaps"))
  | "\(.metadata.namespace)/\(.metadata.name): \(.spec.fromResource.fromRef | .apiVersion + " " + .resource)"'
```

A reference that is not accepted is not read, and nothing is committed. `Ready` is `False` with reason `BlockedUntilSpecChange`, `Synced` is `False`, and the message says what to change; it is the same whether or not the object exists. `fromRef` cannot be edited once set, so a LocalResource whose reference is refused is replaced by a new one: delete it and create it again with `fromYaml`, `fromString`, or a reference to another resource. What the refused LocalResource committed earlier stays in the repository.

### 3. `FromString`
Contains a string representation of a K8s manifest or any other text content. Unlike `fromYaml`, this is not strictly validated as a K8s object, preserving the exact string content and ordering. 

> [!IMPORTANT]  
> When using `fromString`, you **must** also provide a `fileName`.

```yaml
fromResource:
  fileName: custom-file.txt
  fromString: |
    This is some custom text content.
    It can be anything.
```

### File Name Generation
If `fileName` is not explicitly provided in `spec.fromResource` (and you are not using `fromString`), the provider automatically generates a filename based on the resource metadata:
`{kind}_{metadata.name}_{metadata.namespace}.yaml` (namespace is omitted if empty).

## Templating

`LocalResource` supports a simple placeholder replacement mechanism. You can define a list of `placeholdersToOverride` in the spec. The provider will look for occurrences of `{% .placeholderName %}` in the source content and replace them with the corresponding value.

```yaml
spec:
  placeholdersToOverride:
    - name: environment
      value: production
    - name: replicaCount
      value: "3"
```
In your source content, you would use `{% .environment %}` and `{% .replicaCount %}`.

Rendering is done with Go `text/template` plus the [sprig](https://masterminds.github.io/sprig/) function set.

### When templating is applied

Rendering is **not** a no-op on content that only looks like a template, so it is applied deliberately rather than always:

| `krateo.io/templating-engine` | behaviour |
|---|---|
| *(absent — the default)* | Render **only if** `placeholdersToOverride` is set. Otherwise the file is committed byte-for-byte. |
| `gotemplate` | Always render, including when no placeholders are declared. |
| `none` | Never render, even when placeholders are declared. |

Any other value is rejected with an error rather than silently treated as one of the above.

The default suits the two common cases at once: a resource that declares placeholders gets them substituted, and a resource that declares none is copied verbatim.

### Delimiters

Placeholders use **`{% %}`**, not Go's usual `{{ }}`.

That is deliberate. The files this provider publishes are overwhelmingly Kubernetes manifests and Helm charts, and **Helm owns `{{ }}`**. Sharing the delimiter makes it impossible to publish a chart with substitution at all — `{{ toYaml x }}` and `{{ include "y" . }}` fail (both are Helm builtins, not sprig ones), `{{ .Values.n }}` renders to the literal `<no value>`, and the `{{/* ... */}}` header `helm create` writes into every `_helpers.tpl` is deleted.

With `{% %}` the two coexist — each system renders its own half, at its own time:

```yaml
metadata:
  labels:
    krateo.io/tenant: {% .tenant %}              # substituted at publish time, by this provider
spec:
  replicas: {{ .Values.replicas }}               # left alone; rendered by Helm at install time
  containers:
    {{- toYaml .Values.containers | nindent 4 }} # left alone
```

`{% %}` was chosen by testing the alternatives against real YAML: `<< >>` breaks on the merge key `<<: *defaults`, and `[[ ]]` breaks on flow sequences such as `[[1,2],[3,4]]`.

Override with `krateo.io/templating-delims: "left,right"` — for example `"{{,}}"` to use Go's native syntax where the content is known not to be a chart. A malformed value is rejected rather than silently ignored.

Set `gotemplate` when the content templates **without inputs** — sprig functions that need no values:

```yaml
metadata:
  annotations:
    krateo.io/templating-engine: gotemplate
spec:
  fromResource:
    fileName: README.md
    fromString: |
      Generated on {{ now | date "2006-01-02" }} — build {{ uuidv4 }}.
```

Set `none` for authored content that must survive exactly, most often a **Helm chart**. Chart templates are rendered by Helm at install time, not by this provider at commit time, and pushing them through Go `text/template` first either fails or corrupts them:

* `{{ toYaml ... }}`, `{{ include ... }}`, `{{ required ... }}` and `{{ tpl ... }}` are **Helm** builtins, not sprig ones — the sync fails with `function "toYaml" not defined`.
* `{{ .Values.replicas }}` is worse, because it *parses*: it renders against an empty value set and is committed as the literal string `<no value>`.
* `{{/* ... */}}` comment headers — which `helm create` writes at the top of every `_helpers.tpl` — are removed.

```yaml
metadata:
  annotations:
    krateo.io/templating-engine: none
```

With the default (no annotation and no placeholders) a chart is already copied verbatim; `none` states the intent explicitly and keeps holding if placeholders are added later.


### When templating fails

`status.templatingErrors` lists **every** problem found, not one per file and not just the first.

That matters because `text/template` stops at its first error — a file with three undefined functions reports one, and you would fix, re-sync, and meet the next. Worse, a reference to a value that was never declared is **not an error at all**: it renders as the literal `<no value>` and gets committed. Both are reported here:

```yaml
status:
  conditions:
    - type: Synced
      status: "False"
      reason: ReconcileError
      message: 'unable to copy files: rendering failed: 4 problems in 1 file
                (templates/deployment.yaml); first: template:2:8: no value declared for ".environment"'
  templatingErrors:
    - path: templates/deployment.yaml
      message: 'template:2:8: no value declared for ".environment"'
    - path: templates/deployment.yaml
      message: 'template:3:13: no value declared for ".a"'
    - path: templates/deployment.yaml
      message: 'template:3:6: function "toYaml" not defined'
    - path: templates/deployment.yaml
      message: 'template:4:6: function "include" not defined'
```

A failed sync commits nothing, so this describes what *would* have been published. The list is cleared on the next successful sync.

**One limit, stated honestly.** A syntax error genuinely stops the parser, so for that class there is only ever one report — everything after the broken action is unreachable. You will see a single entry with no `line:column`, which is the parser's own message.

## Custom Commits

You can customize the commit messages used when the provider pushes changes to the target repository. A description indicating the CR that triggered the commit will be automatically appended to these messages.

*   `createCommitMessage`: Used when creating new files (Default: `"chore: add files to remote repository"`).
*   `updateCommitMessage`: Used when updating existing files (Default: `"chore: update files in remote repository"`).

> [!NOTE]
> You cannot include the substring `"Managed by git-provider LocalResource:"` in your custom messages, as this is reserved for the provider's internal tracking.

## Synchronization & Overrides

The behavior of how `LocalResource` interacts with the target repository over time is controlled by two key flags: `syncEnabled` and `override`.

### `syncEnabled`
*   **`false` (Default):** The provider performs a "one-shot" execution. It will process the source and push it to the target repository once. Subsequent changes to the source resource (e.g., modifying the `ConfigMap` referenced by `fromRef`) will **not** trigger a new commit. Furthermore, the source definitions (`fromYaml`, `fromString`, `placeholdersToOverride`) become immutable.
*   **`true`:** The provider continuously monitors the source resource. If the source changes (or if you update the `fromYaml`/`fromString` in the CR), the provider will generate a new commit in the target repository to reflect those changes.

**When the committed file is gone from the target.** The provider records the commit it wrote in `status.targetCommitId`. If that commit is no longer on the target branch, the file is gone and the provider says so instead of reporting a stale `Available`. What happens next depends on `syncEnabled` and on what the remote says about the branch:
*   **`syncEnabled: true`** (and the management policy allows Update): the provider writes the file again, once, and records the new commit. `Ready` is `False` with reason `Unavailable` until it has, then `Available`. If the branch was deleted, it is created again with that one commit. If there is nothing to commit, because `cloneFromBranch` already holds the file (for example after a merged pull request), the branch is created again at the head of `cloneFromBranch`, and that commit is recorded. To keep a deleted branch deleted, leave `syncEnabled` at `false`.
*   **`syncEnabled: false`, and the branch no longer exists on the remote:** nothing is written and the branch is not created again. `Ready` stays `True` with reason `Available`, and `Synced` stays `True`. The `Ready` message says that the branch no longer exists, that this is normal after a merged pull request, and names the recorded commit. This is the end state of a published file: it is committed to a branch such as `builder/<name>`, a pull request merges it, and the branch is deleted.
*   **`syncEnabled: false`, and the branch exists but does not hold the commit** (the target repository was recreated, or the branch history was rewritten, or the branch was deleted and made again by someone else): nothing is written. `Ready` is `False` with reason `BlockedUntilSpecChange` and `Synced` is `False` with reason `ReconcileError`; the messages say that the file is gone and that a person has to decide. Set `syncEnabled` to `true` to have the file written again, or delete the resource. The same happens when `syncEnabled` is `true` but the management policy does not allow Update, and the message then names the policy.
*   **The footer survived:** if a squash or rebase into the target branch replaced the recorded commit with another one whose message still carries the footer of this resource and the current spec, the file is there. The provider adopts that commit, writes nothing, and stays `Available`.

**When the status is lost**, as after a restore from a backup that leaves it out, the annotation `krateo.io/external-name` still names the commit of the first sync. If that commit is on the branch, nothing is written and the resource is `Available`; if it is not, the cases above apply. The annotation keeps the first commit also when the file was written again later. So when that commit has left the branch since, as after a squash merge or when the branch was created again, a resource with `syncEnabled: true` writes its file again after such a restore, unless a commit on the branch names it with the current source. With `override: true` that replaces a file changed by hand. With `syncEnabled: true` the source is compared from then on with what it is at that time. Without the annotation, and without a commit on the branch that names the resource, it counts as new and is synced again: with `override: true` that replaces a file changed by hand. Resources first synced by 0.19.0 or earlier do not have the annotation.

**A copied manifest.** Leave the annotation `krateo.io/external-name` out when you copy a manifest to make another resource, or the copy counts as synced and may never write its file. You recognise such a copy by this: it is `Available`, its file is not in the target, and the annotation names a commit that is older than the resource. To repair it, delete the copy, which changes nothing in the target, and create it again without the annotation.

A read of the target that fails (no access, a server error, a rate limit, an empty repository) is never taken as "the file is gone": the provider writes nothing and reports that it could not observe the target, until the read works again. Only a successful read counts, and "the branch does not exist" is the remote's own answer, not an inference from an empty result.

### `override`
*   **`false` (Default - Additive):** The provider will only add new files or update the specific file generated by this CR in the destination repository. It will leave other pre-existing files in the target path untouched.
*   **`true` (Destructive):** The provider will override the existing files in the destination repository's specified path with the files from the source. 

> [!CAUTION]
> With `override: true` a file that has the name this resource writes is replaced, whoever wrote it. No other file is changed or deleted.

### Behavior Matrix

| `syncEnabled` | `override` | Behavior |
| :--- | :--- | :--- |
| `false` | `false` | **One-shot Add/Update:** Pushes the file once. Leaves other files in the directory intact. Source fields become immutable. |
| `false` | `true` | **One-shot Replace:** Pushes the file once, replacing a file with the same name. Leaves other files in the directory intact. Source fields become immutable. |
| `true` | `false` | **Continuous Sync Add/Update:** Pushes the file and updates it whenever the source changes, as long as the file holds what this resource wrote. Leaves other files in the directory intact. |
| `true` | `true` | **Continuous Sync Replace:** Pushes the file and updates it whenever the source changes, replacing a file with the same name whoever wrote it. Leaves other files in the directory intact. |

### What an update replaces with `override: false`

With `syncEnabled: true` and `override: false`, an update writes one file, the one this resource renders, and leaves everything else in the repository as it is. It replaces that file only when the file holds what this resource wrote: a commit whose footer names this `LocalResource` put that content there. A file that is not there is written.

An update is **refused** when the file holds other content: someone changed it after this resource wrote it, another `LocalResource` or a person wrote it, or the history of the branch was rewritten and the footer went with it. Nothing is written, `Ready` is `False` with reason `BlockedUntilSpecChange`, `Synced` is `False` with reason `ReconcileError`, and the message names the file. `status.refused` records what was refused. While it is refused the provider reads only the head of the branch, and downloads nothing.

The reason `BlockedUntilSpecChange` means here that the resource waits for somebody: besides a change of the spec, it also clears when somebody changes the branch. The provider tries again when the source changes, when the branch gets a new commit, or when one of these is done:

*   remove or rename the file on the branch;
*   set `spec.fromResource.fileName` to a free name;
*   set `spec.override` to `true` to replace the file.

When the branch does not exist on the remote and the refusal comes from the content of `cloneFromBranch`, a new commit on that branch is not noticed: change the spec.

**A changed file name.** When `fileName` changes (or, without `fileName`, the kind, name or namespace of the manifest), the update writes the file under the new name. The file with the old name stays in the repository.

**Several `LocalResource` objects and one file.** The one that wrote the content that is there can update it. The others are refused when their source changes.

A commit names the namespace and the name of the `LocalResource`, not the cluster. Two resources with the same namespace and name on two clusters therefore count as one: if both write the same file of the same branch with different content, they replace it in turn, with a commit each time. Give them different names, files or branches.

**A link in the path.** When a folder of the path is a symbolic link on the branch, a file that is already there counts as not written by this resource.

**A file that is there before the first commit** is not overwritten by the first sync with `override: false`, and the resource reports `Available`. When the source changes later, the update is refused as above, unless the file already holds the new content.

With `syncEnabled: true`, such a resource compares the source with the one of the last sync, which `status.syncedSpecHash` identifies. When that field is empty, as on resources of 0.19.0 and earlier, the provider records the source as it is now and writes nothing. A change made before that stays unnoticed until the source, or the source fields of the spec, change again.

**A `fromRef` counts as changed with every new version of the referenced object**, also when only a label or its status changed. When the file then stays the same, nothing is committed. When the file holds content that this resource did not write, the update is refused, although the content of the source may be the same as before.

A change of the source that leaves the file as it is commits nothing. The resource stays `Available`, and `status.syncedSpecHash` records that the source was taken into account. While a `fromRef` cannot be read, a resource without a commit of its own reports that it cannot tell whether the source changed, and writes nothing.

## Advanced Configuration

`secretRef` and `usernameRef` are read only from the namespace of the `LocalResource`, and a Secret may name the server it may be sent to. See [credentials.md](credentials.md).

The `LocalResource` CR provides several advanced flags to handle complex Git environments.

### Authentication Methods
The `authMethod` field dictates how the provider authenticates with the destination Git server (`toRepo`). Supported values are:
*   **`basic` (Default):** Basic authentication. Requires both `secretRef` (for the token/password) and `usernameRef`.
*   **`bearer`:** Token-based authentication. Requires only `secretRef`. `usernameRef` is ignored.
*   **`cookiefile`:** Authentication via a Git cookie file. Requires `secretRef` (containing the file contents). `usernameRef` is ignored.

`toRepo.credentials` can be edited at any time, for example to name another Secret or to change the `authMethod`. The next reconcile uses the new values, and changing them makes no commit by itself. The other fields of `toRepo` (`url`, `branch`, `path` and `cloneFromBranch`) cannot be added, changed or removed once the resource is created.

`toRepo.path` cannot be empty: leave it out for the root (`/`), or name a folder.

### Branch Creation & Orphan Branches
When pushing to the destination repository (`toRepo`), if the target `branch` does not exist, the provider will create it. The behavior is controlled by the `cloneFromBranch` field:
*   **If `cloneFromBranch` is set:** The new branch will be derived from the specified parent branch (e.g., `main`). When there is nothing to commit on it, because the parent branch already has the file, the new branch is created at the head of the parent branch, without a commit of its own. An update that is [refused](#what-an-update-replaces-with-override-false) creates no branch.
*   **If `cloneFromBranch` is omitted:** The provider creates an **orphan branch** (a completely empty branch with no commit history).

### Azure DevOps Compatibility
Azure DevOps requires specific Git transport capabilities (`multi_ack` and `multi_ack_detailed`) that the underlying `go-git` library does not natively implement. 
If the `toRepo.url` contains `dev.azure.com`, you **must** set the following flag to `true` (otherwise the CR validation will fail):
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

## Examples

### Exporting a ConfigMap (fromYaml)
This example pushes a ConfigMap directly to a Git repository.

```yaml
apiVersion: git.krateo.io/v1alpha1
kind: LocalResource
metadata:
  name: export-cm
spec:
  syncEnabled: false
  override: false
  fromResource:
    fromYaml:
      apiVersion: v1
      kind: ConfigMap
      metadata:
        name: my-app-config
      data:
        logLevel: debug
  toRepo:
    url: https://github.com/your-org/target-repo
    branch: main
    path: /configs
    credentials:
      authMethod: basic
      secretRef:
        name: git-credentials
        namespace: default
        key: token
      usernameRef:
        name: git-credentials
        namespace: default
        key: username
```

### Dynamic Documentation (fromString)
This example dynamically creates a text file using a string and templating, and keeps it synchronized if you update the CR.

```yaml
apiVersion: git.krateo.io/v1alpha1
kind: LocalResource
metadata:
  name: export-string
spec:
  syncEnabled: true
  placeholdersToOverride:
    - name: teamName
      value: platform-ops
  fromResource:
    fileName: team-info.txt
    fromString: |
      This repository is managed by the {{ .teamName }} team.
  toRepo:
    url: https://github.com/your-org/target-repo
    branch: main
    path: /docs
    credentials:
      authMethod: basic
      secretRef:
        name: git-credentials
        namespace: default
        key: token
```