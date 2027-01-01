package localresource

import (
	"context"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	dynamicfake "k8s.io/client-go/dynamic/fake"

	localresourcev1alpha1 "github.com/krateoplatformops/git-provider/apis/localresource/v1alpha1"
)

// updateEvents takes the events sent so far and counts those that report an update.
func (l *lifecycle) updateEvents() int {
	n := 0
	for {
		select {
		case event := <-l.events:
			if strings.Contains(event, "UpdatedExternalResource") {
				n++
			}
		default:
			return n
		}
	}
}

// With syncEnabled off nothing is updated, so no update is reported, whatever became of the source
// of a file that was committed.
func TestNoUpdateIsReportedWithSyncDisabled(t *testing.T) {
	t.Run("a changed source", func(t *testing.T) {
		l := newLifecycle(t, false)
		l.converge()
		before := l.snapshot()
		l.source(second)
		l.updateEvents()

		l.settle(4)

		require.Zero(t, l.updateEvents())
		require.Equal(t, before, l.snapshot())
		requireReady(t, l)

		// The control: with syncEnabled on, the update is made and reported.
		l.change(func(cr *localresourcev1alpha1.LocalResource) { cr.Spec.SyncEnabled = true })
		l.settle(4)
		require.Equal(t, 1, l.updateEvents())
		l.requireFile(ownFile, second)
	})

	t.Run("a deleted source", func(t *testing.T) {
		cluster := dynamicfake.NewSimpleDynamicClient(runtime.NewScheme())
		source := cluster.Resource(configMaps).Namespace("team-a")
		_, err := source.Create(context.Background(), referenced("1"), metav1.CreateOptions{})
		require.NoError(t, err)
		l := newLifecycleWith(t, false, lifecycleOptions{mutate: fromConfigMap, dynamic: cluster})
		l.converge()
		require.NoError(t, source.Delete(context.Background(), "source", metav1.DeleteOptions{}))
		l.updateEvents()

		l.settle(4)

		require.Zero(t, l.updateEvents())
		requireReady(t, l)
	})
}
