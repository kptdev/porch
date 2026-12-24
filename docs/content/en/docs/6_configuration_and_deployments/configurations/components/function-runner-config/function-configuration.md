---
title: "Function Configuration"
type: docs
weight: 1
description: "Configure KRM function execution with FunctionConfig resources"
---

**FunctionConfig** is the custom resource that configures how a function image is executed: a pod, a binary, a Go call, or any combination of the three.
For how these resources are created during install, see [Installing Porch]({{% relref "/docs/3_getting_started/installing-porch.md" %}}) and [Catalog Deployment]({{% relref "/docs/6_configuration_and_deployments/deployments/catalog-deployment.md" %}}).

## How components consume FunctionConfig

The same CRD is watched independently by three processes.
Each process runs an embedded reconciler that copies matching FunctionConfig objects into its own in-memory store and records the generation it applied on the resource status:

The **porch-server** reconciler (`ReconcilerForServer`) feeds the builtin Go runtime and the in-process pod evaluator used when the Engine executes functions.
The **function-runner** reconciler (`ReconcilerForFunctionRunner`) feeds the executable evaluator (binary substitution).
The **porch-controllers** reconciler (`ReconcilerForController`) is started with the PackageRevision controller and feeds that controller's builtin runtime (and Function Runner exec when `FUNCTION_RUNNER_ADDRESS` is set). Container functions are evaluated by porch-server's pod evaluator over gRPC (`POD_EVALUATOR_ADDRESS`).
porch-controllers also pre-loads every FunctionConfig into the store at startup so a pod restart does not leave the cache empty until the informer catches up.

Each reconciler adds its own finalizer (`config.porch.kpt.dev/functionconfig-porch-server`, `...-function-runner`, `...-controller`)
so a FunctionConfig is not fully deleted until every component has dropped it from its store.
The function-runner only caches FunctionConfig objects in the namespace it uses for function pods (default `porch-fn-system`).

Status columns on `kubectl get functionconfigs` show which generation each component has applied.
When those values match `.metadata.generation` and `.status.error` is empty, the spec is live in that component.
Spec changes are picked up without restarting Porch. The reconcilers filter on generation so status-only updates do not retrigger work.

## Matching images to a FunctionConfig

`spec.image` is the **base name** of the function image, without a registry prefix or tag (for example `set-namespace`).
The FunctionConfig `metadata.name` should match `spec.image`.
If two FunctionConfig objects claim the same `spec.image` under different names, the second one is ignored.

`spec.prefixes` lists registry prefixes that should match.
An empty string in that list stands for the process default prefix
(`--default-image-prefix` on porch-server and function-runner, `DEFAULT_IMAGE_PREFIX` on porch-controllers; both default to `ghcr.io/kptdev/krm-functions-catalog`).
Each entry must match the whole prefix. `*` matches any run of characters except `/`, including none, and can appear more than once:
`repo-*.my-registry.net/krm-*` covers `repo-releases.my-registry.net/krm-functions`.
`*` also matches dots and colons, so `registry.example*` matches `registry.example.evil.com`, and `repo-*-cache.net` matches `repo-a.evil-cache.net`.
To stay within one domain, write that whole domain literally after the last `*` in the host name, as in `repo-*.my-registry.net`.
A function image is used with a given executor only when its registry prefix matches this list **and** its tag satisfies at least one of that executor's semver constraints.
There are two exceptions. The Go executor does not check the prefix when the Kptfile function sets the separate `tag` field.
The pod executor never checks it: `podExecutor` settings, including template overrides such as `serviceAccountName`, are chosen by the image's base name, and some of them also by its tag.
Do not rely on `spec.prefixes` to limit which registries can use those settings.

Each executor's `tags` list holds [semver constraints](https://github.com/Masterminds/semver#checking-version-constraints) such as `~0.4`, `>= v0.4.0 < v0.5.0`, or an exact `v0.4.1`, and any other valid image tag such as `latest`.
An empty list matches no versions. The special value `*` matches every version and is allowed only on `podExecutor`.

When a Kptfile function specifies a version constraint (the `tag` field) rather than a concrete tag on the image,
lookup first checks whether that value is a concrete version that satisfies a FunctionConfig constraint.
If it is itself a constraint, the binary and Go executors pick the highest FunctionConfig tag that parses as a version and satisfies it.
An exact `image:tag` with an empty constraint is matched against the FunctionConfig constraints.

## Executors

At least one of `podExecutor`, `binaryExecutor`, or `goExecutor` must be set; the API server rejects a FunctionConfig with none of the three.

### Pod executor

`spec.podExecutor` configures Engine function pods for image tags that satisfy its constraints:

- `timeToLive` (default `30m`) is how long an idle pod is kept before garbage collection. The TTL is refreshed on each reuse.
- `maxParallelExecutions` caps how many pods may run for this function (porch-server flag `--max-parallel-pods-per-function` is the fallback).
- `preferredMaxQueueLength` is the waitlist length per pod (flag `--max-waitlist-length` is the fallback).

`templateOverrides` are merged onto the base `PodTemplate` when a pod is created.
They can set `serviceAccountName`, a pod `securityContext`, and resource / env / envFrom overrides on the init container and the function container.
The base templates themselves are documented in [Pod Templates]({{% relref "/docs/6_configuration_and_deployments/configurations/components/porch-server-config/pod-templates" %}}).

If `--warm-up-pod-cache` is true (the default), porch-server pre-creates one pod per FunctionConfig that has a `podExecutor` with at least one tag.
It uses the first prefix without `*` and `spec.image` to build the repository name, then resolves `tags[0]`.
`*` or a semver constraint lists registry tags and picks the highest matching release.
An empty tag leaves the image untagged.
A semver version, or any other valid image tag such as `latest`, is used as-is.
Warmup for an entry is skipped when every prefix contains `*`, or when tag resolution fails (for example the registry is unreachable, no tag matches, or the tag is not a valid image tag).

### Binary executor

`spec.binaryExecutor` tells the function-runner executable evaluator to run a local binary instead of a pod for image tags that satisfy its constraints:

- `path` is either an absolute path or a path relative to the `--functions` directory (default `/home/nonroot/functions`).
- The binary is invoked with the ResourceList on stdin; stdout is the transformed ResourceList.

If the image is not in the binary cache, the executable evaluator returns `NotFoundError` and the Engine falls through to the in-process pod evaluator.

### Go executor

`spec.goExecutor` tells porch-server and porch-controllers to run the function as an in-process Go `ResourceListProcessor` for image tags that satisfy its constraints:

- `id` is the key used in the builtin cache. If omitted, the FunctionConfig name is used.
- Only three processors are compiled into Porch today: `apply-replacements`, `set-namespace`, and `starlark`.
- A `goExecutor` on any other FunctionConfig is stored but has no processor to bind to.

The Engine tries the builtin runtime first, then the function-runner over gRPC, then the in-process pod evaluator when the image is not in the Go or binary cache.

## Example

The default install includes a FunctionConfig that uses all three executors for `set-namespace`:

```yaml
apiVersion: config.porch.kpt.dev/v1alpha1
kind: FunctionConfig
metadata:
  name: set-namespace
  namespace: porch-fn-system
spec:
  image: set-namespace
  prefixes:
    - ""
    - ghcr.io/kptdev/krm-functions-catalog
  podExecutor:
    tags:
      - "~0.4"
    timeToLive: 30m
  binaryExecutor:
    tags:
      - "~0.4"
    path: set-namespace
  goExecutor:
    id: set-namespace
    tags:
      - "~0.4"
```

With this spec, any `set-namespace` 0.4.x image matches all three executors.
porch-server and porch-controllers run it in-process (Go). The function-runner substitutes the local binary.
Pod settings apply when binary lookup misses.

### Per-function pod resources

Use `templateOverrides` when a particular function needs more memory or a different service account than the base template:

```yaml
apiVersion: config.porch.kpt.dev/v1alpha1
kind: FunctionConfig
metadata:
  name: gatekeeper
  namespace: porch-fn-system
spec:
  image: gatekeeper
  prefixes:
    - ""
    - ghcr.io/kptdev/krm-functions-catalog
  podExecutor:
    tags:
      - "~0.2"
    timeToLive: 30m
    maxParallelExecutions: 3
    preferredMaxQueueLength: 2
    templateOverrides:
      container:
        resources:
          requests:
            memory: "512Mi"
            cpu: "500m"
          limits:
            memory: "1Gi"
            cpu: "1000m"
```

## Status

```yaml
status:
  apiServerObservedGeneration: 1
  functionRunnerObservedGeneration: 1
  controllerObservedGeneration: 1
  error: ""
```

`apiServerObservedGeneration`, `functionRunnerObservedGeneration`, and `controllerObservedGeneration` are the `.metadata.generation` each component last applied.
`error` is set when that component failed to apply the spec. It is cleared on the next successful reconcile.

## RBAC

The default Porch roles already grant the required verbs.
porch-server (aggregated-apiserver ClusterRole) and the function-runner (`porch-function-executor` Role in `porch-fn-system`)
can get, list, watch, and patch FunctionConfig objects and update `functionconfigs/status`.
porch-server and porch-controllers also have get/list/watch/create/update/patch on `podtemplates` and `servicetemplates` so they can read and, if missing, create the base templates.
