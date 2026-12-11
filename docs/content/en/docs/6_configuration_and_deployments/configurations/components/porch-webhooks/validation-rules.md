---
title: "Webhook Validation Rules"
type: docs
weight: 2
description: "Detailed validation rules for Porch webhooks"
---

Webhooks validate resources at admission time, before they're written to Kubernetes etcd. This means invalid configurations are rejected immediately, preventing invalid state from entering the system. The validation rules below are enforced by two webhooks: one for PackageRevision v1alpha2 resources and one for Repository resources.

## PackageRevision Validation

### CREATE

When creating a PackageRevision, the webhook validates:

**Repository** must exist in the same namespace and have the `porch.kpt.dev/v1alpha2-migration: "true"` annotation. If missing, you'll see the `Repository {namespace}/{name} not found` or `not enabled for v1alpha2` error messages. Add the annotation to the Repository resource.

**Lifecycle** must be `Draft` or `Proposed`. Use `Draft` for work-in-progress or `Proposed` to request approval immediately. Creating directly as `Published` or `DeletionProposed` is rejected.

**Source** must specify exactly one of: `init` (new), `cloneFrom` (clone), `copyFrom` (copy), or `upgrade` (upgrade). You'll get an error if none or multiple are set.

**Workspace** must be unique within the package. If you receive the `workspace 'drafting' already exists for package 'example-package'` error message, choose a different name or delete the existing draft. The webhook finds the matching PackageRevisions through an index on repository, package and workspace, so the check does not slow down as the namespace grows. See [Lookups and Field Selectors](#lookups-and-field-selectors).

### UPDATE

**Immutable fields** (`spec.source`, `spec.packageName`, `spec.repository`, `spec.workspaceName`) cannot be changed after creation. If you need to change these, delete and recreate the PackageRevision.

**Lifecycle transitions** must follow the valid state machine: `Draft → Proposed → Published → DeletionProposed`, and `Published ↔ DeletionProposed`. By default, `Draft` cannot skip to `Published`; enable direct publication with `--allow-direct-publication-from-draft` on **porch-server** and `--packagerevisions.allow-direct-publication-from-draft` on **porch-controllers** (both must match). You cannot downgrade (e.g., `Published` back to `Draft`).

**Render race prevention** blocks lifecycle changes while render is in progress or before content has been rendered. Wait for rendering to complete or push new content before changing lifecycle.

### DELETE

**Upstream references** prevent deletion if other PackageRevisions reference this one as upstream (via `cloneFrom` or `upgrade`). Delete referencing packages first, or carefully use cascade deletion.

**Published packages** require moving to `DeletionProposed` first via a lifecycle transition, then delete. Draft packages can be deleted immediately.

---

## Repository Validation

### CREATE/UPDATE

**Git conflict detection** prevents multiple repositories from claiming the same git location (URL + branch + directory). If you see the `Repository conflict with existing repository: {namespace}/{name}` error message, use a different branch, directory, or namespace.

**URLs are compared exactly**, character for character. Two URLs that only look alike do not conflict, for example `https://host/a/b.git` and `https://host/a-b.git`. Each distinct URL has its own local Git clone and lock (see [Locking and why rehomes must be grouped]({{% relref "/docs/4_tutorials_and_how-tos/working_with_porch_repositories/repository-rehoming.md#locking-and-why-rehomes-must-be-grouped" %}})), so they are different repositories to Porch. The same applies to spellings of one remote, such as `http` and `https`, or with and without a trailing `.git`: Porch treats them as different URLs and does not report a conflict.

**Directory nesting** is also prevented. A root directory conflicts with any subdirectory under the same URL+branch, and subdirectories cannot be nested under each other. For example, you cannot have both `/` and `/foo` or both `/foo` and `/foo/bar` for the same URL+branch combination.

**Namespace scope**: an identical URL+branch+directory only conflicts within the same namespace, so the same location can be registered once per namespace. Root and nested directory conflicts apply across all namespaces.

Conflicts are found by looking up Repositories by `spec.git.repo` and `spec.git.branch`. See [Lookups and Field Selectors](#lookups-and-field-selectors).

**OCI repositories** don't have these constraints since they're endpoint-based rather than directory-based. Multiple OCI repositories can use the same URL if they reference different endpoints.

### UPDATE

**Immutable fields** are enforced by CEL validation rules on the Repository CRD. The following fields cannot be changed after creation; attempting to modify them is rejected at admission time with a `spec.<field> is immutable` error:

- `spec.type`
- `spec.git.branch`
- `spec.git.createBranch`
- `spec.git.directory`
- `spec.oci.registry`

To change an immutable field, delete and recreate the Repository resource.

**`spec.git.repo` is mutable.** Changing the Git URL rehomes the repository to a different remote. The URL change is still subject to the webhook's cross-resource conflict checks: `RepositoryValidator.Handle` runs on UPDATE as well as CREATE, so a new URL (together with the branch and directory) that duplicates or nests with another Repository's Git location is rejected at admission time, exactly as on create (with the namespace scope described above). What is **not** checked at admission is *history compatibility* — whether the new remote is the same repository Porch was already tracking. That is validated asynchronously during the next repository sync: the commit recorded in `status.gitCommitHash` must still be present in the history of the configured branch on the new remote (it need not be the new HEAD — the branch may have moved forward). If the recorded commit is not in the new branch's history, the sync fails and the repository reports `Ready=False` / `Reason=Error`. See [Rehoming a Repository]({{% relref "/docs/2_concepts/repositories#rehoming-a-repository" %}}) for the full behavior and [Repository Rehoming Fails After URL Change]({{% relref "/docs/9_troubleshooting_and_faq/repository-sync#repository-rehoming-fails-after-url-change" %}}) for troubleshooting.

---

## Lookups and Field Selectors

Both webhooks must find existing resources before they can validate a request. They use indexed lookups so the cost of a check does not grow with the number of resources in the cluster.

### Repository lookups

The Repository CRD declares `spec.git.repo` and `spec.git.branch` as [selectable fields](https://kubernetes.io/docs/tasks/extend-kubernetes/custom-resources/custom-resource-definitions/#selectable-fields-for-custom-resources). The API server can therefore filter Repositories by Git URL and branch. The webhook asks for the Repositories with the same URL and branch as the one being validated, and checks only those for conflicts.

You can use the same field selectors with kubectl, for example to see who already uses a Git location:

```bash
kubectl get repositories --all-namespaces \
  --field-selector spec.git.repo=<git-url>,spec.git.branch=<branch>
```

The URL must match exactly. Only these two `spec` fields are selectable. A selector on any other field, such as `spec.git.directory`, is rejected with `field label not supported`.

**Fallback.** If the API server does not support these selectors, the webhook lists all Repositories instead and filters them itself. This happens on a cluster that does not support CRD selectable fields (they are beta from Kubernetes 1.31 and stable in 1.32), or when the installed Repository CRD is older than the Porch version and does not declare them. The webhook reads the list in pages of 500 and follows the continue token until it has seen every Repository, so a duplicate is not missed because the API server truncated a large list. The result is the same as with selectors, but the cost grows with the total number of Repositories.

To confirm which case applies, run the `kubectl get repositories --field-selector` command above. A `field label not supported` error means the installed CRD does not declare the selectors. Apply the Repository CRD that ships with your Porch version to restore the indexed lookup. The webhook logs the switch to the fallback at verbosity 3 as `field selectors not supported, paging through all repositories`; raise `--log-verbosity` to `3` to see it (see [Porch Controllers]({{% relref "/docs/6_configuration_and_deployments/configurations/components/porch-controllers-config" %}})).

### PackageRevision lookups

The workspace uniqueness check on CREATE needs the PackageRevisions with the same repository, package and workspace. The PackageRevision controller keeps an in-memory index of the PackageRevisions in its cache, keyed by those three values, and the webhook queries it. The webhook then compares the candidates exactly, so the index only narrows the set. This index is internal to porch-controllers: it is not a CRD field, you cannot query it with kubectl, and it needs no configuration.

---

## Common Issues

**Repository not found or not enabled for v1alpha2**: Verify the repository exists with `kubectl get repositories -n namespace`. If it exists, add the migration annotation: `kubectl annotate repository repo -n namespace porch.kpt.dev/v1alpha2-migration=true`

**Workspace already exists**: Choose a different workspace name or delete the existing draft. List with `kubectl get packagerevisions -n namespace` to see what workspaces are in use.

**Invalid lifecycle transition**: The default path is Draft → Proposed → Published (`porchctl rpkg propose` then `porchctl rpkg approve`). Draft → Published is rejected unless `--allow-direct-publication-from-draft` is true on porch-server and `--packagerevisions.allow-direct-publication-from-draft` is true on porch-controllers.

**Cannot change lifecycle during render**: Wait for rendering to complete by checking `kubectl describe packagerevision <name> -n namespace`, or push new content and retry.

**Repository conflict**: List existing repositories with `kubectl get repositories -n namespace` and use a different branch, directory, or namespace for your new repository. To see which repositories use the same Git location, run `kubectl get repositories --all-namespaces --field-selector spec.git.repo=<git-url>,spec.git.branch=<branch>`. The URL must match exactly; a URL that only looks similar (for example `a/b.git` and `a-b.git`) is a different location and does not conflict.

---

## Performance

Webhooks timeout after 30 seconds per operation, with expected latency <100ms p99. If you see timeouts, check pod resources (CPU/memory), etcd performance, network latency to the webhook endpoint, and webhook logs for errors.

---

## See Also

- [Webhook Architecture](./_index.md)
- [Certificate Management](./cert-manager-webhooks.md)
