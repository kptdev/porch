# CloudNativePG deployment for Porch

Optional PostgreSQL backend for Porch **database cache** deployments using
[CloudNativePG](https://cloudnative-pg.io) (CNPG) instead of the Bitnami
StatefulSet in `deployments/porch/3-porch-postgres-bundle.yaml`.

## Prerequisites

- Kubernetes cluster with default StorageClass (for CNPG PVCs)
- [kubectl](https://kubernetes.io/docs/tasks/tools/#kubectl)

## Install order

1. **Operator** (once per cluster):

   ```bash
   ./scripts/deploy/install-cnpg.sh
   ```

   Or: `make install-cnpg`

   This downloads the pinned release manifest from
   [CloudNativePG releases](https://github.com/cloudnative-pg/cloudnative-pg/releases)
   (same approach as MetalLB in `scripts/dev/setup-dev-env.sh`) and applies it
   with `kubectl apply --server-side`.

2. **Porch deployment package** with CNPG database bundle:

   ```bash
   make deployment-config PORCH_CACHE_TYPE=DB PORCH_POSTGRES_BACKEND=cnpg
   ```

3. **Apply** (operator CRDs must exist before the `Cluster` is applied):

   ```bash
   make deploy-current-config PORCH_CACHE_TYPE=DB PORCH_POSTGRES_BACKEND=cnpg
   ```

   For Kind development in one step:

   ```bash
   make run-in-kind-db-cache-cnpg
   ```

## Manifests

| File | Purpose |
|------|---------|
| `install-cnpg.sh` | Installs CNPG operator into `cnpg-system` from pinned upstream YAML |
| `porch-postgresql-cluster.yaml` | `Cluster` + secrets/config for Porch in `porch-system` |

The deployment blueprint swaps this file in place of the Bitnami postgres bundle
when `PORCH_POSTGRES_BACKEND=cnpg`.

## Connection details

Porch components use:

- Host: `porch-postgresql-rw.porch-system.svc.cluster.local` (`DB_HOST: porch-postgresql-rw`)
- SSL: `DB_SSL_MODE: require`
- Database / user: `porch` (development defaults in secrets)

For local Kind access, `porch-postgresql-lb` NodePort `30002` exposes the primary.

## Monitoring

The postgres-exporter in `scripts/monitoring/deploy-monitoring.sh` defaults to
`porch-postgresql.porch-system.svc.cluster.local`. With CNPG, set:

```bash
POSTGRES_EXPORTER_DATA_SOURCE_URI="porch-postgresql-rw.porch-system.svc.cluster.local:5432/porch?sslmode=require"
```

when deploying monitoring.

## Configuration

| Variable | Default | Description |
|----------|---------|-------------|
| `PORCH_POSTGRES_BACKEND` | `bitnami` | `cnpg` to use this bundle |
| `CNPG_OPERATOR_VERSION` | `1.29.2` | Upstream operator manifest version |
| `CNPG_NAMESPACE` | `cnpg-system` | Operator namespace (defined in manifest) |