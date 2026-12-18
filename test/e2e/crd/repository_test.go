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

package crd

import (
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"

	porchv1alpha2 "github.com/kptdev/porch/api/porch/v1alpha2"
	configapi "github.com/kptdev/porch/api/porchconfig/v1alpha1"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

var _ = Describe("Repository", Ordered, Label("infra"), func() {
	var env *testEnv

	BeforeAll(func() {
		env = sharedEnv()
	})

	// --- Tests that use the shared porch-test repo registered in BeforeSuite ---

	It("should register a git repository and become ready", func() {
		By("verifying repository spec")
		repo := &configapi.Repository{}
		Expect(k8sClient.Get(env.Ctx, client.ObjectKey{Namespace: env.Namespace, Name: porchTestRepo}, repo)).To(Succeed())
		Expect(repo.Spec.Type).To(Equal(configapi.RepositoryTypeGit))
	})

	It("should allow updating mutable fields", func() {
		By("updating the description")
		repo := &configapi.Repository{}
		Expect(k8sClient.Get(env.Ctx, client.ObjectKey{Namespace: env.Namespace, Name: porchTestRepo}, repo)).To(Succeed())
		repo.Spec.Description = "updated description"
		Expect(k8sClient.Update(env.Ctx, repo)).To(Succeed())

		By("verifying the description was updated")
		Expect(k8sClient.Get(env.Ctx, client.ObjectKey{Namespace: env.Namespace, Name: porchTestRepo}, repo)).To(Succeed())
		Expect(repo.Spec.Description).To(Equal("updated description"))
	})

	It("should allow modification of spec.git.repo (repository rehoming)", func() {
		// Use a dedicated repo, NOT the shared porch-test repo. Pointing a repo at
		// a bogus URL (even briefly) leaves it unable to sync, and any package
		// created against it cannot be rendered until it recovers. Because Ginkgo
		// randomizes order across Ordered containers, mutating the shared repo here
		// can destabilize unrelated containers that create packages against
		// porch-test (observed as PackageRevisions stuck with no conditions). A
		// throwaway repo keeps the blast radius inside this test.
		const (
			rehomeRepo = "rehome-mutable-test"
			newRepoURL = "https://github.com/MyOrganization/blueprints.git"
		)
		createGiteaRepo(rehomeRepo)
		DeferCleanup(deleteGiteaRepo, rehomeRepo)
		DeferCleanup(cleanupRepo, env.Ctx, env.Namespace, rehomeRepo)
		registerV1Alpha2Repo(env.Ctx, env.Namespace, rehomeRepo)

		By("changing the repo URL")
		Eventually(func() error {
			repo := &configapi.Repository{}
			if err := k8sClient.Get(env.Ctx, client.ObjectKey{Namespace: env.Namespace, Name: rehomeRepo}, repo); err != nil {
				return err
			}
			repo.Spec.Git.Repo = newRepoURL
			err := k8sClient.Update(env.Ctx, repo)
			if apierrors.IsConflict(err) {
				return err // retry on conflict
			}
			// Any non-conflict error means the mutable update was wrongly rejected.
			Expect(err).NotTo(HaveOccurred())
			return nil
		}).WithTimeout(defaultTimeout).WithPolling(defaultInterval).Should(Succeed())

		By("verifying repo URL was updated")
		repo := &configapi.Repository{}
		Expect(k8sClient.Get(env.Ctx, client.ObjectKey{Namespace: env.Namespace, Name: rehomeRepo}, repo)).To(Succeed())
		Expect(repo.Spec.Git.Repo).To(Equal(newRepoURL))

		By("restoring the original repo URL")
		Eventually(func() error {
			repo := &configapi.Repository{}
			if err := k8sClient.Get(env.Ctx, client.ObjectKey{Namespace: env.Namespace, Name: rehomeRepo}, repo); err != nil {
				return err
			}
			repo.Spec.Git.Repo = giteaRepoURL(rehomeRepo)
			err := k8sClient.Update(env.Ctx, repo)
			if apierrors.IsConflict(err) {
				return err // retry on conflict
			}
			Expect(err).NotTo(HaveOccurred())
			return nil
		}).WithTimeout(defaultTimeout).WithPolling(defaultInterval).Should(Succeed())
	})

	It("should reject modification of immutable fields", func() {
		By("attempting to change branch")
		Eventually(func() error {
			repo := &configapi.Repository{}
			if err := k8sClient.Get(env.Ctx, client.ObjectKey{Namespace: env.Namespace, Name: porchTestRepo}, repo); err != nil {
				return err
			}
			repo.Spec.Git.Branch = "different-branch"
			err := k8sClient.Update(env.Ctx, repo)
			if err == nil {
				return fmt.Errorf("expected update to be rejected")
			}
			if apierrors.IsConflict(err) {
				return err // retry on conflict
			}
			Expect(err.Error()).To(ContainSubstring("immutable"))
			return nil
		}).WithTimeout(defaultTimeout).WithPolling(defaultInterval).Should(Succeed())

		By("attempting to change createBranch")
		// createBranch has a CRD default of false, so it is always present in the
		// stored spec and the immutability rule applies even though porch-test was
		// registered without setting it explicitly.
		Eventually(func() error {
			repo := &configapi.Repository{}
			if err := k8sClient.Get(env.Ctx, client.ObjectKey{Namespace: env.Namespace, Name: porchTestRepo}, repo); err != nil {
				return err
			}
			repo.Spec.Git.CreateBranch = !repo.Spec.Git.CreateBranch
			err := k8sClient.Update(env.Ctx, repo)
			if err == nil {
				return fmt.Errorf("expected update to be rejected")
			}
			if apierrors.IsConflict(err) {
				return err // retry on conflict
			}
			Expect(err.Error()).To(ContainSubstring("immutable"))
			return nil
		}).WithTimeout(defaultTimeout).WithPolling(defaultInterval).Should(Succeed())
	})

	It("should preserve packages after repo re-sync", NodeTimeout(15*time.Second), func(ctx SpecContext) {
		By("creating and publishing a package")
		pr := newPackageRevision(env.Namespace, porchTestRepo, "resync-pkg", "v1", withInit("resync test"))
		Expect(k8sClient.Create(ctx, pr)).To(Succeed())
		waitForReady(ctx, pr)
		publishPackage(ctx, pr)

		By("recording the published state")
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(pr), pr)).To(Succeed())
		originalRevision := pr.Status.Revision
		originalWorkspace := pr.Spec.WorkspaceName

		By("triggering a repo re-sync")
		triggerRepoSync(ctx, env.Namespace, porchTestRepo)

		By("waiting for sync to complete")
		waitForRepoReady(ctx, env.Namespace, porchTestRepo)

		By("verifying the package still exists with correct metadata")
		Eventually(func(g Gomega) {
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(pr), pr)).To(Succeed())
			g.Expect(pr.Status.Revision).To(Equal(originalRevision))
			g.Expect(pr.Spec.WorkspaceName).To(Equal(originalWorkspace))
			g.Expect(pr.Spec.Lifecycle).To(Equal(porchv1alpha2.PackageRevisionLifecyclePublished))
		}).WithTimeout(defaultTimeout).Should(Succeed())
	})

	It("should not resurrect deleted packages after repo re-sync", func() {
		By("creating and publishing a package")
		pr := newPackageRevision(env.Namespace, porchTestRepo, "resync-del-pkg", "v1", withInit("delete resync test"))
		Expect(k8sClient.Create(env.Ctx, pr)).To(Succeed())
		waitForReady(env.Ctx, pr)
		publishPackage(env.Ctx, pr)

		By("deleting the published package")
		deletePackage(env.Ctx, pr)
		Eventually(func() bool {
			err := k8sClient.Get(env.Ctx, client.ObjectKeyFromObject(pr), pr)
			return apierrors.IsNotFound(err)
		}).WithTimeout(defaultTimeout).Should(BeTrue())

		By("triggering a repo re-sync")
		triggerRepoSync(env.Ctx, env.Namespace, porchTestRepo)
		waitForRepoReady(env.Ctx, env.Namespace, porchTestRepo)

		By("verifying the deleted package does not reappear")
		Consistently(func() bool {
			err := k8sClient.Get(env.Ctx, client.ObjectKeyFromObject(pr), pr)
			return apierrors.IsNotFound(err)
		}).WithTimeout(5 * time.Second).Should(BeTrue())
	})

	// A deleted Draft must not come back on the next sync. With push-drafts-to-git=false
	// the Draft lives only in the PRRStore, so a row left behind would be listed again.
	It("should not resurrect a deleted Draft after repo re-sync", func() {
		By("creating a Draft package with pushed content")
		pr := newPackageRevision(env.Namespace, porchTestRepo, "resync-del-draft", "v1", withInit("delete draft resync test"))
		Expect(k8sClient.Create(env.Ctx, pr)).To(Succeed())
		waitForReady(env.Ctx, pr)
		updatePRRResources(env.Ctx, env.Namespace, pr.Name, map[string]string{
			"draft.yaml": "apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: draft-data\n",
		})
		waitForRendered(env.Ctx, pr)

		By("deleting the Draft")
		deletePackage(env.Ctx, pr)

		By("triggering a repo re-sync")
		triggerRepoSync(env.Ctx, env.Namespace, porchTestRepo)
		waitForRepoReady(env.Ctx, env.Namespace, porchTestRepo)

		By("verifying the deleted Draft does not reappear")
		Consistently(func() bool {
			err := k8sClient.Get(env.Ctx, client.ObjectKeyFromObject(pr), pr)
			return apierrors.IsNotFound(err)
		}).WithTimeout(5 * time.Second).Should(BeTrue())
	})

	It("should list packages from working repo even with a hanging repo present", func() {
		By("creating a package in the working repo")
		pr := newPackageRevision(env.Namespace, porchTestRepo, "hang-test-pkg", "v1", withInit("hanging repo test"))
		Expect(k8sClient.Create(env.Ctx, pr)).To(Succeed())
		waitForReady(env.Ctx, pr)

		By("creating a hanging (unreachable) repo")
		hangingRepo := &configapi.Repository{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "hanging-repo",
				Namespace: env.Namespace,
				Annotations: map[string]string{
					"porch.kpt.dev/v1alpha2-migration": "true",
				},
			},
			Spec: configapi.RepositorySpec{
				Type: configapi.RepositoryTypeGit,
				Git: &configapi.GitRepository{
					Repo: "http://10.255.255.1/hanging.git",
				},
			},
		}
		Expect(k8sClient.Create(env.Ctx, hangingRepo)).To(Succeed())
		DeferCleanup(func() {
			k8sClient.Get(env.Ctx, client.ObjectKeyFromObject(hangingRepo), hangingRepo)
			hangingRepo.Finalizers = nil
			k8sClient.Update(env.Ctx, hangingRepo)
			k8sClient.Delete(env.Ctx, hangingRepo)
		})

		By("listing packages with field selector for working repo")
		var list porchv1alpha2.PackageRevisionList
		Expect(k8sClient.List(env.Ctx, &list, client.InNamespace(env.Namespace),
			client.MatchingFields{string(porchv1alpha2.PkgRevSelectorRepository): porchTestRepo},
		)).To(Succeed())

		By("verifying the working repo's package is returned")
		found := false
		for _, item := range list.Items {
			if item.Name == pr.Name {
				found = true
				break
			}
		}
		Expect(found).To(BeTrue(), "expected to find package from working repo")
	})

	It("should not prefix package names with repository directory", func() {
		repoName := "dir-test"
		createGiteaRepo(repoName)
		DeferCleanup(deleteGiteaRepo, repoName)

		By("creating auth secret")
		secretName := repoName + "-auth"
		secret := &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: secretName, Namespace: env.Namespace},
			Immutable:  new(true),
			Data:       map[string][]byte{"username": []byte(giteaUser), "password": []byte(giteaPassword)},
			Type:       corev1.SecretTypeBasicAuth,
		}
		Expect(k8sClient.Create(env.Ctx, secret)).To(Succeed())

		By("registering dir-test repo with directory filter")
		repo := &configapi.Repository{
			ObjectMeta: metav1.ObjectMeta{
				Name:      repoName,
				Namespace: env.Namespace,
				Annotations: map[string]string{
					"porch.kpt.dev/v1alpha2-migration": "true",
				},
			},
			Spec: configapi.RepositorySpec{
				Type: configapi.RepositoryTypeGit,
				Git: &configapi.GitRepository{
					Repo:      giteaRepoURL(repoName),
					Branch:    "main",
					Directory: "test-dir",
					SecretRef: configapi.SecretRef{Name: secretName},
				},
			},
		}
		Expect(k8sClient.Create(env.Ctx, repo)).To(Succeed())
		DeferCleanup(cleanupRepo, env.Ctx, env.Namespace, repoName)
		waitForRepoReady(env.Ctx, env.Namespace, repoName)

		By("creating a package in the directory-filtered repo")
		pr := newPackageRevision(env.Namespace, repoName, "dir-pkg", "v1", withInit("directory test"))
		Expect(k8sClient.Create(env.Ctx, pr)).To(Succeed())
		waitForReady(env.Ctx, pr)
		publishPackage(env.Ctx, pr)

		By("verifying package name does not include directory prefix")
		Expect(pr.Spec.PackageName).NotTo(HavePrefix("test-dir"))
		Expect(strings.Contains(pr.Spec.PackageName, "test-dir")).To(BeFalse())
	})

	// --- Tests that need their own repo config (separate namespace to avoid URL conflicts) ---

	It("should report error for unreachable repository", func() {
		repoName := "error-test"

		By("creating a repository pointing to an invalid URL")
		repo := &configapi.Repository{
			ObjectMeta: metav1.ObjectMeta{
				Name:      repoName,
				Namespace: env.Namespace,
				Annotations: map[string]string{
					"porch.kpt.dev/v1alpha2-migration": "true",
				},
			},
			Spec: configapi.RepositorySpec{
				Type: configapi.RepositoryTypeGit,
				Git: &configapi.GitRepository{
					Repo: "https://repo.invalid/nonexistent.git",
				},
			},
		}
		Expect(k8sClient.Create(env.Ctx, repo)).To(Succeed())
		DeferCleanup(func() {
			k8sClient.Delete(env.Ctx, repo)
		})

		By("waiting for Ready=False condition")
		Eventually(func(g Gomega) {
			g.Expect(k8sClient.Get(env.Ctx, client.ObjectKey{Namespace: env.Namespace, Name: repoName}, repo)).To(Succeed())
			g.Expect(repo.Status.Conditions).To(ContainElement(SatisfyAll(
				HaveField("Type", Equal(configapi.RepositoryReady)),
				HaveField("Status", Equal(metav1.ConditionFalse)),
			)))
		}).WithTimeout(180 * time.Second).WithPolling(5 * time.Second).Should(Succeed()) // longer timeout — DNS resolution for invalid host
	})

	// Opt-in: set E2E_REPO_BURST above the controller's repositories.maxConcurrentSyncs.
	It("should bring a burst of new repositories to Ready", func() {
		v := os.Getenv("E2E_REPO_BURST")
		if v == "" {
			Skip("set E2E_REPO_BURST to run")
		}
		burst, err := strconv.Atoi(v)
		Expect(err).NotTo(HaveOccurred(), "E2E_REPO_BURST must be an integer")

		names := make([]string, burst)
		for i := range names {
			names[i] = fmt.Sprintf("sync-burst-%d", i)
			recreateGiteaRepo(names[i])
			DeferCleanup(deleteGiteaRepo, names[i])
			DeferCleanup(cleanupRepo, env.Ctx, env.Namespace, names[i])
		}

		By(fmt.Sprintf("registering %d repositories in parallel", burst))
		start := time.Now()
		fns := make([]func() error, burst)
		for i, name := range names {
			fns[i] = func() error {
				registerV1Alpha2Repo(env.Ctx, env.Namespace, name)
				return nil
			}
		}
		runInParallel(fns...)

		// A repo over the sync limit used to wait a fixed 30s before retrying.
		Expect(time.Since(start)).To(BeNumerically("<", 30*time.Second))
	})

	It("should default branch to main", func() {
		By("creating a separate gitea repo for branch-default test")
		createGiteaRepo("branch-default")
		DeferCleanup(deleteGiteaRepo, "branch-default")

		By("creating a repository without specifying branch")
		repo := &configapi.Repository{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "branch-default",
				Namespace: env.Namespace,
				Annotations: map[string]string{
					"porch.kpt.dev/v1alpha2-migration": "true",
				},
			},
			Spec: configapi.RepositorySpec{
				Type: configapi.RepositoryTypeGit,
				Git: &configapi.GitRepository{
					Repo: giteaRepoURL("branch-default"),
				},
			},
		}
		Expect(k8sClient.Create(env.Ctx, repo)).To(Succeed())
		DeferCleanup(func() {
			k8sClient.Delete(env.Ctx, repo)
		})

		By("verifying branch defaults to main")
		Expect(k8sClient.Get(env.Ctx, client.ObjectKey{Namespace: env.Namespace, Name: "branch-default"}, repo)).To(Succeed())
		Expect(repo.Spec.Git.Branch).To(Equal("main"))
	})

	It("should discover packages from a registered repository", func() {
		By("verifying basens/v1 discovered from test-blueprints (registered in BeforeSuite)")
		pr := &porchv1alpha2.PackageRevision{}
		Expect(k8sClient.Get(env.Ctx, client.ObjectKey{
			Namespace: env.Namespace,
			Name:      crdName(testBlueprintsRepo, "basens", "v1"),
		}, pr)).To(Succeed())
		Expect(pr.Spec.PackageName).To(Equal("basens"))
		Expect(pr.Spec.RepositoryName).To(Equal(testBlueprintsRepo))
		Expect(pr.Spec.Lifecycle).To(Equal(porchv1alpha2.PackageRevisionLifecyclePublished))

		By("verifying ResourcesSizeBytes is populated for discovered package")
		Expect(pr.Status.ResourcesSizeBytes).To(BeNumerically(">", int64(0)))
	})

	It("should seed lifecycle and revision for discovered published packages", func() {
		By("verifying basens/v1 from test-blueprints has lifecycle and revision set")
		pr := &porchv1alpha2.PackageRevision{}
		Eventually(func(g Gomega) {
			g.Expect(k8sClient.Get(env.Ctx, client.ObjectKey{
				Namespace: env.Namespace,
				Name:      crdName(testBlueprintsRepo, "basens", "v1"),
			}, pr)).To(Succeed())
			g.Expect(pr.Spec.Lifecycle).To(Equal(porchv1alpha2.PackageRevisionLifecyclePublished))
			g.Expect(pr.Status.Revision).To(Equal(1))
		}).WithTimeout(defaultTimeout).Should(Succeed())

		By("verifying basens/v2 has a higher revision")
		pr2 := &porchv1alpha2.PackageRevision{}
		Eventually(func(g Gomega) {
			g.Expect(k8sClient.Get(env.Ctx, client.ObjectKey{
				Namespace: env.Namespace,
				Name:      crdName(testBlueprintsRepo, "basens", "v2"),
			}, pr2)).To(Succeed())
			g.Expect(pr2.Spec.Lifecycle).To(Equal(porchv1alpha2.PackageRevisionLifecyclePublished))
			g.Expect(pr2.Status.Revision).To(Equal(2))
		}).WithTimeout(defaultTimeout).Should(Succeed())
	})

	It("should cascade-delete PackageRevision CRDs when repository is deleted", func() {
		repoName := "cascade-test"
		createGiteaRepo(repoName)
		DeferCleanup(deleteGiteaRepo, repoName)

		By("registering the repo")
		registerV1Alpha2Repo(env.Ctx, env.Namespace, repoName)

		By("creating and publishing a package")
		pr := newPackageRevision(env.Namespace, repoName, "cascade-pkg", "v1", withInit("cascade test"))
		Expect(k8sClient.Create(env.Ctx, pr)).To(Succeed())
		waitForReady(env.Ctx, pr)
		publishPackage(env.Ctx, pr)

		By("verifying the package exists with correct ownerReference fields")
		Expect(k8sClient.Get(env.Ctx, client.ObjectKeyFromObject(pr), pr)).To(Succeed())
		controllerRef := metav1.GetControllerOf(pr)
		Expect(controllerRef).NotTo(BeNil(), "expected a controlling ownerReference")
		Expect(controllerRef.Kind).To(Equal("Repository"))
		Expect(controllerRef.Name).To(Equal(repoName))
		Expect(controllerRef.BlockOwnerDeletion).NotTo(BeNil())
		Expect(*controllerRef.BlockOwnerDeletion).To(BeTrue())

		By("deleting the repository")
		repo := &configapi.Repository{}
		Expect(k8sClient.Get(env.Ctx, client.ObjectKey{Namespace: env.Namespace, Name: repoName}, repo)).To(Succeed())
		Expect(k8sClient.Delete(env.Ctx, repo)).To(Succeed())

		By("verifying the PackageRevision CRD is garbage collected")
		Eventually(func() bool {
			err := k8sClient.Get(env.Ctx, client.ObjectKeyFromObject(pr), pr)
			return apierrors.IsNotFound(err)
		}).WithTimeout(defaultTimeout).Should(BeTrue())
	})

	It("should enforce repository conflict rules in the webhook", func() {
		// test-blueprints is registered at the repo root in BeforeSuite. Every create
		// here is a server-side dry run: it goes through the admission webhook and the
		// CRD's field selectors, but is never stored, so nothing syncs or needs cleanup.
		newRepo := func(name, url, branch, dir string) *configapi.Repository {
			return &configapi.Repository{
				ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: env.Namespace},
				Spec: configapi.RepositorySpec{
					Type: configapi.RepositoryTypeGit,
					Git:  &configapi.GitRepository{Repo: url, Branch: branch, Directory: dir},
				},
			}
		}
		blueprintsURL := giteaRepoURL(testBlueprintsRepo)

		By("listing repositories with the spec.git.repo and spec.git.branch field selectors")
		// k8sClient talks to the API server directly, so this is a server-side field
		// selector. It fails with "field label not supported" if the Repository CRD does
		// not declare these selectableFields; the webhook's fallback would hide that.
		var selected configapi.RepositoryList
		Expect(k8sClient.List(env.Ctx, &selected, client.InNamespace(env.Namespace),
			client.MatchingFields{"spec.git.repo": blueprintsURL, "spec.git.branch": "main"},
		)).To(Succeed())
		Expect(selected.Items).NotTo(BeEmpty())
		for _, r := range selected.Items {
			Expect(r.Spec.Git.Repo).To(Equal(blueprintsURL))
			Expect(r.Spec.Git.Branch).To(Equal("main"))
		}
		Expect(selected.Items).To(ContainElement(HaveField("Name", Equal(testBlueprintsRepo))))

		By("rejecting a duplicate with the same URL, branch and directory in the same namespace")
		err := k8sClient.Create(env.Ctx, newRepo("conflict-same", blueprintsURL, "main", ""), client.DryRunAll)
		Expect(apierrors.IsForbidden(err)).To(BeTrue(), "expected a webhook denial, got: %v", err)
		Expect(err.Error()).To(ContainSubstring(fmt.Sprintf(
			"Repository conflict with existing repository: %s/%s", env.Namespace, testBlueprintsRepo)))

		By("rejecting a subdirectory of a repository registered at the root")
		err = k8sClient.Create(env.Ctx, newRepo("conflict-subdir", blueprintsURL, "main", "basens"), client.DryRunAll)
		Expect(apierrors.IsForbidden(err)).To(BeTrue(), "expected a webhook denial, got: %v", err)
		Expect(err.Error()).To(ContainSubstring("Repository conflict with existing repository"))

		By("allowing the same URL on a different branch")
		Expect(k8sClient.Create(env.Ctx,
			newRepo("conflict-branch", blueprintsURL, "other-branch", ""), client.DryRunAll)).To(Succeed())

		By("allowing a different URL that looks the same with / replaced by -")
		lookalikeURL := strings.Replace(blueprintsURL, "/"+testBlueprintsRepo+".git", "/test/blueprints.git", 1)
		Expect(lookalikeURL).NotTo(Equal(blueprintsURL))
		Expect(k8sClient.Create(env.Ctx,
			newRepo("conflict-lookalike", lookalikeURL, "main", ""), client.DryRunAll)).To(Succeed())

		// The exact-duplicate rule only applies within a namespace; nested directories
		// conflict across namespaces. A dry-run create needs its namespace to exist.
		ns2 := env.Namespace + "-conflict"
		Expect(k8sClient.Create(env.Ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns2}})).To(Succeed())
		DeferCleanup(func() {
			k8sClient.Delete(env.Ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns2}})
		})
		inNS2 := func(r *configapi.Repository) *configapi.Repository {
			r.Namespace = ns2
			return r
		}

		By("allowing the same URL, branch and directory in another namespace - multi tenancy")
		Expect(k8sClient.Create(env.Ctx,
			inNS2(newRepo("conflict-other-ns", blueprintsURL, "main", "")), client.DryRunAll)).To(Succeed())

		By("rejecting a subdirectory of the root registration from another namespace")
		err = k8sClient.Create(env.Ctx,
			inNS2(newRepo("conflict-subdir-other-ns", blueprintsURL, "main", "basens")), client.DryRunAll)
		Expect(apierrors.IsForbidden(err)).To(BeTrue(), "expected a webhook denial, got: %v", err)
		// ns2 holds no repositories, so the conflict must be with one in another namespace.
		Expect(err.Error()).To(ContainSubstring("Repository conflict with existing repository"))
	})

	It("should enforce conflict rules for a repository registered at a subdirectory", func() {
		// The webhook only compares against stored repositories, so one real
		// registration at a subdirectory is needed; the cases are then dry runs.
		const siblingsRepo = "conflict-siblings"
		createGiteaRepo(siblingsRepo)
		DeferCleanup(deleteGiteaRepo, siblingsRepo)
		DeferCleanup(cleanupRepo, env.Ctx, env.Namespace, siblingsRepo)
		registerV1Alpha2Repo(env.Ctx, env.Namespace, siblingsRepo, func(r *configapi.Repository) {
			r.Spec.Git.Directory = "subdir1"
		})

		siblingsURL := giteaRepoURL(siblingsRepo)
		dryRun := func(name, dir string) error {
			return k8sClient.Create(env.Ctx, &configapi.Repository{
				ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: env.Namespace},
				Spec: configapi.RepositorySpec{
					Type: configapi.RepositoryTypeGit,
					Git:  &configapi.GitRepository{Repo: siblingsURL, Branch: "main", Directory: dir},
				},
			}, client.DryRunAll)
		}
		expectDenied := func(err error) {
			Expect(apierrors.IsForbidden(err)).To(BeTrue(), "expected a webhook denial, got: %v", err)
			Expect(err.Error()).To(ContainSubstring(fmt.Sprintf(
				"Repository conflict with existing repository: %s/%s", env.Namespace, siblingsRepo)))
		}

		By("allowing a sibling directory")
		Expect(dryRun("siblings-subdir2", "subdir2")).To(Succeed())

		By("allowing a sibling whose name only shares a prefix")
		Expect(dryRun("siblings-subdir10", "subdir10")).To(Succeed())

		By("rejecting the same directory")
		expectDenied(dryRun("siblings-same", "subdir1"))

		By("rejecting a directory nested inside the registered one")
		expectDenied(dryRun("siblings-nested", "subdir1/nested"))

		By("rejecting the repository root")
		expectDenied(dryRun("siblings-root", ""))
	})

	// Deleting a repository must remove its PRRStore rows. The store has no foreign key to
	// the repository, so with push-drafts-to-git=false the store-only drafts it leaves
	// behind would list as ghosts, and become CRDs, if the name were registered again.
	//
	// The git repo is recreated empty first, so anything the new repository lists came from
	// the store. With push-drafts-to-git=true drafts are unmarked and never listed from the
	// store, so the spec only guards the delete/re-register path.
	//
	// The CRDs are garbage collected after the Repository is gone, when the per-revision
	// finalizers can no longer reach it, so only the repository's own cleanup removes rows.
	It("should not resurrect store-only drafts when a deleted repository is registered again", func() {
		const (
			repoName      = "ghost-draft-repo"
			draftPkg      = "ghost-draft"
			proposedPkg   = "ghost-proposed"
			workspaceName = "v1"
		)
		// CRD object names are "<repo>.<package>.<workspace>".
		repoPackageRevisions := func() []string {
			list := &porchv1alpha2.PackageRevisionList{}
			ExpectWithOffset(1, k8sClient.List(env.Ctx, list, client.InNamespace(env.Namespace))).To(Succeed())
			var names []string
			for _, p := range list.Items {
				if strings.HasPrefix(p.Name, repoName+".") {
					names = append(names, p.Name)
				}
			}
			return names
		}

		createGiteaRepo(repoName)
		DeferCleanup(deleteGiteaRepo, repoName)

		By("registering the repository")
		registerV1Alpha2Repo(env.Ctx, env.Namespace, repoName)
		DeferCleanup(cleanupRepo, env.Ctx, env.Namespace, repoName)

		By("creating a Draft package with pushed content")
		draft := newPackageRevision(env.Namespace, repoName, draftPkg, workspaceName, withInit("ghost draft"))
		Expect(k8sClient.Create(env.Ctx, draft)).To(Succeed())
		waitForReady(env.Ctx, draft)
		updatePRRResources(env.Ctx, env.Namespace, draft.Name, map[string]string{
			"ghost.yaml": "apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: ghost-data\n",
		})
		waitForRendered(env.Ctx, draft)

		By("creating a Proposed package")
		proposed := newPackageRevision(env.Namespace, repoName, proposedPkg, workspaceName, withInit("ghost proposed"))
		Expect(k8sClient.Create(env.Ctx, proposed)).To(Succeed())
		waitForReady(env.Ctx, proposed)
		patchLifecycle(env.Ctx, proposed, porchv1alpha2.PackageRevisionLifecycleProposed)
		waitForReady(env.Ctx, proposed)

		Expect(repoPackageRevisions()).To(ConsistOf(
			crdName(repoName, draftPkg, workspaceName),
			crdName(repoName, proposedPkg, workspaceName),
		))

		By("deleting the repository")
		repo := &configapi.Repository{}
		Expect(k8sClient.Get(env.Ctx, client.ObjectKey{Namespace: env.Namespace, Name: repoName}, repo)).To(Succeed())
		Expect(k8sClient.Delete(env.Ctx, repo)).To(Succeed())

		By("waiting for the repository and its PackageRevision CRDs to be gone")
		Eventually(func() bool {
			err := k8sClient.Get(env.Ctx, client.ObjectKey{Namespace: env.Namespace, Name: repoName}, &configapi.Repository{})
			return apierrors.IsNotFound(err)
		}).WithTimeout(defaultTimeout).WithPolling(defaultInterval).Should(BeTrue())
		Eventually(repoPackageRevisions).WithTimeout(defaultTimeout).WithPolling(defaultInterval).Should(BeEmpty())

		By("removing the auth secret so the same repository can be registered again")
		cleanupRepo(env.Ctx, env.Namespace, repoName)
		Eventually(func() bool {
			err := k8sClient.Get(env.Ctx, client.ObjectKey{Namespace: env.Namespace, Name: repoName + "-auth"}, &corev1.Secret{})
			return apierrors.IsNotFound(err)
		}).WithTimeout(defaultTimeout).WithPolling(defaultInterval).Should(BeTrue())

		By("recreating the backing git repo empty, so git holds no trace of the drafts")
		recreateGiteaRepo(repoName)

		By("registering a repository of the same name again")
		registerV1Alpha2Repo(env.Ctx, env.Namespace, repoName)
		triggerRepoSync(env.Ctx, env.Namespace, repoName)
		waitForRepoReady(env.Ctx, env.Namespace, repoName)

		By("verifying no ghost draft or proposed package comes back")
		Consistently(func(g Gomega) {
			g.Expect(repoPackageRevisions()).To(BeEmpty(),
				"the new repository has an empty git repo, so any package revision is a ghost from the PRRStore")
		}).WithTimeout(20 * time.Second).WithPolling(500 * time.Millisecond).Should(Succeed())
	})

	It("should isolate packages across namespaces", func() {
		By("creating a second namespace")
		ns2 := env.Namespace + "-iso"
		Expect(k8sClient.Create(env.Ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns2}})).To(Succeed())
		DeferCleanup(func() {
			cleanupRepo(env.Ctx, ns2, testBlueprintsRepo)
			k8sClient.Delete(env.Ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns2}})
		})

		By("registering test-blueprints in the second namespace")
		registerV1Alpha2Repo(env.Ctx, ns2, testBlueprintsRepo)
		triggerRepoSync(env.Ctx, ns2, testBlueprintsRepo)
		waitForDiscovery(env.Ctx, ns2, crdName(testBlueprintsRepo, "basens", "v1"))

		By("verifying packages exist in both namespaces")
		var list1 porchv1alpha2.PackageRevisionList
		Expect(k8sClient.List(env.Ctx, &list1, client.InNamespace(env.Namespace))).To(Succeed())
		var list2 porchv1alpha2.PackageRevisionList
		Expect(k8sClient.List(env.Ctx, &list2, client.InNamespace(ns2))).To(Succeed())
		Expect(list1.Items).NotTo(BeEmpty())
		Expect(list2.Items).NotTo(BeEmpty())

		By("verifying each namespace only contains its own packages")
		for _, pr := range list1.Items {
			Expect(pr.Namespace).To(Equal(env.Namespace))
		}
		for _, pr := range list2.Items {
			Expect(pr.Namespace).To(Equal(ns2))
		}
	})

	// Listings are served from the local clone, so a revision published through one
	// Repository must still be seen when another Repository on the same git repo publishes.
	It("should number revisions published through two Repositories on one git repo", func() {
		const (
			repoName = "shared-publish"
			pkg      = "shared-pkg"
		)
		ns2 := env.Namespace + "-shared"

		// Recreate: tags from a prior run would otherwise be discovered at registration.
		recreateGiteaRepo(repoName)
		DeferCleanup(deleteGiteaRepo, repoName)
		Expect(k8sClient.Create(env.Ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns2}})).To(Succeed())
		DeferCleanup(func() {
			removePackageRevisionFinalizers(env.Ctx, ns2)
			k8sClient.Delete(env.Ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns2}})
		})

		By("registering the same git repo in two namespaces")
		registerV1Alpha2Repo(env.Ctx, env.Namespace, repoName)
		DeferCleanup(cleanupRepo, env.Ctx, env.Namespace, repoName)
		registerV1Alpha2Repo(env.Ctx, ns2, repoName)
		DeferCleanup(cleanupRepo, env.Ctx, ns2, repoName)

		By("creating a draft of the same package through each Repository")
		pr1 := newPackageRevision(env.Namespace, repoName, pkg, "ws1", withInit("first tenant"))
		Expect(k8sClient.Create(env.Ctx, pr1)).To(Succeed())
		DeferCleanup(deletePackage, env.Ctx, pr1)
		pr2 := newPackageRevision(ns2, repoName, pkg, "ws2", withInit("second tenant"))
		Expect(k8sClient.Create(env.Ctx, pr2)).To(Succeed())
		DeferCleanup(deletePackage, env.Ctx, pr2)
		waitForReady(env.Ctx, pr1)
		waitForReady(env.Ctx, pr2)

		By("publishing through the first Repository")
		publishPackage(env.Ctx, pr1)
		Expect(pr1.Status.Revision).To(Equal(1))

		By("publishing through the second Repository, without a repository sync")
		publishPackage(env.Ctx, pr2)
		Expect(pr2.Status.Revision).To(Equal(2))

		Eventually(func() []string {
			return listGiteaTags(repoName)
		}).WithTimeout(defaultTimeout).Should(ContainElements(pkg+"/v1", pkg+"/v2"))
	})

	It("should surface partial PackageRevision sync failures via PackageRevisionSyncComplete", func() {
		// Dedicated namespace: the quota below is namespace-wide and would break
		// other specs that create PackageRevisions in the shared namespace.
		ns := env.Namespace + "-pkgrev-sync"
		const quotaLimit = 5
		Expect(k8sClient.Create(env.Ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}})).To(Succeed())
		DeferCleanup(func() {
			cleanupRepo(env.Ctx, ns, testBlueprintsRepo)
			k8sClient.Delete(env.Ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}})
		})

		By("capping the number of PackageRevisions in the namespace")
		quota := &corev1.ResourceQuota{
			ObjectMeta: metav1.ObjectMeta{Name: "cap-packagerevisions", Namespace: ns},
			Spec: corev1.ResourceQuotaSpec{
				Hard: corev1.ResourceList{
					"count/packagerevisions.porch.kpt.dev": resource.MustParse(fmt.Sprint(quotaLimit)),
				},
			},
		}
		Expect(k8sClient.Create(env.Ctx, quota)).To(Succeed())

		By("registering test-blueprints, which has more package revisions than the quota allows")
		registerV1Alpha2Repo(env.Ctx, ns, testBlueprintsRepo)

		By("verifying the repository stays Ready but reports a partial PackageRevision sync failure")
		Eventually(func(g Gomega) {
			repo := &configapi.Repository{}
			g.Expect(k8sClient.Get(env.Ctx, client.ObjectKey{Namespace: ns, Name: testBlueprintsRepo}, repo)).To(Succeed())
			g.Expect(meta.IsStatusConditionTrue(repo.Status.Conditions, configapi.RepositoryReady)).To(BeTrue())
			cond := meta.FindStatusCondition(repo.Status.Conditions, configapi.RepositoryPackageRevisionSyncComplete)
			g.Expect(cond).NotTo(BeNil())
			g.Expect(cond.Status).To(Equal(metav1.ConditionFalse))
			g.Expect(cond.Reason).To(Equal(configapi.ReasonPartialSyncFailure))
			g.Expect(cond.Message).To(ContainSubstring("PackageRevisions failed to sync"))
			g.Expect(cond.Message).To(ContainSubstring("exceeded quota"))
		}).WithTimeout(defaultTimeout).WithPolling(defaultInterval).Should(Succeed())

		var capped porchv1alpha2.PackageRevisionList
		Expect(k8sClient.List(env.Ctx, &capped, client.InNamespace(ns))).To(Succeed())
		Expect(capped.Items).To(HaveLen(quotaLimit))

		By("verifying a status write without a full sync keeps the condition unchanged")
		repo := &configapi.Repository{}
		Expect(k8sClient.Get(env.Ctx, client.ObjectKey{Namespace: ns, Name: testBlueprintsRepo}, repo)).To(Succeed())
		before := meta.FindStatusCondition(repo.Status.Conditions, configapi.RepositoryPackageRevisionSyncComplete).DeepCopy()
		Expect(before).NotTo(BeNil())
		// A runOnceAt in the future only acknowledges the spec change: the controller
		// writes status (observedGeneration) without running a full sync.
		Eventually(func(g Gomega) {
			g.Expect(k8sClient.Get(env.Ctx, client.ObjectKey{Namespace: ns, Name: testBlueprintsRepo}, repo)).To(Succeed())
			future := metav1.NewTime(time.Now().Add(time.Hour))
			if repo.Spec.Sync == nil {
				repo.Spec.Sync = &configapi.RepositorySync{}
			}
			repo.Spec.Sync.RunOnceAt = &future
			g.Expect(k8sClient.Update(env.Ctx, repo)).To(Succeed())
		}).WithTimeout(defaultTimeout).WithPolling(defaultInterval).Should(Succeed())
		Eventually(func(g Gomega) {
			g.Expect(k8sClient.Get(env.Ctx, client.ObjectKey{Namespace: ns, Name: testBlueprintsRepo}, repo)).To(Succeed())
			g.Expect(repo.Status.ObservedGeneration).To(Equal(repo.Generation))
		}).WithTimeout(defaultTimeout).WithPolling(defaultInterval).Should(Succeed())
		after := meta.FindStatusCondition(repo.Status.Conditions, configapi.RepositoryPackageRevisionSyncComplete)
		Expect(after).NotTo(BeNil())
		Expect(after.Status).To(Equal(before.Status))
		Expect(after.Reason).To(Equal(before.Reason))
		Expect(after.LastTransitionTime.Time).To(BeTemporally("==", before.LastTransitionTime.Time))

		By("removing the quota and triggering a full sync")
		Expect(k8sClient.Delete(env.Ctx, quota)).To(Succeed())
		Eventually(func(g Gomega) {
			repo := &configapi.Repository{}
			g.Expect(k8sClient.Get(env.Ctx, client.ObjectKey{Namespace: ns, Name: testBlueprintsRepo}, repo)).To(Succeed())
			now := metav1.Now()
			if repo.Spec.Sync == nil {
				repo.Spec.Sync = &configapi.RepositorySync{}
			}
			repo.Spec.Sync.RunOnceAt = &now
			g.Expect(k8sClient.Update(env.Ctx, repo)).To(Succeed())
		}).WithTimeout(defaultTimeout).WithPolling(defaultInterval).Should(Succeed())

		By("verifying the condition clears once every PackageRevision is synced")
		Eventually(func(g Gomega) {
			var all porchv1alpha2.PackageRevisionList
			g.Expect(k8sClient.List(env.Ctx, &all, client.InNamespace(ns))).To(Succeed())
			g.Expect(len(all.Items)).To(BeNumerically(">", quotaLimit))

			repo := &configapi.Repository{}
			g.Expect(k8sClient.Get(env.Ctx, client.ObjectKey{Namespace: ns, Name: testBlueprintsRepo}, repo)).To(Succeed())
			cond := meta.FindStatusCondition(repo.Status.Conditions, configapi.RepositoryPackageRevisionSyncComplete)
			g.Expect(cond).NotTo(BeNil())
			g.Expect(cond.Status).To(Equal(metav1.ConditionTrue))
			g.Expect(cond.Reason).To(Equal(configapi.ReasonSyncComplete))
			g.Expect(cond.Message).To(Equal(fmt.Sprintf("%d of %d PackageRevisions synced", len(all.Items), len(all.Items))))
		}).WithTimeout(defaultTimeout).WithPolling(defaultInterval).Should(Succeed())
	})

	It("should set latest-revision label correctly on discovered packages", func() {
		By("verifying the shared test-blueprints repo has discovered packages")
		var allPRs porchv1alpha2.PackageRevisionList
		Expect(k8sClient.List(env.Ctx, &allPRs,
			client.InNamespace(env.Namespace),
			client.MatchingLabels{"porch.kpt.dev/repository": testBlueprintsRepo},
		)).To(Succeed())
		Expect(allPRs.Items).NotTo(BeEmpty())

		By("verifying basens/v4 is the latest (highest revision)")
		// test-blueprints has basens v1-v4 tagged; v4 should be latest.
		Eventually(func(g Gomega) {
			pr := &porchv1alpha2.PackageRevision{}
			g.Expect(k8sClient.Get(env.Ctx, client.ObjectKey{
				Namespace: env.Namespace,
				Name:      crdName(testBlueprintsRepo, "basens", "v4"),
			}, pr)).To(Succeed())
			g.Expect(pr.Labels).To(HaveKeyWithValue(
				porchv1alpha2.LatestPackageRevisionKey, porchv1alpha2.LatestPackageRevisionValue,
			))
		}).WithTimeout(defaultTimeout).WithPolling(defaultInterval).Should(Succeed())

		By("verifying basens/v1 is not latest")
		Eventually(func(g Gomega) {
			pr := &porchv1alpha2.PackageRevision{}
			g.Expect(k8sClient.Get(env.Ctx, client.ObjectKey{
				Namespace: env.Namespace,
				Name:      crdName(testBlueprintsRepo, "basens", "v1"),
			}, pr)).To(Succeed())
			g.Expect(pr.Labels).To(HaveKeyWithValue(
				porchv1alpha2.LatestPackageRevisionKey, "false",
			))
		}).WithTimeout(defaultTimeout).WithPolling(defaultInterval).Should(Succeed())

		By("verifying basens/main has latest-revision=false")
		Eventually(func(g Gomega) {
			pr := &porchv1alpha2.PackageRevision{}
			g.Expect(k8sClient.Get(env.Ctx, client.ObjectKey{
				Namespace: env.Namespace,
				Name:      crdName(testBlueprintsRepo, "basens", "main"),
			}, pr)).To(Succeed())
			// main branch has latest=false (consistent with v1alpha1 behavior)
			g.Expect(pr.Labels).To(HaveKeyWithValue(
				porchv1alpha2.LatestPackageRevisionKey, "false",
			))
		}).WithTimeout(defaultTimeout).WithPolling(defaultInterval).Should(Succeed())

		By("verifying label selector returns exactly one latest per package")
		var latestPRs porchv1alpha2.PackageRevisionList
		Expect(k8sClient.List(env.Ctx, &latestPRs,
			client.InNamespace(env.Namespace),
			client.MatchingLabels{
				"porch.kpt.dev/repository":             testBlueprintsRepo,
				porchv1alpha2.LatestPackageRevisionKey: porchv1alpha2.LatestPackageRevisionValue,
			},
		)).To(Succeed())
		// Each package in test-blueprints should have exactly one latest.
		// Verify no duplicates per package.
		latestByPkg := map[string]string{}
		for _, pr := range latestPRs.Items {
			pkg := pr.Spec.PackageName
			Expect(latestByPkg).NotTo(HaveKey(pkg), "duplicate latest for package %s", pkg)
			latestByPkg[pkg] = pr.Name
		}
		Expect(latestByPkg).NotTo(BeEmpty())
	})

	// A secretRef change does not evict the cached handle, so the handle must switch to
	// the new Secret itself. Deleting the old Secret proves a later sync uses the new one.
	It("should use a rotated secretRef on the cached repository handle", func() {
		const repoName = "secret-rotate"
		oldSecret := repoName + "-auth"
		newSecret := repoName + "-auth-rotated"

		By("registering a v1alpha2 repository with the original secret")
		createGiteaRepo(repoName)
		DeferCleanup(deleteGiteaRepo, repoName)
		DeferCleanup(cleanupRepo, env.Ctx, env.Namespace, repoName)
		registerV1Alpha2Repo(env.Ctx, env.Namespace, repoName)

		By("creating a second secret with the same credentials")
		Expect(k8sClient.Create(env.Ctx, &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: newSecret, Namespace: env.Namespace},
			Immutable:  new(true),
			Data:       map[string][]byte{"username": []byte(giteaUser), "password": []byte(giteaPassword)},
			Type:       corev1.SecretTypeBasicAuth,
		})).To(Succeed())
		DeferCleanup(func() {
			_ = k8sClient.Delete(env.Ctx, &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: newSecret, Namespace: env.Namespace}})
		})

		By("switching spec.git.secretRef to the new secret")
		repo := &configapi.Repository{}
		Expect(k8sClient.Get(env.Ctx, client.ObjectKey{Namespace: env.Namespace, Name: repoName}, repo)).To(Succeed())
		patch := client.MergeFrom(repo.DeepCopy())
		repo.Spec.Git.SecretRef.Name = newSecret
		Expect(k8sClient.Patch(env.Ctx, repo, patch)).To(Succeed())
		waitForRepoReady(env.Ctx, env.Namespace, repoName)

		By("deleting the original secret")
		Expect(k8sClient.Delete(env.Ctx, &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: oldSecret, Namespace: env.Namespace}})).To(Succeed())

		By("advancing the remote and forcing a full sync")
		newHash := commitFileToGiteaRepo(repoName, "main", "secret-rotation.txt", "rotated\n")
		triggerRepoSync(env.Ctx, env.Namespace, repoName)

		By("verifying the sync fetched with the new secret")
		Expect(repoGitCommitHash(env.Ctx, env.Namespace, repoName)).To(Equal(newHash),
			"the handle must fetch with the rotated secret; the original secret no longer exists")
	})
})
