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

package v1alpha2

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func TestLifecycleIsPublished(t *testing.T) {
	tests := []struct {
		lifecycle PackageRevisionLifecycle
		expected  bool
	}{
		{PackageRevisionLifecyclePublished, true},
		{PackageRevisionLifecycleDeletionProposed, true},
		{PackageRevisionLifecycleDraft, false},
		{PackageRevisionLifecycleProposed, false},
		{"", false},
	}

	for _, tt := range tests {
		t.Run(string(tt.lifecycle), func(t *testing.T) {
			assert.Equal(t, tt.expected, LifecycleIsPublished(tt.lifecycle))
		})
	}
}

func TestIsPublished(t *testing.T) {
	published := &PackageRevision{Spec: PackageRevisionSpec{Lifecycle: PackageRevisionLifecyclePublished}}
	draft := &PackageRevision{Spec: PackageRevisionSpec{Lifecycle: PackageRevisionLifecycleDraft}}

	assert.True(t, published.IsPublished())
	assert.False(t, draft.IsPublished())
}

func TestLifecycleIsDraft(t *testing.T) {
	assert.True(t, LifecycleIsDraft(PackageRevisionLifecycleDraft))
	assert.True(t, LifecycleIsDraft(PackageRevisionLifecycleProposed))
	assert.False(t, LifecycleIsDraft(PackageRevisionLifecyclePublished))
}

func TestPackageRevisionStatusConditions(t *testing.T) {
	conditions := []metav1.Condition{
		{Type: ConditionReady, Status: metav1.ConditionTrue},
		{Type: ConditionRendered, Status: metav1.ConditionFalse},
	}

	assert.True(t, meta.IsStatusConditionTrue(conditions, ConditionReady))
	assert.False(t, meta.IsStatusConditionTrue(conditions, ConditionRendered))
	assert.True(t, meta.IsStatusConditionFalse(conditions, ConditionRendered))

	found := meta.FindStatusCondition(conditions, ConditionReady)
	assert.NotNil(t, found)
	assert.Equal(t, metav1.ConditionTrue, found.Status)
	assert.Nil(t, meta.FindStatusCondition(conditions, "Missing"))
}

func TestPackageRevisionIsReady(t *testing.T) {
	tests := []struct {
		name       string
		gates      []ReadinessGate
		conditions []PackageCondition
		expected   bool
	}{
		{
			name:     "no gates - always ready",
			expected: true,
		},
		{
			name:  "gate met",
			gates: []ReadinessGate{{ConditionType: "Ready"}},
			conditions: []PackageCondition{
				{Type: "Ready", Status: PackageConditionTrue},
			},
			expected: true,
		},
		{
			name:       "gate missing condition",
			gates:      []ReadinessGate{{ConditionType: "Ready"}},
			conditions: nil,
			expected:   false,
		},
		{
			name:  "gate condition not true",
			gates: []ReadinessGate{{ConditionType: "Ready"}},
			conditions: []PackageCondition{
				{Type: "Ready", Status: PackageConditionFalse},
			},
			expected: false,
		},
		{
			name: "multiple gates - one unmet",
			gates: []ReadinessGate{
				{ConditionType: "Ready"},
				{ConditionType: "Validated"},
			},
			conditions: []PackageCondition{
				{Type: "Ready", Status: PackageConditionTrue},
			},
			expected: false,
		},
		{
			name: "multiple gates - all met",
			gates: []ReadinessGate{
				{ConditionType: "Ready"},
				{ConditionType: "Validated"},
			},
			conditions: []PackageCondition{
				{Type: "Ready", Status: PackageConditionTrue},
				{Type: "Validated", Status: PackageConditionTrue},
			},
			expected: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.expected, PackageRevisionIsReady(tt.gates, tt.conditions))
		})
	}
}

func TestIsPackageCreation(t *testing.T) {
	tests := []struct {
		name     string
		source   *PackageSource
		expected bool
	}{
		{name: "nil source", source: nil, expected: false},
		{name: "init", source: &PackageSource{Init: &PackageInitSpec{}}, expected: true},
		{name: "clone", source: &PackageSource{CloneFrom: &UpstreamPackage{}}, expected: true},
		{name: "copy", source: &PackageSource{CopyFrom: &PackageRevisionRef{}}, expected: false},
		{name: "upgrade", source: &PackageSource{Upgrade: &PackageUpgradeSpec{}}, expected: false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			pr := &PackageRevision{Spec: PackageRevisionSpec{Source: tt.source}}
			assert.Equal(t, tt.expected, IsPackageCreation(pr))
		})
	}
}

func TestPackageMetadataEqual(t *testing.T) {
	tests := []struct {
		name     string
		a        *PackageMetadata
		b        *PackageMetadata
		expected bool
	}{
		{
			name:     "both nil",
			expected: true,
		},
		{
			name:     "a nil, b not nil",
			a:        nil,
			b:        &PackageMetadata{},
			expected: false,
		},
		{
			name:     "a not nil, b nil",
			a:        &PackageMetadata{},
			b:        nil,
			expected: false,
		},
		{
			name:     "empty labels and annotations",
			a:        &PackageMetadata{},
			b:        &PackageMetadata{},
			expected: true,
		},
		{
			name:     "identical labels",
			a:        &PackageMetadata{Labels: map[string]string{"app": "test", "env": "dev"}},
			b:        &PackageMetadata{Labels: map[string]string{"app": "test", "env": "dev"}},
			expected: true,
		},
		{
			name:     "different labels",
			a:        &PackageMetadata{Labels: map[string]string{"app": "test"}},
			b:        &PackageMetadata{Labels: map[string]string{"app": "prod"}},
			expected: false,
		},
		{
			name:     "identical annotations",
			a:        &PackageMetadata{Annotations: map[string]string{"desc": "test package"}},
			b:        &PackageMetadata{Annotations: map[string]string{"desc": "test package"}},
			expected: true,
		},
		{
			name:     "different annotations",
			a:        &PackageMetadata{Annotations: map[string]string{"desc": "test"}},
			b:        &PackageMetadata{Annotations: map[string]string{"desc": "prod"}},
			expected: false,
		},
		{
			name:     "same labels, different annotations",
			a:        &PackageMetadata{Labels: map[string]string{"app": "test"}, Annotations: map[string]string{"desc": "test"}},
			b:        &PackageMetadata{Labels: map[string]string{"app": "test"}, Annotations: map[string]string{"desc": "prod"}},
			expected: false,
		},
		{
			name:     "labels with slash escape",
			a:        &PackageMetadata{Labels: map[string]string{"kpt.dev/version": "v1"}},
			b:        &PackageMetadata{Labels: map[string]string{"kpt.dev/version": "v1"}},
			expected: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.expected, PackageMetadataEqual(tt.a, tt.b))
		})
	}
}

func TestTimesEqual(t *testing.T) {
	now := metav1.Now()
	later := metav1.Now()

	tests := []struct {
		name     string
		a        *metav1.Time
		b        *metav1.Time
		expected bool
	}{
		{
			name:     "both nil",
			expected: true,
		},
		{
			name:     "a nil, b not nil",
			a:        nil,
			b:        &now,
			expected: false,
		},
		{
			name:     "a not nil, b nil",
			a:        &now,
			b:        nil,
			expected: false,
		},
		{
			name:     "same time",
			a:        &now,
			b:        &now,
			expected: true,
		},
		{
			name:     "different times",
			a:        &now,
			b:        &later,
			expected: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.expected, TimesEqual(tt.a, tt.b))
		})
	}
}

func TestPackageMetadataHash(t *testing.T) {
	a := &PackageMetadata{Labels: map[string]string{"a": "1", "b": "2"}, Annotations: map[string]string{"x": "y"}}
	sameAsA := &PackageMetadata{Labels: map[string]string{"b": "2", "a": "1"}, Annotations: map[string]string{"x": "y"}}
	other := &PackageMetadata{Labels: map[string]string{"a": "1"}}

	assert.Equal(t, "", PackageMetadataHash(nil), "nil has no hash")
	assert.NotEmpty(t, PackageMetadataHash(&PackageMetadata{}), "empty but non-nil metadata still hashes")
	assert.Equal(t, PackageMetadataHash(a), PackageMetadataHash(sameAsA), "map order does not matter")
	assert.NotEqual(t, PackageMetadataHash(a), PackageMetadataHash(other))
	assert.NotEqual(t,
		PackageMetadataHash(&PackageMetadata{Labels: map[string]string{"k": "v"}}),
		PackageMetadataHash(&PackageMetadata{Annotations: map[string]string{"k": "v"}}),
		"a label and an annotation with the same key and value differ")
	assert.NotEqual(t,
		PackageMetadataHash(&PackageMetadata{Labels: map[string]string{"k": "v"}}),
		PackageMetadataHash(&PackageMetadata{Labels: map[string]string{"k": "v"}, Annotations: map[string]string{}}),
		"nil (unmanaged) and empty (clear) annotations differ")
	assert.NotEqual(t,
		PackageMetadataHash(&PackageMetadata{}),
		PackageMetadataHash(&PackageMetadata{Labels: map[string]string{}}),
		"nil and empty labels differ")
}
