package mrp_controller

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"sync/atomic"
	"time"

	"github.com/redis/go-redis/v9"
	log "github.com/sirupsen/logrus"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/tools/cache"

	repoapiclient "github.com/argoproj/argo-cd/v3/reposerver/apiclient"
	"github.com/argoproj/argo-cd/v3/util/db"

	mrp_controller "github.com/argoproj/argo-cd/v3/mrp_controller/controller"
	"github.com/argoproj/argo-cd/v3/mrp_controller/leader"
	"github.com/argoproj/argo-cd/v3/mrp_controller/metrics"

	appclientset "github.com/argoproj/argo-cd/v3/pkg/client/clientset/versioned"
	appinformer "github.com/argoproj/argo-cd/v3/pkg/client/informers/externalversions"
	applister "github.com/argoproj/argo-cd/v3/pkg/client/listers/application/v1alpha1"

	// applisters "github.com/argoproj/argo-cd/v3/pkg/client/listers/application/v1alpha1"

	settings_util "github.com/argoproj/argo-cd/v3/util/settings"
)

type MRPServer struct {
	MRPServerOpts

	// settings *settings_util.ArgoCDSettings
	// log                  *log.Entry
	appInformer          cache.SharedIndexInformer
	appLister            applister.ApplicationLister
	applicationClientset appclientset.Interface
	db                   db.ArgoDB //nolint:all
	repoClientset        repoapiclient.Clientset
	metricsServer        *metrics.MetricsServer

	// serviceSet *MRPServerSet
}

type MRPServerSet struct{}

type MRPServerOpts struct {
	ListenPort    int
	ListenHost    string
	Namespace     string
	KubeClientset kubernetes.Interface
	AppClientset  appclientset.Interface
	// Cache                 *servercache.Cache
	RedisClient            *redis.Client
	ApplicationNamespaces  []string
	BaseHRef               string
	RootPath               string
	RepoClientset          repoapiclient.Clientset
	MetricsCacheExpiration time.Duration
	EventHandlingTimeout   int
	NumWorkers             int
	RetryPolicy            mrp_controller.RetryPolicy
	AppResyncPeriod        time.Duration
	// LeaderElection decides whether only the replica holding the leader
	// lease handles the applications, which is what makes running several
	// replicas of the controller safe.
	LeaderElection leader.Config
}

// ErrLostLeadership is returned by Run when this replica gave up the leader
// lease without being asked to shut down. The process is expected to exit, so
// that it starts over and contends for the lease again.
var ErrLostLeadership = errors.New("lost the leader lease")

// controllerShutdownTimeout bounds how long the end of a leadership waits for
// the applications being handled. It is deliberately short: another replica
// may already have taken the lease over.
const controllerShutdownTimeout = 5 * time.Second

// metricsShutdownTimeout bounds how long the shutdown waits for the requests
// to the metrics server to be answered.
const metricsShutdownTimeout = 2 * time.Second

/*type handlerSwitcher struct {
	handler              http.Handler
	urlToHandler         map[string]http.Handler
	contentTypeToHandler map[string]http.Handler
        }*/

type Listeners struct {
	Main net.Listener
}

func (l *Listeners) Close() error {
	if l.Main != nil {
		if err := l.Main.Close(); err != nil {
			return err
		}
		l.Main = nil
	}
	return nil
}

/*func (a *MRPServer) healthCheck(_ *http.Request) error {
	return nil
        }*/

// Init starts informers used by the API server
func (a *MRPServer) Init(ctx context.Context) {
	go a.appInformer.Run(ctx.Done())
	// svcSet := newApplicationChangeRevisionServiceSet()
	// a.serviceSet = svcSet
}

// RunController handles the application events until ctx is done. It blocks,
// and once it returns the queue and the workers handling the applications are
// stopped.
func (a *MRPServer) RunController(ctx context.Context) {
	controllerOpts := mrp_controller.ControllerOpts{
		EventTimeout: time.Second * time.Duration(a.EventHandlingTimeout),
		NumWorkers:   a.NumWorkers,
		Retry:        a.RetryPolicy,
	}
	controller := mrp_controller.NewMonorepoController(a.appInformer, a.applicationClientset, a.db, a.repoClientset, a.metricsServer, controllerOpts)
	controller.Run(ctx)
}

// func (a *MRPServer) checkServeErr(name string, err error) {
// 	if err != nil {
// 		if a.stopCh != nil {
// 			log.Fatalf("%s: %v", name, err)
// 		}
// 		// a nil stopCh indicates a graceful shutdown
// 		log.Infof("graceful shutdown %s: %v", name, err)
// 	} else {
// 		log.Infof("graceful shutdown %s", name)
// 	}
// }

// isAppNamespaceAllowed returns whether the application is allowed in the
// namespace it's residing in.
/*func (a *MRPServer) isAppNamespaceAllowed(app *appv1.Application) bool {
	return app.Namespace == a.Namespace ||
		glob.MatchStringInList(a.ApplicationNamespaces, app.Namespace, glob.REGEXP)
                }*/

func (a *MRPServer) canProcessApp(_ any) bool {
	/*if !a.isAppNamespaceAllowed(app) {
		return false
	}

	annotations := app.GetAnnotations()
	if annotations == nil {
		return false
	}
	val, ok := annotations[appv1.AnnotationKeyManifestGeneratePaths]
	if !ok || val == "" {
		return false
	}*/
	return true
}

// Run serves the metrics and handles the applications until ctx is done.
//
// When the leader election is enabled the applications are handled only for as
// long as this replica holds the leader lease; the metrics are served
// regardless of it, so that every replica stays observable and reports itself
// as healthy while it stands by.
//
// It returns ErrLostLeadership when it stops because the leader lease was
// lost, and nil when it was asked to shut down.
func (a *MRPServer) Run(ctx context.Context /* lns *Listeners*/) error {
	if err := a.startMetricsServer(); err != nil {
		return err
	}

	// The informer is started by Init and keeps running on every replica,
	// leader or not, so that a replica which takes the lease over has an
	// application cache which is already warm.
	if !cache.WaitForCacheSync(ctx.Done(), a.appInformer.HasSynced) {
		if ctx.Err() != nil {
			log.Info("Shutting down while waiting for the application cache to sync")
			return nil
		}
		return errors.New("timed out waiting for the application cache to sync")
	}

	defer a.stopMetricsServer()

	if !a.LeaderElection.Enabled {
		log.Info("Leader election is disabled, handling the applications unconditionally")
		a.metricsServer.SetLeader(true)
		a.RunController(ctx)
		return nil
	}

	return runWhileLeading(ctx, a.KubeClientset, a.LeaderElection, a.metricsServer, a.RunController)
}

// runWhileLeading contends for the leader lease and calls handleApps for as
// long as this replica holds it. handleApps is expected to return once the
// context it is given is done.
func runWhileLeading(ctx context.Context, kubeclientset kubernetes.Interface, config leader.Config, metrics leader.Metrics, handleApps func(context.Context)) error {
	// The election deliberately does not end with ctx: when the controller
	// is asked to shut down, the lease may only be given up once the
	// applications are no longer being handled, otherwise the replica
	// which takes the lease over starts while this one is still working.
	// That order is what the shutdown below arranges.
	electionCtx, stopElection := context.WithCancel(context.WithoutCancel(ctx))
	defer stopElection()

	var startedLeading atomic.Bool
	controllerStopped := make(chan struct{})

	elector, err := leader.New(kubeclientset, config, leader.Callbacks{
		OnStartedLeading: func(leaderCtx context.Context) {
			defer close(controllerStopped)
			startedLeading.Store(true)
			controllerCtx, cancel := withShutdown(leaderCtx, ctx)
			defer cancel()
			handleApps(controllerCtx)
		},
	}, leader.WithMetrics(metrics))
	if err != nil {
		return err
	}

	// The election ended on its own, for example because the lease was
	// lost, when this is closed before ctx is done.
	electionEnded := make(chan struct{})
	defer close(electionEnded)

	go func() {
		select {
		case <-ctx.Done():
		case <-electionEnded:
			return
		}
		log.Info("Shutting down, stopping the handling of the applications")
		if startedLeading.Load() {
			waitForController(controllerStopped)
		}
		// The lease may be given up now that nothing is acting on it.
		stopElection()
	}()

	elector.Run(electionCtx)

	if !startedLeading.Load() {
		// The lease was never held, so nothing was started which has
		// to be stopped now.
		log.Info("Stopped contending for the leader lease")
		return nil
	}
	waitForController(controllerStopped)

	// A leadership which ends while the controller is shutting down anyway
	// is not a failure.
	if ctx.Err() != nil {
		return nil
	}
	return ErrLostLeadership
}

// withShutdown returns a context which is done when the leadership ends or
// when the controller is asked to shut down. The two cannot simply be the same
// context: the work the leadership guards has to stop before the lease which
// guards it is given up.
func withShutdown(leaderCtx, shutdownCtx context.Context) (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithCancel(leaderCtx)
	go func() {
		select {
		case <-shutdownCtx.Done():
			cancel()
		case <-ctx.Done():
		}
	}()
	return ctx, cancel
}

// waitForController waits, for a bounded time, until the applications are no
// longer being handled.
func waitForController(controllerStopped <-chan struct{}) {
	select {
	case <-controllerStopped:
	case <-time.After(controllerShutdownTimeout):
		log.Warn("Timed out waiting for the handling of the applications to stop")
	}
}

// stopMetricsServer stops serving the metrics and the health check endpoint.
func (a *MRPServer) stopMetricsServer() {
	ctx, cancel := context.WithTimeout(context.Background(), metricsShutdownTimeout)
	defer cancel()
	if err := a.metricsServer.Shutdown(ctx); err != nil {
		log.Warnf("Failed to stop the metrics server: %v", err)
	}
}

// startMetricsServer configures and starts serving the metrics and the health
// check endpoint.
func (a *MRPServer) startMetricsServer() error {
	// httpS := a.newHTTPServer(ctx, a.ListenPort)
	// tlsConfig := tls.Config{}
	// tlsConfig.GetCertificate = func(_ *tls.ClientHelloInfo) (*tls.Certificate, error) {
	// 	return a.settings.Certificate, nil
	// }
	var appConditions []string
	var appLabels []string
	// The health check does not depend on the leadership: a replica which
	// stands by is healthy and has to stay ready to take the lease over.
	healthcheck := func(_ *http.Request) error { return nil }

	metricsAddr := fmt.Sprintf("%s:%d", a.ListenHost, a.ListenPort)
	metricsServer, err := metrics.NewMetricsServer(metricsAddr,
		a.appLister,     /*AppLister*/
		a.canProcessApp, /*AppFilter*/
		healthcheck,     /*healthCheck */
		appLabels,       /* appLabels */
		appConditions,   /* appCondition */
		a.db,
	)
	if err != nil {
		return fmt.Errorf("failed to configure the metrics server: %w", err)
	}
	if a.MetricsCacheExpiration.Seconds() > 0 {
		if err := metricsServer.SetExpiration(a.MetricsCacheExpiration); err != nil {
			return fmt.Errorf("failed to configure the metrics cache expiration: %w", err)
		}
	}
	a.metricsServer = metricsServer

	go func() {
		if err := a.metricsServer.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Fatalf("Failed to serve the metrics: %v", err)
		}
	}()

	return nil
}

// Returns a new instance of the Monorepo Controller Server
func NewMRPServer(ctx context.Context, opts MRPServerOpts) *MRPServer {
	appInformerNs := opts.Namespace
	if len(opts.ApplicationNamespaces) > 0 {
		appInformerNs = ""
	}
	// With a resync period the informer redelivers every application it has
	// cached, which gets the applications whose handling kept failing looked
	// at again. The queue recognizes such a redelivery and does not let it
	// interfere with a retry which is already scheduled.
	appFactory := appinformer.NewSharedInformerFactoryWithOptions(opts.AppClientset, opts.AppResyncPeriod, appinformer.WithNamespace(appInformerNs), appinformer.WithTweakListOptions(func(_ *metav1.ListOptions) {}))

	appInformer := appFactory.Argoproj().V1alpha1().Applications().Informer()
	appLister := appFactory.Argoproj().V1alpha1().Applications().Lister()

	settingsMgr := settings_util.NewSettingsManager(ctx, opts.KubeClientset, opts.Namespace)
	dbInstance := db.NewDB(opts.Namespace, settingsMgr, opts.KubeClientset)

	server := &MRPServer{
		MRPServerOpts: opts,
		// log:                  log.NewEntry(log.StandardLogger()),
		appInformer:          appInformer,
		appLister:            appLister,
		applicationClientset: opts.AppClientset,
		db:                   dbInstance,
		repoClientset:        opts.RepoClientset,
		// metricsServer:        metricsServer,
	}

	return server
}
