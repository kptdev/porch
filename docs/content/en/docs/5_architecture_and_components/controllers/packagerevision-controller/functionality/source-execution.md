---
title: "Source Execution"
type: docs
weight: 1
description: |
  How the PR Controller creates initial package content.
---

## Overview

Source execution handles one-time package creation. When a user creates a PackageRevision with `spec.source` set, the controller executes the specified operation to produce initial content in the shared cache. This phase is idempotent: the guard is `status.creationSource`; if it is already set, source execution is skipped entirely.

After any source execution, the controller creates a draft in the cache, writes the resources, closes the draft (committing to Git), and requeues to trigger rendering.

## Init

Creates a brand new package by generating a Kptfile with the specified metadata (name, description, keywords). No external dependencies.

```yaml
spec:
  source:
    init:
      description: "Edge router configuration"
      keywords:
        - router
        - edge
```

## Clone

Copies content from an upstream package. Two modes are supported:

**From a registered PackageRevision** (by upstream ref):

```yaml
spec:
  source:
    cloneFrom:
      upstreamRef:
        name: upstream-repo-base-pkg-v1
```

**From a raw Git URL:**

```yaml
spec:
  source:
    cloneFrom:
      type: git
      git:
        repo: https://github.com/example/blueprints.git
        ref: basens/v1
        directory: /basens
        secretRef:
          name: my-repo-auth
```

In both cases, the Kptfile's `upstream` and `upstreamLock` fields are set to track the source, enabling future upgrades.

## Copy

Creates a new revision from an existing published revision of the same package in the same repository. This is the mechanism for "edit an existing package": copy the latest published revision into a new draft workspace.

```yaml
spec:
  source:
    copyFrom:
      name: my-repo-my-package-v1
```

## Upgrade

Performs a 3-way merge between the old upstream, new upstream, and current local package. The old upstream is the package revision named by `upstream.ref` in the current package's `Kptfile`. A `Kptfile` without that ref is matched to the published package revision with the same repository, package directory and locked commit, or the same git ref when no commit is locked. Supports multiple merge strategies:

| Strategy | Behaviour |
|----------|-----------|
| `resource-merge` | Field-level merge respecting KRM semantics (default) |
| `fast-forward` | Only succeeds if local has no changes from old upstream |
| `force-delete-replace` | Replaces local content entirely with new upstream |
| `copy-merge` | Copies new upstream, preserving local-only files |

After merging, the Kptfile `upstream`/`upstreamLock` fields are updated to reference the new upstream version.

### Upstream validation

Before merging, the controller validates the upgrade spec. It rejects an upgrade unless:

- the new upstream is a revision of the same package, in the same repository, as the old upstream
- the old upstream is the revision the current package was derived from, taken from the current package's `spec.source` and meeting one of the following criteria in order of preference:
  - `cloneFrom.upstreamRef` names it directly
  - `upgrade.newUpstream` names it, for a package created by an earlier upgrade
  - `copyFrom.name` is followed recursively upward to the package it was originally copied from, and that package's source is used
  - where `spec.source` records no upstream name (a clone from a git URL, no `spec.source`, `init`, or a copy whose source has been deleted), the current package's `status.upstreamLock` matches the old upstream's git location on repository, package path and revision

A package with no recorded upstream and no `status.upstreamLock` is rejected with `upstream source not found`.

The old upstream's package path is its Repository's `spec.git.directory` plus its package name. For a clone from a git URL, the lock's `directory` is read as relative to the repository root. Otherwise, it is also read as relative to `spec.git.directory`, with either reading accepted when `spec.source` doesn't say which applies.

The `status.upstreamLock` comparison uses repository URLs, so after a [repository rehome]({{% relref "/docs/4_tutorials_and_how-tos/working_with_porch_repositories/repository-rehoming.md" %}}) it can reject a request where the two locks hold different URLs. Matching by name is not affected.

A rejected upgrade sets `Ready=False`, with a message starting `invalid upstream package reference`. `spec.source` is immutable, so correct a rejected request by creating a new PackageRevision. Setting `forceUpgrade: true` in `spec.source.upgrade` skips these checks.
