---
title: "Local Development Environment"
type: docs
weight: 3
description: "Set up a local development environment for Porch using Kind"
---

This guide provides instructions for setting up a local development environment using Kind (Kubernetes in Docker) for developing, testing, and exploring Porch.

## Prerequisites

- [Docker](https://docs.docker.com/get-docker/) - For running containers and Kind cluster
- [kubectl](https://kubernetes.io/docs/tasks/tools/#kubectl) - Kubernetes command-line tool
- [kind](https://kind.sigs.k8s.io/docs/user/quick-start/#installation) - Local Kubernetes clusters using Docker

## Setup

### 1. Create Kind Cluster

From the Porch repository root directory:

```bash
./scripts/dev/setup-dev-env.sh
```

This script:
- Creates a Kind cluster named `porch-test`
- Installs MetalLB load balancer
- Deploys Gitea Git server
- Generates PKI resources for testing
- Builds the `porchctl` CLI binary

### 2. Deploy Porch

Choose your cache backend:

**Option A: CR Cache (Default)**
```bash
make run-in-kind
```

**Option B: Database Cache (Bitnami PostgreSQL)**
```bash
make run-in-kind-db-cache
```

**Option C: Database Cache (CloudNativePG)**
```bash
make run-in-kind-db-cache-cnpg
```

See [deployments/cnpg/README.md](https://github.com/kptdev/porch/blob/main/deployments/cnpg/README.md) for the pinned operator manifest install (`make install-cnpg`).

## Verification

### Check Pod Status

```bash
kubectl get pods -n porch-system
```

Expected output:
```
NAME                                 READY   STATUS    RESTARTS   AGE
function-runner-xxx-xxx              1/1     Running   0          2m
porch-controllers-xxx-xxx            1/1     Running   0          2m
porch-server-xxx-xxx                 1/1     Running   0          2m
```

### Verify API Resources

```bash
kubectl api-resources | grep porch
```

### Test porchctl CLI

```bash
# Add to PATH (optional)
export PATH="$(pwd)/.build:$PATH"

# Test CLI
porchctl version
```

## Access Services

### Gitea Git Server

- **URL**: http://localhost:3000
- **Username**: `porch`
- **Password**: `secret`

### Porch API

```bash
# Port forward to access the Porch aggregated API server (HTTPS)
kubectl port-forward -n porch-system svc/api 8443:443
```

## Clean Up

To restart from scratch:

```bash
kind delete cluster --name porch-test
./scripts/dev/setup-dev-env.sh
```

## Next Steps

- Follow the [Getting Started tutorial]({{% relref "/docs/3_getting_started" %}}) to create your first packages
- Deploy [local performance monitoring]({{% relref "local-performance-monitoring-deployment" %}}) for Prometheus, Grafana, Grafana Alloy, Jaeger and Pyroscope
- Run [performance tests]({{% relref "/docs/12_contributing/code-contribution/performance-tests" %}}) against this Kind cluster
- See [Development Process]({{% relref "/docs/12_contributing" %}}) for contributing guidelines
