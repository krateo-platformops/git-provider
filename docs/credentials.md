# Credentials and references

This page applies to `Repo` and `LocalResource`.

## Where a Secret or a ConfigMap comes from

`secretRef` and `usernameRef` (`fromRepo` and `toRepo` of a `Repo`, `toRepo.credentials` of a `LocalResource`) and `configMapKeyRef` of a `Repo` are read only from the namespace of the resource that names them. The `namespace` field of such a reference is the own namespace (an empty value counts as the own one). Any other namespace is refused before anything is read, and the resource shows it:

*   `Ready` is `False` with reason `BlockedUntilSpecChange`, and `Synced` is `False`.
*   The message is one sentence, the same whether or not the object exists in the other namespace: `Secret "x" can't be used from namespace "a": it doesn't exist there, or it is in another namespace. Put the Secret into namespace "a" and name that namespace in the reference.`
*   Nothing is read, and the provider connects to no server. A resource that is being deleted is released without reading any Secret: neither a refusal nor a Secret that is already gone holds a deletion.

A Secret that does not exist in the own namespace is not a refusal: `Ready` is `False` with reason `Unavailable`, and the message says it: `Secret "x" doesn't exist in namespace "a", and only Secrets of that namespace are used. Create it there, or name another one in the reference.` Nothing is connected to. Once the Secret is there, the resource goes on by itself.

To fix a refused `Repo` or `LocalResource`, create the Secret (or ConfigMap) in its namespace and change the reference. In `toRepo` of a `LocalResource` the `credentials` can be edited (`authMethod`, `secretRef`, `usernameRef`); `url`, `branch`, `path` and `cloneFromBranch` cannot. The new reference is checked as above before anything is sent, and changing the credentials makes no commit by itself. A `LocalResource` installed by a Helm chart is corrected with `helm upgrade` and the new value.

Whoever may create or change a `Repo` or `LocalResource` can use every Secret of its namespace with it; give these rights accordingly.

## The server a Secret may be sent to

A Secret may say which servers it may be sent to, with the annotation `git.krateo.io/server-host`: a comma-separated list of exact hosts, in lower case, with the port if it is not the default, and no wildcard.

```sh
kubectl annotate secret <name> -n <namespace> git.krateo.io/server-host=github.com
```

*   `github.com` is the server of every `https://github.com/...` url. A server with another port is `git.example.com:8443`. Upper case and a trailing dot make no difference.
*   A server on plain `http` is written with its scheme, `http://git.internal:3000`; a plain `http` url is not matched by a bare host.
*   If the annotation is there, the Secret (the token, the username and the cookie file) is sent only to a server that is listed, for `fromRepo` and for `toRepo`. Otherwise the resource is refused before any connection: `Secret "x" is not sent to the server of the repository url: its annotation git.krateo.io/server-host doesn't list "github.com". ...`. An annotation that is present but empty allows no server.
*   With the annotation, the url must not carry user information (`https://user@host/...`), and `spec.insecure` must be `false`.
*   If the annotation is not there, the Secret is used as before, and the resource says what to add, in a condition of its own, `CredentialServerNamed`, with status `False` and reason `ServerNotNamed`: `Secret "x" doesn't say which server it may be sent to. Add the annotation git.krateo.io/server-host: "github.com" to it.` The host is taken from the url of the repository the Secret is used for. This condition never changes `Ready` or `Synced`. When every Secret in use names its server it is `True`, with reason `ServerNamed`, also on a resource that is refused because of what the annotation says. It is `Unknown`, with reason `SecretNotRead`, on a refused resource of which not every Secret was read. A resource that had the condition and uses no Secret any more has it `True`, with reason `NoSecretInUse`. Only `ServerNotNamed` means that there is still something to do for the annotation; `ServerNamed` and `NoSecretInUse` are done, and a resource with `SecretNotRead` is refused: fix its references first, then look again.

**Add the annotation to your Secrets**, then each one is sent only to the servers it names. Over a plain `http` url the credential travels in clear text. This applies to a Secret you create by hand, such as `git-provider-credentials`, as much as to a generated one.

### Requiring the annotation

The chart value `credentials.requireServerHost` (environment variable `GIT_PROVIDER_REQUIRE_SERVER_HOST`), `false` by default, makes the annotation mandatory: a Secret without it is refused before any connection, with the sentence that says what to add. The environment variable takes `true` or `false`, and any other value, such as `yes`, counts as `false`; the chart value is checked by the chart, and the start-up log line shows the value in force (`require-server-host`).

```sh
helm upgrade <release> <chart> --reuse-values --set credentials.requireServerHost=true
```

Turn it on when no resource reports `ServerNotNamed`. A resource brings its condition up to date on its next pass, one poll interval (`GIT_PROVIDER_POLL_INTERVAL`, 3 minutes by default) plus at most a minute after a Secret changes, and after an upgrade a resource has no condition until its first pass. A paused resource, or one whose Secret cannot be read, keeps what it said last. This counts them, without reading any Secret:

```sh
kubectl get repoes.git.krateo.io,localresources.git.krateo.io -A \
  -o jsonpath='{range .items[*]}{.metadata.namespace}/{.metadata.name}{"\t"}{.status.conditions[?(@.type=="CredentialServerNamed")].reason}{"\n"}{end}' \
  | grep -c ServerNotNamed
```

## Redirects

A git server may answer the first request with a redirect. When a credential is in use (a token, a user name, a cookie file or user information in the url), the redirect is followed only to the same server: same scheme, host and port, or from `http` to `https` on the same host with the default ports. Any other redirect is refused before the credential is sent, and the message names the host the server redirected to. A repository that has moved needs its new url in the resource. This holds with and without the annotation.

After a redirect from `http` to `https` the token is not sent again with the following requests, so a private repository needs its `https` url in the resource.

## Upgrading

Before upgrading, count the resources that name a Secret or a ConfigMap of another namespace, or a `fromRef` outside their own namespace or of a Secret. This reads the resources only:

```sh
kubectl get repoes.git.krateo.io,localresources.git.krateo.io -A -o json | jq '[.items[]
  | .metadata.namespace as $own | .spec
  | select(
      ([.fromRepo.secretRef, .fromRepo.usernameRef, .toRepo.secretRef, .toRepo.usernameRef,
        .toRepo.credentials.secretRef, .toRepo.credentials.usernameRef, .configMapKeyRef]
        | any(. != null and (.namespace // "") != "" and .namespace != $own))
      or (.fromResource.fromRef
        | . != null and ((.namespace // "") != $own or (.resource | ascii_downcase | . == "secrets" or . == "secret"))))
  ] | length'
```

*   A reference to a Secret or ConfigMap of another namespace is refused: the resource shows `BlockedUntilSpecChange` until it names one of its own namespace. It can be deleted as usual.
*   A `LocalResource` `fromRef` has to name its own namespace, and does not copy a Secret or a resource that is not namespaced (see [local-resource.md](local-resource.md)).
*   With a credential, a redirect is followed only to the same server; a repository that has moved needs its new url.
*   Nothing changes for a resource whose Secrets are in its own namespace, except the `CredentialServerNamed` condition on resources whose Secret has no `git.krateo.io/server-host` annotation.

To go back, install the previous chart version: the resources are not modified by the upgrade.
