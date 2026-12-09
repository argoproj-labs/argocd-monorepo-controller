package mrp_controller

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	coordinationv1 "k8s.io/api/coordination/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes"
	kubefake "k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
	"k8s.io/utils/ptr"

	"github.com/argoproj/argo-cd/v3/mrp_controller/leader"
)

const (
	testNamespace = "argocd"
	testLeaseName = "argocd-monorepo-controller"
	testIdentity  = "monorepo-controller-1"
	otherIdentity = "monorepo-controller-2"
)

// testElectionConfig returns a leader election configuration with the
// durations shortened, so that the tests do not have to wait for the
// production defaults.
func testElectionConfig() leader.Config {
	return leader.Config{
		Enabled:        true,
		LeaseName:      testLeaseName,
		LeaseNamespace: testNamespace,
		Identity:       testIdentity,
		LeaseDuration:  time.Second,
		RenewDeadline:  600 * time.Millisecond,
		RetryPeriod:    100 * time.Millisecond,
	}
}

// heldLease returns a lease held by the given identity which, counted from its
// last renewal, expires after the given duration.
func heldLease(identity string, renewedAgo, leaseDuration time.Duration) *coordinationv1.Lease {
	renewTime := metav1.NewMicroTime(time.Now().Add(-renewedAgo))
	return &coordinationv1.Lease{
		ObjectMeta: metav1.ObjectMeta{
			Name:      testLeaseName,
			Namespace: testNamespace,
		},
		Spec: coordinationv1.LeaseSpec{
			HolderIdentity:       ptr.To(identity),
			LeaseDurationSeconds: ptr.To(int32(leaseDuration.Seconds())),
			AcquireTime:          &renewTime,
			RenewTime:            &renewTime,
		},
	}
}

// leaseHolder returns the identity holding the lease, which is empty when the
// lease was given up or does not exist.
func leaseHolder(ctx context.Context, kubeclientset kubernetes.Interface) string {
	lease, err := kubeclientset.CoordinationV1().Leases(testNamespace).Get(ctx, testLeaseName, metav1.GetOptions{})
	if err != nil {
		return ""
	}
	return ptr.Deref(lease.Spec.HolderIdentity, "")
}

// runInBackground runs runWhileLeading and returns the channel its result
// arrives on.
func runInBackground(t *testing.T, ctx context.Context, kubeclientset kubernetes.Interface, metrics leader.Metrics, handleApps func(context.Context)) chan error {
	t.Helper()
	result := make(chan error, 1)
	go func() {
		result <- runWhileLeading(ctx, kubeclientset, testElectionConfig(), metrics, handleApps)
	}()
	return result
}

func awaitResult(t *testing.T, result chan error) error {
	t.Helper()
	select {
	case err := <-result:
		return err
	case <-time.After(30 * time.Second):
		require.FailNow(t, "the controller did not stop")
		return nil
	}
}

func awaitSignal(t *testing.T, signal chan struct{}, message string) {
	t.Helper()
	select {
	case <-signal:
	case <-time.After(30 * time.Second):
		require.FailNow(t, message)
	}
}

// breakLeaseUpdates returns a switch which, once turned on, makes every write
// to the lease fail, the way it does when the controller cannot reach the
// Kubernetes API server anymore. That is what takes a leader's lease away: the
// lease it cannot renew expires and another replica acquires it.
func breakLeaseUpdates(kubeclientset *kubefake.Clientset) *atomic.Bool {
	var broken atomic.Bool
	kubeclientset.PrependReactor("update", "leases", func(_ k8stesting.Action) (bool, runtime.Object, error) {
		if !broken.Load() {
			return false, nil, nil
		}
		return true, nil, apierrors.NewServiceUnavailable("the API server cannot be reached")
	})
	return &broken
}

// leadershipRecorder collects the leadership transitions reported to the
// metrics.
type leadershipRecorder struct {
	reports atomic.Int64
	leader  atomic.Bool
}

func (r *leadershipRecorder) SetLeader(isLeader bool) {
	r.reports.Add(1)
	r.leader.Store(isLeader)
}

// TestRunWhileLeadingGivesTheLeaseUpOnlyAfterTheApplicationsAreDone covers the
// shutdown a SIGTERM starts: the applications being handled are finished
// first, and only then is the lease given up, so that the replica taking over
// does not act at the same time as this one.
func TestRunWhileLeadingGivesTheLeaseUpOnlyAfterTheApplicationsAreDone(t *testing.T) {
	kubeclientset := kubefake.NewClientset()
	started := make(chan struct{})
	var (
		stoppedHandling      atomic.Bool
		leaseGivenUpTooEarly atomic.Bool
	)

	handleApps := func(handlingCtx context.Context) {
		close(started)
		<-handlingCtx.Done()
		// The shutdown asked the handling to stop. The lease has to
		// stay held until this returns.
		time.Sleep(300 * time.Millisecond)
		if leaseHolder(context.WithoutCancel(handlingCtx), kubeclientset) != testIdentity {
			leaseGivenUpTooEarly.Store(true)
		}
		stoppedHandling.Store(true)
	}

	metrics := &leadershipRecorder{}
	ctx, shutdown := context.WithCancel(t.Context())
	defer shutdown()
	result := runInBackground(t, ctx, kubeclientset, metrics, handleApps)

	awaitSignal(t, started, "the controller did not start handling the applications")
	assert.Equal(t, testIdentity, leaseHolder(t.Context(), kubeclientset))
	assert.True(t, metrics.leader.Load())

	shutdown()

	require.NoError(t, awaitResult(t, result))
	assert.True(t, stoppedHandling.Load(), "the shutdown did not wait for the handling of the applications")
	assert.False(t, leaseGivenUpTooEarly.Load(), "the lease was given up while the applications were still being handled")
	assert.Empty(t, leaseHolder(t.Context(), kubeclientset), "the lease was not given up")
	assert.False(t, metrics.leader.Load())
}

// TestRunWhileLeadingReportsALostLease covers a leader which is demoted
// without being asked to shut down: the caller is told, so that the process
// can exit and contend for the lease again.
func TestRunWhileLeadingReportsALostLease(t *testing.T) {
	kubeclientset := kubefake.NewClientset()
	started := make(chan struct{})
	handlingStopped := make(chan struct{})

	handleApps := func(handlingCtx context.Context) {
		defer close(handlingStopped)
		close(started)
		<-handlingCtx.Done()
	}

	broken := breakLeaseUpdates(kubeclientset)
	result := runInBackground(t, t.Context(), kubeclientset, nil, handleApps)
	awaitSignal(t, started, "the controller did not start handling the applications")

	// The leader cannot renew its lease anymore.
	broken.Store(true)

	require.ErrorIs(t, awaitResult(t, result), ErrLostLeadership)
	awaitSignal(t, handlingStopped, "the handling of the applications was not stopped")
}

// TestRunWhileLeadingShutsDownWhileStandingBy covers the shutdown of a replica
// which never got the lease: it has nothing to finish, so it must not wait.
func TestRunWhileLeadingShutsDownWhileStandingBy(t *testing.T) {
	kubeclientset := kubefake.NewClientset(heldLease(otherIdentity, 0, 10*time.Minute))
	var handled atomic.Bool

	handleApps := func(handlingCtx context.Context) {
		handled.Store(true)
		<-handlingCtx.Done()
	}

	ctx, shutdown := context.WithCancel(t.Context())
	defer shutdown()
	result := runInBackground(t, ctx, kubeclientset, nil, handleApps)

	// Let the replica observe the lease held by the other one.
	time.Sleep(500 * time.Millisecond)
	require.False(t, handled.Load(), "a replica which does not hold the lease handled the applications")

	shutdown()
	shutdownStarted := time.Now()
	require.NoError(t, awaitResult(t, result))
	assert.Less(t, time.Since(shutdownStarted), controllerShutdownTimeout,
		"the shutdown waited for applications which were never being handled")
	assert.Equal(t, otherIdentity, leaseHolder(t.Context(), kubeclientset), "the lease of the leader was taken away")
}

// TestRunWhileLeadingRejectsAnUnusableConfig makes sure a configuration error
// is reported instead of the applications being handled without an election.
func TestRunWhileLeadingRejectsAnUnusableConfig(t *testing.T) {
	var handled atomic.Bool
	handleApps := func(_ context.Context) { handled.Store(true) }

	err := runWhileLeading(t.Context(), kubefake.NewClientset(), leader.Config{Enabled: true}, nil, handleApps)
	require.ErrorContains(t, err, "lease name must not be empty")
	assert.False(t, handled.Load())
}
