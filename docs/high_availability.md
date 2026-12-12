# High Availability

By default the Monorepo Controller runs as a single pod. While that
pod is restarted, or if the node it runs on goes away, no applications
are handled and their [Change
Revision](terminology.md#change-revision) annotations stay stale until
the controller is back.

To shorten that gap the controller can be run with several replicas.
Only one of them, the leader, handles the applications; the others
stand by and take over when the leader goes away.

Which replica is the leader is decided through a Kubernetes
[lease](https://kubernetes.io/docs/reference/generated/kubernetes-api/v1.31/#lease-v1-coordination-k8s-io)
resource the replicas contend for.

!!! Note
    Running more than one replica without enabling the leader election
    is not supported. Every replica would handle every application at
    the same time, making the controller and the Monorepo Repo Server
    do the same work several times over.

## Enabling the leader election

Set `controller.leader.election.enabled` to `"true"` in the
`argocd-monorepo-cmd-params-cm` ConfigMap, give the controller more
than one replica and restart it, so that it picks the new parameter
up.

!!! Note
    Do not use a rolling restart for this transition: an existing
    pod with leader election disabled would continue handling
    applications alongside the newly elected leader.


Two replicas are enough for a failover; further replicas only add more
standbys. When the controller is installed with the
[Helm chart](helm.md), set `controller.replicas` in the values instead
of scaling the deployment. 

## Permissions

The replicas need permission to read and write the lease in the
namespace they run in. The provided installation manifests and the
Helm chart grant it. If you install the controller with a Role of your
own, add the following rule to it:

```yaml
- apiGroups:
  - coordination.k8s.io
  resources:
  - leases
  verbs:
  - get
  - create
  - update
```

## Finding out which replica is the leader

The lease records the replica which currently holds it:

```bash
kubectl -n argocd get lease argocd-monorepo-controller \
  -o jsonpath='{.spec.holderIdentity}'
```

The identity it reports begins with the name of the pod. Every replica
also reports the `monorepo_controller_is_leader` metric, which is `1`
on the leader and `0` on a replica which stands by. See
[Metrics](metrics.md).

## Failover

A leader which is shut down in an orderly way, as it is during an
upgrade, a scale down or the draining of a node, finishes the
applications it is busy with, gives its lease up and lets a standby
replica take over within a couple of seconds.

A leader which disappears abruptly, or which loses contact with the
Kubernetes API server, stops renewing its lease instead, and a standby
replica takes the lease over once it has expired. Three parameters
decide how long that takes:

| Parameter                                   | Default | Meaning                                                                    |
|---------------------------------------------|---------|----------------------------------------------------------------------------|
| `controller.leader.election.lease.duration` | `"15s"` | How long a lease which is not renewed stays valid, rounded down to seconds        |
| `controller.leader.election.renew.deadline` | `"10s"` | How long the leader keeps trying to renew its lease before it steps down   |
| `controller.leader.election.retry.period`   | `"2s"`  | How often a replica tries to acquire or to renew the lease                 |

Shortening these durations makes the failover faster, at the cost of
more requests to the Kubernetes API server and of a higher chance that
a leader which is briefly slow to answer loses its lease. If you
change them, keep the lease duration longer than the renew deadline
and the renew deadline longer than the retry period multiplied by the
jitter factor of 1.2. The controller refuses to start otherwise.

The lease duration is counted in whole seconds, the smallest one being
`"1s"`. A value such as `"15500ms"` is rounded down to `"15s"`; it is
that rounded value which has to stay longer than the renew deadline.
The renew deadline and the retry period are used as they are given.

A replica which loses the lease stops handling applications and
restarts, so that it contends for the lease again as a standby.

The replica which takes the lease over looks at every application once
before it goes on handling the events. 

## What the standby replicas do

A replica which stands by keeps watching the applications, so that it
has everything it needs to take over without a delay. It also serves
its metrics and reports itself as healthy and ready: standing by is
the expected state of such a replica, not a failure.

Because every replica watches the applications, every one of them also
reports the per-application metrics.  A dashboard or an alert which
adds those up across the replicas counts every application more than
once. Select a single replica, or take the maximum across them, to get
the real number.
