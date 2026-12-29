package repo

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/events"

	commonv1 "github.com/krateo-platformops/provider-runtime/apis/common/v1"
	"github.com/krateo-platformops/provider-runtime/pkg/logging"
	repov1alpha1 "github.com/krateoplatformops/git-provider/apis/repo/v1alpha1"
	"github.com/krateoplatformops/git-provider/internal/tools/serverbind"
)

// ---- the server a Secret may be sent to ----

func TestSecretsAreSentOnlyToTheServersTheyName(t *testing.T) {
	cases := map[string]struct {
		from, to map[string]string
		refused  bool
	}{
		"each names its server": {
			from: map[string]string{serverbind.AnnotationServerHost: "github.com"},
			to:   map[string]string{serverbind.AnnotationServerHost: "git.example.com:8443"},
		},
		"neither names a server": {},
		"the from Secret lists another server": {
			from:    map[string]string{serverbind.AnnotationServerHost: "gitlab.com"},
			refused: true,
		},
		"the to Secret lists the host without the port": {
			to:      map[string]string{serverbind.AnnotationServerHost: "git.example.com"},
			refused: true,
		},
		"present but empty": {
			from:    map[string]string{serverbind.AnnotationServerHost: ""},
			refused: true,
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			kube, _ := counting(secret("from", tc.from), secret("to", tc.to))
			cr := repoWith(sel("", "from", "token"), sel("", "to", "token"))
			var binding serverbind.Binding

			_, err := loadExternalClientOpts(context.Background(), kube, cr, &binding)

			if tc.refused {
				var refusal *serverbind.Refusal
				require.ErrorAs(t, err, &refusal)
				require.True(t, isRefusal(err))
				return
			}
			require.NoError(t, err)
		})
	}
}

// The hint names the Secret and says what to add, taken from the url of the repository it is used for.
func TestHintNamesEachSecretAndItsServer(t *testing.T) {
	kube, _ := counting(secret("from", nil), secret("to", map[string]string{serverbind.AnnotationServerHost: "git.example.com:8443"}))
	cr := repoWith(sel("", "from", "token"), sel("", "to", "token"))
	var binding serverbind.Binding

	_, err := loadExternalClientOpts(context.Background(), kube, cr, &binding)
	require.NoError(t, err)

	cond, ok := binding.Condition()
	require.True(t, ok)
	require.Equal(t, metav1.ConditionFalse, cond.Status)
	require.Equal(t, `Secret "from" doesn't say which server it may be sent to. Add the annotation git.krateo.io/server-host: "github.com" to it.`, cond.Message)

	// Observe reports it, and leaves Ready and Synced to the rest of the pass.
	e := &external{kube: kube, log: logging.NewNopLogger(), cfg: &externalClientOpts{}, binding: binding}
	cr.Status.TargetCommitId = ""
	_, _ = e.Observe(context.Background(), cr)
	got := cr.GetCondition(serverbind.ConditionType)
	require.Equal(t, metav1.ConditionFalse, got.Status)
	require.EqualValues(t, "ServerNotNamed", got.Reason)
	require.Equal(t, cond.Message, got.Message)
}

func TestRequireNamedRefusesASecretThatNamesNoServer(t *testing.T) {
	defer func(old bool) { serverbind.RequireNamed = old }(serverbind.RequireNamed)
	serverbind.RequireNamed = true
	kube, _ := counting(secret("from", nil), secret("to", nil))
	cr := repoWith(sel("", "from", "token"), sel("", "to", "token"))

	_, err := observeRefused(t, kube, cr)

	require.Error(t, err)
	require.Equal(t, `Secret "from" doesn't say which server it may be sent to. Add the annotation git.krateo.io/server-host: "github.com" to it.`,
		cr.GetCondition(commonv1.TypeReady).Message)
}

// A refusal of one Secret does not leave the others out of the condition.
func TestConditionOfARefusedRepoCoversBothSecrets(t *testing.T) {
	kube, _ := counting(secret("from", map[string]string{serverbind.AnnotationServerHost: "gitlab.com"}), secret("to", nil))
	cr := repoWith(sel("", "from", "token"), sel("", "to", "token"))

	_, err := observeRefused(t, kube, cr)

	require.Error(t, err)
	require.Equal(t, commonv1.ReasonReconcileError, cr.GetCondition(commonv1.TypeSynced).Reason)
	cond := cr.GetCondition(serverbind.ConditionType)
	require.Equal(t, metav1.ConditionFalse, cond.Status)
	require.EqualValues(t, "ServerNotNamed", cond.Reason)
	require.Contains(t, cond.Message, `Secret "to"`)
	require.NotContains(t, cond.Message, `Secret "from"`)
}

// A reference that is refused before anything is read leaves nothing to say about its Secret.
func TestConditionOfARepoWhoseSecretIsNotReadIsUnknown(t *testing.T) {
	kube, _ := counting(secret("from", nil), secret("to", nil))
	cr := repoWith(sel("elsewhere", "from", "token"), sel("", "to", "token"))
	cr.SetConditions(commonv1.Condition{Type: serverbind.ConditionType, Status: metav1.ConditionFalse, Reason: "ServerNotNamed"})

	_, err := observeRefused(t, kube, cr)

	require.Error(t, err)
	cond := cr.GetCondition(serverbind.ConditionType)
	require.Equal(t, metav1.ConditionUnknown, cond.Status)
	require.EqualValues(t, "SecretNotRead", cond.Reason)
}

// A Repo that stops using a Secret stops counting it.
func TestConditionOfARepoThatUsesNoSecretAnyMore(t *testing.T) {
	kube, _ := counting(secret("from", nil), secret("to", nil))
	observe := func(cr *repov1alpha1.Repo) {
		t.Helper()
		ext, err := (&connector{kube: kube, log: logging.NewNopLogger(), recorder: events.NewFakeRecorder(8)}).Connect(context.Background(), cr)
		require.NoError(t, err)
		_, err = ext.Observe(context.Background(), cr)
		require.NoError(t, err)
	}

	cr := repoWith(sel("", "from", "token"), sel("", "to", "token"))
	observe(cr)
	require.EqualValues(t, "ServerNotNamed", cr.GetCondition(serverbind.ConditionType).Reason)

	cr.Spec.FromRepo.SecretRef, cr.Spec.ToRepo.SecretRef = nil, nil
	observe(cr)
	cond := cr.GetCondition(serverbind.ConditionType)
	require.Equal(t, metav1.ConditionTrue, cond.Status)
	require.EqualValues(t, "NoSecretInUse", cond.Reason)

	// A Repo that never used one is not given the condition.
	never := repoWith(nil, nil)
	observe(never)
	require.Empty(t, never.GetCondition(serverbind.ConditionType).Reason)
}

// A Secret that could not be read is not spoken for.
func TestConditionOfARefusedRepoWithAnUnreadableSecret(t *testing.T) {
	kube, _ := counting(secret("from", map[string]string{serverbind.AnnotationServerHost: "gitlab.com"}))
	cr := repoWith(sel("", "from", "token"), sel("", "to", "token"))

	_, err := observeRefused(t, kube, cr)

	require.Error(t, err)
	cond := cr.GetCondition(serverbind.ConditionType)
	require.Equal(t, metav1.ConditionUnknown, cond.Status)
	require.EqualValues(t, "SecretNotRead", cond.Reason)
}
