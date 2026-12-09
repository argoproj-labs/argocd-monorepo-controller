package common

import "time"

// Default listener ports for ArgoCD components
const (
	DefaultPortMRPServerMetrics          = 8090
	DefaultPortMonorepoRepoServer        = 8091
	DefaultPortMonorepoRepoServerMetrics = 8094
)

// Default worker configuration
const (
	DefaultMonorepoControllerWorkers = 3
)

// Default leader election configuration of the Monorepo Controller. The
// durations are the ones the Kubernetes components themselves default to.
const (
	// DefaultMonorepoControllerLeaseName is the name of the Lease object
	// the controller replicas contend for
	DefaultMonorepoControllerLeaseName = "argocd-monorepo-controller"
	// DefaultMonorepoControllerLeaseDuration is the time after which a
	// lease which was not renewed may be taken over
	DefaultMonorepoControllerLeaseDuration = 15 * time.Second
	// DefaultMonorepoControllerRenewDeadline is the time the leader keeps
	// trying to renew its lease before it gives up the leadership
	DefaultMonorepoControllerRenewDeadline = 10 * time.Second
	// DefaultMonorepoControllerRetryPeriod is the interval between the
	// attempts to acquire or renew the lease
	DefaultMonorepoControllerRetryPeriod = 2 * time.Second
)

// DefaultAddressAPIServer for ArgoCD components
const (
	DefaultAddressMRPControllerMetrics = "0.0.0.0"

	DefaultAddressMonorepoRepoServerMetrics = "0.0.0.0"
	DefaultAddressMonorepoRepoServer        = "0.0.0.0"
)

// Default service addresses and URLS of Argo CD internal services
const (
	// DefaultRepoServerAddr is the gRPC address of the Argo CD repo server
	DefaultMonorepoRepoServerAddr = "argocd-monorepo-repo-server:8091"
)
