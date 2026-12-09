// Package leader implements the election of a single monorepo controller
// replica which handles the applications, so that the controller can be run
// with several replicas without them doing the same work at the same time.
//
// The election is made through the Kubernetes Lease API: every replica
// contends for the same Lease object and only the replica which holds it acts
// as the leader.
package leader

import (
	"context"
	"errors"
	"fmt"
	"os"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
	log "github.com/sirupsen/logrus"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/tools/leaderelection"
	"k8s.io/client-go/tools/leaderelection/resourcelock"
)

// EnvPodName is the environment variable holding the name of the pod the
// controller runs in. It is set from the downward API and makes the identity
// of the lease holder recognizable.
const EnvPodName = "MONOREPO_CONTROLLER_POD_NAME"

// electorName identifies the election in the logs of the client-go leader
// election code.
const electorName = "argocd-monorepo-controller"

// Config describes how this process takes part in the leader election.
type Config struct {
	// Enabled tells whether the leader election is used at all. When it is
	// disabled the controller handles the applications unconditionally,
	// which is only correct when a single replica of it runs.
	Enabled bool
	// LeaseName is the name of the Lease object the replicas contend for.
	LeaseName string
	// LeaseNamespace is the namespace the Lease object lives in.
	LeaseNamespace string
	// Identity distinguishes this process from the other candidates.
	Identity string
	// LeaseDuration is how long the lease is held without being renewed
	// before another candidate may take it over.
	LeaseDuration time.Duration
	// RenewDeadline is how long the leader keeps trying to renew the lease
	// before it gives up the leadership.
	RenewDeadline time.Duration
	// RetryPeriod is the interval between the attempts to acquire or renew
	// the lease.
	RetryPeriod time.Duration
}

// Validate reports whether the configuration can be used for an election. The
// constraints are the ones the client-go leader election imposes, checked here
// so that a misconfiguration is reported at startup.
func (c Config) Validate() error {
	if !c.Enabled {
		return nil
	}
	if c.LeaseName == "" {
		return errors.New("leader election lease name must not be empty")
	}
	if c.LeaseNamespace == "" {
		return errors.New("leader election lease namespace must not be empty")
	}
	if c.Identity == "" {
		return errors.New("leader election identity must not be empty")
	}
	if c.LeaseDuration <= 0 || c.RenewDeadline <= 0 || c.RetryPeriod <= 0 {
		return fmt.Errorf("leader election lease duration (%v), renew deadline (%v) and retry period (%v) must all be positive",
			c.LeaseDuration, c.RenewDeadline, c.RetryPeriod)
	}
	effective := c.EffectiveLeaseDuration()
	if effective < time.Second {
		return fmt.Errorf("leader election lease duration (%v) must be at least 1s: the lease records whole seconds only, so a shorter duration is recorded as an expired lease and every replica takes the leadership at the same time",
			c.LeaseDuration)
	}
	if effective <= c.RenewDeadline {
		if effective != c.LeaseDuration {
			return fmt.Errorf("leader election lease duration (%v), which is recorded in the lease as %v because it holds whole seconds only, must be greater than the renew deadline (%v)",
				c.LeaseDuration, effective, c.RenewDeadline)
		}
		return fmt.Errorf("leader election lease duration (%v) must be greater than the renew deadline (%v)",
			c.LeaseDuration, c.RenewDeadline)
	}
	if minRenewDeadline := time.Duration(leaderelection.JitterFactor * float64(c.RetryPeriod)); c.RenewDeadline <= minRenewDeadline {
		return fmt.Errorf("leader election renew deadline (%v) must be greater than %v, the retry period (%v) multiplied by the jitter factor (%v)",
			c.RenewDeadline, minRenewDeadline, c.RetryPeriod, leaderelection.JitterFactor)
	}
	return nil
}

// EffectiveLeaseDuration returns the lease duration as it is actually honored.
// The Lease object records whole seconds only, so a duration which is not a
// multiple of a second is rounded down, both when the leader records it and
// when the other replicas decide whether the lease has expired.
func (c Config) EffectiveLeaseDuration() time.Duration {
	return c.LeaseDuration.Truncate(time.Second)
}

// DefaultIdentity returns the identity under which this process takes part in
// the election: the name of the pod, or the hostname when the pod name is not
// known, followed by a random suffix, so that two processes which happen to
// share a name are never taken for the same lease holder.
func DefaultIdentity() (string, error) {
	name := os.Getenv(EnvPodName)
	if name == "" {
		hostname, err := os.Hostname()
		if err != nil {
			return "", fmt.Errorf("failed to determine the leader election identity: %w", err)
		}
		name = hostname
	}
	return name + "_" + uuid.NewString(), nil
}

// Callbacks are called when the leadership of this process changes. They are
// all optional.
type Callbacks struct {
	// OnStartedLeading is called when this process acquires the lease. The
	// context it gets is cancelled when the leadership is lost, so the work
	// guarded by the lease should stop once it is done.
	OnStartedLeading func(ctx context.Context)
	// OnStoppedLeading is called when this process loses a leadership it
	// held. It is not called when the process gives up contending without
	// ever having been the leader.
	OnStoppedLeading func()
	// OnNewLeader is called with the identity of every leader this process
	// observes, including itself.
	OnNewLeader func(identity string)
}

// Metrics observes the leadership of this process.
type Metrics interface {
	// SetLeader records whether this process is currently the leader.
	SetLeader(isLeader bool)
}

// Option configures an Elector.
type Option func(*Elector)

// WithMetrics makes the elector report the leadership transitions.
func WithMetrics(m Metrics) Option {
	return func(e *Elector) {
		e.metrics = m
	}
}

// Elector takes part in the leader election on behalf of this process.
type Elector struct {
	config    Config
	callbacks Callbacks
	metrics   Metrics
	elector   *leaderelection.LeaderElector
	// leading tells whether this process currently holds the lease. It is
	// kept separately from the state of the client-go elector because the
	// callback reporting the end of an election is also called when the
	// leadership was never acquired.
	leading atomic.Bool
}

// New returns an elector contending for the lease described by the
// configuration. It fails when the configuration is not valid or when the
// leader election is disabled in it.
func New(kubeclientset kubernetes.Interface, config Config, callbacks Callbacks, opts ...Option) (*Elector, error) {
	if err := config.Validate(); err != nil {
		return nil, err
	}
	if !config.Enabled {
		return nil, errors.New("cannot create a leader elector while the leader election is disabled")
	}

	if effective := config.EffectiveLeaseDuration(); effective != config.LeaseDuration {
		log.Warnf("The leader election lease duration %v is recorded in the lease as %v, because the lease holds whole seconds only",
			config.LeaseDuration, effective)
	}

	e := &Elector{
		config:    config,
		callbacks: callbacks,
	}
	for _, opt := range opts {
		opt(e)
	}

	lock := &resourcelock.LeaseLock{
		LeaseMeta: metav1.ObjectMeta{
			Name:      config.LeaseName,
			Namespace: config.LeaseNamespace,
		},
		Client: kubeclientset.CoordinationV1(),
		LockConfig: resourcelock.ResourceLockConfig{
			Identity: config.Identity,
		},
	}

	elector, err := leaderelection.NewLeaderElector(leaderelection.LeaderElectionConfig{
		Lock:          lock,
		LeaseDuration: config.LeaseDuration,
		RenewDeadline: config.RenewDeadline,
		RetryPeriod:   config.RetryPeriod,
		// The lease is given up as soon as the process shuts down
		// gracefully, so that a standby replica takes over without
		// waiting for the lease to expire.
		ReleaseOnCancel: true,
		Name:            electorName,
		Callbacks: leaderelection.LeaderCallbacks{
			OnStartedLeading: e.onStartedLeading,
			OnStoppedLeading: e.onStoppedLeading,
			OnNewLeader:      e.onNewLeader,
		},
	})
	if err != nil {
		return nil, fmt.Errorf("failed to create the leader elector: %w", err)
	}
	e.elector = elector
	// Report the initial state, so that the metric is there from the start
	// and not only once this replica has led something.
	e.reportLeader(false)

	return e, nil
}

// Run contends for the lease until ctx is done, calling the callbacks when the
// leadership changes. It blocks.
func (e *Elector) Run(ctx context.Context) {
	log.WithFields(log.Fields{
		"lease":     e.config.LeaseNamespace + "/" + e.config.LeaseName,
		"identity":  e.config.Identity,
		"duration":  e.config.LeaseDuration,
		"deadline":  e.config.RenewDeadline,
		"retryFreq": e.config.RetryPeriod,
	}).Info("Taking part in the leader election")
	e.elector.Run(ctx)
}

// IsLeader reports whether this process currently holds the lease.
func (e *Elector) IsLeader() bool {
	return e.leading.Load()
}

// Identity returns the identity this process contends under.
func (e *Elector) Identity() string {
	return e.config.Identity
}

// Leader returns the identity of the leader last observed, which is empty when
// no leader has been observed yet.
func (e *Elector) Leader() string {
	return e.elector.GetLeader()
}

func (e *Elector) onStartedLeading(ctx context.Context) {
	e.leading.Store(true)
	e.reportLeader(true)
	log.WithField("identity", e.config.Identity).Info("Acquired the leader lease")
	if e.callbacks.OnStartedLeading != nil {
		e.callbacks.OnStartedLeading(ctx)
	}
}

func (e *Elector) onStoppedLeading() {
	// This callback is called whenever the election ends, even when this
	// process never got the lease, so the leadership which was actually
	// held is reported only to the caller.
	wasLeading := e.leading.Swap(false)
	e.reportLeader(false)
	if !wasLeading {
		log.WithField("identity", e.config.Identity).Debug("Stopped contending for the leader lease without having held it")
		return
	}
	log.WithField("identity", e.config.Identity).Warn("Lost the leader lease")
	if e.callbacks.OnStoppedLeading != nil {
		e.callbacks.OnStoppedLeading()
	}
}

func (e *Elector) onNewLeader(identity string) {
	if identity != e.config.Identity {
		log.WithField("leader", identity).Info("Observed a new leader")
	}
	if e.callbacks.OnNewLeader != nil {
		e.callbacks.OnNewLeader(identity)
	}
}

func (e *Elector) reportLeader(isLeader bool) {
	if e.metrics != nil {
		e.metrics.SetLeader(isLeader)
	}
}
