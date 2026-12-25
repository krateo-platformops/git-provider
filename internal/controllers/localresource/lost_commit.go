package localresource

import (
	"fmt"

	"github.com/krateo-platformops/plumbing/conditions"
	commonv1 "github.com/krateo-platformops/provider-runtime/apis/common/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// lostTargetCommitError says, in plain words, that the file this resource committed is gone from
// the target branch, why the provider does not write it again, and what the person can do.
//
// The cause comes first because the usual reading, "the commit was pinned wrong", is wrong: the
// commit was discarded together with the history that held it, when the target repository was
// recreated or its branch was rewritten or deleted.
func lostTargetCommitError(commitID, branch, toRepoURL, why, remedy string) error {
	return fmt.Errorf(
		"the file this resource committed is gone from branch %s of %s: commit %s is no longer reachable. "+
			"This usually means the target repository was recreated or the branch was rewritten or deleted. "+
			"The provider does not write the file again because %s, so a person has to decide: "+
			"allow the provider to write it again (%s), or delete this resource.",
		branch, toRepoURL, commitID, why, remedy)
}

// blockedUntilSpecChange is the Ready condition for a state that only a change to this object's own
// spec clears: Ready=False with the reason shared across the controllers.
func blockedUntilSpecChange(message string) commonv1.Condition {
	return commonv1.Condition{
		Type:               commonv1.TypeReady,
		Status:             metav1.ConditionFalse,
		LastTransitionTime: metav1.Now(),
		Reason:             commonv1.ConditionReason(conditions.ReasonBlockedUntilSpecChange),
		Message:            message,
	}
}
