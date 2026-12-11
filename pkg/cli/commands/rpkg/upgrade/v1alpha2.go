// Copyright 2026 The kpt Authors
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//      http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package upgrade

import (
	"context"
	"fmt"
	"path"
	"slices"
	"strings"

	kptfilev1 "github.com/kptdev/kpt/api/kptfile/v1"
	kptfileko "github.com/kptdev/kpt/api/kubeobject/kptfile"
	"github.com/kptdev/kpt/pkg/lib/errors"
	porchapi "github.com/kptdev/porch/api/porch"
	porchapiv1alpha1 "github.com/kptdev/porch/api/porch/v1alpha1"
	porchv1alpha2 "github.com/kptdev/porch/api/porch/v1alpha2"
	apiutil "github.com/kptdev/porch/api/util"
	cliutils "github.com/kptdev/porch/internal/cliutils"
	"github.com/kptdev/porch/pkg/cli/commands/rpkg/util"
	pkgerrors "github.com/pkg/errors"
	"github.com/spf13/cobra"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/cli-runtime/pkg/genericclioptions"
	"k8s.io/client-go/util/retry"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

type v1alpha2Runner struct {
	ctx    context.Context
	cfg    *genericclioptions.ConfigFlags
	client client.Client

	revision      int
	workspace     string
	strategy      string
	discover      string
	subpackageDir string
	forceUpgrade  bool

	workspaceChanged bool

	prs []porchv1alpha2.PackageRevision
}

func newV1Alpha2Runner(ctx context.Context, rcg *genericclioptions.ConfigFlags) *v1alpha2Runner {
	return &v1alpha2Runner{ctx: ctx, cfg: rcg}
}

func (r *v1alpha2Runner) preRunE(cmd *cobra.Command, args []string) error {
	const op errors.Op = command + ".preRunE"
	if r.client == nil {
		c, err := cliutils.CreateV1Alpha2ClientWithFlags(r.cfg)
		if err != nil {
			return errors.E(op, err)
		}
		r.client = c
	}

	// Read shared flags from the command (flags are bound to the v1alpha1 runner)
	r.revision, _ = cmd.Flags().GetInt("revision")
	r.workspace, _ = cmd.Flags().GetString("workspace")
	r.strategy, _ = cmd.Flags().GetString("strategy")
	r.discover, _ = cmd.Flags().GetString("discover")
	r.subpackageDir, _ = cmd.Flags().GetString("subpackage-dir")
	r.forceUpgrade, _ = cmd.Flags().GetBool("force")
	r.workspaceChanged = cmd.Flags().Changed("workspace")

	switch r.discover {
	case "":
		if err := r.validateUpgradeArgs(args); err != nil {
			return errors.E(op, err)
		}
	case upstream, downstream:
		// do nothing
	default:
		return errors.E(op, fmt.Errorf("argument for 'discover' must be one of 'upstream' or 'downstream'"))
	}

	// --discover scans every revision, and a subpackage upgrade matches its upstream by the
	// Kptfile lock, which is not a selectable field: both need the full list. A normal upgrade
	// only needs its own revision, its upstream chain and the upstream package's revisions.
	if r.discover != "" || r.subpackageDir != "" {
		err := r.loadAllPackageRevisions()
		if err != nil {
			return errors.E(op, err)
		}
		return nil
	}
	if err := r.loadUpgradeWorkingSet(args[0]); err != nil {
		return errors.E(op, err)
	}
	return nil
}

// loadAllPackageRevisions loads every PackageRevision in the namespace given with -n, or in all
// namespaces if none was given.
func (r *v1alpha2Runner) loadAllPackageRevisions() error {
	var list porchv1alpha2.PackageRevisionList
	listOpts := []client.ListOption{}
	if r.cfg.Namespace != nil && *r.cfg.Namespace != "" {
		listOpts = append(listOpts, client.InNamespace(*r.cfg.Namespace))
	}
	if err := r.client.List(r.ctx, &list, listOpts...); err != nil {
		return err
	}
	r.prs = list.Items
	return nil
}

// maxUpstreamChain bounds the copyFrom chain walked from the revision being upgraded; longer
// chains fall back to the full list.
const maxUpstreamChain = 32

// loadUpgradeWorkingSet loads only what an upgrade of prName resolves against: the revision
// itself, the revisions named along its spec.source chain, and every revision of the upstream
// package (to pick the latest or the requested --revision). The lookups in this file then work
// on r.prs as before. The cost no longer grows with the number of PackageRevisions in the
// cluster. A downstream cloned from a git URL names no upstream revision, so it falls back to
// the full list and the selfLock match.
func (r *v1alpha2Runner) loadUpgradeWorkingSet(prName string) error {
	r.prs = []porchv1alpha2.PackageRevision{}
	seen := map[string]bool{}
	add := func(pr *porchv1alpha2.PackageRevision) {
		if !seen[pr.Name] {
			seen[pr.Name] = true
			r.prs = append(r.prs, *pr)
		}
	}

	cur, err := r.lookupPackageRevision(prName)
	if err != nil || cur == nil {
		return err // not found: runE reports it
	}
	add(cur)

	for range maxUpstreamChain {
		var next string
		switch src := cur.Spec.Source; {
		case src == nil:
			return nil // no upstream: resolveOldUpstream reports it
		case src.CloneFrom != nil && src.CloneFrom.UpstreamRef != nil:
			next = src.CloneFrom.UpstreamRef.Name
		case src.CloneFrom != nil:
			return r.loadAllPackageRevisions() // git URL clone: upstream found by selfLock
		case src.Upgrade != nil:
			next = src.Upgrade.NewUpstream.Name
		case src.CopyFrom != nil:
			copied, err := r.getPackageRevision(cur.Namespace, src.CopyFrom.Name)
			if err != nil || copied == nil {
				return err
			}
			add(copied)
			cur = copied
			continue
		default:
			return nil
		}

		upstream, err := r.getPackageRevision(cur.Namespace, next)
		if err != nil || upstream == nil {
			return err // not found: resolveOldUpstream reports it
		}
		add(upstream)
		revisions, err := util.ListV1Alpha2PackageRevisionsByFields(r.ctx, r.client, upstream.Namespace, client.MatchingFields{
			string(porchv1alpha2.PkgRevSelectorRepository):  upstream.Spec.RepositoryName,
			string(porchv1alpha2.PkgRevSelectorPackageName): upstream.Spec.PackageName,
		}, 0)
		if err != nil {
			return err
		}
		for i := range revisions {
			add(&revisions[i])
		}
		return nil
	}
	// Chain too long to follow within the budget: use the full-list resolver.
	return r.loadAllPackageRevisions()
}

// lookupPackageRevision finds the revision named on the command line. With -n it is a Get in
// that namespace; without -n it searches all namespaces by metadata.name, as the full list did.
func (r *v1alpha2Runner) lookupPackageRevision(name string) (*porchv1alpha2.PackageRevision, error) {
	if r.cfg.Namespace != nil && *r.cfg.Namespace != "" {
		return r.getPackageRevision(*r.cfg.Namespace, name)
	}
	prs, err := util.ListV1Alpha2PackageRevisionsByFields(r.ctx, r.client, "", client.MatchingFields{
		string(porchv1alpha2.PkgRevSelectorName): name,
	}, 0)
	if err != nil {
		return nil, pkgerrors.Wrapf(err, "find package revision %s", name)
	}
	if len(prs) == 0 {
		return nil, nil
	}
	return &prs[0], nil
}

// getPackageRevision returns the named PackageRevision, or nil if it does not exist.
func (r *v1alpha2Runner) getPackageRevision(namespace, name string) (*porchv1alpha2.PackageRevision, error) {
	var pr porchv1alpha2.PackageRevision
	if err := r.client.Get(r.ctx, client.ObjectKey{Namespace: namespace, Name: name}, &pr); err != nil {
		if apierrors.IsNotFound(err) {
			return nil, nil
		}
		return nil, pkgerrors.Wrapf(err, "get package revision %s/%s", namespace, name)
	}
	return &pr, nil
}

func (r *v1alpha2Runner) validateUpgradeArgs(args []string) error {
	if len(args) < 1 {
		return fmt.Errorf("SOURCE_PACKAGE_REVISION is a required positional argument")
	}
	if len(args) > 1 {
		return fmt.Errorf("too many arguments; SOURCE_PACKAGE_REVISION is the only accepted positional arguments")
	}
	if r.revision < 0 {
		return fmt.Errorf("revision must be positive (and not main)")
	}
	if r.subpackageDir != "" {
		if r.workspaceChanged {
			return fmt.Errorf("--workspace may not be specified on subpackage upgrades")
		}
		if err := porchapi.IsValidSubpackageDir(r.subpackageDir); err != nil {
			return pkgerrors.Wrapf(err, "invalid --subpackage-dir %q", r.subpackageDir)
		}
	} else if r.workspace == "" {
		return fmt.Errorf("workspace is required")
	}
	if r.strategy != "" {
		validStrategies := []string{
			string(porchv1alpha2.ResourceMerge),
			string(porchv1alpha2.FastForward),
			string(porchv1alpha2.ForceDeleteReplace),
			string(porchv1alpha2.CopyMerge),
		}
		if !slices.Contains(validStrategies, r.strategy) {
			return fmt.Errorf("invalid strategy %q; must be one of: %v", r.strategy, validStrategies)
		}
	}
	return nil
}

func (r *v1alpha2Runner) runE(cmd *cobra.Command, args []string) error {
	const op errors.Op = command + ".runE"

	if r.discover != "" {
		if err := r.discoverUpdates(cmd, args); err != nil {
			return errors.E(op, err)
		}
		return nil
	}

	pr := r.findPackageRevision(args[0])
	if pr == nil {
		return errors.E(op, pkgerrors.Errorf("could not find package revision %s", args[0]))
	}

	if r.subpackageDir != "" {
		key := client.ObjectKeyFromObject(pr)
		err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
			if err := r.client.Get(r.ctx, key, pr); err != nil {
				return err
			}
			return r.doSubpackageUpgrade(pr)
		})
		if err != nil {
			return errors.E(op, err)
		}
		fmt.Fprintf(cmd.OutOrStdout(), "independent subpackage in directory %q in package %q upgraded\n", r.subpackageDir, pr.Name)
		return nil
	}

	key := client.ObjectKeyFromObject(pr)
	var newPr *porchv1alpha2.PackageRevision
	var lastErr error
	err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
		if err := r.client.Get(r.ctx, key, pr); err != nil {
			lastErr = err
			return err
		}
		var err error
		newPr, err = r.doUpgrade(pr)
		if err == nil {
			lastErr = nil
		} else {
			lastErr = err
		}
		return err
	})
	if err == nil && lastErr != nil {
		err = lastErr
	}
	if err != nil {
		return errors.E(op, err)
	}

	fmt.Fprintf(cmd.OutOrStdout(), "%s upgraded to %s\n", pr.Name, newPr.Name)
	return nil
}

func (r *v1alpha2Runner) doSubpackageUpgrade(parentPR *porchv1alpha2.PackageRevision) error {
	if parentPR.Spec.Lifecycle != porchv1alpha2.PackageRevisionLifecycleDraft {
		return pkgerrors.Errorf("to upgrade an independent subpackage, its parent package must be in state draft, not %q", parentPR.Spec.Lifecycle)
	}

	var resources porchapiv1alpha1.PackageRevisionResources
	if err := r.client.Get(r.ctx, client.ObjectKey{Namespace: parentPR.Namespace, Name: parentPR.Name}, &resources); err != nil {
		return pkgerrors.Wrapf(err, "could not get the resources for package revision %q", parentPR.Name)
	}

	kptfileString, ok := resources.Spec.Resources[path.Join(r.subpackageDir, kptfilev1.KptFileName)]
	if !ok {
		return pkgerrors.Errorf("could not find Kptfile for independent subpackage at %q in the resources of package %q", path.Join(r.subpackageDir, kptfilev1.KptFileName), parentPR.Spec.PackageName)
	}

	kptfile, err := kptfileko.DecodeKptfile(kptfileString)
	if err != nil {
		return pkgerrors.Wrapf(err, "could not unmarshal Kptfile for independent subpackage at %q in the resources of package %q", path.Join(r.subpackageDir, kptfilev1.KptFileName), parentPR.Spec.PackageName)
	}

	if kptfile.Upstream == nil {
		return pkgerrors.Errorf("independent subpackage at %q in package %q has no upstream source", r.subpackageDir, parentPR.Spec.PackageName)
	}

	var oldUpstreamPr *porchv1alpha2.PackageRevision
	if kptfile.Upstream.Ref != nil && kptfile.Upstream.Ref.Name != "" {
		// Rehome-safe: resolve by the recorded upstream PR name, not the (stale) URL.
		oldUpstreamPr = r.findPackageRevision(kptfile.Upstream.Ref.Name)
		if oldUpstreamPr == nil {
			return pkgerrors.Errorf("upstream package revision %q recorded in the subpackage Kptfile no longer exists; re-clone the subpackage or specify the upstream explicitly", kptfile.Upstream.Ref.Name)
		}
	} else {
		// No recorded ref (legacy or raw git-URL clone): fall back to URL match.
		if kptfile.Upstream.Git == nil {
			return pkgerrors.Errorf("independent subpackage at %q in package %q has no usable upstream source", r.subpackageDir, parentPR.Spec.PackageName)
		}
		oldUpstreamPr, err = r.findPackageRevisionFromUpstreamV2(kptfile.Upstream)
		if err != nil {
			return pkgerrors.Wrapf(err, "could not find upstream package for independent subpackage at %q in package %q", r.subpackageDir, parentPR.Spec.PackageName)
		}
	}
	if !oldUpstreamPr.IsPublished() {
		return pkgerrors.Errorf("old upstream package revision %s is not published", oldUpstreamPr.Name)
	}

	newUpstreamPr, err := r.resolveNewUpstream(oldUpstreamPr.Spec.PackageName, oldUpstreamPr.Spec.RepositoryName)
	if err != nil {
		return err
	}
	if !newUpstreamPr.IsPublished() {
		return pkgerrors.Errorf("new upstream package revision %s is not published", newUpstreamPr.Name)
	}

	parentPR.Spec.SubpackageOperation = &porchv1alpha2.SubpackageOperation{
		SubpackageDir: r.subpackageDir,
		Upgrade: &porchv1alpha2.PackageUpgradeSpec{
			OldUpstream:    porchv1alpha2.PackageRevisionRef{Name: oldUpstreamPr.Name},
			NewUpstream:    porchv1alpha2.PackageRevisionRef{Name: newUpstreamPr.Name},
			CurrentPackage: porchv1alpha2.PackageRevisionRef{Name: parentPR.Name},
			Strategy:       porchv1alpha2.PackageMergeStrategy(r.strategy),
			ForceUpgrade:   r.forceUpgrade,
		},
	}

	return r.client.Update(r.ctx, parentPR)
}

func (r *v1alpha2Runner) findPackageRevisionFromUpstreamV2(up *kptfilev1.Upstream) (*porchv1alpha2.PackageRevision, error) {
	if up == nil || up.Git == nil || up.Git.Repo == "" || up.Git.Directory == "" || up.Git.Ref == "" {
		return nil, pkgerrors.Errorf("could not find upstream references in upstream read from subpackage kptfile")
	}
	upstreamRepo := strings.TrimSuffix(up.Git.Repo, ".git")
	for i := range r.prs {
		pr := &r.prs[i]
		if !pr.IsPublished() || pr.Status.SelfLock == nil || pr.Status.SelfLock.Git == nil {
			continue
		}
		git := pr.Status.SelfLock.Git
		if strings.TrimSuffix(git.Repo, ".git") == upstreamRepo && git.Directory == up.Git.Directory && git.Ref == up.Git.Ref {
			return pr, nil
		}
	}
	return nil, pkgerrors.Errorf("could not find package revision for upstream repo %q directory %q ref %q", up.Git.Repo, up.Git.Directory, up.Git.Ref)
}

func (r *v1alpha2Runner) doUpgrade(pr *porchv1alpha2.PackageRevision) (*porchv1alpha2.PackageRevision, error) {
	if !pr.IsPublished() {
		return nil, pkgerrors.Errorf("to upgrade a package, it must be in a published state, not %q", pr.Spec.Lifecycle)
	}

	oldUpstreamPr, err := r.resolveOldUpstream(pr)
	if err != nil {
		return nil, err
	}

	newUpstreamPr, err := r.resolveNewUpstream(oldUpstreamPr.Spec.PackageName, oldUpstreamPr.Spec.RepositoryName)
	if err != nil {
		return nil, err
	}

	if !newUpstreamPr.IsPublished() {
		return nil, pkgerrors.Errorf("new upstream package revision %s is not published", newUpstreamPr.Name)
	}

	newPr := r.buildUpgradePackageRevision(pr, oldUpstreamPr, newUpstreamPr)
	if err := r.client.Create(r.ctx, newPr); err != nil {
		return nil, pkgerrors.Wrapf(err, "failed to create package revision %q", newPr.Name)
	}
	return newPr, nil
}

func (r *v1alpha2Runner) resolveOldUpstream(pr *porchv1alpha2.PackageRevision) (*porchv1alpha2.PackageRevision, error) {
	oldUpstreamName := r.findUpstreamName(pr)
	if oldUpstreamName == "" {
		return nil, pkgerrors.Errorf("upstream source not found for package revision %q:"+
			" no clone or upgrade source was found in the source spec of the package", pr.Spec.PackageName)
	}

	oldUpstreamPr := r.findPackageRevision(oldUpstreamName)
	if oldUpstreamPr == nil {
		return nil, pkgerrors.Errorf("upstream package revision %s no longer exists", oldUpstreamName)
	}
	if !oldUpstreamPr.IsPublished() {
		return nil, pkgerrors.Errorf("old upstream package revision %s is not published", oldUpstreamPr.Name)
	}
	return oldUpstreamPr, nil
}

func (r *v1alpha2Runner) resolveNewUpstream(pkgName, repoName string) (*porchv1alpha2.PackageRevision, error) {
	if r.revision == 0 {
		pr := r.findLatestPackageRevisionForRef(pkgName, repoName)
		if pr == nil {
			return nil, pkgerrors.Errorf("failed to find latest published revision for package %s in repo %s", pkgName, repoName)
		}
		return pr, nil
	}
	pr := r.findPackageRevisionForRef(pkgName, repoName, r.revision)
	if pr == nil {
		return nil, pkgerrors.Errorf("revision %d does not exist for package %s in repo %s", r.revision, pkgName, repoName)
	}
	return pr, nil
}

func (r *v1alpha2Runner) buildUpgradePackageRevision(pr, oldUpstream, newUpstream *porchv1alpha2.PackageRevision) *porchv1alpha2.PackageRevision {
	return &porchv1alpha2.PackageRevision{
		TypeMeta: metav1.TypeMeta{
			Kind:       "PackageRevision",
			APIVersion: porchv1alpha2.SchemeGroupVersion.Identifier(),
		},
		ObjectMeta: metav1.ObjectMeta{
			Namespace: pr.Namespace,
			Name:      apiutil.ComposePkgRevObjName(pr.Spec.RepositoryName, "", pr.Spec.PackageName, r.workspace),
		},
		Spec: porchv1alpha2.PackageRevisionSpec{
			PackageName:    pr.Spec.PackageName,
			RepositoryName: pr.Spec.RepositoryName,
			WorkspaceName:  r.workspace,
			Lifecycle:      porchv1alpha2.PackageRevisionLifecycleDraft,
			Source: &porchv1alpha2.PackageSource{
				Upgrade: &porchv1alpha2.PackageUpgradeSpec{
					OldUpstream:    porchv1alpha2.PackageRevisionRef{Name: oldUpstream.Name},
					NewUpstream:    porchv1alpha2.PackageRevisionRef{Name: newUpstream.Name},
					CurrentPackage: porchv1alpha2.PackageRevisionRef{Name: pr.Name},
					Strategy:       porchv1alpha2.PackageMergeStrategy(r.strategy),
					ForceUpgrade:   r.forceUpgrade,
				},
			},
		},
	}
}

func (r *v1alpha2Runner) findPackageRevision(prName string) *porchv1alpha2.PackageRevision {
	for i := range r.prs {
		if r.prs[i].Name == prName {
			return &r.prs[i]
		}
	}
	return nil
}

func (r *v1alpha2Runner) findPackageRevisionForRef(name, repo string, revision int) *porchv1alpha2.PackageRevision {
	for i := range r.prs {
		pr := &r.prs[i]
		if pr.Spec.PackageName == name && pr.Spec.RepositoryName == repo && pr.IsPublished() && pr.Status.Revision == revision {
			return pr
		}
	}
	return nil
}

func (r *v1alpha2Runner) findLatestPackageRevisionForRef(name, repo string) *porchv1alpha2.PackageRevision {
	latest := 0
	var output *porchv1alpha2.PackageRevision
	for i := range r.prs {
		pr := &r.prs[i]
		if pr.Spec.PackageName == name && pr.Spec.RepositoryName == repo && pr.IsPublished() && pr.Status.Revision > latest {
			latest = pr.Status.Revision
			output = pr
		}
	}
	return output
}

// findUpstreamName walks spec.source to find the upstream PR name.
func (r *v1alpha2Runner) findUpstreamName(pr *porchv1alpha2.PackageRevision) string {
	if pr.Spec.Source == nil {
		return ""
	}
	switch {
	case pr.Spec.Source.CloneFrom != nil:
		if pr.Spec.Source.CloneFrom.UpstreamRef != nil {
			return pr.Spec.Source.CloneFrom.UpstreamRef.Name
		}
		// Git URL clone — no upstream PR name in spec. Match via selfLock.
		if up := r.findUpstreamBySelfLock(pr.Status.UpstreamLock); up != nil {
			return up.Name
		}
		return ""
	case pr.Spec.Source.CopyFrom != nil:
		if source := r.findPackageRevision(pr.Spec.Source.CopyFrom.Name); source != nil {
			return r.findUpstreamName(source)
		}
		return ""
	case pr.Spec.Source.Upgrade != nil:
		return pr.Spec.Source.Upgrade.NewUpstream.Name
	default:
		return ""
	}
}

// findUpstreamBySelfLock finds a published PR whose selfLock matches the given lock.
// Used when the downstream was cloned via git URL (no upstreamRef name in spec).
func (r *v1alpha2Runner) findUpstreamBySelfLock(lock *porchv1alpha2.Locator) *porchv1alpha2.PackageRevision {
	if lock == nil || lock.Git == nil {
		return nil
	}
	for i := range r.prs {
		pr := &r.prs[i]
		if !pr.IsPublished() {
			continue
		}
		if pr.Status.SelfLock == nil || pr.Status.SelfLock.Git == nil {
			continue
		}
		git := pr.Status.SelfLock.Git
		if git.Repo == lock.Git.Repo && git.Directory == lock.Git.Directory && git.Ref == lock.Git.Ref {
			return pr
		}
	}
	return nil
}
