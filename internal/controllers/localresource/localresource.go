package localresource

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/go-git/go-git/v5/plumbing/object"
	"github.com/pkg/errors"

	commonv1 "github.com/krateo-platformops/provider-runtime/apis/common/v1"
	"github.com/krateo-platformops/provider-runtime/pkg/resource"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/dynamic"
	record "k8s.io/client-go/tools/events"
	"k8s.io/client-go/util/retry"

	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	plumbingevent "github.com/krateo-platformops/plumbing/kubeutil/event"
	"github.com/krateo-platformops/plumbing/kubeutil/eventrecorder"
	"github.com/krateo-platformops/provider-runtime/pkg/logging"
	"github.com/krateo-platformops/provider-runtime/pkg/meta"
	"github.com/krateo-platformops/provider-runtime/pkg/ratelimiter"

	"github.com/krateo-platformops/plumbing/ptr"
	contexttools "github.com/krateo-platformops/provider-runtime/pkg/context"
	"github.com/krateo-platformops/provider-runtime/pkg/reconciler"
	localResourcev1alpha1 "github.com/krateoplatformops/git-provider/apis/localresource/v1alpha1"
	"github.com/krateoplatformops/git-provider/internal/clients/git"
	credentialhelper "github.com/krateoplatformops/git-provider/internal/controllers/common/credentialHelper"
	"github.com/krateoplatformops/git-provider/internal/controllers/common/footer"
	"github.com/krateoplatformops/git-provider/internal/controllers/common/option"
	"github.com/krateoplatformops/git-provider/internal/controllers/common/ratelimitkey"
	"github.com/krateoplatformops/git-provider/internal/controllers/common/refused"
	"github.com/krateoplatformops/git-provider/internal/controllers/common/templating"
	"github.com/krateoplatformops/git-provider/internal/tools/copier"
	"github.com/krateoplatformops/git-provider/internal/tools/fromref"
	"github.com/krateoplatformops/git-provider/internal/tools/localfs"
	"github.com/krateoplatformops/git-provider/internal/tools/ownns"
	"github.com/krateoplatformops/git-provider/internal/tools/serverbind"
	"github.com/krateoplatformops/git-provider/internal/tools/template"

	corev1 "k8s.io/api/core/v1"
)

const (
	errNotLocalResource = "managed resource is not a LocalResource custom resource"
)

// Setup adds a controller that reconciles Token managed resources.
func Setup(mgr ctrl.Manager, o option.SetupOptions) error {
	name := reconciler.ControllerName(localResourcev1alpha1.LocalResourceGroupKind)

	log := o.Controller.Logger.WithValues("controller", name)

	recorder, err := eventrecorder.Create(context.Background(), mgr.GetConfig(), name, nil)
	if err != nil {
		return fmt.Errorf("failed to create event recorder: %w", err)
	}

	r := reconciler.NewReconciler(mgr,
		resource.ManagedKind(localResourcev1alpha1.LocalResourceGroupVersionKind),
		reconciler.WithExternalConnecter(&connector{
			kube:     mgr.GetClient(),
			log:      log,
			dynamic:  dynamic.NewForConfigOrDie(mgr.GetConfig()),
			recorder: recorder,
			homeDir:  o.Git.HomeDir,
		}),
		reconciler.WithPollInterval(o.Controller.PollInterval),
		reconciler.WithLogger(log),
		reconciler.WithRecorder(plumbingevent.NewAPIRecorder(recorder)),
		reconciler.WithTimeout(o.Controller.Timeout),
		reconciler.WithRateLimitGovernor(o.Controller.RateLimitGovernor),
	)

	git.CommitAuthorEmail = o.Git.CommitAuthorEmail
	git.CommitAuthorName = o.Git.CommitAuthorName

	return ctrl.NewControllerManagedBy(mgr).
		Named(name).
		WithOptions(o.Controller.ForControllerRuntime()).
		For(&localResourcev1alpha1.LocalResource{}).
		Complete(ratelimiter.New(name, r, o.Controller.GlobalRateLimiter))
}

type connector struct {
	kube     client.Client
	dynamic  dynamic.Interface
	log      logging.Logger
	recorder record.EventRecorder
	homeDir  string
}
type gitClientOpts struct {
	Insecure                bool
	UnsupportedCapabilities bool
	ToRepoCreds             *credentialhelper.Credentials
	HomeDir                 string
}

func (c *connector) Connect(ctx context.Context, mg resource.Managed) (reconciler.ExternalClient, error) {
	cr, ok := mg.(*localResourcev1alpha1.LocalResource)
	if !ok {
		return nil, errors.New(errNotLocalResource)
	}

	// A deletion needs no credential, and must not wait for one.
	if meta.WasDeleted(cr) {
		return refused.Release(), nil
	}

	// Every Secret named by the resource is read from its own namespace, and only if it may be sent to
	// the server of toRepo.url. A refused resource connects to nothing: it shows the refusal.
	var binding serverbind.Binding
	// Every reference that is read is checked before the first one is.
	toCheck := []*commonv1.SecretKeySelector{cr.Spec.ToRepo.Credentials.SecretRef}
	if credentialhelper.UsesUsername(cr.Spec.ToRepo.Credentials.AuthMethod) {
		toCheck = append(toCheck, cr.Spec.ToRepo.Credentials.UsernameRef)
	}
	for _, ref := range toCheck {
		if err := ownns.CheckSecret(ref, cr.GetNamespace()); err != nil {
			return &refused.Client{Err: err}, nil
		}
	}
	tokenSecret, err := ownns.Secret(ctx, c.kube, cr.GetNamespace(), cr.Spec.ToRepo.Credentials.SecretRef)
	if err != nil {
		return refusedOr(err, fmt.Errorf("retrieving .toRepo token: %w", err))
	}
	// A refusal is kept in binding: the other Secret is still looked at, for the condition only.
	_ = binding.Add(tokenSecret.Name, cr.Spec.ToRepo.Url, cr.Spec.Insecure, tokenSecret.Annotations)

	credOpts := credentialhelper.CredentialHelperOpts{
		AuthMethod: cr.Spec.ToRepo.Credentials.AuthMethod,
		Token:      tokenSecret.Value,
	}

	// Only basic auth consumes a username: GetCredentials drops it for bearer and cookiefile, and
	// both the CRD field description and docs/local-resource.md document usernameRef as ignored
	// there. Resolving it unconditionally made a nil ref a hard connect failure ("retrieving
	// .toRepo username: no credentials secret referenced"), so no bearer LocalResource could ever
	// reconcile. This mirrors what the repo controller already does in getRepoCredentials.
	if credentialhelper.UsesUsername(credOpts.AuthMethod) {
		credOpts.Username = credentialhelper.DefaultUsername
		if cr.Spec.ToRepo.Credentials.UsernameRef != nil {
			usernameSecret, err := ownns.Secret(ctx, c.kube, cr.GetNamespace(), cr.Spec.ToRepo.Credentials.UsernameRef)
			if err != nil {
				if refusal := binding.Err(); refusal != nil {
					binding.Unread()
					return &refused.Client{Err: refusal, Binding: &binding}, nil
				}
				return refusedOr(err, fmt.Errorf("retrieving .toRepo username: %w", err))
			}
			_ = binding.Add(usernameSecret.Name, cr.Spec.ToRepo.Url, cr.Spec.Insecure, usernameSecret.Annotations)
			credOpts.Username = usernameSecret.Value
		}
	}
	if err := binding.Err(); err != nil {
		return &refused.Client{Err: err, Binding: &binding}, nil
	}

	creds, err := credentialhelper.GetCredentials(credOpts)
	if err != nil {
		return nil, fmt.Errorf("getting .toRepo credentials: %w", err)
	}

	cfg := &gitClientOpts{
		Insecure:                cr.Spec.Insecure,
		UnsupportedCapabilities: cr.Spec.UnsupportedCapabilities,
		ToRepoCreds:             creds,
	}

	log := c.log.WithValues("name", cr.Name, "namespace", cr.Namespace)

	ext := &external{
		kube:    c.kube,
		log:     log,
		cfg:     cfg,
		rec:     c.recorder,
		binding: binding,
	}
	if c.dynamic != nil {
		ext.refs = &fromref.Reader{Dynamic: c.dynamic}
	}
	return ext, nil
}

// refusedOr turns a refusal, or a Secret that is not there or may not be read, into the external client that reports it,
// and any other error into a failed connect.
func refusedOr(err, failed error) (reconciler.ExternalClient, error) {
	var own *ownns.Refusal
	if errors.As(err, &own) {
		return &refused.Client{Err: err}, nil
	}
	if waits := ownns.Waits(err); waits != nil {
		return &refused.Waiting{Err: waits}, nil
	}
	return nil, failed
}

// An ExternalClient observes, then either creates, updates, or deletes an
// external resource to ensure it reflects the managed resource's desired state.
type external struct {
	kube client.Client
	log  logging.Logger
	cfg  *gitClientOpts
	refs fromref.Getter
	rec  record.EventRecorder
	// binding says whether the Secrets in use name their server; Observe reports it.
	binding serverbind.Binding
}

var _ reconciler.RateLimitKeyer = (*external)(nil)

// RateLimitKey implements reconciler.RateLimitKeyer. Every call of a LocalResource goes to one
// remote with one credential, so one key represents them all. It is on the client and not the
// connector because Connect makes no git call: it reads Secrets from the cluster.
func (e *external) RateLimitKey(mg resource.Managed) (string, error) {
	cr, ok := mg.(*localResourcev1alpha1.LocalResource)
	if !ok {
		return "", errors.New(errNotLocalResource)
	}
	return ratelimitkey.For(cr.Spec.ToRepo.Url, cr.Spec.ToRepo.Credentials.SecretRef), nil
}

// Observe follows the provider-runtime Ready contract (v1.8.0): every path that returns a nil
// error sets Ready. No error here follows a Ready write, so none is wrapped with
// reconciler.ReadyAssessed: each one means "could not tell", and the runtime answers it with
// Ready=Unknown/NotObserved, or with Deleting for a resource being deleted (v1.8.2).
// TestObserveSetsReady covers each success path.
func (e *external) Observe(ctx context.Context, mg resource.Managed) (reconciler.ExternalObservation, error) {
	cr, ok := mg.(*localResourcev1alpha1.LocalResource)
	if !ok {
		return reconciler.ExternalObservation{}, errors.New(errNotLocalResource)
	}

	log := e.log.WithValues("operation", "observe")

	ctx = contexttools.CtxWithLogger(ctx, log)

	log.Debug("Observing resource")

	// Ready is already Deleting, which the runtime keeps whatever happens, so there is nothing
	// new to report.
	if cr.GetCondition(commonv1.TypeReady).Reason == commonv1.ReasonDeleting {
		return reconciler.ExternalObservation{
			ResourceExists:   false,
			ResourceUpToDate: true,
		}, nil
	}

	if !cr.DeletionTimestamp.IsZero() && cr.GetCondition(commonv1.TypeSynced).Reason == commonv1.ReasonReconcileError {
		if !meta.IsActionAllowed(cr, meta.ActionDelete) {
			log.Debug("External resource should not be deleted by provider, skip deleting.")
		} else {
			// The LocalResource is being deleted and nothing is removed from the target, so the runtime
			// releases it. Since v1.8.1 the runtime does not require Ready here; Deleting is set
			// anyway so that every path taken while deleting reports the same Ready.
			cr.Status.SetConditions(commonv1.Deleting())
			return reconciler.ExternalObservation{
				ResourceExists:   false,
				ResourceUpToDate: true,
			}, nil
		}
	}

	// Say whether the Secrets in use name their server. Ready and Synced are not touched.
	e.binding.Report(cr)

	// A fromRef that is refused is not read, and so is not compared with the target either.
	if err := e.checkFromRef(ctx, cr); err != nil {
		cr.Status.SetConditions(blockedUntilSpecChange(err.Error()), commonv1.ReconcileError(err))
		if meta.WasDeleted(cr) {
			cr.Status.SetConditions(commonv1.Deleting())
		}
		return reconciler.ExternalObservation{}, reconciler.ReadyAssessed(err)
	}

	// A refusal that still holds is answered from the head of the branch alone, with no clone:
	// Update would only refuse the same.
	if refused, err := e.standingRefusal(ctx, cr); err != nil {
		log.Debug("Unable to read the head of the target branch", "msg", err.Error())
		return reconciler.ExternalObservation{}, err
	} else if refused != nil {
		return reconciler.ExternalObservation{}, reconciler.ReadyAssessed(e.refuse(cr, refused))
	}

	// recordedCommit is the commit this resource last wrote, as its status records it. Whether it
	// is still on the target branch is read from the same walk of the history as the footers.
	recordedCommit := cr.Status.TargetCommitId
	if recordedCommit == "" {
		// The status is gone, as after a restore, or its write was lost after the push. The external
		// name, which the runtime keeps in an annotation, is then the commit of the first sync.
		recordedCommit = meta.GetExternalName(cr)
		cr.Status.TargetCommitId = recordedCommit
	}
	if recordedCommit != "" {
		meta.SetExternalName(cr, recordedCommit)
	}

	var hasGitProviderPreviuslyCommitted, recordedCommitReachable bool
	var currentSpecHash string
	if hash, branchFound, err := git.WalkBranchHistory(ratelimitkey.WithRemote(ctx, cr.Spec.ToRepo.Url, cr.Spec.ToRepo.Credentials.SecretRef), git.ListOptions{
		URL:        cr.Spec.ToRepo.Url,
		Auth:       e.cfg.ToRepoCreds.Transport,
		Insecure:   e.cfg.Insecure,
		Branch:     cr.Spec.ToRepo.Branch,
		GitCookies: e.cfg.ToRepoCreds.Cookie,
		HomeDir:    e.cfg.HomeDir, // Use the configured home directory for temporary files
	}, func(commit *object.Commit) bool {
		e.log.Debug("Analyzing commit", "commitId", commit.Hash.String())
		if recordedCommit != "" && commit.Hash.String() == recordedCommit {
			recordedCommitReachable = true
		}
		namespace, name, specHash, err := footer.ParseLocalResourceCommitFooter(commit.Message)
		if err != nil {
			return false
		}
		e.log.Debug("Parsed commit footer", "namespace", namespace, "name", name, "specHash", specHash)
		// Only the newest commit of this LocalResource says what the target holds. An older one with
		// the same hash is what a source that was changed and then changed back would find.
		if namespace != cr.GetNamespace() || name != cr.GetName() || hasGitProviderPreviuslyCommitted {
			return false
		}
		hasGitProviderPreviuslyCommitted = true
		e.log.Debug("Found previous commit from git-provider for this LocalResource", "commitId", commit.Hash.String())
		currentSpecHash, err = footer.CalculateLocalResourceSpecHash(ctx, cr, e.refs)
		if err != nil {
			return false
		}

		e.log.Debug("Comparing spec hash with commit footer hash", "specHash", currentSpecHash, "commitFooterHash", specHash)
		return specHash == currentSpecHash
	}); err != nil {
		log.Debug("Unable to check if target LocalResource spec is up-to-date", "msg", err.Error())
		return reconciler.ExternalObservation{}, err
	} else if recordedCommit != "" && !recordedCommitReachable && (hash.IsZero() || !hasGitProviderPreviuslyCommitted) {
		// The read succeeded, and the commit this resource wrote is not on the branch: the target
		// repository was recreated, the branch was rewritten, or the branch is gone (#29). Without
		// this check the recorded commit kept the resource Available, and nothing wrote the file
		// again. A commit that matches the current spec and names this resource is not this case:
		// the file is on the branch, and a later branch adopts that commit.
		//
		// A failed read never gets here: the git client returns its error above, and an empty
		// target repository is such an error. branchFound is the remote's own answer that it has
		// no such branch, which observeLostCommit treats differently from a branch that was read.
		return e.observeLostCommit(cr, recordedCommit, branchFound)
	} else if hash.IsZero() && hasGitProviderPreviuslyCommitted &&
		(currentSpecHash == "" || currentSpecHash != cr.Status.SyncedSpecHash) {
		log.Debug("Target LocalResource spec is not up-to-date", "commitId", cr.Status.TargetCommitId, "branch", cr.Status.TargetBranch)
		// An earlier commit of this LocalResource is on the branch, so the target holds an older
		// version of it: Available. ResourceUpToDate=false carries the drift, and Update commits the
		// current spec. While spec.syncEnabled is false or the management policy blocks updates,
		// Update would do nothing, so it is not asked for: the runtime would report an update on
		// every pass. The file then stays as it is, and so does Available.
		why, _ := whyNotRewritten(cr)
		cr.Status.SetConditions(commonv1.Available())
		return reconciler.ExternalObservation{
			ResourceExists:   true,
			ResourceUpToDate: why != "",
		}, nil
	} else if !hash.IsZero() && hasGitProviderPreviuslyCommitted {
		meta.SetExternalName(cr, hash.String())
		cr.Status.TargetCommitId = hash.String()
		cr.Status.TargetBranch = cr.Spec.ToRepo.Branch

		cr.Status.Refused = nil

		log.Debug("Target LocalResource spec is synced", "commitId", cr.Status.TargetCommitId, "branch", cr.Status.TargetBranch)
	} else if hash.IsZero() && hasGitProviderPreviuslyCommitted {
		// The newest commit is for an earlier source, and writing the current one changed nothing.
		cr.Status.Refused = nil
		log.Debug("Target LocalResource already holds the current source", "branch", cr.Status.TargetBranch)
	} else {
		log.Debug("No previous commit from git-provider found for this LocalResource", "hash", hash.String(), "hasGitProviderPreviuslyCommitted", hasGitProviderPreviuslyCommitted)
		changed, err := e.sourceChangedSinceSync(ctx, cr)
		if err != nil {
			// Not known, so neither a change to write nor an up-to-date target.
			return reconciler.ExternalObservation{}, fmt.Errorf("unable to tell whether the source changed: %w", err)
		}
		if changed {
			log.Debug("The source changed since the last sync", "branch", cr.Status.TargetBranch)
			// As for an older commit of this resource above: the last sync left the target as it is.
			cr.Status.SetConditions(commonv1.Available())
			return reconciler.ExternalObservation{
				ResourceExists:   true,
				ResourceUpToDate: false,
			}, nil
		}
	}

	if meta.GetExternalName(cr) == "" {
		// Nothing has been committed yet, so there is nothing to use. Create, when the management
		// policy allows it, moves this to Creating.
		cr.Status.SetConditions(commonv1.Unavailable().WithMessage("the resource has not been committed to the target repository yet"))
		return reconciler.ExternalObservation{
			ResourceExists:   false,
			ResourceUpToDate: true,
		}, nil
	}

	cr.Status.SetConditions(commonv1.Available())

	return reconciler.ExternalObservation{
		ResourceExists:   true,
		ResourceUpToDate: true,
	}, nil
}

// sourceChangedSinceSync reports whether the source differs from the one of the last sync, for a
// resource that no commit on the branch names because that sync had nothing to commit. It clears a
// recorded refusal when the source is back at the one of the last sync.
//
// A status that does not say what the last sync had, as those of older versions, is not a change:
// the source as it is now is recorded as the starting point, and the next change is noticed.
//
// It is false, and the source is not read, when nothing was synced yet, when Update would write
// nothing anyway, and when the resource is being deleted.
func (e *external) sourceChangedSinceSync(ctx context.Context, cr *localResourcev1alpha1.LocalResource) (bool, error) {
	why, _ := whyNotRewritten(cr)
	if why != "" || meta.WasDeleted(cr) || meta.GetExternalName(cr) == "" {
		return false, nil
	}
	current, err := footer.CalculateLocalResourceSpecHash(ctx, cr, e.refs)
	if err != nil {
		return false, err
	}
	if cr.Status.SyncedSpecHash == "" {
		cr.Status.SyncedSpecHash = current
	}
	if current != cr.Status.SyncedSpecHash {
		return true, nil
	}
	cr.Status.Refused = nil
	return false, nil
}

// checkFromRef validates the fromRef, if there is one, before anything is read. The error is a
// *fromref.Refusal when the reference is refused.
func (e *external) checkFromRef(ctx context.Context, cr *localResourcev1alpha1.LocalResource) error {
	ref := cr.Spec.FromResource.FromRef
	if ref == nil {
		return nil
	}
	if e.refs == nil {
		return fromref.Validate(ref, cr.GetNamespace())
	}
	return e.refs.Check(ctx, ref, cr.GetNamespace())
}

// observeLostCommit answers for a resource whose recorded commit is no longer on the target branch.
// branchFound is the remote's answer: false when it says the branch does not exist.
//
// When the provider will write the file again, that is Update (ResourceExists with
// ResourceUpToDate false), which commits once and records the new commit, so the next Observe finds
// it and the resource converges. When the branch is gone and cloneFromBranch already holds the file,
// Update makes the branch again at the head of cloneFromBranch and records that commit. Ready is
// Unavailable meanwhile: the controller clears that itself. That is the answer whether the branch
// is gone or was rewritten.
//
// Update does nothing while spec.syncEnabled is false, or while the management policy does not
// allow Update. Then:
//   - The branch does not exist: Available, up to date, nothing written. This is what a published
//     file looks like after its pull request is merged and the branch deleted, so it is not a
//     problem and must not read as one. The message says so.
//   - The branch exists and lacks the commit: the target was rewritten or recreated, and whether
//     to write the file again is a decision for a person: Ready is False with
//     BlockedUntilSpecChange and the error is ReadyAssessed, as for a Repo with enableUpdate false
//     (#38).
//
// Create is not used here: it ignores syncEnabled.
func (e *external) observeLostCommit(cr *localResourcev1alpha1.LocalResource, recordedCommit string, branchFound bool) (reconciler.ExternalObservation, error) {
	why, remedy := whyNotRewritten(cr)
	if why == "" {
		cr.Status.SetConditions(commonv1.Unavailable().WithMessage(fmt.Sprintf(
			"commit %s is no longer reachable from branch %s of %s; the file is written again",
			recordedCommit, cr.Spec.ToRepo.Branch, cr.Spec.ToRepo.Url)))
		return reconciler.ExternalObservation{
			ResourceExists:   true,
			ResourceUpToDate: false,
		}, nil
	}
	if !branchFound {
		cr.Status.SetConditions(commonv1.Available().WithMessage(fmt.Sprintf(
			"branch %s no longer exists on %s. This is normal after a merged pull request deleted it. "+
				"The file was committed in %s, and nothing is written again because %s.",
			cr.Spec.ToRepo.Branch, cr.Spec.ToRepo.Url, recordedCommit, why)))
		return reconciler.ExternalObservation{
			ResourceExists:   true,
			ResourceUpToDate: true,
		}, nil
	}
	err := lostTargetCommitError(recordedCommit, cr.Spec.ToRepo.Branch, cr.Spec.ToRepo.Url, why, remedy)
	cr.Status.SetConditions(blockedUntilSpecChange(err.Error()), commonv1.ReconcileError(err))
	// The runtime leaves a ReadyAssessed Ready alone on a resource being deleted, so Deleting,
	// which holds whatever the target answers, is set here for that case.
	if meta.WasDeleted(cr) {
		cr.Status.SetConditions(commonv1.Deleting())
	}
	return reconciler.ExternalObservation{}, reconciler.ReadyAssessed(err)
}

// whyNotRewritten says why Update will not write the file again, and what allows it, or "" when it
// will.
func whyNotRewritten(cr *localResourcev1alpha1.LocalResource) (why, remedy string) {
	if !cr.Spec.SyncEnabled {
		return "spec.syncEnabled is false", "set spec.syncEnabled to true"
	}
	if !meta.IsActionAllowed(cr, meta.ActionUpdate) {
		return "the management policy does not allow Update", "allow Update in the management policy"
	}
	return "", ""
}

func (e *external) Create(ctx context.Context, mg resource.Managed) error {
	cr, ok := mg.(*localResourcev1alpha1.LocalResource)
	if !ok {
		return errors.New(errNotLocalResource)
	}
	log := e.log.WithValues("operation", "create")
	ctx = contexttools.CtxWithLogger(ctx, log)
	if !meta.IsActionAllowed(cr, meta.ActionCreate) {
		log.Debug("External resource should not be created by provider, skip creating.")
		return nil
	}
	log.Info("Creating resource")
	cr.Status.SetConditions(commonv1.Creating())
	return e.syncWithRetry(ctx, cr, cr.Spec.CreateCommitMessage, false)
}

func (e *external) Update(ctx context.Context, mg resource.Managed) error {
	cr, ok := mg.(*localResourcev1alpha1.LocalResource)
	if !ok {
		return errors.New(errNotLocalResource)
	}
	log := e.log.WithValues("operation", "update")
	ctx = contexttools.CtxWithLogger(ctx, log)
	if !cr.Spec.SyncEnabled {
		log.Warn("External resource should not be updated by provider, skip updating. SyncEnabled is false.")
		return nil
	}
	if !meta.IsActionAllowed(cr, meta.ActionUpdate) {
		log.Debug("External resource should not be updated by provider, skip updating.")
		return nil
	}

	log.Info("Updating resource")
	cr.Status.SetConditions(commonv1.Creating())
	return e.syncWithRetry(ctx, cr, cr.Spec.UpdateCommitMessage, !cr.Spec.Override)
}

func (e *external) Delete(ctx context.Context, mg resource.Managed) error {
	cr, ok := mg.(*localResourcev1alpha1.LocalResource)
	if !ok {
		return errors.New(errNotLocalResource)
	}
	log := e.log.WithValues("operation", "delete")
	// You may want to use the logger in the context for further calls
	// ctx = contexttools.CtxWithLogger(ctx, log)
	if !meta.IsActionAllowed(cr, meta.ActionDelete) {
		log.Debug("External resource should not be deleted by provider, skip deleting.")
		return nil
	}

	log.Info("Deleting resource")

	cr.Status.SetConditions(commonv1.Deleting())

	return nil // noop
}

// refContentionRetry paces re-attempts when a concurrent push loses the ref race. Jittered by the
// caller so siblings that started together do not retry in lockstep and collide again.
var refContentionRetry = wait.Backoff{Duration: 400 * time.Millisecond, Factor: 2.0, Jitter: 0.5, Steps: 6}

// isRefContention reports whether err is another writer having moved the branch first.
//
// A publish fans out one LocalResource PER FILE and they all push to the SAME branch at once. Git
// only advances a ref from the commit the pusher expects, so the losers get:
//
//	cannot lock ref 'refs/heads/builder/<slug>': is at <sha> but expected <sha>
//
// That is the ordinary outcome of concurrent writers, not a failure of this resource. Retrying is
// the correct response — and it must re-CLONE, which is why syncWithRetry retries the whole sync
// rather than just the push: the local ref is stale, so pushing it again fails identically.
func isRefContention(err error) bool {
	if err == nil {
		return false
	}
	msg := err.Error()
	return strings.Contains(msg, "cannot lock ref") ||
		strings.Contains(msg, "non-fast-forward") ||
		strings.Contains(msg, "reference already exists")
}

// syncWithRetry runs SyncLocalResources, re-cloning and retrying while the branch is being moved by
// a sibling. Any other error is returned immediately — this is a contention retry, not a blanket one.
func (e *external) syncWithRetry(ctx context.Context, cr *localResourcev1alpha1.LocalResource, commitMessage string, updateOwn bool) error {
	log := contexttools.LoggerFromCtx(ctx, e.log)
	var lastErr error
	attempt := 0
	err := wait.ExponentialBackoffWithContext(ctx, refContentionRetry, func(ctx context.Context) (bool, error) {
		attempt++
		lastErr = e.SyncLocalResources(ctx, cr, commitMessage, updateOwn)
		if lastErr == nil {
			return true, nil
		}
		if !isRefContention(lastErr) {
			return false, lastErr
		}
		log.Debug("branch moved by a concurrent push, re-cloning and retrying",
			"attempt", attempt, "branch", cr.Spec.ToRepo.Branch, "err", lastErr.Error())
		return false, nil
	})
	if wait.Interrupted(err) && lastErr != nil {
		return lastErr
	}
	return err
}

// SyncLocalResources writes the source to the target branch. updateOwn is an update with override
// false: the files this resource wrote are replaced, and nothing else.
func (e *external) SyncLocalResources(ctx context.Context, cr *localResourcev1alpha1.LocalResource, commitMessage string, updateOwn bool) error {
	spec := cr.Spec.DeepCopy()

	// A reference that is refused sends no request, to the cluster or to the repository.
	if err := e.checkFromRef(ctx, cr); err != nil {
		return err
	}

	toCtx := ratelimitkey.WithRemote(ctx, spec.ToRepo.Url, spec.ToRepo.Credentials.SecretRef)

	toRepo, err := git.Clone(toCtx, git.CloneOptions{
		URL:                     spec.ToRepo.Url,
		Auth:                    e.cfg.ToRepoCreds.Transport,
		Insecure:                e.cfg.Insecure,
		UnsupportedCapabilities: e.cfg.UnsupportedCapabilities,
		Branch:                  spec.ToRepo.Branch,
		AlternativeBranch:       ptr.To(cr.Spec.ToRepo.CloneFromBranch),
		GitCookies:              e.cfg.ToRepoCreds.Cookie,
		HomeDir:                 e.cfg.HomeDir, // Use the configured home directory for temporary files
	})
	if err != nil {
		return fmt.Errorf("cloning toLocalResource: %w", err)
	}
	defer toRepo.Cleanup()

	log := contexttools.LoggerFromCtx(ctx, e.log)

	log.Debug("Target LocalResource cloned", "url", spec.ToRepo.Url)
	// `action` (5th arg) is REQUIRED by the events API. It was "", so the apiserver rejected every
	// event this controller emitted — "Event ... is invalid: action: Required value" — and the
	// controller produced no usable event trail at all, which is part of why the wedge below was
	// hard to diagnose from the cluster.
	e.rec.Eventf(cr, nil, corev1.EventTypeNormal, "TargetLocalResourceCloned", "Clone",
		"Successfully cloned target LocalResource: %s", spec.ToRepo.Url)
	log.Debug(fmt.Sprintf("Target LocalResource on branch %s", toRepo.CurrentBranch()))

	fromLocal, err := localfs.NewLocalFS(e.cfg.HomeDir)
	if err != nil {
		return fmt.Errorf("creating local filesystem: %w", err)
	}
	defer fromLocal.Cleanup()

	fromPath := "/"
	toPath := spec.ToRepo.Path
	override := spec.Override
	if len(toPath) == 0 {
		toPath = "/"
	}

	// Before the source is read for its content: a fromRef that changes in between is then written
	// with the hash of the version before, and the next Observe asks for one more update. The other
	// way round the older content would count as the new one.
	commitFooter, err := footer.LocalResourceCommitFooter(ctx, cr, e.refs)
	if err != nil {
		return fmt.Errorf("unable to compute LocalResource commit footer: %w", err)
	}
	_, _, specHash, err := footer.ParseLocalResourceCommitFooter(commitFooter)
	if err != nil {
		return fmt.Errorf("unable to read LocalResource commit footer: %w", err)
	}

	filename := spec.FromResource.FileName
	if spec.FromResource.FromYaml != nil {
		filename, err = fromLocal.WriteK8sResource(filename, *spec.FromResource.FromYaml)
		if err != nil {
			return fmt.Errorf("writing fromResource.FromYaml to local filesystem: %w", err)
		}
		log.Debug("fromResource.FromYaml written to local filesystem", "fileName", filename)
	} else if spec.FromResource.FromRef != nil {
		if e.refs == nil {
			return errors.New("getting resource from fromResource.FromRef: no cluster reader")
		}
		uRes, err := e.refs.Get(ctx, spec.FromResource.FromRef, cr.GetNamespace())
		if err != nil {
			return fmt.Errorf("getting resource from fromResource.FromRef: %w", err)
		}
		filename, err = fromLocal.WriteK8sResource(filename, runtime.RawExtension{Object: uRes})
		if err != nil {
			return fmt.Errorf("writing fromResource.FromRef to local filesystem: %w", err)
		}
		log.Debug("fromResource.FromRef written to local filesystem", "fileName", filename)
	} else if spec.FromResource.FromString != nil {
		filename, err = fromLocal.WriteStringResource(filename, *spec.FromResource.FromString)
		if err != nil {
			return fmt.Errorf("writing fromResource.FromString to local filesystem: %w", err)
		}
		log.Debug("fromResource.FromString written to local filesystem", "fileName", filename)
	}

	var values []template.TemplateValue
	if spec.PlaceholdersToOverride != nil {
		for _, p := range spec.PlaceholdersToOverride {
			values = append(values, template.TemplateValue{
				Key:   p.Name,
				Value: p.Value,
			})
		}
	}
	opts := []copier.Option{
		copier.WithOriginCopyPath(fromPath),
		copier.WithTargetCopyPath(toPath),
	}

	tplOpts, err := templatingOptions(cr.GetAnnotations(), values)
	if err != nil {
		return err
	}
	opts = append(opts, tplOpts...)

	if updateOwn {
		err = updateOwnFiles(cr, toRepo, fromLocal, toPath, opts)
	} else {
		var co *copier.Copier
		co, err = copier.NewCopier(fromLocal, toRepo.FS(), opts...)
		if err != nil {
			return fmt.Errorf("unable to create copier: %w", err)
		}
		err = co.Copy(override)
	}
	var foreign *foreignFileError
	if errors.As(err, &foreign) {
		head := ""
		if !toRepo.IsNewBranch() {
			if head, err = toRepo.GetLatestCommit(toRepo.CurrentBranch()); err != nil {
				return fmt.Errorf("unable to get latest commit from target LocalResource: %w", err)
			}
		}
		cr.Status.Refused = &localResourcev1alpha1.RefusedWrite{SpecHash: specHash, Commit: head, Message: foreign.Error()}
		return e.refuse(cr, cr.Status.Refused)
	}
	if err != nil {
		// Name the offending files on the status. The renderer's own message positions itself
		// against an anonymous template, so without this the operator sees a line number with
		// no file attached.
		var failed *copier.RenderFailed
		if errors.As(err, &failed) {
			cr.Status.TemplatingErrors = templating.StatusErrors(failed.Errors)
		}
		return fmt.Errorf("unable to copy files: %w", err)
	}
	cr.Status.TemplatingErrors = nil

	log.Debug("Origin and target LocalResource synchronized",
		"toUrl", spec.ToRepo.Url,
		"fromPath", fromPath,
		"toPath", toPath)

	commitMessage = fmt.Sprintf("%s\n\n%s", commitMessage, commitFooter)
	toLocalResourceCommitIdObj, err := toRepo.Commit(".", commitMessage, &git.IndexOptions{
		OriginRepo: nil,
		FromPath:   fromPath,
		ToPath:     toPath,
	})
	toLocalResourceCommitId := toLocalResourceCommitIdObj.String()
	if err == git.NoErrAlreadyUpToDate {
		toLocalResourceCommitId, err := toRepo.GetLatestCommit(toRepo.CurrentBranch())
		if err != nil {
			return fmt.Errorf("unable to get latest commit from target LocalResource: %w", err)
		}
		// A new branch is not on the remote yet, so it is pushed before anything is recorded.
		created, err := toRepo.PushNewBranch(toCtx, "origin", e.cfg.Insecure)
		if err != nil {
			return fmt.Errorf("unable to push target LocalResource: %w", err)
		}
		if created {
			log.Info("Target LocalResource pushed without a new commit", "branch", toRepo.CurrentBranch(), "commitId", toLocalResourceCommitId)
			e.rec.Eventf(cr, nil, corev1.EventTypeNormal, "LocalResourcePushSuccess", "Push",
				"Target LocalResource pushed branch %s", toRepo.CurrentBranch())
		} else {
			log.Debug("Target LocalResource not commited", "branch", toRepo.CurrentBranch(), "status", "repository already up-to-date")
		}

		meta.SetExternalName(cr, toLocalResourceCommitId)
		cr.Status.TargetCommitId = toLocalResourceCommitId
		cr.Status.TargetBranch = toRepo.CurrentBranch()
		cr.Status.SyncedSpecHash = specHash
		cr.Status.Refused = nil
		// There was nothing to commit, so nothing is being created.
		cr.Status.SetConditions(commonv1.Available())

		// SAME RETRY AS THE COMMITTED PATH, and this branch needs it MORE, not less.
		//
		// A bare Update here is byte-for-byte the failure #16 describes: lose the conflict and the
		// sync returns with external-create-pending set and no recorded result. This variant is the
		// one that cannot self-heal — the branch makes NO commit, so a later Observe finds no footer
		// to recognise the resource by and cannot adopt it.
		//
		// The sync retry added in #17 makes this path MORE likely to be taken, not less: a retried
		// attempt re-clones a tree that may already contain the file from the attempt that actually
		// won the push, so the commit becomes a no-op and lands exactly here.
		if err := e.updateStatusWithRetry(ctx, cr); err != nil {
			return fmt.Errorf("unable to update status: %w", err)
		}
		return nil
	} else if err != nil {
		return fmt.Errorf("unable to commit target LocalResource: %w", err)
	}
	log.Debug("Target LocalResource committed", "branch", toRepo.CurrentBranch(), "commitId", toLocalResourceCommitId)

	err = toRepo.Push(toCtx, "origin", toRepo.CurrentBranch(), e.cfg.Insecure)
	if err != nil {
		return fmt.Errorf("unable to push target LocalResource: %w", err)
	}
	log.Info("Target LocalResource pushed", "branch", toRepo.CurrentBranch(), "commitId", toLocalResourceCommitId)
	e.rec.Eventf(cr, nil, corev1.EventTypeNormal, "LocalResourcePushSuccess", "Push",
		fmt.Sprintf("Target LocalResource pushed branch %s", toRepo.CurrentBranch()))

	meta.SetExternalName(cr, toLocalResourceCommitId)
	cr.Status.TargetCommitId = toLocalResourceCommitId
	cr.Status.TargetBranch = toRepo.CurrentBranch()
	cr.Status.SyncedSpecHash = specHash
	cr.Status.Refused = nil
	if err := e.updateStatusWithRetry(ctx, cr); err != nil {
		return fmt.Errorf("unable to update status: %w", err)
	}

	return nil
}

// updateStatusWithRetry persists the sync outcome, re-reading the object when the write loses an
// optimistic-concurrency race.
//
// A LOST CONFLICT USED TO BE PERMANENT, and that is the whole bug. This write happens AFTER the
// commit has already been pushed. The reconciler holds its own copy of the object, so any
// concurrent write — the owning composition re-applying, another controller touching metadata —
// makes the update fail with "the object has been modified; please apply your changes to the latest
// version". Returning that aborts the sync with the push already done, so the create bookkeeping
// never records success: `krateo.io/external-create-pending` stays set, `external-create-succeeded`
// is never written, and every later reconcile correctly refuses to proceed with "cannot determine
// creation result". The resource is then stuck until a human removes the annotation, even though
// the work it was asked to do completed.
//
// Observed four times on one cluster, always on the LATER indices of a multi-file publish — the
// ones whose pushes land inside the contention window created by their own siblings.
//
// The write replaces cr with the object of the server, which has no external name yet, so the name
// is set again afterwards, as for a Repo: the runtime then keeps it with the outcome of the create,
// and a resource that loses its status is still known to be synced.
func (e *external) updateStatusWithRetry(ctx context.Context, cr *localResourcev1alpha1.LocalResource) error {
	pushed := meta.GetExternalName(cr)
	defer func() {
		if pushed != "" {
			meta.SetExternalName(cr, pushed)
		}
	}()
	return retry.RetryOnConflict(retry.DefaultRetry, func() error {
		err := e.kube.Status().Update(ctx, cr)
		if err == nil || !apierrors.IsConflict(err) {
			return err
		}
		// Refresh metadata (resourceVersion) from the server but KEEP the status this sync produced
		// and the external name just set, then let RetryOnConflict try the write again.
		latest := &localResourcev1alpha1.LocalResource{}
		if getErr := e.kube.Get(ctx, client.ObjectKeyFromObject(cr), latest); getErr != nil {
			return getErr
		}
		status := cr.Status
		externalName := meta.GetExternalName(cr)
		latest.DeepCopyInto(cr)
		cr.Status = status
		meta.SetExternalName(cr, externalName)
		return err
	})
}

// templatingOptions decides WHETHER to install a templating pass, and says so in one place so a
// reader does not have to reconstruct the rule from a switch buried in the sync path.
//
// Absent annotation (the default) means "template only if there is something to substitute".
// That is the safe reading: rendering is NOT a no-op on content that merely looks like a
// template, so a resource with no values to inject can only be damaged by a render pass.
// `{{- toYaml x | nindent 4 }}` and `{{ include "y" . }}` fail outright — both are Helm builtins,
// not sprig ones — and the quieter half is worse: `{{ .Values.n }}` parses, executes against an
// empty value set, and is committed as the literal string `<no value>`. This is what blocked a
// Helm chart publish (LocalResource publish-sock-shop-003). It mirrors the repo controller,
// which likewise installs a pass only when it has values.
//
// The annotation overrides that inference in either direction, because "no values" is evidence
// of intent, not a statement of it: a file can legitimately template with no inputs at all
// (`{{ now | date "2006-01-02" }}`, `{{ uuidv4 }}`, `{{ env "USER" }}`), and a file that does
// declare values can still contain regions that must survive verbatim.
func templatingOptions(annotations map[string]string, values []template.TemplateValue) ([]copier.Option, error) {
	left, right, err := templating.Delims(annotations)
	if err != nil {
		return nil, err
	}

	switch engine := annotations[templating.Annotation]; engine {
	case "":
		if len(values) > 0 {
			return []copier.Option{copier.WithGoTemplateDelims(values, left, right)}, nil
		}
		return nil, nil
	case templating.EngineGoTemplate:
		return []copier.Option{copier.WithGoTemplateDelims(values, left, right)}, nil
	case templating.EngineNone:
		return nil, nil
	default:
		// Refuse rather than guess. Silently picking a behaviour for a value nobody recognised
		// is how the mismatch this fixes went unnoticed in the first place.
		return nil, fmt.Errorf("unsupported %s %q: expected %q, %q, or the annotation to be absent",
			templating.Annotation, engine, templating.EngineGoTemplate, templating.EngineNone)
	}
}
