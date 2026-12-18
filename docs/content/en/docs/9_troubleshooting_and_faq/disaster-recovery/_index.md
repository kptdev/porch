---
title: "Disaster Recovery in Porch"
type: docs
weight: 9
description: Descriptions of scenarios where one or more Porch data stores are lost or corrupted, with or without backups.
---

## Introduction

This document describes the impact on Porch when one or more data stores fails.

Porch has a relatively complex data storage model, such that it essentially acts as a mediator between sets of data stored
in several locations:
- the Kubernetes **cluster control plane** on which Porch is installed, including Porch's **custom resources**
- the **storage repositories** in which package resources are stored (backing the Porch Repository objects). For more details
  on how Porch interacts with repositories, see the documentation on Repositories and Repository Adapters
        <!-- TODO: add links to Repositories and Repository Adapters documentation once each is merged -->
        <!-- TODO: Repositories will be ../2_concepts/repositories.md -->
        <!-- TODO: Repository Adapters will be ../2_concepts/repositories.md -->
    - **Git** repositories are Porch's primary and fully-supported storage backend
- the contents of the **package revision cache**. Depending on the cache option configured at install-time, the package
  revision cache may be either **incorporated in the cluster's control plane** (with the CR cache) or stored in **a separate**
  **SQL database** (with the DB cache).  A more detailed explanation of the package revision cache and the different cache
  options can be found in the Architecture and Components section: [Cache]({{% relref "/docs/5_architecture_and_components/package-cache/_index.md" %}}).

Porch's data storage operations are covered in significantly greater depth in the [Architecture and Components section]({{% relref "/docs/5_architecture_and_components/_index.md" %}}).

Each data store serves as the source of truth for different elements of Porch's data structure:
- **custom resource objects on the Kubernetes control plane**, such as Porch repositories (Repository objects), package variants (and by extension package variant sets) and **if** the CR cache is configured, "work-in-progress" package revisions whose lifecycle stage is "Draft", "Proposed", or "DeletionProposed"
- **Git repositories**, such as package revisions (Kpt package file contents and directory structures)
- **Package revision cache**, such as Kubernetes-related metadata for package revisions (for example, labels and annotations) and **if** the DB cache is configured, "work-in-progress" package revisions whose lifecycle stage is "Draft", "Proposed", or "DeletionProposed"

## Backup strategy

Implementing a regular backup strategy for each data store will minimise data loss in the event of a disaster scenario.
Restoring from a valid point-in-time backup will guarantee recovery of Porch state at least at the point the backup was
made.

### Back up Porch custom resources

Porch custom resources - `Repositories`, `PackageVariants`, `PackageVariantSets`, and the CR cache's `PackageRevs` - are
stored in the Kubernetes cluster. They can be backed up as such - for example, by exporting them as YAML manifests or by
taking a snapshot of the cluster's etcd store. If Porch is itself being managed by a GitOps platform such as ConfigSync
or FluxCD, the GitOps platform is expected to have its own record of the custom resources, conducting its own reconciliation
operations to save and restore custom resources.

{{% alert title="Note" color="primary" %}}

`PackageRevisions` and `PackageRevisionResources` are not actual custom resources and **should not be backed up as such**.
Their data and metadata are brought together by the Porch API server from separate sources in Git and the package revision
cache.

{{% /alert %}}

{{% alert title="Note" color="primary" %}}

In the absence of an overarching GitOps solution, the exact mechanism for backing up cluster resources may vary between
Kubernetes distributions. Consult the documentation for your specific distribution!

{{% /alert %}}

### Back up Git repositories

The Git repositories contain the file content of the Kpt packages managed by Porch. The distributed nature of Git version
control means backing up a few repositories can be as simple as using Git from the Git server toward another, secured Git
server: `git push` to back up and `git clone` or `git pull` (depending on the extent of the disaster) to restore. However,
repositories in larger numbers or containing many large Kpt packages may require more specialized approaches to back up
the Git servers themselves

{{% alert title="Note" color="primary" %}}

The exact mechanism for backing up Git servers may vary depending on your choice of Git software. Consult the documentation
for your specific Git service!

{{% /alert %}}

{{% alert title="Warning" color="warning" %}}

The Git repository is the source of truth for package revision files. Even if a package revision's data is present in the
cache, this is not enough for Porch to restore a package revision that is not already present in Git.

{{% /alert %}}

### Back up DB cache database

If the DB cache option is selected at install time, the package revision cache is stored in an SQL database. Porch recommends
backing up the entire contents of this database on a regular basis, as it contains all data for unpublished package revisions
(in lifecycle stages "Draft", "Proposed", or "DeletionProposed")

{{% alert title="Note" color="primary" %}}

The exact mechanism for backing up the database may vary depending on your choice of SQL software. Consult the documentation
for your specific database!

{{% /alert %}}


## Automated disaster recovery testing

Porch includes an automated disaster-recovery test suite to allow for regression-testing its behaviour under a selection
of data-loss conditions. This suite sets up Porch in a specially-configured Kind cluster environment, creates a large
number of Repository objects and package revisions to provide a representative workload, and verifies
[the disaster scenarios detailed below]({{% relref "#disaster-scenarios" %}}) against it.

### Test suite:

{{% alert title="Warning" color="warning" %}}

The test suite was developed on a system with the following specifications:
- CPU: 11th Gen Intel(R) Core(TM) i5-1145G7 @ 2.60GHz
    - Logical processors: 8
- RAM: 24 GB
- Storage: 250 GiB

Based on observation, the test suite took **an average of ~1 hour for a full run**. Your results may vary based on your
specific system resources; a system with too low a specification **may not even be able to run the suite**.

{{% /alert %}}

#### Prerequisites
- All prerequisites for installation - see the [Installation]({{% relref "/docs/3_getting_started#prerequisites" %}}) section
- All prerequisites for local development - see the [Development Environment]({{% relref "/docs/12_contributing/code-contribution/development-environment#prerequisites" %}})

#### Running the suite

From the root directory of the Porch repository, run:

```bash
make test-disaster-recovery
```

#### Environment details

By default, before running the disaster scenarios, the suite creates, installs, and loads the Kind environment as follows:

- a local Kind cluster (the "data cluster") containing:
    - a Git server (Gitea)
        - containing several copies of public repositories, each containing a large quantity of sample, test, and catalogued
      Kpt packages. This is needed to provide a representative workload for Porch when restoring and reconciling package revision data.
    - a PostgreSQL instance, set up to allow Porch to connect to and use it for the DB cache. This is needed to make it possible to wipe and restore the database independently of Porch.
- another local Kind cluster with Porch installed
    - with DB cache connected to the PostgreSQL instance installed on the data cluster
    - with the `porch-server` microservice's memory limits increased to `4GiB`
- ~115 Repository objects created in Porch, each targeted to a different combination of Git repository and directory within
  the repository. This is calculated to maximize number of package revisions and provide representative workload.
- a small number of new package revisions in various lifecycle states, set up using Porch's API to allow testing that they
  also will be properly backed up and restored

#### Test cases

The Go-based suite runs the following test cases, each replicating one of the disaster scenarios below:
- `TestCompleteDisaster` - [Complete disaster]({{% relref "#1-complete-disaster" %}})
- `TestKubernetesClusterLoss` - [Kubernetes cluster loss]({{% relref "#2-kubernetes-cluster-loss" %}})
- `TestPorchPodsUngracefulRestart` - [Porch microservices restarted]({{% relref "#3-porch-microservices-restarted" %}})
- `TestDBCacheLossWithBackup` - [DB cache loss with backup]({{% relref "#4-db-cache-loss-with-backup" %}})
- `TestDBCacheLossWithoutBackup` - [DB cache loss without backup]({{% relref "#5-db-cache-loss-without-backup" %}})

For further test development, the disaster-recovery suite's source can be found in the Porch repository at `test/disaster/api/disaster_test.go`.
If updating the tests, please follow the [Code Contribution]({{% relref "/docs/12_contributing/code-contribution" %}})
guide, and, if the updates include changes to this document, the [Documentation Contribution]({{% relref "/docs/12_contributing/docs-contribution" %}})
guide.


## Disaster scenarios

This section gives details of tested scenarios with varying combinations of backup, wipe, and restore routines for different
data stores.

{{% alert title="Warning" color="warning" %}}
In case of package revision cache corruption:
- If the CR cache is configured and becomes corrupted, it can be recreated from the Git repositories. Porch recommends
  restarting the `porch-server` microservice to trigger this process (which will entail a decrease in quality of service
  until all repositories are deemed Ready).
- If the DB cache is configured and becomes corrupted, it **must be restored from a valid database backup**. If a valid
  backup is not available, data loss will ensue: "Draft" and "Proposed" package revisions will be lost completely, and "DeletionProposed" package revisions will be reverted to "Published".

  Porch recommends backing up the entire contents of the DB cache database
  on a regular basis.

{{% /alert %}}


### 1. Complete disaster

Kubernetes cluster is lost with all nodes; Git repositories are lost; DB cache database is lost.

**Data backed up:**
- Porch custom resources
- Git repository contents
- DB cache database contents

**Data stores lost:**
- Kubernetes control plane: entire Kubernetes cluster deleted
- Git repositories: Git server deleted and recreated empty of data
- DB cache database:
    - SQL script used to drop all Porch tables
    - PostgreSQL server deleted and recreated empty of data

#### Restoration steps:
1. Recreate Kubernetes cluster
2. Reinstall Porch with DB cache pointed to empty database server
   {{% alert title="Warning" color="warning" %}}

   To ensure data compatibility, backup must be restored into the DB cache of the same version of Porch.

   In step 2, ensure Porch is reinstalled with the same version as before the cluster was lost!
   {{% /alert %}}
3. Restore backed-up repository contents to Git server
4. Restore backed-up database contents to PostgreSQL server
5. Perform GitOps reconciliation, gradually (in batches of 20) re-creating all backed-up Porch Repository objects
    1. For each batch, wait until all Repository objects have condition with type "Ready" and status set "True"

**Expected data loss:** None. Complete recovery of state at time data was backed up. With backups of all data stores, Porch recovers all data.


### 2. Kubernetes cluster loss

Kubernetes cluster is lost with all nodes; Git repositories and DB cache database remain safe.

**Data backed up:** Porch custom resources

**Data stores lost:** Kubernetes control plane. The entire Kubernetes cluster is deleted.

#### Restoration steps:
1. Recreate Kubernetes cluster
2. Reinstall Porch with DB cache pointed to same (still-existing) PostgreSQL server
   {{% alert title="Warning" color="warning" %}}

   To ensure data compatibility, backup must be restored into the DB cache of the same version of Porch.

   **In step 2, ensure Porch is reinstalled with the same version as before the cluster was lost!**
   {{% /alert %}}
3. Perform GitOps reconciliation, gradually (in batches of 20) re-creating all backed-up Porch Repository objects
    1. For each batch, wait until all Repository objects have condition with type "Ready" and status set "True"

**Expected data loss:** None. Complete recovery of state at time of cluster loss.

Through using Git as the source of truth, we might expect Porch to automatically delete any state that only exists in the
cache - e.g., package revisions in "Draft" lifecycle stage. However, the connection between Porch and Git is represented by the Repository
objects, so until they are recreated in the GitOps reconciliation, Porch does not know the state of Git to overwrite the
cached state.


### 3. Porch microservices restarted

All Porch pods (by default, all in the "porch-system" namespace) are ungracefully restarted (e.g. by forcible pod deletion
with grace-period 0).

**Data backed up:**
- Porch custom resources
- Git repository contents
- DB cache database contents

**Data stores lost:** None. Porch will immediately begin to re-sync all repositories, resulting in a **decrease in quality of service** until all repositories are deemed Ready. **Porch API will be unavailable** to perform operations on package revisions. You can use `get` or `list` operations to monitor Porch for API availability and repository status.

#### Restoration steps:
1. Wait until all Porch pods return to Ready state
2. Wait until all Repository objects have condition with type "Ready" and status set "True"
    1. GitOps reconciliation is unnecessary in this case since the Repository objects are unchanged
3. List package revisions periodically, monitoring results until state stabilises

**Expected data loss:** None. No data stores were impacted, but only Porch's ability to manage them, allowing for full recovery.

In a representative testing environment, recovery takes **less than 5 minutes** for 115 Repository objects with a `4GiB`
memory limit applied to the `porch-server` microservice

{{% alert title="Warning" color="warning" %}}

Recovery may take longer depending on:
- CPU and memory resources allotted to the Porch pods
    - lower resource limits => slower to sync
- number of Repository objects to re-sync
- physical size of Git repositories to reconnect to
- performance characteristics of the Kubernetes cluster

The `porch-server` pod, in particular, is responsible for fetching the state of all Git repositories referred to by Repository
objects. It may become unresponsive and be restarted by Kubernetes several times before eventually achieving package revision
consistency. Given sufficiently low resource limits, it may enter a crash loop and be unable to achieve even eventual consistency.

{{% /alert %}}


### 4. DB cache loss with backup

Kubernetes cluster and Git repositories remain safe; DB cache database is lost.

{{% alert title="Note" color="primary" %}}
Applicable only to Porch with DB cache configured.
{{% /alert %}}

**Data backed up:** DB cache database contents.

**Data stores lost:** DB cache database (SQL script used to drop all Porch tables, PostgreSQL server deleted and recreated empty of data).

#### Restoration steps:
1. Restore backed-up database contents to PostgreSQL server
2. Perform GitOps reconciliation, gradually (in batches of 20) re-creating all backed-up Porch Repository objects
    1. For each batch, wait until all Repository objects have condition with type "Ready" and status set "True"

**Expected data loss:** None. Complete recovery of state at time DB cache database was backed up. With a backup of the cache database, Porch recovers all data.

### 5. DB cache loss without backup

Kubernetes cluster and Git repositories remain safe; DB cache database is lost without a valid backup.

{{% alert title="Note" color="primary" %}}
Applicable only to Porch with DB cache configured.
{{% /alert %}}

**Data backed up:** None.

**Data stores lost:** DB cache database (SQL script used to drop all Porch tables, PostgreSQL server deleted and recreated empty of data).

#### Restoration steps:
1. Perform GitOps reconciliation, gradually (in batches of 20) re-creating all backed-up Porch Repository objects
    1. Repository objects will fail to become ready, as crucial data is missing from the wiped cache database
2. Restart the `porch-server` microservice:
    1. ```bash
        kubectl -n porch-system delete pod --selector app=porch-server --force --grace-period 0 
       ```
    2. Porch will immediately begin to re-sync all repositories, resulting in a **decrease in quality of service** until
       all repositories are deemed Ready
3. Wait until all Repository objects have condition with type "Ready" and status set "True"
4. List package revisions periodically, monitoring results until state stabilises

**Expected data loss:**

All "work in progress" on package revisions lost:
- package revisions in "Draft" or "Proposed" lifecycle stages - complete loss
- package revisions in "DeletionProposed" lifecycle stage are reverted to "Published" lifecycle stage
    - a similar effect to the use of `porchctl rpkg reject`

{{% alert title="Warning" color="warning" %}}

Having a valid backup of the DB cache database avoids this situation. Porch highly recommends making regular backups.

{{% /alert %}}
