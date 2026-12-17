package packagerevision

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/kptdev/porch/api/porch/key"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"

	kptfilev1 "github.com/kptdev/kpt/api/kptfile/v1"
	porchv1alpha2 "github.com/kptdev/porch/api/porch/v1alpha2"
	mockclient "github.com/kptdev/porch/test/mockery/mocks/external/sigs.k8s.io/controller-runtime/pkg/client"
	mockrepository "github.com/kptdev/porch/test/mockery/mocks/porch/pkg/repository"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

func captureStatusPatch(t *testing.T, mockClient *mockclient.MockClient) *porchv1alpha2.PackageRevisionStatus {
	t.Helper()
	var captured porchv1alpha2.PackageRevisionStatus
	mockStatusWriter := mockclient.NewMockSubResourceWriter(t)
	mockStatusWriter.EXPECT().Patch(mock.Anything, mock.AnythingOfType("*v1alpha2.PackageRevision"), mock.Anything, mock.Anything, mock.Anything).
		Run(func(_ context.Context, obj client.Object, _ client.Patch, _ ...client.SubResourcePatchOption) {
			captured = obj.(*porchv1alpha2.PackageRevision).Status
		}).Return(nil)
	mockClient.EXPECT().Status().Return(mockStatusWriter)
	return &captured
}

func basePR() *porchv1alpha2.PackageRevision {
	return &porchv1alpha2.PackageRevision{
		ObjectMeta: metav1.ObjectMeta{
			Name:       "test-pr",
			Namespace:  "default",
			Generation: 3,
		},
		Status: porchv1alpha2.PackageRevisionStatus{
			CreationSource: "init",
		},
	}
}

func TestUpdateStatusBasic(t *testing.T) {
	mockClient := mockclient.NewMockClient(t)
	captured := captureStatusPatch(t, mockClient)

	r := &PackageRevisionReconciler{Client: mockClient}
	pr := basePR()

	r.updateStatus(t.Context(), pr, nil, "clone", "",
		readyCondition(pr.Generation, metav1.ConditionTrue, porchv1alpha2.ReasonReady, ""),
	)

	assert.Equal(t, int64(3), captured.ObservedGeneration)
	assert.Equal(t, "clone", captured.CreationSource)
	assert.Len(t, captured.Conditions, 1)
	assert.Equal(t, porchv1alpha2.ConditionReady, captured.Conditions[0].Type)
}

func TestUpdateStatusPreservesCreationSource(t *testing.T) {
	mockClient := mockclient.NewMockClient(t)
	captured := captureStatusPatch(t, mockClient)

	r := &PackageRevisionReconciler{Client: mockClient}
	pr := basePR()

	r.updateStatus(t.Context(), pr, nil, "", "",
		readyCondition(pr.Generation, metav1.ConditionTrue, porchv1alpha2.ReasonReady, ""),
	)

	assert.Equal(t, "init", captured.CreationSource)
}

func TestUpdateStatusPreservesLastSubpackageOperationHash(t *testing.T) {
	mockClient := mockclient.NewMockClient(t)
	captured := captureStatusPatch(t, mockClient)

	r := &PackageRevisionReconciler{Client: mockClient}
	pr := basePR()
	pr.Status.LastSubpackageOperationHash = "sha256:existing-hash"

	// Passing "" should fall back to the existing hash on the PR.
	r.updateStatus(t.Context(), pr, nil, "", "",
		readyCondition(pr.Generation, metav1.ConditionTrue, porchv1alpha2.ReasonReady, ""),
	)

	assert.Equal(t, "sha256:existing-hash", captured.LastSubpackageOperationHash)
}

func TestUpdateStatusSetsExplicitLastSubpackageOperationHash(t *testing.T) {
	mockClient := mockclient.NewMockClient(t)
	captured := captureStatusPatch(t, mockClient)

	r := &PackageRevisionReconciler{Client: mockClient}
	pr := basePR()
	pr.Status.LastSubpackageOperationHash = "sha256:old-hash"

	// Passing a non-empty hash should override the existing one.
	r.updateStatus(t.Context(), pr, nil, "", "sha256:new-hash",
		readyCondition(pr.Generation, metav1.ConditionTrue, porchv1alpha2.ReasonReady, ""),
	)

	assert.Equal(t, "sha256:new-hash", captured.LastSubpackageOperationHash)
}

func TestUpdateStatusWithPublishedContent(t *testing.T) {
	mockClient := mockclient.NewMockClient(t)
	captured := captureStatusPatch(t, mockClient)

	content := mockrepository.NewMockPackageContent(t)
	content.EXPECT().Lifecycle(mock.Anything).Return("Published")
	content.EXPECT().Key().Return(key.PackageRevisionKey{
		PkgKey:        key.PackageKey{},
		WorkspaceName: "ws",
		Revision:      5,
	})
	commitTime := time.Date(2025, 7, 1, 12, 0, 0, 0, time.UTC)
	content.EXPECT().GetCommitInfo().Return(commitTime, "user@example.com")
	content.EXPECT().GetLock(mock.Anything).Return(kptfilev1.Upstream{}, kptfilev1.Locator{}, nil)
	content.EXPECT().GetUpstreamLock(mock.Anything).Return(kptfilev1.Upstream{}, kptfilev1.Locator{}, nil)
	content.EXPECT().GetResourceContents(mock.Anything).Return(map[string]string{"Kptfile": "abc", "cm.yaml": "defgh"}, nil)

	r := &PackageRevisionReconciler{Client: mockClient}
	pr := basePR()

	r.updateStatus(t.Context(), pr, content, "", "",
		readyCondition(pr.Generation, metav1.ConditionTrue, porchv1alpha2.ReasonReady, ""),
	)

	assert.Equal(t, 5, captured.Revision)
	assert.Equal(t, "user@example.com", captured.PublishedBy)
	assert.NotNil(t, captured.PublishedAt)
	assert.Equal(t, int64(8), captured.ResourcesSizeBytes)
}

func TestUpdateStatusWithDraftContent(t *testing.T) {
	mockClient := mockclient.NewMockClient(t)
	captured := captureStatusPatch(t, mockClient)

	content := mockrepository.NewMockPackageContent(t)
	content.EXPECT().Lifecycle(mock.Anything).Return("Draft")
	content.EXPECT().GetLock(mock.Anything).Return(kptfilev1.Upstream{}, kptfilev1.Locator{}, nil)
	content.EXPECT().GetUpstreamLock(mock.Anything).Return(kptfilev1.Upstream{}, kptfilev1.Locator{}, nil)
	content.EXPECT().GetResourceContents(mock.Anything).Return(map[string]string{"Kptfile": "draft-content"}, nil)

	r := &PackageRevisionReconciler{Client: mockClient}
	pr := basePR()

	r.updateStatus(t.Context(), pr, content, "", "")

	assert.Equal(t, 0, captured.Revision)
	assert.Empty(t, captured.PublishedBy)
	assert.Nil(t, captured.PublishedAt)
	assert.Equal(t, int64(13), captured.ResourcesSizeBytes)
}

func TestUpdateRenderStatusInProgress(t *testing.T) {
	mockClient := mockclient.NewMockClient(t)
	captured := captureStatusPatch(t, mockClient)

	r := &PackageRevisionReconciler{Client: mockClient}
	pr := basePR()
	pr.Status.ObservedPrrResourceVersion = "old-version"

	r.updateRenderStatus(t.Context(), pr, "v1", "",
		renderedCondition(pr.Generation, metav1.ConditionUnknown, porchv1alpha2.ReasonPending, "rendering"),
	)

	assert.Equal(t, "v1", captured.RenderingPrrResourceVersion)
	assert.Equal(t, "old-version", captured.ObservedPrrResourceVersion) // preserved
	assert.Len(t, captured.Conditions, 1)
	assert.Equal(t, metav1.ConditionUnknown, captured.Conditions[0].Status)
}

func TestUpdateRenderStatusComplete(t *testing.T) {
	mockClient := mockclient.NewMockClient(t)
	captured := captureStatusPatch(t, mockClient)

	r := &PackageRevisionReconciler{Client: mockClient}
	pr := basePR()

	r.updateRenderStatus(t.Context(), pr, "", "v1",
		renderedCondition(pr.Generation, metav1.ConditionTrue, porchv1alpha2.ReasonRendered, ""),
	)

	assert.Empty(t, captured.RenderingPrrResourceVersion)
	assert.Equal(t, "v1", captured.ObservedPrrResourceVersion)
	assert.Equal(t, metav1.ConditionTrue, captured.Conditions[0].Status)
}

func TestRefreshRenderedGenerationBumpsStale(t *testing.T) {
	mockClient := mockclient.NewMockClient(t)
	captured := captureStatusPatch(t, mockClient)

	r := &PackageRevisionReconciler{Client: mockClient}
	pr := basePR()
	pr.Generation = 5
	originalTime := metav1.NewTime(time.Date(2025, 6, 1, 10, 0, 0, 0, time.UTC))
	pr.Status.RenderingPrrResourceVersion = "prev-render-version"
	pr.Status.Conditions = []metav1.Condition{
		{
			Type:               porchv1alpha2.ConditionRendered,
			Status:             metav1.ConditionTrue,
			ObservedGeneration: 2,
			Reason:             porchv1alpha2.ReasonRendered,
			Message:            "render complete",
			LastTransitionTime: originalTime,
		},
	}

	r.refreshRenderedGeneration(t.Context(), pr)

	assert.Len(t, captured.Conditions, 1)
	assert.Equal(t, porchv1alpha2.ConditionRendered, captured.Conditions[0].Type)
	assert.Equal(t, metav1.ConditionTrue, captured.Conditions[0].Status)
	assert.Equal(t, int64(5), captured.Conditions[0].ObservedGeneration)
	// Verify existing fields are preserved, not overwritten.
	assert.Equal(t, porchv1alpha2.ReasonRendered, captured.Conditions[0].Reason)
	assert.Equal(t, "render complete", captured.Conditions[0].Message)
	assert.Equal(t, originalTime, captured.Conditions[0].LastTransitionTime)
	// Verify renderingPrrResourceVersion is preserved.
	assert.Equal(t, "prev-render-version", captured.RenderingPrrResourceVersion)
}

func TestRefreshRenderedGenerationSkipsWhenCurrent(t *testing.T) {
	mockClient := mockclient.NewMockClient(t)
	// No Status().Patch expected — should be a no-op.

	r := &PackageRevisionReconciler{Client: mockClient}
	pr := basePR()
	pr.Generation = 3
	pr.Status.Conditions = []metav1.Condition{
		{Type: porchv1alpha2.ConditionRendered, Status: metav1.ConditionTrue, ObservedGeneration: 3},
	}

	r.refreshRenderedGeneration(t.Context(), pr)
}

func TestRefreshRenderedGenerationSkipsWhenNotTrue(t *testing.T) {
	mockClient := mockclient.NewMockClient(t)
	// No Status().Patch expected — Rendered is False, not our concern.

	r := &PackageRevisionReconciler{Client: mockClient}
	pr := basePR()
	pr.Generation = 5
	pr.Status.Conditions = []metav1.Condition{
		{Type: porchv1alpha2.ConditionRendered, Status: metav1.ConditionFalse, ObservedGeneration: 2},
	}

	r.refreshRenderedGeneration(t.Context(), pr)
}

func TestSetRenderFailed(t *testing.T) {
	mockClient := mockclient.NewMockClient(t)

	// setRenderFailed now makes two status patches: Rendered=False then Ready=False
	var renderPatch porchv1alpha2.PackageRevisionStatus
	mockStatusWriter := mockclient.NewMockSubResourceWriter(t)
	mockStatusWriter.EXPECT().Patch(mock.Anything, mock.AnythingOfType("*v1alpha2.PackageRevision"), mock.Anything, mock.Anything, mock.Anything).
		Run(func(_ context.Context, obj client.Object, _ client.Patch, _ ...client.SubResourcePatchOption) {
			renderPatch = obj.(*porchv1alpha2.PackageRevision).Status
		}).Return(nil).Once()
	mockStatusWriter.EXPECT().Patch(mock.Anything, mock.AnythingOfType("*v1alpha2.PackageRevision"), mock.Anything, mock.Anything, mock.Anything).
		Return(nil).Once()
	mockClient.EXPECT().Status().Return(mockStatusWriter).Times(2)

	r := &PackageRevisionReconciler{Client: mockClient}
	pr := basePR()
	pr.Status.ObservedPrrResourceVersion = "prev"

	r.setRenderFailed(t.Context(), pr, assert.AnError)

	assert.Empty(t, renderPatch.RenderingPrrResourceVersion)
	assert.Equal(t, "prev", renderPatch.ObservedPrrResourceVersion) // preserved
	assert.Equal(t, metav1.ConditionFalse, renderPatch.Conditions[0].Status)
	assert.Equal(t, porchv1alpha2.ReasonRenderFailed, renderPatch.Conditions[0].Reason)
}

func TestUpdateKptfileFields(t *testing.T) {
	mockClient := mockclient.NewMockClient(t)

	var specPatch porchv1alpha2.PackageRevisionSpec
	var statusPatch porchv1alpha2.PackageRevisionStatus

	// Get for generation check
	mockClient.EXPECT().Get(mock.Anything, mock.Anything, mock.AnythingOfType("*v1alpha2.PackageRevision"), mock.Anything).
		Run(func(_ context.Context, _ client.ObjectKey, obj client.Object, _ ...client.GetOption) {
			*obj.(*porchv1alpha2.PackageRevision) = *basePR()
		}).Return(nil).Maybe()

	// Spec apply (Patch on the object)
	mockClient.EXPECT().Patch(mock.Anything, mock.AnythingOfType("*v1alpha2.PackageRevision"), mock.Anything, mock.Anything, mock.Anything).
		Run(func(_ context.Context, obj client.Object, _ client.Patch, _ ...client.PatchOption) {
			specPatch = obj.(*porchv1alpha2.PackageRevision).Spec
		}).Return(nil)

	// Status apply
	mockStatusWriter := mockclient.NewMockSubResourceWriter(t)
	mockStatusWriter.EXPECT().Patch(mock.Anything, mock.AnythingOfType("*v1alpha2.PackageRevision"), mock.Anything, mock.Anything, mock.Anything).
		Run(func(_ context.Context, obj client.Object, _ client.Patch, _ ...client.SubResourcePatchOption) {
			statusPatch = obj.(*porchv1alpha2.PackageRevision).Status
		}).Return(nil)
	mockClient.EXPECT().Status().Return(mockStatusWriter)

	r := &PackageRevisionReconciler{Client: mockClient}
	pr := basePR()

	kf := kptfilev1.KptFile{
		Info: &kptfilev1.PackageInfo{
			ReadinessGates: []kptfilev1.ReadinessGate{{ConditionType: "Ready"}},
		},
		Status: &kptfilev1.Status{
			Conditions: []kptfilev1.Condition{
				{Type: "Ready", Status: kptfilev1.ConditionTrue, Reason: "AllGood"},
			},
		},
	}

	r.updateKptfileFields(t.Context(), pr, kf)

	assert.Len(t, specPatch.ReadinessGates, 1)
	assert.Equal(t, "Ready", specPatch.ReadinessGates[0].ConditionType)
	assert.Nil(t, specPatch.PackageMetadata) // no labels/annotations set on KptFile
	assert.Len(t, statusPatch.PackageConditions, 1)
	assert.Equal(t, "Ready", statusPatch.PackageConditions[0].Type)
}

func TestUpdateKptfileFieldsSkipsWhenEmpty(t *testing.T) {
	mockClient := mockclient.NewMockClient(t)
	// No Patch or Status calls expected — should be a no-op.

	r := &PackageRevisionReconciler{Client: mockClient}
	pr := basePR()

	kf := kptfilev1.KptFile{}
	r.updateKptfileFields(t.Context(), pr, kf)
}

func TestUpdateKptfileFieldsConditionsOnly(t *testing.T) {
	mockClient := mockclient.NewMockClient(t)

	// Only status patch expected (no spec patch since no gates/meta).
	mockStatusWriter := mockclient.NewMockSubResourceWriter(t)
	var statusPatch porchv1alpha2.PackageRevisionStatus
	mockStatusWriter.EXPECT().Patch(mock.Anything, mock.AnythingOfType("*v1alpha2.PackageRevision"), mock.Anything, mock.Anything, mock.Anything).
		Run(func(_ context.Context, obj client.Object, _ client.Patch, _ ...client.SubResourcePatchOption) {
			statusPatch = obj.(*porchv1alpha2.PackageRevision).Status
		}).Return(nil)
	mockClient.EXPECT().Status().Return(mockStatusWriter)

	r := &PackageRevisionReconciler{Client: mockClient}
	pr := basePR()

	kf := kptfilev1.KptFile{
		Status: &kptfilev1.Status{
			Conditions: []kptfilev1.Condition{
				{Type: "MyGate", Status: kptfilev1.ConditionTrue, Reason: "OK"},
			},
		},
	}

	r.updateKptfileFields(t.Context(), pr, kf)
	assert.Len(t, statusPatch.PackageConditions, 1)
	assert.Equal(t, "MyGate", statusPatch.PackageConditions[0].Type)
}

func TestUpdateKptfileFieldsGatesOnly(t *testing.T) {
	mockClient := mockclient.NewMockClient(t)

	// Get for generation check
	mockClient.EXPECT().Get(mock.Anything, mock.Anything, mock.AnythingOfType("*v1alpha2.PackageRevision"), mock.Anything).
		Run(func(_ context.Context, _ client.ObjectKey, obj client.Object, _ ...client.GetOption) {
			*obj.(*porchv1alpha2.PackageRevision) = *basePR()
		}).Return(nil).Maybe()

	// Only spec patch expected (no status patch since no conditions).
	var specPatch porchv1alpha2.PackageRevisionSpec
	mockClient.EXPECT().Patch(mock.Anything, mock.AnythingOfType("*v1alpha2.PackageRevision"), mock.Anything, mock.Anything, mock.Anything).
		Run(func(_ context.Context, obj client.Object, _ client.Patch, _ ...client.PatchOption) {
			specPatch = obj.(*porchv1alpha2.PackageRevision).Spec
		}).Return(nil)

	r := &PackageRevisionReconciler{Client: mockClient}
	pr := basePR()

	kf := kptfilev1.KptFile{
		Info: &kptfilev1.PackageInfo{
			ReadinessGates: []kptfilev1.ReadinessGate{{ConditionType: "Ready"}},
		},
	}

	r.updateKptfileFields(t.Context(), pr, kf)
	assert.Len(t, specPatch.ReadinessGates, 1)
}

func TestUpdateKptfileFieldsMetadataOnly(t *testing.T) {
	mockClient := mockclient.NewMockClient(t)

	var specPatch porchv1alpha2.PackageRevisionSpec
	var labelsPatch map[string]string
	callCount := 0

	mockClient.EXPECT().Patch(mock.Anything, mock.AnythingOfType("*v1alpha2.PackageRevision"), mock.Anything, mock.Anything, mock.Anything).
		Run(func(_ context.Context, obj client.Object, _ client.Patch, _ ...client.PatchOption) {
			callCount++
			pr := obj.(*porchv1alpha2.PackageRevision)
			if pr.Spec.PackageMetadata != nil || len(pr.Spec.ReadinessGates) > 0 {
				specPatch = pr.Spec
			}
			if len(pr.ObjectMeta.Labels) > 0 {
				labelsPatch = pr.ObjectMeta.Labels
			}
		}).Return(nil).Maybe()

	recorded := expectSyncedHashRecorded(t, mockClient)

	r := &PackageRevisionReconciler{Client: mockClient}
	pr := basePR()

	kf := kptfilev1.KptFile{}
	kf.Labels = map[string]string{"env": "prod"}
	kf.Annotations = map[string]string{"owner": "team-a"}

	r.updateKptfileFields(t.Context(), pr, kf)

	assert.Equal(t, porchv1alpha2.PackageMetadataHash(specPatch.PackageMetadata), *recorded, "the copied metadata is recorded as synced")
	assert.Nil(t, specPatch.ReadinessGates)
	assert.NotNil(t, specPatch.PackageMetadata)
	assert.Equal(t, "prod", specPatch.PackageMetadata.Labels["env"])
	assert.Equal(t, "team-a", specPatch.PackageMetadata.Annotations["owner"])
	// Verify labels were also mirrored
	assert.NotNil(t, labelsPatch)
	assert.Equal(t, "prod", labelsPatch["porch.kpt.dev/kptfile-label__env"])
}

func TestUpdateKptfileFieldsMetadataAndConditions(t *testing.T) {
	mockClient := mockclient.NewMockClient(t)

	var specPatch porchv1alpha2.PackageRevisionSpec
	var statusPatch porchv1alpha2.PackageRevisionStatus

	mockClient.EXPECT().Patch(mock.Anything, mock.AnythingOfType("*v1alpha2.PackageRevision"), mock.Anything, mock.Anything, mock.Anything).
		Run(func(_ context.Context, obj client.Object, _ client.Patch, _ ...client.PatchOption) {
			pr := obj.(*porchv1alpha2.PackageRevision)
			if pr.Spec.PackageMetadata != nil || len(pr.Spec.ReadinessGates) > 0 {
				specPatch = pr.Spec
			}
		}).Return(nil).Maybe()

	mockStatusWriter := mockclient.NewMockSubResourceWriter(t)
	mockStatusWriter.EXPECT().Patch(mock.Anything, mock.AnythingOfType("*v1alpha2.PackageRevision"), mock.Anything, mock.Anything, mock.Anything).
		Run(func(_ context.Context, obj client.Object, _ client.Patch, _ ...client.SubResourcePatchOption) {
			statusPatch = obj.(*porchv1alpha2.PackageRevision).Status
		}).Return(nil).Maybe()
	mockClient.EXPECT().Status().Return(mockStatusWriter).Maybe()

	r := &PackageRevisionReconciler{Client: mockClient}
	pr := basePR()

	kf := kptfilev1.KptFile{
		Status: &kptfilev1.Status{
			Conditions: []kptfilev1.Condition{
				{Type: "Valid", Status: kptfilev1.ConditionTrue},
			},
		},
	}
	kf.Labels = map[string]string{"version": "v1"}

	r.updateKptfileFields(t.Context(), pr, kf)

	assert.NotNil(t, specPatch.PackageMetadata)
	assert.Equal(t, "v1", specPatch.PackageMetadata.Labels["version"])
	assert.Len(t, statusPatch.PackageConditions, 1)
	assert.Equal(t, "Valid", statusPatch.PackageConditions[0].Type)
}

func TestUpdateKptfileFieldsSpecApplyFailureDoesNotRecordHash(t *testing.T) {
	mockClient := mockclient.NewMockClient(t)
	mockClient.EXPECT().Patch(mock.Anything, mock.AnythingOfType("*v1alpha2.PackageRevision"), mock.Anything, mock.Anything, mock.Anything).
		Run(func(_ context.Context, obj client.Object, _ client.Patch, _ ...client.PatchOption) {}).
		Return(fmt.Errorf("apply failed")).Maybe()
	// No Status() expectation: recording the hash would fail the test.

	r := &PackageRevisionReconciler{Client: mockClient}
	pr := basePR()
	kf := kptfilev1.KptFile{}
	kf.Labels = map[string]string{"env": "prod"}

	r.updateKptfileFields(t.Context(), pr, kf)

	assert.Empty(t, pr.Status.SyncedPackageMetadataHash)
}

func TestUpdateKptfileFieldsRecordsHashWhenSpecAlreadyMatches(t *testing.T) {
	mockClient := mockclient.NewMockClient(t)
	recorded := expectSyncedHashRecorded(t, mockClient)

	r := &PackageRevisionReconciler{Client: mockClient}
	pr := basePR()
	pr.Spec.PackageMetadata = &porchv1alpha2.PackageMetadata{Labels: map[string]string{"env": "prod"}}
	pr.Labels = map[string]string{"porch.kpt.dev/kptfile-label__env": "prod"}
	kf := kptfilev1.KptFile{}
	kf.Labels = map[string]string{"env": "prod"}

	r.updateKptfileFields(t.Context(), pr, kf)

	assert.Equal(t, porchv1alpha2.PackageMetadataHash(pr.Spec.PackageMetadata), *recorded)
}

// An empty Kptfile map is dropped by omitempty on the spec patch, so the recorded hash must
// match the stored nil, or the next reconcile would see the copy as an edit.
func TestUpdateKptfileFieldsRecordsStoredForm(t *testing.T) {
	mockClient := mockclient.NewMockClient(t)
	mockClient.EXPECT().Patch(mock.Anything, mock.AnythingOfType("*v1alpha2.PackageRevision"), mock.Anything, mock.Anything, mock.Anything).
		Return(nil).Maybe()
	recorded := expectSyncedHashRecorded(t, mockClient)

	r := &PackageRevisionReconciler{Client: mockClient}
	kf := kptfilev1.KptFile{}
	kf.Labels = map[string]string{"env": "prod"}
	kf.Annotations = map[string]string{}

	r.updateKptfileFields(t.Context(), basePR(), kf)

	stored := &porchv1alpha2.PackageMetadata{Labels: map[string]string{"env": "prod"}}
	assert.Equal(t, porchv1alpha2.PackageMetadataHash(stored), *recorded)
}

func TestStoredPackageMetadata(t *testing.T) {
	in := &porchv1alpha2.PackageMetadata{Labels: map[string]string{}, Annotations: map[string]string{"a": "b"}}
	out := storedPackageMetadata(in)
	assert.Nil(t, out.Labels)
	assert.Equal(t, map[string]string{"a": "b"}, out.Annotations)
	assert.NotNil(t, in.Labels, "input is not modified")
}

func TestUpdateKptfileFieldsMetadataUnchangedSkips(t *testing.T) {
	mockClient := mockclient.NewMockClient(t)

	// No Patch expected since metadata and labels are identical
	mockClient.AssertNotCalled(t, "Patch")
	mockClient.AssertNotCalled(t, "Status")

	r := &PackageRevisionReconciler{Client: mockClient}
	pr := basePR()
	pr.Spec.PackageMetadata = &porchv1alpha2.PackageMetadata{
		Labels:      map[string]string{"env": "prod"},
		Annotations: map[string]string{"owner": "team-a"},
	}
	// Pre-populate object labels with the expected mirrored labels, and record the
	// metadata as already synced.
	pr.Labels = map[string]string{"porch.kpt.dev/kptfile-label__env": "prod"}
	withSyncedMetadata()(pr)

	kf := kptfilev1.KptFile{}
	kf.Labels = map[string]string{"env": "prod"}
	kf.Annotations = map[string]string{"owner": "team-a"}

	r.updateKptfileFields(t.Context(), pr, kf)
}

// Gates removal via SSA works by omitting the field from the applied config.
// When the Kptfile no longer has gates but metadata is unchanged,
// the metadata diff check returns false, so no spec patch is sent.
// The label mirror patch may still fire (separate field manager), but spec is untouched.
func TestUpdateKptfileFieldsGatesRemovedWithMetadataUnchanged(t *testing.T) {
	mockClient := mockclient.NewMockClient(t)

	specPatched := false
	mockClient.EXPECT().Patch(mock.Anything, mock.AnythingOfType("*v1alpha2.PackageRevision"), mock.Anything, mock.Anything, mock.Anything).
		Run(func(_ context.Context, obj client.Object, _ client.Patch, opts ...client.PatchOption) {
			pr := obj.(*porchv1alpha2.PackageRevision)
			// Distinguish spec patches from label-mirror patches:
			// spec patches set Spec fields, label patches set ObjectMeta.Labels.
			if pr.Spec.PackageMetadata != nil || len(pr.Spec.ReadinessGates) > 0 {
				specPatched = true
			}
		}).Return(nil).Maybe()

	r := &PackageRevisionReconciler{Client: mockClient}

	pr := basePR()
	pr.Spec.ReadinessGates = []porchv1alpha2.ReadinessGate{{ConditionType: "Ready"}}
	pr.Spec.PackageMetadata = &porchv1alpha2.PackageMetadata{Labels: map[string]string{"env": "prod"}}
	withSyncedMetadata()(pr)

	// Kptfile still carries the same metadata, but the readinessGate is gone.
	kf := kptfilev1.KptFile{}
	kf.Labels = map[string]string{"env": "prod"}

	r.updateKptfileFields(t.Context(), pr, kf)

	// No spec patch: gates are empty (len==0) so not added to spec,
	// metadata is equal so not added to spec, hasSpecFields is false.
	assert.False(t, specPatched, "no spec patch when gates empty and metadata unchanged")
}

func TestUpdateKptfileFieldsSpecPatchError(t *testing.T) {
	mockClient := mockclient.NewMockClient(t)
	mockClient.EXPECT().Patch(mock.Anything, mock.AnythingOfType("*v1alpha2.PackageRevision"), mock.Anything, mock.Anything, mock.Anything).
		Return(assert.AnError)

	r := &PackageRevisionReconciler{Client: mockClient}
	pr := basePR()

	kf := kptfilev1.KptFile{
		Info: &kptfilev1.PackageInfo{
			ReadinessGates: []kptfilev1.ReadinessGate{{ConditionType: "Ready"}},
		},
	}

	// Should not panic, just log error and continue
	r.updateKptfileFields(t.Context(), pr, kf)
}

func TestUpdateKptfileFieldsStatusPatchError(t *testing.T) {
	mockClient := mockclient.NewMockClient(t)

	mockStatusWriter := mockclient.NewMockSubResourceWriter(t)
	mockStatusWriter.EXPECT().Patch(mock.Anything, mock.AnythingOfType("*v1alpha2.PackageRevision"), mock.Anything, mock.Anything, mock.Anything).
		Return(assert.AnError)
	mockClient.EXPECT().Status().Return(mockStatusWriter)

	r := &PackageRevisionReconciler{Client: mockClient}
	pr := basePR()

	kf := kptfilev1.KptFile{
		Status: &kptfilev1.Status{
			Conditions: []kptfilev1.Condition{
				{Type: "Ready", Status: kptfilev1.ConditionTrue},
			},
		},
	}

	// Should not panic, just log error
	r.updateKptfileFields(t.Context(), pr, kf)
}

func TestPackageMetadataEqual(t *testing.T) {
	testCases := []struct {
		name     string
		a        *porchv1alpha2.PackageMetadata
		b        *porchv1alpha2.PackageMetadata
		expected bool
	}{
		{
			name:     "both nil",
			a:        nil,
			b:        nil,
			expected: true,
		},
		{
			name:     "one nil",
			a:        nil,
			b:        &porchv1alpha2.PackageMetadata{},
			expected: false,
		},
		{
			name:     "other nil",
			a:        &porchv1alpha2.PackageMetadata{},
			b:        nil,
			expected: false,
		},
		{
			name: "identical labels and annotations",
			a: &porchv1alpha2.PackageMetadata{
				Labels:      map[string]string{"env": "prod"},
				Annotations: map[string]string{"owner": "team"},
			},
			b: &porchv1alpha2.PackageMetadata{
				Labels:      map[string]string{"env": "prod"},
				Annotations: map[string]string{"owner": "team"},
			},
			expected: true,
		},
		{
			name: "different labels",
			a: &porchv1alpha2.PackageMetadata{
				Labels: map[string]string{"env": "prod"},
			},
			b: &porchv1alpha2.PackageMetadata{
				Labels: map[string]string{"env": "dev"},
			},
			expected: false,
		},
		{
			name: "different annotations",
			a: &porchv1alpha2.PackageMetadata{
				Annotations: map[string]string{"owner": "team-a"},
			},
			b: &porchv1alpha2.PackageMetadata{
				Annotations: map[string]string{"owner": "team-b"},
			},
			expected: false,
		},
		{
			name: "empty vs nil maps",
			a: &porchv1alpha2.PackageMetadata{
				Labels:      map[string]string{},
				Annotations: map[string]string{},
			},
			b: &porchv1alpha2.PackageMetadata{
				Labels:      nil,
				Annotations: nil,
			},
			expected: true, // maps.Equal treats empty and nil as equal
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			result := porchv1alpha2.PackageMetadataEqual(tc.a, tc.b)
			assert.Equal(t, tc.expected, result)
		})
	}
}

// TestValidateLabelKeyValue tests label key/value validation against Kubernetes constraints.
func TestValidateLabelKeyValue(t *testing.T) {
	testCases := []struct {
		name      string
		key       string
		value     string
		wantError bool
	}{
		{
			name:      "valid simple labels",
			key:       "env",
			value:     "prod",
			wantError: false,
		},
		{
			name:      "valid with dots and dashes",
			key:       "app.example.com/name",
			value:     "my-app",
			wantError: false,
		},
		{
			name:      "valid with underscores",
			key:       "my_app_key",
			value:     "my_value",
			wantError: false,
		},
		{
			name:      "empty value is valid",
			key:       "env",
			value:     "",
			wantError: false,
		},
		{
			name:      "key exceeds 253 chars",
			key:       string(make([]byte, 254)),
			value:     "val",
			wantError: true,
		},
		{
			name:      "value exceeds 63 chars",
			key:       "env",
			value:     string(make([]byte, 64)),
			wantError: true,
		},
		{
			name:      "key starts with dash",
			key:       "-invalid",
			value:     "val",
			wantError: true,
		},
		{
			name:      "key ends with dash",
			key:       "invalid-",
			value:     "val",
			wantError: true,
		},
		{
			name:      "value starts with dash",
			key:       "key",
			value:     "-invalid",
			wantError: true,
		},
		{
			name:      "value ends with dash",
			key:       "key",
			value:     "invalid-",
			wantError: true,
		},
		{
			name:      "key contains invalid char",
			key:       "env@prod",
			value:     "val",
			wantError: true,
		},
		{
			name:      "value contains invalid char",
			key:       "env",
			value:     "val@prod",
			wantError: true,
		},
		{
			name:      "empty key",
			key:       "",
			value:     "val",
			wantError: true,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			err := validateLabelKeyValue(tc.key, tc.value)
			if tc.wantError {
				assert.Error(t, err, "expected validation error")
			} else {
				assert.NoError(t, err, "expected no validation error")
			}
		})
	}
}

// TestKptfileLabelsToObjectLabelsWithInvalidLabels tests that invalid labels are skipped.
func TestKptfileLabelsToObjectLabelsWithInvalidLabels(t *testing.T) {
	kptfileLabels := map[string]string{
		"valid-env":     "prod",
		"invalid@key":   "value", // Invalid char
		"valid-tier":    "backend",
		"invalid-value": "val@ue", // Invalid char in value
	}

	result, changed := kptfileLabelsToObjectLabels(nil, kptfileLabels)

	// Only valid labels should be mirrored
	assert.True(t, changed)
	assert.Equal(t, "prod", result["porch.kpt.dev/kptfile-label__valid-env"])
	assert.Equal(t, "backend", result["porch.kpt.dev/kptfile-label__valid-tier"])
	// Invalid labels should be skipped
	assert.NotContains(t, result, "porch.kpt.dev/kptfile-label__invalid@key")
	assert.NotContains(t, result, "porch.kpt.dev/kptfile-label__invalid-value")
}

// TestKptfileLabelsToObjectLabelsRemoval tests that all labels are removed when Kptfile has none.
func TestKptfileLabelsToObjectLabelsRemoval(t *testing.T) {
	current := map[string]string{
		"porch.kpt.dev/kptfile-label__env":  "prod",
		"porch.kpt.dev/kptfile-label__tier": "backend",
		"other-label":                       "keep",
	}

	result, changed := kptfileLabelsToObjectLabels(current, nil)

	// Mirror labels should be removed, other labels kept
	assert.True(t, changed)
	assert.NotContains(t, result, "porch.kpt.dev/kptfile-label__env")
	assert.NotContains(t, result, "porch.kpt.dev/kptfile-label__tier")
	assert.Equal(t, "keep", result["other-label"])
}

// TestKptfileLabelsToObjectLabelsSlashEscaping tests slash escaping in label keys.
func TestKptfileLabelsToObjectLabelsSlashEscaping(t *testing.T) {
	kptfileLabels := map[string]string{
		"app.example.com/name": "myapp",
		"kpt.dev/version":      "v1",
	}

	result, changed := kptfileLabelsToObjectLabels(nil, kptfileLabels)

	assert.True(t, changed)
	// Slashes should be escaped as __
	assert.Equal(t, "myapp", result["porch.kpt.dev/kptfile-label__app.example.com__name"])
	assert.Equal(t, "v1", result["porch.kpt.dev/kptfile-label__kpt.dev__version"])
}

// transientStreakPR returns a PR whose Ready condition entered the transient-retry state at start.
func transientStreakPR(start time.Time) *porchv1alpha2.PackageRevision {
	pr := basePR()
	pr.Status.Conditions = []metav1.Condition{{
		Type:               porchv1alpha2.ConditionReady,
		Status:             metav1.ConditionFalse,
		Reason:             transientRetryReasonInternal,
		LastTransitionTime: metav1.NewTime(start),
	}}
	return pr
}

func TestTransientRetryCondition(t *testing.T) {
	streakStart := metav1.NewTime(time.Now().Add(-time.Minute).Truncate(time.Second))
	otherPending := basePR()
	otherPending.Status.Conditions = []metav1.Condition{{
		Type:               porchv1alpha2.ConditionReady,
		Status:             metav1.ConditionFalse,
		Reason:             porchv1alpha2.ReasonPending,
		LastTransitionTime: streakStart,
	}}

	tests := map[string]struct {
		pr           *porchv1alpha2.PackageRevision
		keepsStreak  bool
		wantObserved int64
	}{
		"no prior condition starts a new streak": {pr: basePR(), wantObserved: 3},
		"prior transient retry keeps its start":  {pr: transientStreakPR(streakStart.Time), keepsStreak: true, wantObserved: 3},
		"other Pending reason starts a new one":  {pr: otherPending, wantObserved: 3},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			cond := transientRetryCondition(tc.pr, "boom")

			assert.Equal(t, porchv1alpha2.ConditionReady, cond.Type)
			assert.Equal(t, metav1.ConditionFalse, cond.Status)
			assert.Equal(t, transientRetryReasonInternal, cond.Reason)
			assert.Equal(t, "boom", cond.Message)
			assert.Equal(t, tc.wantObserved, cond.ObservedGeneration)
			if tc.keepsStreak {
				assert.Equal(t, streakStart, cond.LastTransitionTime)
			} else {
				assert.WithinDuration(t, time.Now(), cond.LastTransitionTime.Time, 5*time.Second)
			}
		})
	}
}

func TestKeepTransitionTimes(t *testing.T) {
	t0 := metav1.NewTime(time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC))
	existing := []metav1.Condition{
		{Type: porchv1alpha2.ConditionReady, Status: metav1.ConditionTrue, Reason: porchv1alpha2.ReasonReady, LastTransitionTime: t0},
		{Type: porchv1alpha2.ConditionRendered, Status: metav1.ConditionFalse, Reason: porchv1alpha2.ReasonRenderFailed, LastTransitionTime: t0},
	}

	tests := []struct {
		name     string
		cond     metav1.Condition
		wantKept bool
	}{
		{"same status and reason keeps the time", readyCondition(3, metav1.ConditionTrue, porchv1alpha2.ReasonReady, "msg changed"), true},
		{"status change takes the new time", readyCondition(3, metav1.ConditionFalse, porchv1alpha2.ReasonReady, ""), false},
		{"reason change takes the new time", renderedCondition(3, metav1.ConditionFalse, porchv1alpha2.ReasonFailed, ""), false},
		{"new condition type takes the new time", metav1.Condition{Type: "Other", Status: metav1.ConditionTrue, Reason: "X", LastTransitionTime: metav1.Now()}, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := keepTransitionTimes(existing, []metav1.Condition{tt.cond})
			assert.Len(t, got, 1)
			if tt.wantKept {
				assert.True(t, got[0].LastTransitionTime.Equal(&t0))
			} else {
				assert.True(t, got[0].LastTransitionTime.Equal(&tt.cond.LastTransitionTime))
			}
			assert.Equal(t, tt.cond.Message, got[0].Message, "only the time is carried over")
		})
	}

	t.Run("no existing conditions returns the input", func(t *testing.T) {
		in := []metav1.Condition{readyCondition(3, metav1.ConditionTrue, porchv1alpha2.ReasonReady, "")}
		assert.Equal(t, in, keepTransitionTimes(nil, in))
	})
}

func TestUpdateStatusKeepsTransitionTimeWhenUnchanged(t *testing.T) {
	mockClient := mockclient.NewMockClient(t)
	captured := captureStatusPatch(t, mockClient)

	r := &PackageRevisionReconciler{Client: mockClient}
	pr := basePR()
	t0 := metav1.NewTime(time.Now().Add(-time.Hour).Truncate(time.Second))
	pr.Status.Conditions = []metav1.Condition{
		{Type: porchv1alpha2.ConditionReady, Status: metav1.ConditionTrue, Reason: porchv1alpha2.ReasonReady, LastTransitionTime: t0, ObservedGeneration: 3},
	}

	r.updateStatus(t.Context(), pr, nil, "", "",
		readyCondition(pr.Generation, metav1.ConditionTrue, porchv1alpha2.ReasonReady, ""),
	)

	assert.Len(t, captured.Conditions, 1)
	assert.True(t, captured.Conditions[0].LastTransitionTime.Equal(&t0))
}

func TestUpdateRenderStatusKeepsTransitionTimeWhenUnchanged(t *testing.T) {
	mockClient := mockclient.NewMockClient(t)
	captured := captureStatusPatch(t, mockClient)

	r := &PackageRevisionReconciler{Client: mockClient}
	pr := basePR()
	t0 := metav1.NewTime(time.Now().Add(-time.Hour).Truncate(time.Second))
	pr.Status.Conditions = []metav1.Condition{
		{Type: porchv1alpha2.ConditionRendered, Status: metav1.ConditionTrue, Reason: porchv1alpha2.ReasonRendered, LastTransitionTime: t0, ObservedGeneration: 3},
	}

	err := r.updateRenderStatus(t.Context(), pr, "", "",
		renderedCondition(pr.Generation, metav1.ConditionTrue, porchv1alpha2.ReasonRendered, ""),
	)

	assert.NoError(t, err)
	assert.Len(t, captured.Conditions, 1)
	assert.True(t, captured.Conditions[0].LastTransitionTime.Equal(&t0))
}

// A repeat render goes True -> Unknown ("rendering") -> True in one reconcile, so the terminal
// write must get a new lastTransitionTime rather than the pre-render one.
func TestUpdateRenderStatusRepeatRenderGetsNewTransitionTime(t *testing.T) {
	mockClient := mockclient.NewMockClient(t)
	captured := captureStatusPatch(t, mockClient)
	r := &PackageRevisionReconciler{Client: mockClient}
	pr := basePR()
	t0 := metav1.NewTime(time.Now().Add(-time.Hour).Truncate(time.Second))
	pr.Status.Conditions = []metav1.Condition{
		{Type: porchv1alpha2.ConditionReady, Status: metav1.ConditionTrue, Reason: porchv1alpha2.ReasonReady, LastTransitionTime: t0},
		{Type: porchv1alpha2.ConditionRendered, Status: metav1.ConditionTrue, Reason: porchv1alpha2.ReasonRendered, LastTransitionTime: t0, ObservedGeneration: 3},
	}

	assert.NoError(t, r.updateRenderStatus(t.Context(), pr, "rv-2", "",
		renderedCondition(pr.Generation, metav1.ConditionUnknown, porchv1alpha2.ReasonPending, "rendering")))
	assert.NoError(t, r.updateRenderStatus(t.Context(), pr, "", "rv-2",
		renderedCondition(pr.Generation, metav1.ConditionTrue, porchv1alpha2.ReasonRendered, "")))

	assert.Len(t, captured.Conditions, 1)
	assert.False(t, captured.Conditions[0].LastTransitionTime.Equal(&t0), "terminal Rendered must not reuse the pre-render transition time")
	// Ready is untouched by render writes.
	assert.True(t, pr.Status.Conditions[0].LastTransitionTime.Equal(&t0))
}

// A failed marker write leaves the stored condition unchanged, so the terminal write keeps its time.
func TestUpdateRenderStatusFailedMarkerKeepsTransitionTime(t *testing.T) {
	mockClient := mockclient.NewMockClient(t)
	var captured porchv1alpha2.PackageRevisionStatus
	mockStatusWriter := mockclient.NewMockSubResourceWriter(t)
	mockStatusWriter.EXPECT().Patch(mock.Anything, mock.AnythingOfType("*v1alpha2.PackageRevision"), mock.Anything, mock.Anything, mock.Anything).
		Return(errors.New("apiserver unavailable")).Once()
	mockStatusWriter.EXPECT().Patch(mock.Anything, mock.AnythingOfType("*v1alpha2.PackageRevision"), mock.Anything, mock.Anything, mock.Anything).
		Run(func(_ context.Context, obj client.Object, _ client.Patch, _ ...client.SubResourcePatchOption) {
			captured = obj.(*porchv1alpha2.PackageRevision).Status
		}).Return(nil).Once()
	mockClient.EXPECT().Status().Return(mockStatusWriter)
	r := &PackageRevisionReconciler{Client: mockClient}
	pr := basePR()
	t0 := metav1.NewTime(time.Now().Add(-time.Hour).Truncate(time.Second))
	pr.Status.Conditions = []metav1.Condition{
		{Type: porchv1alpha2.ConditionRendered, Status: metav1.ConditionTrue, Reason: porchv1alpha2.ReasonRendered, LastTransitionTime: t0, ObservedGeneration: 3},
	}

	assert.Error(t, r.updateRenderStatus(t.Context(), pr, "rv-2", "",
		renderedCondition(pr.Generation, metav1.ConditionUnknown, porchv1alpha2.ReasonPending, "rendering")))
	assert.NoError(t, r.updateRenderStatus(t.Context(), pr, "", "rv-2",
		renderedCondition(pr.Generation, metav1.ConditionTrue, porchv1alpha2.ReasonRendered, "")))

	assert.True(t, captured.Conditions[0].LastTransitionTime.Equal(&t0))
}

func TestMergeConditions(t *testing.T) {
	pr := basePR()
	ready := metav1.Condition{Type: porchv1alpha2.ConditionReady, Status: metav1.ConditionTrue, Reason: porchv1alpha2.ReasonReady}
	pr.Status.Conditions = []metav1.Condition{ready, {Type: porchv1alpha2.ConditionRendered, Status: metav1.ConditionTrue, Reason: porchv1alpha2.ReasonRendered}}
	pending := metav1.Condition{Type: porchv1alpha2.ConditionRendered, Status: metav1.ConditionUnknown, Reason: porchv1alpha2.ReasonPending}
	extra := metav1.Condition{Type: "Other", Status: metav1.ConditionTrue, Reason: "Other"}

	mergeConditions(pr, []metav1.Condition{pending, extra})

	assert.Equal(t, []metav1.Condition{ready, pending, extra}, pr.Status.Conditions)
}
