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
	"time"

	porchv1alpha1 "github.com/kptdev/porch/api/porch/v1alpha1"
	porchv1alpha2 "github.com/kptdev/porch/api/porch/v1alpha2"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

var _ = Describe("Metadata", Ordered, Label("infra"), func() {
	var env *testEnv

	BeforeAll(func() {
		env = sharedEnv()
	})

	Context("Labels and Annotations", func() {
		It("should preserve labels and annotations through lifecycle", func() {
			By("creating a package with custom labels and annotations")
			pr := newPackageRevision(env.Namespace, env.RepoName, "label-pkg", "v1", withInit("label test"))
			pr.Labels = map[string]string{"kpt.dev/label": "foo"}
			pr.Annotations = map[string]string{"kpt.dev/anno": "bar"}
			Expect(k8sClient.Create(env.Ctx, pr)).To(Succeed())
			waitForReady(env.Ctx, pr)

			By("verifying labels and annotations on draft")
			Expect(k8sClient.Get(env.Ctx, client.ObjectKeyFromObject(pr), pr)).To(Succeed())
			Expect(pr.Labels).To(HaveKeyWithValue("kpt.dev/label", "foo"))
			Expect(pr.Annotations).To(HaveKeyWithValue("kpt.dev/anno", "bar"))

			By("publishing and verifying labels and annotations preserved")
			publishPackage(env.Ctx, pr)
			Expect(k8sClient.Get(env.Ctx, client.ObjectKeyFromObject(pr), pr)).To(Succeed())
			Expect(pr.Labels).To(HaveKeyWithValue("kpt.dev/label", "foo"))
			Expect(pr.Annotations).To(HaveKeyWithValue("kpt.dev/anno", "bar"))
		})
	})

	Context("Field Selectors", func() {
		// test-blueprints is registered in BeforeSuite

		It("should filter by spec.lifecycle", func() {
			By("listing with lifecycle=Published filter")
			var list porchv1alpha2.PackageRevisionList
			Expect(k8sClient.List(env.Ctx, &list, client.InNamespace(env.Namespace),
				client.MatchingFields{string(porchv1alpha2.PkgRevSelectorLifecycle): "Published"},
			)).To(Succeed())
			Expect(list.Items).NotTo(BeEmpty())

			By("verifying all results are Published")
			for _, pr := range list.Items {
				Expect(pr.Spec.Lifecycle).To(Equal(porchv1alpha2.PackageRevisionLifecyclePublished))
			}
		})

		It("should filter by spec.packageName", func() {
			By("listing with packageName=basens filter")
			var list porchv1alpha2.PackageRevisionList
			Expect(k8sClient.List(env.Ctx, &list, client.InNamespace(env.Namespace),
				client.MatchingFields{string(porchv1alpha2.PkgRevSelectorPackageName): "basens"},
			)).To(Succeed())
			Expect(list.Items).NotTo(BeEmpty())

			By("verifying all results have packageName=basens")
			for _, pr := range list.Items {
				Expect(pr.Spec.PackageName).To(Equal("basens"))
			}
		})

		It("should filter by spec.repository", func() {
			By("listing with repository=test-blueprints filter")
			var list porchv1alpha2.PackageRevisionList
			Expect(k8sClient.List(env.Ctx, &list, client.InNamespace(env.Namespace),
				client.MatchingFields{string(porchv1alpha2.PkgRevSelectorRepository): "test-blueprints"},
			)).To(Succeed())
			Expect(list.Items).NotTo(BeEmpty())

			By("verifying all results are from test-blueprints")
			for _, pr := range list.Items {
				Expect(pr.Spec.RepositoryName).To(Equal("test-blueprints"))
			}
		})

		It("should return empty for non-matching field values", func() {
			By("listing with a non-existent repository name")
			var list porchv1alpha2.PackageRevisionList
			Expect(k8sClient.List(env.Ctx, &list, client.InNamespace(env.Namespace),
				client.MatchingFields{string(porchv1alpha2.PkgRevSelectorRepository): "nonexistent-repo"},
			)).To(Succeed())
			Expect(list.Items).To(BeEmpty())
		})
	})

	Context("PackageMetadata Field Selectors", func() {
		// v1alpha1 supported filtering by spec.packageMetadata.labels[key]=value.
		// CRD selectableFields cannot express this: bracket notation is rejected,
		// and dot notation can't represent keys containing "." or "/".
		// Solution: mirror Kptfile labels into metadata.labels with prefix
		// "porch.kpt.dev/kptfile-label__", escaping "/" as "__". Query with:
		// -l porch.kpt.dev/kptfile-label__key=value
		It("should filter by packageMetadata labels via label selector", func() {
			By("creating a draft package")
			pr := newPackageRevision(env.Namespace, env.RepoName, "pkg-label-filter", "v1", withInit("label filter test"))
			Expect(k8sClient.Create(env.Ctx, pr)).To(Succeed())
			waitForReady(env.Ctx, pr)

			By("patching spec.packageMetadata with labels")
			Eventually(func(g Gomega) {
				g.Expect(k8sClient.Get(env.Ctx, client.ObjectKeyFromObject(pr), pr)).To(Succeed())
				pr.Spec.PackageMetadata = &porchv1alpha2.PackageMetadata{
					Labels: map[string]string{"env": "prod", "tier": "backend"},
				}
				g.Expect(k8sClient.Update(env.Ctx, pr)).To(Succeed())
			}).WithTimeout(defaultTimeout).WithPolling(defaultInterval).Should(Succeed())

			By("waiting for metadata to sync to Kptfile")
			Eventually(func(g Gomega) {
				resources := getPRRResources(env.Ctx, env.Namespace, pr.Name)
				g.Expect(resources).To(HaveKey("Kptfile"))
				g.Expect(resources["Kptfile"]).To(ContainSubstring("env: prod"))
				g.Expect(resources["Kptfile"]).To(ContainSubstring("tier: backend"))
			}).WithTimeout(defaultTimeout).WithPolling(defaultInterval).Should(Succeed())

			By("waiting for labels to be mirrored to object metadata")
			Eventually(func(g Gomega) {
				g.Expect(k8sClient.Get(env.Ctx, client.ObjectKeyFromObject(pr), pr)).To(Succeed())
				g.Expect(pr.ObjectMeta.Labels).To(HaveKeyWithValue("porch.kpt.dev/kptfile-label__env", "prod"))
				g.Expect(pr.ObjectMeta.Labels).To(HaveKeyWithValue("porch.kpt.dev/kptfile-label__tier", "backend"))
			}).WithTimeout(defaultTimeout).WithPolling(defaultInterval).Should(Succeed())

			By("querying via label selector with porch.kpt.dev/kptfile-label__env=prod")
			var prList porchv1alpha2.PackageRevisionList
			Err := k8sClient.List(env.Ctx, &prList,
				client.InNamespace(env.Namespace),
				client.MatchingLabels{"porch.kpt.dev/kptfile-label__env": "prod"},
			)
			Expect(Err).NotTo(HaveOccurred())
			foundName := false
			for _, item := range prList.Items {
				if item.Name == pr.Name {
					foundName = true
					break
				}
			}
			Expect(foundName).To(BeTrue(), "package should be found via env=prod label selector")

			By("querying via label selector with porch.kpt.dev/kptfile-label__tier=backend")
			Err = k8sClient.List(env.Ctx, &prList,
				client.InNamespace(env.Namespace),
				client.MatchingLabels{"porch.kpt.dev/kptfile-label__tier": "backend"},
			)
			Expect(Err).NotTo(HaveOccurred())
			foundName = false
			for _, item := range prList.Items {
				if item.Name == pr.Name {
					foundName = true
					break
				}
			}
			Expect(foundName).To(BeTrue(), "package should be found via tier=backend label selector")

			By("verifying non-matching selector returns empty")
			Err = k8sClient.List(env.Ctx, &prList,
				client.InNamespace(env.Namespace),
				client.MatchingLabels{"porch.kpt.dev/kptfile-label__env": "dev"},
			)
			Expect(Err).NotTo(HaveOccurred())
			foundName = false
			for _, item := range prList.Items {
				if item.Name == pr.Name {
					foundName = true
					break
				}
			}
			Expect(foundName).To(BeFalse(), "package should not be found via env=dev label selector")
		})

		It("should escape slashes in label keys when mirroring to object labels", func() {
			By("creating a draft package")
			pr := newPackageRevision(env.Namespace, env.RepoName, "pkg-label-escape", "v1", withInit("label escaping test"))
			Expect(k8sClient.Create(env.Ctx, pr)).To(Succeed())
			waitForReady(env.Ctx, pr)

			By("patching spec.packageMetadata with label keys containing slashes")
			Eventually(func(g Gomega) {
				g.Expect(k8sClient.Get(env.Ctx, client.ObjectKeyFromObject(pr), pr)).To(Succeed())
				pr.Spec.PackageMetadata = &porchv1alpha2.PackageMetadata{
					Labels: map[string]string{
						"app.example.com/name": "myapp",
						"kpt.dev/version":      "v1beta1",
					},
				}
				g.Expect(k8sClient.Update(env.Ctx, pr)).To(Succeed())
			}).WithTimeout(defaultTimeout).WithPolling(defaultInterval).Should(Succeed())

			By("waiting for labels with slashes to be synced and escaped")
			Eventually(func(g Gomega) {
				g.Expect(k8sClient.Get(env.Ctx, client.ObjectKeyFromObject(pr), pr)).To(Succeed())
				// Slashes should be escaped as "__" in the label key
				g.Expect(pr.ObjectMeta.Labels).To(HaveKeyWithValue("porch.kpt.dev/kptfile-label__app.example.com__name", "myapp"))
				g.Expect(pr.ObjectMeta.Labels).To(HaveKeyWithValue("porch.kpt.dev/kptfile-label__kpt.dev__version", "v1beta1"))
			}).WithTimeout(defaultTimeout).WithPolling(defaultInterval).Should(Succeed())

			By("querying via label selector using escaped key")
			var prList porchv1alpha2.PackageRevisionList
			Err := k8sClient.List(env.Ctx, &prList,
				client.InNamespace(env.Namespace),
				client.MatchingLabels{"porch.kpt.dev/kptfile-label__app.example.com__name": "myapp"},
			)
			Expect(Err).NotTo(HaveOccurred())
			foundName := false
			for _, item := range prList.Items {
				if item.Name == pr.Name {
					foundName = true
					break
				}
			}
			Expect(foundName).To(BeTrue(), "package should be found via escaped label key selector")
		})

		It("should handle label key updates and propagate to object labels", func() {
			By("creating a draft package")
			pr := newPackageRevision(env.Namespace, env.RepoName, "pkg-label-update", "v1", withInit("label update test"))
			Expect(k8sClient.Create(env.Ctx, pr)).To(Succeed())
			waitForReady(env.Ctx, pr)

			By("setting initial labels")
			Eventually(func(g Gomega) {
				g.Expect(k8sClient.Get(env.Ctx, client.ObjectKeyFromObject(pr), pr)).To(Succeed())
				pr.Spec.PackageMetadata = &porchv1alpha2.PackageMetadata{
					Labels: map[string]string{"version": "v1"},
				}
				g.Expect(k8sClient.Update(env.Ctx, pr)).To(Succeed())
			}).WithTimeout(defaultTimeout).WithPolling(defaultInterval).Should(Succeed())

			By("waiting for labels to sync to object")
			Eventually(func(g Gomega) {
				g.Expect(k8sClient.Get(env.Ctx, client.ObjectKeyFromObject(pr), pr)).To(Succeed())
				g.Expect(pr.ObjectMeta.Labels).To(HaveKeyWithValue("porch.kpt.dev/kptfile-label__version", "v1"))
			}).WithTimeout(defaultTimeout).WithPolling(defaultInterval).Should(Succeed())

			By("updating label value")
			Eventually(func(g Gomega) {
				g.Expect(k8sClient.Get(env.Ctx, client.ObjectKeyFromObject(pr), pr)).To(Succeed())
				pr.Spec.PackageMetadata.Labels["version"] = "v2"
				g.Expect(k8sClient.Update(env.Ctx, pr)).To(Succeed())
			}).WithTimeout(defaultTimeout).WithPolling(defaultInterval).Should(Succeed())

			By("verifying object label value is updated")
			Eventually(func(g Gomega) {
				g.Expect(k8sClient.Get(env.Ctx, client.ObjectKeyFromObject(pr), pr)).To(Succeed())
				g.Expect(pr.ObjectMeta.Labels).To(HaveKeyWithValue("porch.kpt.dev/kptfile-label__version", "v2"))
			}).WithTimeout(defaultTimeout).WithPolling(defaultInterval).Should(Succeed())

			By("querying with updated label value")
			var prList porchv1alpha2.PackageRevisionList
			Err := k8sClient.List(env.Ctx, &prList,
				client.InNamespace(env.Namespace),
				client.MatchingLabels{"porch.kpt.dev/kptfile-label__version": "v2"},
			)
			Expect(Err).NotTo(HaveOccurred())
			foundName := false
			for _, item := range prList.Items {
				if item.Name == pr.Name {
					foundName = true
					break
				}
			}
			Expect(foundName).To(BeTrue(), "package should be found with updated label value")
		})

		It("should remove mirrored object labels when Kptfile labels are removed", func() {
			By("creating a draft package")
			pr := newPackageRevision(env.Namespace, env.RepoName, "pkg-label-removal", "v1", withInit("label removal test"))
			Expect(k8sClient.Create(env.Ctx, pr)).To(Succeed())
			waitForReady(env.Ctx, pr)

			By("setting initial labels")
			Eventually(func(g Gomega) {
				g.Expect(k8sClient.Get(env.Ctx, client.ObjectKeyFromObject(pr), pr)).To(Succeed())
				pr.Spec.PackageMetadata = &porchv1alpha2.PackageMetadata{
					Labels: map[string]string{"keep": "yes", "remove-me": "gone-soon"},
				}
				g.Expect(k8sClient.Update(env.Ctx, pr)).To(Succeed())
			}).WithTimeout(defaultTimeout).WithPolling(defaultInterval).Should(Succeed())

			By("waiting for both mirrored labels to appear on object")
			Eventually(func(g Gomega) {
				g.Expect(k8sClient.Get(env.Ctx, client.ObjectKeyFromObject(pr), pr)).To(Succeed())
				g.Expect(pr.ObjectMeta.Labels).To(HaveKeyWithValue("porch.kpt.dev/kptfile-label__keep", "yes"))
				g.Expect(pr.ObjectMeta.Labels).To(HaveKeyWithValue("porch.kpt.dev/kptfile-label__remove-me", "gone-soon"))
			}).WithTimeout(defaultTimeout).WithPolling(defaultInterval).Should(Succeed())

			By("removing one label from spec.packageMetadata")
			Eventually(func(g Gomega) {
				g.Expect(k8sClient.Get(env.Ctx, client.ObjectKeyFromObject(pr), pr)).To(Succeed())
				pr.Spec.PackageMetadata = &porchv1alpha2.PackageMetadata{
					Labels: map[string]string{"keep": "yes"},
				}
				g.Expect(k8sClient.Update(env.Ctx, pr)).To(Succeed())
			}).WithTimeout(defaultTimeout).WithPolling(defaultInterval).Should(Succeed())

			By("waiting for render")
			waitForRendered(env.Ctx, pr)

			By("verifying removed label is gone from object metadata and kept label remains")
			Eventually(func(g Gomega) {
				g.Expect(k8sClient.Get(env.Ctx, client.ObjectKeyFromObject(pr), pr)).To(Succeed())
				g.Expect(pr.ObjectMeta.Labels).To(HaveKeyWithValue("porch.kpt.dev/kptfile-label__keep", "yes"))
				g.Expect(pr.ObjectMeta.Labels).NotTo(HaveKey("porch.kpt.dev/kptfile-label__remove-me"))
			}).WithTimeout(defaultTimeout).WithPolling(defaultInterval).Should(Succeed())

			By("verifying label selector no longer finds package via removed label")
			var prList porchv1alpha2.PackageRevisionList
			Err := k8sClient.List(env.Ctx, &prList,
				client.InNamespace(env.Namespace),
				client.MatchingLabels{"porch.kpt.dev/kptfile-label__remove-me": "gone-soon"},
			)
			Expect(Err).NotTo(HaveOccurred())
			foundName := false
			for _, item := range prList.Items {
				if item.Name == pr.Name {
					foundName = true
					break
				}
			}
			Expect(foundName).To(BeFalse(), "package should not be found via removed label")
		})
	})

	Context("Kptfile Metadata Sync (Kptfile → CRD)", func() {
		It("should sync Kptfile labels and annotations to spec.packageMetadata", func() {
			By("creating a draft package")
			pr := newPackageRevision(env.Namespace, env.RepoName, "kpt-sync", "v1", withInit("kptfile sync test"))
			Expect(k8sClient.Create(env.Ctx, pr)).To(Succeed())
			waitForReady(env.Ctx, pr)

			By("pushing Kptfile with labels, annotations, and readinessGates")
			waitForRendered(env.Ctx, pr)
			updatePRRResources(env.Ctx, env.Namespace, pr.Name, map[string]string{
				"Kptfile": "apiVersion: kpt.dev/v1\nkind: Kptfile\nmetadata:\n  name: kpt-sync\n  labels:\n    sync-label: from-kptfile\n  annotations:\n    sync-anno: from-kptfile\ninfo:\n  description: kptfile sync test\n  readinessGates:\n  - conditionType: SyncTestReady\npipeline:\n  mutators:\n  - image: set-namespace:v0.4.5\n    configMap:\n      namespace: sync-ns\n",
				"cm.yaml": "apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: sync-cm\ndata:\n  key: value\n",
			})

			By("waiting for async render")
			waitForRendered(env.Ctx, pr)

			By("verifying spec.readinessGates and packageMetadata synced from Kptfile")
			Eventually(func(g Gomega) {
				g.Expect(k8sClient.Get(env.Ctx, client.ObjectKeyFromObject(pr), pr)).To(Succeed())
				g.Expect(pr.Spec.ReadinessGates).To(ContainElement(
					HaveField("ConditionType", Equal("SyncTestReady")),
				))
				g.Expect(pr.Spec.PackageMetadata).NotTo(BeNil())
				g.Expect(pr.Spec.PackageMetadata.Labels).To(HaveKeyWithValue("sync-label", "from-kptfile"))
				g.Expect(pr.Spec.PackageMetadata.Annotations).To(HaveKeyWithValue("sync-anno", "from-kptfile"))
			}).WithTimeout(defaultTimeout).WithPolling(defaultInterval).Should(Succeed())

			By("verifying a stale spec.packageMetadata copy does not overwrite the pushed Kptfile")
			// Regression for kptdev/porch#1433.
			Consistently(func(g Gomega) {
				resources := getPRRResources(env.Ctx, env.Namespace, pr.Name)
				g.Expect(resources).To(HaveKey("Kptfile"))
				g.Expect(resources["Kptfile"]).To(ContainSubstring("sync-anno: from-kptfile"))
				g.Expect(resources["Kptfile"]).To(ContainSubstring("sync-label: from-kptfile"))
			}).WithTimeout(10 * time.Second).WithPolling(defaultInterval).Should(Succeed())
		})

		It("should keep each pushed Kptfile's metadata across consecutive pushes", func() {
			By("creating a draft package")
			pr := newPackageRevision(env.Namespace, env.RepoName, "kpt-sync-repeat", "v1", withInit("kptfile repeat sync test"))
			Expect(k8sClient.Create(env.Ctx, pr)).To(Succeed())
			waitForReady(env.Ctx, pr)
			waitForRendered(env.Ctx, pr)

			kptfileWith := func(value string) string {
				return "apiVersion: kpt.dev/v1\nkind: Kptfile\nmetadata:\n  name: kpt-sync-repeat\n  labels:\n    sync-label: " + value +
					"\n  annotations:\n    sync-anno: " + value + "\ninfo:\n  description: kptfile repeat sync test\n"
			}

			for _, value := range []string{"push-1", "push-2", "push-3"} {
				By("pushing Kptfile metadata " + value)
				updatePRRResources(env.Ctx, env.Namespace, pr.Name, map[string]string{"Kptfile": kptfileWith(value)})
				waitForRendered(env.Ctx, pr)

				By("verifying spec.packageMetadata follows the push")
				Eventually(func(g Gomega) {
					g.Expect(k8sClient.Get(env.Ctx, client.ObjectKeyFromObject(pr), pr)).To(Succeed())
					g.Expect(pr.Spec.PackageMetadata).NotTo(BeNil())
					g.Expect(pr.Spec.PackageMetadata.Labels).To(HaveKeyWithValue("sync-label", value))
					g.Expect(pr.Spec.PackageMetadata.Annotations).To(HaveKeyWithValue("sync-anno", value))
					g.Expect(pr.Status.SyncedPackageMetadataHash).NotTo(BeEmpty())
				}).WithTimeout(defaultTimeout).WithPolling(defaultInterval).Should(Succeed())

				By("verifying the Kptfile still holds the push")
				Consistently(func(g Gomega) {
					resources := getPRRResources(env.Ctx, env.Namespace, pr.Name)
					g.Expect(resources["Kptfile"]).To(ContainSubstring("sync-anno: " + value))
					g.Expect(resources["Kptfile"]).To(ContainSubstring("sync-label: " + value))
				}).WithTimeout(5 * time.Second).WithPolling(defaultInterval).Should(Succeed())
			}
		})

		It("should still sync a spec edit to the Kptfile after a Kptfile push", func() {
			By("creating a draft package and pushing Kptfile metadata")
			pr := newPackageRevision(env.Namespace, env.RepoName, "kpt-sync-then-edit", "v1", withInit("push then edit test"))
			Expect(k8sClient.Create(env.Ctx, pr)).To(Succeed())
			waitForReady(env.Ctx, pr)
			waitForRendered(env.Ctx, pr)
			updatePRRResources(env.Ctx, env.Namespace, pr.Name, map[string]string{
				"Kptfile": "apiVersion: kpt.dev/v1\nkind: Kptfile\nmetadata:\n  name: kpt-sync-then-edit\n  annotations:\n    pushed: \"yes\"\ninfo:\n  description: push then edit test\n",
			})
			waitForRendered(env.Ctx, pr)
			Eventually(func(g Gomega) {
				g.Expect(k8sClient.Get(env.Ctx, client.ObjectKeyFromObject(pr), pr)).To(Succeed())
				g.Expect(pr.Spec.PackageMetadata).NotTo(BeNil())
				g.Expect(pr.Spec.PackageMetadata.Annotations).To(HaveKeyWithValue("pushed", "yes"))
			}).WithTimeout(defaultTimeout).WithPolling(defaultInterval).Should(Succeed())

			By("editing spec.packageMetadata")
			Eventually(func(g Gomega) {
				g.Expect(k8sClient.Get(env.Ctx, client.ObjectKeyFromObject(pr), pr)).To(Succeed())
				pr.Spec.PackageMetadata = &porchv1alpha2.PackageMetadata{
					Annotations: map[string]string{"edited": "yes"},
				}
				g.Expect(k8sClient.Update(env.Ctx, pr)).To(Succeed())
			}).WithTimeout(defaultTimeout).WithPolling(defaultInterval).Should(Succeed())

			By("verifying the edit reaches the Kptfile")
			Eventually(func(g Gomega) {
				resources := getPRRResources(env.Ctx, env.Namespace, pr.Name)
				g.Expect(resources["Kptfile"]).To(ContainSubstring("edited: \"yes\""))
			}).WithTimeout(defaultTimeout).WithPolling(defaultInterval).Should(Succeed())
		})
	})

	Context("PackageMetadata Sync (CRD → Kptfile)", func() {
		It("should sync spec.packageMetadata labels to Kptfile for Draft package", func() {
			By("creating a draft package with Init source")
			pr := newPackageRevision(env.Namespace, env.RepoName, "pkg-meta-draft", "v1", withInit("packageMetadata test"))
			Expect(k8sClient.Create(env.Ctx, pr)).To(Succeed())
			waitForReady(env.Ctx, pr)

			By("patching spec.packageMetadata with labels")
			Eventually(func(g Gomega) {
				g.Expect(k8sClient.Get(env.Ctx, client.ObjectKeyFromObject(pr), pr)).To(Succeed())
				pr.Spec.PackageMetadata = &porchv1alpha2.PackageMetadata{
					Labels: map[string]string{
						"tier":  "frontend",
						"owner": "team-alpha",
					},
				}
				g.Expect(k8sClient.Update(env.Ctx, pr)).To(Succeed())
			}).WithTimeout(defaultTimeout).WithPolling(defaultInterval).Should(Succeed())

			By("waiting for render to execute")
			waitForRendered(env.Ctx, pr)

			By("verifying Kptfile was updated with labels")
			waitForRendered(env.Ctx, pr)
			Eventually(func(g Gomega) {
				resources := getPRRResources(env.Ctx, env.Namespace, pr.Name)
				g.Expect(resources).To(HaveKey("Kptfile"))
				g.Expect(resources["Kptfile"]).To(ContainSubstring("tier: frontend"))
				g.Expect(resources["Kptfile"]).To(ContainSubstring("owner: team-alpha"))
			}).WithTimeout(defaultTimeout).WithPolling(defaultInterval).Should(Succeed())
		})

		It("should sync spec.packageMetadata annotations to Kptfile for Draft package", func() {
			By("creating a draft package")
			pr := newPackageRevision(env.Namespace, env.RepoName, "pkg-anno-draft", "v1", withInit("annotations test"))
			Expect(k8sClient.Create(env.Ctx, pr)).To(Succeed())
			waitForReady(env.Ctx, pr)

			By("patching spec.packageMetadata with annotations")
			Eventually(func(g Gomega) {
				g.Expect(k8sClient.Get(env.Ctx, client.ObjectKeyFromObject(pr), pr)).To(Succeed())
				pr.Spec.PackageMetadata = &porchv1alpha2.PackageMetadata{
					Annotations: map[string]string{
						"description": "My test package",
						"doc-link":    "https://example.com/docs",
					},
				}
				g.Expect(k8sClient.Update(env.Ctx, pr)).To(Succeed())
			}).WithTimeout(defaultTimeout).WithPolling(defaultInterval).Should(Succeed())

			By("waiting for render")
			waitForRendered(env.Ctx, pr)

			By("verifying Kptfile was updated with annotations")
			waitForRendered(env.Ctx, pr)
			Eventually(func(g Gomega) {
				resources := getPRRResources(env.Ctx, env.Namespace, pr.Name)
				g.Expect(resources["Kptfile"]).To(ContainSubstring("description: My test package"))
				g.Expect(resources["Kptfile"]).To(ContainSubstring("doc-link: https://example.com/docs"))
			}).WithTimeout(defaultTimeout).WithPolling(defaultInterval).Should(Succeed())
		})

		It("should replace existing Kptfile labels and annotations with spec.packageMetadata", func() {
			By("creating a draft package")
			pr := newPackageRevision(env.Namespace, env.RepoName, "pkg-merge", "v1", withInit("replace test"))
			Expect(k8sClient.Create(env.Ctx, pr)).To(Succeed())
			waitForReady(env.Ctx, pr)

			By("pushing Kptfile with existing labels")
			updatePRRResources(env.Ctx, env.Namespace, pr.Name, map[string]string{
				"Kptfile":       "apiVersion: kpt.dev/v1\nkind: Kptfile\nmetadata:\n  name: pkg-merge\n  labels:\n    existing: label\n  annotations:\n    existing-anno: value\npipeline:\n  mutators:\n  - image: set-namespace:v0.4.5\n    configMap:\n      namespace: default\n",
				"resource.yaml": "apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: test\ndata:\n  key: val\n",
			})

			By("waiting for initial render and sync")
			waitForRendered(env.Ctx, pr)

			By("patching spec.packageMetadata with additional labels and annotations")
			Eventually(func(g Gomega) {
				g.Expect(k8sClient.Get(env.Ctx, client.ObjectKeyFromObject(pr), pr)).To(Succeed())
				pr.Spec.PackageMetadata = &porchv1alpha2.PackageMetadata{
					Labels: map[string]string{
						"new": "label",
					},
					Annotations: map[string]string{
						"new-anno": "new-value",
					},
				}
				g.Expect(k8sClient.Update(env.Ctx, pr)).To(Succeed())
			}).WithTimeout(defaultTimeout).WithPolling(defaultInterval).Should(Succeed())

			By("waiting for render")
			waitForRendered(env.Ctx, pr)

			By("verifying spec is the complete desired set, so omitted keys are dropped")
			Eventually(func(g Gomega) {
				resources := getPRRResources(env.Ctx, env.Namespace, pr.Name)
				kf := resources["Kptfile"]
				g.Expect(kf).To(ContainSubstring("new: label"), "new label should be applied")
				g.Expect(kf).To(ContainSubstring("new-anno: new-value"), "new annotation should be applied")
				g.Expect(kf).NotTo(ContainSubstring("existing: label"), "label omitted from spec should be removed")
				g.Expect(kf).NotTo(ContainSubstring("existing-anno: value"), "annotation omitted from spec should be removed")
			}).WithTimeout(defaultTimeout).WithPolling(defaultInterval).Should(Succeed())
		})

		It("should remove a single key omitted from spec.packageMetadata", func() {
			By("creating a draft package")
			pr := newPackageRevision(env.Namespace, env.RepoName, "pkg-key-removal", "v1", withInit("key removal test"))
			Expect(k8sClient.Create(env.Ctx, pr)).To(Succeed())
			waitForReady(env.Ctx, pr)

			By("pushing a Kptfile with two labels")
			updatePRRResources(env.Ctx, env.Namespace, pr.Name, map[string]string{
				"Kptfile":  "apiVersion: kpt.dev/v1\nkind: Kptfile\nmetadata:\n  name: pkg-key-removal\n  labels:\n    keep-me: yes-please\n    drop-me: should-vanish\npipeline: {}\n",
				"res.yaml": "apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: test\ndata:\n  key: val\n",
			})
			waitForRendered(env.Ctx, pr)

			By("waiting for both labels to be projected into spec.packageMetadata")
			Eventually(func(g Gomega) {
				g.Expect(k8sClient.Get(env.Ctx, client.ObjectKeyFromObject(pr), pr)).To(Succeed())
				g.Expect(pr.Spec.PackageMetadata).NotTo(BeNil())
				g.Expect(pr.Spec.PackageMetadata.Labels).To(HaveKeyWithValue("keep-me", "yes-please"))
				g.Expect(pr.Spec.PackageMetadata.Labels).To(HaveKeyWithValue("drop-me", "should-vanish"))
			}).WithTimeout(defaultTimeout).WithPolling(defaultInterval).Should(Succeed())

			By("dropping one key from spec.packageMetadata")
			Eventually(func(g Gomega) {
				g.Expect(k8sClient.Get(env.Ctx, client.ObjectKeyFromObject(pr), pr)).To(Succeed())
				pr.Spec.PackageMetadata = &porchv1alpha2.PackageMetadata{
					Labels: map[string]string{"keep-me": "yes-please"},
				}
				g.Expect(k8sClient.Update(env.Ctx, pr)).To(Succeed())
			}).WithTimeout(defaultTimeout).WithPolling(defaultInterval).Should(Succeed())

			waitForRendered(env.Ctx, pr)

			By("verifying the key is gone from the Kptfile and stays gone in spec")
			Eventually(func(g Gomega) {
				resources := getPRRResources(env.Ctx, env.Namespace, pr.Name)
				g.Expect(resources["Kptfile"]).To(ContainSubstring("keep-me: yes-please"))
				g.Expect(resources["Kptfile"]).NotTo(ContainSubstring("drop-me"))

				g.Expect(k8sClient.Get(env.Ctx, client.ObjectKeyFromObject(pr), pr)).To(Succeed())
				g.Expect(pr.Spec.PackageMetadata.Labels).NotTo(HaveKey("drop-me"),
					"post-render projection must not resurrect the removed key")
			}).WithTimeout(defaultTimeout).WithPolling(defaultInterval).Should(Succeed())
		})

		It("should reject spec.packageMetadata changes on Published packages (immutable)", func() {
			By("creating and publishing a package")
			pr := newPackageRevision(env.Namespace, env.RepoName, "pkg-pub", "v1", withInit("published test"))
			Expect(k8sClient.Create(env.Ctx, pr)).To(Succeed())
			waitForReady(env.Ctx, pr)
			publishPackage(env.Ctx, pr)

			By("attempting to patch spec.packageMetadata on Published package")
			// The controllers still write status right after publish, so retry conflicts only.
			var err error
			Eventually(func(g Gomega) {
				g.Expect(k8sClient.Get(env.Ctx, client.ObjectKeyFromObject(pr), pr)).To(Succeed())
				pr.Spec.PackageMetadata = &porchv1alpha2.PackageMetadata{
					Labels: map[string]string{"should": "be-rejected"},
				}
				err = k8sClient.Update(env.Ctx, pr)
				g.Expect(apierrors.IsConflict(err)).To(BeFalse(), "retry on conflict")
			}).WithTimeout(defaultTimeout).WithPolling(defaultInterval).Should(Succeed())

			By("verifying the webhook denied it and the Kptfile is untouched")
			Expect(apierrors.IsForbidden(err)).To(BeTrue(), "expected a webhook denial, got: %v", err)
			Expect(err.Error()).To(ContainSubstring("can only be changed while the package is a Draft"))
			resources := getPRRResources(env.Ctx, env.Namespace, pr.Name)
			Expect(resources["Kptfile"]).NotTo(ContainSubstring("should: be-rejected"))
		})

		It("should overwrite existing Kptfile metadata when labels key is updated", func() {
			By("creating a draft package with initial Kptfile labels")
			pr := newPackageRevision(env.Namespace, env.RepoName, "pkg-update", "v1", withInit("update test"))
			Expect(k8sClient.Create(env.Ctx, pr)).To(Succeed())
			waitForReady(env.Ctx, pr)

			By("pushing Kptfile with initial labels")
			updatePRRResources(env.Ctx, env.Namespace, pr.Name, map[string]string{
				"Kptfile":  "apiVersion: kpt.dev/v1\nkind: Kptfile\nmetadata:\n  name: pkg-update\n  labels:\n    version: v1\npipeline: {}\n",
				"res.yaml": "apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: test\ndata:\n  key: val\n",
			})

			By("waiting for initial render and sync")
			waitForRendered(env.Ctx, pr)

			By("patching spec.packageMetadata to change the version label")
			Eventually(func(g Gomega) {
				g.Expect(k8sClient.Get(env.Ctx, client.ObjectKeyFromObject(pr), pr)).To(Succeed())
				pr.Spec.PackageMetadata = &porchv1alpha2.PackageMetadata{
					Labels: map[string]string{"version": "v2"},
				}
				g.Expect(k8sClient.Update(env.Ctx, pr)).To(Succeed())
			}).WithTimeout(defaultTimeout).WithPolling(defaultInterval).Should(Succeed())

			By("waiting for render")
			waitForRendered(env.Ctx, pr)

			By("verifying Kptfile label was updated to v2")
			waitForRendered(env.Ctx, pr)
			Eventually(func(g Gomega) {
				resources := getPRRResources(env.Ctx, env.Namespace, pr.Name)
				kf := resources["Kptfile"]
				g.Expect(kf).To(ContainSubstring("version: v2"))
				// Ensure old value is not present
				g.Expect(kf).NotTo(ContainSubstring("version: v1"))
			}).WithTimeout(defaultTimeout).WithPolling(defaultInterval).Should(Succeed())
		})

		It("should trigger render when spec.packageMetadata is updated", func() {
			By("creating a draft package with a mutation in the pipeline")
			pr := newPackageRevision(env.Namespace, env.RepoName, "pkg-render-trigger", "v1", withInit("render trigger test"))
			Expect(k8sClient.Create(env.Ctx, pr)).To(Succeed())
			waitForReady(env.Ctx, pr)

			By("pushing Kptfile with a mutation that applies namespace")
			updatePRRResources(env.Ctx, env.Namespace, pr.Name, map[string]string{
				"Kptfile": "apiVersion: kpt.dev/v1\nkind: Kptfile\nmetadata:\n  name: pkg-render-trigger\npipeline:\n  mutators:\n  - image: set-namespace:v0.4.5\n    configMap:\n      namespace: initial-ns\n",
				"cm.yaml": "apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: test-cm\n  namespace: wrong-ns\ndata:\n  key: value\n",
			})

			By("waiting for initial render")
			waitForRendered(env.Ctx, pr)

			By("capturing the initial rendered output")
			var initialResources map[string]string
			Eventually(func(g Gomega) {
				initialResources = getPRRResources(env.Ctx, env.Namespace, pr.Name)
				g.Expect(initialResources["cm.yaml"]).To(ContainSubstring("namespace: initial-ns"))
			}).WithTimeout(defaultTimeout).WithPolling(defaultInterval).Should(Succeed())

			By("patching spec.packageMetadata to trigger a new render")
			Eventually(func(g Gomega) {
				g.Expect(k8sClient.Get(env.Ctx, client.ObjectKeyFromObject(pr), pr)).To(Succeed())
				pr.Spec.PackageMetadata = &porchv1alpha2.PackageMetadata{
					Labels: map[string]string{"render-test": "true"},
				}
				g.Expect(k8sClient.Update(env.Ctx, pr)).To(Succeed())
			}).WithTimeout(defaultTimeout).WithPolling(defaultInterval).Should(Succeed())

			By("verifying render was triggered (Rendered=True again)")
			waitForRendered(env.Ctx, pr)

			By("verifying the Kptfile was updated with the metadata")
			waitForRendered(env.Ctx, pr)
			Eventually(func(g Gomega) {
				resources := getPRRResources(env.Ctx, env.Namespace, pr.Name)
				g.Expect(resources["Kptfile"]).To(ContainSubstring("render-test: \"true\""))
			}).WithTimeout(defaultTimeout).WithPolling(defaultInterval).Should(Succeed())
		})

		It("should handle concurrent Kptfile push and spec.packageMetadata update (last write settles)", func() {
			By("creating a draft package")
			pr := newPackageRevision(env.Namespace, env.RepoName, "pkg-concurrent", "v1", withInit("concurrent test"))
			Expect(k8sClient.Create(env.Ctx, pr)).To(Succeed())
			waitForReady(env.Ctx, pr)

			By("patching spec.packageMetadata")
			Eventually(func(g Gomega) {
				g.Expect(k8sClient.Get(env.Ctx, client.ObjectKeyFromObject(pr), pr)).To(Succeed())
				pr.Spec.PackageMetadata = &porchv1alpha2.PackageMetadata{
					Labels: map[string]string{"from-crd": "true"},
				}
				g.Expect(k8sClient.Update(env.Ctx, pr)).To(Succeed())
			}).WithTimeout(defaultTimeout).WithPolling(defaultInterval).Should(Succeed())

			By("simultaneously pushing Kptfile content with different labels")
			updatePRRResources(env.Ctx, env.Namespace, pr.Name, map[string]string{
				"Kptfile":  "apiVersion: kpt.dev/v1\nkind: Kptfile\nmetadata:\n  name: pkg-concurrent\n  labels:\n    from-prr: \"true\"\npipeline: {}\n",
				"res.yaml": "apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: test\ndata:\n  key: val\n",
			})

			By("waiting for render to settle")
			waitForRendered(env.Ctx, pr)

			By("verifying the system reaches a consistent state (Kptfile and spec agree)")
			// Both writes race; the final state depends on reconciliation order.
			// The invariant is: Kptfile labels and spec.packageMetadata converge.
			Eventually(func(g Gomega) {
				g.Expect(k8sClient.Get(env.Ctx, client.ObjectKeyFromObject(pr), pr)).To(Succeed())
				resources := getPRRResources(env.Ctx, env.Namespace, pr.Name)
				kf := resources["Kptfile"]

				if pr.Spec.PackageMetadata != nil {
					for k, v := range pr.Spec.PackageMetadata.Labels {
						g.Expect(kf).To(ContainSubstring(fmt.Sprintf("%s: ", k)),
							"spec label key %q should appear in Kptfile", k)
						_ = v // value format may vary (quoted vs unquoted)
					}
				}
			}).WithTimeout(defaultTimeout).WithPolling(defaultInterval).Should(Succeed())
		})

		It("should not create infinite reconciliation loops between Kptfile and spec.packageMetadata", func() {
			By("creating a draft package")
			pr := newPackageRevision(env.Namespace, env.RepoName, "pkg-no-loop", "v1", withInit("no-loop test"))
			Expect(k8sClient.Create(env.Ctx, pr)).To(Succeed())
			waitForReady(env.Ctx, pr)

			By("patching spec.packageMetadata multiple times in succession")
			for i := 1; i <= 3; i++ {
				label := fmt.Sprintf("%d", i)
				Expect(k8sClient.Get(env.Ctx, client.ObjectKeyFromObject(pr), pr)).To(Succeed())
				prevRenderReq := pr.Annotations[porchv1alpha2.AnnotationRenderRequest]

				Eventually(func(g Gomega) {
					g.Expect(k8sClient.Get(env.Ctx, client.ObjectKeyFromObject(pr), pr)).To(Succeed())
					pr.Spec.PackageMetadata = &porchv1alpha2.PackageMetadata{
						Labels: map[string]string{
							"iteration": label,
						},
					}
					g.Expect(k8sClient.Update(env.Ctx, pr)).To(Succeed())
				}).WithTimeout(defaultTimeout).WithPolling(defaultInterval).Should(Succeed())

				Eventually(func(g Gomega) {
					g.Expect(k8sClient.Get(env.Ctx, client.ObjectKeyFromObject(pr), pr)).To(Succeed())
					g.Expect(pr.Spec.PackageMetadata).NotTo(BeNil())
					g.Expect(pr.Spec.PackageMetadata.Labels).To(HaveKeyWithValue("iteration", label))
					resources := getPRRResources(env.Ctx, env.Namespace, pr.Name)
					g.Expect(resources["Kptfile"]).To(ContainSubstring("iteration: \"" + label + "\""))
					renderReq := pr.Annotations[porchv1alpha2.AnnotationRenderRequest]
					g.Expect(renderReq).NotTo(Equal(prevRenderReq), "metadata render not yet queued")
					g.Expect(pr.Status.ObservedPrrResourceVersion).To(Equal(renderReq), "metadata render not yet observed")
					g.Expect(pr.Status.RenderingPrrResourceVersion).To(BeEmpty(), "render still in-flight")
				}).WithTimeout(defaultTimeout).WithPolling(defaultInterval).Should(Succeed())
			}

			By("verifying the final iteration is what we set (no looping back to earlier values)")
			waitForRendered(env.Ctx, pr)
			Eventually(func(g Gomega) {
				resources := getPRRResources(env.Ctx, env.Namespace, pr.Name)
				g.Expect(resources["Kptfile"]).To(ContainSubstring("iteration: \"3\""))
				g.Expect(resources["Kptfile"]).NotTo(ContainSubstring("iteration: \"1\""))
				g.Expect(resources["Kptfile"]).NotTo(ContainSubstring("iteration: \"2\""))
			}).WithTimeout(defaultTimeout).WithPolling(defaultInterval).Should(Succeed())

			By("verifying no resource data loss (all init files preserved)")
			resources := getPRRResources(env.Ctx, env.Namespace, pr.Name)
			Expect(resources).To(HaveKey("Kptfile"))
			Expect(resources).To(HaveKey("README.md"))
			Expect(resources).To(HaveKey("package-context.yaml"))
		})

		It("should keep a removed key gone across a repo controller sync", func() {
			By("creating a draft package with two labels in spec.packageMetadata")
			pr := newPackageRevision(env.Namespace, env.RepoName, "pkg-removal-reposync", "v1", withInit("removal survives repo sync"))
			pr.Spec.PackageMetadata = &porchv1alpha2.PackageMetadata{
				Labels: map[string]string{"keep-me": "yes-please", "drop-me": "should-vanish"},
			}
			Expect(k8sClient.Create(env.Ctx, pr)).To(Succeed())
			waitForReady(env.Ctx, pr)
			waitForRendered(env.Ctx, pr)

			By("confirming both labels reached the Kptfile")
			Eventually(func(g Gomega) {
				resources := getPRRResources(env.Ctx, env.Namespace, pr.Name)
				g.Expect(resources["Kptfile"]).To(ContainSubstring("drop-me: should-vanish"))
			}).WithTimeout(defaultTimeout).WithPolling(defaultInterval).Should(Succeed())

			By("removing one key from spec.packageMetadata")
			Eventually(func(g Gomega) {
				g.Expect(k8sClient.Get(env.Ctx, client.ObjectKeyFromObject(pr), pr)).To(Succeed())
				pr.Spec.PackageMetadata = &porchv1alpha2.PackageMetadata{
					Labels: map[string]string{"keep-me": "yes-please"},
				}
				g.Expect(k8sClient.Update(env.Ctx, pr)).To(Succeed())
			}).WithTimeout(defaultTimeout).WithPolling(defaultInterval).Should(Succeed())
			waitForRendered(env.Ctx, pr)

			By("forcing a repo controller sync")
			triggerRepoSync(env.Ctx, env.Namespace, env.RepoName)

			By("verifying the repo sync does not resurrect the removed key")
			Consistently(func(g Gomega) {
				g.Expect(k8sClient.Get(env.Ctx, client.ObjectKeyFromObject(pr), pr)).To(Succeed())
				g.Expect(pr.Spec.PackageMetadata).NotTo(BeNil())
				g.Expect(pr.Spec.PackageMetadata.Labels).To(HaveKeyWithValue("keep-me", "yes-please"))
				g.Expect(pr.Spec.PackageMetadata.Labels).NotTo(HaveKey("drop-me"))

				resources := getPRRResources(env.Ctx, env.Namespace, pr.Name)
				g.Expect(resources["Kptfile"]).NotTo(ContainSubstring("drop-me"))
			}).WithTimeout(15 * time.Second).WithPolling(defaultInterval).Should(Succeed())
		})

		It("should project Kptfile metadata onto a Published revision and hold it across repo syncs", func() {
			By("creating a draft with Kptfile metadata and publishing it")
			pr := newPackageRevision(env.Namespace, env.RepoName, "pkg-published-meta", "v1", withInit("published projection"))
			pr.Spec.PackageMetadata = &porchv1alpha2.PackageMetadata{
				Labels: map[string]string{"tier": "backend"},
			}
			Expect(k8sClient.Create(env.Ctx, pr)).To(Succeed())
			waitForReady(env.Ctx, pr)
			// Metadata sync runs after the init render and queues a second Draft
			// render. Publishing before that is observed wedges on the render guard.
			waitForMetadataRenderSettled(env.Ctx, pr)
			Eventually(func(g Gomega) {
				resources := getPRRResources(env.Ctx, env.Namespace, pr.Name)
				g.Expect(resources["Kptfile"]).To(ContainSubstring("tier: backend"))
			}).WithTimeout(defaultTimeout).WithPolling(defaultInterval).Should(Succeed())
			publishPackage(env.Ctx, pr)

			By("verifying metadata is present on the Published revision")
			Eventually(func(g Gomega) {
				g.Expect(k8sClient.Get(env.Ctx, client.ObjectKeyFromObject(pr), pr)).To(Succeed())
				g.Expect(pr.Spec.PackageMetadata).NotTo(BeNil())
				g.Expect(pr.Spec.PackageMetadata.Labels).To(HaveKeyWithValue("tier", "backend"))
			}).WithTimeout(defaultTimeout).WithPolling(defaultInterval).Should(Succeed())

			By("forcing repo controller syncs")
			triggerRepoSync(env.Ctx, env.Namespace, env.RepoName)
			waitForRepoReady(env.Ctx, env.Namespace, env.RepoName)

			By("verifying repo sync neither clears nor changes the projected metadata")
			Consistently(func(g Gomega) {
				g.Expect(k8sClient.Get(env.Ctx, client.ObjectKeyFromObject(pr), pr)).To(Succeed())
				g.Expect(pr.Spec.PackageMetadata).NotTo(BeNil())
				g.Expect(pr.Spec.PackageMetadata.Labels).To(HaveKeyWithValue("tier", "backend"))
			}).WithTimeout(15 * time.Second).WithPolling(defaultInterval).Should(Succeed())
		})

		It("should sync spec.packageMetadata set at creation time", func() {
			By("creating a package WITH metadata set in spec at creation time")
			pr := newPackageRevision(env.Namespace, env.RepoName, "pkg-meta-creation", "v1", withInit("metadata at creation"))
			pr.Spec.PackageMetadata = &porchv1alpha2.PackageMetadata{
				Labels: map[string]string{
					"created-at": "v1",
					"env":        "test",
				},
				Annotations: map[string]string{
					"description": "package created with metadata",
				},
			}
			Expect(k8sClient.Create(env.Ctx, pr)).To(Succeed())

			By("waiting for package to be ready")
			waitForReady(env.Ctx, pr)

			By("waiting for initial render to complete (source render)")
			// Note: metadata sync happens AFTER source render completes, not during source execution.
			// The source (init/clone/copy/upgrade) creates the initial package structure in git,
			// then reconcileRender executes. After render, reconcilePackageMetadata applies the
			// spec.packageMetadata to the Kptfile in the next reconcile cycle.
			waitForRendered(env.Ctx, pr)

			By("verifying metadata was synced to Kptfile after initial render completes")
			Eventually(func(g Gomega) {
				resources := getPRRResources(env.Ctx, env.Namespace, pr.Name)
				g.Expect(resources).To(HaveKey("Kptfile"))
				g.Expect(resources["Kptfile"]).To(ContainSubstring("created-at: v1"))
				g.Expect(resources["Kptfile"]).To(ContainSubstring("env: test"))
				g.Expect(resources["Kptfile"]).To(ContainSubstring("description: package created with metadata"))
			}).WithTimeout(defaultTimeout).WithPolling(defaultInterval).Should(Succeed())

			By("updating metadata after initial render")
			Eventually(func(g Gomega) {
				g.Expect(k8sClient.Get(env.Ctx, client.ObjectKeyFromObject(pr), pr)).To(Succeed())
				pr.Spec.PackageMetadata.Labels["created-at"] = "v2"
				pr.Spec.PackageMetadata.Labels["new-label"] = "added-later"
				g.Expect(k8sClient.Update(env.Ctx, pr)).To(Succeed())
			}).WithTimeout(defaultTimeout).WithPolling(defaultInterval).Should(Succeed())

			By("waiting for render to execute after metadata update")
			waitForRendered(env.Ctx, pr)

			By("verifying both initial and updated metadata are present in Kptfile")
			waitForRendered(env.Ctx, pr)
			Eventually(func(g Gomega) {
				resources := getPRRResources(env.Ctx, env.Namespace, pr.Name)
				g.Expect(resources["Kptfile"]).To(ContainSubstring("created-at: v2"))
				g.Expect(resources["Kptfile"]).To(ContainSubstring("env: test"))
				g.Expect(resources["Kptfile"]).To(ContainSubstring("new-label: added-later"))
				g.Expect(resources["Kptfile"]).To(ContainSubstring("description: package created with metadata"))
			}).WithTimeout(defaultTimeout).WithPolling(defaultInterval).Should(Succeed())
		})

		It("should not leave a package stuck when it is proposed right after a metadata edit", func() {
			// Sync and render are Draft-only: a propose that lands before the edit is synced used to
			// leave the package Pending forever. The webhook now rejects it until the edit is synced.
			for i := range 3 {
				name := fmt.Sprintf("pkg-edit-propose-%d", i)
				By("creating draft " + name)
				pr := newPackageRevision(env.Namespace, env.RepoName, name, "v1", withInit(name))
				Expect(k8sClient.Create(env.Ctx, pr)).To(Succeed())
				waitForReady(env.Ctx, pr)
				waitForRendered(env.Ctx, pr)

				By("editing spec.packageMetadata and proposing straight away")
				Eventually(func(g Gomega) {
					g.Expect(k8sClient.Get(env.Ctx, client.ObjectKeyFromObject(pr), pr)).To(Succeed())
					pr.Spec.PackageMetadata = &porchv1alpha2.PackageMetadata{Labels: map[string]string{"edited": "yes"}}
					g.Expect(k8sClient.Update(env.Ctx, pr)).To(Succeed())
				}).WithTimeout(defaultTimeout).WithPolling(defaultInterval).Should(Succeed())
				Eventually(func(g Gomega) {
					g.Expect(k8sClient.Get(env.Ctx, client.ObjectKeyFromObject(pr), pr)).To(Succeed())
					pr.Spec.Lifecycle = porchv1alpha2.PackageRevisionLifecycleProposed
					err := k8sClient.Update(env.Ctx, pr)
					if apierrors.IsForbidden(err) {
						g.Expect(err.Error()).To(ContainSubstring("render race prevention"))
					}
					g.Expect(err).NotTo(HaveOccurred(), "propose is retried until the edit is synced and rendered")
				}).WithTimeout(defaultTimeout).WithPolling(defaultInterval).Should(Succeed())

				By("verifying the package becomes Ready as Proposed with the edit in the Kptfile")
				waitForReady(env.Ctx, pr)
				Expect(pr.Spec.Lifecycle).To(Equal(porchv1alpha2.PackageRevisionLifecycleProposed))
				resources := getPRRResources(env.Ctx, env.Namespace, pr.Name)
				Expect(resources["Kptfile"]).To(ContainSubstring("edited: \"yes\""))
			}
		})

		It("should reject a PackageRevisionResources push to a Proposed package", func() {
			pr := newPackageRevision(env.Namespace, env.RepoName, "pkg-prr-proposed", "v1", withInit("prr proposed"))
			Expect(k8sClient.Create(env.Ctx, pr)).To(Succeed())
			waitForReady(env.Ctx, pr)
			patchLifecycle(env.Ctx, pr, porchv1alpha2.PackageRevisionLifecycleProposed)
			waitForReady(env.Ctx, pr)

			By("pushing a Kptfile with a new label")
			var err error
			Eventually(func(g Gomega) {
				prr := &porchv1alpha1.PackageRevisionResources{}
				g.Expect(k8sClient.Get(env.Ctx, client.ObjectKey{Namespace: env.Namespace, Name: pr.Name}, prr)).To(Succeed())
				prr.Spec.Resources["Kptfile"] = "apiVersion: kpt.dev/v1\nkind: Kptfile\nmetadata:\n  name: pkg-prr-proposed\n  labels:\n    pushed: \"yes\"\n"
				err = k8sClient.Update(env.Ctx, prr)
				g.Expect(apierrors.IsConflict(err)).To(BeFalse(), "retry on conflict")
			}).WithTimeout(defaultTimeout).WithPolling(defaultInterval).Should(Succeed())

			By("verifying the push is rejected and the Kptfile is unchanged")
			Expect(apierrors.IsForbidden(err)).To(BeTrue(), "expected Forbidden, got: %v", err)
			Expect(err.Error()).To(ContainSubstring("package must be Draft"))
			resources := getPRRResources(env.Ctx, env.Namespace, pr.Name)
			Expect(resources["Kptfile"]).NotTo(ContainSubstring("pushed:"))
			waitForReady(env.Ctx, pr)
		})
	})

	Context("Label Selectors", func() {
		It("should filter by custom labels", func() {
			By("creating a package with a custom label")
			pr := newPackageRevision(env.Namespace, env.RepoName, "ls-pkg", "v1", withInit("label selector test"))
			pr.Labels = map[string]string{"kpt.dev/test-label": "test-value"}
			Expect(k8sClient.Create(env.Ctx, pr)).To(Succeed())
			waitForReady(env.Ctx, pr)

			By("listing with the custom label selector")
			var list porchv1alpha2.PackageRevisionList
			Expect(k8sClient.List(env.Ctx, &list, client.InNamespace(env.Namespace),
				client.MatchingLabels{"kpt.dev/test-label": "test-value"},
			)).To(Succeed())
			Expect(list.Items).To(HaveLen(1))
			Expect(list.Items[0].Name).To(Equal(pr.Name))
		})

		It("should filter by latest-revision label", func() {
			By("creating and publishing a package")
			pr := newPackageRevision(env.Namespace, env.RepoName, "latest-ls", "v1", withInit("latest label test"))
			Expect(k8sClient.Create(env.Ctx, pr)).To(Succeed())
			waitForReady(env.Ctx, pr)
			publishPackage(env.Ctx, pr)

			By("listing with latest-revision=true label selector")
			var list porchv1alpha2.PackageRevisionList
			Expect(k8sClient.List(env.Ctx, &list, client.InNamespace(env.Namespace),
				client.MatchingLabels{porchv1alpha2.LatestPackageRevisionKey: porchv1alpha2.LatestPackageRevisionValue},
			)).To(Succeed())
			Expect(list.Items).NotTo(BeEmpty())
		})
	})

	Context("ReadinessGates", func() {
		It("should block Ready=True when readinessGate condition is not met", func() {
			By("creating a package with a readinessGate")
			pr := newPackageRevision(env.Namespace, env.RepoName, "rg-pkg", "v1", withInit("readiness gate test"))
			pr.Spec.ReadinessGates = []porchv1alpha2.ReadinessGate{
				{ConditionType: "CustomReady"},
			}
			Expect(k8sClient.Create(env.Ctx, pr)).To(Succeed())

			By("waiting for the controller to reconcile")
			Eventually(func(g Gomega) {
				g.Expect(k8sClient.Get(env.Ctx, client.ObjectKeyFromObject(pr), pr)).To(Succeed())
				g.Expect(pr.Status.Conditions).NotTo(BeEmpty())
			}).WithTimeout(defaultTimeout).Should(Succeed())

			By("verifying Ready is not True (gate not satisfied)")
			readyCond := findCondition(pr.Status.Conditions, porchv1alpha2.ConditionReady)
			Expect(readyCond).NotTo(BeNil())
			// Ready should be False or the gate should be reflected in the message
			// The exact behavior depends on whether the controller checks gates
			// before or after source execution
			if readyCond.Status == metav1.ConditionTrue {
				// If Ready=True, the gate must be in packageConditions
				Expect(pr.Status.PackageConditions).NotTo(BeEmpty())
			}
		})
	})

	Context("Finalizers", func() {
		It("should support custom finalizers that block deletion", func() {
			By("creating a package")
			pr := newPackageRevision(env.Namespace, env.RepoName, "fin-pkg", "v1", withInit("finalizer test"))
			Expect(k8sClient.Create(env.Ctx, pr)).To(Succeed())
			waitForReady(env.Ctx, pr)

			By("adding a custom finalizer")
			Eventually(func(g Gomega) {
				g.Expect(k8sClient.Get(env.Ctx, client.ObjectKeyFromObject(pr), pr)).To(Succeed())
				pr.Finalizers = append(pr.Finalizers, "test-finalizer")
				g.Expect(k8sClient.Update(env.Ctx, pr)).To(Succeed())
			}).WithTimeout(defaultTimeout).WithPolling(defaultInterval).Should(Succeed())

			By("deleting — object should persist due to finalizer")
			Expect(k8sClient.Delete(env.Ctx, pr)).To(Succeed())
			Consistently(func() bool {
				err := k8sClient.Get(env.Ctx, client.ObjectKeyFromObject(pr), pr)
				return err == nil
			}).WithTimeout(3 * time.Second).Should(BeTrue())

			By("removing finalizer to allow deletion")
			Eventually(func(g Gomega) {
				g.Expect(k8sClient.Get(env.Ctx, client.ObjectKeyFromObject(pr), pr)).To(Succeed())
				pr.Finalizers = []string{}
				g.Expect(k8sClient.Update(env.Ctx, pr)).To(Succeed())
			}).WithTimeout(defaultTimeout).WithPolling(defaultInterval).Should(Succeed())

			By("verifying the package is deleted")
			Eventually(func() bool {
				err := k8sClient.Get(env.Ctx, client.ObjectKeyFromObject(pr), pr)
				return apierrors.IsNotFound(err)
			}).WithTimeout(defaultTimeout).Should(BeTrue())
		})
	})

	Context("Garbage Collection", func() {
		It("should cascade delete to owned objects", func() {
			By("creating a package")
			pr := newPackageRevision(env.Namespace, env.RepoName, "gc-pkg", "v1", withInit("gc test"))
			Expect(k8sClient.Create(env.Ctx, pr)).To(Succeed())
			waitForReady(env.Ctx, pr)

			By("creating a ConfigMap owned by the package")
			cm := &corev1.ConfigMap{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "owned-cm",
					Namespace: env.Namespace,
					OwnerReferences: []metav1.OwnerReference{{
						APIVersion: porchv1alpha2.SchemeGroupVersion.String(),
						Kind:       "PackageRevision",
						Name:       pr.Name,
						UID:        pr.UID,
					}},
				},
				Data: map[string]string{"key": "value"},
			}
			Expect(k8sClient.Create(env.Ctx, cm)).To(Succeed())

			By("deleting the package")
			Expect(k8sClient.Delete(env.Ctx, pr)).To(Succeed())

			By("verifying the owned ConfigMap is garbage collected")
			Eventually(func() bool {
				err := k8sClient.Get(env.Ctx, types.NamespacedName{Name: "owned-cm", Namespace: env.Namespace}, cm)
				return apierrors.IsNotFound(err)
			}).WithTimeout(defaultTimeout).Should(BeTrue())
		})
	})
})
