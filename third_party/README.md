# Local forks of 3rd party dependencies

## Kubernetes API server

`k8s.io/apiserver-v<version>` is a clone of the upstream Kubernetes API server at the version in `go.mod`, wired in with a `replace` directive.

It differs from upstream in two ways:

- Local patches from [`scripts/util/patches`](../scripts/util/patches/README.md) are applied (currently: the hard coded request timeout is raised from 34 seconds to 290 seconds).
- The `.git`, `.github` and `OWNERS` files are removed.

To upgrade, bump the `k8s.io/*` modules and the `replace` line in `go.mod`, then run `make update-kube-apiserver-vendoring` and delete the previous `apiserver-v<old>` directory. The script re-clones upstream and re-applies the patches.
