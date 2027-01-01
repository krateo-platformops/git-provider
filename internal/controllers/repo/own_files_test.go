package repo

import (
	"context"
	"fmt"
	"testing"

	commonv1 "github.com/krateo-platformops/provider-runtime/apis/common/v1"
	"github.com/krateo-platformops/provider-runtime/pkg/ratelimit"
	"github.com/krateo-platformops/provider-runtime/pkg/reconciler"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	repov1alpha1 "github.com/krateoplatformops/git-provider/apis/repo/v1alpha1"
	"github.com/krateoplatformops/git-provider/internal/clients/git/gittest"
	"github.com/krateoplatformops/git-provider/internal/controllers/common/footer"
)

// A Repo with enableUpdate true and override false, unless a test says otherwise. The origin
// starts with app.yaml and config.yaml.

const (
	appFile    = "app.yaml"
	configFile = "config.yaml"
	otherFile  = "other.yaml"
	firstText  = "version: 1\n"
	secondText = "version: 2\n"
	thirdText  = "version: 3\n"
	handText   = "changed by a person\n"
)

type lifecycle struct {
	t              *testing.T
	r              *reconciler.Reconciler
	kube           client.Client
	key            types.NamespacedName
	origin, target *gittest.Repo
	toSrv          *gittest.Server
}

func newLifecycle(t *testing.T, mutate func(cr *repov1alpha1.Repo)) *lifecycle {
	t.Helper()
	l := &lifecycle{t: t, origin: gittest.NewRepo(t, branch), target: gittest.NewRepo(t, branch)}
	// The same first commit on both sides, so that its file never differs.
	l.origin.Commit("seed")
	l.target.Commit("seed")
	l.origin.WriteFile(appFile, firstText, "add the app")
	l.origin.WriteFile(configFile, firstText, "add the configuration")

	fromSrv := gittest.Serve(t, l.origin)
	l.toSrv = gittest.Serve(t, l.target)
	cr := repoBetween(remote(fromSrv.URL, "read-token"), remote(l.toSrv.URL, "write-token"))
	cr.Spec.EnableUpdate = true
	if mutate != nil {
		mutate(cr)
	}
	l.key = types.NamespacedName{Namespace: cr.Namespace, Name: cr.Name}

	g, err := ratelimit.New(ratelimit.Options{MaxConcurrentReconciles: 1})
	require.NoError(t, err)
	l.r, l.kube = governedReconciler(t, cr, g)
	return l
}

func (l *lifecycle) settle(n int) {
	l.t.Helper()
	for i := 0; i < n; i++ {
		_, _ = l.r.Reconcile(context.Background(), reconcile.Request{NamespacedName: l.key})
	}
}

func (l *lifecycle) cr() *repov1alpha1.Repo {
	l.t.Helper()
	got := &repov1alpha1.Repo{}
	require.NoError(l.t, l.kube.Get(context.Background(), l.key, got))
	return got
}

func (l *lifecycle) change(change func(cr *repov1alpha1.Repo)) {
	l.t.Helper()
	cr := l.cr()
	change(cr)
	require.NoError(l.t, l.kube.Update(context.Background(), cr))
}

// synced lets the resource settle and checks that it took the head of the origin into account, is
// Available, and writes nothing more.
func (l *lifecycle) synced() {
	l.t.Helper()
	l.settle(8)
	cr := l.cr()
	require.Equal(l.t, l.origin.Head(), cr.Status.OriginCommitId)
	require.Equal(l.t, commonv1.ReasonAvailable, cr.GetCondition(commonv1.TypeReady).Reason)
	head := l.target.Head()
	l.settle(3)
	require.Equal(l.t, head, l.target.Head(), "a settled resource writes nothing")
}

func (l *lifecycle) requireFile(name, want string) {
	l.t.Helper()
	got, ok := l.target.File(name)
	require.True(l.t, ok, "%s is not on the branch", name)
	require.Equal(l.t, want, got, name)
}

func (l *lifecycle) requireKept(files ...string) {
	l.t.Helper()
	kept := l.cr().Status.KeptFiles
	if len(files) == 0 {
		require.Nil(l.t, kept)
		return
	}
	require.NotNil(l.t, kept, "the status names no file")
	require.Equal(l.t, files, kept.Files)
	require.Equal(l.t, len(files), kept.Count)
}

func footerOf(t *testing.T, name string) string {
	t.Helper()
	f, err := footer.RepoCommitFooter("team-a", name)
	require.NoError(t, err)
	return "a commit\n\n" + f
}

func overrideOn(cr *repov1alpha1.Repo) { cr.Spec.Override = true }

func TestUpdateReplacesItsOwnFiles(t *testing.T) {
	for name, folder := range map[string]string{"at the root": "", "in a folder": "deploy/"} {
		t.Run(name, func(t *testing.T) {
			l := newLifecycle(t, func(cr *repov1alpha1.Repo) { cr.Spec.ToRepo.Path = "/" + folder })
			l.synced()
			l.requireFile(folder+appFile, firstText)
			l.target.WriteFile(folder+otherFile, handText, "a person adds a file")

			l.origin.WriteFile(appFile, secondText, "change the app")
			l.origin.WriteFile("new.yaml", firstText, "add a file")
			l.synced()
			l.requireFile(folder+appFile, secondText)
			l.requireFile(folder+"new.yaml", firstText)
			l.requireFile(folder+configFile, firstText)
			l.requireFile(folder+otherFile, handText)
			l.requireKept()

			// A file written by an update is its own as well, and so is one that goes back.
			l.origin.WriteFile(appFile, firstText, "change the app back")
			l.origin.WriteFile("new.yaml", thirdText, "change the new file")
			l.synced()
			l.requireFile(folder+appFile, firstText)
			l.requireFile(folder+"new.yaml", thirdText)
			l.requireKept()
		})
	}
}

func TestUpdateKeepsAFileChangedByHand(t *testing.T) {
	l := newLifecycle(t, nil)
	l.synced()
	l.target.WriteFile(appFile, handText, "a person edits it")

	// The other file still arrives.
	l.origin.WriteFile(appFile, secondText, "change the app")
	l.origin.WriteFile(configFile, secondText, "change the configuration")
	l.synced()
	l.requireFile(appFile, handText)
	l.requireFile(configFile, secondText)
	l.requireKept(appFile)

	// A person who takes the content of the source over ends the difference.
	l.target.WriteFile(appFile, thirdText, "a person takes the next version")
	l.origin.WriteFile(appFile, thirdText, "change the app again")
	l.synced()
	l.requireKept()
}

// The control of the test above, and the way out it has.
func TestOverrideReplacesAFileChangedByHand(t *testing.T) {
	l := newLifecycle(t, nil)
	l.synced()
	l.target.WriteFile(appFile, handText, "a person edits it")
	l.target.WriteFile(otherFile, handText, "a person adds a file")
	l.origin.WriteFile(appFile, secondText, "change the app")
	l.synced()
	l.requireKept(appFile)

	l.change(overrideOn)
	l.origin.WriteFile(configFile, secondText, "change the configuration")
	l.synced()
	l.requireFile(appFile, secondText)
	l.requireFile(configFile, secondText)
	l.requireFile(otherFile, handText)
	l.requireKept()

	// What override true wrote is its own afterwards.
	l.change(func(cr *repov1alpha1.Repo) { cr.Spec.Override = false })
	l.origin.WriteFile(appFile, thirdText, "change the app again")
	l.synced()
	l.requireFile(appFile, thirdText)
	l.requireKept()
}

func TestUpdateAfterAnotherWriter(t *testing.T) {
	for name, tc := range map[string]struct {
		writer string
		kept   bool
	}{
		"another Repo": {writer: "another", kept: true},
		// The control: the same commit naming this Repo is its own.
		"this Repo": {writer: "sample"},
	} {
		t.Run(name, func(t *testing.T) {
			l := newLifecycle(t, nil)
			l.synced()
			l.target.WriteFile(appFile, thirdText, footerOf(t, tc.writer))
			l.origin.WriteFile(appFile, secondText, "change the app")
			l.synced()
			if tc.kept {
				l.requireFile(appFile, thirdText)
				l.requireKept(appFile)
				return
			}
			l.requireFile(appFile, secondText)
			l.requireKept()
		})
	}
}

// The only changed file is kept: there is nothing to commit, and the update is not asked again.
func TestUpdateWithNothingToCommit(t *testing.T) {
	l := newLifecycle(t, nil)
	l.synced()
	requestsPerPass := func() int {
		before := l.toSrv.Requests()
		l.settle(1)
		return l.toSrv.Requests() - before
	}
	perPass := requestsPerPass()
	head := l.target.WriteFile(appFile, handText, "a person edits it")

	l.origin.WriteFile(appFile, secondText, "change the app")
	l.synced()
	require.Equal(t, head, l.target.Head())
	l.requireKept(appFile)
	require.Equal(t, perPass, requestsPerPass())
}

// Commits of older versions name no resource, so nothing says which Repo wrote their files. They
// are kept, until override true writes them.
func TestUpdateKeepsAFileOfAnOlderVersion(t *testing.T) {
	l := newLifecycle(t, nil)
	l.target.WriteFile(appFile, firstText, "first commit")
	l.target.WriteFile(configFile, firstText, "updated target repo with origin repo")
	l.synced()

	l.origin.WriteFile(appFile, secondText, "change the app")
	l.synced()
	l.requireFile(appFile, firstText)
	// The file that does not differ is not named.
	l.requireKept(appFile)

	l.change(overrideOn)
	l.origin.WriteFile(appFile, thirdText, "change the app again")
	l.synced()
	l.requireFile(appFile, thirdText)
	l.requireKept()
}

func TestUpdateDeletesNothing(t *testing.T) {
	l := newLifecycle(t, nil)
	l.synced()
	l.origin.RemoveFile(configFile, "remove the configuration")
	l.origin.WriteFile(appFile, secondText, "change the app")
	l.synced()
	l.requireFile(appFile, secondText)
	l.requireFile(configFile, firstText)
	l.requireKept()
}

// Names and content with placeholders are compared as they are in the target.
func TestUpdateOfTemplatedFiles(t *testing.T) {
	l := newLifecycle(t, func(cr *repov1alpha1.Repo) {
		cr.Spec.ToRepo.Path = "/{{ team }}"
		cr.Spec.ConfigMapKeyRef = &commonv1.ConfigMapKeySelector{
			Reference: commonv1.Reference{Name: "values", Namespace: "team-a"}, Key: "values",
		}
	})
	require.NoError(t, l.kube.Create(context.Background(), &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: "values", Namespace: "team-a"},
		Data:       map[string]string{"values": `{"team":"blue"}`},
	}))
	l.origin.WriteFile("{{ team }}-a.yaml", "team: {{ team }}\n", "add a template")
	l.origin.WriteFile("{{ team }}-b.yaml", "team: {{ team }}\n", "add another template")
	l.synced()
	l.requireFile("blue/blue-a.yaml", "team: blue\n")
	l.target.WriteFile("blue/blue-b.yaml", handText, "a person edits it")

	l.origin.WriteFile("{{ team }}-a.yaml", "owner: {{ team }}\n", "change the template")
	l.origin.WriteFile("{{ team }}-b.yaml", "owner: {{ team }}\n", "change the other template")
	l.synced()
	l.requireFile("blue/blue-a.yaml", "owner: blue\n")
	l.requireFile("blue/blue-b.yaml", handText)
	l.requireKept("blue/blue-b.yaml")
}

// Something else where the source has a file or a folder is left as it is, and the other files arrive.
func TestUpdateWithSomethingElseInTheWay(t *testing.T) {
	for name, tc := range map[string]struct {
		prepare func(target *gittest.Repo)
		kept    string
	}{
		"a file in place of a folder": {
			prepare: func(target *gittest.Repo) {
				target.RemoveFile("folder/part.yaml", "a person removes it")
				target.WriteFile("folder", handText, "a person adds a file")
			},
			kept: "folder/part.yaml",
		},
		"a link in place of a folder": {
			prepare: func(target *gittest.Repo) {
				target.WriteFile("plain/"+otherFile, handText, "a person adds a folder")
				target.ReplaceByLink("folder", "plain", "a person links to it")
			},
			kept: "folder/part.yaml",
		},
		"a link in place of a file": {
			prepare: func(target *gittest.Repo) {
				target.ReplaceByLink(configFile, appFile, "a person links to the app")
			},
			kept: configFile,
		},
		"a folder in place of a file": {
			prepare: func(target *gittest.Repo) {
				target.RemoveFile(configFile, "a person removes it")
				target.WriteFile(configFile+"/"+otherFile, handText, "a person adds a folder")
			},
			kept: configFile,
		},
	} {
		t.Run(name, func(t *testing.T) {
			l := newLifecycle(t, nil)
			l.origin.WriteFile("folder/part.yaml", firstText, "add a folder")
			l.synced()
			tc.prepare(l.target)

			l.origin.WriteFile(appFile, secondText, "change the app")
			l.origin.WriteFile(configFile, secondText, "change the configuration")
			l.origin.WriteFile("folder/part.yaml", secondText, "change the part")
			l.synced()
			l.requireFile(appFile, secondText)
			l.requireKept(tc.kept)
			_, written := l.target.File("plain/part.yaml")
			require.False(t, written, "nothing is written through a link")
		})
	}
}

// toRepo.path itself may be a link to another folder: new files arrive there.
func TestUpdateThroughALinkedTargetPath(t *testing.T) {
	l := newLifecycle(t, func(cr *repov1alpha1.Repo) { cr.Spec.ToRepo.Path = "/current" })
	l.target.WriteFile("releases/"+otherFile, handText, "a person adds a folder")
	l.target.WriteFile("current", "", "a placeholder for the link")
	l.target.ReplaceByLink("current", "releases", "a person links to it")
	l.synced()
	l.requireFile("releases/"+appFile, firstText)

	l.origin.WriteFile("new.yaml", firstText, "add a file")
	l.synced()
	l.requireFile("releases/new.yaml", firstText)
	l.requireFile("releases/"+otherFile, handText)
}

func TestCommitsNameTheRepo(t *testing.T) {
	l := newLifecycle(t, nil)
	l.synced()
	l.origin.WriteFile(appFile, secondText, "change the app")
	l.synced()

	messages := l.target.Messages()
	require.Len(t, messages, 3)
	for i, first := range []string{"updated target repo with origin repo", "first commit"} {
		require.Contains(t, messages[i], first+"\n\n")
		namespace, name, err := footer.ParseRepoCommitFooter(messages[i])
		require.NoError(t, err)
		require.Equal(t, l.key, types.NamespacedName{Namespace: namespace, Name: name})
	}
	// The control: the commit that was there names no Repo.
	_, _, err := footer.ParseRepoCommitFooter(messages[2])
	require.Error(t, err)
}

const (
	scriptFile    = "run.sh"
	plainMode     = "100644"
	executeMode   = "100755"
	scriptContent = "#!/bin/sh\n"
)

func (l *lifecycle) requireMode(name, want string) {
	l.t.Helper()
	require.Equal(l.t, want, l.target.Mode(name), name)
}

// A new file has the mode of the source file, on the first sync and on an update.
func TestNewFilesHaveTheModeOfTheSource(t *testing.T) {
	for name, mutate := range map[string]func(cr *repov1alpha1.Repo){"override false": nil, "override true": overrideOn} {
		t.Run(name, func(t *testing.T) {
			l := newLifecycle(t, mutate)
			l.origin.WriteFile(scriptFile, scriptContent, "add a script")
			l.origin.SetExecutable(scriptFile, true, "make it executable")
			l.synced()
			l.requireMode(scriptFile, executeMode)
			l.requireMode(appFile, plainMode)

			l.origin.WriteFile("tools/"+scriptFile, scriptContent, "add another script")
			l.origin.SetExecutable("tools/"+scriptFile, true, "make it executable")
			l.synced()
			l.requireMode("tools/"+scriptFile, executeMode)
			l.requireKept()
		})
	}
}

// Only the mode differs, and the file is this Repo's own or override is true.
func TestUpdateOfTheModeAlone(t *testing.T) {
	for name, mutate := range map[string]func(cr *repov1alpha1.Repo){"own file": nil, "override true": overrideOn} {
		t.Run(name, func(t *testing.T) {
			l := newLifecycle(t, mutate)
			l.synced()
			l.requireMode(appFile, plainMode)

			l.origin.SetExecutable(appFile, true, "make the app executable")
			l.synced()
			l.requireMode(appFile, executeMode)
			l.requireFile(appFile, firstText)
			l.requireKept()

			l.origin.SetExecutable(appFile, false, "make the app plain")
			l.synced()
			l.requireMode(appFile, plainMode)
			l.requireFile(appFile, firstText)
			l.requireKept()
		})
	}
}

// A mode that a person set stays, and the file is named, until override true writes it.
func TestUpdateKeepsAModeChangedByHand(t *testing.T) {
	for name, tc := range map[string]struct {
		source, target string
		executable     bool
	}{
		"made executable": {source: plainMode, target: executeMode},
		"made plain":      {source: executeMode, target: plainMode, executable: true},
	} {
		t.Run(name, func(t *testing.T) {
			l := newLifecycle(t, nil)
			if tc.executable {
				l.origin.SetExecutable(appFile, true, "make the app executable")
			}
			l.synced()
			l.requireMode(appFile, tc.source)
			l.target.SetExecutable(appFile, !tc.executable, "a person changes the mode")

			l.origin.WriteFile(configFile, secondText, "change the configuration")
			l.synced()
			l.requireMode(appFile, tc.target)
			l.requireFile(configFile, secondText)
			l.requireKept(appFile)

			l.change(overrideOn)
			l.origin.WriteFile(configFile, thirdText, "change the configuration again")
			l.synced()
			l.requireMode(appFile, tc.source)
			l.requireKept()
		})
	}
}

func TestModeOfATemplatedFile(t *testing.T) {
	const source = "{{ team }}.sh"
	l := newLifecycle(t, func(cr *repov1alpha1.Repo) {
		cr.Spec.ConfigMapKeyRef = &commonv1.ConfigMapKeySelector{
			Reference: commonv1.Reference{Name: "values", Namespace: "team-a"}, Key: "values",
		}
	})
	require.NoError(t, l.kube.Create(context.Background(), &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: "values", Namespace: "team-a"},
		Data:       map[string]string{"values": `{"team":"blue"}`},
	}))
	l.origin.WriteFile(source, "echo {{ team }}\n", "add a script")
	l.origin.SetExecutable(source, true, "make it executable")
	l.synced()
	l.requireFile("blue.sh", "echo blue\n")
	l.requireMode("blue.sh", executeMode)

	l.origin.WriteFile(source, "printf {{ team }}\n", "change the script")
	l.synced()
	l.requireFile("blue.sh", "printf blue\n")
	l.requireMode("blue.sh", executeMode)
	l.requireKept()
}

func TestKeptFilesAreBounded(t *testing.T) {
	require.Nil(t, keptFiles(nil))

	var files []string
	for i := maxKeptFiles + 5; i > 0; i-- {
		files = append(files, fmt.Sprintf("/file-%02d", i))
	}
	kept := keptFiles(files)
	require.Equal(t, maxKeptFiles+5, kept.Count)
	require.Len(t, kept.Files, maxKeptFiles)
	require.Equal(t, "file-01", kept.Files[0])
	require.Equal(t, "file-20", kept.Files[maxKeptFiles-1])
}
