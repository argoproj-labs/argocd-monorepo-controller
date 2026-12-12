package leader

import (
	"context"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	coordinationv1 "k8s.io/api/coordination/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	kubefake "k8s.io/client-go/kubernetes/fake"
	"k8s.io/utils/ptr"
)

const (
	testNamespace = "argocd"
	testLeaseName = "argocd-monorepo-controller"
	testIdentity  = "monorepo-controller-1"
	otherIdentity = "monorepo-controller-2"
)

// testConfig returns a valid configuration with the durations shortened, so
// that the tests do not have to wait for the production defaults.
func testConfig() Config {
	return Config{
		Enabled:        true,
		LeaseName:      testLeaseName,
		LeaseNamespace: testNamespace,
		Identity:       testIdentity,
		LeaseDuration:  time.Second,
		RenewDeadline:  600 * time.Millisecond,
		RetryPeriod:    100 * time.Millisecond,
	}
}

// heldLease returns a lease held by the given identity, which expires after
// the given duration counted from its last renewal.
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

func getLease(t *testing.T, kubeclientset kubernetes.Interface) *coordinationv1.Lease {
	t.Helper()
	lease, err := kubeclientset.CoordinationV1().Leases(testNamespace).Get(t.Context(), testLeaseName, metav1.GetOptions{})
	require.NoError(t, err)
	return lease
}

// leadershipRecorder collects the leadership transitions reported to the
// metrics.
type leadershipRecorder struct {
	mu      sync.Mutex
	reports []bool
}

func (r *leadershipRecorder) SetLeader(isLeader bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.reports = append(r.reports, isLeader)
}

func (r *leadershipRecorder) Reports() []bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]bool(nil), r.reports...)
}

func TestConfigValidate(t *testing.T) {
	tests := []struct {
		name     string
		mutate   func(c *Config)
		errorMsg string
	}{
		{
			name:   "valid configuration",
			mutate: func(_ *Config) {},
		},
		{
			name: "disabled election is not validated",
			mutate: func(c *Config) {
				c.Enabled = false
				c.LeaseName = ""
				c.Identity = ""
				c.LeaseDuration = 0
			},
		},
		{
			name:     "empty lease name",
			mutate:   func(c *Config) { c.LeaseName = "" },
			errorMsg: "lease name must not be empty",
		},
		{
			name:     "empty lease namespace",
			mutate:   func(c *Config) { c.LeaseNamespace = "" },
			errorMsg: "lease namespace must not be empty",
		},
		{
			name:     "empty identity",
			mutate:   func(c *Config) { c.Identity = "" },
			errorMsg: "identity must not be empty",
		},
		{
			name:     "zero lease duration",
			mutate:   func(c *Config) { c.LeaseDuration = 0 },
			errorMsg: "must all be positive",
		},
		{
			name:     "negative renew deadline",
			mutate:   func(c *Config) { c.RenewDeadline = -time.Second },
			errorMsg: "must all be positive",
		},
		{
			name:     "zero retry period",
			mutate:   func(c *Config) { c.RetryPeriod = 0 },
			errorMsg: "must all be positive",
		},
		{
			name:     "lease duration not greater than the renew deadline",
			mutate:   func(c *Config) { c.RenewDeadline = c.LeaseDuration },
			errorMsg: "must be greater than the renew deadline",
		},
		{
			// The lease records whole seconds, so the lease the
			// other replicas see lasts a second and expires
			// before this replica stops renewing it.
			name: "lease duration rounded down to the renew deadline",
			mutate: func(c *Config) {
				c.LeaseDuration = 1500 * time.Millisecond
				c.RenewDeadline = 1200 * time.Millisecond
				c.RetryPeriod = 100 * time.Millisecond
			},
			errorMsg: "recorded in the lease as 1s",
		},
		{
			name: "lease duration rounded down to nothing",
			mutate: func(c *Config) {
				c.LeaseDuration = 900 * time.Millisecond
				c.RenewDeadline = 500 * time.Millisecond
				c.RetryPeriod = 100 * time.Millisecond
			},
			errorMsg: "must be at least 1s",
		},
		{
			// Rounding the duration down leaves it greater than
			// the renew deadline, so the election works.
			name: "lease duration rounded down but still long enough",
			mutate: func(c *Config) {
				c.LeaseDuration = 1500 * time.Millisecond
				c.RenewDeadline = 900 * time.Millisecond
				c.RetryPeriod = 100 * time.Millisecond
			},
		},
		{
			name: "renew deadline too close to the retry period",
			mutate: func(c *Config) {
				c.RetryPeriod = c.RenewDeadline
			},
			errorMsg: "multiplied by the jitter factor",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			config := testConfig()
			tt.mutate(&config)
			err := config.Validate()
			if tt.errorMsg == "" {
				require.NoError(t, err)
				return
			}
			require.ErrorContains(t, err, tt.errorMsg)
		})
	}
}

func TestDefaultIdentity(t *testing.T) {
	t.Run("uses the pod name when it is known", func(t *testing.T) {
		t.Setenv(EnvPodName, "argocd-monorepo-controller-7d9f8")

		identity, err := DefaultIdentity()
		require.NoError(t, err)
		assert.Regexp(t, `^argocd-monorepo-controller-7d9f8_[0-9a-f-]{36}$`, identity)
	})

	t.Run("falls back to the hostname", func(t *testing.T) {
		t.Setenv(EnvPodName, "")
		hostname, err := os.Hostname()
		require.NoError(t, err)

		identity, err := DefaultIdentity()
		require.NoError(t, err)
		assert.Regexp(t, `^`+hostname+`_[0-9a-f-]{36}$`, identity)
	})

	t.Run("is different for every process", func(t *testing.T) {
		t.Setenv(EnvPodName, "argocd-monorepo-controller-7d9f8")

		first, err := DefaultIdentity()
		require.NoError(t, err)
		second, err := DefaultIdentity()
		require.NoError(t, err)
		assert.NotEqual(t, first, second)
	})
}

func TestNewRejectsUnusableConfig(t *testing.T) {
	t.Run("invalid configuration", func(t *testing.T) {
		config := testConfig()
		config.LeaseName = ""

		elector, err := New(kubefake.NewClientset(), config, Callbacks{})
		require.ErrorContains(t, err, "lease name must not be empty")
		assert.Nil(t, elector)
	})

	t.Run("disabled election", func(t *testing.T) {
		config := testConfig()
		config.Enabled = false

		elector, err := New(kubefake.NewClientset(), config, Callbacks{})
		require.ErrorContains(t, err, "leader election is disabled")
		assert.Nil(t, elector)
	})
}

func TestElectorAcquiresFreeLease(t *testing.T) {
	kubeclientset := kubefake.NewClientset()
	started := make(chan struct{})
	metrics := &leadershipRecorder{}

	elector, err := New(kubeclientset, testConfig(), Callbacks{
		OnStartedLeading: func(ctx context.Context) {
			close(started)
			<-ctx.Done()
		},
	}, WithMetrics(metrics))
	require.NoError(t, err)

	cancel, finished := runElector(t, elector)

	select {
	case <-started:
	case <-time.After(10 * time.Second):
		require.Fail(t, "the elector did not acquire the free lease")
	}
	assert.True(t, elector.IsLeader())
	assert.Equal(t, testIdentity, elector.Leader())

	lease := getLease(t, kubeclientset)
	assert.Equal(t, testIdentity, ptr.Deref(lease.Spec.HolderIdentity, ""))

	cancel()
	<-finished
	assert.False(t, elector.IsLeader())
	assert.Equal(t, []bool{false, true, false}, metrics.Reports())
}

func TestElectorWaitsForALeaseHeldByAnotherReplica(t *testing.T) {
	kubeclientset := kubefake.NewClientset(heldLease(otherIdentity, 0, 10*time.Minute))
	started := make(chan struct{})
	stopped := make(chan struct{})
	observed := make(chan string, 16)

	elector, err := New(kubeclientset, testConfig(), Callbacks{
		OnStartedLeading: func(_ context.Context) { close(started) },
		OnStoppedLeading: func() { close(stopped) },
		OnNewLeader:      func(identity string) { observed <- identity },
	})
	require.NoError(t, err)

	cancel, finished := runElector(t, elector)

	select {
	case identity := <-observed:
		assert.Equal(t, otherIdentity, identity)
	case <-time.After(10 * time.Second):
		require.Fail(t, "the elector did not observe the leader holding the lease")
	}

	// The lease is held and is not about to expire, so this replica must
	// keep waiting for it.
	select {
	case <-started:
		require.Fail(t, "the elector took over a lease held by another replica")
	case <-time.After(time.Second):
	}
	assert.False(t, elector.IsLeader())

	// The leadership was never held, so its end is not reported either.
	cancel()
	<-finished
	select {
	case <-stopped:
		require.Fail(t, "the elector reported the loss of a leadership it never had")
	default:
	}

	lease := getLease(t, kubeclientset)
	assert.Equal(t, otherIdentity, ptr.Deref(lease.Spec.HolderIdentity, ""))
}

func TestElectorTakesOverAnExpiredLease(t *testing.T) {
	kubeclientset := kubefake.NewClientset(heldLease(otherIdentity, time.Minute, time.Second))
	started := make(chan struct{})

	elector, err := New(kubeclientset, testConfig(), Callbacks{
		OnStartedLeading: func(ctx context.Context) {
			close(started)
			<-ctx.Done()
		},
	})
	require.NoError(t, err)

	cancel, finished := runElector(t, elector)

	select {
	case <-started:
	case <-time.After(10 * time.Second):
		require.Fail(t, "the elector did not take over the expired lease")
	}

	lease := getLease(t, kubeclientset)
	assert.Equal(t, testIdentity, ptr.Deref(lease.Spec.HolderIdentity, ""))
	assert.Equal(t, int32(1), ptr.Deref(lease.Spec.LeaseTransitions, 0))

	cancel()
	<-finished
}

func TestElectorNotReleasesTheLeaseOnShutdown(t *testing.T) {
	kubeclientset := kubefake.NewClientset()
	started := make(chan struct{})
	stopped := make(chan struct{})

	elector, err := New(kubeclientset, testConfig(), Callbacks{
		OnStartedLeading: func(ctx context.Context) {
			close(started)
			<-ctx.Done()
		},
		OnStoppedLeading: func() { close(stopped) },
	})
	require.NoError(t, err)

	cancel, finished := runElector(t, elector)

	select {
	case <-started:
	case <-time.After(10 * time.Second):
		require.Fail(t, "the elector did not acquire the free lease")
	}

	cancel()
	<-finished

	select {
	case <-stopped:
	default:
		require.Fail(t, "the elector did not report the end of its leadership")
	}

	// The lease is given up, so that a standby replica takes over without
	// waiting for it to expire.
	lease := getLease(t, kubeclientset)
	assert.Equal(t, "monorepo-controller-1", ptr.Deref(lease.Spec.HolderIdentity, ""))
}

// runElector runs the elector in the background. It returns the function
// stopping it and a channel which is closed once it has stopped.
func runElector(t *testing.T, elector *Elector) (context.CancelFunc, chan struct{}) {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	finished := make(chan struct{})
	go func() {
		defer close(finished)
		elector.Run(ctx)
	}()
	t.Cleanup(func() {
		cancel()
		select {
		case <-finished:
		case <-time.After(10 * time.Second):
			require.Fail(t, "the elector did not stop")
		}
	})
	return cancel, finished
}
