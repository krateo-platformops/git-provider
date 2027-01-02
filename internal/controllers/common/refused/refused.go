// Package refused is the external client of a resource whose references are refused: it reads
// nothing, writes nothing and connects to nothing, and says so in the resource's conditions.
package refused

import (
	"context"

	"github.com/krateo-platformops/plumbing/conditions"
	commonv1 "github.com/krateo-platformops/provider-runtime/apis/common/v1"
	"github.com/krateo-platformops/provider-runtime/pkg/meta"
	"github.com/krateo-platformops/provider-runtime/pkg/reconciler"
	"github.com/krateo-platformops/provider-runtime/pkg/resource"
	"github.com/krateoplatformops/git-provider/internal/tools/serverbind"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// Blocked is the Ready condition for a state that only a change to the resource's own spec, or to
// what its references point at, clears: Ready=False with the reason shared across the controllers.
func Blocked(message string) commonv1.Condition {
	return commonv1.Condition{
		Type:               commonv1.TypeReady,
		Status:             metav1.ConditionFalse,
		LastTransitionTime: metav1.Now(),
		Reason:             commonv1.ConditionReason(conditions.ReasonBlockedUntilSpecChange),
		Message:            message,
	}
}

// Client is the external client for a resource whose references Err refuses.
type Client struct {
	Err error
	// Binding is what the Secrets that were read say about their server; nil or empty when the
	// references are refused before any is read.
	Binding *serverbind.Binding
}

var _ reconciler.ExternalClient = (*Client)(nil)

// Waiting is the external client of a resource whose Secret does not exist in its namespace, or may not
// be read. Creating the Secret, or giving the right, is enough, so Ready is not BlockedUntilSpecChange, which readers take as a failure: a
// Secret can arrive after the resource that uses it. What an earlier pass said about the Secrets stays.
type Waiting struct{ Err error }

var _ reconciler.ExternalClient = (*Waiting)(nil)

// Observe reports the Secret that was not read; the error makes the runtime try again.
func (w *Waiting) Observe(_ context.Context, mg resource.Managed) (reconciler.ExternalObservation, error) {
	if meta.WasDeleted(mg) {
		mg.SetConditions(commonv1.Deleting())
		return reconciler.ExternalObservation{ResourceExists: false, ResourceUpToDate: true}, nil
	}
	mg.SetConditions(commonv1.Unavailable().WithMessage(w.Err.Error()), commonv1.ReconcileError(w.Err))
	return reconciler.ExternalObservation{}, reconciler.ReadyAssessed(w.Err)
}

func (w *Waiting) Create(context.Context, resource.Managed) error { return w.Err }
func (w *Waiting) Update(context.Context, resource.Managed) error { return w.Err }
func (w *Waiting) Delete(context.Context, resource.Managed) error { return nil }

// Release is the external client for a resource that is being deleted. Nothing is removed from any
// repository when such a resource goes, so no Secret is read and no server is connected to, and the
// deletion does not depend on a Secret that may be gone already.
func Release() *Client { return &Client{} }

// Observe reports the refusal: Ready is False with BlockedUntilSpecChange and the error is
// ReadyAssessed, so the runtime keeps it. A resource being deleted is released: nothing was
// created, and a deletion never waits on a refusal.
func (c *Client) Observe(_ context.Context, mg resource.Managed) (reconciler.ExternalObservation, error) {
	if meta.WasDeleted(mg) {
		mg.SetConditions(commonv1.Deleting())
		return reconciler.ExternalObservation{ResourceExists: false, ResourceUpToDate: true}, nil
	}
	// The condition about the Secrets comes from the same reading as the refusal.
	if cond, ok := c.Binding.Condition(); ok {
		mg.SetConditions(cond)
	} else if mg.GetCondition(serverbind.ConditionType).Reason != "" {
		mg.SetConditions(serverbind.NotRead())
	}
	mg.SetConditions(Blocked(c.Err.Error()), commonv1.ReconcileError(c.Err))
	return reconciler.ExternalObservation{}, reconciler.ReadyAssessed(c.Err)
}

func (c *Client) Create(context.Context, resource.Managed) error { return c.Err }
func (c *Client) Update(context.Context, resource.Managed) error { return c.Err }
func (c *Client) Delete(context.Context, resource.Managed) error { return nil }
