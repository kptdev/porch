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

package api

import (
	"strings"

	porchapi "github.com/kptdev/porch/api/porch/v1alpha1"
	configapi "github.com/kptdev/porch/api/porchconfig/v1alpha1"
	suiteutils "github.com/kptdev/porch/test/e2e/suiteutils"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// TestSubpackageBlocksUpstreamDeletion checks a subpackage blocks its upstream until deleted.
func (t *PorchSuite) TestSubpackageBlocksUpstreamDeletion() {
	t.skipUnlessUsingDBCache() // the CR cache only checks clone and upgrade tasks
	const (
		repo          = "delete-guard-subpkg"
		subpackageDir = "network"
	)
	t.RegisterGitRepositoryF(t.GetPorchTestRepoURL(), repo, "", suiteutils.GiteaUser, suiteutils.GiteaPassword)

	upstream := t.createPR(repo, cloneePackageName, clonedWorkspaceV1)
	t.approvePR(upstream)

	parentPR := t.createPR(repo, parentPackageName, parentWorkspace)
	parentPR, err := t.cloneSubpackage(parentPR, upstream, subpackageDir)
	t.Require().NoError(err)
	t.approvePR(parentPR)

	t.assertProposeDeleteRefused(upstream, parentPR.Name+" (subpackage "+subpackageDir+")")

	t.deletePR(parentPR)
	t.refreshPR(upstream)
	t.deletePR(upstream)
}

// TestCopyOfCloneBlocksUpstreamDeletion checks a copy of a clone blocks the upstream after the clone is deleted.
func (t *PorchSuite) TestCopyOfCloneBlocksUpstreamDeletion() {
	t.skipUnlessUsingDBCache() // the CR cache only checks clone and upgrade tasks
	const repo = "delete-guard-copy"
	t.RegisterGitRepositoryF(t.GetPorchTestRepoURL(), repo, "", suiteutils.GiteaUser, suiteutils.GiteaPassword)

	upstream := t.createPR(repo, cloneePackageName, clonedWorkspaceV1)
	t.approvePR(upstream)

	clone := t.CreatePackageSkeleton(repo, "consumer", "v1")
	clone.Spec.Tasks = []porchapi.Task{{
		Type: porchapi.TaskTypeClone,
		Clone: &porchapi.PackageCloneTaskSpec{
			Upstream: porchapi.UpstreamPackage{
				Type:        porchapi.RepositoryTypeGit,
				UpstreamRef: &porchapi.PackageRevisionRef{Name: upstream.Name},
			},
		},
	}}
	t.CreateF(clone)
	t.approvePR(clone)
	t.assertProposeDeleteRefused(upstream, clone.Name)

	copied := t.copyPR(repo, clone, "v2")
	t.approvePR(copied)
	t.deletePR(clone)

	t.assertProposeDeleteRefused(upstream, copied.Name)

	t.deletePR(copied)
	t.refreshPR(upstream)
	t.deletePR(upstream)
}

// TestCloneBlocksUpstreamDeleteAfterProposal checks DELETE is refused for an upstream cloned after propose-delete.
func (t *PorchSuite) TestCloneBlocksUpstreamDeleteAfterProposal() {
	const repo = "delete-guard-delete"
	t.RegisterGitRepositoryF(t.GetPorchTestRepoURL(), repo, "", suiteutils.GiteaUser, suiteutils.GiteaPassword)

	upstream := t.createPR(repo, cloneePackageName, clonedWorkspaceV1)
	t.approvePR(upstream)
	upstream.Spec.Lifecycle = porchapi.PackageRevisionLifecycleDeletionProposed
	t.UpdateApprovalF(upstream)

	clone := t.CreatePackageSkeleton(repo, "consumer", "v1")
	clone.Spec.Tasks = []porchapi.Task{{
		Type: porchapi.TaskTypeClone,
		Clone: &porchapi.PackageCloneTaskSpec{
			Upstream: porchapi.UpstreamPackage{
				Type:        porchapi.RepositoryTypeGit,
				UpstreamRef: &porchapi.PackageRevisionRef{Name: upstream.Name},
			},
		},
	}}
	t.CreateF(clone)

	err := t.Client.Delete(t.GetContext(), &porchapi.PackageRevision{
		ObjectMeta: metav1.ObjectMeta{Namespace: t.Namespace, Name: upstream.Name},
	})
	t.Require().Error(err, "deleting a referenced upstream must be refused")
	t.True(apierrors.IsForbidden(err), "want Forbidden, got %v", err)
	t.Contains(err.Error(), t.Namespace+"/"+clone.Name)

	t.deletePR(clone)
	t.refreshPR(upstream)
	t.deletePR(upstream)
}

// TestPushRemovingSubpackageReleasesUpstream checks a push without the subpackage releases its upstream.
func (t *PorchSuite) TestPushRemovingSubpackageReleasesUpstream() {
	t.skipUnlessUsingDBCache() // the CR cache only checks clone and upgrade tasks
	const (
		repo          = "delete-guard-push"
		subpackageDir = "network"
	)
	t.RegisterGitRepositoryF(t.GetPorchTestRepoURL(), repo, "", suiteutils.GiteaUser, suiteutils.GiteaPassword)

	upstream := t.createPR(repo, cloneePackageName, clonedWorkspaceV1)
	t.approvePR(upstream)

	parentPR := t.createPR(repo, parentPackageName, parentWorkspace)
	parentPR, err := t.cloneSubpackage(parentPR, upstream, subpackageDir)
	t.Require().NoError(err)
	t.assertProposeDeleteRefused(upstream, parentPR.Name+" (subpackage "+subpackageDir+")")

	// Push the parent's content without the subpackage.
	var prr porchapi.PackageRevisionResources
	t.GetF(client.ObjectKey{Namespace: t.Namespace, Name: parentPR.Name}, &prr)
	t.Require().Contains(prr.Spec.Resources, subpackageDir+"/Kptfile")
	for name := range prr.Spec.Resources {
		if strings.HasPrefix(name, subpackageDir+"/") {
			delete(prr.Spec.Resources, name)
		}
	}
	t.UpdateF(&prr)

	t.assertProposeDeleteAllowed(upstream)

	t.deletePR(upstream)
	t.refreshPR(parentPR)
	t.deletePR(parentPR)
}

// TestSubpackageUpgradeMovesBlockToNewUpstream checks a subpackage upgrade moves the block to the new upstream.
func (t *PorchSuite) TestSubpackageUpgradeMovesBlockToNewUpstream() {
	t.skipUnlessUsingDBCache() // the CR cache only checks clone and upgrade tasks
	const (
		repo          = "delete-guard-upgrade"
		subpackageDir = "network"
	)
	t.RegisterGitRepositoryF(t.GetPorchTestRepoURL(), repo, "", suiteutils.GiteaUser, suiteutils.GiteaPassword)

	upstreamV1 := t.createPR(repo, cloneePackageName, clonedWorkspaceV1)
	t.approvePR(upstreamV1)
	upstreamV2 := t.copyPR(repo, upstreamV1, clonedWorkspaceV2)
	t.approvePR(upstreamV2)

	parentPR := t.createPR(repo, parentPackageName, parentWorkspace)
	parentPR, err := t.cloneSubpackage(parentPR, upstreamV1, subpackageDir)
	t.Require().NoError(err)
	parentPR, err = t.upgradeSubpackage(parentPR, upstreamV1, upstreamV2, subpackageDir)
	t.Require().NoError(err)
	t.approvePR(parentPR)

	blocker := parentPR.Name + " (subpackage " + subpackageDir + ")"
	t.assertProposeDeleteRefused(upstreamV2, blocker)
	t.assertProposeDeleteAllowed(upstreamV1)

	t.deletePR(upstreamV1)
	t.refreshPR(parentPR)
	t.deletePR(parentPR)
	t.refreshPR(upstreamV2)
	t.deletePR(upstreamV2)
}

// TestDeletingDependentRepositoryReleasesUpstream checks deleting the dependent's repository releases the upstream.
func (t *PorchSuite) TestDeletingDependentRepositoryReleasesUpstream() {
	const (
		upstreamRepo   = "delete-guard-repo-up"
		downstreamRepo = "delete-guard-repo-down"
	)
	// Two Repositories on one git repository must use separate, non-nested directories.
	t.RegisterGitRepositoryF(t.GetPorchTestRepoURL(), upstreamRepo, "upstream", suiteutils.GiteaUser, suiteutils.GiteaPassword)
	t.RegisterGitRepositoryF(t.GetPorchTestRepoURL(), downstreamRepo, "downstream", suiteutils.GiteaUser, suiteutils.GiteaPassword)

	upstream := t.createPR(upstreamRepo, cloneePackageName, clonedWorkspaceV1)
	t.approvePR(upstream)

	clone := t.CreatePackageSkeleton(downstreamRepo, "consumer", "v1")
	clone.Spec.Tasks = []porchapi.Task{{
		Type: porchapi.TaskTypeClone,
		Clone: &porchapi.PackageCloneTaskSpec{
			Upstream: porchapi.UpstreamPackage{
				Type:        porchapi.RepositoryTypeGit,
				UpstreamRef: &porchapi.PackageRevisionRef{Name: upstream.Name},
			},
		},
	}}
	t.CreateF(clone)
	t.approvePR(clone)
	t.assertProposeDeleteRefused(upstream, clone.Name)

	t.DeleteF(&configapi.Repository{ObjectMeta: metav1.ObjectMeta{Namespace: t.Namespace, Name: downstreamRepo}})
	t.WaitUntilRepositoryDeleted(downstreamRepo, t.Namespace)

	t.assertProposeDeleteAllowed(upstream)
	t.deletePR(upstream)
}

// assertProposeDeleteAllowed expects propose-delete of upstream to succeed.
func (t *PorchSuite) assertProposeDeleteAllowed(upstream *porchapi.PackageRevision) {
	t.T().Helper()
	t.refreshPR(upstream)
	upstream.Spec.Lifecycle = porchapi.PackageRevisionLifecycleDeletionProposed
	t.Require().NoError(t.UpdateApprovalE(upstream), "proposing deletion of a released upstream must succeed")
	t.refreshPR(upstream)
}

// assertProposeDeleteRefused expects propose-delete to be refused, naming blocker, with upstream left Published.
func (t *PorchSuite) assertProposeDeleteRefused(upstream *porchapi.PackageRevision, blocker string) {
	t.T().Helper()
	t.refreshPR(upstream)
	upstream.Spec.Lifecycle = porchapi.PackageRevisionLifecycleDeletionProposed
	err := t.UpdateApprovalE(upstream)
	t.Require().Error(err, "proposing deletion of a referenced upstream must be refused")
	t.True(apierrors.IsForbidden(err), "want Forbidden, got %v", err)
	t.Contains(err.Error(), t.Namespace+"/"+blocker)

	var current porchapi.PackageRevision
	t.GetF(client.ObjectKey{Namespace: t.Namespace, Name: upstream.Name}, &current)
	t.Equal(porchapi.PackageRevisionLifecyclePublished, current.Spec.Lifecycle, "the refused upstream stays Published")
	*upstream = current
}
