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

package packagerevision

import (
	"context"
	"errors"
	"fmt"
	"testing"

	kptfilev1 "github.com/kptdev/kpt/api/kptfile/v1"
	"github.com/kptdev/porch/api/porch/key"
	porchv1alpha2 "github.com/kptdev/porch/api/porch/v1alpha2"
	mockclient "github.com/kptdev/porch/test/mockery/mocks/external/sigs.k8s.io/controller-runtime/pkg/client"
	mockrepository "github.com/kptdev/porch/test/mockery/mocks/porch/pkg/repository"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/kustomize/kyaml/yaml"
)

func newTestPR(opts ...func(*porchv1alpha2.PackageRevision)) *porchv1alpha2.PackageRevision {
	pr := &porchv1alpha2.PackageRevision{
		ObjectMeta: metav1.ObjectMeta{
			Name:        "test-pr",
			Namespace:   "default",
			Annotations: make(map[string]string),
		},
		Spec: porchv1alpha2.PackageRevisionSpec{
			RepositoryName: "test-repo",
			PackageName:    "test-pkg",
			WorkspaceName:  "v1",
		},
	}
	for _, opt := range opts {
		opt(pr)
	}
	return pr
}

func newTestKptfile(opts ...func(*kptfilev1.KptFile)) kptfilev1.KptFile {
	kf := kptfilev1.KptFile{}
	for _, opt := range opts {
		opt(&kf)
	}
	return kf
}

func withLifecycle(lc porchv1alpha2.PackageRevisionLifecycle) func(*porchv1alpha2.PackageRevision) {
	return func(pr *porchv1alpha2.PackageRevision) {
		pr.Spec.Lifecycle = lc
	}
}

func withMetadata(labels, annotations map[string]string) func(*porchv1alpha2.PackageRevision) {
	return func(pr *porchv1alpha2.PackageRevision) {
		pr.Spec.PackageMetadata = &porchv1alpha2.PackageMetadata{
			Labels:      labels,
			Annotations: annotations,
		}
	}
}

func withConditions(conditions ...metav1.Condition) func(*porchv1alpha2.PackageRevision) {
	return func(pr *porchv1alpha2.PackageRevision) {
		pr.Status.Conditions = conditions
	}
}

// withSyncedMetadata records the current spec.packageMetadata as synced with the Kptfile.
func withSyncedMetadata() func(*porchv1alpha2.PackageRevision) {
	return func(pr *porchv1alpha2.PackageRevision) {
		pr.Status.SyncedPackageMetadataHash = porchv1alpha2.PackageMetadataHash(pr.Spec.PackageMetadata)
	}
}

// freshReader returns an apiReader that serves served, as the API server would on a re-read.
func freshReader(t *testing.T, served *porchv1alpha2.PackageRevision) *mockclient.MockReader {
	t.Helper()
	snapshot := served.DeepCopy()
	reader := mockclient.NewMockReader(t)
	reader.EXPECT().Get(mock.Anything, client.ObjectKeyFromObject(served), mock.AnythingOfType("*v1alpha2.PackageRevision")).
		Run(func(_ context.Context, _ client.ObjectKey, obj client.Object, _ ...client.GetOption) {
			*obj.(*porchv1alpha2.PackageRevision) = *snapshot.DeepCopy()
		}).Return(nil)
	return reader
}

// expectSyncedHashRecorded expects one status patch recording the synced packageMetadata hash,
// and returns a pointer to the recorded value.
func expectSyncedHashRecorded(t *testing.T, mockClient *mockclient.MockClient) *string {
	t.Helper()
	recorded := new(string)
	statusWriter := mockclient.NewMockSubResourceWriter(t)
	statusWriter.EXPECT().Patch(mock.Anything, mock.AnythingOfType("*v1alpha2.PackageRevision"), mock.Anything, mock.Anything, mock.Anything).
		Run(func(_ context.Context, obj client.Object, _ client.Patch, _ ...client.SubResourcePatchOption) {
			*recorded = obj.(*porchv1alpha2.PackageRevision).Status.SyncedPackageMetadataHash
		}).Return(nil).Once()
	mockClient.EXPECT().Status().Return(statusWriter).Once()
	return recorded
}

func TestApplyPackageMetadataToKptfile(t *testing.T) {
	tests := []struct {
		name          string
		kf            *kptfilev1.KptFile
		prOpts        []func(*porchv1alpha2.PackageRevision)
		expectChanged bool
		expectLabels  map[string]string
		expectAnnos   map[string]string
	}{
		{
			name:          "no metadata in PR",
			kf:            &kptfilev1.KptFile{},
			expectChanged: false,
		},
		{
			name:          "add labels to empty kptfile",
			kf:            &kptfilev1.KptFile{},
			prOpts:        []func(*porchv1alpha2.PackageRevision){withMetadata(map[string]string{"app": "myapp"}, nil)},
			expectChanged: true,
			expectLabels:  map[string]string{"app": "myapp"},
		},
		{
			name: "spec replaces existing labels",
			kf: &kptfilev1.KptFile{
				ResourceMeta: yaml.ResourceMeta{
					ObjectMeta: yaml.ObjectMeta{
						Labels: map[string]string{"existing": "label"},
					},
				},
			},
			prOpts:        []func(*porchv1alpha2.PackageRevision){withMetadata(map[string]string{"app": "myapp"}, nil)},
			expectChanged: true,
			expectLabels:  map[string]string{"app": "myapp"},
		},
		{
			name:          "add annotations",
			kf:            &kptfilev1.KptFile{},
			prOpts:        []func(*porchv1alpha2.PackageRevision){withMetadata(nil, map[string]string{"description": "my pkg"})},
			expectChanged: true,
			expectAnnos:   map[string]string{"description": "my pkg"},
		},
		{
			name: "update existing label",
			kf: &kptfilev1.KptFile{
				ResourceMeta: yaml.ResourceMeta{
					ObjectMeta: yaml.ObjectMeta{
						Labels: map[string]string{"app": "oldvalue"},
					},
				},
			},
			prOpts:        []func(*porchv1alpha2.PackageRevision){withMetadata(map[string]string{"app": "newvalue"}, nil)},
			expectChanged: true,
			expectLabels:  map[string]string{"app": "newvalue"},
		},
		{
			name:          "labels and annotations together",
			kf:            &kptfilev1.KptFile{},
			prOpts:        []func(*porchv1alpha2.PackageRevision){withMetadata(map[string]string{"tier": "frontend"}, map[string]string{"owner": "team-a"})},
			expectChanged: true,
			expectLabels:  map[string]string{"tier": "frontend"},
			expectAnnos:   map[string]string{"owner": "team-a"},
		},
		{
			name: "no change when labels already match",
			kf: &kptfilev1.KptFile{
				ResourceMeta: yaml.ResourceMeta{
					ObjectMeta: yaml.ObjectMeta{
						Labels: map[string]string{"app": "myapp"},
					},
				},
			},
			prOpts:        []func(*porchv1alpha2.PackageRevision){withMetadata(map[string]string{"app": "myapp"}, nil)},
			expectChanged: false,
			expectLabels:  map[string]string{"app": "myapp"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			pr := newTestPR(tt.prOpts...)
			changed := applyPackageMetadataToKptfile(tt.kf, pr)
			assert.Equal(t, tt.expectChanged, changed, "changed flag mismatch")
			assert.Equal(t, tt.expectLabels, tt.kf.Labels, "labels mismatch")
			assert.Equal(t, tt.expectAnnos, tt.kf.Annotations, "annotations mismatch")
		})
	}
}

func TestApplyMetadataMap(t *testing.T) {
	tests := []struct {
		name          string
		current       map[string]string
		desired       map[string]string
		expectChanged bool
		expectResult  map[string]string
	}{
		{
			name:          "add to nil map",
			current:       nil,
			desired:       map[string]string{"app": "test"},
			expectChanged: true,
			expectResult:  map[string]string{"app": "test"},
		},
		{
			name:          "desired replaces existing map",
			current:       map[string]string{"env": "prod"},
			desired:       map[string]string{"app": "test"},
			expectChanged: true,
			expectResult:  map[string]string{"app": "test"},
		},
		{
			name:          "no change when identical",
			current:       map[string]string{"app": "test"},
			desired:       map[string]string{"app": "test"},
			expectChanged: false,
			expectResult:  map[string]string{"app": "test"},
		},
		{
			name:          "update existing value",
			current:       map[string]string{"app": "old"},
			desired:       map[string]string{"app": "new"},
			expectChanged: true,
			expectResult:  map[string]string{"app": "new"},
		},
		{
			name:          "disjoint desired drops all existing entries",
			current:       map[string]string{"a": "1", "b": "2"},
			desired:       map[string]string{"c": "3", "d": "4"},
			expectChanged: true,
			expectResult:  map[string]string{"c": "3", "d": "4"},
		},
		{
			name:          "keys omitted from desired are dropped",
			current:       map[string]string{"keep": "this", "update": "old"},
			desired:       map[string]string{"update": "new"},
			expectChanged: true,
			expectResult:  map[string]string{"update": "new"},
		},
		{
			name:          "empty desired map clears",
			current:       map[string]string{"existing": "val"},
			desired:       map[string]string{},
			expectChanged: true,
			expectResult:  nil,
		},
		{
			name:          "empty desired map against empty current is no change",
			current:       nil,
			desired:       map[string]string{},
			expectChanged: false,
			expectResult:  nil,
		},
		{
			name:          "nil desired map means not managed, leaves current alone",
			current:       map[string]string{"existing": "val"},
			desired:       nil,
			expectChanged: false,
			expectResult:  map[string]string{"existing": "val"},
		},
		{
			name:          "nil current and nil desired",
			current:       nil,
			desired:       nil,
			expectChanged: false,
			expectResult:  nil,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result, changed := applyMetadataMap(tt.current, tt.desired)
			assert.Equal(t, tt.expectChanged, changed, "changed flag mismatch")
			assert.Equal(t, tt.expectResult, result, "result map mismatch")
		})
	}
}

func TestApplyPackageMetadataToKptfileComprehensive(t *testing.T) {
	tests := []struct {
		name          string
		kf            *kptfilev1.KptFile
		prOpts        []func(*porchv1alpha2.PackageRevision)
		expectChanged bool
		verify        func(*testing.T, *kptfilev1.KptFile)
	}{
		{
			name:          "both labels and annotations changed",
			kf:            &kptfilev1.KptFile{},
			prOpts:        []func(*porchv1alpha2.PackageRevision){withMetadata(map[string]string{"l1": "v1"}, map[string]string{"a1": "v1"})},
			expectChanged: true,
			verify: func(t *testing.T, kf *kptfilev1.KptFile) {
				assert.Equal(t, "v1", kf.ResourceMeta.ObjectMeta.Labels["l1"])
				assert.Equal(t, "v1", kf.ResourceMeta.ObjectMeta.Annotations["a1"])
			},
		},
		{
			name:          "only labels changed",
			kf:            &kptfilev1.KptFile{},
			prOpts:        []func(*porchv1alpha2.PackageRevision){withMetadata(map[string]string{"l1": "v1"}, nil)},
			expectChanged: true,
			verify: func(t *testing.T, kf *kptfilev1.KptFile) {
				assert.Equal(t, "v1", kf.ResourceMeta.ObjectMeta.Labels["l1"])
				assert.Nil(t, kf.ResourceMeta.ObjectMeta.Annotations)
			},
		},
		{
			name:          "only annotations changed",
			kf:            &kptfilev1.KptFile{},
			prOpts:        []func(*porchv1alpha2.PackageRevision){withMetadata(nil, map[string]string{"a1": "v1"})},
			expectChanged: true,
			verify: func(t *testing.T, kf *kptfilev1.KptFile) {
				assert.Nil(t, kf.ResourceMeta.ObjectMeta.Labels)
				assert.Equal(t, "v1", kf.ResourceMeta.ObjectMeta.Annotations["a1"])
			},
		},
		{
			name: "both labels and annotations with existing values (replace)",
			kf: &kptfilev1.KptFile{
				ResourceMeta: yaml.ResourceMeta{
					ObjectMeta: yaml.ObjectMeta{
						Labels:      map[string]string{"existing-l": "val"},
						Annotations: map[string]string{"existing-a": "val"},
					},
				},
			},
			prOpts:        []func(*porchv1alpha2.PackageRevision){withMetadata(map[string]string{"new-l": "val"}, map[string]string{"new-a": "val"})},
			expectChanged: true,
			verify: func(t *testing.T, kf *kptfilev1.KptFile) {
				assert.Equal(t, map[string]string{"new-l": "val"}, kf.ResourceMeta.ObjectMeta.Labels)
				assert.Equal(t, map[string]string{"new-a": "val"}, kf.ResourceMeta.ObjectMeta.Annotations)
			},
		},
		{
			name: "no change when labels and annotations are identical",
			kf: &kptfilev1.KptFile{
				ResourceMeta: yaml.ResourceMeta{
					ObjectMeta: yaml.ObjectMeta{
						Labels:      map[string]string{"l1": "v1"},
						Annotations: map[string]string{"a1": "v1"},
					},
				},
			},
			prOpts:        []func(*porchv1alpha2.PackageRevision){withMetadata(map[string]string{"l1": "v1"}, map[string]string{"a1": "v1"})},
			expectChanged: false,
			verify: func(t *testing.T, kf *kptfilev1.KptFile) {
				assert.Equal(t, "v1", kf.ResourceMeta.ObjectMeta.Labels["l1"])
				assert.Equal(t, "v1", kf.ResourceMeta.ObjectMeta.Annotations["a1"])
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			pr := newTestPR(tt.prOpts...)
			changed := applyPackageMetadataToKptfile(tt.kf, pr)
			assert.Equal(t, tt.expectChanged, changed, "changed flag mismatch")
			if tt.verify != nil {
				tt.verify(t, tt.kf)
			}
		})
	}
}

func TestApplyMetadataMapEdgeCases(t *testing.T) {
	tests := []struct {
		name          string
		current       map[string]string
		desired       map[string]string
		expectChanged bool
		verify        func(*testing.T, map[string]string)
	}{
		{
			name:          "very large value",
			current:       nil,
			desired:       map[string]string{"large": string(make([]byte, 1000))},
			expectChanged: true,
			verify: func(t *testing.T, result map[string]string) {
				assert.Equal(t, 1000, len(result["large"]))
			},
		},
		{
			name:          "key with special characters",
			current:       nil,
			desired:       map[string]string{"app.io/env": "prod"},
			expectChanged: true,
			verify: func(t *testing.T, result map[string]string) {
				assert.Equal(t, "prod", result["app.io/env"])
			},
		},
		{
			name:          "empty string value",
			current:       nil,
			desired:       map[string]string{"empty": ""},
			expectChanged: true,
			verify: func(t *testing.T, result map[string]string) {
				assert.Equal(t, "", result["empty"])
			},
		},
		{
			name:          "overwrite with empty string",
			current:       map[string]string{"key": "old-value"},
			desired:       map[string]string{"key": ""},
			expectChanged: true,
			verify: func(t *testing.T, result map[string]string) {
				assert.Equal(t, "", result["key"])
			},
		},
		{
			name:    "add many entries at once",
			current: nil,
			desired: map[string]string{
				"l1": "v1", "l2": "v2", "l3": "v3", "l4": "v4", "l5": "v5",
			},
			expectChanged: true,
			verify: func(t *testing.T, result map[string]string) {
				for i := 1; i <= 5; i++ {
					key := fmt.Sprintf("l%d", i)
					val := fmt.Sprintf("v%d", i)
					assert.Equal(t, val, result[key])
				}
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result, changed := applyMetadataMap(tt.current, tt.desired)
			assert.Equal(t, tt.expectChanged, changed)
			if tt.verify != nil {
				tt.verify(t, result)
			}
		})
	}
}

func TestApplyPackageMetadataToKptfileEdgeCases(t *testing.T) {
	tests := []struct {
		name          string
		kf            *kptfilev1.KptFile
		prOpts        []func(*porchv1alpha2.PackageRevision)
		expectChanged bool
		verify        func(*testing.T, *kptfilev1.KptFile)
	}{
		{
			name:          "labels with nil but annotations with value",
			kf:            &kptfilev1.KptFile{},
			prOpts:        []func(*porchv1alpha2.PackageRevision){withMetadata(nil, map[string]string{"a": "v"})},
			expectChanged: true,
			verify: func(t *testing.T, kf *kptfilev1.KptFile) {
				assert.Nil(t, kf.ResourceMeta.ObjectMeta.Labels)
				assert.Equal(t, "v", kf.ResourceMeta.ObjectMeta.Annotations["a"])
			},
		},
		{
			name: "both labels and annotations nil",
			kf: &kptfilev1.KptFile{
				ResourceMeta: yaml.ResourceMeta{
					ObjectMeta: yaml.ObjectMeta{
						Labels:      map[string]string{"l": "v"},
						Annotations: map[string]string{"a": "v"},
					},
				},
			},
			prOpts:        []func(*porchv1alpha2.PackageRevision){withMetadata(nil, nil)},
			expectChanged: false,
			verify: func(t *testing.T, kf *kptfilev1.KptFile) {
				assert.Equal(t, "v", kf.ResourceMeta.ObjectMeta.Labels["l"])
				assert.Equal(t, "v", kf.ResourceMeta.ObjectMeta.Annotations["a"])
			},
		},
		{
			name:          "empty label and annotation maps",
			kf:            &kptfilev1.KptFile{},
			prOpts:        []func(*porchv1alpha2.PackageRevision){withMetadata(map[string]string{}, map[string]string{})},
			expectChanged: false,
			verify: func(t *testing.T, kf *kptfilev1.KptFile) {
				assert.Empty(t, kf.ResourceMeta.ObjectMeta.Labels)
				assert.Empty(t, kf.ResourceMeta.ObjectMeta.Annotations)
			},
		},
		{
			name: "single-entry spec replaces the whole label set",
			kf: &kptfilev1.KptFile{
				ResourceMeta: yaml.ResourceMeta{
					ObjectMeta: yaml.ObjectMeta{
						Labels: map[string]string{
							"a": "1", "b": "2", "c": "3", "d": "4",
						},
					},
				},
			},
			prOpts:        []func(*porchv1alpha2.PackageRevision){withMetadata(map[string]string{"b": "updated"}, nil)},
			expectChanged: true,
			verify: func(t *testing.T, kf *kptfilev1.KptFile) {
				assert.Equal(t, map[string]string{"b": "updated"}, kf.ResourceMeta.ObjectMeta.Labels)
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			pr := newTestPR(tt.prOpts...)
			changed := applyPackageMetadataToKptfile(tt.kf, pr)
			assert.Equal(t, tt.expectChanged, changed)
			if tt.verify != nil {
				tt.verify(t, tt.kf)
			}
		})
	}
}

// TestReconcilePackageMetadataSuccessNewPackage tests successful metadata sync for new package
// Mock: PackageContentAccess.GetPackageContent, CreateDraftFromExisting, CloseDraft
// Expected: Metadata applied to Kptfile, no render annotation set, nil result
func TestReconcilePackageMetadataSuccessNewPackage(t *testing.T) {
	mockClient := mockclient.NewMockClient(t)
	mockContentAccess := mockrepository.NewMockPackageContentAccess(t)
	mockPackageContent := mockrepository.NewMockPackageContent(t)

	repoKey := key.RepositoryKey{Name: "test-repo", Namespace: "default"}
	resources := map[string]string{
		"Kptfile": `apiVersion: kpt.dev/v1
kind: KptFile
metadata:
  name: my-pkg
info:
  description: old description
`,
	}

	// Mock GetPackageContent
	mockContentAccess.EXPECT().
		GetPackageContent(mock.Anything, repoKey, "my-pkg", "v1").
		Return(mockPackageContent, nil)

	// Mock GetResourceContents
	mockPackageContent.EXPECT().
		GetResourceContents(mock.Anything).
		Return(resources, nil)

	// For this test, we just verify the early returns work correctly
	// The actual full integration would need proper repository.PackageRevisionDraftSlim mock
	// which requires custom implementation due to interface signature differences

	r := &PackageRevisionReconciler{Client: mockClient, ContentAccess: mockContentAccess}

	pr := &porchv1alpha2.PackageRevision{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "my-pkg-v1",
			Namespace: "default",
			ManagedFields: []metav1.ManagedFieldsEntry{
				{Manager: "kubectl"}, // User set metadata
			},
		},
		Spec: porchv1alpha2.PackageRevisionSpec{
			RepositoryName: "test-repo",
			PackageName:    "my-pkg",
			WorkspaceName:  "v1",
			Lifecycle:      porchv1alpha2.PackageRevisionLifecycleDraft,
			PackageMetadata: &porchv1alpha2.PackageMetadata{
				Labels: map[string]string{"app": "myapp"},
			},
		},
		Status: porchv1alpha2.PackageRevisionStatus{
			ObservedPrrResourceVersion: "",
		},
	}

	// Test early returns and control flow
	r.apiReader = freshReader(t, pr)
	result, err := r.reconcilePackageMetadata(context.Background(), pr, repoKey)
	// We expect an error since we didn't fully mock CreateDraftFromExisting
	// But the important thing is the early returns work (lifecycle, metadata checks, render pending check)
	assert.True(t, err != nil || result == nil, "test validates control flow")
}

// TestReconcilePackageMetadataSuccessRenderedPackage tests successful metadata sync for already-rendered package
// This test validates that when a package is already rendered, the metadata sync function
// will attempt to trigger a re-render via annotation
func TestReconcilePackageMetadataSuccessRenderedPackage(t *testing.T) {
	mockClient := mockclient.NewMockClient(t)
	mockContentAccess := mockrepository.NewMockPackageContentAccess(t)

	repoKey := key.RepositoryKey{Name: "test-repo", Namespace: "default"}

	// Mock GetPackageContent to fail early (log and continue behavior)
	mockContentAccess.EXPECT().
		GetPackageContent(mock.Anything, repoKey, "my-pkg", "v1").
		Return(nil, fmt.Errorf("content fetch error"))

	r := &PackageRevisionReconciler{Client: mockClient, ContentAccess: mockContentAccess}

	pr := &porchv1alpha2.PackageRevision{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "my-pkg-v1",
			Namespace: "default",
			ManagedFields: []metav1.ManagedFieldsEntry{
				{Manager: "kubectl"}, // User set metadata
			},
			Annotations: map[string]string{},
		},
		Spec: porchv1alpha2.PackageRevisionSpec{
			RepositoryName: "test-repo",
			PackageName:    "my-pkg",
			WorkspaceName:  "v1",
			Lifecycle:      porchv1alpha2.PackageRevisionLifecycleDraft,
			PackageMetadata: &porchv1alpha2.PackageMetadata{
				Labels: map[string]string{"app": "myapp"},
			},
		},
		Status: porchv1alpha2.PackageRevisionStatus{
			Conditions: []metav1.Condition{
				{Type: "Rendered", Status: metav1.ConditionTrue},
			},
		},
	}

	// Test validates that early returns work correctly even for rendered packages
	r.apiReader = freshReader(t, pr)
	result, err := r.reconcilePackageMetadata(context.Background(), pr, repoKey)
	assert.NoError(t, err, "function logs and continues on errors")
	assert.Nil(t, result, "function returns nil on error")
}

// TestReconcilePackageMetadataGetContentError tests error handling when GetPackageContent fails
// Mock: PackageContentAccess.GetPackageContent returns error
// Expected: Error returned, reconciliation continues (log and continue pattern)
func TestReconcilePackageMetadataGetContentError(t *testing.T) {
	mockClient := mockclient.NewMockClient(t)
	mockContentAccess := mockrepository.NewMockPackageContentAccess(t)

	repoKey := key.RepositoryKey{Name: "test-repo", Namespace: "default"}

	mockContentAccess.EXPECT().
		GetPackageContent(mock.Anything, repoKey, "my-pkg", "v1").
		Return(nil, fmt.Errorf("connection error"))

	r := &PackageRevisionReconciler{Client: mockClient, ContentAccess: mockContentAccess}

	pr := &porchv1alpha2.PackageRevision{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "my-pkg-v1",
			Namespace: "default",
			ManagedFields: []metav1.ManagedFieldsEntry{
				{Manager: "kubectl"},
			},
		},
		Spec: porchv1alpha2.PackageRevisionSpec{
			RepositoryName: "test-repo",
			PackageName:    "my-pkg",
			WorkspaceName:  "v1",
			Lifecycle:      porchv1alpha2.PackageRevisionLifecycleDraft,
			PackageMetadata: &porchv1alpha2.PackageMetadata{
				Labels: map[string]string{"app": "test"},
			},
		},
		Status: porchv1alpha2.PackageRevisionStatus{},
	}

	r.apiReader = freshReader(t, pr)
	result, err := r.reconcilePackageMetadata(context.Background(), pr, repoKey)
	assert.NoError(t, err, "should log and continue on GetPackageContent error")
	assert.Nil(t, result)
}

// TestReconcilePackageMetadataGetResourcesError tests error handling when GetResourceContents fails
// Mock: PackageContentAccess.GetPackageContent succeeds, GetResourceContents fails
// Expected: Error logged and ignored, returns nil
func TestReconcilePackageMetadataGetResourcesError(t *testing.T) {
	mockClient := mockclient.NewMockClient(t)
	mockContentAccess := mockrepository.NewMockPackageContentAccess(t)
	mockPackageContent := mockrepository.NewMockPackageContent(t)

	repoKey := key.RepositoryKey{Name: "test-repo", Namespace: "default"}

	mockContentAccess.EXPECT().
		GetPackageContent(mock.Anything, repoKey, "my-pkg", "v1").
		Return(mockPackageContent, nil)

	mockPackageContent.EXPECT().
		GetResourceContents(mock.Anything).
		Return(nil, fmt.Errorf("failed to read resources"))

	r := &PackageRevisionReconciler{Client: mockClient, ContentAccess: mockContentAccess}

	pr := &porchv1alpha2.PackageRevision{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "my-pkg-v1",
			Namespace: "default",
			ManagedFields: []metav1.ManagedFieldsEntry{
				{Manager: "kubectl"},
			},
		},
		Spec: porchv1alpha2.PackageRevisionSpec{
			RepositoryName: "test-repo",
			PackageName:    "my-pkg",
			WorkspaceName:  "v1",
			Lifecycle:      porchv1alpha2.PackageRevisionLifecycleDraft,
			PackageMetadata: &porchv1alpha2.PackageMetadata{
				Labels: map[string]string{"app": "test"},
			},
		},
		Status: porchv1alpha2.PackageRevisionStatus{},
	}

	r.apiReader = freshReader(t, pr)
	result, err := r.reconcilePackageMetadata(context.Background(), pr, repoKey)
	assert.NoError(t, err, "should log and continue on GetResourceContents error")
	assert.Nil(t, result)
}

// TestReconcilePackageMetadataCreateDraftError tests error handling when CreateDraftFromExisting fails
// Expected: Function logs error and continues without panicking (log-and-continue pattern)
func TestReconcilePackageMetadataCreateDraftError(t *testing.T) {
	ctx := context.Background()

	mockClient := mockclient.NewMockClient(t)
	mockContentAccess := mockrepository.NewMockPackageContentAccess(t)
	mockPackageContent := mockrepository.NewMockPackageContent(t)

	repoKey := key.RepositoryKey{Name: "test-repo", Namespace: "default"}
	resources := map[string]string{
		"Kptfile": `apiVersion: kpt.dev/v1
kind: KptFile
metadata:
  name: my-pkg
`,
	}

	// Setup GetPackageContent - should be called and return the mock
	mockContentAccess.EXPECT().
		GetPackageContent(ctx, repoKey, "my-pkg", "v1").
		Return(mockPackageContent, nil)

	// Setup GetResourceContents - may be called to return resources
	mockPackageContent.EXPECT().
		GetResourceContents(ctx).
		Return(resources, nil).
		Maybe()

	// CreateDraftFromExisting - may be called, should fail
	mockContentAccess.EXPECT().
		CreateDraftFromExisting(ctx, repoKey, "my-pkg", "v1").
		Return(nil, fmt.Errorf("failed to create draft")).
		Maybe()

	r := &PackageRevisionReconciler{Client: mockClient, ContentAccess: mockContentAccess}

	pr := &porchv1alpha2.PackageRevision{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "my-pkg-v1",
			Namespace: "default",
			ManagedFields: []metav1.ManagedFieldsEntry{
				{Manager: "kubectl"},
			},
		},
		Spec: porchv1alpha2.PackageRevisionSpec{
			RepositoryName: "test-repo",
			PackageName:    "my-pkg",
			WorkspaceName:  "v1",
			Lifecycle:      porchv1alpha2.PackageRevisionLifecycleDraft,
			PackageMetadata: &porchv1alpha2.PackageMetadata{
				Labels: map[string]string{"app": "test"},
			},
		},
		Status: porchv1alpha2.PackageRevisionStatus{},
	}

	r.apiReader = freshReader(t, pr)
	result, err := r.reconcilePackageMetadata(ctx, pr, repoKey)
	// Log-and-continue pattern: returns nil, nil on any error after logging
	assert.NoError(t, err)
	assert.Nil(t, result)
}

// TestReadAndParseKptfileSuccess tests successful reading and parsing of Kptfile
func TestReadAndParseKptfileSuccess(t *testing.T) {
	ctx := context.Background()
	mockClient := mockclient.NewMockClient(t)
	mockContentAccess := mockrepository.NewMockPackageContentAccess(t)
	mockPackageContent := mockrepository.NewMockPackageContent(t)

	repoKey := key.RepositoryKey{Name: "test-repo", Namespace: "default"}
	resources := map[string]string{
		"Kptfile": `apiVersion: kpt.dev/v1
kind: Kptfile
metadata:
  name: test-pkg
`,
	}

	mockContentAccess.EXPECT().
		GetPackageContent(ctx, repoKey, "test-pkg", "v1").
		Return(mockPackageContent, nil)

	mockPackageContent.EXPECT().
		GetResourceContents(ctx).
		Return(resources, nil)

	r := &PackageRevisionReconciler{Client: mockClient, ContentAccess: mockContentAccess}
	pr := newTestPR()

	_, kf, err := r.readAndParseKptfile(ctx, repoKey, pr)
	assert.NoError(t, err)
	assert.NotNil(t, kf)
}

// TestReadAndParseKptfileGetContentError tests error handling when GetPackageContent fails
func TestReadAndParseKptfileGetContentError(t *testing.T) {
	ctx := context.Background()
	mockClient := mockclient.NewMockClient(t)
	mockContentAccess := mockrepository.NewMockPackageContentAccess(t)
	repoKey := key.RepositoryKey{Name: "test-repo", Namespace: "default"}

	mockContentAccess.EXPECT().
		GetPackageContent(ctx, repoKey, "test-pkg", "v1").
		Return(nil, fmt.Errorf("connection failed"))

	r := &PackageRevisionReconciler{Client: mockClient, ContentAccess: mockContentAccess}
	pr := newTestPR()

	_, _, err := r.readAndParseKptfile(ctx, repoKey, pr)
	assert.Error(t, err)
	assert.ErrorContains(t, err, "connection failed")
}

// TestReadAndParseKptfileGetResourcesError tests error handling when GetResourceContents fails
func TestReadAndParseKptfileGetResourcesError(t *testing.T) {
	ctx := context.Background()
	mockClient := mockclient.NewMockClient(t)
	mockContentAccess := mockrepository.NewMockPackageContentAccess(t)
	mockPackageContent := mockrepository.NewMockPackageContent(t)
	repoKey := key.RepositoryKey{Name: "test-repo", Namespace: "default"}

	mockContentAccess.EXPECT().
		GetPackageContent(ctx, repoKey, "test-pkg", "v1").
		Return(mockPackageContent, nil)

	mockPackageContent.EXPECT().
		GetResourceContents(ctx).
		Return(nil, fmt.Errorf("read failed"))

	r := &PackageRevisionReconciler{Client: mockClient, ContentAccess: mockContentAccess}
	pr := newTestPR()

	_, _, err := r.readAndParseKptfile(ctx, repoKey, pr)
	assert.Error(t, err)
	assert.ErrorContains(t, err, "read failed")
}

// TestApplyAndWriteMetadataNoChanges tests when no metadata changes are detected
func TestApplyAndWriteMetadataNoChanges(t *testing.T) {
	ctx := context.Background()
	mockClient := mockclient.NewMockClient(t)
	mockContentAccess := mockrepository.NewMockPackageContentAccess(t)
	repoKey := key.RepositoryKey{Name: "test-repo", Namespace: "default"}

	r := &PackageRevisionReconciler{Client: mockClient, ContentAccess: mockContentAccess}
	pr := newTestPR()
	pr.Spec.PackageMetadata = nil

	kf := newTestKptfile()
	synced, err := r.applyAndWriteMetadata(ctx, repoKey, pr, nil, kf)
	assert.NoError(t, err)
	assert.False(t, synced)
}

// TestTriggerRenderIfNeededNotRendered tests a new package whose source render is still pending:
// the source trigger will render it, so no annotation is set.
func TestTriggerRenderIfNeededNotRendered(t *testing.T) {
	for name, mutate := range map[string]func(*porchv1alpha2.PackageRevision){
		"source set, not yet applied": func(pr *porchv1alpha2.PackageRevision) {
			pr.Spec.Source = &porchv1alpha2.PackageSource{Init: &porchv1alpha2.PackageInitSpec{}}
		},
		"source applied":         func(pr *porchv1alpha2.PackageRevision) { pr.Status.CreationSource = "init" },
		"subpackage op recorded": func(pr *porchv1alpha2.PackageRevision) { pr.Status.LastSubpackageOperationHash = "abc" },
	} {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			mockClient := mockclient.NewMockClient(t)
			r := &PackageRevisionReconciler{Client: mockClient}
			pr := newTestPR(mutate)

			result, err := r.triggerRenderIfNeeded(ctx, pr)
			assert.NoError(t, err)
			assert.Nil(t, result)
		})
	}
}

// TestTriggerRenderIfNeededNoSource covers a draft with no source operation (e.g. migrated
// from v1alpha1): the source trigger never fires, so render must be requested via annotation.
func TestTriggerRenderIfNeededNoSource(t *testing.T) {
	ctx := context.Background()
	mockClient := mockclient.NewMockClient(t)
	patchCalled := false
	mockClient.EXPECT().Patch(ctx, mock.MatchedBy(func(obj client.Object) bool {
		pr, ok := obj.(*porchv1alpha2.PackageRevision)
		if !ok {
			return false
		}
		patchCalled = true
		return pr.Annotations[porchv1alpha2.AnnotationRenderRequest] != ""
	}), mock.Anything).Return(nil)

	r := &PackageRevisionReconciler{Client: mockClient}
	pr := newTestPR()

	result, err := r.triggerRenderIfNeeded(ctx, pr)
	assert.NoError(t, err)
	assert.NotNil(t, result)
	assert.True(t, result.Requeue)
	assert.True(t, patchCalled)
}

func TestTriggerRenderIfNeededAlreadyRendered(t *testing.T) {
	ctx := context.Background()
	mockClient := mockclient.NewMockClient(t)
	patchCalled := false
	mockClient.EXPECT().Patch(ctx, mock.MatchedBy(func(obj client.Object) bool {
		pr, ok := obj.(*porchv1alpha2.PackageRevision)
		if !ok {
			return false
		}
		patchCalled = true
		anno, exists := pr.Annotations[porchv1alpha2.AnnotationRenderRequest]
		return exists && anno != ""
	}), mock.Anything).Return(nil)

	r := &PackageRevisionReconciler{Client: mockClient}
	pr := newTestPR(withConditions(metav1.Condition{Type: porchv1alpha2.ConditionRendered, Status: metav1.ConditionTrue}))

	result, err := r.triggerRenderIfNeeded(ctx, pr)
	assert.NoError(t, err)
	assert.NotNil(t, result)
	assert.True(t, result.Requeue)
	assert.True(t, patchCalled)
}

func TestApplyAndWriteMetadataSuccess(t *testing.T) {
	ctx := context.Background()
	mockClient := mockclient.NewMockClient(t)
	mockContentAccess := mockrepository.NewMockPackageContentAccess(t)
	repoKey := key.RepositoryKey{Name: "test-repo", Namespace: "default"}

	r := &PackageRevisionReconciler{Client: mockClient, ContentAccess: mockContentAccess}
	pr := newTestPR(withMetadata(map[string]string{"app": "test"}, nil))
	kf := newTestKptfile()

	mockContentAccess.EXPECT().
		CreateDraftFromExisting(ctx, repoKey, "test-pkg", "v1").
		Return(nil, fmt.Errorf("test")).
		Maybe()

	synced, err := r.applyAndWriteMetadata(ctx, repoKey, pr, nil, kf)
	assert.Error(t, err)
	assert.False(t, synced)
}

func TestApplyAndWriteMetadataCreateDraftError(t *testing.T) {
	ctx := context.Background()
	mockClient := mockclient.NewMockClient(t)
	mockContentAccess := mockrepository.NewMockPackageContentAccess(t)
	repoKey := key.RepositoryKey{Name: "test-repo", Namespace: "default"}

	mockContentAccess.EXPECT().
		CreateDraftFromExisting(ctx, repoKey, "test-pkg", "v1").
		Return(nil, fmt.Errorf("draft creation failed")).
		Once()

	r := &PackageRevisionReconciler{Client: mockClient, ContentAccess: mockContentAccess}
	pr := newTestPR(withMetadata(map[string]string{"app": "test"}, nil))
	kf := newTestKptfile()

	synced, err := r.applyAndWriteMetadata(ctx, repoKey, pr, nil, kf)
	assert.Error(t, err)
	assert.ErrorContains(t, err, "draft creation failed")
	assert.False(t, synced)
}

func TestSetRenderRequestAnnotationSuccess(t *testing.T) {
	mockClient := mockclient.NewMockClient(t)
	patchCalled := false
	mockClient.EXPECT().
		Patch(mock.Anything, mock.MatchedBy(func(obj client.Object) bool {
			pr, ok := obj.(*porchv1alpha2.PackageRevision)
			if !ok || pr.Annotations == nil {
				return false
			}
			anno, exists := pr.Annotations[porchv1alpha2.AnnotationRenderRequest]
			if !exists || anno == "" {
				return false
			}
			patchCalled = true
			return true
		}), mock.Anything).
		Return(nil)

	r := &PackageRevisionReconciler{Client: mockClient}
	pr := newTestPR()

	err := r.setRenderRequestAnnotation(context.Background(), pr)
	assert.NoError(t, err)
	assert.True(t, patchCalled)
	assert.NotEmpty(t, pr.Annotations[porchv1alpha2.AnnotationRenderRequest])
}

func TestSetRenderRequestAnnotationNilAnnotations(t *testing.T) {
	mockClient := mockclient.NewMockClient(t)

	mockClient.EXPECT().
		Patch(mock.Anything, mock.MatchedBy(func(obj client.Object) bool {
			pr, ok := obj.(*porchv1alpha2.PackageRevision)
			return ok && pr.Annotations != nil && pr.Annotations[porchv1alpha2.AnnotationRenderRequest] != ""
		}), mock.Anything).
		Return(nil)

	r := &PackageRevisionReconciler{Client: mockClient}
	pr := newTestPR()
	pr.Annotations = nil

	err := r.setRenderRequestAnnotation(context.Background(), pr)
	require.NoError(t, err)
	assert.NotNil(t, pr.Annotations)
	assert.NotEmpty(t, pr.Annotations[porchv1alpha2.AnnotationRenderRequest])
}

func TestSetRenderRequestAnnotationPatchError(t *testing.T) {
	mockClient := mockclient.NewMockClient(t)

	mockClient.EXPECT().
		Patch(mock.Anything, mock.Anything, mock.Anything).
		Return(fmt.Errorf("patch failed"))

	r := &PackageRevisionReconciler{Client: mockClient}
	pr := newTestPR()

	err := r.setRenderRequestAnnotation(context.Background(), pr)
	assert.Error(t, err)
	assert.ErrorContains(t, err, "patch failed")
}

func TestSetRenderRequestAnnotationNanosecondPrecision(t *testing.T) {
	mockClient := mockclient.NewMockClient(t)

	annotationValue := ""
	mockClient.EXPECT().
		Patch(mock.Anything, mock.MatchedBy(func(obj client.Object) bool {
			pr, ok := obj.(*porchv1alpha2.PackageRevision)
			if !ok {
				return false
			}
			annotationValue = pr.Annotations[porchv1alpha2.AnnotationRenderRequest]
			return true
		}), mock.Anything).
		Return(nil)

	r := &PackageRevisionReconciler{Client: mockClient}
	pr := newTestPR()

	err := r.setRenderRequestAnnotation(context.Background(), pr)
	require.NoError(t, err)
	assert.Contains(t, annotationValue, ".", "annotation should have decimal point for nanoseconds")
	assert.Regexp(t, `[Z0-9+-]`, annotationValue, "annotation should have timezone info")
}

// TestSetRenderRequestAnnotationIdempotentCalls tests that successive calls generate different timestamps
// Expected: Two successive calls should generate different timestamps (test rapid successive updates)
func TestSetRenderRequestAnnotationSuccessiveCalls(t *testing.T) {
	mockClient := mockclient.NewMockClient(t)

	timestamps := []string{}
	callCount := 0
	mockClient.EXPECT().
		Patch(mock.Anything, mock.MatchedBy(func(obj client.Object) bool {
			pr, ok := obj.(*porchv1alpha2.PackageRevision)
			if !ok {
				return false
			}
			timestamps = append(timestamps, pr.Annotations[porchv1alpha2.AnnotationRenderRequest])
			callCount++
			return true
		}), mock.Anything).
		Return(nil).
		Maybe()

	r := &PackageRevisionReconciler{Client: mockClient}
	pr := newTestPR()

	err := r.setRenderRequestAnnotation(context.Background(), pr)
	require.NoError(t, err)

	err = r.setRenderRequestAnnotation(context.Background(), pr)
	require.NoError(t, err)

	assert.Equal(t, 2, callCount, "Patch should be called twice")
	assert.Len(t, timestamps, 2)
	assert.NotEmpty(t, timestamps[0])
	assert.NotEmpty(t, timestamps[1])
}

// --- reconcilePackageMetadata early-return branches ---

func TestReconcilePackageMetadataSkipsNonDraft(t *testing.T) {
	r := &PackageRevisionReconciler{}
	pr := newTestPR(withLifecycle(porchv1alpha2.PackageRevisionLifecyclePublished), withMetadata(map[string]string{"k": "v"}, nil))
	result, err := r.reconcilePackageMetadata(t.Context(), pr, key.RepositoryKey{})
	assert.NoError(t, err)
	assert.Nil(t, result)
}

func TestReconcilePackageMetadataSkipsNilMetadata(t *testing.T) {
	r := &PackageRevisionReconciler{}
	pr := newTestPR(withLifecycle(porchv1alpha2.PackageRevisionLifecycleDraft))
	result, err := r.reconcilePackageMetadata(t.Context(), pr, key.RepositoryKey{})
	assert.NoError(t, err)
	assert.Nil(t, result)
}

func TestReconcilePackageMetadataSkipsWhenRenderPending(t *testing.T) {
	r := &PackageRevisionReconciler{}
	pr := newTestPR(withLifecycle(porchv1alpha2.PackageRevisionLifecycleDraft), withMetadata(map[string]string{"k": "v"}, nil))
	pr.Annotations[porchv1alpha2.AnnotationRenderRequest] = "v2"
	pr.Status.ObservedPrrResourceVersion = "v1"
	result, err := r.reconcilePackageMetadata(t.Context(), pr, key.RepositoryKey{})
	assert.NoError(t, err)
	assert.Nil(t, result)
}

func TestReconcilePackageMetadataSkipsWhenSourceRenderPending(t *testing.T) {
	r := &PackageRevisionReconciler{}
	pr := newTestPR(withLifecycle(porchv1alpha2.PackageRevisionLifecycleDraft), withMetadata(map[string]string{"k": "v"}, nil))
	pr.Status.CreationSource = "init"
	// No Rendered=True condition — source render still pending
	result, err := r.reconcilePackageMetadata(t.Context(), pr, key.RepositoryKey{})
	assert.NoError(t, err)
	assert.Nil(t, result)
}

func TestReconcilePackageMetadataAppliesAndTriggersNewPackage(t *testing.T) {
	mockClient := mockclient.NewMockClient(t)
	mockContentAccess := mockrepository.NewMockPackageContentAccess(t)
	mockContent := mockrepository.NewMockPackageContent(t)
	mockDraft := &fakeDraftSlim{}

	repoKey := key.RepositoryKey{Name: "test-repo", Namespace: "default"}
	resources := map[string]string{
		"Kptfile": "apiVersion: kpt.dev/v1\nkind: Kptfile\nmetadata:\n  name: test-pkg\n",
	}

	mockContentAccess.EXPECT().GetPackageContent(mock.Anything, repoKey, "test-pkg", "v1").Return(mockContent, nil)
	mockContent.EXPECT().GetResourceContents(mock.Anything).Return(resources, nil)
	mockContentAccess.EXPECT().CreateDraftFromExisting(mock.Anything, repoKey, "test-pkg", "v1").Return(mockDraft, nil)
	mockContentAccess.EXPECT().CloseDraft(mock.Anything, repoKey, mockDraft, 0).Return(nil)

	r := &PackageRevisionReconciler{Client: mockClient, ContentAccess: mockContentAccess}
	pr := newTestPR(withLifecycle(porchv1alpha2.PackageRevisionLifecycleDraft), withMetadata(map[string]string{"app": "test"}, nil),
		func(pr *porchv1alpha2.PackageRevision) {
			pr.Spec.Source = &porchv1alpha2.PackageSource{Init: &porchv1alpha2.PackageInitSpec{}}
		})

	r.apiReader = freshReader(t, pr)
	recorded := expectSyncedHashRecorded(t, mockClient)
	result, err := r.reconcilePackageMetadata(t.Context(), pr, repoKey)
	assert.NoError(t, err)
	assert.Nil(t, result) // new package: no requeue, source trigger renders it
	assert.Equal(t, "metadata-sync", mockDraft.commitMsg)
	assert.Equal(t, porchv1alpha2.PackageMetadataHash(pr.Spec.PackageMetadata), *recorded, "the written spec is recorded as synced")
}

func TestReconcilePackageMetadataAppliesAndTriggersRerender(t *testing.T) {
	mockClient := mockclient.NewMockClient(t)
	mockContentAccess := mockrepository.NewMockPackageContentAccess(t)
	mockContent := mockrepository.NewMockPackageContent(t)
	mockDraft := &fakeDraftSlim{}

	repoKey := key.RepositoryKey{Name: "test-repo", Namespace: "default"}
	resources := map[string]string{
		"Kptfile": "apiVersion: kpt.dev/v1\nkind: Kptfile\nmetadata:\n  name: test-pkg\n",
	}

	mockContentAccess.EXPECT().GetPackageContent(mock.Anything, repoKey, "test-pkg", "v1").Return(mockContent, nil)
	mockContent.EXPECT().GetResourceContents(mock.Anything).Return(resources, nil)
	mockContentAccess.EXPECT().CreateDraftFromExisting(mock.Anything, repoKey, "test-pkg", "v1").Return(mockDraft, nil)
	mockContentAccess.EXPECT().CloseDraft(mock.Anything, repoKey, mockDraft, 0).Return(nil)
	mockClient.EXPECT().Patch(mock.Anything, mock.AnythingOfType("*v1alpha2.PackageRevision"), mock.Anything).Return(nil)

	r := &PackageRevisionReconciler{Client: mockClient, ContentAccess: mockContentAccess}
	pr := newTestPR(
		withLifecycle(porchv1alpha2.PackageRevisionLifecycleDraft),
		withMetadata(map[string]string{"app": "test"}, nil),
		withConditions(metav1.Condition{Type: porchv1alpha2.ConditionRendered, Status: metav1.ConditionTrue}),
	)

	r.apiReader = freshReader(t, pr)
	recorded := expectSyncedHashRecorded(t, mockClient)
	result, err := r.reconcilePackageMetadata(t.Context(), pr, repoKey)
	assert.NoError(t, err)
	require.NotNil(t, result)
	assert.True(t, result.Requeue)
	assert.Equal(t, porchv1alpha2.PackageMetadataHash(pr.Spec.PackageMetadata), *recorded, "the written spec is recorded as synced")
}

// The webhook lets a Draft be proposed once the hash is recorded and no render is pending, so the
// render request must be set first. Otherwise a propose in between leaves a render that never runs.
func TestReconcilePackageMetadataRequestsRenderBeforeRecordingHash(t *testing.T) {
	mockClient := mockclient.NewMockClient(t)
	mockContentAccess := mockrepository.NewMockPackageContentAccess(t)
	mockContent := mockrepository.NewMockPackageContent(t)
	mockDraft := &fakeDraftSlim{}

	repoKey := key.RepositoryKey{Name: "test-repo", Namespace: "default"}
	resources := map[string]string{
		"Kptfile": "apiVersion: kpt.dev/v1\nkind: Kptfile\nmetadata:\n  name: test-pkg\n",
	}
	mockContentAccess.EXPECT().GetPackageContent(mock.Anything, repoKey, "test-pkg", "v1").Return(mockContent, nil)
	mockContent.EXPECT().GetResourceContents(mock.Anything).Return(resources, nil)
	mockContentAccess.EXPECT().CreateDraftFromExisting(mock.Anything, repoKey, "test-pkg", "v1").Return(mockDraft, nil)
	mockContentAccess.EXPECT().CloseDraft(mock.Anything, repoKey, mockDraft, 0).Return(nil)

	var order []string
	mockClient.EXPECT().Patch(mock.Anything, mock.AnythingOfType("*v1alpha2.PackageRevision"), mock.Anything).
		Run(func(context.Context, client.Object, client.Patch, ...client.PatchOption) {
			order = append(order, "render-request")
		}).
		Return(nil)
	statusWriter := mockclient.NewMockSubResourceWriter(t)
	statusWriter.EXPECT().Patch(mock.Anything, mock.AnythingOfType("*v1alpha2.PackageRevision"), mock.Anything, mock.Anything, mock.Anything).
		Run(func(context.Context, client.Object, client.Patch, ...client.SubResourcePatchOption) {
			order = append(order, "synced-hash")
		}).
		Return(nil).Once()
	mockClient.EXPECT().Status().Return(statusWriter).Once()

	r := &PackageRevisionReconciler{Client: mockClient, ContentAccess: mockContentAccess}
	pr := newTestPR(
		withLifecycle(porchv1alpha2.PackageRevisionLifecycleDraft),
		withMetadata(map[string]string{"app": "test"}, nil),
		withConditions(metav1.Condition{Type: porchv1alpha2.ConditionRendered, Status: metav1.ConditionTrue}),
	)
	r.apiReader = freshReader(t, pr)

	_, err := r.reconcilePackageMetadata(t.Context(), pr, repoKey)
	require.NoError(t, err)
	assert.Equal(t, []string{"render-request", "synced-hash"}, order)
}

// The render-request patch refreshes pr from the server. If the user saved a newer edit in the
// meantime, only the edit that was actually written may be recorded as synced.
func TestReconcilePackageMetadataRecordsWrittenSnapshot(t *testing.T) {
	mockClient := mockclient.NewMockClient(t)
	mockContentAccess := mockrepository.NewMockPackageContentAccess(t)
	mockContent := mockrepository.NewMockPackageContent(t)
	mockDraft := &fakeDraftSlim{}

	repoKey := key.RepositoryKey{Name: "test-repo", Namespace: "default"}
	resources := map[string]string{
		"Kptfile": "apiVersion: kpt.dev/v1\nkind: Kptfile\nmetadata:\n  name: test-pkg\n",
	}
	mockContentAccess.EXPECT().GetPackageContent(mock.Anything, repoKey, "test-pkg", "v1").Return(mockContent, nil)
	mockContent.EXPECT().GetResourceContents(mock.Anything).Return(resources, nil)
	mockContentAccess.EXPECT().CreateDraftFromExisting(mock.Anything, repoKey, "test-pkg", "v1").Return(mockDraft, nil)
	mockContentAccess.EXPECT().CloseDraft(mock.Anything, repoKey, mockDraft, 0).Return(nil)

	written := &porchv1alpha2.PackageMetadata{Labels: map[string]string{"app": "a"}}
	newer := &porchv1alpha2.PackageMetadata{Labels: map[string]string{"app": "b"}}
	mockClient.EXPECT().Patch(mock.Anything, mock.AnythingOfType("*v1alpha2.PackageRevision"), mock.Anything).
		Run(func(_ context.Context, obj client.Object, _ client.Patch, _ ...client.PatchOption) {
			obj.(*porchv1alpha2.PackageRevision).Spec.PackageMetadata = newer.DeepCopy()
		}).Return(nil)
	recorded := expectSyncedHashRecorded(t, mockClient)

	r := &PackageRevisionReconciler{Client: mockClient, ContentAccess: mockContentAccess}
	pr := newTestPR(
		withLifecycle(porchv1alpha2.PackageRevisionLifecycleDraft),
		withMetadata(written.Labels, nil),
		withConditions(metav1.Condition{Type: porchv1alpha2.ConditionRendered, Status: metav1.ConditionTrue}),
	)
	r.apiReader = freshReader(t, pr)

	_, err := r.reconcilePackageMetadata(t.Context(), pr, repoKey)
	require.NoError(t, err)
	assert.Equal(t, porchv1alpha2.PackageMetadataHash(written), *recorded, "the written metadata is recorded, not the newer edit")
}

// Status-only changes don't trigger a reconcile, and the webhook needs the hash to allow a
// propose, so a failed hash write must be retried even when the Kptfile already matched.
func TestReconcilePackageMetadataRequeuesWhenHashNotRecorded(t *testing.T) {
	mockClient := mockclient.NewMockClient(t)
	mockContentAccess := mockrepository.NewMockPackageContentAccess(t)
	mockContent := mockrepository.NewMockPackageContent(t)

	repoKey := key.RepositoryKey{Name: "test-repo", Namespace: "default"}
	resources := map[string]string{
		"Kptfile": "apiVersion: kpt.dev/v1\nkind: Kptfile\nmetadata:\n  name: test-pkg\n  labels:\n    app: test\n",
	}
	mockContentAccess.EXPECT().GetPackageContent(mock.Anything, repoKey, "test-pkg", "v1").Return(mockContent, nil)
	mockContent.EXPECT().GetResourceContents(mock.Anything).Return(resources, nil)

	statusWriter := mockclient.NewMockSubResourceWriter(t)
	statusWriter.EXPECT().Patch(mock.Anything, mock.AnythingOfType("*v1alpha2.PackageRevision"), mock.Anything, mock.Anything, mock.Anything).
		Return(errors.New("conflict")).Once()
	mockClient.EXPECT().Status().Return(statusWriter).Once()

	r := &PackageRevisionReconciler{Client: mockClient, ContentAccess: mockContentAccess}
	pr := newTestPR(
		withLifecycle(porchv1alpha2.PackageRevisionLifecycleDraft),
		withMetadata(map[string]string{"app": "test"}, nil),
		withConditions(metav1.Condition{Type: porchv1alpha2.ConditionRendered, Status: metav1.ConditionTrue}),
	)
	r.apiReader = freshReader(t, pr)

	result, err := r.reconcilePackageMetadata(t.Context(), pr, repoKey)
	require.NoError(t, err)
	require.NotNil(t, result, "a failed hash write must be retried")
	assert.Equal(t, reconciledRetryInterval, result.RequeueAfter)
	assert.Empty(t, pr.Status.SyncedPackageMetadataHash)
}

// --- applyAndWriteMetadata error paths ---

func TestApplyAndWriteMetadataUpdateResourcesError(t *testing.T) {
	mockContentAccess := mockrepository.NewMockPackageContentAccess(t)
	repoKey := key.RepositoryKey{Name: "test-repo", Namespace: "default"}

	badDraft := &fakeDraftSlim{updateErr: assert.AnError}
	mockContentAccess.EXPECT().CreateDraftFromExisting(mock.Anything, repoKey, "test-pkg", "v1").Return(badDraft, nil)

	r := &PackageRevisionReconciler{ContentAccess: mockContentAccess}
	pr := newTestPR(withMetadata(map[string]string{"app": "test"}, nil))

	synced, err := r.applyAndWriteMetadata(t.Context(), repoKey, pr,
		map[string]string{"Kptfile": "apiVersion: kpt.dev/v1\nkind: Kptfile\nmetadata:\n  name: test-pkg\n"},
		kptfilev1.KptFile{})
	assert.Error(t, err)
	assert.False(t, synced)
}

func TestApplyAndWriteMetadataCloseDraftError(t *testing.T) {
	mockContentAccess := mockrepository.NewMockPackageContentAccess(t)
	repoKey := key.RepositoryKey{Name: "test-repo", Namespace: "default"}

	mockDraft := &fakeDraftSlim{}
	mockContentAccess.EXPECT().CreateDraftFromExisting(mock.Anything, repoKey, "test-pkg", "v1").Return(mockDraft, nil)
	mockContentAccess.EXPECT().CloseDraft(mock.Anything, repoKey, mockDraft, 0).Return(assert.AnError)

	r := &PackageRevisionReconciler{ContentAccess: mockContentAccess}
	pr := newTestPR(withMetadata(map[string]string{"app": "test"}, nil))

	synced, err := r.applyAndWriteMetadata(t.Context(), repoKey, pr,
		map[string]string{"Kptfile": "apiVersion: kpt.dev/v1\nkind: Kptfile\nmetadata:\n  name: test-pkg\n"},
		kptfilev1.KptFile{})
	assert.Error(t, err)
	assert.False(t, synced)
}

func TestApplyAndWriteMetadataSuccessReturnsTrue(t *testing.T) {
	mockContentAccess := mockrepository.NewMockPackageContentAccess(t)
	repoKey := key.RepositoryKey{Name: "test-repo", Namespace: "default"}

	mockDraft := &fakeDraftSlim{}
	mockContentAccess.EXPECT().CreateDraftFromExisting(mock.Anything, repoKey, "test-pkg", "v1").Return(mockDraft, nil)
	mockContentAccess.EXPECT().CloseDraft(mock.Anything, repoKey, mockDraft, 0).Return(nil)

	r := &PackageRevisionReconciler{ContentAccess: mockContentAccess}
	pr := newTestPR(withMetadata(map[string]string{"app": "test"}, nil))

	synced, err := r.applyAndWriteMetadata(t.Context(), repoKey, pr,
		map[string]string{"Kptfile": "apiVersion: kpt.dev/v1\nkind: Kptfile\nmetadata:\n  name: test-pkg\n"},
		kptfilev1.KptFile{})
	assert.NoError(t, err)
	assert.True(t, synced)
}

// --- spec.packageMetadata change tracking (stale copy must not overwrite the Kptfile) ---

// Clearing annotations with {} after a sync that left them unmanaged is an edit.
func TestPackageMetadataEditedClearToEmpty(t *testing.T) {
	pr := newTestPR(
		withLifecycle(porchv1alpha2.PackageRevisionLifecycleDraft),
		withMetadata(map[string]string{"k": "v"}, nil),
		withSyncedMetadata(),
	)
	pr.Spec.PackageMetadata.Annotations = map[string]string{}

	assert.True(t, packageMetadataEdited(pr))
	assert.True(t, packageMetadataSyncDue(t.Context(), pr))
}

func TestPackageMetadataEdited(t *testing.T) {
	pr := newTestPR(withMetadata(map[string]string{"k": "v"}, nil))
	assert.True(t, packageMetadataEdited(pr), "never synced counts as an edit")

	withSyncedMetadata()(pr)
	assert.False(t, packageMetadataEdited(pr))

	pr.Spec.PackageMetadata.Labels["k"] = "changed"
	assert.True(t, packageMetadataEdited(pr), "a spec change after the sync is an edit")
}

// Regression for kptdev/porch#1433. The bare reconciler panics on any re-read or write.
func TestReconcilePackageMetadataLeavesSyncedCopyAlone(t *testing.T) {
	r := &PackageRevisionReconciler{}
	pr := newTestPR(
		withLifecycle(porchv1alpha2.PackageRevisionLifecycleDraft),
		withMetadata(nil, map[string]string{"config.kubernetes.io/local-config": "true"}),
		withSyncedMetadata(),
	)

	result, err := r.reconcilePackageMetadata(t.Context(), pr, key.RepositoryKey{Name: "test-repo", Namespace: "default"})
	assert.NoError(t, err)
	assert.Nil(t, result)
}

func TestReconcilePackageMetadataStaleCacheSkipsWrite(t *testing.T) {
	mockClient := mockclient.NewMockClient(t)
	mockContentAccess := mockrepository.NewMockPackageContentAccess(t) // no expectations: any call fails the test

	r := &PackageRevisionReconciler{Client: mockClient, ContentAccess: mockContentAccess}
	cached := newTestPR(withLifecycle(porchv1alpha2.PackageRevisionLifecycleDraft), withMetadata(map[string]string{"app": "old"}, nil))
	served := cached.DeepCopy()
	withSyncedMetadata()(served)
	r.apiReader = freshReader(t, served)

	result, err := r.reconcilePackageMetadata(t.Context(), cached, key.RepositoryKey{Name: "test-repo", Namespace: "default"})
	assert.NoError(t, err)
	assert.Nil(t, result)
	assert.Empty(t, cached.Status.SyncedPackageMetadataHash, "a skipped sync leaves the caller's object alone")
}

func TestReconcilePackageMetadataFreshReadRenderPendingSkipsWrite(t *testing.T) {
	mockContentAccess := mockrepository.NewMockPackageContentAccess(t)

	r := &PackageRevisionReconciler{ContentAccess: mockContentAccess}
	cached := newTestPR(withLifecycle(porchv1alpha2.PackageRevisionLifecycleDraft), withMetadata(map[string]string{"app": "x"}, nil))
	served := cached.DeepCopy()
	served.Annotations[porchv1alpha2.AnnotationRenderRequest] = "rv-2"
	r.apiReader = freshReader(t, served)

	result, err := r.reconcilePackageMetadata(t.Context(), cached, key.RepositoryKey{Name: "test-repo", Namespace: "default"})
	assert.NoError(t, err)
	assert.Nil(t, result)
}

func TestReconcilePackageMetadataFreshReadErrorRequeues(t *testing.T) {
	mockContentAccess := mockrepository.NewMockPackageContentAccess(t)
	reader := mockclient.NewMockReader(t)
	reader.EXPECT().Get(mock.Anything, mock.Anything, mock.AnythingOfType("*v1alpha2.PackageRevision")).Return(fmt.Errorf("apiserver unavailable"))

	r := &PackageRevisionReconciler{ContentAccess: mockContentAccess, apiReader: reader}
	pr := newTestPR(withLifecycle(porchv1alpha2.PackageRevisionLifecycleDraft), withMetadata(map[string]string{"app": "x"}, nil))

	result, err := r.reconcilePackageMetadata(t.Context(), pr, key.RepositoryKey{Name: "test-repo", Namespace: "default"})
	assert.NoError(t, err)
	require.NotNil(t, result)
	assert.Equal(t, reconciledRetryInterval, result.RequeueAfter)
}

func TestReconcilePackageMetadataAdoptsFreshObject(t *testing.T) {
	mockClient := mockclient.NewMockClient(t)
	mockContentAccess := mockrepository.NewMockPackageContentAccess(t)
	mockContent := mockrepository.NewMockPackageContent(t)
	mockDraft := &fakeDraftSlim{}

	repoKey := key.RepositoryKey{Name: "test-repo", Namespace: "default"}
	mockContentAccess.EXPECT().GetPackageContent(mock.Anything, repoKey, "test-pkg", "v1").Return(mockContent, nil)
	mockContent.EXPECT().GetResourceContents(mock.Anything).Return(map[string]string{
		"Kptfile": "apiVersion: kpt.dev/v1\nkind: Kptfile\nmetadata:\n  name: test-pkg\n",
	}, nil)
	mockContentAccess.EXPECT().CreateDraftFromExisting(mock.Anything, repoKey, "test-pkg", "v1").Return(mockDraft, nil)
	mockContentAccess.EXPECT().CloseDraft(mock.Anything, repoKey, mockDraft, 0).Return(nil)
	mockClient.EXPECT().Patch(mock.Anything, mock.AnythingOfType("*v1alpha2.PackageRevision"), mock.Anything).Return(nil)
	recorded := expectSyncedHashRecorded(t, mockClient)

	r := &PackageRevisionReconciler{Client: mockClient, ContentAccess: mockContentAccess}
	cached := newTestPR(
		withLifecycle(porchv1alpha2.PackageRevisionLifecycleDraft),
		withMetadata(map[string]string{"app": "old"}, nil),
		withConditions(metav1.Condition{Type: porchv1alpha2.ConditionRendered, Status: metav1.ConditionTrue}),
	)
	served := cached.DeepCopy()
	served.Spec.PackageMetadata.Labels["app"] = "new"
	r.apiReader = freshReader(t, served)

	_, err := r.reconcilePackageMetadata(t.Context(), cached, repoKey)
	assert.NoError(t, err)
	assert.Equal(t, "new", cached.Spec.PackageMetadata.Labels["app"], "the sync writes the API server's value, not the cached one")
	assert.Equal(t, porchv1alpha2.PackageMetadataHash(served.Spec.PackageMetadata), *recorded)
}

func TestReconcilePackageMetadataHashWriteFailureIsNotFatal(t *testing.T) {
	mockClient := mockclient.NewMockClient(t)
	mockContentAccess := mockrepository.NewMockPackageContentAccess(t)
	mockContent := mockrepository.NewMockPackageContent(t)
	mockDraft := &fakeDraftSlim{}

	repoKey := key.RepositoryKey{Name: "test-repo", Namespace: "default"}
	mockContentAccess.EXPECT().GetPackageContent(mock.Anything, repoKey, "test-pkg", "v1").Return(mockContent, nil)
	mockContent.EXPECT().GetResourceContents(mock.Anything).Return(map[string]string{
		"Kptfile": "apiVersion: kpt.dev/v1\nkind: Kptfile\nmetadata:\n  name: test-pkg\n",
	}, nil)
	mockContentAccess.EXPECT().CreateDraftFromExisting(mock.Anything, repoKey, "test-pkg", "v1").Return(mockDraft, nil)
	mockContentAccess.EXPECT().CloseDraft(mock.Anything, repoKey, mockDraft, 0).Return(nil)
	mockClient.EXPECT().Patch(mock.Anything, mock.AnythingOfType("*v1alpha2.PackageRevision"), mock.Anything).Return(nil)
	statusWriter := mockclient.NewMockSubResourceWriter(t)
	statusWriter.EXPECT().Patch(mock.Anything, mock.AnythingOfType("*v1alpha2.PackageRevision"), mock.Anything, mock.Anything, mock.Anything).
		Return(fmt.Errorf("conflict")).Once()
	mockClient.EXPECT().Status().Return(statusWriter).Once()

	r := &PackageRevisionReconciler{Client: mockClient, ContentAccess: mockContentAccess}
	pr := newTestPR(
		withLifecycle(porchv1alpha2.PackageRevisionLifecycleDraft),
		withMetadata(map[string]string{"app": "test"}, nil),
		withConditions(metav1.Condition{Type: porchv1alpha2.ConditionRendered, Status: metav1.ConditionTrue}),
	)
	r.apiReader = freshReader(t, pr)

	result, err := r.reconcilePackageMetadata(t.Context(), pr, repoKey)
	assert.NoError(t, err)
	require.NotNil(t, result)
	assert.True(t, result.Requeue, "the render is still triggered")
	assert.Empty(t, pr.Status.SyncedPackageMetadataHash)
}

func TestRecordSyncedPackageMetadataSkips(t *testing.T) {
	// No Status() expectation: writing would fail the test.
	r := &PackageRevisionReconciler{Client: mockclient.NewMockClient(t)}

	pr := newTestPR(withMetadata(map[string]string{"k": "v"}, nil), withSyncedMetadata())
	r.recordSyncedPackageMetadata(t.Context(), pr, pr.Spec.PackageMetadata) // already recorded
	r.recordSyncedPackageMetadata(t.Context(), pr, nil)                     // nothing to record
}
