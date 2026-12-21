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
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"os"
	"strings"
	"time"

	porchv1alpha1 "github.com/kptdev/porch/api/porch/v1alpha1"
	porchv1alpha2 "github.com/kptdev/porch/api/porch/v1alpha2"
	configapi "github.com/kptdev/porch/api/porchconfig/v1alpha1"
	"github.com/kptdev/porch/config/loader"
	configtypes "github.com/kptdev/porch/config/types"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/onsi/gomega/types"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const (
	giteaUser     = "porch"
	giteaPassword = "secret"

	defaultGiteaLBIP = "172.18.255.200"
	giteaClusterHost = "gitea.gitea.svc.cluster.local:3000"

	defaultTimeout  = 120 * time.Second
	defaultInterval = 50 * time.Millisecond
)

// getGiteaLBIP returns the Gitea LoadBalancer IP, preferring the GITEA_LB_IP env var.
// If not set, it polls the gitea-lb Service until the LoadBalancer IP is allocated
// (with a timeout). Falls back to the hardcoded default only if discovery times out.
func getGiteaLBIP() string {
	if ip := os.Getenv("GITEA_LB_IP"); ip != "" {
		return ip
	}

	// Poll the service for up to 30 seconds waiting for MetalLB to assign an IP
	if k8sClient != nil {
		deadline := time.Now().Add(30 * time.Second)
		for time.Now().Before(deadline) {
			svc := &corev1.Service{}
			err := k8sClient.Get(context.Background(), client.ObjectKey{
				Namespace: "gitea",
				Name:      "gitea-lb",
			}, svc)
			if err == nil && len(svc.Status.LoadBalancer.Ingress) > 0 {
				if ip := svc.Status.LoadBalancer.Ingress[0].IP; ip != "" {
					return ip
				}
			}
			time.Sleep(1 * time.Second)
		}
	}

	return defaultGiteaLBIP
}

func giteaLBHost() string {
	return getGiteaLBIP() + ":3000"
}

func giteaBaseURL() string {
	if allInCluster {
		return "http://" + giteaClusterHost
	}
	return "http://" + giteaLBHost()
}

func giteaRepoURL(name string) string {
	return giteaBaseURL() + "/porch/" + name + ".git"
}

func giteaAPIBaseURL() string {
	// API calls from the test runner always go via LoadBalancer IP
	// because the test runner runs outside the cluster.
	return "http://" + giteaLBHost()
}

// --- Gitea helpers ---

func createGiteaRepo(name string) {
	url := fmt.Sprintf("%s/api/v1/user/repos", giteaAPIBaseURL())
	body := fmt.Sprintf(`{"name":"%s","auto_init":true}`, name)
	req, err := http.NewRequest("POST", url, strings.NewReader(body))
	Expect(err).NotTo(HaveOccurred())
	req.SetBasicAuth(giteaUser, giteaPassword)
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	Expect(err).NotTo(HaveOccurred())
	defer resp.Body.Close()
	Expect(resp.StatusCode).To(SatisfyAny(Equal(201), Equal(409))) // created or already exists
}

func deleteGiteaRepo(name string) {
	url := fmt.Sprintf("%s/api/v1/repos/porch/%s", giteaAPIBaseURL(), name)
	req, err := http.NewRequest("DELETE", url, nil)
	if err != nil {
		return
	}
	req.SetBasicAuth(giteaUser, giteaPassword)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return
	}
	resp.Body.Close()
}

func recreateGiteaRepo(name string) {
	deleteGiteaRepo(name)
	createGiteaRepo(name)
}

// forkGiteaRepo forks an existing gitea repo into a new repo with the given name.
// The fork includes all branches and tags from the source.
func forkGiteaRepo(source, name string) {
	url := fmt.Sprintf("%s/api/v1/repos/porch/%s/forks", giteaAPIBaseURL(), source)
	body := fmt.Sprintf(`{"name":"%s"}`, name)
	req, err := http.NewRequest("POST", url, strings.NewReader(body))
	Expect(err).NotTo(HaveOccurred())
	req.SetBasicAuth(giteaUser, giteaPassword)
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	Expect(err).NotTo(HaveOccurred())
	defer resp.Body.Close()
	Expect(resp.StatusCode).To(SatisfyAny(Equal(202), Equal(409))) // accepted or already exists
}

func createGiteaAPIToken(name string) (string, error) {
	// Delete existing token first (idempotent)
	deleteGiteaAPIToken(name)

	url := fmt.Sprintf("%s/api/v1/users/porch/tokens", giteaAPIBaseURL())
	body := fmt.Sprintf(`{"name":"%s","scopes":["read:repository"]}`, name)
	req, err := http.NewRequest("POST", url, strings.NewReader(body))
	if err != nil {
		return "", err
	}
	req.SetBasicAuth(giteaUser, giteaPassword)
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 201 {
		return "", fmt.Errorf("failed to create gitea token: %d", resp.StatusCode)
	}
	var result map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		return "", err
	}
	token, ok := result["sha1"].(string)
	if !ok {
		return "", fmt.Errorf("no sha1 in token response")
	}
	return token, nil
}

func deleteGiteaAPIToken(name string) {
	url := fmt.Sprintf("%s/api/v1/users/porch/tokens/%s", giteaAPIBaseURL(), name)
	req, err := http.NewRequest("DELETE", url, nil)
	if err != nil {
		return
	}
	req.SetBasicAuth(giteaUser, giteaPassword)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return
	}
	resp.Body.Close()
}

// --- Repository helpers ---

func registerV1Alpha2Repo(ctx context.Context, namespace, repoName string, opts ...repoOption) {
	secretName := repoName + "-auth"

	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      secretName,
			Namespace: namespace,
		},
		Immutable: new(true),
		Data: map[string][]byte{
			"username": []byte(giteaUser),
			"password": []byte(giteaPassword),
		},
		Type: corev1.SecretTypeBasicAuth,
	}
	Expect(k8sClient.Create(ctx, secret)).To(Succeed())

	repo := &configapi.Repository{
		ObjectMeta: metav1.ObjectMeta{
			Name:      repoName,
			Namespace: namespace,
			Annotations: map[string]string{
				"porch.kpt.dev/v1alpha2-migration": "true",
			},
		},
		Spec: configapi.RepositorySpec{
			Type: configapi.RepositoryTypeGit,
			Git: &configapi.GitRepository{
				Repo:   giteaRepoURL(repoName),
				Branch: "main",
				SecretRef: configapi.SecretRef{
					Name: secretName,
				},
			},
		},
	}
	for _, opt := range opts {
		opt(repo)
	}
	Expect(k8sClient.Create(ctx, repo)).To(Succeed())

	waitForRepoReady(ctx, namespace, repoName)
}

type repoOption func(*configapi.Repository)

func withDeployment() repoOption {
	return func(repo *configapi.Repository) {
		repo.Spec.Deployment = true
	}
}

// withRepoURL overrides the git URL the Repository is registered against. Useful
// when the Repository CR name differs from the backing gitea repo name (e.g.
// rehoming tests that point one CR at several different gitea repos).
func withRepoURL(repoURL string) repoOption {
	return func(repo *configapi.Repository) {
		repo.Spec.Git.Repo = repoURL
	}
}

func waitForRepoReady(ctx context.Context, namespace, name string) {
	repo := &configapi.Repository{}
	Eventually(func(g Gomega) {
		g.Expect(k8sClient.Get(ctx, client.ObjectKey{Namespace: namespace, Name: name}, repo)).To(Succeed())
		// Require the status to reflect the current generation. Otherwise a
		// stale Ready=True left over from a previous generation (e.g. right
		// after a spec change such as a rehome, before the re-sync completes)
		// would satisfy the condition check without the new spec having been
		// synced.
		g.Expect(repo.Status.ObservedGeneration).To(Equal(repo.Generation),
			"status.observedGeneration must catch up to metadata.generation before Ready is trusted")
		g.Expect(repo.Status.Conditions).To(ContainElement(SatisfyAll(
			HaveField("Type", Equal(configapi.RepositoryReady)),
			HaveField("Status", Equal(metav1.ConditionTrue)),
		)))
	}).WithTimeout(defaultTimeout).WithPolling(defaultInterval).Should(Succeed())
}

// triggerRepoSync requests a one-time full sync via spec.sync.runOnceAt and waits
// for the Repository controller to complete it. The controller only reacts to
// generation changes and to spec.sync.runOnceAt (not annotations), so setting the
// spec field is the only way to force a sync.
func triggerRepoSync(ctx context.Context, namespace, name string) {
	var runOnceAt metav1.Time
	Eventually(func(g Gomega) {
		repo := &configapi.Repository{}
		g.Expect(k8sClient.Get(ctx, client.ObjectKey{Namespace: namespace, Name: name}, repo)).To(Succeed())

		// metav1.Time serialises at second precision. Ensure the value differs
		// from the last observed one, otherwise the controller sees no new request.
		runOnceAt = metav1.NewTime(time.Now().Truncate(time.Second))
		if observed := repo.Status.ObservedRunOnceAt; observed != nil && !runOnceAt.After(observed.Time) {
			runOnceAt = metav1.NewTime(observed.Add(time.Second))
		}
		if repo.Spec.Sync == nil {
			repo.Spec.Sync = &configapi.RepositorySync{}
		}
		repo.Spec.Sync.RunOnceAt = &runOnceAt
		g.Expect(k8sClient.Update(ctx, repo)).To(Succeed())
	}).WithTimeout(defaultTimeout).WithPolling(defaultInterval).Should(Succeed())

	// A completed full sync records LastFullSyncTime after runOnceAt, and the
	// controller advances ObservedGeneration once it has handled the spec change.
	repo := &configapi.Repository{}
	Eventually(func(g Gomega) {
		g.Expect(k8sClient.Get(ctx, client.ObjectKey{Namespace: namespace, Name: name}, repo)).To(Succeed())
		g.Expect(repo.Status.LastFullSyncTime).NotTo(BeNil(), "no full sync recorded yet")
		g.Expect(repo.Status.LastFullSyncTime.Time.Before(runOnceAt.Time)).To(BeFalse(),
			"full sync requested via runOnceAt has not completed")
		g.Expect(repo.Status.ObservedRunOnceAt).NotTo(BeNil())
		g.Expect(repo.Status.ObservedRunOnceAt.Time.Before(runOnceAt.Time)).To(BeFalse(),
			"controller has not observed the requested runOnceAt")
	}).WithTimeout(defaultTimeout).WithPolling(defaultInterval).Should(Succeed())
}

func cleanupRepo(ctx context.Context, namespace, repoName string) {
	k8sClient.Delete(ctx, &configapi.Repository{ObjectMeta: metav1.ObjectMeta{Name: repoName, Namespace: namespace}})
	k8sClient.Delete(ctx, &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: repoName + "-auth", Namespace: namespace}})
}

// waitForRepoError waits until the repository settles into an error state, i.e.
// the Ready condition is False with Reason=Error (and, if msgSubstring is
// non-empty, a message containing it). The repository passes through a transient
// Reconciling (Ready=False, Reason=Reconciling) state during sync, so this waits
// for the Reason to settle on Error rather than reacting to the first False
// condition.
func waitForRepoError(ctx context.Context, namespace, name, msgSubstring string) {
	repo := &configapi.Repository{}
	Eventually(func(g Gomega) {
		g.Expect(k8sClient.Get(ctx, client.ObjectKey{Namespace: namespace, Name: name}, repo)).To(Succeed())
		matchers := []types.GomegaMatcher{
			HaveField("Type", Equal(configapi.RepositoryReady)),
			HaveField("Status", Equal(metav1.ConditionFalse)),
			HaveField("Reason", Equal(configapi.ReasonError)),
		}
		if msgSubstring != "" {
			matchers = append(matchers, HaveField("Message", ContainSubstring(msgSubstring)))
		}
		g.Expect(repo.Status.Conditions).To(ContainElement(SatisfyAll(matchers...)))
	}).WithTimeout(defaultTimeout).WithPolling(defaultInterval).Should(Succeed())
}

// rehomeRepo points an existing Repository at a new git URL by mutating
// spec.git.repo. This bumps the generation, which the controller detects as a
// spec change and responds to with a full sync. The update is accepted at the
// API level unconditionally; validation (commit-hash match) happens during that
// sync. A MergePatch is used to avoid conflicts with concurrent status writes.
func rehomeRepo(ctx context.Context, namespace, name, newRepoURL string) {
	repo := &configapi.Repository{}
	Expect(k8sClient.Get(ctx, client.ObjectKey{Namespace: namespace, Name: name}, repo)).To(Succeed())
	patch := client.MergeFrom(repo.DeepCopy())
	repo.Spec.Git.Repo = newRepoURL
	Expect(k8sClient.Patch(ctx, repo, patch)).To(Succeed())
}

// repoGitCommitHash returns the Repository's currently recorded Status.GitCommitHash.
func repoGitCommitHash(ctx context.Context, namespace, name string) string {
	repo := &configapi.Repository{}
	Expect(k8sClient.Get(ctx, client.ObjectKey{Namespace: namespace, Name: name}, repo)).To(Succeed())
	return repo.Status.GitCommitHash
}

// repoGitURL returns the Repository's currently configured spec.git.repo.
func repoGitURL(ctx context.Context, namespace, name string) string {
	repo := &configapi.Repository{}
	Expect(k8sClient.Get(ctx, client.ObjectKey{Namespace: namespace, Name: name}, repo)).To(Succeed())
	return repo.Spec.Git.Repo
}

// --- PackageRevision helpers ---

func crdName(repo, pkg, ws string) string {
	return fmt.Sprintf("%s.%s.%s", repo, pkg, ws)
}

func newPackageRevision(namespace, repo, pkg, ws string, opts ...prOption) *porchv1alpha2.PackageRevision {
	pr := &porchv1alpha2.PackageRevision{
		ObjectMeta: metav1.ObjectMeta{
			Name:      crdName(repo, pkg, ws),
			Namespace: namespace,
		},
		Spec: porchv1alpha2.PackageRevisionSpec{
			PackageName:    pkg,
			RepositoryName: repo,
			WorkspaceName:  ws,
			Lifecycle:      porchv1alpha2.PackageRevisionLifecycleDraft,
		},
	}
	for _, opt := range opts {
		opt(pr)
	}
	return pr
}

type prOption func(*porchv1alpha2.PackageRevision)

func withInit(description string) prOption {
	return func(pr *porchv1alpha2.PackageRevision) {
		pr.Spec.Source = &porchv1alpha2.PackageSource{
			Init: &porchv1alpha2.PackageInitSpec{
				Description: description,
			},
		}
	}
}

func withInitFull(description string, keywords []string, site string) prOption {
	return func(pr *porchv1alpha2.PackageRevision) {
		pr.Spec.Source = &porchv1alpha2.PackageSource{
			Init: &porchv1alpha2.PackageInitSpec{
				Description: description,
				Keywords:    keywords,
				Site:        site,
			},
		}
	}
}

func withCloneFromRef(upstreamCRDName string) prOption {
	return func(pr *porchv1alpha2.PackageRevision) {
		pr.Spec.Source = &porchv1alpha2.PackageSource{
			CloneFrom: &porchv1alpha2.UpstreamPackage{
				UpstreamRef: &porchv1alpha2.PackageRevisionRef{
					Name: upstreamCRDName,
				},
			},
		}
	}
}

func withCopyFrom(sourceCRDName string) prOption {
	return func(pr *porchv1alpha2.PackageRevision) {
		pr.Spec.Source = &porchv1alpha2.PackageSource{
			CopyFrom: &porchv1alpha2.PackageRevisionRef{
				Name: sourceCRDName,
			},
		}
	}
}

func withUpgrade(oldUpstream, newUpstream, currentPkg string) prOption {
	return func(pr *porchv1alpha2.PackageRevision) {
		pr.Spec.Source = &porchv1alpha2.PackageSource{
			Upgrade: &porchv1alpha2.PackageUpgradeSpec{
				OldUpstream:    porchv1alpha2.PackageRevisionRef{Name: oldUpstream},
				NewUpstream:    porchv1alpha2.PackageRevisionRef{Name: newUpstream},
				CurrentPackage: porchv1alpha2.PackageRevisionRef{Name: currentPkg},
			},
		}
	}
}

func withUpgradeStrategy(oldUpstream, newUpstream, currentPkg string, strategy porchv1alpha2.PackageMergeStrategy) prOption {
	return func(pr *porchv1alpha2.PackageRevision) {
		pr.Spec.Source = &porchv1alpha2.PackageSource{
			Upgrade: &porchv1alpha2.PackageUpgradeSpec{
				OldUpstream:    porchv1alpha2.PackageRevisionRef{Name: oldUpstream},
				NewUpstream:    porchv1alpha2.PackageRevisionRef{Name: newUpstream},
				CurrentPackage: porchv1alpha2.PackageRevisionRef{Name: currentPkg},
				Strategy:       strategy,
			},
		}
	}
}

func withUpgradeSpec(upgrade porchv1alpha2.PackageUpgradeSpec) prOption {
	return func(pr *porchv1alpha2.PackageRevision) {
		pr.Spec.Source = &porchv1alpha2.PackageSource{Upgrade: &upgrade}
	}
}

// --- Wait helpers ---

func waitForReady(ctx context.Context, pr *porchv1alpha2.PackageRevision) {
	Eventually(func(g Gomega) {
		g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(pr), pr)).To(Succeed())
		// Ensure no render is in-flight (avoids race where a stale render
		// reconcile reverts the lifecycle after we patch it).
		g.Expect(pr.Status.RenderingPrrResourceVersion).To(BeEmpty(),
			"render still in-flight")
		// Wait for Ready condition which now guarantees resources are queryable
		// (verified during render before Ready is set).
		g.Expect(pr.Status.Conditions).To(ContainElement(
			SatisfyAll(
				HaveField("Type", Equal(porchv1alpha2.ConditionReady)),
				HaveField("Status", Equal(metav1.ConditionTrue)),
				HaveField("ObservedGeneration", Equal(pr.Generation)),
			),
		))
	}).WithTimeout(defaultTimeout).WithPolling(defaultInterval).Should(Succeed())
}

func waitForReadyFalse(ctx context.Context, pr *porchv1alpha2.PackageRevision) {
	Eventually(func(g Gomega) {
		g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(pr), pr)).To(Succeed())
		g.Expect(pr.Status.Conditions).To(ContainElement(SatisfyAll(
			HaveField("Type", Equal(porchv1alpha2.ConditionReady)),
			HaveField("Status", Equal(metav1.ConditionFalse)),
		)))
	}).WithTimeout(defaultTimeout).WithPolling(defaultInterval).Should(Succeed())
}

func waitForReadyFalseWithMessageContaining(ctx context.Context, pr *porchv1alpha2.PackageRevision, messageSubstring string) {
	Eventually(func(g Gomega) {
		g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(pr), pr)).To(Succeed())
		g.Expect(pr.Status.Conditions).To(ContainElement(SatisfyAll(
			HaveField("Type", Equal(porchv1alpha2.ConditionReady)),
			HaveField("Status", Equal(metav1.ConditionFalse)),
			HaveField("Message", ContainSubstring(messageSubstring)),
		)))
	}).WithTimeout(defaultTimeout).WithPolling(defaultInterval).Should(Succeed())
}

func waitForRenderFailed(ctx context.Context, pr *porchv1alpha2.PackageRevision) {
	Eventually(func(g Gomega) {
		g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(pr), pr)).To(Succeed())
		renderReq := pr.Annotations[porchv1alpha2.AnnotationRenderRequest]
		observed := pr.Status.ObservedPrrResourceVersion
		if renderReq != "" && renderReq != observed {
			g.Expect(observed).To(Equal(renderReq), "render not yet processed")
		}
		g.Expect(pr.Status.Conditions).To(ContainElement(SatisfyAll(
			HaveField("Type", Equal(porchv1alpha2.ConditionRendered)),
			HaveField("Status", Equal(metav1.ConditionFalse)),
		)))
	}).WithTimeout(defaultTimeout).WithPolling(defaultInterval).Should(Succeed())
}

func waitForRendered(ctx context.Context, pr *porchv1alpha2.PackageRevision) {
	// Wait for the controller to render and set Rendered=True.
	// Two render triggers exist:
	//   1. annotation trigger: render-request annotation set by PRR handler on push
	//   2. source trigger: CreationSource set on clone/init (no annotation)
	// For (1), we also verify observedPrrResourceVersion matches the annotation
	// to avoid passing on a stale Rendered=True from a prior render.
	//
	// We also require the Rendered condition's ObservedGeneration to be at least
	// the PR's current generation. This prevents spurious passes when a stale
	// Rendered=True from a prior render cycle is still present while a new
	// metadata-sync-triggered render hasn't started yet.

	// Capture the minimum generation we need the render to have observed.
	// The caller should have already updated the PR (bumping generation) before calling this.
	Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(pr), pr)).To(Succeed())
	minGeneration := pr.Generation

	Eventually(func(g Gomega) {
		g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(pr), pr)).To(Succeed())
		renderReq := pr.Annotations[porchv1alpha2.AnnotationRenderRequest]
		if renderReq != "" {
			g.Expect(pr.Status.ObservedPrrResourceVersion).To(Equal(renderReq), "render not yet processed")
		}
		g.Expect(pr.Status.Conditions).To(ContainElement(SatisfyAll(
			HaveField("Type", Equal(porchv1alpha2.ConditionRendered)),
			HaveField("Status", Equal(metav1.ConditionTrue)),
			HaveField("ObservedGeneration", BeNumerically(">=", minGeneration)),
		)))
	}).WithTimeout(defaultTimeout).WithPolling(defaultInterval).Should(Succeed())
}

// waitForMetadataRenderSettled waits until spec.packageMetadata has queued a
// render-request and that render has been observed. waitForRendered can return
// after the init render (annotation still empty); proposing then wedges on
// "render not yet observed" because render is Draft-only.
func waitForMetadataRenderSettled(ctx context.Context, pr *porchv1alpha2.PackageRevision) {
	Eventually(func(g Gomega) {
		g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(pr), pr)).To(Succeed())
		g.Expect(pr.Spec.Lifecycle).To(Equal(porchv1alpha2.PackageRevisionLifecycleDraft),
			"must still be Draft so the metadata render can run")
		renderReq := pr.Annotations[porchv1alpha2.AnnotationRenderRequest]
		g.Expect(renderReq).NotTo(BeEmpty(), "metadata sync should set render-request")
		g.Expect(pr.Status.ObservedPrrResourceVersion).To(Equal(renderReq),
			"metadata render not yet observed (observed=%q requested=%q)",
			pr.Status.ObservedPrrResourceVersion, renderReq)
		g.Expect(pr.Status.RenderingPrrResourceVersion).To(BeEmpty(), "render still in-flight")
		g.Expect(pr.Status.Conditions).To(ContainElement(SatisfyAll(
			HaveField("Type", Equal(porchv1alpha2.ConditionRendered)),
			HaveField("Status", Equal(metav1.ConditionTrue)),
		)))
	}).WithTimeout(defaultTimeout).WithPolling(defaultInterval).Should(Succeed())
}

func waitForPublished(ctx context.Context, pr *porchv1alpha2.PackageRevision) {
	Eventually(func(g Gomega) {
		g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(pr), pr)).To(Succeed())
		g.Expect(pr.Spec.Lifecycle).To(
			Equal(porchv1alpha2.PackageRevisionLifecyclePublished),
			"spec.lifecycle (status.revision=%d, Ready=%v)", pr.Status.Revision, readyConditionStatus(pr))
		g.Expect(pr.Status.Revision).NotTo(Equal(0), "status.revision with spec.lifecycle=%s", pr.Spec.Lifecycle)
	}).WithTimeout(defaultTimeout).WithPolling(defaultInterval).Should(Succeed())
}

func readyConditionStatus(pr *porchv1alpha2.PackageRevision) string {
	for _, c := range pr.Status.Conditions {
		if c.Type == porchv1alpha2.ConditionReady {
			return fmt.Sprintf("%s:%s reason=%s msg=%s", c.Type, c.Status, c.Reason, c.Message)
		}
	}
	return "missing"
}

func waitForDiscovery(ctx context.Context, namespace, name string) {
	pr := &porchv1alpha2.PackageRevision{}
	Eventually(func(g Gomega) {
		g.Expect(k8sClient.Get(ctx, client.ObjectKey{Namespace: namespace, Name: name}, pr)).To(Succeed())
		g.Expect(pr.Spec.Lifecycle).To(Equal(porchv1alpha2.PackageRevisionLifecyclePublished))
	}).WithTimeout(defaultTimeout).WithPolling(defaultInterval).Should(Succeed())
}

func waitForDeleted(ctx context.Context, pr *porchv1alpha2.PackageRevision) {
	Eventually(func(g Gomega) {
		g.Expect(func() metav1.StatusReason {
			err := k8sClient.Get(ctx, client.ObjectKeyFromObject(pr), pr)
			if err == nil {
				return ""
			}
			return apierrors.ReasonForError(err)
		}()).To(Equal(metav1.StatusReasonNotFound))
	}).WithTimeout(defaultTimeout).WithPolling(defaultInterval).Should(Succeed())
}

// --- Lifecycle helpers ---

func patchLifecycle(ctx context.Context, pr *porchv1alpha2.PackageRevision, lifecycle porchv1alpha2.PackageRevisionLifecycle) {
	Eventually(func(g Gomega) {
		g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(pr), pr)).To(Succeed())
		pr.Spec.Lifecycle = lifecycle
		g.Expect(k8sClient.Update(ctx, pr)).To(Succeed())
	}).WithTimeout(defaultTimeout).WithPolling(defaultInterval).Should(Succeed())
}

func publishPackage(ctx context.Context, pr *porchv1alpha2.PackageRevision) {
	patchLifecycle(ctx, pr, porchv1alpha2.PackageRevisionLifecycleProposed)
	waitForReady(ctx, pr)
	patchLifecycle(ctx, pr, porchv1alpha2.PackageRevisionLifecyclePublished)
	waitForPublished(ctx, pr)
}

func deletePackage(ctx context.Context, pr *porchv1alpha2.PackageRevision) {
	Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(pr), pr)).To(Succeed())
	if pr.Spec.Lifecycle == porchv1alpha2.PackageRevisionLifecyclePublished {
		patchLifecycle(ctx, pr, porchv1alpha2.PackageRevisionLifecycleDeletionProposed)
	}
	Expect(k8sClient.Delete(ctx, pr)).To(Succeed())
	// Wait for the object to be fully gone so the webhook's upstream-reference check
	// does not see it as a referencing package when a dependency is deleted next.
	Eventually(func() bool {
		err := k8sClient.Get(ctx, client.ObjectKeyFromObject(pr), pr)
		return apierrors.IsNotFound(err)
	}).WithTimeout(defaultTimeout).WithPolling(defaultInterval).Should(BeTrue())
}

// --- Test environment helpers ---

// testEnv holds shared state available to all tests.
type testEnv struct {
	Ctx       context.Context
	Namespace string
	RepoName  string
}

// sharedEnv returns the shared test environment set up in BeforeSuite.
func sharedEnv() *testEnv {
	return &testEnv{Ctx: sharedCtx, Namespace: sharedNamespace, RepoName: porchTestRepo}
}

// --- PRR (PackageRevisionResources) helpers ---

func getPRRResources(ctx context.Context, namespace, name string) map[string]string {
	prr := &porchv1alpha1.PackageRevisionResources{}
	Expect(k8sClient.Get(ctx, client.ObjectKey{Namespace: namespace, Name: name}, prr)).To(Succeed())
	return prr.Spec.Resources
}

func updatePRRResources(ctx context.Context, namespace, name string, resources map[string]string) {
	Eventually(func(g Gomega) {
		prr := &porchv1alpha1.PackageRevisionResources{}
		g.Expect(k8sClient.Get(ctx, client.ObjectKey{Namespace: namespace, Name: name}, prr)).To(Succeed())
		if prr.Spec.Resources == nil {
			prr.Spec.Resources = make(map[string]string)
		}
		maps.Copy(prr.Spec.Resources, resources)
		g.Expect(k8sClient.Update(ctx, prr)).To(Succeed())
	}).WithTimeout(defaultTimeout).WithPolling(defaultInterval).Should(Succeed())
}

// replacePRRResources replaces the full resource map (deletions included).
func replacePRRResources(ctx context.Context, namespace, name string, resources map[string]string) {
	Eventually(func(g Gomega) {
		prr := &porchv1alpha1.PackageRevisionResources{}
		g.Expect(k8sClient.Get(ctx, client.ObjectKey{Namespace: namespace, Name: name}, prr)).To(Succeed())
		prr.Spec.Resources = resources
		g.Expect(k8sClient.Update(ctx, prr)).To(Succeed())
	}).WithTimeout(defaultTimeout).WithPolling(defaultInterval).Should(Succeed())
}

// --- Gitea ref helpers ---

// giteaRef is the minimal struct for gitea tag/branch API responses.
type giteaRef struct {
	Name string `json:"name"`
}

// giteaBranchHeadSHA returns the HEAD commit SHA of the named branch in the given
// gitea repo. Used by rehoming tests to compare a repo's HEAD against a
// Repository's recorded Status.GitCommitHash.
func giteaBranchHeadSHA(repoName, branchName string) string {
	url := fmt.Sprintf("%s/api/v1/repos/porch/%s/branches/%s", giteaAPIBaseURL(), repoName, branchName)
	req, err := http.NewRequest("GET", url, nil)
	Expect(err).NotTo(HaveOccurred())
	req.SetBasicAuth(giteaUser, giteaPassword)
	resp, err := http.DefaultClient.Do(req)
	Expect(err).NotTo(HaveOccurred())
	defer resp.Body.Close()
	Expect(resp.StatusCode).To(Equal(200), "getting branch %q of repo %q", branchName, repoName)

	var info struct {
		Commit struct {
			ID string `json:"id"`
		} `json:"commit"`
	}
	Expect(json.NewDecoder(resp.Body).Decode(&info)).To(Succeed())
	return info.Commit.ID
}

func listGiteaTags(repoName string) []string {
	return listGiteaRefs(repoName, "tags")
}

func listGiteaBranches(repoName string) []string {
	return listGiteaRefs(repoName, "branches")
}

func listGiteaRefs(repoName, refType string) []string {
	url := fmt.Sprintf("%s/api/v1/repos/porch/%s/%s", giteaAPIBaseURL(), repoName, refType)
	req, err := http.NewRequest("GET", url, nil)
	Expect(err).NotTo(HaveOccurred())
	req.SetBasicAuth(giteaUser, giteaPassword)
	resp, err := http.DefaultClient.Do(req)
	Expect(err).NotTo(HaveOccurred())
	defer resp.Body.Close()
	if resp.StatusCode == 404 {
		return nil
	}
	Expect(resp.StatusCode).To(Equal(200))
	var refs []giteaRef
	Expect(json.NewDecoder(resp.Body).Decode(&refs)).To(Succeed())
	names := make([]string, len(refs))
	for i, r := range refs {
		names[i] = r.Name
	}
	return names
}

// controllersPushDraftsToGit reports the porch-controllers push-drafts-to-git setting.
// It is read from the porch-config ConfigMap, the same file the controllers load at startup.
// ok is false when the setting cannot be determined, for example when the controllers do
// not run in-cluster.
func controllersPushDraftsToGit(ctx context.Context) (enabled, ok bool) {
	cm := &corev1.ConfigMap{}
	if err := k8sClient.Get(ctx, client.ObjectKey{Namespace: "porch-system", Name: "porch-config"}, cm); err != nil {
		return false, false
	}
	section, err := loader.Section([]byte(cm.Data["porch.yaml"]), "controllers", "repository")
	if err != nil {
		return false, false
	}
	var repo configtypes.RepositoryController
	if err := loader.Load(&repo, section, nil); err != nil {
		return false, false
	}
	return repo.PushDraftsToGit, true
}

// branchExistsWithin polls gitea for a branch containing substr, returning true
// if found within the timeout. Used to probe whether push-drafts-to-git is enabled.
func branchExistsWithin(repoName, substr string, timeout time.Duration) bool {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		for _, b := range listGiteaBranches(repoName) {
			if strings.Contains(b, substr) {
				return true
			}
		}
		time.Sleep(500 * time.Millisecond)
	}
	return false
}

// --- v1alpha1 helpers (for cross-version and migration tests) ---

type v1alpha1Published struct {
	name        string
	packageName string
	gitRef      string
}

func createAndPublishV1Alpha1Package(ctx context.Context, namespace, repoName, pkgName, workspace string) v1alpha1Published {
	pr := &porchv1alpha1.PackageRevision{
		ObjectMeta: metav1.ObjectMeta{Namespace: namespace},
		Spec: porchv1alpha1.PackageRevisionSpec{
			PackageName:    pkgName,
			WorkspaceName:  workspace,
			RepositoryName: repoName,
			Tasks: []porchv1alpha1.Task{
				{Type: porchv1alpha1.TaskTypeInit, Init: &porchv1alpha1.PackageInitTaskSpec{Description: pkgName}},
			},
		},
	}
	Expect(k8sClient.Create(ctx, pr)).To(Succeed())

	pr.Spec.Lifecycle = porchv1alpha1.PackageRevisionLifecycleProposed
	Expect(k8sClient.Update(ctx, pr)).To(Succeed())
	pr.Spec.Lifecycle = porchv1alpha1.PackageRevisionLifecyclePublished
	Expect(k8sClient.SubResource("approval").Update(ctx, pr)).To(Succeed())

	Eventually(func(g Gomega) {
		g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(pr), pr)).To(Succeed())
		g.Expect(pr.Spec.Lifecycle).To(Equal(porchv1alpha1.PackageRevisionLifecyclePublished))
		g.Expect(pr.Spec.Revision).To(BeNumerically(">", 0))
	}).WithTimeout(defaultTimeout).Should(Succeed())

	return v1alpha1Published{
		name:        pr.Name,
		packageName: pkgName,
		gitRef:      pkgName + "/" + workspace,
	}
}

// removePackageRevisionFinalizers removes finalizers from all PackageRevisions in the given namespace.
// This unblocks namespace deletion. For Published packages, it first transitions them to DeletionProposed
// to satisfy webhook validation requirements. Skips packages from test-blueprints repo (demo packages).
func removePackageRevisionFinalizers(ctx context.Context, namespace string) {
	prList := &porchv1alpha2.PackageRevisionList{}
	if err := k8sClient.List(ctx, prList, client.InNamespace(namespace)); err != nil {
		// Log and continue; cleanup best-effort
		GinkgoWriter.Printf("warning: failed to list PackageRevisions for cleanup: %v\n", err)
		return
	}

	// First pass: transition Published non-demo packages to DeletionProposed
	for _, pr := range prList.Items {
		if pr.Spec.RepositoryName == testBlueprintsRepo {
			continue // Skip demo packages
		}
		if pr.Spec.Lifecycle == porchv1alpha2.PackageRevisionLifecyclePublished {
			// Use patch to avoid conflicts with controller
			patch := client.MergeFrom(pr.DeepCopy())
			pr.Spec.Lifecycle = porchv1alpha2.PackageRevisionLifecycleDeletionProposed
			if err := k8sClient.Patch(ctx, &pr, patch); err != nil {
				GinkgoWriter.Printf("warning: failed to transition %s/%s to DeletionProposed: %v\n", namespace, pr.Name, err)
			}
		}
	}

	// Second pass: remove finalizers from non-demo packages
	// Refetch to get latest state
	if err := k8sClient.List(ctx, prList, client.InNamespace(namespace)); err != nil {
		GinkgoWriter.Printf("warning: failed to list PackageRevisions for finalizer removal: %v\n", err)
		return
	}

	for _, pr := range prList.Items {
		if pr.Spec.RepositoryName == testBlueprintsRepo {
			continue // Skip demo packages
		}
		if len(pr.GetFinalizers()) > 0 {
			// Use patch to avoid conflicts with controller
			patch := client.MergeFrom(pr.DeepCopy())
			pr.SetFinalizers(nil)
			if err := k8sClient.Patch(ctx, &pr, patch); err != nil {
				GinkgoWriter.Printf("warning: failed to remove finalizers from %s/%s: %v\n", namespace, pr.Name, err)
			}
		}
	}

	// Third pass: force-delete demo packages by removing their finalizers
	// Demo packages are ephemeral fixtures; allow them to be cleaned up during namespace deletion
	if err := k8sClient.List(ctx, prList, client.InNamespace(namespace)); err != nil {
		GinkgoWriter.Printf("warning: failed to list PackageRevisions for demo cleanup: %v\n", err)
		return
	}

	for _, pr := range prList.Items {
		if pr.Spec.RepositoryName != testBlueprintsRepo {
			continue // Only process demo packages
		}
		if len(pr.GetFinalizers()) > 0 {
			patch := client.MergeFrom(pr.DeepCopy())
			pr.SetFinalizers(nil)
			if err := k8sClient.Patch(ctx, &pr, patch); err != nil {
				GinkgoWriter.Printf("warning: failed to remove finalizers from demo package %s/%s: %v\n", namespace, pr.Name, err)
			}
		}
	}
}

// commitFileToGiteaRepo creates (or updates) a file on the given branch of a
// gitea repo via the contents API, producing a new commit and advancing the
// branch HEAD. It returns the resulting commit SHA. Used by rehoming tests to
// advance a fork's history after a rehome and prove that the next sync reads
// the NEW remote (not a stale cached handle still pointed at the old URL).
func commitFileToGiteaRepo(repoName, branchName, filePath, content string) string {
	url := fmt.Sprintf("%s/api/v1/repos/porch/%s/contents/%s", giteaAPIBaseURL(), repoName, filePath)
	body := fmt.Sprintf(`{"branch":%q,"message":"e2e: advance %s","content":%q}`,
		branchName, filePath, base64.StdEncoding.EncodeToString([]byte(content)))
	req, err := http.NewRequest("POST", url, strings.NewReader(body))
	Expect(err).NotTo(HaveOccurred())
	req.SetBasicAuth(giteaUser, giteaPassword)
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	Expect(err).NotTo(HaveOccurred())
	defer resp.Body.Close()
	Expect(resp.StatusCode).To(Equal(201), "creating file %q on branch %q of repo %q", filePath, branchName, repoName)

	var info struct {
		Commit struct {
			SHA string `json:"sha"`
		} `json:"commit"`
	}
	Expect(json.NewDecoder(resp.Body).Decode(&info)).To(Succeed())
	return info.Commit.SHA
}
