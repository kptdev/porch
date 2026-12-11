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

package content

import (
	"context"
	"fmt"
	"strings"
	"time"

	kptfilev1 "github.com/kptdev/kpt/api/kptfile/v1"
	"github.com/kptdev/kpt/pkg/kptfile/kptfileutil"
	"github.com/kptdev/porch/api/porch/key"
	porchv1alpha2 "github.com/kptdev/porch/api/porch/v1alpha2"
	"github.com/kptdev/porch/pkg/prrstore"
	"github.com/kptdev/porch/pkg/repository"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// unownedContent is a published revision of a repository this process has not opened, such as one owned by another
// controller shard. Files come from the PRRStore and the lock from the PackageRevision status; published revisions
// are immutable, so the two cannot disagree.
type unownedContent struct {
	key   key.PackageRevisionKey
	pr    *porchv1alpha2.PackageRevision
	store prrstore.PRRReader
}

var _ repository.PackageContent = &unownedContent{}

// getUnownedContent returns the content of a published revision from the PRRStore and its PackageRevision. notOpen
// is returned unchanged when the revision is missing or unpublished, so drafts still wait for their own repository.
func (c *accessor) getUnownedContent(ctx context.Context, repoKey key.RepositoryKey, pkg, workspace string, notOpen error) (repository.PackageContent, error) {
	path, leaf := key.SplitPackagePathName(pkg)
	prKey := key.PackageRevisionKey{
		PkgKey:        key.PackageKey{RepoKey: repoKey, Path: path, Package: leaf},
		WorkspaceName: workspace,
	}
	var pr porchv1alpha2.PackageRevision
	if err := c.prReader.Get(ctx, client.ObjectKey{Namespace: repoKey.Namespace, Name: prKey.K8SName()}, &pr); err != nil {
		return nil, notOpen
	}
	if !porchv1alpha2.LifecycleIsPublished(pr.Spec.Lifecycle) {
		return nil, notOpen
	}
	if pr.Status.SelfLock == nil || pr.Status.SelfLock.Git == nil {
		return nil, fmt.Errorf("%w: package revision %s has no lock yet", repository.ErrContentNotReady, pr.Name)
	}
	prKey.Revision = pr.Status.Revision
	return &unownedContent{key: prKey, pr: &pr, store: c.prrStore}, nil
}

func (u *unownedContent) Key() key.PackageRevisionKey { return u.key }

func (u *unownedContent) Lifecycle(context.Context) string { return string(u.pr.Spec.Lifecycle) }

func (u *unownedContent) GetResourceContents(ctx context.Context) (map[string]string, error) {
	resources, err := u.store.GetResources(ctx, u.key)
	if err != nil {
		return nil, err
	}
	if len(resources) == 0 {
		return nil, fmt.Errorf("%w: no content stored for package revision %s", repository.ErrContentNotReady, u.pr.Name)
	}
	return resources, nil
}

func (u *unownedContent) GetKptfile(ctx context.Context) (kptfilev1.KptFile, error) {
	resources, err := u.GetResourceContents(ctx)
	if err != nil {
		return kptfilev1.KptFile{}, err
	}
	kf, err := kptfileutil.DecodeKptfile(strings.NewReader(resources[kptfilev1.KptFileName]))
	if err != nil {
		return kptfilev1.KptFile{}, fmt.Errorf("error decoding %s of %s: %w", kptfilev1.KptFileName, u.pr.Name, err)
	}
	return *kf, nil
}

func (u *unownedContent) GetUpstreamLock(ctx context.Context) (kptfilev1.Upstream, kptfilev1.Locator, error) {
	kf, err := u.GetKptfile(ctx)
	if err != nil {
		return kptfilev1.Upstream{}, kptfilev1.Locator{}, err
	}
	if kf.Upstream == nil || kf.UpstreamLock == nil {
		return kptfilev1.Upstream{}, kptfilev1.Locator{}, fmt.Errorf("package revision %s has no upstream", u.pr.Name)
	}
	return *kf.Upstream, *kf.UpstreamLock, nil
}

// GetLock matches the git revision's lock: the Upstream is the lock without the commit.
func (u *unownedContent) GetLock(context.Context) (kptfilev1.Upstream, kptfilev1.Locator, error) {
	g := u.pr.Status.SelfLock.Git
	return kptfilev1.Upstream{
			Type: kptfilev1.GitOrigin,
			Git:  &kptfilev1.Git{Repo: g.Repo, Directory: g.Directory, Ref: g.Ref},
		}, kptfilev1.Locator{
			Type: kptfilev1.GitOrigin,
			Git:  &kptfilev1.GitLock{Repo: g.Repo, Directory: g.Directory, Ref: g.Ref, Commit: g.Commit},
		}, nil
}

func (u *unownedContent) GetCommitInfo() (time.Time, string) {
	var t time.Time
	if u.pr.Status.PublishedAt != nil {
		t = u.pr.Status.PublishedAt.Time
	}
	return t, u.pr.Status.PublishedBy
}
