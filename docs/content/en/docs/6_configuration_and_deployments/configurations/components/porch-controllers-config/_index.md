---
title: "Porch Controllers"
type: docs
weight: 2
description: "Configure the Porch controllers component"
---

The Porch controllers manage Repository synchronization, PackageRevisions, PackageVariants, and PackageVariantSets.

## Global Configuration

These flags apply to the controllers binary, independent of which reconcilers are enabled:

|  Parameter   |       Default        | Description |
|--------------|----------------------|-------------|
| `--cert-dir` | `/etc/webhook/certs` | Directory containing `tls.crt` and `tls.key` for the webhook server. In-cluster deployments mount these from a Secret; override for local development. |
| `--log-verbosity` | `2` | Verbosity of the controller-runtime logger, which the webhooks and reconcilers log through. Set to `3` or higher to see `V(3)` and above log lines. This is separate from klog's `-v`, which does not affect these lines. |

## Enabling Controllers

### Command Line Arguments

The controllers support these command line arguments:

```bash
args:
- --reconcilers=repositories,packagevariants,packagevariantsets  # Comma-separated list
# OR use --reconcilers=* to enable all controllers
```

### Repository Controller Configuration

The Repository Controller supports these additional flags:

```bash
args:
- --reconcilers=repositories
- --repositories.max-concurrent-reconciles=100
- --repositories.max-concurrent-syncs=50
- --repositories.health-check-frequency=5m
- --repositories.full-sync-frequency=1h
- --repositories.cache-type=CR  # or DB
- --repositories.push-drafts-to-git=false  # DB cache only: push Draft/Proposed to Git during sync
```

**Configuration Parameters:**

| Parameter | Default | Description |
|-----------|---------|-------------|
| `max-concurrent-reconciles` | 100 | Parallel reconcile loops |
| `max-concurrent-syncs` | 50 | Parallel sync operations |
| `health-check-frequency` | 5m | Lightweight connectivity checks |
| `full-sync-frequency` | 1h | Complete repository sync |
| `cache-type` | CR | Cache implementation (CR or DB) - see [Cache Configuration]({{% relref "/docs/6_configuration_and_deployments/configurations/cache.md" %}}) |
| `push-drafts-to-git` | false | DB cache only: push Draft and Proposed revisions to Git during repository sync. Requires matching `--db-push-drafts-to-git=true` on the Porch server. See [Database Cache]({{% relref "/docs/5_architecture_and_components/package-cache/db-cache.md#configurable-git-push-behavior" %}}). |

**Cache Type:**

The `cache-type` parameter determines how package data is stored:
- **CR**: Custom Resources for metadata, in-memory caching (simpler, no database required)
- **DB**: PostgreSQL database for metadata and content (production-grade, scalable)

{{% alert title="Note" color="info" %}}
When using `--repositories.cache-type=DB`, you must also configure database connection settings via environment variables. See [Cache Configuration]({{% relref "/docs/6_configuration_and_deployments/configurations/cache.md" %}}) for complete setup instructions.
{{% /alert %}}

**Example (DB cache with draft push mode):**

```yaml
spec:
  template:
    spec:
      containers:
      - name: controller
        args:
        - --reconcilers=repositories
        - --repositories.cache-type=DB
        - --repositories.push-drafts-to-git=true
        env:
        # Database connection — see Cache Configuration
        - name: DB_HOST
          valueFrom:
            secretKeyRef:
              name: porch-db-config
              key: host
```

**Tuning Guidance:**

Adjust these parameters based on your deployment characteristics:

- **Concurrency settings** (`max-concurrent-reconciles`, `max-concurrent-syncs`):
  - Higher values increase throughput but consume more resources
  - Start with defaults and adjust based on observed CPU/memory usage
  - Monitor controller logs for reconciliation delays

- **Frequency settings** (`health-check-frequency`, `full-sync-frequency`):
  - More frequent checks detect issues faster but increase load
  - Less frequent checks reduce overhead but delay change detection
  - Balance based on your tolerance for sync lag vs resource usage

For detailed sync behavior and scheduling, see [Repository Sync Configuration]({{% relref "/docs/6_configuration_and_deployments/configurations/repository-sync.md" %}}).

### PackageRevision Controller Configuration

{{% alert title="Note" color="primary" %}}
The PackageRevision (PR) Controller is an opt-in feature that enables CRD-based PackageRevision management. See [Working with CRD-Based PackageRevisions]({{% relref "/docs/4_tutorials_and_how-tos/working_with_crd_based_packagerevisions" %}}) for a step-by-step guide.
{{% /alert %}}

The PR Controller is enabled by adding `packagerevisions` to the `--reconcilers` flag:

```bash
args:
- --reconcilers=repositories,packagerevisions
- --packagerevisions.max-concurrent-reconciles=50
- --packagerevisions.max-concurrent-renders=20
- --packagerevisions.render-requeue-delay=2s
- --packagerevisions.repo-operation-retry-attempts=3
- --packagerevisions.max-grpc-message-size=6MB
- --packagerevisions.allow-direct-publication-from-draft=false
```

**Configuration Parameters:**

| Parameter | Default | Description |
|-----------|---------|-------------|
| `max-concurrent-reconciles` | 50 | Maximum parallel reconciles |
| `max-concurrent-renders` | 20 | Maximum parallel render operations |
| `render-requeue-delay` | 2s | Delay before requeue when render concurrency limit is reached |
| `repo-operation-retry-attempts` | 3 | Retry count for git operations on transient failures |
| `max-grpc-message-size` | 6MB | Maximum gRPC message size for function runner communication. Accepts a size with a unit (`KB`, `MB`, `GB`, in powers of 1024) or a number of bytes |
| `allow-direct-publication-from-draft` | false | Allow Draft → Published. Requires matching `--allow-direct-publication-from-draft=true` on porch-server. Both flags default to `false` and must match. For kind/dev deploys, set `ALLOW_DIRECT_PUBLICATION_FROM_DRAFT=true`. See [Package Revision Lifecycle]({{% relref "/docs/2_concepts/package-revision-lifecycle" %}}). |
| `controller-username` | empty | Username the controllers authenticate as, for example `system:serviceaccount:porch-system:porch-controllers`. The validating webhook lets this user change `spec.packageMetadata` on non-Draft packages, which it refuses for every other user. If empty, it is built from the pod's namespace and the service account `porch-controllers`, so set it only if you renamed the service account. See [Webhook Validation Rules]({{% relref "/docs/6_configuration_and_deployments/configurations/components/porch-webhooks/validation-rules.md" %}}). |

**Environment Variables:**

| Variable | Required | Description |
|----------|----------|-------------|
| `FUNCTION_RUNNER_ADDRESS` | Optional | gRPC address of Function Runner (exec fast path). Default manifests omit this; the v1alpha2 blueprint sets it. |
| `POD_EVALUATOR_ADDRESS` | For container functions | gRPC address of porch-server's FunctionEvaluator (`api.porch-system.svc.cluster.local:9447`). The controller sends `EvaluateFunction` the same way it previously sent requests to Function Runner. |
| `POD_NAMESPACE` | No | Function-pod / FunctionConfig namespace (default `porch-fn-system`). |
| `DEFAULT_IMAGE_PREFIX` | No | Prefix for short function image names. |

**Prerequisites:**

The PR Controller requires:

- The Repository Controller to be running (provides the shared cache)
- The `PackageRevision` CRD (`porch.kpt.dev/v1alpha2`) to be installed in the cluster
- `POD_EVALUATOR_ADDRESS` for container-based KRM functions (porch-server's pod evaluator)
- `FUNCTION_RUNNER_ADDRESS` only if you also want cached-binary exec via Function Runner

**Tuning Guidance:**

- **Render concurrency**: Controls how many packages can be rendered simultaneously. Rendering involves gRPC calls to the function runner, which is CPU and memory intensive. If the function runner is under-provisioned, reduce this limit. If you see frequent `RequeueAfter` from render throttling, increase it.

- **Reconcile concurrency**: Controls total parallel work. Source execution and lifecycle transitions are lightweight, so the bottleneck is usually rendering. A ratio of 2-3x reconciles to renders (e.g. 50 reconciles, 20 renders) works well for most clusters.

- **gRPC message size**: Increase this if packages contain large resource files (over 6MB total). This is uncommon for typical KRM packages.

## Webhook Configuration

Both the PackageRevision and Repository webhooks run in the porch-controllers pod and provide admission-time validation. Unlike controllers which reconcile state continuously, webhooks validate operations at creation or update time and deny invalid requests immediately. This fail-closed approach prevents invalid configurations from being stored in Kubernetes etcd.

### Webhook Server Flags

| Flag | Default | Description |
|------|---------|-------------|
| `--cert-dir` | `/etc/webhook/certs` | Directory containing the webhook server TLS certificate (`tls.crt`) and key (`tls.key`) |

Example — override the certificate directory:

```yaml
args:
- --cert-dir=/custom/path/to/certs
```

For webhook TLS certificate setup and management, see [Webhook Certificate Management](../porch-webhooks/cert-manager-webhooks.md).

For details on webhook validation rules, see [Webhook Validation Rules](../porch-webhooks/validation-rules.md).