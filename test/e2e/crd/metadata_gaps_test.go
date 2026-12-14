// Copyright 2026 The kpt Authors
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//	http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.
package crd

import (
	"fmt"
	"strings"
	"time"

	porchv1alpha1 "github.com/kptdev/porch/api/porch/v1alpha1"
	porchv1alpha2 "github.com/kptdev/porch/api/porch/v1alpha2"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// Reproductions for known gaps in the spec.packageMetadata contract.
// Each spec asserts the DESIRED behaviour, so it fails while the gap exists.
// They are labelled "gap" so they can be run (or excluded) on their own.
// gapTimeout bounds the wait for the desired behaviour, so a gap fails fast instead of
// waiting the full defaultTimeout.
const gapTimeout = 30 * time.Second

var _ = Describe("Metadata gaps", Ordered, ContinueOnFailure, Label("infra", "gap"), func() {
	var env *testEnv

	BeforeAll(func() {
		env = sharedEnv()
	})

	promotedKey := func(k string) string {
		return "porch.kpt.dev/kptfile-label__" + strings.ReplaceAll(k, "/", "__")
	}

	setLabels := func(pr *porchv1alpha2.PackageRevision, labels map[string]string) {
		Eventually(func(g Gomega) {
			g.Expect(k8sClient.Get(env.Ctx, client.ObjectKeyFromObject(pr), pr)).To(Succeed())
			pr.Spec.PackageMetadata = &porchv1alpha2.PackageMetadata{Labels: labels}
			g.Expect(k8sClient.Update(env.Ctx, pr)).To(Succeed())
		}).WithTimeout(defaultTimeout).WithPolling(defaultInterval).Should(Succeed())
	}

	newDraft := func(name string) *porchv1alpha2.PackageRevision {
		pr := newPackageRevision(env.Namespace, env.RepoName, name, "v1", withInit(name))
		Expect(k8sClient.Create(env.Ctx, pr)).To(Succeed())
		waitForReady(env.Ctx, pr)
		waitForRendered(env.Ctx, pr)
		return pr
	}

	Context("Edit followed by an immediate lifecycle change", func() {
		// Gap: the webhook accepts a Draft edit, then the lifecycle moves to Proposed before the
		// reconciler syncs it. Sync and render are Draft-only, so the edit may never reach the Kptfile.
		// Desired: either the lifecycle change is rejected while an edit is unsynced, or the edit
		// still reaches the Kptfile. Timing-dependent: repeat to raise the chance of hitting the race.
		It("should not accept an edit that never reaches the Kptfile", func() {
			for i := 0; i < 5; i++ {
				name := fmt.Sprintf("gap-edit-propose-%d", i)
				By("creating draft " + name)
				pr := newDraft(name)

				By("editing spec.packageMetadata then proposing straight away")
				setLabels(pr, map[string]string{"edited": "yes"})
				Expect(k8sClient.Get(env.Ctx, client.ObjectKeyFromObject(pr), pr)).To(Succeed())
				pr.Spec.Lifecycle = porchv1alpha2.PackageRevisionLifecycleProposed
				err := k8sClient.Update(env.Ctx, pr)
				if apierrors.IsForbidden(err) || apierrors.IsInvalid(err) {
					continue // desired: change rejected while the edit is unsynced
				}
				Expect(err).NotTo(HaveOccurred())

				By("verifying the edit reaches the Kptfile")
				Eventually(func(g Gomega) {
					resources := getPRRResources(env.Ctx, env.Namespace, pr.Name)
					g.Expect(resources["Kptfile"]).To(ContainSubstring("edited: "))
				}).WithTimeout(defaultTimeout).WithPolling(defaultInterval).Should(Succeed(),
					"edit accepted on the CR but never written to the Kptfile (%s)", name)

				By("verifying the package does not wedge in Proposed")
				Eventually(func(g Gomega) {
					g.Expect(k8sClient.Get(env.Ctx, client.ObjectKeyFromObject(pr), pr)).To(Succeed())
					g.Expect(pr.Status.Conditions).To(ContainElement(SatisfyAll(
						HaveField("Type", Equal(porchv1alpha2.ConditionReady)),
						HaveField("Status", Equal(metav1.ConditionTrue)),
					)), "stuck Pending, render never runs for a non-Draft package: %s", readyConditionStatus(pr))
				}).WithTimeout(gapTimeout).WithPolling(defaultInterval).Should(Succeed())
			}
		})
	})

	Context("Clearing all labels", func() {
		// Clearing through the CR needs a JSON patch: a merge patch with {} is a no-op and null
		// means "unmanaged". Through a PRR push, KptfileToPackageMetadata returns nil when the
		// Kptfile has no labels and no annotations, so spec.packageMetadata is never cleared.
		It("should remove promoted labels when labels are cleared through the CR", func() {
			pr := newDraft("gap-clear-cr")
			setLabels(pr, map[string]string{"tier": "backend"})
			waitForMetadataRenderSettled(env.Ctx, pr)
			Eventually(func(g Gomega) {
				g.Expect(k8sClient.Get(env.Ctx, client.ObjectKeyFromObject(pr), pr)).To(Succeed())
				g.Expect(pr.Labels).To(HaveKey(promotedKey("tier")))
			}).WithTimeout(defaultTimeout).WithPolling(defaultInterval).Should(Succeed())

			By("clearing all labels with a JSON patch (a merge patch with {} is a no-op, and null means unmanaged)")
			patch := []byte(`[{"op":"replace","path":"/spec/packageMetadata/labels","value":{}}]`)
			Expect(k8sClient.Patch(env.Ctx, pr, client.RawPatch(types.JSONPatchType, patch))).To(Succeed())

			By("verifying the Kptfile and the promoted labels are cleared")
			Eventually(func(g Gomega) {
				resources := getPRRResources(env.Ctx, env.Namespace, pr.Name)
				g.Expect(resources["Kptfile"]).NotTo(ContainSubstring("tier: backend"))
			}).WithTimeout(gapTimeout).WithPolling(defaultInterval).Should(Succeed())
			Eventually(func(g Gomega) {
				g.Expect(k8sClient.Get(env.Ctx, client.ObjectKeyFromObject(pr), pr)).To(Succeed())
				g.Expect(pr.Labels).NotTo(HaveKey(promotedKey("tier")),
					"package still matches a label selector for a label it no longer has")
			}).WithTimeout(gapTimeout).WithPolling(defaultInterval).Should(Succeed())
		})

		It("should remove promoted labels when the last label is removed by a PRR push", func() {
			pr := newDraft("gap-clear-prr")
			setLabels(pr, map[string]string{"tier": "backend"})
			waitForMetadataRenderSettled(env.Ctx, pr)

			By("pushing a Kptfile without any labels")
			updatePRRResources(env.Ctx, env.Namespace, pr.Name, map[string]string{
				"Kptfile": "apiVersion: kpt.dev/v1\nkind: Kptfile\nmetadata:\n  name: gap-clear-prr\ninfo:\n  description: gap-clear-prr\n",
			})
			waitForRendered(env.Ctx, pr)

			Eventually(func(g Gomega) {
				g.Expect(k8sClient.Get(env.Ctx, client.ObjectKeyFromObject(pr), pr)).To(Succeed())
				g.Expect(pr.Labels).NotTo(HaveKey(promotedKey("tier")),
					"stale promoted label after the Kptfile lost its labels")
				g.Expect(pr.Spec.PackageMetadata == nil ||
					len(pr.Spec.PackageMetadata.Labels) == 0).To(BeTrue(),
					"stale spec.packageMetadata after the Kptfile lost its labels")
			}).WithTimeout(gapTimeout).WithPolling(defaultInterval).Should(Succeed())
		})
	})

	Context("Promoted label validation", func() {
		// Gap: validateLabelKeyValue rejects '.' in values, which Kubernetes allows.
		It("should promote a label whose value contains dots", func() {
			pr := newDraft("gap-dotted-value")
			setLabels(pr, map[string]string{"version": "1.2.3"})
			waitForMetadataRenderSettled(env.Ctx, pr)
			Eventually(func(g Gomega) {
				g.Expect(k8sClient.Get(env.Ctx, client.ObjectKeyFromObject(pr), pr)).To(Succeed())
				g.Expect(pr.Labels).To(HaveKeyWithValue(promotedKey("version"), "1.2.3"))
			}).WithTimeout(gapTimeout).WithPolling(defaultInterval).Should(Succeed())
		})

		// Gap: a key whose escaped form exceeds the 63-character name segment is not rejected by
		// validateLabelKeyValue, so the whole label apply is expected to fail on the API server.
		// Desired: the other, valid labels are still promoted.
		It("should still promote valid labels next to one that is too long", func() {
			pr := newDraft("gap-long-key")
			longKey := strings.Repeat("a", 60) // valid Kptfile key, 75 characters once promoted
			setLabels(pr, map[string]string{"keep": "yes", longKey: "v"})
			waitForMetadataRenderSettled(env.Ctx, pr)
			Eventually(func(g Gomega) {
				g.Expect(k8sClient.Get(env.Ctx, client.ObjectKeyFromObject(pr), pr)).To(Succeed())
				g.Expect(pr.Labels).To(HaveKeyWithValue(promotedKey("keep"), "yes"),
					"one over-long label stopped the others from being promoted")
			}).WithTimeout(gapTimeout).WithPolling(defaultInterval).Should(Succeed())
		})

		// Gap: '/' is escaped to '__', so these two keys map to the same promoted label.
		It("should not map two different keys to the same promoted label", func() {
			pr := newDraft("gap-collision")
			setLabels(pr, map[string]string{"a/b": "first", "a__b": "second"})
			waitForMetadataRenderSettled(env.Ctx, pr)
			Eventually(func(g Gomega) {
				g.Expect(k8sClient.Get(env.Ctx, client.ObjectKeyFromObject(pr), pr)).To(Succeed())
				// Either both are reported as distinct, or the collision is surfaced. Today one wins silently.
				promoted := 0
				for k := range pr.Labels {
					if strings.HasPrefix(k, "porch.kpt.dev/kptfile-label__a") {
						promoted++
					}
				}
				g.Expect(promoted).To(Equal(2), "two Kptfile labels collapsed into one promoted label")
			}).WithTimeout(gapTimeout).WithPolling(defaultInterval).Should(Succeed())
		})
	})

	Context("Whole-map replacement", func() {
		// Gap: a PRR push that removes all labels and annotations leaves spec.packageMetadata stale.
		// A later get-modify-update of the CR sends the stale labels back, and the whole-map sync
		// writes them into the Kptfile again. Desired: a label deleted in the Kptfile stays deleted.
		It("should not resurrect a label removed by a PRR push when the CR is edited later", func() {
			pr := newDraft("gap-resurrect")
			setLabels(pr, map[string]string{"tier": "backend"})
			waitForMetadataRenderSettled(env.Ctx, pr)

			By("pushing a Kptfile without labels or annotations")
			updatePRRResources(env.Ctx, env.Namespace, pr.Name, map[string]string{
				"Kptfile": "apiVersion: kpt.dev/v1\nkind: Kptfile\nmetadata:\n  name: gap-resurrect\ninfo:\n  description: gap-resurrect\n",
			})
			waitForRendered(env.Ctx, pr)
			Eventually(func(g Gomega) {
				resources := getPRRResources(env.Ctx, env.Namespace, pr.Name)
				g.Expect(resources["Kptfile"]).NotTo(ContainSubstring("tier: backend"))
			}).WithTimeout(defaultTimeout).WithPolling(defaultInterval).Should(Succeed())

			By("editing only an annotation with a normal get-modify-update")
			Eventually(func(g Gomega) {
				g.Expect(k8sClient.Get(env.Ctx, client.ObjectKeyFromObject(pr), pr)).To(Succeed())
				if pr.Spec.PackageMetadata == nil {
					pr.Spec.PackageMetadata = &porchv1alpha2.PackageMetadata{}
				}
				pr.Spec.PackageMetadata.Annotations = map[string]string{"owner": "team-a"}
				g.Expect(k8sClient.Update(env.Ctx, pr)).To(Succeed())
			}).WithTimeout(defaultTimeout).WithPolling(defaultInterval).Should(Succeed())

			By("waiting for the annotation edit to reach the Kptfile")
			Eventually(func(g Gomega) {
				resources := getPRRResources(env.Ctx, env.Namespace, pr.Name)
				g.Expect(resources["Kptfile"]).To(ContainSubstring("owner: team-a"))
			}).WithTimeout(defaultTimeout).WithPolling(defaultInterval).Should(Succeed())

			By("verifying the removed label did not come back")
			resources := getPRRResources(env.Ctx, env.Namespace, pr.Name)
			Expect(resources["Kptfile"]).NotTo(ContainSubstring("tier: backend"),
				"label deleted by the PRR push was written back by the CR sync")
		})

		// Gap: init packages carry config.kubernetes.io/local-config in the Kptfile annotations.
		// Replacing the annotations map on the CR deletes it, which changes how the package is deployed.
		// Desired: the key is preserved, or the edit is rejected.
		It("should not drop config.kubernetes.io/local-config when annotations are replaced", func() {
			pr := newDraft("gap-local-config")
			Eventually(func(g Gomega) {
				resources := getPRRResources(env.Ctx, env.Namespace, pr.Name)
				g.Expect(resources["Kptfile"]).To(ContainSubstring("config.kubernetes.io/local-config"))
			}).WithTimeout(defaultTimeout).WithPolling(defaultInterval).Should(Succeed())

			By("replacing the annotations map with a user-owned one")
			var updateErr error
			Eventually(func(g Gomega) {
				g.Expect(k8sClient.Get(env.Ctx, client.ObjectKeyFromObject(pr), pr)).To(Succeed())
				pr.Spec.PackageMetadata = &porchv1alpha2.PackageMetadata{
					Annotations: map[string]string{"owner": "team-a"},
				}
				updateErr = k8sClient.Update(env.Ctx, pr)
				g.Expect(apierrors.IsConflict(updateErr)).To(BeFalse(), "retry on conflict")
			}).WithTimeout(defaultTimeout).WithPolling(defaultInterval).Should(Succeed())
			if apierrors.IsForbidden(updateErr) || apierrors.IsInvalid(updateErr) {
				return // desired: the edit is rejected
			}
			Expect(updateErr).NotTo(HaveOccurred())

			By("waiting for the edit to reach the Kptfile")
			Eventually(func(g Gomega) {
				resources := getPRRResources(env.Ctx, env.Namespace, pr.Name)
				g.Expect(resources["Kptfile"]).To(ContainSubstring("owner: team-a"))
			}).WithTimeout(defaultTimeout).WithPolling(defaultInterval).Should(Succeed())

			By("verifying local-config is still set")
			resources := getPRRResources(env.Ctx, env.Namespace, pr.Name)
			Expect(resources["Kptfile"]).To(ContainSubstring("config.kubernetes.io/local-config"),
				"replacing the annotations map removed config.kubernetes.io/local-config from the Kptfile")
		})
	})

	Context("Recovery from a wedged propose", func() {
		// Checks whether moving a wedged Proposed package back to Draft lets it recover.
		It("should recover a wedged package by moving it back to Draft", func() {
			var wedged *porchv1alpha2.PackageRevision
			for i := 0; i < 5 && wedged == nil; i++ {
				pr := newDraft(fmt.Sprintf("gap-recover-%d", i))
				setLabels(pr, map[string]string{"edited": "yes"})
				patchLifecycle(env.Ctx, pr, porchv1alpha2.PackageRevisionLifecycleProposed)
				// Give a healthy package time to become Ready, then check.
				time.Sleep(10 * time.Second)
				Expect(k8sClient.Get(env.Ctx, client.ObjectKeyFromObject(pr), pr)).To(Succeed())
				if !isReady(pr) {
					wedged = pr
				}
			}
			if wedged == nil {
				Skip("could not reproduce the wedge in 5 attempts")
			}

			By("moving the wedged package back to Draft")
			patchLifecycle(env.Ctx, wedged, porchv1alpha2.PackageRevisionLifecycleDraft)
			Eventually(func(g Gomega) {
				g.Expect(k8sClient.Get(env.Ctx, client.ObjectKeyFromObject(wedged), wedged)).To(Succeed())
				g.Expect(isReady(wedged)).To(BeTrue(), "still stuck after moving back to Draft: %s", readyConditionStatus(wedged))
			}).WithTimeout(gapTimeout).WithPolling(defaultInterval).Should(Succeed())

			By("proposing again")
			patchLifecycle(env.Ctx, wedged, porchv1alpha2.PackageRevisionLifecycleProposed)
			Eventually(func(g Gomega) {
				g.Expect(k8sClient.Get(env.Ctx, client.ObjectKeyFromObject(wedged), wedged)).To(Succeed())
				g.Expect(isReady(wedged)).To(BeTrue(), "stuck after the second propose: %s", readyConditionStatus(wedged))
			}).WithTimeout(gapTimeout).WithPolling(defaultInterval).Should(Succeed())
		})
	})

	Context("Source operations and the main CR", Ordered, func() {
		var upV1, upV2 *porchv1alpha2.PackageRevision

		// createWithLabels creates a Draft, sets its labels, waits for the sync render and publishes it.
		createWithLabels := func(pr *porchv1alpha2.PackageRevision, labels map[string]string) {
			Expect(k8sClient.Create(env.Ctx, pr)).To(Succeed())
			waitForReady(env.Ctx, pr)
			waitForRendered(env.Ctx, pr)
			setLabels(pr, labels)
			waitForMetadataRenderSettled(env.Ctx, pr)
			publishPackage(env.Ctx, pr)
		}

		// expectConsistent checks that the Kptfile, spec.packageMetadata and the promoted labels agree on want.
		expectConsistent := func(pr *porchv1alpha2.PackageRevision, want map[string]string, what string) {
			Eventually(func(g Gomega) {
				g.Expect(k8sClient.Get(env.Ctx, client.ObjectKeyFromObject(pr), pr)).To(Succeed())
				resources := getPRRResources(env.Ctx, env.Namespace, pr.Name)
				for k, v := range want {
					g.Expect(resources["Kptfile"]).To(ContainSubstring(k+": "+v), "%s: Kptfile label %s", what, k)
					g.Expect(pr.Spec.PackageMetadata).NotTo(BeNil(), "%s: spec.packageMetadata", what)
					g.Expect(pr.Spec.PackageMetadata.Labels).To(HaveKeyWithValue(k, v), "%s: spec label %s", what, k)
					g.Expect(pr.Labels).To(HaveKeyWithValue(promotedKey(k), v), "%s: promoted label %s", what, k)
				}
			}).WithTimeout(gapTimeout).WithPolling(defaultInterval).Should(Succeed())
		}

		BeforeAll(func() {
			By("publishing upstream v1 with labels")
			upV1 = newPackageRevision(env.Namespace, env.RepoName, "gap-up", "v1", withInit("gap-up"))
			createWithLabels(upV1, map[string]string{"team": "a", "shared": "up1"})

			By("publishing upstream v2 with changed labels")
			upV2 = newPackageRevision(env.Namespace, env.RepoName, "gap-up", "v2", withCopyFrom(upV1.Name))
			createWithLabels(upV2, map[string]string{"team": "a", "shared": "up2", "added": "up"})
		})

		It("should carry labels on a copy", func() {
			cp := newPackageRevision(env.Namespace, env.RepoName, "gap-up", "copy", withCopyFrom(upV1.Name))
			Expect(k8sClient.Create(env.Ctx, cp)).To(Succeed())
			waitForReady(env.Ctx, cp)
			expectConsistent(cp, map[string]string{"team": "a", "shared": "up1"}, "copy")
		})

		It("should carry upstream labels on a clone", func() {
			cl := newPackageRevision(env.Namespace, env.RepoName, "gap-clone", "v1", withCloneFromRef(upV1.Name))
			Expect(k8sClient.Create(env.Ctx, cl)).To(Succeed())
			waitForReady(env.Ctx, cl)
			expectConsistent(cl, map[string]string{"team": "a", "shared": "up1"}, "clone")
		})

		// Whole-map replacement at create time: the upstream labels are removed from the clone.
		// Recorded so the contract can state it; the assertion is on consistency only.
		It("should keep the Kptfile and CR consistent when labels are set on a clone at create time", func() {
			cl := newPackageRevision(env.Namespace, env.RepoName, "gap-clone-set", "v1", withCloneFromRef(upV1.Name))
			cl.Spec.PackageMetadata = &porchv1alpha2.PackageMetadata{Labels: map[string]string{"env": "prod"}}
			Expect(k8sClient.Create(env.Ctx, cl)).To(Succeed())
			waitForReady(env.Ctx, cl)
			expectConsistent(cl, map[string]string{"env": "prod"}, "clone with create-time labels")
			resources := getPRRResources(env.Ctx, env.Namespace, cl.Name)
			AddReportEntry("clone with create-time labels: upstream labels kept in Kptfile",
				strings.Contains(resources["Kptfile"], "team: a"))
		})

		It("should merge labels on upgrade and keep the CR consistent", func() {
			By("cloning v1 and adding a local label")
			down := newPackageRevision(env.Namespace, env.RepoName, "gap-down", "v1", withCloneFromRef(upV1.Name))
			Expect(k8sClient.Create(env.Ctx, down)).To(Succeed())
			waitForReady(env.Ctx, down)
			waitForRendered(env.Ctx, down)
			setLabels(down, map[string]string{"team": "a", "shared": "up1", "local": "down"})
			waitForMetadataRenderSettled(env.Ctx, down)
			publishPackage(env.Ctx, down)

			By("upgrading to v2")
			upg := newPackageRevision(env.Namespace, env.RepoName, "gap-down", "v2",
				withUpgrade(upV1.Name, upV2.Name, down.Name))
			Expect(k8sClient.Create(env.Ctx, upg)).To(Succeed())
			waitForReady(env.Ctx, upg)
			resources := getPRRResources(env.Ctx, env.Namespace, upg.Name)
			AddReportEntry("upgraded Kptfile", resources["Kptfile"])
			expectConsistent(upg, map[string]string{"local": "down", "shared": "up2", "added": "up"}, "upgrade")
		})

		It("should give the main CR the published labels and promote them", func() {
			main := &porchv1alpha2.PackageRevision{}
			key := client.ObjectKey{Namespace: env.Namespace, Name: crdName(env.RepoName, "gap-up", "main")}
			Eventually(func(g Gomega) {
				g.Expect(k8sClient.Get(env.Ctx, key, main)).To(Succeed())
				g.Expect(main.Spec.PackageMetadata).NotTo(BeNil())
				g.Expect(main.Spec.PackageMetadata.Labels).To(HaveKeyWithValue("shared", "up2"),
					"main CR spec should track the latest published revision")
			}).WithTimeout(gapTimeout).WithPolling(defaultInterval).Should(Succeed())
			AddReportEntry("main CR labels", main.Labels)
			Eventually(func(g Gomega) {
				g.Expect(k8sClient.Get(env.Ctx, key, main)).To(Succeed())
				g.Expect(main.Labels).To(HaveKeyWithValue(promotedKey("shared"), "up2"),
					"main CR has no or stale promoted labels, so label selectors miss it or match old values")
			}).WithTimeout(gapTimeout).WithPolling(defaultInterval).Should(Succeed())
		})
	})

	Context("v1alpha1 PRR push to a Proposed package", func() {
		// Gap: the shared v1alpha1 PRR API accepts pushes to Proposed v1alpha2 packages, but render
		// and the Kptfile-to-CR mirror are Draft-only. A Kptfile label change on a Proposed package
		// bypasses the Draft-only packageMetadata rule (#1437).
		// Desired: the push is rejected, or the CR and promoted labels follow and the package stays Ready.
		It("should not change Kptfile metadata on a Proposed package behind the CR's back", func() {
			pr := newDraft("gap-prr-proposed")
			patchLifecycle(env.Ctx, pr, porchv1alpha2.PackageRevisionLifecycleProposed)
			waitForReady(env.Ctx, pr)

			By("pushing a Kptfile with a new label through the v1alpha1 PRR API")
			var pushErr error
			Eventually(func(g Gomega) {
				prr := &porchv1alpha1.PackageRevisionResources{}
				g.Expect(k8sClient.Get(env.Ctx, client.ObjectKey{Namespace: env.Namespace, Name: pr.Name}, prr)).To(Succeed())
				prr.Spec.Resources["Kptfile"] = "apiVersion: kpt.dev/v1\nkind: Kptfile\nmetadata:\n  name: gap-prr-proposed\n  labels:\n    pushed: \"yes\"\ninfo:\n  description: gap-prr-proposed\n"
				pushErr = k8sClient.Update(env.Ctx, prr)
				g.Expect(apierrors.IsConflict(pushErr)).To(BeFalse(), "retry on conflict")
			}).WithTimeout(defaultTimeout).WithPolling(defaultInterval).Should(Succeed())
			if apierrors.IsForbidden(pushErr) || apierrors.IsInvalid(pushErr) {
				return // desired: rejected on a non-Draft package
			}
			Expect(pushErr).NotTo(HaveOccurred())
			resources := getPRRResources(env.Ctx, env.Namespace, pr.Name)
			AddReportEntry("Kptfile after push to Proposed", resources["Kptfile"])

			By("verifying the CR and promoted labels follow, and the package stays Ready")
			Eventually(func(g Gomega) {
				g.Expect(k8sClient.Get(env.Ctx, client.ObjectKeyFromObject(pr), pr)).To(Succeed())
				g.Expect(pr.Spec.PackageMetadata).NotTo(BeNil(), "spec.packageMetadata not updated")
				g.Expect(pr.Spec.PackageMetadata.Labels).To(HaveKeyWithValue("pushed", "yes"),
					"Kptfile changed on a Proposed package but spec.packageMetadata did not follow")
				g.Expect(pr.Labels).To(HaveKeyWithValue(promotedKey("pushed"), "yes"),
					"Kptfile changed on a Proposed package but the promoted labels did not follow")
				g.Expect(isReady(pr)).To(BeTrue(), "not Ready after the push: %s", readyConditionStatus(pr))
			}).WithTimeout(gapTimeout).WithPolling(defaultInterval).Should(Succeed())
		})
	})

	Context("Create as Proposed with packageMetadata", func() {
		// Gap: sync is Draft-only, so metadata set on a package created as Proposed may never
		// reach the Kptfile. Desired: rejected at create, or written to the Kptfile.
		It("should not accept create-time metadata that never reaches the Kptfile", func() {
			pr := newPackageRevision(env.Namespace, env.RepoName, "gap-create-proposed", "v1", withInit("gap-create-proposed"))
			pr.Spec.Lifecycle = porchv1alpha2.PackageRevisionLifecycleProposed
			pr.Spec.PackageMetadata = &porchv1alpha2.PackageMetadata{Labels: map[string]string{"created": "proposed"}}
			err := k8sClient.Create(env.Ctx, pr)
			if apierrors.IsForbidden(err) || apierrors.IsInvalid(err) {
				return // desired: rejected at create
			}
			Expect(err).NotTo(HaveOccurred())
			waitForReady(env.Ctx, pr)
			Eventually(func(g Gomega) {
				resources := getPRRResources(env.Ctx, env.Namespace, pr.Name)
				g.Expect(resources["Kptfile"]).To(ContainSubstring("created: proposed"),
					"create-time metadata on a Proposed package exists on the CR only")
			}).WithTimeout(gapTimeout).WithPolling(defaultInterval).Should(Succeed())
		})
	})

	Context("Size limits", func() {
		// Gap: nothing bounds spec.packageMetadata. Each accepted edit is a git commit.
		// Desired: an oversized edit is rejected at admission.
		It("should reject an oversized spec.packageMetadata", func() {
			pr := newDraft("gap-size")
			var err error
			Eventually(func(g Gomega) {
				g.Expect(k8sClient.Get(env.Ctx, client.ObjectKeyFromObject(pr), pr)).To(Succeed())
				pr.Spec.PackageMetadata = &porchv1alpha2.PackageMetadata{
					Annotations: map[string]string{"blob": strings.Repeat("x", 512*1024)},
				}
				err = k8sClient.Update(env.Ctx, pr)
				g.Expect(apierrors.IsConflict(err)).To(BeFalse(), "retry on conflict")
			}).WithTimeout(defaultTimeout).WithPolling(defaultInterval).Should(Succeed())
			Expect(err).To(HaveOccurred(), "a 512 KiB annotation was accepted and will be committed to git")
		})
	})
})

func isReady(pr *porchv1alpha2.PackageRevision) bool {
	for _, c := range pr.Status.Conditions {
		if c.Type == porchv1alpha2.ConditionReady {
			return c.Status == metav1.ConditionTrue && c.ObservedGeneration == pr.Generation
		}
	}
	return false
}
