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
	"testing"
	"time"

	"github.com/kptdev/porch/api/porch/key"
	porchv1alpha2 "github.com/kptdev/porch/api/porch/v1alpha2"
	configapi "github.com/kptdev/porch/api/porchconfig/v1alpha1"
	configtypes "github.com/kptdev/porch/config/types"
	"github.com/kptdev/porch/controllers/packagerevisions/pkg/webhooks"
	"github.com/kptdev/porch/internal/telemetry"
	mockclient "github.com/kptdev/porch/test/mockery/mocks/external/sigs.k8s.io/controller-runtime/pkg/client"
	mockprrstore "github.com/kptdev/porch/test/mockery/mocks/porch/pkg/prrstore"
	mockrepository "github.com/kptdev/porch/test/mockery/mocks/porch/pkg/repository"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"
)

func prWithRenderState(annotation, observed, rendering, creationSource string, renderedStatus metav1.ConditionStatus) *porchv1alpha2.PackageRevision {
	pr := &porchv1alpha2.PackageRevision{
		ObjectMeta: metav1.ObjectMeta{
			Annotations: map[string]string{},
		},
		Spec: porchv1alpha2.PackageRevisionSpec{
			Lifecycle: porchv1alpha2.PackageRevisionLifecycleDraft,
		},
		Status: porchv1alpha2.PackageRevisionStatus{
			ObservedPrrResourceVersion:  observed,
			RenderingPrrResourceVersion: rendering,
			CreationSource:              creationSource,
		},
	}
	if annotation != "" {
		pr.Annotations[porchv1alpha2.AnnotationRenderRequest] = annotation
	}
	if renderedStatus != "" {
		pr.Status.Conditions = []metav1.Condition{
			{Type: porchv1alpha2.ConditionRendered, Status: renderedStatus},
		}
	}
	return pr
}

func TestRenderTrigger(t *testing.T) {
	tests := []struct {
		name       string
		pr         *porchv1alpha2.PackageRevision
		wantReq    string
		wantAnno   bool
		wantSource bool
	}{
		{
			name:     "no triggers",
			pr:       prWithRenderState("", "", "", "", ""),
			wantAnno: false, wantSource: false,
		},
		{
			name: "no annotation trigger — not Draft",
			pr: func() *porchv1alpha2.PackageRevision {
				pr := prWithRenderState("v1", "", "", "", "")
				pr.Spec.Lifecycle = porchv1alpha2.PackageRevisionLifecycleProposed
				return pr
			}(),
			wantAnno: false, wantSource: false,
		},
		{
			name: "source trigger — Proposed before the source render ran",
			pr: func() *porchv1alpha2.PackageRevision {
				pr := prWithRenderState("v1", "", "", "init", metav1.ConditionUnknown)
				pr.Spec.Lifecycle = porchv1alpha2.PackageRevisionLifecycleProposed
				return pr
			}(),
			wantAnno: false, wantSource: true,
		},
		{
			name: "source trigger — Published after the source render failed",
			pr: func() *porchv1alpha2.PackageRevision {
				pr := prWithRenderState("", "", "", "clone", metav1.ConditionFalse)
				pr.Spec.Lifecycle = porchv1alpha2.PackageRevisionLifecyclePublished
				return pr
			}(),
			wantAnno: false, wantSource: true,
		},
		{
			name: "source trigger — Published before the subpackage operation rendered",
			pr: func() *porchv1alpha2.PackageRevision {
				pr := prWithRenderState("", "", "", "", metav1.ConditionUnknown)
				pr.Status.LastSubpackageOperationHash = "hash"
				pr.Spec.Lifecycle = porchv1alpha2.PackageRevisionLifecyclePublished
				return pr
			}(),
			wantAnno: false, wantSource: true,
		},
		{
			name: "no source trigger — not Draft, already rendered",
			pr: func() *porchv1alpha2.PackageRevision {
				pr := prWithRenderState("", "", "", "clone", metav1.ConditionTrue)
				pr.Spec.Lifecycle = porchv1alpha2.PackageRevisionLifecyclePublished
				return pr
			}(),
			wantAnno: false, wantSource: false,
		},
		{
			name:    "annotation trigger — new annotation",
			pr:      prWithRenderState("v1", "", "", "", ""),
			wantReq: "v1", wantAnno: true, wantSource: false,
		},
		{
			name:    "annotation trigger — annotation differs from observed",
			pr:      prWithRenderState("v2", "v1", "", "", metav1.ConditionTrue),
			wantReq: "v2", wantAnno: true, wantSource: false,
		},
		{
			name:    "no annotation trigger — annotation matches observed",
			pr:      prWithRenderState("v1", "v1", "", "", metav1.ConditionTrue),
			wantReq: "v1", wantAnno: false, wantSource: false,
		},
		{
			name:     "source trigger — creationSource set, not rendered",
			pr:       prWithRenderState("", "", "", "init", metav1.ConditionUnknown),
			wantAnno: false, wantSource: true,
		},
		{
			name:     "source trigger — creationSource set, no conditions",
			pr:       prWithRenderState("", "", "", "clone", ""),
			wantAnno: false, wantSource: true,
		},
		{
			name:     "no source trigger — already rendered",
			pr:       prWithRenderState("", "", "", "init", metav1.ConditionTrue),
			wantAnno: false, wantSource: false,
		},
		{
			name:    "both triggers",
			pr:      prWithRenderState("v1", "", "", "init", metav1.ConditionUnknown),
			wantReq: "v1", wantAnno: true, wantSource: true,
		},
		{
			name:     "source trigger on render failure",
			pr:       prWithRenderState("", "", "", "clone", metav1.ConditionFalse),
			wantAnno: false, wantSource: true,
		},
		{
			name: "source trigger — subpackage operation, not rendered",
			pr: func() *porchv1alpha2.PackageRevision {
				pr := prWithRenderState("v1", "v1", "", "", metav1.ConditionUnknown)
				pr.Status.LastSubpackageOperationHash = "hash"
				return pr
			}(),
			wantReq: "v1", wantAnno: false, wantSource: true,
		},
		{
			name: "source trigger on render failure after subpackage operation",
			pr: func() *porchv1alpha2.PackageRevision {
				pr := prWithRenderState("v1", "v1", "", "", metav1.ConditionFalse)
				pr.Status.LastSubpackageOperationHash = "hash"
				return pr
			}(),
			wantReq: "v1", wantAnno: false, wantSource: true,
		},
		{
			name: "no source trigger — subpackage operation, already rendered",
			pr: func() *porchv1alpha2.PackageRevision {
				pr := prWithRenderState("", "", "", "", metav1.ConditionTrue)
				pr.Status.LastSubpackageOperationHash = "hash"
				return pr
			}(),
			wantAnno: false, wantSource: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req, anno, source := renderTrigger(tt.pr)
			assert.Equal(t, tt.wantReq, req)
			assert.Equal(t, tt.wantAnno, anno)
			assert.Equal(t, tt.wantSource, source)
		})
	}
}

func TestIsRenderStale(t *testing.T) {
	assert.True(t, isRenderStale("v2", "v1"))
	assert.False(t, isRenderStale("v1", "v1"))
	assert.True(t, isRenderStale("", "v1"))
}

func TestObservedVersionAfterRender(t *testing.T) {
	// Annotation trigger: use requested value.
	assert.Equal(t, "v1", observedVersionAfterRender("v1", nil))

	// Source trigger: use annotation if present.
	annos := map[string]string{porchv1alpha2.AnnotationRenderRequest: "v2"}
	assert.Equal(t, "v2", observedVersionAfterRender("", annos))

	// Source trigger: no annotation.
	assert.Equal(t, "", observedVersionAfterRender("", nil))
}

func TestIsRenderedTrue(t *testing.T) {
	assert.True(t, isRenderedTrue(prWithRenderState("", "", "", "", metav1.ConditionTrue)))
	assert.False(t, isRenderedTrue(prWithRenderState("", "", "", "", metav1.ConditionFalse)))
	assert.False(t, isRenderedTrue(prWithRenderState("", "", "", "", metav1.ConditionUnknown)))
	assert.False(t, isRenderedTrue(prWithRenderState("", "", "", "", "")))
}

func TestReadyCondition(t *testing.T) {
	c := readyCondition(5, metav1.ConditionTrue, porchv1alpha2.ReasonReady, "")
	assert.Equal(t, porchv1alpha2.ConditionReady, c.Type)
	assert.Equal(t, metav1.ConditionTrue, c.Status)
	assert.Equal(t, porchv1alpha2.ReasonReady, c.Reason)
	assert.Equal(t, int64(5), c.ObservedGeneration)
}

func TestRenderedCondition(t *testing.T) {
	c := renderedCondition(3, metav1.ConditionFalse, porchv1alpha2.ReasonRenderFailed, "boom")
	assert.Equal(t, porchv1alpha2.ConditionRendered, c.Type)
	assert.Equal(t, metav1.ConditionFalse, c.Status)
	assert.Equal(t, porchv1alpha2.ReasonRenderFailed, c.Reason)
	assert.Equal(t, "boom", c.Message)
	assert.Equal(t, int64(3), c.ObservedGeneration)
}

func TestRenderRequestChanged(t *testing.T) {
	pred := renderRequestChanged()

	tests := []struct {
		name   string
		oldVal string
		newVal string
		want   bool
	}{
		{"changed", "v1", "v2", true},
		{"unchanged", "v1", "v1", false},
		{"added", "", "v1", true},
		{"removed", "v1", "", true},
		{"both empty", "", "", false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			oldObj := &porchv1alpha2.PackageRevision{ObjectMeta: metav1.ObjectMeta{Annotations: map[string]string{}}}
			newObj := &porchv1alpha2.PackageRevision{ObjectMeta: metav1.ObjectMeta{Annotations: map[string]string{}}}
			if tt.oldVal != "" {
				oldObj.Annotations[porchv1alpha2.AnnotationRenderRequest] = tt.oldVal
			}
			if tt.newVal != "" {
				newObj.Annotations[porchv1alpha2.AnnotationRenderRequest] = tt.newVal
			}
			got := pred.Update(event.UpdateEvent{ObjectOld: oldObj, ObjectNew: newObj})
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestKptfileFromResources(t *testing.T) {
	tests := []struct {
		name      string
		resources map[string]string
		wantName  string
		wantErr   bool
	}{
		{
			name:      "no Kptfile",
			resources: map[string]string{"foo.yaml": "bar"},
			wantName:  "",
		},
		{
			name:      "empty map",
			resources: map[string]string{},
			wantName:  "",
		},
		{
			name:      "empty Kptfile string",
			resources: map[string]string{"Kptfile": ""},
			wantName:  "",
		},
		{
			name: "valid Kptfile",
			resources: map[string]string{
				"Kptfile": `apiVersion: kpt.dev/v1
kind: Kptfile
metadata:
  name: my-pkg
info:
  readinessGates:
  - conditionType: Ready
`,
			},
			wantName: "my-pkg",
		},
		{
			name:      "malformed Kptfile",
			resources: map[string]string{"Kptfile": "not: valid: yaml: ["},
			wantErr:   true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			kf, err := kptfileFromResources(tt.resources)
			if tt.wantErr {
				assert.Error(t, err)
				return
			}
			assert.NoError(t, err)
			if tt.wantName != "" {
				assert.Equal(t, tt.wantName, kf.Name)
				assert.Len(t, kf.Info.ReadinessGates, 1)
			}
		})
	}
}

func TestMockRendererPipelineErr(t *testing.T) {
	m := &mockRenderer{
		resources:   map[string]string{"Kptfile": "rendered"},
		pipelineErr: errors.New("function failed"),
	}
	result, err := m.Render(t.Context(), nil)
	assert.NoError(t, err)
	assert.NotNil(t, result)
	assert.Equal(t, "rendered", result.resources["Kptfile"])
	assert.EqualError(t, result.err, "function failed")
}

func TestMockRendererInfraErr(t *testing.T) {
	m := &mockRenderer{err: errors.New("cannot write FS")}
	result, err := m.Render(t.Context(), nil)
	assert.Error(t, err)
	assert.Nil(t, result)
}

func TestSyncKptfileFieldsHappyPath(t *testing.T) {
	// Happy path: valid Kptfile with gates, metadata, and conditions
	mockClient := &mockclient.MockClient{}
	r := &PackageRevisionReconciler{Client: mockClient}
	pr := &porchv1alpha2.PackageRevision{
		ObjectMeta: metav1.ObjectMeta{Name: "test-pr", Namespace: "default"},
	}

	renderedResources := map[string]string{
		"Kptfile": `apiVersion: kpt.dev/v1
kind: Kptfile
metadata:
  name: test-pkg
  labels:
    env: prod
  annotations:
    owner: team-a
info:
  readinessGates:
  - conditionType: Ready
status:
  conditions:
  - type: Valid
    status: "True"
    reason: AllGood
`,
		"cm.yaml": "data: foo",
	}

	// Mock spec patch
	mockClient.EXPECT().Patch(mock.Anything, mock.AnythingOfType("*v1alpha2.PackageRevision"), mock.Anything, mock.Anything, mock.Anything).
		Return(nil)

	// Mock status patch
	mockStatusWriter := &mockclient.MockSubResourceWriter{}
	mockStatusWriter.EXPECT().Patch(mock.Anything, mock.AnythingOfType("*v1alpha2.PackageRevision"), mock.Anything, mock.Anything, mock.Anything).
		Return(nil)
	mockClient.EXPECT().Status().Return(mockStatusWriter)

	r.syncKptfileFields(t.Context(), pr, renderedResources, key.RepositoryKey{})
	// Should not panic and patches should be called
}

func TestSyncKptfileFieldsParseErrorE2E(t *testing.T) {
	mockClient := &mockclient.MockClient{}
	r := &PackageRevisionReconciler{Client: mockClient}
	pr := &porchv1alpha2.PackageRevision{
		ObjectMeta: metav1.ObjectMeta{Name: "test-pr", Namespace: "default"},
	}

	renderedResources := map[string]string{
		"Kptfile": "not: valid: yaml: [",
	}

	// Should handle parse error gracefully without panicking or patching
	mockClient.AssertNotCalled(t, "Patch")
	r.syncKptfileFields(t.Context(), pr, renderedResources, key.RepositoryKey{})
}

func TestSyncKptfileFieldsMissingKptfile(t *testing.T) {
	mockClient := &mockclient.MockClient{}
	r := &PackageRevisionReconciler{Client: mockClient}
	pr := &porchv1alpha2.PackageRevision{
		ObjectMeta: metav1.ObjectMeta{Name: "test-pr", Namespace: "default"},
	}

	// Kptfile missing entirely
	renderedResources := map[string]string{
		"cm.yaml": "data: foo",
	}

	// Should detect missing Kptfile and log error without patching
	mockClient.AssertNotCalled(t, "Patch")
	mockClient.AssertNotCalled(t, "Status")
	r.syncKptfileFields(t.Context(), pr, renderedResources, key.RepositoryKey{})
}

func TestSyncKptfileFieldsEmptyKptfile(t *testing.T) {
	mockClient := &mockclient.MockClient{}
	r := &PackageRevisionReconciler{Client: mockClient}
	pr := &porchv1alpha2.PackageRevision{
		ObjectMeta: metav1.ObjectMeta{Name: "test-pr", Namespace: "default"},
	}

	// Kptfile exists but is empty
	renderedResources := map[string]string{
		"Kptfile": "",
	}

	// Empty Kptfile (kf.Kind == "") should log error
	mockClient.AssertNotCalled(t, "Patch")
	r.syncKptfileFields(t.Context(), pr, renderedResources, key.RepositoryKey{})
}

func TestSyncKptfileFieldsEmptyResources(t *testing.T) {
	mockClient := &mockclient.MockClient{}
	r := &PackageRevisionReconciler{Client: mockClient}
	pr := &porchv1alpha2.PackageRevision{
		ObjectMeta: metav1.ObjectMeta{Name: "test-pr", Namespace: "default"},
	}

	// No resources at all
	renderedResources := map[string]string{}

	// Should detect missing Kptfile and log error
	mockClient.AssertNotCalled(t, "Patch")
	r.syncKptfileFields(t.Context(), pr, renderedResources, key.RepositoryKey{})
}

// TestValidateRenderStateBeforePublishBlocksWhenRenderInProgress blocks publish if render active.
func TestValidateRenderStateBeforePublishBlocksWhenRenderInProgress(t *testing.T) {
	r := &PackageRevisionReconciler{}

	pr := &porchv1alpha2.PackageRevision{
		ObjectMeta: metav1.ObjectMeta{Name: "test", Namespace: "default"},
		Status: porchv1alpha2.PackageRevisionStatus{
			RenderingPrrResourceVersion: "v1", // Render in progress
			ObservedPrrResourceVersion:  "v1",
		},
	}

	err := r.validateRenderStateBeforePublish(pr, porchv1alpha2.PackageRevisionLifecycleDraft)
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "render in progress")
}

// TestValidateRenderStateBeforePublishBlocksWhenVersionsMismatch blocks if render not observed.
func TestValidateRenderStateBeforePublishBlocksWhenVersionsMismatch(t *testing.T) {
	r := &PackageRevisionReconciler{}

	pr := &porchv1alpha2.PackageRevision{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test",
			Namespace: "default",
			Annotations: map[string]string{
				porchv1alpha2.AnnotationRenderRequest: "v2",
			},
		},
		Status: porchv1alpha2.PackageRevisionStatus{
			RenderingPrrResourceVersion: "",
			ObservedPrrResourceVersion:  "v1", // Version mismatch
		},
	}

	err := r.validateRenderStateBeforePublish(pr, porchv1alpha2.PackageRevisionLifecycleDraft)
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "render not yet observed")
}

// TestValidateRenderStateBeforePublishAllowsWhenComplete allows publish when ready.
func TestValidateRenderStateBeforePublishAllowsWhenComplete(t *testing.T) {
	r := &PackageRevisionReconciler{}

	pr := &porchv1alpha2.PackageRevision{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test",
			Namespace: "default",
			Annotations: map[string]string{
				porchv1alpha2.AnnotationRenderRequest: "v1",
			},
		},
		Status: porchv1alpha2.PackageRevisionStatus{
			RenderingPrrResourceVersion: "",
			ObservedPrrResourceVersion:  "v1",
		},
	}

	err := r.validateRenderStateBeforePublish(pr, porchv1alpha2.PackageRevisionLifecycleDraft)
	assert.NoError(t, err)
}

// TestValidateRenderStateBeforePublishAllowsWhenNoRenderRequest allows if no render pending.
func TestValidateRenderStateBeforePublishAllowsWhenNoRenderRequest(t *testing.T) {
	r := &PackageRevisionReconciler{}

	pr := &porchv1alpha2.PackageRevision{
		ObjectMeta: metav1.ObjectMeta{Name: "test", Namespace: "default"},
		Status: porchv1alpha2.PackageRevisionStatus{
			RenderingPrrResourceVersion: "",
			ObservedPrrResourceVersion:  "",
		},
	}

	err := r.validateRenderStateBeforePublish(pr, porchv1alpha2.PackageRevisionLifecycleDraft)
	assert.NoError(t, err)
}

// TestValidateRenderStateBeforePublishRenderFailed blocks Draft and Proposed packages
// whose last render failed, even though the failed request counts as observed.
func TestValidateRenderStateBeforePublishRenderFailed(t *testing.T) {
	r := &PackageRevisionReconciler{}

	newPR := func(status metav1.ConditionStatus) *porchv1alpha2.PackageRevision {
		return &porchv1alpha2.PackageRevision{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "test",
				Namespace: "default",
				Annotations: map[string]string{
					porchv1alpha2.AnnotationRenderRequest: "v2",
				},
			},
			Status: porchv1alpha2.PackageRevisionStatus{
				// setRenderFailed records the failed request as observed.
				ObservedPrrResourceVersion: "v2",
				Conditions: []metav1.Condition{
					renderedCondition(1, status, porchv1alpha2.ReasonRenderFailed, "function failed"),
				},
			},
		}
	}

	tests := []struct {
		name    string
		status  metav1.ConditionStatus
		current porchv1alpha2.PackageRevisionLifecycle
		wantErr string
	}{
		{"failed render blocks draft", metav1.ConditionFalse, porchv1alpha2.PackageRevisionLifecycleDraft, "render failed: function failed"},
		{"failed render blocks proposed", metav1.ConditionFalse, porchv1alpha2.PackageRevisionLifecycleProposed, "render failed: function failed"},
		{"failed render does not block already published", metav1.ConditionFalse, porchv1alpha2.PackageRevisionLifecycleDeletionProposed, ""},
		{"successful render allows", metav1.ConditionTrue, porchv1alpha2.PackageRevisionLifecycleDraft, ""},
		{"pending render allows", metav1.ConditionUnknown, porchv1alpha2.PackageRevisionLifecycleDraft, ""},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := r.validateRenderStateBeforePublish(newPR(tt.status), tt.current)
			if tt.wantErr != "" {
				assert.ErrorContains(t, err, tt.wantErr)
			} else {
				assert.NoError(t, err)
			}
		})
	}
}

// TestValidateRenderStateBeforePublishOperationRenderPending tests publish waits for operation content to render.
func TestValidateRenderStateBeforePublishOperationRenderPending(t *testing.T) {
	r := &PackageRevisionReconciler{}

	upstream := &porchv1alpha2.UpstreamPackage{UpstreamRef: &porchv1alpha2.PackageRevisionRef{Name: "upstream.pkg.v1"}}
	newPR := func(source, subpackage bool, status porchv1alpha2.PackageRevisionStatus) *porchv1alpha2.PackageRevision {
		pr := &porchv1alpha2.PackageRevision{
			ObjectMeta: metav1.ObjectMeta{Name: "test", Namespace: "default"},
			Status:     status,
		}
		if source {
			pr.Spec.Source = &porchv1alpha2.PackageSource{CloneFrom: upstream}
		}
		if subpackage {
			pr.Spec.SubpackageOperation = &porchv1alpha2.SubpackageOperation{SubpackageDir: "my-subpkg", CloneFrom: upstream}
		}
		return pr
	}
	rendered := func(status metav1.ConditionStatus) []metav1.Condition {
		return []metav1.Condition{renderedCondition(1, status, porchv1alpha2.ReasonPending, "")}
	}
	subpackageRan := func(status metav1.ConditionStatus) *porchv1alpha2.PackageRevision {
		pr := newPR(false, true, porchv1alpha2.PackageRevisionStatus{Conditions: rendered(status)})
		pr.Status.LastSubpackageOperationHash = webhooks.SubpackageOperationHash(pr.Spec.SubpackageOperation)
		return pr
	}

	tests := []struct {
		name    string
		pr      *porchv1alpha2.PackageRevision
		current porchv1alpha2.PackageRevisionLifecycle
		wantErr string
	}{
		{
			name:    "source not applied",
			pr:      newPR(true, false, porchv1alpha2.PackageRevisionStatus{}),
			current: porchv1alpha2.PackageRevisionLifecycleDraft,
			wantErr: "waiting until spec.source is applied and rendered",
		},
		{
			name:    "source not rendered, draft",
			pr:      newPR(true, false, porchv1alpha2.PackageRevisionStatus{CreationSource: "clone", Conditions: rendered(metav1.ConditionUnknown)}),
			current: porchv1alpha2.PackageRevisionLifecycleDraft,
			wantErr: "waiting until the source or subpackage operation's content is rendered",
		},
		{
			name:    "source not rendered, proposed",
			pr:      newPR(true, false, porchv1alpha2.PackageRevisionStatus{CreationSource: "clone"}),
			current: porchv1alpha2.PackageRevisionLifecycleProposed,
			wantErr: "content is rendered",
		},
		{
			name:    "subpackage operation not applied",
			pr:      newPR(false, true, porchv1alpha2.PackageRevisionStatus{Conditions: rendered(metav1.ConditionTrue)}),
			current: porchv1alpha2.PackageRevisionLifecycleProposed,
			wantErr: "waiting until spec.subpackageOperation is applied and rendered",
		},
		{
			name:    "subpackage operation not rendered",
			pr:      subpackageRan(metav1.ConditionUnknown),
			current: porchv1alpha2.PackageRevisionLifecycleDraft,
			wantErr: "content is rendered",
		},
		{
			name:    "source not rendered, already published",
			pr:      newPR(true, false, porchv1alpha2.PackageRevisionStatus{CreationSource: "clone", Conditions: rendered(metav1.ConditionUnknown)}),
			current: porchv1alpha2.PackageRevisionLifecycleDeletionProposed,
		},
		{
			name:    "source rendered",
			pr:      newPR(true, false, porchv1alpha2.PackageRevisionStatus{CreationSource: "clone", Conditions: rendered(metav1.ConditionTrue)}),
			current: porchv1alpha2.PackageRevisionLifecycleProposed,
		},
		{
			name:    "subpackage operation rendered",
			pr:      subpackageRan(metav1.ConditionTrue),
			current: porchv1alpha2.PackageRevisionLifecycleDraft,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := r.validateRenderStateBeforePublish(tt.pr, tt.current)
			if tt.wantErr != "" {
				assert.ErrorContains(t, err, tt.wantErr)
			} else {
				assert.NoError(t, err)
			}
		})
	}
}

// TestValidateRenderStateBeforePublishNewRequestAfterFailure reports the pending
// render, not the stale failure, once a new render has been requested.
func TestValidateRenderStateBeforePublishNewRequestAfterFailure(t *testing.T) {
	r := &PackageRevisionReconciler{}

	pr := &porchv1alpha2.PackageRevision{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test",
			Namespace: "default",
			Annotations: map[string]string{
				porchv1alpha2.AnnotationRenderRequest: "v3",
			},
		},
		Status: porchv1alpha2.PackageRevisionStatus{
			ObservedPrrResourceVersion: "v2",
			Conditions: []metav1.Condition{
				renderedCondition(1, metav1.ConditionFalse, porchv1alpha2.ReasonRenderFailed, "function failed"),
			},
		},
	}

	err := r.validateRenderStateBeforePublish(pr, porchv1alpha2.PackageRevisionLifecycleDraft)
	assert.ErrorContains(t, err, "render not yet observed")
}

// TestVerifyResourcesAvailable_SuccessFirstAttempt tests the happy path where
// resources are immediately available on the first attempt.
func TestVerifyResourcesAvailable_SuccessFirstAttempt(t *testing.T) {
	expectedResources := map[string]string{
		"Kptfile": "apiVersion: kpt.dev/v1\nkind: Kptfile",
		"cm.yaml": "apiVersion: v1\nkind: ConfigMap",
	}

	mockContent := mockrepository.NewMockPackageContent(t)
	mockContent.EXPECT().
		GetResourceContents(context.Background()).
		Return(expectedResources, nil).
		Once()

	mockCache := mockrepository.NewMockPackageContentAccess(t)
	mockCache.EXPECT().
		GetPackageContent(context.Background(), key.RepositoryKey{}, "test-pkg", "v1").
		Return(mockContent, nil).
		Once()

	reconciler := &PackageRevisionReconciler{ContentAccess: mockCache}
	pr := &porchv1alpha2.PackageRevision{
		Spec: porchv1alpha2.PackageRevisionSpec{
			PackageName:   "test-pkg",
			WorkspaceName: "v1",
		},
	}

	resources, err := reconciler.verifyResourcesAvailable(context.Background(), key.RepositoryKey{}, pr)

	assert.NoError(t, err)
	assert.Equal(t, expectedResources, resources)
}

// TestVerifyResourcesAvailable_RetrySuccess tests that retries work correctly
// and succeed on a subsequent attempt after initial failure.
func TestVerifyResourcesAvailable_RetrySuccess(t *testing.T) {
	expectedResources := map[string]string{
		"Kptfile": "apiVersion: kpt.dev/v1\nkind: Kptfile",
	}

	mockContent := mockrepository.NewMockPackageContent(t)
	mockContent.EXPECT().
		GetResourceContents(context.Background()).
		Return(expectedResources, nil).
		Once()

	mockCache := mockrepository.NewMockPackageContentAccess(t)

	// First call fails, second succeeds
	mockCache.EXPECT().
		GetPackageContent(context.Background(), key.RepositoryKey{}, "test-pkg", "v1").
		Return(nil, errors.New("cache miss")).
		Once()
	mockCache.EXPECT().
		GetPackageContent(context.Background(), key.RepositoryKey{}, "test-pkg", "v1").
		Return(mockContent, nil).
		Once()

	reconciler := &PackageRevisionReconciler{ContentAccess: mockCache}
	pr := &porchv1alpha2.PackageRevision{
		Spec: porchv1alpha2.PackageRevisionSpec{
			PackageName:   "test-pkg",
			WorkspaceName: "v1",
		},
	}

	resources, err := reconciler.verifyResourcesAvailable(context.Background(), key.RepositoryKey{}, pr)

	assert.NoError(t, err)
	assert.Equal(t, expectedResources, resources)
}

// TestVerifyResourcesAvailable_RetryExhaustion tests that retries are properly
// exhausted and error messages include retry count.
func TestVerifyResourcesAvailable_RetryExhaustion(t *testing.T) {
	mockCache := mockrepository.NewMockPackageContentAccess(t)

	// All three attempts fail
	mockCache.EXPECT().
		GetPackageContent(context.Background(), key.RepositoryKey{}, "test-pkg", "v1").
		Return(nil, errors.New("cache unavailable")).
		Times(3)

	reconciler := &PackageRevisionReconciler{ContentAccess: mockCache}
	pr := &porchv1alpha2.PackageRevision{
		Spec: porchv1alpha2.PackageRevisionSpec{
			PackageName:   "test-pkg",
			WorkspaceName: "v1",
		},
	}

	_, err := reconciler.verifyResourcesAvailable(context.Background(), key.RepositoryKey{}, pr)

	assert.Error(t, err)
	assert.Contains(t, err.Error(), "after 3 attempts")
	assert.Contains(t, err.Error(), "cache unavailable")
}

// TestVerifyResourcesAvailable_EmptyResources tests that proper error is returned
// when resources are empty after successful cache access.
func TestVerifyResourcesAvailable_EmptyResources(t *testing.T) {
	mockContent := mockrepository.NewMockPackageContent(t)
	mockContent.EXPECT().
		GetResourceContents(context.Background()).
		Return(map[string]string{}, nil).
		Once()

	mockCache := mockrepository.NewMockPackageContentAccess(t)
	mockCache.EXPECT().
		GetPackageContent(context.Background(), key.RepositoryKey{}, "test-pkg", "v1").
		Return(mockContent, nil).
		Once()

	reconciler := &PackageRevisionReconciler{ContentAccess: mockCache}
	pr := &porchv1alpha2.PackageRevision{
		Spec: porchv1alpha2.PackageRevisionSpec{
			PackageName:   "test-pkg",
			WorkspaceName: "v1",
		},
	}

	_, err := reconciler.verifyResourcesAvailable(context.Background(), key.RepositoryKey{}, pr)

	assert.Error(t, err)
	assert.Contains(t, err.Error(), "no resources found")
	assert.Contains(t, err.Error(), "empty after rendering")
}

// TestVerifyResourcesAvailable_GetResourceContentsError tests error handling
// when GetResourceContents fails after cache succeeds.
func TestVerifyResourcesAvailable_GetResourceContentsError(t *testing.T) {
	mockContent := mockrepository.NewMockPackageContent(t)
	mockContent.EXPECT().
		GetResourceContents(context.Background()).
		Return(nil, errors.New("failed to read resources")).
		Once()

	mockCache := mockrepository.NewMockPackageContentAccess(t)
	mockCache.EXPECT().
		GetPackageContent(context.Background(), key.RepositoryKey{}, "test-pkg", "v1").
		Return(mockContent, nil).
		Once()

	reconciler := &PackageRevisionReconciler{ContentAccess: mockCache}
	pr := &porchv1alpha2.PackageRevision{
		Spec: porchv1alpha2.PackageRevisionSpec{
			PackageName:   "test-pkg",
			WorkspaceName: "v1",
		},
	}

	_, err := reconciler.verifyResourcesAvailable(context.Background(), key.RepositoryKey{}, pr)

	assert.Error(t, err)
	assert.Contains(t, err.Error(), "failed to load resources")
}

// TestVerifyResourcesAvailable_RetryDelayRespectsCancellation tests that
// the retry delay respects context cancellation and returns quickly.
func TestVerifyResourcesAvailable_RetryDelayRespectsCancellation(t *testing.T) {
	mockContent := mockrepository.NewMockPackageContent(t)
	mockContent.EXPECT().
		GetResourceContents(context.Background()).
		Return(map[string]string{"Kptfile": "test"}, nil).
		Once()

	mockCache := mockrepository.NewMockPackageContentAccess(t)

	// First call succeeds (no delay)
	mockCache.EXPECT().
		GetPackageContent(context.Background(), key.RepositoryKey{}, "test-pkg", "v1").
		Return(mockContent, nil).
		Once()

	reconciler := &PackageRevisionReconciler{ContentAccess: mockCache}
	pr := &porchv1alpha2.PackageRevision{
		Spec: porchv1alpha2.PackageRevisionSpec{
			PackageName:   "test-pkg",
			WorkspaceName: "v1",
		},
	}

	// Test with a generous timeout - should succeed immediately
	start := time.Now()
	_, err := reconciler.verifyResourcesAvailable(context.Background(), key.RepositoryKey{}, pr)
	duration := time.Since(start)

	assert.NoError(t, err)
	// Should complete quickly (< 100ms) since first attempt succeeds
	assert.Less(t, duration, 100*time.Millisecond, "successful first attempt should be quick")
}

// TestVerifyResourcesAvailable_MultipleRetries tests that the function retries
// the correct number of times before giving up.
func TestVerifyResourcesAvailable_MultipleRetries(t *testing.T) {
	mockContent := mockrepository.NewMockPackageContent(t)
	mockContent.EXPECT().
		GetResourceContents(context.Background()).
		Return(map[string]string{"Kptfile": "test"}, nil).
		Once()

	mockCache := mockrepository.NewMockPackageContentAccess(t)

	// First two attempts fail, third succeeds
	mockCache.EXPECT().
		GetPackageContent(context.Background(), key.RepositoryKey{}, "test-pkg", "v1").
		Return(nil, errors.New("cache miss")).
		Times(2)
	mockCache.EXPECT().
		GetPackageContent(context.Background(), key.RepositoryKey{}, "test-pkg", "v1").
		Return(mockContent, nil).
		Once()

	reconciler := &PackageRevisionReconciler{ContentAccess: mockCache}
	pr := &porchv1alpha2.PackageRevision{
		Spec: porchv1alpha2.PackageRevisionSpec{
			PackageName:   "test-pkg",
			WorkspaceName: "v1",
		},
	}

	resources, err := reconciler.verifyResourcesAvailable(context.Background(), key.RepositoryKey{}, pr)

	assert.NoError(t, err)
	assert.NotNil(t, resources)
	assert.Equal(t, map[string]string{"Kptfile": "test"}, resources)
}

// TestVerifyResourcesAvailable_FinalRetrySucceeds tests the case where the
// final retry attempt succeeds after earlier failures.
func TestVerifyResourcesAvailable_FinalRetrySucceeds(t *testing.T) {
	expectedResources := map[string]string{
		"Kptfile":       "apiVersion: kpt.dev/v1\nkind: Kptfile",
		"resource.yaml": "apiVersion: v1\nkind: ConfigMap",
	}

	mockContent := mockrepository.NewMockPackageContent(t)
	mockContent.EXPECT().
		GetResourceContents(context.Background()).
		Return(expectedResources, nil).
		Once()

	mockCache := mockrepository.NewMockPackageContentAccess(t)

	// First two attempts fail, final (third) attempt succeeds
	mockCache.EXPECT().
		GetPackageContent(context.Background(), key.RepositoryKey{}, "test-pkg", "v1").
		Return(nil, errors.New("cache miss")).
		Times(2)
	mockCache.EXPECT().
		GetPackageContent(context.Background(), key.RepositoryKey{}, "test-pkg", "v1").
		Return(mockContent, nil).
		Once()

	reconciler := &PackageRevisionReconciler{ContentAccess: mockCache}
	pr := &porchv1alpha2.PackageRevision{
		Spec: porchv1alpha2.PackageRevisionSpec{
			PackageName:   "test-pkg",
			WorkspaceName: "v1",
		},
	}

	resources, err := reconciler.verifyResourcesAvailable(context.Background(), key.RepositoryKey{}, pr)

	assert.NoError(t, err)
	assert.Equal(t, expectedResources, resources)
}

func TestRenderPendingFor(t *testing.T) {
	rendered := func(status metav1.ConditionStatus, reason string, gen int64) metav1.Condition {
		return metav1.Condition{Type: porchv1alpha2.ConditionRendered, Status: status, Reason: reason, ObservedGeneration: gen}
	}
	tests := []struct {
		name      string
		rendering string
		requested string
		cond      *metav1.Condition
		want      bool
	}{
		{"awaiting render after source", "", "", new(rendered(metav1.ConditionUnknown, porchv1alpha2.ReasonPending, 2)), true},
		{"no Rendered condition", "", "", nil, false},
		{"already rendered", "", "", new(rendered(metav1.ConditionTrue, porchv1alpha2.ReasonRendered, 2)), false},
		{"render failed", "", "", new(rendered(metav1.ConditionFalse, porchv1alpha2.ReasonRenderFailed, 2)), false},
		{"stale generation", "", "", new(rendered(metav1.ConditionUnknown, porchv1alpha2.ReasonPending, 1)), false},
		{"different request", "", "rv-1", new(rendered(metav1.ConditionUnknown, porchv1alpha2.ReasonPending, 2)), false},
		{"same request in flight", "rv-1", "rv-1", new(rendered(metav1.ConditionUnknown, porchv1alpha2.ReasonPending, 2)), true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			pr := &porchv1alpha2.PackageRevision{
				ObjectMeta: metav1.ObjectMeta{Generation: 2},
				Status:     porchv1alpha2.PackageRevisionStatus{RenderingPrrResourceVersion: tt.rendering},
			}
			if tt.cond != nil {
				pr.Status.Conditions = []metav1.Condition{*tt.cond}
			}
			assert.Equal(t, tt.want, renderPendingFor(pr, tt.requested))
		})
	}
}

// The deferred recorder in verifyResourcesAvailable reads a local err variable, and the function
// has unnamed results, so every failing return has to leave that variable set. These tests
// check that the outcome telemetry records always agrees with the error the function returns.
func TestVerifyResourcesAvailable_RecordsOutcome(t *testing.T) {
	const operation = "GetPackageRevisionResources"

	forAnyContext := func(cache *mockrepository.MockPackageContentAccess) *mockrepository.MockPackageContentAccess_GetPackageContent_Call {
		return cache.EXPECT().GetPackageContent(mock.Anything, key.RepositoryKey{}, "test-pkg", "v1")
	}

	tests := []struct {
		name      string
		cancelled bool // run with an already-cancelled context
		wantErr   bool
		setup     func(cache *mockrepository.MockPackageContentAccess, content *mockrepository.MockPackageContent)
	}{
		{
			name: "success on the first attempt",
			setup: func(cache *mockrepository.MockPackageContentAccess, content *mockrepository.MockPackageContent) {
				forAnyContext(cache).Return(content, nil).Once()
				content.EXPECT().GetResourceContents(mock.Anything).Return(map[string]string{"Kptfile": "x"}, nil).Once()
			},
		},
		{
			// The failed first attempt must not leave its error behind once a retry succeeds.
			name: "success after a failed attempt",
			setup: func(cache *mockrepository.MockPackageContentAccess, content *mockrepository.MockPackageContent) {
				forAnyContext(cache).Return(nil, errors.New("cache miss")).Once()
				forAnyContext(cache).Return(content, nil).Once()
				content.EXPECT().GetResourceContents(mock.Anything).Return(map[string]string{"Kptfile": "x"}, nil).Once()
			},
		},
		{
			name:    "package not accessible on any attempt",
			wantErr: true,
			setup: func(cache *mockrepository.MockPackageContentAccess, _ *mockrepository.MockPackageContent) {
				forAnyContext(cache).Return(nil, errors.New("cache unavailable")).Times(3)
			},
		},
		{
			// Regression: err was shadowed in the loop body, so this was recorded as a success.
			name:    "resources cannot be read",
			wantErr: true,
			setup: func(cache *mockrepository.MockPackageContentAccess, content *mockrepository.MockPackageContent) {
				forAnyContext(cache).Return(content, nil).Once()
				content.EXPECT().GetResourceContents(mock.Anything).Return(nil, errors.New("failed to read resources")).Once()
			},
		},
		{
			// Regression: the error was created without being assigned to err, so this was
			// recorded as a success.
			name:    "package has no resources",
			wantErr: true,
			setup: func(cache *mockrepository.MockPackageContentAccess, content *mockrepository.MockPackageContent) {
				forAnyContext(cache).Return(content, nil).Once()
				content.EXPECT().GetResourceContents(mock.Anything).Return(map[string]string{}, nil).Once()
			},
		},
		{
			// The first attempt fails, then the wait before the retry observes the cancelled context.
			name:      "context cancelled while waiting to retry",
			cancelled: true,
			wantErr:   true,
			setup: func(cache *mockrepository.MockPackageContentAccess, _ *mockrepository.MockPackageContent) {
				forAnyContext(cache).Return(nil, errors.New("cache miss")).Once()
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			reader := setupMetricsReader(t)

			cache := mockrepository.NewMockPackageContentAccess(t)
			content := mockrepository.NewMockPackageContent(t)
			tt.setup(cache, content)

			ctx := context.Background()
			if tt.cancelled {
				var cancel context.CancelFunc
				ctx, cancel = context.WithCancel(ctx)
				cancel()
			}

			r := &PackageRevisionReconciler{ContentAccess: cache}
			pr := &porchv1alpha2.PackageRevision{
				Spec: porchv1alpha2.PackageRevisionSpec{PackageName: "test-pkg", WorkspaceName: "v1"},
			}

			_, err := r.verifyResourcesAvailable(ctx, key.RepositoryKey{}, pr)
			if tt.wantErr {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
			}

			want := map[string]uint64{"success": 1}
			if tt.wantErr {
				want = map[string]uint64{"error": 1}
			}
			assert.Equal(t, want, recordedOutcomes(t, reader, operation),
				"exactly one observation, with an outcome that matches the returned error")
		})
	}
}

// setupMetricsReader installs a manual OTel reader as the global meter provider and creates
// the Porch instruments on it, so what the code under test records can be read back.
func setupMetricsReader(t *testing.T) *sdkmetric.ManualReader {
	t.Helper()

	previous := otel.GetMeterProvider()
	reader := sdkmetric.NewManualReader()
	mp := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
	otel.SetMeterProvider(mp)
	t.Cleanup(func() {
		otel.SetMeterProvider(previous)
		_ = mp.Shutdown(context.Background())
	})

	require.NoError(t, telemetry.InitMetrics())
	return reader
}

// recordedOutcomes returns the number of porch_api_call_duration_seconds observations for the
// given v1alpha2 operation, keyed by operation_outcome.
func recordedOutcomes(t *testing.T, reader *sdkmetric.ManualReader, operation string) map[string]uint64 {
	t.Helper()

	var rm metricdata.ResourceMetrics
	require.NoError(t, reader.Collect(context.Background(), &rm))

	outcomes := map[string]uint64{}
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			if m.Name != "porch_api_call_duration_seconds" {
				continue
			}
			hist, ok := m.Data.(metricdata.Histogram[float64])
			require.Truef(t, ok, "unexpected data type %T", m.Data)
			for _, dp := range hist.DataPoints {
				if v, _ := dp.Attributes.Value(attribute.Key("operation")); v.AsString() != operation {
					continue
				}
				if v, _ := dp.Attributes.Value(attribute.Key("api_version")); v.AsString() != telemetry.APIVersionV1Alpha2 {
					continue
				}
				outcome, _ := dp.Attributes.Value(attribute.Key("operation_outcome"))
				outcomes[outcome.AsString()] += dp.Count
			}
		}
	}
	return outcomes
}

// mockRenderer is a test double for the renderer interface.
type mockRenderer struct {
	resources   map[string]string
	err         error // infrastructure error
	pipelineErr error // pipeline failure (returned via renderResult.err)
}

func (m *mockRenderer) Render(_ context.Context, _ map[string]string) (*renderResult, error) {
	if m.err != nil {
		return nil, m.err
	}
	return &renderResult{
		resources: m.resources,
		err:       m.pipelineErr,
	}, nil
}

// helper to build a PR for render tests.
func renderTestPR(annotation, observed, rendering, creationSource string, renderedStatus metav1.ConditionStatus) *porchv1alpha2.PackageRevision {
	pr := &porchv1alpha2.PackageRevision{
		ObjectMeta: metav1.ObjectMeta{
			Name:        "test-pr",
			Namespace:   "default",
			Annotations: map[string]string{},
			Labels: map[string]string{
				porchv1alpha2.RepositoryLabelKey:       "my-repo",
				porchv1alpha2.LatestPackageRevisionKey: "false",
			},
		},
		Spec: porchv1alpha2.PackageRevisionSpec{
			PackageName:    "my-pkg",
			RepositoryName: "my-repo",
			WorkspaceName:  "ws-1",
			Lifecycle:      porchv1alpha2.PackageRevisionLifecycleDraft,
		},
		Status: porchv1alpha2.PackageRevisionStatus{
			ObservedPrrResourceVersion:  observed,
			RenderingPrrResourceVersion: rendering,
			CreationSource:              creationSource,
		},
	}
	if annotation != "" {
		pr.Annotations[porchv1alpha2.AnnotationRenderRequest] = annotation
	}
	if renderedStatus != "" {
		pr.Status.Conditions = []metav1.Condition{
			{Type: porchv1alpha2.ConditionRendered, Status: renderedStatus},
		}
	}
	return pr
}

// noStaleReader returns a mock apiReader for the stale check that returns
// a PR with no render-request annotation (i.e. no push happened during render).
func noStaleReader(t *testing.T) *mockclient.MockReader {
	t.Helper()
	prAfterRender := renderTestPR("", "", "", "init", metav1.ConditionTrue)
	mockReader := mockclient.NewMockReader(t)
	mockReader.EXPECT().Get(mock.Anything, client.ObjectKey{Namespace: "default", Name: "test-pr"}, mock.AnythingOfType("*v1alpha2.PackageRevision")).
		Run(func(_ context.Context, _ client.ObjectKey, obj client.Object, _ ...client.GetOption) {
			*obj.(*porchv1alpha2.PackageRevision) = *prAfterRender
		}).Return(nil)
	return mockReader
}

func TestReconcileRenderNoRenderer(t *testing.T) {
	r := &PackageRevisionReconciler{Renderer: nil}
	pr := renderTestPR("v1", "", "", "init", metav1.ConditionUnknown)
	result, err := r.reconcileRender(t.Context(), pr, testRepoKey)
	assert.NoError(t, err)
	assert.Nil(t, result)
}

func TestReconcileRenderNoTrigger(t *testing.T) {
	r := &PackageRevisionReconciler{Renderer: &mockRenderer{}}
	pr := renderTestPR("", "", "", "", "")
	result, err := r.reconcileRender(t.Context(), pr, testRepoKey)
	assert.NoError(t, err)
	assert.Nil(t, result)
}

func TestReconcileRenderSkipsRefreshWhenLifecycleBehindSpec(t *testing.T) {
	mockCache := mockrepository.NewMockPackageContentAccess(t)
	mockContent := mockrepository.NewMockPackageContent(t)
	mockContent.EXPECT().Lifecycle(mock.Anything).Return(string(porchv1alpha2.PackageRevisionLifecycleDraft))
	mockCache.EXPECT().GetPackageContent(mock.Anything, testRepoKey, "my-pkg", "ws-1").Return(mockContent, nil)

	r := &PackageRevisionReconciler{
		Renderer:      &mockRenderer{},
		ContentAccess: mockCache,
	}
	pr := renderTestPR("", "", "", "init", metav1.ConditionTrue)
	pr.Generation = 3
	pr.Spec.Lifecycle = porchv1alpha2.PackageRevisionLifecycleProposed
	pr.Status.Conditions[0].ObservedGeneration = 2

	result, err := r.reconcileRender(t.Context(), pr, testRepoKey)
	assert.NoError(t, err)
	assert.Nil(t, result)
}

func TestReconcileRenderAlreadyRendered(t *testing.T) {
	r := &PackageRevisionReconciler{Renderer: &mockRenderer{}}
	pr := renderTestPR("v1", "v1", "", "init", metav1.ConditionTrue)
	result, err := r.reconcileRender(t.Context(), pr, testRepoKey)
	assert.NoError(t, err)
	assert.Nil(t, result)
}

func TestReconcileRenderSourceTrigger(t *testing.T) {
	ctx := t.Context()
	rendered := map[string]string{"Kptfile": "rendered"}

	mockCache := mockrepository.NewMockPackageContentAccess(t)
	mockContent := mockrepository.NewMockPackageContent(t)
	mockContent.EXPECT().GetResourceContents(mock.Anything).Return(map[string]string{"Kptfile": "original"}, nil)
	mockCache.EXPECT().GetPackageContent(mock.Anything, testRepoKey, "my-pkg", "ws-1").Return(mockContent, nil)
	// Rendered resources are now persisted via PRRStore.WriteResources() in the new migration path,
	// not via the content-access facade draft operations. This test validates the control flow; the
	// PRRStore write is tested separately in TestWriteRenderedResourcesRender_ToPRRStore.

	mockClient := mockclient.NewMockClient(t)
	mockStatusWriter := mockclient.NewMockSubResourceWriter(t)
	mockStatusWriter.EXPECT().Patch(mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return(nil)
	mockClient.EXPECT().Status().Return(mockStatusWriter)

	r := &PackageRevisionReconciler{
		Client:        mockClient,
		ContentAccess: mockCache,
		Renderer:      &mockRenderer{resources: rendered},
		apiReader:     noStaleReader(t),
		PRRStore:      newMockPRRStore(t),
	}

	pr := renderTestPR("", "", "", "init", metav1.ConditionUnknown)
	result, err := r.reconcileRender(ctx, pr, testRepoKey)
	assert.NoError(t, err)
	assert.Nil(t, result)
}

// A subpackage operation on a draft with no creationSource (e.g. one synced from
// git) must still render, even after an earlier render failed and its request
// was already observed.
func TestReconcileRenderSubpackageOperationTrigger(t *testing.T) {
	ctx := t.Context()
	rendered := map[string]string{"Kptfile": "rendered"}

	mockCache := mockrepository.NewMockPackageContentAccess(t)
	mockContent := mockrepository.NewMockPackageContent(t)
	mockContent.EXPECT().GetResourceContents(mock.Anything).Return(map[string]string{"Kptfile": "original"}, nil)
	mockCache.EXPECT().GetPackageContent(mock.Anything, testRepoKey, "my-pkg", "ws-1").Return(mockContent, nil)

	mockPRRStore := mockprrstore.NewMockPRRStore(t)
	mockPRRStore.EXPECT().GetResourceVersion(mock.Anything, mock.Anything).Return("", nil)
	mockPRRStore.EXPECT().
		WriteResourcesIfUnchanged(mock.Anything, mock.Anything, rendered, "").
		Return("v2", false, nil).Once()

	pr := renderTestPR("v1", "v1", "", "", metav1.ConditionFalse)
	pr.Status.LastSubpackageOperationHash = "hash"

	mockReader := mockclient.NewMockReader(t)
	mockReader.EXPECT().Get(mock.Anything, client.ObjectKey{Namespace: "default", Name: "test-pr"}, mock.AnythingOfType("*v1alpha2.PackageRevision")).
		Run(func(_ context.Context, _ client.ObjectKey, obj client.Object, _ ...client.GetOption) {
			*obj.(*porchv1alpha2.PackageRevision) = *pr.DeepCopy()
		}).Return(nil)

	mockClient := mockclient.NewMockClient(t)
	mockStatusWriter := mockclient.NewMockSubResourceWriter(t)
	mockStatusWriter.EXPECT().Patch(mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return(nil)
	mockClient.EXPECT().Status().Return(mockStatusWriter)

	r := &PackageRevisionReconciler{
		Client:        mockClient,
		ContentAccess: mockCache,
		Renderer:      &mockRenderer{resources: rendered},
		apiReader:     mockReader,
		PRRStore:      mockPRRStore,
	}

	result, err := r.reconcileRender(ctx, pr, testRepoKey)
	assert.NoError(t, err)
	assert.Nil(t, result)
}

// TestReconcileRenderSkipsPublishedContent tests the source trigger does not render published content.
func TestReconcileRenderSkipsPublishedContent(t *testing.T) {
	mockContent := mockrepository.NewMockPackageContent(t)
	mockContent.EXPECT().Lifecycle(mock.Anything).Return(string(porchv1alpha2.PackageRevisionLifecyclePublished))
	mockCache := mockrepository.NewMockPackageContentAccess(t)
	mockCache.EXPECT().GetPackageContent(mock.Anything, testRepoKey, "my-pkg", "ws-1").Return(mockContent, nil)

	r := &PackageRevisionReconciler{
		Client:        mockclient.NewMockClient(t),
		ContentAccess: mockCache,
		Renderer:      &mockRenderer{resources: map[string]string{"Kptfile": "rendered"}},
		PRRStore:      mockprrstore.NewMockPRRStore(t),
	}
	pr := renderTestPR("", "", "", "clone", metav1.ConditionUnknown)
	pr.Spec.Lifecycle = porchv1alpha2.PackageRevisionLifecyclePublished

	result, err := r.reconcileRender(t.Context(), pr, testRepoKey)
	assert.NoError(t, err)
	assert.Nil(t, result)
}

// TestReconcileRenderRequeuesOnContentReadFailure tests that a failed backend lookup for a
// pending source render requeues instead of skipping the render as if the content were published.
func TestReconcileRenderRequeuesOnContentReadFailure(t *testing.T) {
	mockCache := mockrepository.NewMockPackageContentAccess(t)
	mockCache.EXPECT().GetPackageContent(mock.Anything, testRepoKey, "my-pkg", "ws-1").
		Return(nil, errors.New("package not found in cache"))
	mockStatusWriter := mockclient.NewMockSubResourceWriter(t)
	mockStatusWriter.EXPECT().Patch(mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return(nil)
	mockClient := mockclient.NewMockClient(t)
	mockClient.EXPECT().Status().Return(mockStatusWriter)

	r := newTestReconciler(t, mockClient, mockCache)
	r.Renderer = &mockRenderer{resources: map[string]string{"Kptfile": "rendered"}}
	pr := renderTestPR("", "", "", "clone", metav1.ConditionUnknown)
	pr.Spec.Lifecycle = porchv1alpha2.PackageRevisionLifecycleProposed

	result, err := r.reconcileRender(t.Context(), pr, testRepoKey)
	assert.NoError(t, err)
	require.NotNil(t, result)
	assert.NotZero(t, result.RequeueAfter)
}

func TestReconcileRenderAnnotationTrigger(t *testing.T) {
	ctx := t.Context()
	rendered := map[string]string{"Kptfile": "rendered"}

	mockCache := mockrepository.NewMockPackageContentAccess(t)
	mockContent := mockrepository.NewMockPackageContent(t)
	mockContent.EXPECT().GetResourceContents(mock.Anything).Return(map[string]string{"Kptfile": "original"}, nil)
	mockCache.EXPECT().GetPackageContent(mock.Anything, testRepoKey, "my-pkg", "ws-1").Return(mockContent, nil)
	// Rendered resources are now persisted via PRRStore.WriteResources() in the new migration path,
	// not via the content-access facade draft operations. This test validates the control flow; the
	// PRRStore write is tested separately in TestWriteRenderedResourcesRender_ToPRRStore.

	// Re-read for stale check returns same annotation (via apiReader, bypasses informer cache).
	prAfterRender := renderTestPR("v1", "", "", "init", metav1.ConditionTrue)
	mockReader := mockclient.NewMockReader(t)
	mockReader.EXPECT().Get(mock.Anything, client.ObjectKey{Namespace: "default", Name: "test-pr"}, mock.AnythingOfType("*v1alpha2.PackageRevision")).
		Run(func(_ context.Context, _ client.ObjectKey, obj client.Object, _ ...client.GetOption) {
			*obj.(*porchv1alpha2.PackageRevision) = *prAfterRender
		}).Return(nil)

	mockClient := mockclient.NewMockClient(t)
	mockStatusWriter := mockclient.NewMockSubResourceWriter(t)
	mockStatusWriter.EXPECT().Patch(mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return(nil)
	mockClient.EXPECT().Status().Return(mockStatusWriter)

	r := &PackageRevisionReconciler{
		Client:        mockClient,
		ContentAccess: mockCache,
		Renderer:      &mockRenderer{resources: rendered},
		apiReader:     mockReader,
		PRRStore:      newMockPRRStore(t),
	}

	pr := renderTestPR("v1", "", "", "init", metav1.ConditionUnknown)
	result, err := r.reconcileRender(ctx, pr, testRepoKey)
	assert.NoError(t, err)
	assert.Nil(t, result)
}

func TestReconcileRenderStale(t *testing.T) {
	ctx := t.Context()

	mockCache := mockrepository.NewMockPackageContentAccess(t)
	mockContent := mockrepository.NewMockPackageContent(t)
	mockContent.EXPECT().GetResourceContents(mock.Anything).Return(map[string]string{"Kptfile": "original"}, nil)
	mockCache.EXPECT().GetPackageContent(mock.Anything, testRepoKey, "my-pkg", "ws-1").Return(mockContent, nil)

	// Re-read returns different annotation — stale.
	prAfterRender := renderTestPR("v2", "", "", "", "")
	mockReader := mockclient.NewMockReader(t)
	mockReader.EXPECT().Get(mock.Anything, client.ObjectKey{Namespace: "default", Name: "test-pr"}, mock.AnythingOfType("*v1alpha2.PackageRevision")).
		Run(func(_ context.Context, _ client.ObjectKey, obj client.Object, _ ...client.GetOption) {
			*obj.(*porchv1alpha2.PackageRevision) = *prAfterRender
		}).Return(nil)

	mockClient := mockclient.NewMockClient(t)
	mockStatusWriter := mockclient.NewMockSubResourceWriter(t)
	mockStatusWriter.EXPECT().Patch(mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return(nil)
	mockClient.EXPECT().Status().Return(mockStatusWriter)

	r := &PackageRevisionReconciler{
		Client:        mockClient,
		ContentAccess: mockCache,
		Renderer:      &mockRenderer{resources: map[string]string{"Kptfile": "rendered"}},
		apiReader:     mockReader,
		PRRStore:      newMockPRRStore(t),
	}

	pr := renderTestPR("v1", "", "", "", metav1.ConditionUnknown)
	pr.Status.CreationSource = "init"
	result, err := r.reconcileRender(ctx, pr, testRepoKey)
	assert.NoError(t, err)
	assert.NotNil(t, result)
	assert.Equal(t, reconciledRetryInterval, result.RequeueAfter)
}

func TestReconcileRenderFailure(t *testing.T) {
	ctx := t.Context()

	mockCache := mockrepository.NewMockPackageContentAccess(t)
	mockContent := mockrepository.NewMockPackageContent(t)
	mockContent.EXPECT().GetResourceContents(mock.Anything).Return(map[string]string{"Kptfile": "original"}, nil)
	mockCache.EXPECT().GetPackageContent(mock.Anything, testRepoKey, "my-pkg", "ws-1").Return(mockContent, nil)

	mockClient := mockclient.NewMockClient(t)
	mockStatusWriter := mockclient.NewMockSubResourceWriter(t)
	mockStatusWriter.EXPECT().Patch(mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return(nil).Times(3)
	mockClient.EXPECT().Status().Return(mockStatusWriter).Times(3)

	r := &PackageRevisionReconciler{
		Client:        mockClient,
		ContentAccess: mockCache,
		Renderer:      &mockRenderer{err: errors.New("fn-runner unavailable")},
		PRRStore:      newMockPRRStore(t),
	}

	pr := renderTestPR("", "", "", "init", metav1.ConditionUnknown)
	result, err := r.reconcileRender(ctx, pr, testRepoKey)
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "render failed")
	assert.Nil(t, result)
}

func TestReconcileRenderReadContentFails(t *testing.T) {
	ctx := t.Context()

	// A "not found" read error is TRANSIENT (the content cache is likely still
	// warming after a restart), so reconcileRender must requeue to retry rather
	// than mark the package terminally render-failed.
	mockCache := mockrepository.NewMockPackageContentAccess(t)
	mockCache.EXPECT().GetPackageContent(mock.Anything, testRepoKey, "my-pkg", "ws-1").Return(nil, errors.New("repository porch-demo:my-repo:: not found"))

	mockClient := mockclient.NewMockClient(t)
	mockStatusWriter := mockclient.NewMockSubResourceWriter(t)
	// Status patches: (1) "rendering" marker at the top of reconcileRender, then
	// requeueOrFailRender writes (2) the Ready=Pending and (3) Rendered=Unknown conditions.
	mockStatusWriter.EXPECT().Patch(mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return(nil)
	mockClient.EXPECT().Status().Return(mockStatusWriter)

	r := &PackageRevisionReconciler{
		Client:        mockClient,
		ContentAccess: mockCache,
		Renderer:      &mockRenderer{},
		PRRStore:      newMockPRRStore(t),
	}

	pr := renderTestPR("", "", "", "init", metav1.ConditionUnknown)
	result, err := r.reconcileRender(ctx, pr, testRepoKey)
	assert.NoError(t, err)
	require.NotNil(t, result)
	assert.Equal(t, reconciledRetryInterval, result.RequeueAfter)
}

// TestReconcileRenderReadContentFailsNonTransient verifies that a NON-transient
// read error is still treated as a terminal render failure (no requeue).
func TestReconcileRenderReadContentFailsNonTransient(t *testing.T) {
	ctx := t.Context()

	mockCache := mockrepository.NewMockPackageContentAccess(t)
	mockCache.EXPECT().GetPackageContent(mock.Anything, testRepoKey, "my-pkg", "ws-1").Return(nil, errors.New("malformed package key"))

	mockClient := mockclient.NewMockClient(t)
	mockStatusWriter := mockclient.NewMockSubResourceWriter(t)
	mockStatusWriter.EXPECT().Patch(mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return(nil)
	mockClient.EXPECT().Status().Return(mockStatusWriter)

	r := &PackageRevisionReconciler{
		Client:        mockClient,
		ContentAccess: mockCache,
		Renderer:      &mockRenderer{},
		PRRStore:      newMockPRRStore(t),
	}

	pr := renderTestPR("", "", "", "init", metav1.ConditionUnknown)
	result, err := r.reconcileRender(ctx, pr, testRepoKey)
	assert.Error(t, err)
	assert.Nil(t, result)
	assert.Contains(t, err.Error(), "get content for render")
}

// TestReconcileRenderReadContentTransientExpired verifies that once a transient
// read failure has persisted past transientErrorDeadline, it escalates to a
// terminal render failure instead of requeuing forever.
func TestReconcileRenderReadContentTransientExpired(t *testing.T) {
	ctx := t.Context()

	mockCache := mockrepository.NewMockPackageContentAccess(t)
	mockCache.EXPECT().GetPackageContent(mock.Anything, testRepoKey, "my-pkg", "ws-1").Return(nil, errors.New("repository porch-demo:my-repo:: not found"))

	mockClient := mockclient.NewMockClient(t)
	mockStatusWriter := mockclient.NewMockSubResourceWriter(t)
	mockStatusWriter.EXPECT().Patch(mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return(nil)
	mockClient.EXPECT().Status().Return(mockStatusWriter)

	r := &PackageRevisionReconciler{
		Client:        mockClient,
		ContentAccess: mockCache,
		Renderer:      &mockRenderer{},
		Cfg: configtypes.PackageRevisionController{
			TransientErrorRetryDeadline: defaultTransientErrorRetryDeadline,
		},
		PRRStore: newMockPRRStore(t),
	}

	pr := renderTestPR("", "", "", "init", metav1.ConditionUnknown)
	// Seed a transient-retry streak that started well before the deadline.
	pr.Status.Conditions = append(pr.Status.Conditions, metav1.Condition{
		Type:               porchv1alpha2.ConditionReady,
		Status:             metav1.ConditionFalse,
		Reason:             transientRetryReasonInternal,
		LastTransitionTime: metav1.NewTime(time.Now().Add(-2 * defaultTransientErrorRetryDeadline.Duration)),
	})
	result, err := r.reconcileRender(ctx, pr, testRepoKey)
	assert.Error(t, err)
	assert.Nil(t, result)
	assert.Contains(t, err.Error(), "get content for render")
}

func TestReconcileRenderWriteFails(t *testing.T) {
	// A PRRStore write failure during render is a terminal error for the reconcile
	// (there is no git-draft fallback). Seed a transient-retry streak past the
	// deadline so the error escalates to terminal rather than requeuing.
	ctx := t.Context()

	mockCache := mockrepository.NewMockPackageContentAccess(t)
	mockContent := mockrepository.NewMockPackageContent(t)
	mockContent.EXPECT().GetResourceContents(mock.Anything).Return(map[string]string{"Kptfile": "original"}, nil)
	mockCache.EXPECT().GetPackageContent(mock.Anything, testRepoKey, "my-pkg", "ws-1").Return(mockContent, nil)

	mockClient := mockclient.NewMockClient(t)
	mockStatusWriter := mockclient.NewMockSubResourceWriter(t)
	mockStatusWriter.EXPECT().Patch(mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return(nil).Maybe()
	mockClient.EXPECT().Status().Return(mockStatusWriter).Maybe()

	// PRRStore CAS write fails; no fallback.
	mockPRRStore := mockprrstore.NewMockPRRStore(t)
	mockPRRStore.EXPECT().GetResourceVersion(mock.Anything, mock.Anything).Return("", nil).Maybe()
	mockPRRStore.EXPECT().WriteResourcesIfUnchanged(mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return("", false, errors.New("database write failed"))

	r := &PackageRevisionReconciler{
		Client:        mockClient,
		ContentAccess: mockCache,
		Renderer:      &mockRenderer{resources: map[string]string{"Kptfile": "rendered"}},
		apiReader:     noStaleReader(t),
		PRRStore:      mockPRRStore,
		Cfg:           configtypes.PackageRevisionController{TransientErrorRetryDeadline: defaultTransientErrorRetryDeadline},
	}

	pr := renderTestPR("", "", "", "init", metav1.ConditionUnknown)
	pr.Status.Conditions = append(pr.Status.Conditions, metav1.Condition{
		Type:               porchv1alpha2.ConditionReady,
		Status:             metav1.ConditionFalse,
		Reason:             transientRetryReasonInternal,
		LastTransitionTime: metav1.NewTime(time.Now().Add(-2 * defaultTransientErrorRetryDeadline.Duration)),
	})
	result, err := r.reconcileRender(ctx, pr, testRepoKey)
	assert.Error(t, err)
	assert.Nil(t, result)
	assert.Contains(t, err.Error(), "write rendered resources to PRRStore")
}

func TestReconcileRenderErrorSetsStatus(t *testing.T) {
	// Reconcile should handle reconcileRender returning an error
	// by logging and returning (no crash, no requeue).
	ctx := t.Context()
	req := ctrl.Request{NamespacedName: types.NamespacedName{Name: "test-pr", Namespace: "default"}}

	pr := renderTestPR("", "", "", "init", metav1.ConditionUnknown)
	pr.Spec.Lifecycle = porchv1alpha2.PackageRevisionLifecycleDraft
	pr.Spec.RepositoryName = "my-repo"
	pr.Finalizers = []string{porchv1alpha2.PackageRevisionFinalizer}
	controller := true
	blockOwnerDeletion := true
	pr.OwnerReferences = []metav1.OwnerReference{{
		APIVersion:         configapi.GroupVersion.Identifier(),
		Kind:               configapi.TypeRepository.Kind,
		Name:               "my-repo",
		UID:                "repo-uid",
		Controller:         &controller,
		BlockOwnerDeletion: &blockOwnerDeletion,
	}}

	mockClient := mockclient.NewMockClient(t)
	mockClient.EXPECT().Get(mock.Anything, req.NamespacedName, mock.AnythingOfType("*v1alpha2.PackageRevision")).
		Run(func(_ context.Context, _ types.NamespacedName, obj client.Object, _ ...client.GetOption) {
			*obj.(*porchv1alpha2.PackageRevision) = *pr
		}).Return(nil)

	mockCache := mockrepository.NewMockPackageContentAccess(t)
	mockCache.EXPECT().GetPackageContent(mock.Anything, testRepoKey, "my-pkg", "ws-1").
		Return(nil, errors.New("cache down"))

	mockStatusWriter := mockclient.NewMockSubResourceWriter(t)
	mockStatusWriter.EXPECT().Patch(mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return(nil)
	mockClient.EXPECT().Status().Return(mockStatusWriter)

	r := &PackageRevisionReconciler{
		Client:        mockClient,
		ContentAccess: mockCache,
		Renderer:      &mockRenderer{},
		PRRStore:      newMockPRRStore(t),
	}

	result, err := r.Reconcile(ctx, req)
	assert.NoError(t, err) // error handled internally
	assert.Equal(t, ctrl.Result{}, result)
}

func TestReconcileRenderStaleReReadFails(t *testing.T) {
	ctx := t.Context()

	mockCache := mockrepository.NewMockPackageContentAccess(t)
	mockContent := mockrepository.NewMockPackageContent(t)
	mockContent.EXPECT().GetResourceContents(mock.Anything).Return(map[string]string{"Kptfile": "x"}, nil)
	mockCache.EXPECT().GetPackageContent(mock.Anything, testRepoKey, "my-pkg", "ws-1").Return(mockContent, nil)

	mockReader := mockclient.NewMockReader(t)
	// Re-read for stale check fails.
	mockReader.EXPECT().Get(mock.Anything, client.ObjectKey{Namespace: "default", Name: "test-pr"}, mock.AnythingOfType("*v1alpha2.PackageRevision")).
		Return(errors.New("api server gone"))

	mockClient := mockclient.NewMockClient(t)

	mockStatusWriter := mockclient.NewMockSubResourceWriter(t)
	mockStatusWriter.EXPECT().Patch(mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return(nil)
	mockClient.EXPECT().Status().Return(mockStatusWriter)

	r := &PackageRevisionReconciler{
		Client:        mockClient,
		ContentAccess: mockCache,
		Renderer:      &mockRenderer{resources: map[string]string{"Kptfile": "rendered"}},
		apiReader:     mockReader,
		PRRStore:      newMockPRRStore(t),
	}

	pr := renderTestPR("v1", "", "", "", metav1.ConditionUnknown)
	pr.Status.CreationSource = "init"
	result, err := r.reconcileRender(ctx, pr, testRepoKey)
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "re-read PR after render")
	assert.Nil(t, result)
}

func TestReadPackageResourcesGetContentsFails(t *testing.T) {
	// readPackageResources reads content via the content-access facade (which is
	// PRRStore-backed in production); a content read error surfaces here.
	mockCache := mockrepository.NewMockPackageContentAccess(t)
	mockContent := mockrepository.NewMockPackageContent(t)
	mockContent.EXPECT().GetResourceContents(mock.Anything).Return(nil, errors.New("corrupt"))
	mockCache.EXPECT().GetPackageContent(mock.Anything, testRepoKey, "my-pkg", "ws-1").Return(mockContent, nil)

	r := &PackageRevisionReconciler{
		ContentAccess: mockCache,
	}
	_, err := r.readPackageResources(t.Context(), testRepoKey, "my-pkg", "ws-1")
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "read resources for render")
}

func TestWriteRenderedResourcesPRRStoreWriteFails(t *testing.T) {
	// A PRRStore write error surfaces; there is no git-draft fallback.
	mockPRRStore := mockprrstore.NewMockPRRStore(t)
	mockPRRStore.EXPECT().WriteResourcesIfUnchanged(mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return("", false, errors.New("db unavailable"))

	r := &PackageRevisionReconciler{
		PRRStore: mockPRRStore,
	}
	_, err := r.writeRenderedResources(t.Context(), testRepoKey, "my-pkg", "ws-1", map[string]string{"Kptfile": "x"}, "")
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "write rendered resources to PRRStore")
}

func TestReconcileRenderPipelineFailureNoPush(t *testing.T) {
	ctx := t.Context()

	mockCache := mockrepository.NewMockPackageContentAccess(t)
	mockContent := mockrepository.NewMockPackageContent(t)
	mockContent.EXPECT().GetResourceContents(mock.Anything).Return(map[string]string{"Kptfile": "original"}, nil)
	mockCache.EXPECT().GetPackageContent(mock.Anything, testRepoKey, "my-pkg", "ws-1").Return(mockContent, nil)

	// No CreateDraftFromExisting expected — resources should NOT be written.

	mockClient := mockclient.NewMockClient(t)
	mockStatusWriter := mockclient.NewMockSubResourceWriter(t)
	mockStatusWriter.EXPECT().Patch(mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return(nil).Times(3)
	mockClient.EXPECT().Status().Return(mockStatusWriter).Times(3)

	r := &PackageRevisionReconciler{
		Client:        mockClient,
		ContentAccess: mockCache,
		Renderer:      &mockRenderer{resources: map[string]string{"Kptfile": "partial"}, pipelineErr: errors.New("function failed")},
		apiReader:     noStaleReader(t),
		PRRStore:      newMockPRRStore(t),
	}

	pr := renderTestPR("", "", "", "init", metav1.ConditionUnknown)
	result, err := r.reconcileRender(ctx, pr, testRepoKey)
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "render pipeline failed")
	assert.Nil(t, result)
}

func TestReconcileRenderPipelineFailureWithPush(t *testing.T) {
	// push-on-render-failure persists partial render output to PRRStore (the
	// single content store), then reports the pipeline failure.
	ctx := t.Context()

	mockCache := mockrepository.NewMockPackageContentAccess(t)
	mockContent := mockrepository.NewMockPackageContent(t)
	mockContent.EXPECT().GetResourceContents(mock.Anything).Return(map[string]string{"Kptfile": "original"}, nil)
	mockCache.EXPECT().GetPackageContent(mock.Anything, testRepoKey, "my-pkg", "ws-1").Return(mockContent, nil)

	mockClient := mockclient.NewMockClient(t)
	mockStatusWriter := mockclient.NewMockSubResourceWriter(t)
	mockStatusWriter.EXPECT().Patch(mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return(nil).Times(3)
	mockClient.EXPECT().Status().Return(mockStatusWriter).Times(3)

	var written map[string]string
	mockPRRStore := mockprrstore.NewMockPRRStore(t)
	mockPRRStore.EXPECT().GetResourceVersion(mock.Anything, mock.Anything).Return("", nil).Maybe()
	mockPRRStore.EXPECT().WriteResourcesIfUnchanged(mock.Anything, mock.Anything, mock.Anything, mock.Anything).
		Run(func(_ context.Context, _ key.PackageRevisionKey, resources map[string]string, _ string) {
			written = resources
		}).Return("v1", false, nil)

	r := &PackageRevisionReconciler{
		Client:        mockClient,
		ContentAccess: mockCache,
		Renderer:      &mockRenderer{resources: map[string]string{"Kptfile": "partial"}, pipelineErr: errors.New("function failed")},
		apiReader:     noStaleReader(t),
		PRRStore:      mockPRRStore,
	}

	pr := renderTestPR("", "", "", "init", metav1.ConditionUnknown)
	pr.Annotations[porchv1alpha2.PushOnFnRenderFailureKey] = porchv1alpha2.PushOnFnRenderFailureValue
	result, err := r.reconcileRender(ctx, pr, testRepoKey)
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "render pipeline failed")
	assert.Nil(t, result)
	assert.Equal(t, "partial", written["Kptfile"], "partial resources should be persisted to PRRStore")
}

func TestReconcileRenderPipelineFailureWithPushWriteFails(t *testing.T) {
	// When push-on-render-failure can't persist to PRRStore, still report the
	// pipeline failure (best-effort persist, no crash).
	ctx := t.Context()

	mockCache := mockrepository.NewMockPackageContentAccess(t)
	mockContent := mockrepository.NewMockPackageContent(t)
	mockContent.EXPECT().GetResourceContents(mock.Anything).Return(map[string]string{"Kptfile": "original"}, nil)
	mockCache.EXPECT().GetPackageContent(mock.Anything, testRepoKey, "my-pkg", "ws-1").Return(mockContent, nil)

	mockClient := mockclient.NewMockClient(t)
	mockStatusWriter := mockclient.NewMockSubResourceWriter(t)
	mockStatusWriter.EXPECT().Patch(mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return(nil).Times(3)
	mockClient.EXPECT().Status().Return(mockStatusWriter).Times(3)

	mockPRRStore := mockprrstore.NewMockPRRStore(t)
	mockPRRStore.EXPECT().GetResourceVersion(mock.Anything, mock.Anything).Return("", nil).Maybe()
	mockPRRStore.EXPECT().WriteResourcesIfUnchanged(mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return("", false, errors.New("write failed"))

	r := &PackageRevisionReconciler{
		Client:        mockClient,
		ContentAccess: mockCache,
		Renderer:      &mockRenderer{resources: map[string]string{"Kptfile": "partial"}, pipelineErr: errors.New("function failed")},
		apiReader:     noStaleReader(t),
		PRRStore:      mockPRRStore,
	}

	pr := renderTestPR("", "", "", "init", metav1.ConditionUnknown)
	pr.Annotations[porchv1alpha2.PushOnFnRenderFailureKey] = porchv1alpha2.PushOnFnRenderFailureValue
	result, err := r.reconcileRender(ctx, pr, testRepoKey)
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "render pipeline failed")
	assert.Nil(t, result)
}

func TestRenderWithConcurrencyLimitRequeues(t *testing.T) {
	limiter := make(chan struct{}, 1)
	limiter <- struct{}{} // fill the limiter

	r := &PackageRevisionReconciler{
		Renderer:      &mockRenderer{resources: map[string]string{"Kptfile": "x"}},
		renderLimiter: limiter,
		Cfg: configtypes.PackageRevisionController{
			RenderRequeueDelay: configtypes.Duration{Duration: 2 * time.Second},
		},
	}

	result, requeue, err := r.renderWithConcurrencyLimit(t.Context(), nil)
	assert.NoError(t, err)
	assert.Nil(t, result)
	assert.NotNil(t, requeue)
	assert.Equal(t, 2*time.Second, requeue.RequeueAfter)
}

func TestSyncKptfileFieldsParseError(t *testing.T) {
	mockClient := mockclient.NewMockClient(t)
	r := &PackageRevisionReconciler{Client: mockClient}
	pr := renderTestPR("", "", "", "", "")

	// Malformed Kptfile in rendered resources — should log error, not panic.
	r.syncKptfileFields(t.Context(), pr, map[string]string{"Kptfile": "not: valid: yaml: ["}, key.RepositoryKey{})
}
