package repo

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"

	commonv1 "github.com/krateo-platformops/provider-runtime/apis/common/v1"

	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/krateo-platformops/provider-runtime/pkg/logging"
	"github.com/krateo-platformops/provider-runtime/pkg/meta"
	"github.com/krateo-platformops/provider-runtime/pkg/ratelimiter"

	"github.com/krateo-platformops/provider-runtime/pkg/reconciler"
	"github.com/krateo-platformops/provider-runtime/pkg/resource"

	repov1alpha1 "github.com/krateoplatformops/git-provider/apis/repo/v1alpha1"
	"github.com/krateoplatformops/git-provider/internal/clients/git"
	"github.com/krateoplatformops/git-provider/internal/controllers/common/footer"
	"github.com/krateoplatformops/git-provider/internal/controllers/common/option"
	"github.com/krateoplatformops/git-provider/internal/controllers/common/ratelimitkey"
	"github.com/krateoplatformops/git-provider/internal/controllers/common/refused"
	"github.com/krateoplatformops/git-provider/internal/controllers/common/templating"
	"github.com/krateoplatformops/git-provider/internal/tools/copier"
	"github.com/krateoplatformops/git-provider/internal/tools/ownns"
	"github.com/krateoplatformops/git-provider/internal/tools/serverbind"
	"github.com/krateoplatformops/git-provider/internal/tools/template"
	plumbingevent "github.com/krateo-platformops/plumbing/kubeutil/event"
	"github.com/krateo-platformops/plumbing/kubeutil/eventrecorder"
	"github.com/krateo-platformops/plumbing/ptr"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	record "k8s.io/client-go/tools/events"
	"k8s.io/client-go/util/retry"
)

var (
	errNotRepo = fmt.Errorf("managed resource is not a repo custom resource")
	homeDir    string
)

// Deprecated: prefer templating.Annotation. Kept as an alias so existing references keep
// compiling; the string itself now has a single definition, shared with the localresource
// controller so the two cannot drift.
const AnnotationTemplatingEngine = templating.Annotation

// Setup adds a controller that reconciles Token managed resources.
func Setup(mgr ctrl.Manager, o option.SetupOptions) error {
	name := reconciler.ControllerName(repov1alpha1.RepoGroupKind)

	log := o.Controller.Logger.WithValues("controller", name)

	recorder, err := eventrecorder.Create(context.Background(), mgr.GetConfig(), name, nil)
	if err != nil {
		return fmt.Errorf("failed to create event recorder: %w", err)
	}

	r := reconciler.NewReconciler(mgr,
		resource.ManagedKind(repov1alpha1.RepoGroupVersionKind),
		reconciler.WithExternalConnecter(&connector{
			kube:     mgr.GetClient(),
			log:      log,
			recorder: recorder,
		}),
		reconciler.WithPollInterval(o.Controller.PollInterval),
		reconciler.WithLogger(log),
		reconciler.WithRecorder(plumbingevent.NewAPIRecorder(recorder)),
		reconciler.WithTimeout(o.Controller.Timeout),
		reconciler.WithRateLimitGovernor(o.Controller.RateLimitGovernor),
	)

	return ctrl.NewControllerManagedBy(mgr).
		Named(name).
		WithOptions(o.Controller.ForControllerRuntime()).
		For(&repov1alpha1.Repo{}).
		Complete(ratelimiter.New(name, r, o.Controller.GlobalRateLimiter))
}

type connector struct {
	kube     client.Client
	log      logging.Logger
	recorder record.EventRecorder
}

func (c *connector) Connect(ctx context.Context, mg resource.Managed) (reconciler.ExternalClient, error) {
	cr, ok := mg.(*repov1alpha1.Repo)
	if !ok {
		return nil, errNotRepo
	}

	// A deletion needs no credential, and must not wait for one.
	if meta.WasDeleted(cr) {
		return refused.Release(), nil
	}

	var binding serverbind.Binding
	cfg, err := loadExternalClientOpts(ctx, c.kube, cr, &binding)
	if err != nil {
		if isRefusal(err) {
			// Nothing was connected to: the resource shows the refusal.
			return &refused.Client{Err: err, Binding: &binding}, nil
		}
		var missing *ownns.Missing
		if errors.As(err, &missing) {
			return &refused.Waiting{Err: missing}, nil
		}
		return nil, err
	}

	homeDir, err = os.UserHomeDir()
	if err != nil {
		homeDir = "/tmp"
	}

	log := c.log.WithValues("name", cr.Name, "namespace", cr.Namespace)

	rec := plumbingevent.NewAPIRecorder(c.recorder)
	if rec == nil {
		return nil, fmt.Errorf("failed to create event recorder")
	}

	return &external{
		kube:    c.kube,
		log:     log,
		cfg:     cfg,
		rec:     *rec,
		binding: binding,
	}, nil
}

// An ExternalClient observes, then either creates, updates, or deletes an
// external resource to ensure it reflects the managed resource's desired state.
type external struct {
	kube client.Client
	log  logging.Logger
	cfg  *externalClientOpts
	rec  plumbingevent.APIRecorder
	// binding says whether the Secrets in use name their server; Observe reports it.
	binding serverbind.Binding
}

var _ reconciler.RateLimitKeysProvider = (*external)(nil)

// RateLimitKeys implements reconciler.RateLimitKeysProvider, because every external call of a Repo
// talks to both of its remotes: Observe lists fromRepo and clones toRepo, and a sync clones both
// and pushes to toRepo. Each key is the one that remote's signals are reported under, so a call is
// deferred when either remote is refusing, and takes a slot in both. Remotes on one host with one
// credential are one scope, so they return one key.
//
// It is on the client and not the connector because Connect makes no git call: it reads Secrets
// from the cluster. Gating Connect on these keys would count calls that never reach those remotes.
func (e *external) RateLimitKeys(mg resource.Managed) ([]string, error) {
	cr, ok := mg.(*repov1alpha1.Repo)
	if !ok {
		return nil, errNotRepo
	}
	from := ratelimitkey.For(cr.Spec.FromRepo.Url, cr.Spec.FromRepo.SecretRef)
	to := ratelimitkey.For(cr.Spec.ToRepo.Url, cr.Spec.ToRepo.SecretRef)
	if from == to {
		return []string{to}, nil
	}
	return []string{from, to}, nil
}

// Observe follows the provider-runtime Ready contract (v1.8.0): every path that returns a nil
// error sets Ready, and an error returned after Ready was set is wrapped with
// reconciler.ReadyAssessed. A plain error means "could not tell", and the runtime answers it with
// Ready=Unknown/NotObserved, or with Deleting for a resource being deleted (v1.8.2).
// TestObserveSetsReady covers each success path.
func (e *external) Observe(ctx context.Context, mg resource.Managed) (reconciler.ExternalObservation, error) {
	cr, ok := mg.(*repov1alpha1.Repo)
	if !ok {
		return reconciler.ExternalObservation{}, errNotRepo
	}
	e.log.Info("Observing resource")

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
			e.log.Debug("External resource should not be deleted by provider, skip deleting.")
		} else {
			// The Repo is being deleted and nothing is removed from the target, so the runtime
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

	// A ConfigMap of another namespace is not read: it is refused here, before anything is, and
	// again where it would be read.
	if err := ownns.CheckConfigMap(cr.Spec.ConfigMapKeyRef, cr.GetNamespace()); err != nil {
		// A deletion never waits on a refusal.
		if meta.WasDeleted(cr) {
			cr.Status.SetConditions(commonv1.Deleting())
			return reconciler.ExternalObservation{ResourceExists: false, ResourceUpToDate: true}, nil
		}
		cr.Status.SetConditions(refused.Blocked(err.Error()), commonv1.ReconcileError(err))
		return reconciler.ExternalObservation{}, reconciler.ReadyAssessed(err)
	}

	if cr.Status.TargetCommitId != "" {
		meta.SetExternalName(cr, cr.Status.TargetCommitId)
	} else if name := meta.GetExternalName(cr); name != "" {
		// The external name is the pushed commit (Create sets both). A status write lost after the
		// push leaves only the name — the runtime persists it as a critical annotation — so read the
		// target commit from it rather than checking the history for "" and calling the push lost.
		cr.Status.TargetCommitId = name
	}

	if meta.GetExternalName(cr) == "" {
		// Nothing has been pushed yet, so there is nothing to use. Create, when the management
		// policy allows it, moves this to Creating.
		cr.Status.SetConditions(commonv1.Unavailable().WithMessage("the target repository has not been synced yet"))
		return reconciler.ExternalObservation{
			ResourceExists:   false,
			ResourceUpToDate: true,
		}, nil
	}
	latestCommit, err := git.GetLatestCommitRemote(ratelimitkey.WithRemote(ctx, cr.Spec.FromRepo.Url, cr.Spec.FromRepo.SecretRef), git.ListOptions{
		URL:        cr.Spec.FromRepo.Url,
		Auth:       e.cfg.FromRepoCreds,
		Insecure:   e.cfg.Insecure,
		Branch:     cr.Spec.FromRepo.Branch,
		GitCookies: e.cfg.FromRepoCookieFile,
		HomeDir:    homeDir, // Use the configured home directory for temporary files
	})

	if err != nil {
		e.log.Debug("Unable to get latest commit from origin remote repository", "msg", err.Error())
		return reconciler.ExternalObservation{}, err
	}

	isTargetRepoSynced, err := git.IsInGitCommitHistory(ratelimitkey.WithRemote(ctx, cr.Spec.ToRepo.Url, cr.Spec.ToRepo.SecretRef), git.ListOptions{
		URL:        cr.Spec.ToRepo.Url,
		Auth:       e.cfg.ToRepoCreds,
		Insecure:   e.cfg.Insecure,
		Branch:     cr.Spec.ToRepo.Branch,
		GitCookies: e.cfg.ToRepoCookieFile,
		HomeDir:    homeDir, // Use the configured home directory for temporary files
	}, cr.Status.TargetCommitId)
	if err != nil {
		e.log.Debug("Unable to check if target repo is synced", "msg", err.Error())
		return reconciler.ExternalObservation{}, err
	}

	if !isTargetRepoSynced {
		e.log.Debug("Target commit not found in target remote repository", "commitId", cr.Status.TargetCommitId, "branch", cr.Status.TargetBranch)
		if !cr.Spec.EnableUpdate {
			// Stays an error on purpose. The resource genuinely cannot be reconciled and a human
			// has to choose between re-pinning and allowing updates, so surfacing it as
			// Synced=False/ReconcileError is right — TC12 and TC13 pin that contract deliberately,
			// and TC13 covers the auto-heal once enableUpdate is flipped.
			//
			// What WAS wrong is the wording. "target commit %s not found on branch %s while
			// enableUpdate is false" describes what the check found and reads as though the commit
			// was pinned wrong. Usually it was not: the commit was discarded along with the history
			// that contained it, when the target repository was recreated or force-pushed. Nine
			// Repo CRs hit this simultaneously on one such event, and the message sent the reader
			// looking for nine bad pins (#23).
			//
			// Note this is NOT the #22 situation, despite both being reached from this function.
			// There the provider refused on an ambiguity nothing would ever resolve, so the
			// resource was stranded with no path back. Here there is a real decision for a person
			// to make, and reporting it until they make it is correct.
			//
			// Ready is False with the reason BlockedUntilSpecChange, the shared reason for "only a
			// change to this object's own spec clears this". Unavailable would say "converging",
			// which is wrong: nothing the controller does clears this, and readers that wait on
			// Ready (a composition's rollup, a Helm wait) would go on waiting until their timeout
			// instead of failing at once (#38). This is an assessment, not a failure to observe:
			// the target was read and the pushed commit is not on it. ReadyAssessed keeps it,
			// instead of the runtime replacing it with NotObserved.
			//
			// The runtime also leaves a ReadyAssessed Ready alone on a Repo being deleted, so
			// Deleting, which holds whatever the target answers, is set here for that case.
			err := unreachableTargetCommitError(
				cr.Status.TargetCommitId, cr.Status.TargetBranch, cr.Spec.ToRepo.Url)
			cr.Status.SetConditions(blockedUntilSpecChange(err.Error()), commonv1.ReconcileError(err))
			if meta.WasDeleted(cr) {
				cr.Status.SetConditions(commonv1.Deleting())
			}
			return reconciler.ExternalObservation{}, reconciler.ReadyAssessed(err)
		}
		// Same finding as above, but enableUpdate lets Update push again. Until it does, the
		// target no longer holds what this Repo pushed: Unavailable, as on the branch above.
		cr.Status.SetConditions(commonv1.Unavailable().WithMessage(fmt.Sprintf(
			"target commit %s is no longer reachable from branch %s of %s",
			cr.Status.TargetCommitId, cr.Status.TargetBranch, cr.Spec.ToRepo.Url)))
		return reconciler.ExternalObservation{
			ResourceExists:   true,
			ResourceUpToDate: false,
		}, nil
	}

	if ptr.Deref(latestCommit, "") != cr.Status.OriginCommitId {
		e.log.Debug("Origin commit is no longer the latest commit on origin repository", "commitId", cr.Status.OriginCommitId, "branch", cr.Status.OriginBranch)
		if cr.Spec.EnableUpdate {
			// The target still holds the last sync, so it is usable: Available, as on the
			// enableUpdate=false branch below. ResourceUpToDate=false carries the drift, and
			// Update pushes the newer origin commits.
			cr.Status.SetConditions(commonv1.Available())
			return reconciler.ExternalObservation{
				ResourceExists:   true,
				ResourceUpToDate: false,
			}, nil
		}
		e.log.Debug("Origin commit changed but enableUpdate is false, keeping the target repository unchanged")
	}

	cr.Status.SetConditions(commonv1.Available())

	return reconciler.ExternalObservation{
		ResourceExists:   true,
		ResourceUpToDate: true,
	}, nil
}

func (e *external) Create(ctx context.Context, mg resource.Managed) error {
	cr, ok := mg.(*repov1alpha1.Repo)
	if !ok {
		return errNotRepo
	}
	if !meta.IsActionAllowed(cr, meta.ActionCreate) {
		e.log.Debug("External resource should not be created by provider, skip creating.")
		return nil
	}
	e.log.Info("Creating resource")
	cr.Status.SetConditions(commonv1.Creating())
	return e.SyncRepos(ctx, cr, "first commit", false)
}

func (e *external) Update(ctx context.Context, mg resource.Managed) error {
	cr, ok := mg.(*repov1alpha1.Repo)
	if !ok {
		return errNotRepo
	}

	if !cr.Spec.EnableUpdate {
		e.log.Debug("External resource should not be updated by provider, skip updating.")
		return nil
	}
	if !meta.IsActionAllowed(cr, meta.ActionUpdate) {
		e.log.Debug("External resource should not be updated by provider, skip updating.")
		return nil
	}

	e.log.Info("Updating resource")
	cr.Status.SetConditions(commonv1.Creating())
	return e.SyncRepos(ctx, cr, "updated target repo with origin repo", !cr.Spec.Override)
}

func (e *external) Delete(ctx context.Context, mg resource.Managed) error {
	cr, ok := mg.(*repov1alpha1.Repo)
	if !ok {
		return errNotRepo
	}
	if !meta.IsActionAllowed(cr, meta.ActionDelete) {
		e.log.Debug("External resource should not be deleted by provider, skip deleting.")
		return nil
	}

	e.log.Info("Deleting resource")

	cr.Status.SetConditions(commonv1.Deleting())

	return nil // noop
}

func (e *external) loadValuesFromConfigMap(ctx context.Context, own string, ref *commonv1.ConfigMapKeySelector) (map[string]interface{}, error) {
	var res map[string]interface{}

	js, err := ownns.ConfigMapValue(ctx, e.kube, own, ref)
	if err != nil {
		e.log.Warn(err.Error(), "name", ref.Name, "key", ref.Key, "namespace", ref.Namespace)
		return nil, err
	}

	js = strings.TrimPrefix(js, "'")
	js = strings.TrimSuffix(js, "'")

	err = json.Unmarshal([]byte(js), &res)
	if err != nil {
		e.log.Warn(err.Error(), "json", js)
		return nil, err
	}

	return res, nil
}

func (e *external) failSync(ctx context.Context, cr *repov1alpha1.Repo, err error) error {
	if err == nil {
		return nil
	}

	cr.Status.SetConditions(commonv1.Unavailable(), commonv1.ReconcileError(err))
	return err
}

// SyncRepos copies the origin to the target and pushes. updateOwn is an update with override false:
// the files this Repo wrote are replaced, files that are not there are added, and nothing else is
// changed.
func (e *external) SyncRepos(ctx context.Context, cr *repov1alpha1.Repo, commitMessage string, updateOwn bool) error {

	spec := cr.Spec.DeepCopy()

	var altBranch *string
	if len(spec.ToRepo.CloneFromBranch) > 0 {
		altBranch = ptr.To(spec.ToRepo.CloneFromBranch)
	}

	toCtx := ratelimitkey.WithRemote(ctx, spec.ToRepo.Url, spec.ToRepo.SecretRef)
	fromCtx := ratelimitkey.WithRemote(ctx, spec.FromRepo.Url, spec.FromRepo.SecretRef)

	toRepo, err := git.Clone(toCtx, git.CloneOptions{
		URL:                     spec.ToRepo.Url,
		Auth:                    e.cfg.ToRepoCreds,
		Insecure:                e.cfg.Insecure,
		UnsupportedCapabilities: e.cfg.UnsupportedCapabilities,
		Branch:                  spec.ToRepo.Branch,
		AlternativeBranch:       altBranch,
		GitCookies:              e.cfg.ToRepoCookieFile,
		HomeDir:                 homeDir, // Use the configured home directory for temporary files
	})
	if err != nil {
		return e.failSync(ctx, cr, fmt.Errorf("cloning toRepo: %w", err))
	}
	defer toRepo.Cleanup()

	e.log.Debug("Target repo cloned", "url", spec.ToRepo.Url)
	e.rec.Event(cr, plumbingevent.Normal("TargetRepoCloned", "Reconciling", fmt.Sprintf("Successfully cloned target repo: %s", spec.ToRepo.Url)))
	e.log.Debug(fmt.Sprintf("Target repo on branch %s", toRepo.CurrentBranch()))

	fromRepo, err := git.Clone(fromCtx, git.CloneOptions{
		URL:                     spec.FromRepo.Url,
		Auth:                    e.cfg.FromRepoCreds,
		Insecure:                e.cfg.Insecure,
		UnsupportedCapabilities: e.cfg.UnsupportedCapabilities,
		Branch:                  spec.FromRepo.Branch,
		GitCookies:              e.cfg.FromRepoCookieFile,
		HomeDir:                 homeDir, // Use the configured home directory for temporary files
	})
	if err != nil {
		return e.failSync(ctx, cr, fmt.Errorf("cloning fromRepo: %w", err))
	}
	defer fromRepo.Cleanup()
	e.log.Debug("Origin repo cloned", "url", spec.FromRepo.Url)
	e.rec.Event(cr, plumbingevent.Normal("OriginRepoCloned", "Reconciling", fmt.Sprintf("Successfully cloned origin repo: %s", spec.FromRepo.Url)))
	e.log.Debug(fmt.Sprintf("Origin repo on branch %s", fromRepo.CurrentBranch()))

	fromRepoCommitId, err := fromRepo.GetLatestCommit(fromRepo.CurrentBranch())
	if err != nil {
		return e.failSync(ctx, cr, err)
	}

	fromPath := spec.FromRepo.Path
	toPath := spec.ToRepo.Path
	override := spec.Override
	if len(toPath) == 0 {
		toPath = "/"
	}
	if len(fromPath) == 0 {
		fromPath = "/"
	}
	var values map[string]interface{}
	if spec.ConfigMapKeyRef != nil {
		values, err = e.loadValuesFromConfigMap(ctx, cr.GetNamespace(), spec.ConfigMapKeyRef)
		if err != nil {
			e.log.Warn("Unable to load configmap with template data", "msg", err.Error())
			e.rec.Event(cr, plumbingevent.Warning("CannotLoadConfigMap", "Reconciling", fmt.Errorf("Unable to load configmap with template data: %s", err.Error())))

			// Stop. Continuing here is worse than failing: loadValuesFromConfigMap returns
			// (nil, err) on every error path, so `values` is nil, the `if values != nil`
			// guard below installs no templating engine, and the copy/commit/push still
			// runs — publishing files with their `{{ }}` placeholders intact and then
			// reporting Available/Synced. Because TargetCommitId then matches what was
			// pushed, the resource is terminal: it never retries and never corrects itself.
			//
			// A CR that sets configMapKeyRef has asked for substitution. If the values
			// cannot be read, the honest outcome is a failed sync, not a green one over
			// unrendered output.
			return e.failSync(ctx, cr, fmt.Errorf("unable to load configmap with template data: %w", err))
		}

		e.log.Debug("Loaded values from config map",
			"name", spec.ConfigMapKeyRef.Name,
			"key", spec.ConfigMapKeyRef.Key,
			"namespace", spec.ConfigMapKeyRef.Namespace,
			"values", values,
		)
	}
	opts := []copier.Option{
		copier.WithOriginCopyPath(fromPath),
		copier.WithTargetCopyPath(toPath),
		copier.WithSourceClone(),
		copier.WithSourceModes(),
		copier.WithIgnorePath(spec.FromRepo.KrateoIgnorePath),
	}

	tplOpts, terr := templatingOptions(cr.GetAnnotations(), values)
	if terr != nil {
		return e.failSync(ctx, cr, terr)
	}
	opts = append(opts, tplOpts...)

	if override {
		e.log.Debug("Override is true, overriding all files in target repo")
		if fromPath == "/" && toPath == "/" {
			e.rec.Event(cr, plumbingevent.Warning("OverrideWarning", "Reconciling", fmt.Errorf("Override is set to true, but originPath and targetPath are both set to '/', this will override also service files and folders like .github, .gitignore, etc. Consider using a different path for originPath or targetPath.")))
			e.log.Info("Override is set to true, but originPath and targetPath are both set to '/', this will override also service files and folders like .github, .gitignore, etc. Consider using a different path for originPath or targetPath.")
		}
	}
	var kept *repov1alpha1.KeptFiles
	if updateOwn {
		kept, err = updateOwnFiles(cr, toRepo, fromRepo.FS(), toPath, opts)
	} else {
		var co *copier.Copier
		co, err = copier.NewCopier(fromRepo.FS(), toRepo.FS(), opts...)
		if err != nil {
			return e.failSync(ctx, cr, fmt.Errorf("unable to create copier: %w", err))
		}
		err = co.Copy(override)
	}
	if err != nil {
		var failed *copier.RenderFailed
		if errors.As(err, &failed) {
			cr.Status.TemplatingErrors = templating.StatusErrors(failed.Errors)
		}
		return e.failSync(ctx, cr, fmt.Errorf("unable to copy files: %w", err))
	}
	cr.Status.TemplatingErrors = nil

	e.log.Info("Origin and target repo synchronized",
		"fromUrl", spec.FromRepo.Url,
		"toUrl", spec.ToRepo.Url,
		"fromPath", fromPath,
		"toPath", toPath)
	e.rec.Event(cr, plumbingevent.Normal("RepoSyncSuccess", "Reconciling", "Origin and target repo synchronized"))

	commitFooter, err := footer.RepoCommitFooter(cr.GetNamespace(), cr.GetName())
	if err != nil {
		return e.failSync(ctx, cr, err)
	}
	toRepoCommitIdObj, err := toRepo.Commit(".", fmt.Sprintf("%s\n\n%s", commitMessage, commitFooter), &git.IndexOptions{
		OriginRepo: fromRepo,
		FromPath:   fromPath,
		ToPath:     toPath,
	})
	if err == git.NoErrAlreadyUpToDate {
		toRepoCommitId, err := toRepo.GetLatestCommit(toRepo.CurrentBranch())
		if err != nil {
			return e.failSync(ctx, cr, fmt.Errorf("unable to get latest commit from target repo: %w", err))
		}
		// A new branch is not on the remote yet, so it is pushed before anything is recorded.
		created, err := toRepo.PushNewBranch(toCtx, "origin", e.cfg.Insecure)
		if err != nil {
			return e.failSync(ctx, cr, fmt.Errorf("unable to push target repo: %w", err))
		}
		if created {
			e.log.Info("Target repo pushed without a new commit", "branch", toRepo.CurrentBranch(), "commitId", toRepoCommitId)
			e.rec.Event(cr, plumbingevent.Normal("RepoPushSuccess", "Reconciling", fmt.Sprintf("Target repo pushed branch %s", toRepo.CurrentBranch())))
		} else {
			e.log.Info("Target repo not commited", "branch", toRepo.CurrentBranch(), "status", "repository already up-to-date")
			e.rec.Event(cr, plumbingevent.Normal("RepoAlreadyUpToDate", "Reconciling", fmt.Sprintf("Target repo already up-to-date on branch %s", toRepo.CurrentBranch())))
		}

		meta.SetExternalName(cr, toRepoCommitId)
		cr.Status.OriginCommitId = fromRepoCommitId
		cr.Status.TargetCommitId = toRepoCommitId
		cr.Status.TargetBranch = toRepo.CurrentBranch()
		cr.Status.OriginBranch = fromRepo.CurrentBranch()
		cr.Status.KeptFiles = kept

		if err := e.updateStatusWithRetry(ctx, cr); err != nil {
			return e.failSync(ctx, cr, fmt.Errorf("unable to update status: %w", err))
		}
		return nil
	} else if err != nil {
		return e.failSync(ctx, cr, fmt.Errorf("unable to commit target repo: %w", err))
	}
	toRepoCommitId := toRepoCommitIdObj.String()

	e.log.Info("Target repo committed", "branch", toRepo.CurrentBranch(), "commitId", toRepoCommitId)
	e.rec.Event(cr, plumbingevent.Normal("RepoCommitSuccess", "Reconciling", fmt.Sprintf("Target repo committed on branch %s", toRepo.CurrentBranch())))

	err = toRepo.Push(toCtx, "origin", toRepo.CurrentBranch(), e.cfg.Insecure)
	if err != nil {
		return e.failSync(ctx, cr, fmt.Errorf("unable to push target repo: %w", err))
	}
	e.log.Info("Target repo pushed", "branch", toRepo.CurrentBranch(), "commitId", toRepoCommitId)
	e.rec.Event(cr, plumbingevent.Normal("RepoPushSuccess", "Reconciling", fmt.Sprintf("Target repo pushed branch %s", toRepo.CurrentBranch())))

	meta.SetExternalName(cr, toRepoCommitId)
	cr.Status.OriginCommitId = fromRepoCommitId
	cr.Status.TargetCommitId = toRepoCommitId
	cr.Status.TargetBranch = toRepo.CurrentBranch()
	cr.Status.OriginBranch = fromRepo.CurrentBranch()
	cr.Status.KeptFiles = kept
	if err := e.updateStatusWithRetry(ctx, cr); err != nil {
		return e.failSync(ctx, cr, fmt.Errorf("unable to update status: %w", err))
	}
	return nil
}

// updateStatusWithRetry persists the sync outcome, re-reading the object when the write loses an
// optimistic-concurrency race — the LocalResource controller's fix (#16), which this controller
// never got (#26).
//
// This write happens AFTER the push. Returning its conflict made Create fail with a 409, and
// provider-runtime answers a conflict from Create by requeueing WITHOUT recording an outcome
// (reconciler.go:997-1008): `krateo.io/external-create-pending` stays, neither -succeeded nor
// -failed is written, and every later reconcile refuses with "cannot determine creation result".
// The push had landed; only its record was lost — seen on publish-e2e-bp-0928-source, the first
// publish of a blueprint, 14ms after a successful push.
//
// A status-subresource write returns the SERVER's object, whose annotations replace the copy's — so
// the external name set just before is gone from `cr` after any successful write. It is set again
// afterwards: the runtime persists it as the create's critical annotation, the one record of the
// push that does not depend on this status write having landed.
func (e *external) updateStatusWithRetry(ctx context.Context, cr *repov1alpha1.Repo) error {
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
		latest := &repov1alpha1.Repo{}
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

// templatingOptions decides which templating pass — if any — a Repo gets, in one place and with
// the same vocabulary the localresource controller uses.
//
// The two controllers have produced four defects by disagreeing about shared rules, so the
// engine names, the delimiter annotation and the accepted values all come from one package.
// What stays deliberately different is the DEFAULT: a Repo templates only when it was given
// values (spec.configMapKeyRef), and mustache remains its historical default engine.
//
// Two behaviours change, both in the direction of not guessing:
//
//   - "none" is now honoured. It previously fell through to the else branch and silently got
//     MUSTACHE, which is the opposite of what it asks for.
//   - An unrecognised value is now rejected. It previously also fell through to mustache, so a
//     typo such as "gotmeplate" silently switched engine — and mustache renders a missing key as
//     empty (AllowMissingVariables defaults to true), so the result was a quietly gutted file
//     with a green status.
func templatingOptions(annotations map[string]string, values map[string]interface{}) ([]copier.Option, error) {
	if values == nil {
		return nil, nil
	}

	engine := annotations[templating.Annotation]
	if engine == templating.EngineNone {
		return nil, nil
	}

	if engine == templating.EngineGoTemplate {
		left, right, err := templating.Delims(annotations)
		if err != nil {
			return nil, err
		}
		tplVals := make([]template.TemplateValue, 0, len(values))
		for k, v := range values {
			tplVals = append(tplVals, template.TemplateValue{Key: k, Value: fmt.Sprintf("%v", v)})
		}
		return []copier.Option{copier.WithGoTemplateDelims(tplVals, left, right)}, nil
	}

	// Mustache: the historical default, kept for compatibility. It is LEGACY, and the reasons are
	// worth stating where someone will read them:
	//   - it also uses `{{ }}`, so it collides with Helm exactly as Go templates did;
	//   - AllowMissingVariables defaults to true, so an unresolved key renders as EMPTY with no
	//     error — a silent failure rather than a loud one;
	//   - it cannot be scanned by tools/template.Validate, so status.templatingErrors carries no
	//     per-problem detail for it.
	// Prefer gotemplate with the default delimiters.
	if engine == "" || engine == templating.EngineMustache {
		return []copier.Option{copier.WithMustacheTemplate(values)}, nil
	}

	return nil, fmt.Errorf("unsupported %s %q: expected %q, %q, %q, or the annotation to be absent",
		templating.Annotation, engine,
		templating.EngineGoTemplate, templating.EngineMustache, templating.EngineNone)
}
