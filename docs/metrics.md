# Monorepo Controller Metrics

Both Monorepo Controller and Monorepo Repo Server expose Prometheus metrics

## Argocd Monorepo Controler Metrics

| Metric                                           | Type      | Description                                                                |
|--------------------------------------------------|:---------:|----------------------------------------------------------------------------|
| `monorepo_app_info`                              | gauge     | Information about application.                                             |
| `monorepo_controller_is_leader`                  | gauge     | Whether this replica holds the leader lease and handles the applications   |
| `monorepo_app_reconcile`                         | histogram | Application reconciliation performance in seconds.                         |
| `monorepo_app_queue_length`                      | gauge     | Number of applications waiting to be handled by a worker                   |
| `monorepo_app_retry_queue_length`                | gauge     | Number of applications waiting for their retry delay to pass               |
| `monorepo_app_retry_total`                       | counter   | Number of retries scheduled after a retryable failure                      |
| `monorepo_app_retry_exhausted_total`             | counter   | Number of applications given up on after all the retries failed            |
| `monorepo_repo_server_request_total`             | counter   | Number of repo server requests executed during application reconciliation. |
| `monorepo_repo_server_request_duration`          | histogram | Repo server requests duration.                                             |
| `monorepo_kubectl_requests_total`                | counter   | Number of kubectl request results",                                        |
| `monorepo_kubectl_request_size_bytes`            | histogram | Size of kubectl requests                                                   |
| `monorepo_kubectl_response_size_bytes`           | histogram | Size of kubectl responses                                                  |
| `monorepo_kubectl_rate_limiter_duration_seconds` | histogram | Kubectl rate limiter latency                                               |
| `monorepo_kubectl_request_duration_seconds`      | histogram | Request latency in seconds                                                 |


!!! note
    When the controller runs with [several replicas](high_availability.md),
    every replica reports the per-application metrics, such as
    `monorepo_app_info`. Adding those up across the replicas counts every
    application more than once: select a single replica, or take the maximum
    across them. The metrics which describe the work being done, such as
    `monorepo_app_queue_length`, are only non-zero on the leader.

## ArgoCD Monorepo Repo Server Metrics

| Metric                                                | Type      | Description                                              |
|-------------------------------------------------------|:---------:|----------------------------------------------------------|
| `monorepo_getchangerevision_request_total`            | counter   | Number of GetChangeRevision requests executed.           |
| `monorepo_getchangerevision_request_duration_seconds` | histogram | GetChangeRevision requests duration seconds.             |
| `monorepo_git_request_total`                          | counter   | Number of git requests performed by repo server          |
| `monorepo_git_revlist_fail_total`                     | counter   | Number of git rev-list requests failures by repo server  |
| `monorepo_git_difftree_fail_total`                    | counter   | Number of git diff-tree requests failures by repo server |
| `monorepo_git_request_duration_seconds`               | histogram | Git requests duration seconds                            |
| `monorepo_repo_pending_request_total`                 | counter   | Number of pending requests requiring repository lock     |
| `monorepo_redis_request_total`                        | counter   | Number of redis requests executed.                       |
| `monorepo_redis_request_duration_seconds`             | histogram | Redis requests duration seconds.                         |
| `monorepo_incremental_fetch_commits`                  | histogram | Commits of the application history available when the incremental search answered |
| `monorepo_incremental_fetch_batches`                  | histogram | History windows the incremental search had to fetch      |
| `monorepo_incremental_fetch_exhausted_total`          | counter   | Incremental searches that ran out of their depth or time budget |

The server does not expose the gRPC metrics by default.  Those metrics can be enabled using `ARGOCD_ENABLE_GRPC_TIME_HISTOGRAM=true`
 environment variable.


## Prometheus Operator

If using Prometheus Operator, the following ServiceMonitor [example manifests](https://github.com/argoproj-labs/argocd-monorepo-controller/tree/main/samples/metrics) can be used.  Add a namespace where Argo CD is
installed and change `metadata.labels.release` to the name of label selected by your Prometheus.

```yaml
{!docs/argocd-monorepo-controller-sm.yaml!}
```

```yaml
{!docs/argocd-monorepo-controller-sm.yaml!}
```

## Grafana Dashboard


You can find an example Grafana dashboard [here](https://github.com/argoproj-labs/argocd-monorepo-controller/blob/main/samples/dashboards/grafana-dashboard.json).

