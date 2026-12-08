# porch

## Description
Porch deployment


### Checkout the repository
```
git clone https://github.com/kptdev/porch.git
cd porch
```

### Cache Types
Porch supports two cache types:

#### CR Cache (deprecated, current default)
Uses Kubernetes Custom Resources for caching. Lightweight, no external dependencies. This cache will be removed in a future release. Use the Database Cache with v1alpha2 PackageRevision CRDs. Porch logs a warning at startup when it is selected. Use the Database Cache for new deployments.

#### Database Cache
Uses PostgreSQL for caching. Requires database setup.

**Note:** The included PostgreSQL deployment is for development purposes only. For production use, configure an external PostgreSQL instance.

Optionally use **CloudNativePG** instead of the Bitnami StatefulSet: install the operator from [`deployments/cnpg/`](../cnpg/) and set `PORCH_POSTGRES_BACKEND=cnpg` when generating the deployment package (see [CNPG README](../cnpg/README.md)).

### Generate deployment configuration
The `make deployment-config` target creates a ready-to-deploy Kubernetes package in `.build/deploy/` by:
- Copying deployment manifests from `deployments/porch/`
- Setting image tags to match your configuration
- Configuring cache type and reconcilers
- Running kpt functions to process the package
- Removing build-time configuration from the final output

```
make deployment-config
```

#### Available flags
- `PORCH_CACHE_TYPE`: Set cache type (`DB` or `CR`) (default: `CR`)
- `PORCH_POSTGRES_BACKEND`: When `PORCH_CACHE_TYPE=DB`, use `bitnami` (default) or `cnpg`
- `IMAGE_TAG`: Set image tag (default: `{USER}-{git-hash}`)
- `IMAGE_REPO`: Set image repository (default: `ghcr.io/kptdev`)
- `ENABLED_RECONCILERS`: Comma-separated list of reconcilers (default: `packagevariants,packagevariantsets,repositories`)
- `FN_RUNNER_WARM_UP_POD_CACHE`: Enable/disable pod cache warm-up (default: `true`)
- `ALLOW_DIRECT_PUBLICATION_FROM_DRAFT`: Allow Draft → Published (default: `false`). Applied to porch-server (`--allow-direct-publication-from-draft`) and porch-controllers (`--packagerevisions.allow-direct-publication-from-draft`). Both must match. Example: `make run-in-kind-v1alpha2 ALLOW_DIRECT_PUBLICATION_FROM_DRAFT=true`.
- `PORCH_GHCR_PREFIX_URL`: KRM function catalog registry prefix (from `.env` or environment). Applied to porch-server (`--default-image-prefix`) and porch-controllers (`DEFAULT_IMAGE_PREFIX`) for all `make run-in-kind*` targets that use `deployment-config`.

Examples:

**Database Cache:**
```
make deployment-config PORCH_CACHE_TYPE=DB IMAGE_TAG=latest FN_RUNNER_WARM_UP_POD_CACHE=false
```
Deploys:
- Porch server with PostgreSQL cache backend
- PostgreSQL StatefulSet for development (Bitnami; default backend)
- PackageVariant (PV) and PackageVariantSet (PVS) reconcilers enabled
- Function runner with pod cache warm-up disabled
- All images tagged as `latest`

**CR Cache:**
```
make deployment-config PORCH_CACHE_TYPE=CR IMAGE_TAG=v1.5.3
```
Deploys:
- Porch server with Custom Resource cache backend
- No database components (lightweight deployment)
- PV and PVS reconcilers enabled
- Function runner with pod cache warm-up enabled
- All images tagged as `v1.5.3`

**Database Cache with CloudNativePG:**
```
make install-cnpg
make deployment-config PORCH_CACHE_TYPE=DB PORCH_POSTGRES_BACKEND=cnpg
```
Deploys:
- Porch server with PostgreSQL cache backend
- CNPG `Cluster` in `porch-system` (requires operator in `cnpg-system`)
- Or use `make run-in-kind-db-cache-cnpg` on Kind

### Apply the package

#### Method 1: Using kpt directly
```
kpt live init .build/deploy
kpt live apply .build/deploy --reconcile-timeout=2m --output=table
```
Details: https://kpt.dev/reference/cli/live/


#### Method 2: Using make target
```
make deploy-current-config
```

### Remove the deployment
```
make destroy
```

This removes all Porch components from the cluster using the current configuration in `.build/deploy/`.
