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

package webhooks

import (
	"context"
	"encoding/json"
	"errors"
	"strconv"
	"strings"
	"testing"

	"github.com/kptdev/porch/api/porch/v1alpha2"
	configapi "github.com/kptdev/porch/api/porchconfig/v1alpha1"
	configtypes "github.com/kptdev/porch/config/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"

	admissionv1 "k8s.io/api/admission/v1"
	authenticationv1 "k8s.io/api/authentication/v1"
)

// TestUnmarshalPackageRevisionEdgeCases tests JSON unmarshaling with edge cases.
func TestUnmarshalPackageRevisionEdgeCases(t *testing.T) {
	tests := []struct {
		name     string
		rawBytes []byte
		wantErr  bool
	}{
		{
			name:     "valid object",
			rawBytes: []byte(`{"apiVersion":"porch.kpt.dev/v1alpha2","kind":"PackageRevision","metadata":{"name":"test"}}`),
			wantErr:  false,
		},
		{
			name:     "empty bytes",
			rawBytes: []byte{},
			wantErr:  true,
		},
		{
			name:     "nil bytes",
			rawBytes: nil,
			wantErr:  true,
		},
		{
			name:     "malformed JSON",
			rawBytes: []byte(`{invalid json}`),
			wantErr:  true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			pr := &v1alpha2.PackageRevision{}
			err := json.Unmarshal(tt.rawBytes, pr)
			if tt.wantErr {
				require.Error(t, err)
			} else {
				assert.NoError(t, err)
			}
		})
	}
}

// TestSourceEqual tests source equality comparisons.
func TestSourceEqual(t *testing.T) {
	tests := []struct {
		name  string
		s1    *v1alpha2.PackageSource
		s2    *v1alpha2.PackageSource
		equal bool
	}{
		{
			name:  "both nil",
			s1:    nil,
			s2:    nil,
			equal: true,
		},
		{
			name:  "one nil one not",
			s1:    nil,
			s2:    &v1alpha2.PackageSource{},
			equal: false,
		},
		{
			name: "identical Init",
			s1: &v1alpha2.PackageSource{
				Init: &v1alpha2.PackageInitSpec{Description: "test", Keywords: []string{"a", "b"}, Site: "site"},
			},
			s2: &v1alpha2.PackageSource{
				Init: &v1alpha2.PackageInitSpec{Description: "test", Keywords: []string{"a", "b"}, Site: "site"},
			},
			equal: true,
		},
		{
			name: "different Init description",
			s1: &v1alpha2.PackageSource{
				Init: &v1alpha2.PackageInitSpec{Description: "test1"},
			},
			s2: &v1alpha2.PackageSource{
				Init: &v1alpha2.PackageInitSpec{Description: "test2"},
			},
			equal: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := sourceEqual(tt.s1, tt.s2)
			assert.Equal(t, tt.equal, result)
		})
	}
}

// TestContainsLifecycle tests lifecycle containment check.
func TestContainsLifecycle(t *testing.T) {
	tests := []struct {
		name       string
		lifecycles []v1alpha2.PackageRevisionLifecycle
		target     v1alpha2.PackageRevisionLifecycle
		contains   bool
	}{
		{
			name:       "empty list",
			lifecycles: []v1alpha2.PackageRevisionLifecycle{},
			target:     v1alpha2.PackageRevisionLifecycleDraft,
			contains:   false,
		},
		{
			name:       "target present",
			lifecycles: []v1alpha2.PackageRevisionLifecycle{v1alpha2.PackageRevisionLifecycleDraft},
			target:     v1alpha2.PackageRevisionLifecycleDraft,
			contains:   true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := containsLifecycle(tt.lifecycles, tt.target)
			assert.Equal(t, tt.contains, result)
		})
	}
}

// TestValidateRepositoryAnnotation tests repository annotation validation.
func TestValidateRepositoryAnnotation(t *testing.T) {
	scheme := runtime.NewScheme()
	v1alpha2.AddToScheme(scheme)
	configapi.AddToScheme(scheme)

	tests := []struct {
		name    string
		setup   func() (client.Reader, *v1alpha2.PackageRevision)
		wantErr bool
	}{
		{
			name: "valid repository with annotation",
			setup: func() (client.Reader, *v1alpha2.PackageRevision) {
				repo := &configapi.Repository{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "test-repo",
						Namespace: "default",
						Annotations: map[string]string{
							configapi.AnnotationKeyV1Alpha2Migration: configapi.AnnotationValueMigrationEnabled,
						},
					},
				}
				client := newFakeClientBuilder().WithScheme(scheme).WithObjects(repo).Build()
				pr := &v1alpha2.PackageRevision{
					ObjectMeta: metav1.ObjectMeta{Namespace: "default"},
					Spec:       v1alpha2.PackageRevisionSpec{RepositoryName: "test-repo"},
				}
				return client, pr
			},
			wantErr: false,
		},
		{
			name: "repository not found",
			setup: func() (client.Reader, *v1alpha2.PackageRevision) {
				client := newFakeClientBuilder().WithScheme(scheme).Build()
				pr := &v1alpha2.PackageRevision{
					ObjectMeta: metav1.ObjectMeta{Namespace: "default"},
					Spec:       v1alpha2.PackageRevisionSpec{RepositoryName: "nonexistent"},
				}
				return client, pr
			},
			wantErr: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			client, pr := tt.setup()
			validator := NewPackageRevisionValidator(client, configtypes.LifecycleOptions{AllowDirectPublicationFromDraft: true})
			err := validator.validateRepositoryAnnotation(context.Background(), pr)

			if tt.wantErr {
				assert.Error(t, err)
			} else {
				assert.NoError(t, err)
			}
		})
	}
}

// TestValidateLifecycleTransition tests lifecycle transition validation.
func TestValidateLifecycleTransition(t *testing.T) {
	tests := []struct {
		name    string
		policy  configtypes.LifecycleOptions
		from    v1alpha2.PackageRevisionLifecycle
		to      v1alpha2.PackageRevisionLifecycle
		wantErr bool
	}{
		{
			name:    "Draft to Proposed - valid",
			from:    v1alpha2.PackageRevisionLifecycleDraft,
			to:      v1alpha2.PackageRevisionLifecycleProposed,
			wantErr: false,
		},
		{
			name:    "Draft to Published - valid when enabled",
			policy:  configtypes.LifecycleOptions{AllowDirectPublicationFromDraft: true},
			from:    v1alpha2.PackageRevisionLifecycleDraft,
			to:      v1alpha2.PackageRevisionLifecyclePublished,
			wantErr: false,
		},
		{
			name:    "Draft to Published - invalid when disabled",
			from:    v1alpha2.PackageRevisionLifecycleDraft,
			to:      v1alpha2.PackageRevisionLifecyclePublished,
			wantErr: true,
		},
		{
			name:    "Proposed to Published - valid",
			from:    v1alpha2.PackageRevisionLifecycleProposed,
			to:      v1alpha2.PackageRevisionLifecyclePublished,
			wantErr: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			validator := NewPackageRevisionValidator(nil, tt.policy)
			err := validator.validateLifecycleTransition(tt.from, tt.to)
			if tt.wantErr {
				assert.Error(t, err)
			} else {
				assert.NoError(t, err)
			}
		})
	}
}

// TestValidateRenderRacePrevention tests render race prevention.
func TestValidateRenderRacePrevention(t *testing.T) {
	validator := NewPackageRevisionValidator(nil, configtypes.LifecycleOptions{AllowDirectPublicationFromDraft: true})

	renderFailed := []metav1.Condition{{
		Type:    v1alpha2.ConditionRendered,
		Status:  metav1.ConditionFalse,
		Reason:  v1alpha2.ReasonRenderFailed,
		Message: "function failed",
	}}

	tests := []struct {
		name    string
		from    v1alpha2.PackageRevisionLifecycle
		pr      *v1alpha2.PackageRevision
		wantErr string
	}{
		{
			name: "rendering in progress",
			pr: &v1alpha2.PackageRevision{
				Status: v1alpha2.PackageRevisionStatus{
					RenderingPrrResourceVersion: "v1",
				},
			},
			from:    v1alpha2.PackageRevisionLifecycleDraft,
			wantErr: "render is in progress",
		},
		{
			name: "render complete",
			pr: &v1alpha2.PackageRevision{
				Status: v1alpha2.PackageRevisionStatus{
					ObservedPrrResourceVersion: "v1",
				},
				ObjectMeta: metav1.ObjectMeta{
					Annotations: map[string]string{
						v1alpha2.AnnotationRenderRequest: "v1",
					},
				},
			},
			from: v1alpha2.PackageRevisionLifecycleDraft,
		},
		{
			name: "last render failed, draft",
			pr: &v1alpha2.PackageRevision{
				Status: v1alpha2.PackageRevisionStatus{
					ObservedPrrResourceVersion: "v1",
					Conditions:                 renderFailed,
				},
				ObjectMeta: metav1.ObjectMeta{
					Annotations: map[string]string{
						v1alpha2.AnnotationRenderRequest: "v1",
					},
				},
			},
			from:    v1alpha2.PackageRevisionLifecycleDraft,
			wantErr: "last render failed: function failed",
		},
		{
			name: "last render failed, proposed",
			pr: &v1alpha2.PackageRevision{
				Status: v1alpha2.PackageRevisionStatus{
					Conditions: renderFailed,
				},
			},
			from:    v1alpha2.PackageRevisionLifecycleProposed,
			wantErr: "last render failed",
		},
		{
			name: "last render failed, already published",
			pr: &v1alpha2.PackageRevision{
				Status: v1alpha2.PackageRevisionStatus{
					Conditions: renderFailed,
				},
			},
			from: v1alpha2.PackageRevisionLifecycleDeletionProposed,
		},
		{
			name: "render pending",
			pr: &v1alpha2.PackageRevision{
				Status: v1alpha2.PackageRevisionStatus{
					Conditions: []metav1.Condition{{
						Type:   v1alpha2.ConditionRendered,
						Status: metav1.ConditionUnknown,
						Reason: v1alpha2.ReasonPending,
					}},
				},
			},
			from: v1alpha2.PackageRevisionLifecycleDraft,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := validator.validateRenderRacePrevention(tt.from, tt.pr)
			if tt.wantErr != "" {
				assert.ErrorContains(t, err, tt.wantErr)
			} else {
				assert.NoError(t, err)
			}
		})
	}
}

// TestValidateImmutableFields tests immutable field validation.
func TestValidateImmutableFields(t *testing.T) {
	validator := NewPackageRevisionValidator(nil, configtypes.LifecycleOptions{AllowDirectPublicationFromDraft: true})
	basePR := &v1alpha2.PackageRevision{
		Spec: v1alpha2.PackageRevisionSpec{
			RepositoryName: "repo",
			PackageName:    "pkg",
			WorkspaceName:  "ws",
		},
	}

	tests := []struct {
		name    string
		oldPR   *v1alpha2.PackageRevision
		newPR   *v1alpha2.PackageRevision
		wantErr bool
	}{
		{
			name:    "no changes",
			oldPR:   basePR,
			newPR:   basePR,
			wantErr: false,
		},
		{
			name:  "repository changed",
			oldPR: basePR,
			newPR: &v1alpha2.PackageRevision{
				Spec: v1alpha2.PackageRevisionSpec{
					RepositoryName: "repo2",
					PackageName:    "pkg",
					WorkspaceName:  "ws",
				},
			},
			wantErr: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := validator.validateImmutableFields(tt.oldPR, tt.newPR)
			if tt.wantErr {
				assert.Error(t, err)
			} else {
				assert.NoError(t, err)
			}
		})
	}
}

// TestHandlePackageRevisionWebhookCreate tests CREATE operation handling.
func TestHandlePackageRevisionWebhookCreate(t *testing.T) {
	scheme := runtime.NewScheme()
	v1alpha2.AddToScheme(scheme)
	configapi.AddToScheme(scheme)

	repo := &configapi.Repository{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-repo",
			Namespace: "default",
			Annotations: map[string]string{
				configapi.AnnotationKeyV1Alpha2Migration: configapi.AnnotationValueMigrationEnabled,
			},
		},
	}
	client := newFakeClientBuilder().WithScheme(scheme).WithObjects(repo).Build()
	validator := NewPackageRevisionValidator(client, configtypes.LifecycleOptions{AllowDirectPublicationFromDraft: true})

	pr := &v1alpha2.PackageRevision{
		ObjectMeta: metav1.ObjectMeta{Name: "test-pr", Namespace: "default"},
		Spec: v1alpha2.PackageRevisionSpec{
			RepositoryName: "test-repo",
			PackageName:    "pkg",
			WorkspaceName:  "ws",
			Lifecycle:      v1alpha2.PackageRevisionLifecycleDraft,
		},
	}
	rawBytes, _ := json.Marshal(pr)

	req := admission.Request{
		AdmissionRequest: admissionv1.AdmissionRequest{
			Operation: admissionv1.Create,
			Object:    runtime.RawExtension{Raw: rawBytes},
		},
	}

	resp := validator.Handle(context.Background(), req)
	assert.True(t, resp.Allowed, "expected CREATE to be allowed: %s", resp.Result.Message)
}

// TestHandlePackageRevisionWebhookCreateMissingRepository tests CREATE rejection when repo not found.
func TestHandlePackageRevisionWebhookCreateMissingRepository(t *testing.T) {
	scheme := runtime.NewScheme()
	v1alpha2.AddToScheme(scheme)
	configapi.AddToScheme(scheme)

	client := newFakeClientBuilder().WithScheme(scheme).Build()
	validator := NewPackageRevisionValidator(client, configtypes.LifecycleOptions{AllowDirectPublicationFromDraft: true})

	pr := &v1alpha2.PackageRevision{
		ObjectMeta: metav1.ObjectMeta{Name: "test-pr", Namespace: "default"},
		Spec: v1alpha2.PackageRevisionSpec{
			RepositoryName: "nonexistent",
			PackageName:    "pkg",
			WorkspaceName:  "ws",
			Lifecycle:      v1alpha2.PackageRevisionLifecycleDraft,
		},
	}
	rawBytes, _ := json.Marshal(pr)

	req := admission.Request{
		AdmissionRequest: admissionv1.AdmissionRequest{
			Operation: admissionv1.Create,
			Object:    runtime.RawExtension{Raw: rawBytes},
		},
	}

	resp := validator.Handle(context.Background(), req)
	assert.False(t, resp.Allowed)
	assert.Contains(t, resp.Result.Message, "not found")
}

// TestHandlePackageRevisionWebhookUpdate tests UPDATE operation handling.
func TestHandlePackageRevisionWebhookUpdate(t *testing.T) {
	oldPR := &v1alpha2.PackageRevision{
		ObjectMeta: metav1.ObjectMeta{Name: "test-pr", Namespace: "default"},
		Spec: v1alpha2.PackageRevisionSpec{
			RepositoryName: "test-repo",
			PackageName:    "pkg",
			WorkspaceName:  "ws",
			Lifecycle:      v1alpha2.PackageRevisionLifecycleDraft,
		},
	}

	newPR := &v1alpha2.PackageRevision{
		ObjectMeta: metav1.ObjectMeta{Name: "test-pr", Namespace: "default"},
		Spec: v1alpha2.PackageRevisionSpec{
			RepositoryName: "test-repo",
			PackageName:    "pkg",
			WorkspaceName:  "ws",
			Lifecycle:      v1alpha2.PackageRevisionLifecycleProposed,
		},
	}

	oldBytes, _ := json.Marshal(oldPR)
	newBytes, _ := json.Marshal(newPR)

	validator := NewPackageRevisionValidator(newFakeClientBuilder().Build(), configtypes.LifecycleOptions{AllowDirectPublicationFromDraft: true})

	req := admission.Request{
		AdmissionRequest: admissionv1.AdmissionRequest{
			Operation: admissionv1.Update,
			OldObject: runtime.RawExtension{Raw: oldBytes},
			Object:    runtime.RawExtension{Raw: newBytes},
		},
	}

	resp := validator.Handle(context.Background(), req)
	assert.True(t, resp.Allowed, "expected UPDATE to be allowed: %s", resp.Result.Message)
}

// TestHandlePackageRevisionWebhookDelete tests DELETE operation handling.
func TestHandlePackageRevisionWebhookDelete(t *testing.T) {
	scheme := runtime.NewScheme()
	v1alpha2.AddToScheme(scheme)

	pr := &v1alpha2.PackageRevision{
		ObjectMeta: metav1.ObjectMeta{Name: "test-pr", Namespace: "default", UID: "uid-123"},
		Spec: v1alpha2.PackageRevisionSpec{
			RepositoryName: "test-repo",
			PackageName:    "pkg",
			WorkspaceName:  "ws",
			Lifecycle:      v1alpha2.PackageRevisionLifecycleDraft,
		},
	}

	rawBytes, _ := json.Marshal(pr)
	validator := NewPackageRevisionValidator(newFakeClientBuilder().WithScheme(scheme).Build(), configtypes.LifecycleOptions{AllowDirectPublicationFromDraft: true})

	req := admission.Request{
		AdmissionRequest: admissionv1.AdmissionRequest{
			Operation: admissionv1.Delete,
			OldObject: runtime.RawExtension{Raw: rawBytes},
		},
	}

	resp := validator.Handle(context.Background(), req)
	assert.True(t, resp.Allowed)
}

// TestHandlePackageRevisionWebhookDeleteWithReference tests DELETE rejection when referenced by other packages.
func TestHandlePackageRevisionWebhookDeleteWithReference(t *testing.T) {
	scheme := runtime.NewScheme()
	v1alpha2.AddToScheme(scheme)
	configapi.AddToScheme(scheme)

	prToDelete := &v1alpha2.PackageRevision{
		ObjectMeta: metav1.ObjectMeta{Name: "upstream-pr", Namespace: "default", UID: "uid-upstream"},
		Spec: v1alpha2.PackageRevisionSpec{
			RepositoryName: "test-repo",
			PackageName:    "upstream",
			WorkspaceName:  "ws",
			Lifecycle:      v1alpha2.PackageRevisionLifecycleDraft,
		},
	}

	// A downstream that clones the target by upstream reference DOES block its
	// deletion.
	dependentPR := &v1alpha2.PackageRevision{
		ObjectMeta: metav1.ObjectMeta{Name: "downstream-pr", Namespace: "default", UID: "uid-downstream"},
		Spec: v1alpha2.PackageRevisionSpec{
			RepositoryName: "test-repo",
			PackageName:    "downstream",
			WorkspaceName:  "ws",
			Lifecycle:      v1alpha2.PackageRevisionLifecycleDraft,
			Source: &v1alpha2.PackageSource{
				CloneFrom: &v1alpha2.UpstreamPackage{
					UpstreamRef: &v1alpha2.PackageRevisionRef{Name: "upstream-pr"},
				},
			},
		},
	}

	rawBytes, _ := json.Marshal(prToDelete)

	client := newFakeClientBuilder().WithScheme(scheme).WithObjects(dependentPR).Build()
	validator := NewPackageRevisionValidator(client, configtypes.LifecycleOptions{AllowDirectPublicationFromDraft: true})

	req := admission.Request{
		AdmissionRequest: admissionv1.AdmissionRequest{
			Operation: admissionv1.Delete,
			OldObject: runtime.RawExtension{Raw: rawBytes},
		},
	}

	resp := validator.Handle(context.Background(), req)
	assert.False(t, resp.Allowed)
	assert.Contains(t, resp.Result.Message, "referenced")
}

// TestHandlePackageRevisionWebhookDeleteWithCopyFromDoesNotBlock verifies that a
// CopyFrom reference does NOT block deletion of the source. A copy produces a new
// revision of the same package rather than a downstream dependency, so copy
// references are not tracked.
func TestHandlePackageRevisionWebhookDeleteWithCopyFromDoesNotBlock(t *testing.T) {
	scheme := runtime.NewScheme()
	v1alpha2.AddToScheme(scheme)
	configapi.AddToScheme(scheme)

	// The target is Draft so the only thing that could block deletion is a
	// reference; this isolates the CopyFrom behavior.
	prToDelete := &v1alpha2.PackageRevision{
		ObjectMeta: metav1.ObjectMeta{Name: "upstream-pr", Namespace: "default", UID: "uid-upstream"},
		Spec: v1alpha2.PackageRevisionSpec{
			RepositoryName: "test-repo",
			PackageName:    "upstream",
			WorkspaceName:  "ws",
			Lifecycle:      v1alpha2.PackageRevisionLifecycleDraft,
		},
	}

	copyPR := &v1alpha2.PackageRevision{
		ObjectMeta: metav1.ObjectMeta{Name: "copy-pr", Namespace: "default", UID: "uid-copy"},
		Spec: v1alpha2.PackageRevisionSpec{
			RepositoryName: "test-repo",
			PackageName:    "upstream",
			WorkspaceName:  "ws2",
			Lifecycle:      v1alpha2.PackageRevisionLifecycleDraft,
			Source: &v1alpha2.PackageSource{
				CopyFrom: &v1alpha2.PackageRevisionRef{Name: "upstream-pr"},
			},
		},
	}

	rawBytes, _ := json.Marshal(prToDelete)

	client := newFakeClientBuilder().WithScheme(scheme).WithObjects(copyPR).Build()
	validator := NewPackageRevisionValidator(client, configtypes.LifecycleOptions{AllowDirectPublicationFromDraft: true})

	req := admission.Request{
		AdmissionRequest: admissionv1.AdmissionRequest{
			Operation: admissionv1.Delete,
			OldObject: runtime.RawExtension{Raw: rawBytes},
		},
	}

	resp := validator.Handle(context.Background(), req)
	assert.True(t, resp.Allowed, "CopyFrom reference must not block deletion of the source")
}

// TestInitEqual tests PackageInitSpec equality.
func TestInitEqual(t *testing.T) {
	tests := []struct {
		name  string
		i1    *v1alpha2.PackageInitSpec
		i2    *v1alpha2.PackageInitSpec
		equal bool
	}{
		{
			name:  "both nil",
			i1:    nil,
			i2:    nil,
			equal: true,
		},
		{
			name:  "one nil one not",
			i1:    nil,
			i2:    &v1alpha2.PackageInitSpec{},
			equal: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := initEqual(tt.i1, tt.i2)
			assert.Equal(t, tt.equal, result)
		})
	}
}

// TestCloneFromEqual tests UpstreamPackage equality for CloneFrom.
func TestCloneFromEqual(t *testing.T) {
	tests := []struct {
		name  string
		c1    *v1alpha2.UpstreamPackage
		c2    *v1alpha2.UpstreamPackage
		equal bool
	}{
		{
			name:  "both nil",
			c1:    nil,
			c2:    nil,
			equal: true,
		},
		{
			name:  "one nil one not",
			c1:    nil,
			c2:    &v1alpha2.UpstreamPackage{},
			equal: false,
		},
		{
			name:  "identical UpstreamRef",
			c1:    &v1alpha2.UpstreamPackage{UpstreamRef: &v1alpha2.PackageRevisionRef{Name: "upstream"}},
			c2:    &v1alpha2.UpstreamPackage{UpstreamRef: &v1alpha2.PackageRevisionRef{Name: "upstream"}},
			equal: true,
		},
		{
			name:  "different UpstreamRef names",
			c1:    &v1alpha2.UpstreamPackage{UpstreamRef: &v1alpha2.PackageRevisionRef{Name: "upstream1"}},
			c2:    &v1alpha2.UpstreamPackage{UpstreamRef: &v1alpha2.PackageRevisionRef{Name: "upstream2"}},
			equal: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := cloneFromEqual(tt.c1, tt.c2)
			assert.Equal(t, tt.equal, result)
		})
	}
}

// TestUpgradeEqual tests PackageUpgradeSpec equality.
func TestUpgradeEqual(t *testing.T) {
	tests := []struct {
		name  string
		u1    *v1alpha2.PackageUpgradeSpec
		u2    *v1alpha2.PackageUpgradeSpec
		equal bool
	}{
		{
			name:  "both nil",
			u1:    nil,
			u2:    nil,
			equal: true,
		},
		{
			name:  "one nil one not",
			u1:    nil,
			u2:    &v1alpha2.PackageUpgradeSpec{},
			equal: false,
		},
		{
			name: "identical specs",
			u1: &v1alpha2.PackageUpgradeSpec{
				OldUpstream:    v1alpha2.PackageRevisionRef{Name: "old"},
				NewUpstream:    v1alpha2.PackageRevisionRef{Name: "new"},
				CurrentPackage: v1alpha2.PackageRevisionRef{Name: "current"},
				Strategy:       "fast-forward",
			},
			u2: &v1alpha2.PackageUpgradeSpec{
				OldUpstream:    v1alpha2.PackageRevisionRef{Name: "old"},
				NewUpstream:    v1alpha2.PackageRevisionRef{Name: "new"},
				CurrentPackage: v1alpha2.PackageRevisionRef{Name: "current"},
				Strategy:       "fast-forward",
			},
			equal: true,
		},
		{
			name:  "force upgrade differs",
			u1:    &v1alpha2.PackageUpgradeSpec{OldUpstream: v1alpha2.PackageRevisionRef{Name: "old"}},
			u2:    &v1alpha2.PackageUpgradeSpec{OldUpstream: v1alpha2.PackageRevisionRef{Name: "old"}, ForceUpgrade: true},
			equal: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := upgradeEqual(tt.u1, tt.u2)
			assert.Equal(t, tt.equal, result)
		})
	}
}

// TestHandleCreate tests Handle method with CREATE operation.
func TestHandleCreate(t *testing.T) {
	scheme := runtime.NewScheme()
	v1alpha2.AddToScheme(scheme)
	configapi.AddToScheme(scheme)

	repo := &configapi.Repository{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-repo",
			Namespace: "default",
			Annotations: map[string]string{
				configapi.AnnotationKeyV1Alpha2Migration: configapi.AnnotationValueMigrationEnabled,
			},
		},
	}
	client := newFakeClientBuilder().WithScheme(scheme).WithObjects(repo).Build()
	validator := NewPackageRevisionValidator(client, configtypes.LifecycleOptions{AllowDirectPublicationFromDraft: true})

	pr := &v1alpha2.PackageRevision{
		ObjectMeta: metav1.ObjectMeta{Name: "test-pr", Namespace: "default"},
		Spec: v1alpha2.PackageRevisionSpec{
			RepositoryName: "test-repo",
			PackageName:    "pkg",
			WorkspaceName:  "ws",
			Lifecycle:      v1alpha2.PackageRevisionLifecycleDraft,
		},
	}
	rawBytes, _ := json.Marshal(pr)

	req := admission.Request{
		AdmissionRequest: admissionv1.AdmissionRequest{
			Operation: admissionv1.Create,
			Object:    runtime.RawExtension{Raw: rawBytes},
		},
	}

	resp := validator.Handle(context.Background(), req)
	assert.True(t, resp.Allowed)
}

// TestHandleCreateEmptyObject tests Handle rejects empty CREATE object.
func TestHandleCreateEmptyObject(t *testing.T) {
	validator := NewPackageRevisionValidator(newFakeClientBuilder().Build(), configtypes.LifecycleOptions{AllowDirectPublicationFromDraft: true})

	req := admission.Request{
		AdmissionRequest: admissionv1.AdmissionRequest{
			Operation: admissionv1.Create,
			Object:    runtime.RawExtension{Raw: []byte{}},
		},
	}

	resp := validator.Handle(context.Background(), req)
	assert.False(t, resp.Allowed)
	assert.Contains(t, resp.Result.Message, "empty")
}

// TestHandleCreateMalformedJSON tests Handle rejects malformed CREATE JSON.
func TestHandleCreateMalformedJSON(t *testing.T) {
	validator := NewPackageRevisionValidator(newFakeClientBuilder().Build(), configtypes.LifecycleOptions{AllowDirectPublicationFromDraft: true})

	req := admission.Request{
		AdmissionRequest: admissionv1.AdmissionRequest{
			Operation: admissionv1.Create,
			Object:    runtime.RawExtension{Raw: []byte(`{invalid}`)},
		},
	}

	resp := validator.Handle(context.Background(), req)
	assert.False(t, resp.Allowed)
	assert.Contains(t, resp.Result.Message, "unmarshal")
}

// TestHandleUpdate tests Handle method with UPDATE operation.
func TestHandleUpdate(t *testing.T) {
	oldPR := &v1alpha2.PackageRevision{
		ObjectMeta: metav1.ObjectMeta{Name: "test-pr", Namespace: "default"},
		Spec: v1alpha2.PackageRevisionSpec{
			RepositoryName: "test-repo",
			PackageName:    "pkg",
			WorkspaceName:  "ws",
			Lifecycle:      v1alpha2.PackageRevisionLifecycleDraft,
		},
	}

	newPR := &v1alpha2.PackageRevision{
		ObjectMeta: metav1.ObjectMeta{Name: "test-pr", Namespace: "default"},
		Spec: v1alpha2.PackageRevisionSpec{
			RepositoryName: "test-repo",
			PackageName:    "pkg",
			WorkspaceName:  "ws",
			Lifecycle:      v1alpha2.PackageRevisionLifecycleProposed,
		},
	}

	oldBytes, _ := json.Marshal(oldPR)
	newBytes, _ := json.Marshal(newPR)

	validator := NewPackageRevisionValidator(newFakeClientBuilder().Build(), configtypes.LifecycleOptions{AllowDirectPublicationFromDraft: true})

	req := admission.Request{
		AdmissionRequest: admissionv1.AdmissionRequest{
			Operation: admissionv1.Update,
			OldObject: runtime.RawExtension{Raw: oldBytes},
			Object:    runtime.RawExtension{Raw: newBytes},
		},
	}

	resp := validator.Handle(context.Background(), req)
	assert.True(t, resp.Allowed)
}

// TestHandleUpdateEmptyNewObject tests Handle rejects empty UPDATE new object.
func TestHandleUpdateEmptyNewObject(t *testing.T) {
	oldPR := &v1alpha2.PackageRevision{
		ObjectMeta: metav1.ObjectMeta{Name: "test-pr", Namespace: "default"},
	}
	oldBytes, _ := json.Marshal(oldPR)

	validator := NewPackageRevisionValidator(newFakeClientBuilder().Build(), configtypes.LifecycleOptions{AllowDirectPublicationFromDraft: true})

	req := admission.Request{
		AdmissionRequest: admissionv1.AdmissionRequest{
			Operation: admissionv1.Update,
			OldObject: runtime.RawExtension{Raw: oldBytes},
			Object:    runtime.RawExtension{Raw: []byte{}},
		},
	}

	resp := validator.Handle(context.Background(), req)
	assert.False(t, resp.Allowed)
	assert.Contains(t, resp.Result.Message, "empty")
}

// TestHandleUpdateValidTransition tests Handle allows valid UPDATE transition.
func TestHandleUpdateValidTransition(t *testing.T) {
	oldPR := &v1alpha2.PackageRevision{
		ObjectMeta: metav1.ObjectMeta{Name: "test-pr", Namespace: "default"},
		Spec: v1alpha2.PackageRevisionSpec{
			RepositoryName: "test-repo",
			PackageName:    "pkg",
			WorkspaceName:  "ws",
			Lifecycle:      v1alpha2.PackageRevisionLifecycleDraft,
		},
	}
	newPR := &v1alpha2.PackageRevision{
		ObjectMeta: metav1.ObjectMeta{Name: "test-pr", Namespace: "default"},
		Spec: v1alpha2.PackageRevisionSpec{
			RepositoryName: "test-repo",
			PackageName:    "pkg",
			WorkspaceName:  "ws",
			Lifecycle:      v1alpha2.PackageRevisionLifecycleProposed,
		},
	}
	oldBytes, _ := json.Marshal(oldPR)
	newBytes, _ := json.Marshal(newPR)

	validator := NewPackageRevisionValidator(newFakeClientBuilder().Build(), configtypes.LifecycleOptions{AllowDirectPublicationFromDraft: true})

	req := admission.Request{
		AdmissionRequest: admissionv1.AdmissionRequest{
			Operation: admissionv1.Update,
			OldObject: runtime.RawExtension{Raw: oldBytes},
			Object:    runtime.RawExtension{Raw: newBytes},
		},
	}

	resp := validator.Handle(context.Background(), req)
	assert.True(t, resp.Allowed)
}

// TestHandleDelete tests Handle method with DELETE operation.
func TestHandleDelete(t *testing.T) {
	scheme := runtime.NewScheme()
	v1alpha2.AddToScheme(scheme)

	pr := &v1alpha2.PackageRevision{
		ObjectMeta: metav1.ObjectMeta{Name: "test-pr", Namespace: "default", UID: "uid-123"},
		Spec: v1alpha2.PackageRevisionSpec{
			RepositoryName: "test-repo",
			PackageName:    "pkg",
			WorkspaceName:  "ws",
			Lifecycle:      v1alpha2.PackageRevisionLifecycleDraft,
		},
	}

	rawBytes, _ := json.Marshal(pr)
	validator := NewPackageRevisionValidator(newFakeClientBuilder().WithScheme(scheme).Build(), configtypes.LifecycleOptions{AllowDirectPublicationFromDraft: true})

	req := admission.Request{
		AdmissionRequest: admissionv1.AdmissionRequest{
			Operation: admissionv1.Delete,
			OldObject: runtime.RawExtension{Raw: rawBytes},
		},
	}

	resp := validator.Handle(context.Background(), req)
	assert.True(t, resp.Allowed)
}

// TestHandleDeleteEmptyObject tests Handle rejects empty DELETE object.
func TestHandleDeleteEmptyObject(t *testing.T) {
	validator := NewPackageRevisionValidator(newFakeClientBuilder().Build(), configtypes.LifecycleOptions{AllowDirectPublicationFromDraft: true})

	req := admission.Request{
		AdmissionRequest: admissionv1.AdmissionRequest{
			Operation: admissionv1.Delete,
			OldObject: runtime.RawExtension{Raw: []byte{}},
		},
	}

	resp := validator.Handle(context.Background(), req)
	assert.False(t, resp.Allowed)
	assert.Contains(t, resp.Result.Message, "empty")
}

// TestHandleUnknownOperation tests Handle allows unknown operations.
func TestHandleUnknownOperation(t *testing.T) {
	validator := NewPackageRevisionValidator(newFakeClientBuilder().Build(), configtypes.LifecycleOptions{AllowDirectPublicationFromDraft: true})

	req := admission.Request{
		AdmissionRequest: admissionv1.AdmissionRequest{
			Operation: admissionv1.Connect,
			Object:    runtime.RawExtension{Raw: []byte(`{}`)},
		},
	}

	resp := validator.Handle(context.Background(), req)
	assert.True(t, resp.Allowed)
}

// TestValidateCreateInvalidLifecycle tests ValidateCreate rejects invalid lifecycle for user-created packages.
func TestValidateCreateInvalidLifecycle(t *testing.T) {
	validator := NewPackageRevisionValidator(newFakeClientBuilder().Build(), configtypes.LifecycleOptions{AllowDirectPublicationFromDraft: true})

	// User-created package (has Source) with invalid lifecycle
	pr := &v1alpha2.PackageRevision{
		ObjectMeta: metav1.ObjectMeta{Name: "test-pr", Namespace: "default"},
		Spec: v1alpha2.PackageRevisionSpec{
			RepositoryName: "test-repo",
			PackageName:    "pkg",
			WorkspaceName:  "ws",
			Lifecycle:      v1alpha2.PackageRevisionLifecyclePublished,
			Source: &v1alpha2.PackageSource{
				Init: &v1alpha2.PackageInitSpec{Description: "test"},
			},
		},
	}

	_, err := validator.ValidateCreate(context.Background(), pr)
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "lifecycle must be Draft on creation")
}

// TestValidateCreateMissingLifecycle tests ValidateCreate rejects missing lifecycle for user-created packages.
func TestValidateCreateMissingLifecycle(t *testing.T) {
	validator := NewPackageRevisionValidator(newFakeClientBuilder().Build(), configtypes.LifecycleOptions{AllowDirectPublicationFromDraft: true})

	// User-created package (has Source) without lifecycle
	pr := &v1alpha2.PackageRevision{
		ObjectMeta: metav1.ObjectMeta{Name: "test-pr", Namespace: "default"},
		Spec: v1alpha2.PackageRevisionSpec{
			RepositoryName: "test-repo",
			PackageName:    "pkg",
			WorkspaceName:  "ws",
			Source: &v1alpha2.PackageSource{
				Init: &v1alpha2.PackageInitSpec{Description: "test"},
			},
		},
	}

	_, err := validator.ValidateCreate(context.Background(), pr)
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "lifecycle is required")
}

// TestValidateCreateRepoDiscoveredPublished tests ValidateCreate allows Published for repo-discovered packages.
func TestValidateCreateRepoDiscoveredPublished(t *testing.T) {
	scheme := runtime.NewScheme()
	v1alpha2.AddToScheme(scheme)
	configapi.AddToScheme(scheme)

	repo := &configapi.Repository{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-repo",
			Namespace: "default",
			Annotations: map[string]string{
				configapi.AnnotationKeyV1Alpha2Migration: configapi.AnnotationValueMigrationEnabled,
			},
		},
	}
	client := newFakeClientBuilder().WithScheme(scheme).WithObjects(repo).Build()
	validator := NewPackageRevisionValidator(client, configtypes.LifecycleOptions{AllowDirectPublicationFromDraft: true})

	// Repo-discovered package (Source=nil) with Published lifecycle
	pr := &v1alpha2.PackageRevision{
		ObjectMeta: metav1.ObjectMeta{Name: "test-pr", Namespace: "default"},
		Spec: v1alpha2.PackageRevisionSpec{
			RepositoryName: "test-repo",
			PackageName:    "pkg",
			WorkspaceName:  "ws",
			Lifecycle:      v1alpha2.PackageRevisionLifecyclePublished,
			// Source is nil - repo-discovered
		},
	}

	_, err := validator.ValidateCreate(context.Background(), pr)
	assert.NoError(t, err)
}

// TestValidateCreateRepoDiscoveredDeletionProposed tests ValidateCreate allows DeletionProposed for repo-discovered packages.
func TestValidateCreateRepoDiscoveredDeletionProposed(t *testing.T) {
	scheme := runtime.NewScheme()
	v1alpha2.AddToScheme(scheme)
	configapi.AddToScheme(scheme)

	repo := &configapi.Repository{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-repo",
			Namespace: "default",
			Annotations: map[string]string{
				configapi.AnnotationKeyV1Alpha2Migration: configapi.AnnotationValueMigrationEnabled,
			},
		},
	}
	client := newFakeClientBuilder().WithScheme(scheme).WithObjects(repo).Build()
	validator := NewPackageRevisionValidator(client, configtypes.LifecycleOptions{AllowDirectPublicationFromDraft: true})

	// Repo-discovered package (Source=nil) with DeletionProposed lifecycle
	pr := &v1alpha2.PackageRevision{
		ObjectMeta: metav1.ObjectMeta{Name: "test-pr", Namespace: "default"},
		Spec: v1alpha2.PackageRevisionSpec{
			RepositoryName: "test-repo",
			PackageName:    "pkg",
			WorkspaceName:  "ws",
			Lifecycle:      v1alpha2.PackageRevisionLifecycleDeletionProposed,
			// Source is nil - repo-discovered
		},
	}

	_, err := validator.ValidateCreate(context.Background(), pr)
	assert.NoError(t, err)
}

// TestValidateCreateUserCreatedDraft tests ValidateCreate accepts Draft for user-created packages.
func TestValidateCreateUserCreatedDraft(t *testing.T) {
	scheme := runtime.NewScheme()
	v1alpha2.AddToScheme(scheme)
	configapi.AddToScheme(scheme)

	repo := &configapi.Repository{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-repo",
			Namespace: "default",
			Annotations: map[string]string{
				configapi.AnnotationKeyV1Alpha2Migration: configapi.AnnotationValueMigrationEnabled,
			},
		},
	}
	client := newFakeClientBuilder().WithScheme(scheme).WithObjects(repo).Build()
	validator := NewPackageRevisionValidator(client, configtypes.LifecycleOptions{AllowDirectPublicationFromDraft: true})

	// User-created package (has Source) with Draft lifecycle
	pr := &v1alpha2.PackageRevision{
		ObjectMeta: metav1.ObjectMeta{Name: "test-pr", Namespace: "default"},
		Spec: v1alpha2.PackageRevisionSpec{
			RepositoryName: "test-repo",
			PackageName:    "pkg",
			WorkspaceName:  "ws1",
			Lifecycle:      v1alpha2.PackageRevisionLifecycleDraft,
			Source: &v1alpha2.PackageSource{
				Init: &v1alpha2.PackageInitSpec{Description: "test"},
			},
		},
	}

	_, err := validator.ValidateCreate(context.Background(), pr)
	assert.NoError(t, err)
}

// TestValidateCreateUserCreatedProposed tests ValidateCreate rejects Proposed for user-created packages,
// because source, metadata sync and render only run on Drafts.
func TestValidateCreateUserCreatedProposed(t *testing.T) {
	scheme := runtime.NewScheme()
	v1alpha2.AddToScheme(scheme)
	configapi.AddToScheme(scheme)

	repo := &configapi.Repository{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-repo",
			Namespace: "default",
			Annotations: map[string]string{
				configapi.AnnotationKeyV1Alpha2Migration: configapi.AnnotationValueMigrationEnabled,
			},
		},
	}
	client := newFakeClientBuilder().WithScheme(scheme).WithObjects(repo).Build()
	validator := NewPackageRevisionValidator(client, configtypes.LifecycleOptions{AllowDirectPublicationFromDraft: true})

	// User-created package (has Source) with Proposed lifecycle
	pr := &v1alpha2.PackageRevision{
		ObjectMeta: metav1.ObjectMeta{Name: "test-pr", Namespace: "default"},
		Spec: v1alpha2.PackageRevisionSpec{
			RepositoryName: "test-repo",
			PackageName:    "pkg",
			WorkspaceName:  "ws2",
			Lifecycle:      v1alpha2.PackageRevisionLifecycleProposed,
			Source: &v1alpha2.PackageSource{
				Init: &v1alpha2.PackageInitSpec{Description: "test"},
			},
		},
	}

	_, err := validator.ValidateCreate(context.Background(), pr)
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "lifecycle must be Draft on creation")
}

// TestValidateCreateUserCreatedMissingRepository tests ValidateCreate rejects missing repository for user-created packages.
func TestValidateCreateUserCreatedMissingRepository(t *testing.T) {
	scheme := runtime.NewScheme()
	v1alpha2.AddToScheme(scheme)
	configapi.AddToScheme(scheme)

	client := newFakeClientBuilder().WithScheme(scheme).Build()
	validator := NewPackageRevisionValidator(client, configtypes.LifecycleOptions{AllowDirectPublicationFromDraft: true})

	// User-created package with missing repository
	pr := &v1alpha2.PackageRevision{
		ObjectMeta: metav1.ObjectMeta{Name: "test-pr", Namespace: "default"},
		Spec: v1alpha2.PackageRevisionSpec{
			RepositoryName: "nonexistent",
			PackageName:    "pkg",
			WorkspaceName:  "ws",
			Lifecycle:      v1alpha2.PackageRevisionLifecycleDraft,
			Source: &v1alpha2.PackageSource{
				Init: &v1alpha2.PackageInitSpec{Description: "test"},
			},
		},
	}

	_, err := validator.ValidateCreate(context.Background(), pr)
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "repository validation failed")
}

// TestValidateUpdateInvalidTransition tests ValidateUpdate rejects invalid lifecycle transition.
func TestValidateUpdateInvalidTransition(t *testing.T) {
	validator := NewPackageRevisionValidator(newFakeClientBuilder().Build(), configtypes.LifecycleOptions{AllowDirectPublicationFromDraft: true})

	oldPR := &v1alpha2.PackageRevision{
		Spec: v1alpha2.PackageRevisionSpec{Lifecycle: v1alpha2.PackageRevisionLifecyclePublished},
	}
	newPR := &v1alpha2.PackageRevision{
		Spec: v1alpha2.PackageRevisionSpec{Lifecycle: v1alpha2.PackageRevisionLifecycleDraft},
	}

	_, err := validator.ValidateUpdate(context.Background(), oldPR, newPR)
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "invalid transition")
}

// TestValidateUpdateLastRenderFailed tests ValidateUpdate blocks Draft and Proposed packages
// whose last render failed, and allows the other transitions.
func TestValidateUpdateLastRenderFailed(t *testing.T) {
	validator := NewPackageRevisionValidator(newFakeClientBuilder().Build(), configtypes.LifecycleOptions{AllowDirectPublicationFromDraft: true})

	tests := []struct {
		from, to v1alpha2.PackageRevisionLifecycle
		wantErr  bool
	}{
		{v1alpha2.PackageRevisionLifecycleDraft, v1alpha2.PackageRevisionLifecycleProposed, true},
		{v1alpha2.PackageRevisionLifecycleDraft, v1alpha2.PackageRevisionLifecyclePublished, true},
		{v1alpha2.PackageRevisionLifecycleProposed, v1alpha2.PackageRevisionLifecyclePublished, true},
		{v1alpha2.PackageRevisionLifecycleProposed, v1alpha2.PackageRevisionLifecycleDraft, false},
		{v1alpha2.PackageRevisionLifecycleDeletionProposed, v1alpha2.PackageRevisionLifecyclePublished, false},
		{v1alpha2.PackageRevisionLifecyclePublished, v1alpha2.PackageRevisionLifecycleDeletionProposed, false},
	}

	for _, tt := range tests {
		t.Run(string(tt.from)+" to "+string(tt.to), func(t *testing.T) {
			status := v1alpha2.PackageRevisionStatus{
				Conditions: []metav1.Condition{{
					Type:    v1alpha2.ConditionRendered,
					Status:  metav1.ConditionFalse,
					Reason:  v1alpha2.ReasonRenderFailed,
					Message: "function failed",
				}},
			}
			oldPR := &v1alpha2.PackageRevision{Spec: v1alpha2.PackageRevisionSpec{Lifecycle: tt.from}, Status: status}
			newPR := &v1alpha2.PackageRevision{Spec: v1alpha2.PackageRevisionSpec{Lifecycle: tt.to}, Status: status}

			_, err := validator.ValidateUpdate(context.Background(), oldPR, newPR)
			if tt.wantErr {
				assert.ErrorContains(t, err, "last render failed")
			} else {
				assert.NoError(t, err)
			}
		})
	}
}

// TestValidateUpdateOperationRenderPending tests ValidateUpdate waits for operation content to render.
func TestValidateUpdateOperationRenderPending(t *testing.T) {
	validator := NewPackageRevisionValidator(newFakeClientBuilder().Build(), configtypes.LifecycleOptions{AllowDirectPublicationFromDraft: true})

	upstream := &v1alpha2.UpstreamPackage{UpstreamRef: &v1alpha2.PackageRevisionRef{Name: "upstream.pkg.v1"}}
	clone := &v1alpha2.PackageSource{CloneFrom: upstream}
	subpackageClone := &v1alpha2.SubpackageOperation{SubpackageDir: "my-subpkg", CloneFrom: upstream}
	subpackageCloneHash := SubpackageOperationHash(subpackageClone)
	rendered := func(status metav1.ConditionStatus) []metav1.Condition {
		return []metav1.Condition{{Type: v1alpha2.ConditionRendered, Status: status, Reason: v1alpha2.ReasonPending}}
	}

	packages := []struct {
		name    string
		spec    v1alpha2.PackageRevisionSpec
		status  v1alpha2.PackageRevisionStatus
		wantErr string
	}{
		{
			name:    "source not applied",
			spec:    v1alpha2.PackageRevisionSpec{Source: clone},
			wantErr: "cannot change lifecycle until spec.source is applied and rendered",
		},
		{
			name:    "source not rendered",
			spec:    v1alpha2.PackageRevisionSpec{Source: clone},
			status:  v1alpha2.PackageRevisionStatus{CreationSource: "clone", Conditions: rendered(metav1.ConditionUnknown)},
			wantErr: "cannot change lifecycle until the source or subpackage operation's content is rendered",
		},
		{
			name:    "source applied, no Rendered condition yet",
			spec:    v1alpha2.PackageRevisionSpec{Source: clone},
			status:  v1alpha2.PackageRevisionStatus{CreationSource: "clone"},
			wantErr: "content is rendered",
		},
		{
			name:    "subpackage operation not applied",
			spec:    v1alpha2.PackageRevisionSpec{SubpackageOperation: subpackageClone},
			status:  v1alpha2.PackageRevisionStatus{Conditions: rendered(metav1.ConditionTrue)},
			wantErr: "cannot change lifecycle until spec.subpackageOperation is applied and rendered",
		},
		{
			name: "subpackage operation changed since it last ran",
			spec: v1alpha2.PackageRevisionSpec{SubpackageOperation: subpackageClone},
			status: v1alpha2.PackageRevisionStatus{
				LastSubpackageOperationHash: "sha256:previous", Conditions: rendered(metav1.ConditionTrue),
			},
			wantErr: "spec.subpackageOperation is applied and rendered",
		},
		{
			name: "subpackage operation not rendered",
			spec: v1alpha2.PackageRevisionSpec{SubpackageOperation: subpackageClone},
			status: v1alpha2.PackageRevisionStatus{
				LastSubpackageOperationHash: subpackageCloneHash, Conditions: rendered(metav1.ConditionUnknown),
			},
			wantErr: "content is rendered",
		},
		{
			name:   "source rendered",
			spec:   v1alpha2.PackageRevisionSpec{Source: clone},
			status: v1alpha2.PackageRevisionStatus{CreationSource: "clone", Conditions: rendered(metav1.ConditionTrue)},
		},
		{
			name: "subpackage operation rendered",
			spec: v1alpha2.PackageRevisionSpec{SubpackageOperation: subpackageClone},
			status: v1alpha2.PackageRevisionStatus{
				LastSubpackageOperationHash: subpackageCloneHash, Conditions: rendered(metav1.ConditionTrue),
			},
		},
	}

	transitions := []struct {
		from, to v1alpha2.PackageRevisionLifecycle
		gated    bool
	}{
		{v1alpha2.PackageRevisionLifecycleDraft, v1alpha2.PackageRevisionLifecycleProposed, true},
		{v1alpha2.PackageRevisionLifecycleDraft, v1alpha2.PackageRevisionLifecyclePublished, true},
		{v1alpha2.PackageRevisionLifecycleProposed, v1alpha2.PackageRevisionLifecyclePublished, true},
		{v1alpha2.PackageRevisionLifecycleProposed, v1alpha2.PackageRevisionLifecycleDraft, false},
		{v1alpha2.PackageRevisionLifecycleDeletionProposed, v1alpha2.PackageRevisionLifecyclePublished, false},
	}

	for _, p := range packages {
		for _, tr := range transitions {
			t.Run(p.name+", "+string(tr.from)+" to "+string(tr.to), func(t *testing.T) {
				oldPR := &v1alpha2.PackageRevision{Spec: *p.spec.DeepCopy(), Status: *p.status.DeepCopy()}
				oldPR.Spec.Lifecycle = tr.from
				newPR := oldPR.DeepCopy()
				newPR.Spec.Lifecycle = tr.to

				_, err := validator.ValidateUpdate(context.Background(), oldPR, newPR)
				if p.wantErr != "" && tr.gated {
					assert.ErrorContains(t, err, p.wantErr)
				} else {
					assert.NoError(t, err)
				}
			})
		}
	}
}

// TestSubpackageOperationHash tests the hash matches what earlier controllers recorded in status.
func TestSubpackageOperationHash(t *testing.T) {
	upstream := &v1alpha2.UpstreamPackage{UpstreamRef: &v1alpha2.PackageRevisionRef{Name: "upstream.pkg.v1"}}
	op := &v1alpha2.SubpackageOperation{SubpackageDir: "my-subpkg", CloneFrom: upstream}

	assert.Equal(t, "sha256:3c5c4a7fce5d8ce8197be413bd8ca3c3193185fafe50fe501335084b8c2bb98a", SubpackageOperationHash(op))
	assert.NotEqual(t, SubpackageOperationHash(op),
		SubpackageOperationHash(&v1alpha2.SubpackageOperation{SubpackageDir: "other-subpkg", CloneFrom: upstream}))
}

// TestValidateUpdateNoLifecycleChange tests ValidateUpdate allows when lifecycle unchanged.
func TestValidateUpdateNoLifecycleChange(t *testing.T) {
	validator := NewPackageRevisionValidator(newFakeClientBuilder().Build(), configtypes.LifecycleOptions{AllowDirectPublicationFromDraft: true})

	oldPR := &v1alpha2.PackageRevision{
		Spec: v1alpha2.PackageRevisionSpec{Lifecycle: v1alpha2.PackageRevisionLifecycleDraft},
	}
	newPR := &v1alpha2.PackageRevision{
		Spec: v1alpha2.PackageRevisionSpec{Lifecycle: v1alpha2.PackageRevisionLifecycleDraft},
	}

	_, err := validator.ValidateUpdate(context.Background(), oldPR, newPR)
	assert.NoError(t, err)
}

// TestValidateWorkspaceUniqueness tests workspace uniqueness validation.
func TestValidateWorkspaceUniqueness(t *testing.T) {
	scheme := runtime.NewScheme()
	v1alpha2.AddToScheme(scheme)

	existingPR := &v1alpha2.PackageRevision{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "existing-pr",
			Namespace: "default",
			Labels: map[string]string{
				v1alpha2.RepositoryLabelKey: "test-repo",
			},
		},
		Spec: v1alpha2.PackageRevisionSpec{
			RepositoryName: "test-repo",
			PackageName:    "pkg",
			WorkspaceName:  "ws",
		},
	}

	client := newFakeClientBuilder().WithScheme(scheme).WithObjects(existingPR).Build()
	validator := NewPackageRevisionValidator(client, configtypes.LifecycleOptions{AllowDirectPublicationFromDraft: true})

	newPR := &v1alpha2.PackageRevision{
		ObjectMeta: metav1.ObjectMeta{Namespace: "default"},
		Spec: v1alpha2.PackageRevisionSpec{
			RepositoryName: "test-repo",
			PackageName:    "pkg",
			WorkspaceName:  "ws",
		},
	}

	err := validator.validateWorkspaceUniqueness(context.Background(), newPR)
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "workspace")
}

// TestValidateWorkspaceUniquenessIgnoresOtherKeys verifies that PackageRevisions that
// differ in repository, package or workspace, or live in another namespace, do not
// trip the indexed uniqueness check.
func TestValidateWorkspaceUniquenessIgnoresOtherKeys(t *testing.T) {
	mk := func(name, ns, repo, pkg, ws string) *v1alpha2.PackageRevision {
		return &v1alpha2.PackageRevision{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns},
			Spec:       v1alpha2.PackageRevisionSpec{RepositoryName: repo, PackageName: pkg, WorkspaceName: ws},
		}
	}

	c := newFakeClientBuilder().WithObjects(
		mk("other-repo", "default", "repo-b", "pkg", "ws"),
		mk("other-pkg", "default", "repo-a", "pkg2", "ws"),
		mk("other-ws", "default", "repo-a", "pkg", "ws2"),
		mk("other-ns", "other", "repo-a", "pkg", "ws"),
	).Build()
	validator := NewPackageRevisionValidator(c, configtypes.LifecycleOptions{AllowDirectPublicationFromDraft: true})

	assert.NoError(t, validator.validateWorkspaceUniqueness(context.Background(), mk("new", "default", "repo-a", "pkg", "ws")))

	// The same key in the same namespace is still rejected, but the object itself is skipped.
	require.NoError(t, c.Create(context.Background(), mk("dup", "default", "repo-a", "pkg", "ws")))
	assert.Error(t, validator.validateWorkspaceUniqueness(context.Background(), mk("new", "default", "repo-a", "pkg", "ws")))
	assert.NoError(t, validator.validateWorkspaceUniqueness(context.Background(), mk("dup", "default", "repo-a", "pkg", "ws")))
}

// TestUnmarshalInto tests the unmarshalInto helper method.
func TestUnmarshalInto(t *testing.T) {
	validator := NewPackageRevisionValidator(newFakeClientBuilder().Build(), configtypes.LifecycleOptions{AllowDirectPublicationFromDraft: true})

	tests := []struct {
		name      string
		raw       []byte
		target    any
		fieldName string
		wantErr   bool
		errMsg    string
	}{
		{
			name:      "valid unmarshaling",
			raw:       []byte(`{"apiVersion":"porch.kpt.dev/v1alpha2","kind":"PackageRevision"}`),
			target:    &v1alpha2.PackageRevision{},
			fieldName: "test",
			wantErr:   false,
		},
		{
			name:      "empty bytes",
			raw:       []byte{},
			target:    &v1alpha2.PackageRevision{},
			fieldName: "test",
			wantErr:   true,
			errMsg:    "is empty",
		},
		{
			name:      "malformed JSON",
			raw:       []byte(`{invalid}`),
			target:    &v1alpha2.PackageRevision{},
			fieldName: "test",
			wantErr:   true,
			errMsg:    "failed to unmarshal",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			resp := validator.unmarshalInto(tt.raw, tt.target, tt.fieldName)
			if tt.wantErr {
				require.NotNil(t, resp)
				assert.Contains(t, resp.Result.Message, tt.errMsg)
			} else {
				assert.Nil(t, resp)
			}
		})
	}
}

// TestUnmarshalPackageRevision tests the unmarshalPackageRevision helper method.
func TestUnmarshalPackageRevision(t *testing.T) {
	validator := NewPackageRevisionValidator(newFakeClientBuilder().Build(), configtypes.LifecycleOptions{AllowDirectPublicationFromDraft: true})

	tests := []struct {
		name      string
		raw       []byte
		fieldName string
		wantErr   bool
	}{
		{
			name:      "valid object",
			raw:       []byte(`{"apiVersion":"porch.kpt.dev/v1alpha2","kind":"PackageRevision","metadata":{"name":"test"}}`),
			fieldName: "test",
			wantErr:   false,
		},
		{
			name:      "empty bytes",
			raw:       []byte{},
			fieldName: "test",
			wantErr:   true,
		},
		{
			name:      "malformed JSON",
			raw:       []byte(`{invalid}`),
			fieldName: "test",
			wantErr:   true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			pr, errResp := validator.unmarshalPackageRevision(tt.raw, tt.fieldName)
			if tt.wantErr {
				require.NotNil(t, errResp)
				assert.Nil(t, pr)
			} else {
				assert.Nil(t, errResp)
				require.NotNil(t, pr)
			}
		})
	}
}

// TestHandleCreateValid tests handleCreate with valid object.
func TestHandleCreateValid(t *testing.T) {
	scheme := runtime.NewScheme()
	v1alpha2.AddToScheme(scheme)
	configapi.AddToScheme(scheme)

	repo := &configapi.Repository{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-repo",
			Namespace: "default",
			Annotations: map[string]string{
				configapi.AnnotationKeyV1Alpha2Migration: configapi.AnnotationValueMigrationEnabled,
			},
		},
	}
	client := newFakeClientBuilder().WithScheme(scheme).WithObjects(repo).Build()
	validator := NewPackageRevisionValidator(client, configtypes.LifecycleOptions{AllowDirectPublicationFromDraft: true})

	pr := &v1alpha2.PackageRevision{
		ObjectMeta: metav1.ObjectMeta{Name: "test-pr", Namespace: "default"},
		Spec: v1alpha2.PackageRevisionSpec{
			RepositoryName: "test-repo",
			PackageName:    "pkg",
			WorkspaceName:  "ws",
			Lifecycle:      v1alpha2.PackageRevisionLifecycleDraft,
		},
	}
	rawBytes, _ := json.Marshal(pr)

	req := admission.Request{
		AdmissionRequest: admissionv1.AdmissionRequest{
			Operation: admissionv1.Create,
			Object:    runtime.RawExtension{Raw: rawBytes},
		},
	}

	resp := validator.handleCreate(context.Background(), req)
	assert.True(t, resp.Allowed)
}

// TestHandleCreateValidationFails tests handleCreate when validation fails.
func TestHandleCreateValidationFails(t *testing.T) {
	client := newFakeClientBuilder().Build()
	validator := NewPackageRevisionValidator(client, configtypes.LifecycleOptions{AllowDirectPublicationFromDraft: true})

	pr := &v1alpha2.PackageRevision{
		ObjectMeta: metav1.ObjectMeta{Name: "test-pr", Namespace: "default"},
		Spec: v1alpha2.PackageRevisionSpec{
			RepositoryName: "nonexistent",
			PackageName:    "pkg",
			WorkspaceName:  "ws",
			Lifecycle:      v1alpha2.PackageRevisionLifecycleDraft,
		},
	}
	rawBytes, _ := json.Marshal(pr)

	req := admission.Request{
		AdmissionRequest: admissionv1.AdmissionRequest{
			Operation: admissionv1.Create,
			Object:    runtime.RawExtension{Raw: rawBytes},
		},
	}

	resp := validator.handleCreate(context.Background(), req)
	assert.False(t, resp.Allowed)
	assert.Contains(t, resp.Result.Message, "not found")
}

// TestHandleUpdateValid tests handleUpdate with valid objects and transition.
func TestHandleUpdateValid(t *testing.T) {
	oldPR := &v1alpha2.PackageRevision{
		ObjectMeta: metav1.ObjectMeta{Name: "test-pr", Namespace: "default"},
		Spec: v1alpha2.PackageRevisionSpec{
			RepositoryName: "test-repo",
			PackageName:    "pkg",
			WorkspaceName:  "ws",
			Lifecycle:      v1alpha2.PackageRevisionLifecycleDraft,
		},
	}
	newPR := &v1alpha2.PackageRevision{
		ObjectMeta: metav1.ObjectMeta{Name: "test-pr", Namespace: "default"},
		Spec: v1alpha2.PackageRevisionSpec{
			RepositoryName: "test-repo",
			PackageName:    "pkg",
			WorkspaceName:  "ws",
			Lifecycle:      v1alpha2.PackageRevisionLifecycleProposed,
		},
	}

	oldBytes, _ := json.Marshal(oldPR)
	newBytes, _ := json.Marshal(newPR)

	validator := NewPackageRevisionValidator(newFakeClientBuilder().Build(), configtypes.LifecycleOptions{AllowDirectPublicationFromDraft: true})

	req := admission.Request{
		AdmissionRequest: admissionv1.AdmissionRequest{
			Operation: admissionv1.Update,
			OldObject: runtime.RawExtension{Raw: oldBytes},
			Object:    runtime.RawExtension{Raw: newBytes},
		},
	}

	resp := validator.handleUpdate(context.Background(), req)
	assert.True(t, resp.Allowed)
}

// TestHandleUpdateImmutableFieldFails tests handleUpdate when immutable field changes.
func TestHandleUpdateImmutableFieldFails(t *testing.T) {
	oldPR := &v1alpha2.PackageRevision{
		ObjectMeta: metav1.ObjectMeta{Name: "test-pr", Namespace: "default"},
		Spec: v1alpha2.PackageRevisionSpec{
			RepositoryName: "test-repo",
			PackageName:    "pkg",
			WorkspaceName:  "ws",
			Lifecycle:      v1alpha2.PackageRevisionLifecycleDraft,
		},
	}
	newPR := &v1alpha2.PackageRevision{
		ObjectMeta: metav1.ObjectMeta{Name: "test-pr", Namespace: "default"},
		Spec: v1alpha2.PackageRevisionSpec{
			RepositoryName: "different-repo",
			PackageName:    "pkg",
			WorkspaceName:  "ws",
			Lifecycle:      v1alpha2.PackageRevisionLifecycleDraft,
		},
	}

	oldBytes, _ := json.Marshal(oldPR)
	newBytes, _ := json.Marshal(newPR)

	validator := NewPackageRevisionValidator(newFakeClientBuilder().Build(), configtypes.LifecycleOptions{AllowDirectPublicationFromDraft: true})

	req := admission.Request{
		AdmissionRequest: admissionv1.AdmissionRequest{
			Operation: admissionv1.Update,
			OldObject: runtime.RawExtension{Raw: oldBytes},
			Object:    runtime.RawExtension{Raw: newBytes},
		},
	}

	resp := validator.handleUpdate(context.Background(), req)
	assert.False(t, resp.Allowed)
	assert.Contains(t, resp.Result.Message, "immutable")
}

// TestHandleDeleteValid tests handleDelete with valid object.
func TestHandleDeleteValid(t *testing.T) {
	scheme := runtime.NewScheme()
	v1alpha2.AddToScheme(scheme)

	pr := &v1alpha2.PackageRevision{
		ObjectMeta: metav1.ObjectMeta{Name: "test-pr", Namespace: "default", UID: "uid-123"},
		Spec: v1alpha2.PackageRevisionSpec{
			RepositoryName: "test-repo",
			PackageName:    "pkg",
			WorkspaceName:  "ws",
		},
	}
	rawBytes, _ := json.Marshal(pr)

	validator := NewPackageRevisionValidator(newFakeClientBuilder().WithScheme(scheme).Build(), configtypes.LifecycleOptions{AllowDirectPublicationFromDraft: true})

	req := admission.Request{
		AdmissionRequest: admissionv1.AdmissionRequest{
			Operation: admissionv1.Delete,
			OldObject: runtime.RawExtension{Raw: rawBytes},
		},
	}

	resp := validator.handleDelete(context.Background(), req)
	assert.True(t, resp.Allowed)
}

// TestHandleDeleteWithReference tests handleDelete rejects when referenced.
func TestHandleDeleteWithReference(t *testing.T) {
	scheme := runtime.NewScheme()
	v1alpha2.AddToScheme(scheme)

	prToDelete := &v1alpha2.PackageRevision{
		ObjectMeta: metav1.ObjectMeta{Name: "upstream-pr", Namespace: "default", UID: "uid-upstream"},
		Spec: v1alpha2.PackageRevisionSpec{
			RepositoryName: "test-repo",
			PackageName:    "upstream",
			WorkspaceName:  "ws",
		},
	}

	dependentPR := &v1alpha2.PackageRevision{
		ObjectMeta: metav1.ObjectMeta{Name: "downstream-pr", Namespace: "default", UID: "uid-downstream"},
		Spec: v1alpha2.PackageRevisionSpec{
			RepositoryName: "test-repo",
			PackageName:    "downstream",
			WorkspaceName:  "ws",
			Source: &v1alpha2.PackageSource{
				CloneFrom: &v1alpha2.UpstreamPackage{
					UpstreamRef: &v1alpha2.PackageRevisionRef{Name: "upstream-pr"},
				},
			},
		},
	}

	rawBytes, _ := json.Marshal(prToDelete)

	client := newFakeClientBuilder().WithScheme(scheme).WithObjects(dependentPR).Build()
	validator := NewPackageRevisionValidator(client, configtypes.LifecycleOptions{AllowDirectPublicationFromDraft: true})

	req := admission.Request{
		AdmissionRequest: admissionv1.AdmissionRequest{
			Operation: admissionv1.Delete,
			OldObject: runtime.RawExtension{Raw: rawBytes},
		},
	}

	resp := validator.handleDelete(context.Background(), req)
	assert.False(t, resp.Allowed)
	assert.Contains(t, resp.Result.Message, "referenced")
}

// TestValidateCreateWithInvalidSourceReference tests that CREATE succeeds even with
// non-existent source references (source validation is deferred to controller).
func TestValidateCreateWithInvalidSourceReference(t *testing.T) {
	scheme := runtime.NewScheme()
	v1alpha2.AddToScheme(scheme)
	configapi.AddToScheme(scheme)

	repo := &configapi.Repository{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-repo",
			Namespace: "default",
			Annotations: map[string]string{
				configapi.AnnotationKeyV1Alpha2Migration: configapi.AnnotationValueMigrationEnabled,
			},
		},
	}
	client := newFakeClientBuilder().WithScheme(scheme).WithObjects(repo).Build()
	validator := NewPackageRevisionValidator(client, configtypes.LifecycleOptions{AllowDirectPublicationFromDraft: true})

	pr := &v1alpha2.PackageRevision{
		ObjectMeta: metav1.ObjectMeta{Name: "test-pr", Namespace: "default"},
		Spec: v1alpha2.PackageRevisionSpec{
			RepositoryName: "test-repo",
			PackageName:    "pkg",
			WorkspaceName:  "ws",
			Lifecycle:      v1alpha2.PackageRevisionLifecycleDraft,
			Source: &v1alpha2.PackageSource{
				CopyFrom: &v1alpha2.PackageRevisionRef{Name: "nonexistent-upstream"},
			},
		},
	}

	// Webhook allows CREATE (source validation is in controller, not webhook)
	_, err := validator.ValidateCreate(context.Background(), pr)
	assert.NoError(t, err)
}

// TestValidateUpdateBlocksProposedDuringRender prevents propose when render in progress.
func TestValidateUpdateBlocksProposedDuringRender(t *testing.T) {
	validator := NewPackageRevisionValidator(nil, configtypes.LifecycleOptions{AllowDirectPublicationFromDraft: true})

	oldPR := &v1alpha2.PackageRevision{
		ObjectMeta: metav1.ObjectMeta{Name: "test", Namespace: "default"},
		Spec: v1alpha2.PackageRevisionSpec{
			Lifecycle: v1alpha2.PackageRevisionLifecycleDraft,
		},
	}

	newPR := &v1alpha2.PackageRevision{
		ObjectMeta: metav1.ObjectMeta{Name: "test", Namespace: "default"},
		Spec: v1alpha2.PackageRevisionSpec{
			Lifecycle: v1alpha2.PackageRevisionLifecycleProposed,
		},
		Status: v1alpha2.PackageRevisionStatus{
			RenderingPrrResourceVersion: "v1", // Render in progress
		},
	}

	_, err := validator.ValidateUpdate(context.Background(), oldPR, newPR)
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "render race prevention")
}

// TestValidateUpdateBlocksPublishWhenVersionsMismatch blocks publish when render not observed.
func TestValidateUpdateBlocksPublishWhenVersionsMismatch(t *testing.T) {
	validator := NewPackageRevisionValidator(nil, configtypes.LifecycleOptions{AllowDirectPublicationFromDraft: true})

	oldPR := &v1alpha2.PackageRevision{
		ObjectMeta: metav1.ObjectMeta{Name: "test", Namespace: "default"},
		Spec: v1alpha2.PackageRevisionSpec{
			Lifecycle: v1alpha2.PackageRevisionLifecycleProposed,
		},
	}

	newPR := &v1alpha2.PackageRevision{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test",
			Namespace: "default",
			Annotations: map[string]string{
				v1alpha2.AnnotationRenderRequest: "v2",
			},
		},
		Spec: v1alpha2.PackageRevisionSpec{
			Lifecycle: v1alpha2.PackageRevisionLifecyclePublished,
		},
		Status: v1alpha2.PackageRevisionStatus{
			ObservedPrrResourceVersion: "v1", // Versions don't match - render not observed
		},
	}

	_, err := validator.ValidateUpdate(context.Background(), oldPR, newPR)
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "render race prevention")
}

// TestValidateUpdateAllowsPublishWhenNoRenderInProgress allows publish when render not in progress.
func TestValidateUpdateAllowsPublishWhenNoRenderInProgress(t *testing.T) {
	validator := NewPackageRevisionValidator(nil, configtypes.LifecycleOptions{AllowDirectPublicationFromDraft: true})

	oldPR := &v1alpha2.PackageRevision{
		ObjectMeta: metav1.ObjectMeta{Name: "test", Namespace: "default"},
		Spec: v1alpha2.PackageRevisionSpec{
			Lifecycle: v1alpha2.PackageRevisionLifecycleProposed,
		},
	}

	newPR := &v1alpha2.PackageRevision{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test",
			Namespace: "default",
			Annotations: map[string]string{
				v1alpha2.AnnotationRenderRequest: "54321",
			},
		},
		Spec: v1alpha2.PackageRevisionSpec{
			Lifecycle: v1alpha2.PackageRevisionLifecyclePublished,
		},
		Status: v1alpha2.PackageRevisionStatus{
			RenderingPrrResourceVersion: "",      // No render in progress
			ObservedPrrResourceVersion:  "54321", // Matches annotation - render observed
		},
	}

	_, err := validator.ValidateUpdate(context.Background(), oldPR, newPR)
	assert.NoError(t, err)
}

// TestValidateUpdateSkipsRenderCheckForDraftTransitions skips render guard for draft.
func TestValidateUpdateSkipsRenderCheckForDraftTransitions(t *testing.T) {
	validator := NewPackageRevisionValidator(nil, configtypes.LifecycleOptions{AllowDirectPublicationFromDraft: true})

	oldPR := &v1alpha2.PackageRevision{
		ObjectMeta: metav1.ObjectMeta{Name: "test", Namespace: "default"},
		Spec: v1alpha2.PackageRevisionSpec{
			Lifecycle: v1alpha2.PackageRevisionLifecycleDraft,
		},
	}

	newPR := &v1alpha2.PackageRevision{
		ObjectMeta: metav1.ObjectMeta{Name: "test", Namespace: "default"},
		Spec: v1alpha2.PackageRevisionSpec{
			Lifecycle: v1alpha2.PackageRevisionLifecycleDraft,
		},
		Status: v1alpha2.PackageRevisionStatus{
			RenderingPrrResourceVersion: "v1", // Even with render in progress
		},
	}

	_, err := validator.ValidateUpdate(context.Background(), oldPR, newPR)
	assert.NoError(t, err)
}

// TestValidateDeleteAllowsAllOnDeletionTimestamp tests ValidateDelete allows all deletes when marked for GC.
func TestValidateDeleteAllowsAllOnDeletionTimestamp(t *testing.T) {
	validator := NewPackageRevisionValidator(newFakeClientBuilder().Build(), configtypes.LifecycleOptions{AllowDirectPublicationFromDraft: true})

	now := metav1.Now()

	lifecycles := []v1alpha2.PackageRevisionLifecycle{
		v1alpha2.PackageRevisionLifecycleDraft,
		v1alpha2.PackageRevisionLifecycleProposed,
		v1alpha2.PackageRevisionLifecyclePublished,
		v1alpha2.PackageRevisionLifecycleDeletionProposed,
	}

	for _, lc := range lifecycles {
		t.Run(string(lc), func(t *testing.T) {
			pr := &v1alpha2.PackageRevision{
				ObjectMeta: metav1.ObjectMeta{
					Name:              "test-pr",
					Namespace:         "default",
					DeletionTimestamp: &now,
				},
				Spec: v1alpha2.PackageRevisionSpec{
					RepositoryName: "test-repo",
					PackageName:    "pkg",
					WorkspaceName:  "ws",
					Lifecycle:      lc,
				},
			}

			_, err := validator.ValidateDelete(context.Background(), pr)
			assert.NoError(t, err, "should allow deletion of %s when deletionTimestamp is set", lc)
		})
	}
}

// TestValidateDeleteDeletionProposedPackage tests ValidateDelete allows deletion of DeletionProposed packages.
func TestValidateDeleteDeletionProposedPackage(t *testing.T) {
	scheme := runtime.NewScheme()
	v1alpha2.AddToScheme(scheme)
	validator := NewPackageRevisionValidator(newFakeClientBuilder().WithScheme(scheme).Build(), configtypes.LifecycleOptions{AllowDirectPublicationFromDraft: true})

	pr := &v1alpha2.PackageRevision{
		ObjectMeta: metav1.ObjectMeta{Name: "test-pr", Namespace: "default"},
		Spec: v1alpha2.PackageRevisionSpec{
			RepositoryName: "test-repo",
			PackageName:    "pkg",
			WorkspaceName:  "ws",
			Lifecycle:      v1alpha2.PackageRevisionLifecycleDeletionProposed,
		},
	}

	_, err := validator.ValidateDelete(context.Background(), pr)
	assert.NoError(t, err)
}

// TestValidateDeleteDraftPackage tests ValidateDelete allows deletion of Draft packages.
func TestValidateDeleteDraftPackage(t *testing.T) {
	scheme := runtime.NewScheme()
	v1alpha2.AddToScheme(scheme)
	validator := NewPackageRevisionValidator(newFakeClientBuilder().WithScheme(scheme).Build(), configtypes.LifecycleOptions{AllowDirectPublicationFromDraft: true})

	pr := &v1alpha2.PackageRevision{
		ObjectMeta: metav1.ObjectMeta{Name: "test-pr", Namespace: "default"},
		Spec: v1alpha2.PackageRevisionSpec{
			RepositoryName: "test-repo",
			PackageName:    "pkg",
			WorkspaceName:  "ws",
			Lifecycle:      v1alpha2.PackageRevisionLifecycleDraft,
		},
	}

	_, err := validator.ValidateDelete(context.Background(), pr)
	assert.NoError(t, err)
}

// TestValidateDeletePublishedPackageManualDelete tests ValidateDelete blocks manual deletion of Published packages.
// Published packages must transition to DeletionProposed first (lifecycle protection).
func TestValidateDeletePublishedPackageManualDelete(t *testing.T) {
	scheme := runtime.NewScheme()
	v1alpha2.AddToScheme(scheme)
	configapi.AddToScheme(scheme)

	repo := &configapi.Repository{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-repo",
			Namespace: "default",
		},
	}
	client := newFakeClientBuilder().WithScheme(scheme).WithObjects(repo).Build()
	validator := NewPackageRevisionValidator(client, configtypes.LifecycleOptions{AllowDirectPublicationFromDraft: true})

	// Published package without DeletionTimestamp - direct delete should be rejected
	pr := &v1alpha2.PackageRevision{
		ObjectMeta: metav1.ObjectMeta{Name: "test-pr", Namespace: "default"},
		Spec: v1alpha2.PackageRevisionSpec{
			RepositoryName: "test-repo",
			PackageName:    "pkg",
			WorkspaceName:  "ws",
			Lifecycle:      v1alpha2.PackageRevisionLifecyclePublished,
		},
	}

	_, err := validator.ValidateDelete(context.Background(), pr)
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "DeletionProposed")
}

// TestValidateDeletePublishedPackageCascadeDelete tests ValidateDelete allows cascade deletion of Published packages.
// When the owning Repository is being deleted, lifecycle protection is bypassed.
func TestValidateDeletePublishedPackageCascadeDelete(t *testing.T) {
	scheme := runtime.NewScheme()
	v1alpha2.AddToScheme(scheme)
	configapi.AddToScheme(scheme)

	// Repository IS being deleted (has DeletionTimestamp and finalizer for fake client validation)
	now := metav1.Now()
	repo := &configapi.Repository{
		ObjectMeta: metav1.ObjectMeta{
			Name:              "test-repo",
			Namespace:         "default",
			DeletionTimestamp: &now,
			Finalizers:        []string{"test.finalizer"}, // Required for fake client with DeletionTimestamp
		},
	}
	client := newFakeClientBuilder().WithScheme(scheme).WithObjects(repo).Build()
	validator := NewPackageRevisionValidator(client, configtypes.LifecycleOptions{AllowDirectPublicationFromDraft: true})

	// Published package — should be allowed because the owner repo is being deleted (cascade)
	pr := &v1alpha2.PackageRevision{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-pr",
			Namespace: "default",
		},
		Spec: v1alpha2.PackageRevisionSpec{
			RepositoryName: "test-repo",
			PackageName:    "pkg",
			WorkspaceName:  "ws",
			Lifecycle:      v1alpha2.PackageRevisionLifecyclePublished,
		},
	}

	_, err := validator.ValidateDelete(context.Background(), pr)
	assert.NoError(t, err)
}

// TestValidateDeletePublishedPackageRepoGone tests ValidateDelete allows deletion when the owner repo is already gone.
func TestValidateDeletePublishedPackageRepoGone(t *testing.T) {
	scheme := runtime.NewScheme()
	v1alpha2.AddToScheme(scheme)
	configapi.AddToScheme(scheme)

	// No repo object in the fake client — simulates repo already deleted
	client := newFakeClientBuilder().WithScheme(scheme).Build()
	validator := NewPackageRevisionValidator(client, configtypes.LifecycleOptions{AllowDirectPublicationFromDraft: true})

	// Published package whose repo no longer exists — should be allowed (orphan cleanup)
	pr := &v1alpha2.PackageRevision{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-pr",
			Namespace: "default",
		},
		Spec: v1alpha2.PackageRevisionSpec{
			RepositoryName: "test-repo",
			PackageName:    "pkg",
			WorkspaceName:  "ws",
			Lifecycle:      v1alpha2.PackageRevisionLifecyclePublished,
		},
	}

	_, err := validator.ValidateDelete(context.Background(), pr)
	assert.NoError(t, err)
}

// newFakeClientBuilder returns a fake client builder with the upstream name
// index registered, matching the cache index the controller sets up.
func newFakeClientBuilder() *fake.ClientBuilder {
	// WithIndex resolves the object's GVK against the default fake scheme, so the
	// porch types must be registered there first.
	_ = v1alpha2.AddToScheme(clientgoscheme.Scheme)
	// Mirrors the controller's index: names of clone and upgrade upstreams only.
	return fake.NewClientBuilder().WithIndex(&v1alpha2.PackageRevision{},
		WorkspaceKeyIndex,
		func(o client.Object) []string {
			pr := o.(*v1alpha2.PackageRevision)
			return []string{WorkspaceKey(pr.Spec.RepositoryName, pr.Spec.PackageName, pr.Spec.WorkspaceName)}
		}).WithIndex(&v1alpha2.PackageRevision{},
		UpstreamNameIndex,
		func(o client.Object) []string {
			pr := o.(*v1alpha2.PackageRevision)
			var names []string
			if src := pr.Spec.Source; src != nil {
				if src.CloneFrom != nil && src.CloneFrom.UpstreamRef != nil && src.CloneFrom.UpstreamRef.Name != "" {
					names = append(names, src.CloneFrom.UpstreamRef.Name)
				}
				if src.Upgrade != nil && src.Upgrade.NewUpstream.Name != "" {
					names = append(names, src.Upgrade.NewUpstream.Name)
				}
			}
			return names
		})
}

// TestHandlePackageRevisionWebhookDeleteWithUpgradeReference verifies that a package
// upgraded to the target as its new upstream blocks deletion of the target.
func TestHandlePackageRevisionWebhookDeleteWithUpgradeReference(t *testing.T) {
	scheme := runtime.NewScheme()
	v1alpha2.AddToScheme(scheme)
	configapi.AddToScheme(scheme)

	target := &v1alpha2.PackageRevision{
		ObjectMeta: metav1.ObjectMeta{Name: "upstream-v2", Namespace: "default", UID: "uid-target"},
		Spec: v1alpha2.PackageRevisionSpec{
			RepositoryName: "test-repo",
			PackageName:    "upstream",
			WorkspaceName:  "v2",
			Lifecycle:      v1alpha2.PackageRevisionLifecycleDraft,
		},
	}
	dependent := &v1alpha2.PackageRevision{
		ObjectMeta: metav1.ObjectMeta{Name: "downstream-pr", Namespace: "default", UID: "uid-downstream"},
		Spec: v1alpha2.PackageRevisionSpec{
			RepositoryName: "test-repo",
			PackageName:    "downstream",
			WorkspaceName:  "ws",
			Lifecycle:      v1alpha2.PackageRevisionLifecycleDraft,
			Source: &v1alpha2.PackageSource{
				Upgrade: &v1alpha2.PackageUpgradeSpec{
					OldUpstream: v1alpha2.PackageRevisionRef{Name: "upstream-v1"},
					NewUpstream: v1alpha2.PackageRevisionRef{Name: "upstream-v2"},
				},
			},
		},
	}

	rawBytes, _ := json.Marshal(target)
	base := newFakeClientBuilder().WithScheme(scheme).WithObjects(dependent).Build()
	validator := NewPackageRevisionValidator(base, configtypes.LifecycleOptions{AllowDirectPublicationFromDraft: true})

	req := admission.Request{
		AdmissionRequest: admissionv1.AdmissionRequest{
			Operation: admissionv1.Delete,
			OldObject: runtime.RawExtension{Raw: rawBytes},
		},
	}

	resp := validator.Handle(context.Background(), req)
	assert.False(t, resp.Allowed)
	assert.Contains(t, resp.Result.Message, "downstream-pr")
}

// TestHandlePackageRevisionWebhookDeleteSelfReferenceAllowed verifies that a package
// that names itself as its own upstream does not block its own deletion.
func TestHandlePackageRevisionWebhookDeleteSelfReferenceAllowed(t *testing.T) {
	scheme := runtime.NewScheme()
	v1alpha2.AddToScheme(scheme)
	configapi.AddToScheme(scheme)

	self := &v1alpha2.PackageRevision{
		ObjectMeta: metav1.ObjectMeta{Name: "self-pr", Namespace: "default", UID: "uid-self"},
		Spec: v1alpha2.PackageRevisionSpec{
			RepositoryName: "test-repo",
			PackageName:    "self",
			WorkspaceName:  "ws",
			Lifecycle:      v1alpha2.PackageRevisionLifecycleDraft,
			Source: &v1alpha2.PackageSource{
				CloneFrom: &v1alpha2.UpstreamPackage{
					UpstreamRef: &v1alpha2.PackageRevisionRef{Name: "self-pr"},
				},
			},
		},
	}

	rawBytes, _ := json.Marshal(self)
	base := newFakeClientBuilder().WithScheme(scheme).WithObjects(self).Build()
	validator := NewPackageRevisionValidator(base, configtypes.LifecycleOptions{AllowDirectPublicationFromDraft: true})

	req := admission.Request{
		AdmissionRequest: admissionv1.AdmissionRequest{
			Operation: admissionv1.Delete,
			OldObject: runtime.RawExtension{Raw: rawBytes},
		},
	}

	resp := validator.Handle(context.Background(), req)
	assert.True(t, resp.Allowed)
}

// TestHandlePackageRevisionWebhookDeleteFailsClosedOnListError verifies that the
// delete is rejected when the dependents cannot be listed.
func TestHandlePackageRevisionWebhookDeleteFailsClosedOnListError(t *testing.T) {
	scheme := runtime.NewScheme()
	v1alpha2.AddToScheme(scheme)
	configapi.AddToScheme(scheme)

	target := &v1alpha2.PackageRevision{
		ObjectMeta: metav1.ObjectMeta{Name: "upstream-pr", Namespace: "default", UID: "uid-target"},
		Spec: v1alpha2.PackageRevisionSpec{
			RepositoryName: "test-repo",
			PackageName:    "upstream",
			WorkspaceName:  "ws",
			Lifecycle:      v1alpha2.PackageRevisionLifecycleDraft,
		},
	}

	rawBytes, _ := json.Marshal(target)
	base := newFakeClientBuilder().WithScheme(scheme).Build()
	failing := interceptor.NewClient(base, interceptor.Funcs{
		List: func(_ context.Context, _ client.WithWatch, _ client.ObjectList, _ ...client.ListOption) error {
			return errors.New("list unavailable")
		},
	})
	validator := NewPackageRevisionValidator(failing, configtypes.LifecycleOptions{AllowDirectPublicationFromDraft: true})

	req := admission.Request{
		AdmissionRequest: admissionv1.AdmissionRequest{
			Operation: admissionv1.Delete,
			OldObject: runtime.RawExtension{Raw: rawBytes},
		},
	}

	resp := validator.Handle(context.Background(), req)
	assert.False(t, resp.Allowed)
	assert.Contains(t, resp.Result.Message, "cannot verify upstream references")
}

// TestValidateUpdateDeletionProposedBlockedByReference verifies that moving a
// referenced package to DeletionProposed is rejected before the destructive step.
func TestValidateUpdateDeletionProposedBlockedByReference(t *testing.T) {
	scheme := runtime.NewScheme()
	v1alpha2.AddToScheme(scheme)
	configapi.AddToScheme(scheme)

	base := v1alpha2.PackageRevision{
		ObjectMeta: metav1.ObjectMeta{Name: "upstream-pr", Namespace: "default", UID: "uid-upstream"},
		Spec: v1alpha2.PackageRevisionSpec{
			RepositoryName: "test-repo",
			PackageName:    "upstream",
			WorkspaceName:  "ws",
			Lifecycle:      v1alpha2.PackageRevisionLifecyclePublished,
		},
	}
	proposed := base
	proposed.Spec.Lifecycle = v1alpha2.PackageRevisionLifecycleDeletionProposed

	dependent := &v1alpha2.PackageRevision{
		ObjectMeta: metav1.ObjectMeta{Name: "downstream-pr", Namespace: "default", UID: "uid-downstream"},
		Spec: v1alpha2.PackageRevisionSpec{
			RepositoryName: "test-repo",
			PackageName:    "downstream",
			WorkspaceName:  "ws",
			Lifecycle:      v1alpha2.PackageRevisionLifecycleDraft,
			Source: &v1alpha2.PackageSource{
				CloneFrom: &v1alpha2.UpstreamPackage{
					UpstreamRef: &v1alpha2.PackageRevisionRef{Name: "upstream-pr"},
				},
			},
		},
	}

	c := newFakeClientBuilder().WithScheme(scheme).WithObjects(dependent).Build()
	validator := NewPackageRevisionValidator(c, configtypes.LifecycleOptions{AllowDirectPublicationFromDraft: true})

	_, err := validator.ValidateUpdate(context.Background(), &base, &proposed)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "cannot propose deletion")
	assert.Contains(t, err.Error(), "downstream-pr")
}

// TestValidateUpdateDeletionProposedAllowedWithoutReference verifies that a
// package with no dependents can still move to DeletionProposed.
func TestValidateUpdateDeletionProposedAllowedWithoutReference(t *testing.T) {
	scheme := runtime.NewScheme()
	v1alpha2.AddToScheme(scheme)
	configapi.AddToScheme(scheme)

	base := v1alpha2.PackageRevision{
		ObjectMeta: metav1.ObjectMeta{Name: "lonely-pr", Namespace: "default", UID: "uid-lonely"},
		Spec: v1alpha2.PackageRevisionSpec{
			RepositoryName: "test-repo",
			PackageName:    "lonely",
			WorkspaceName:  "ws",
			Lifecycle:      v1alpha2.PackageRevisionLifecyclePublished,
		},
	}
	proposed := base
	proposed.Spec.Lifecycle = v1alpha2.PackageRevisionLifecycleDeletionProposed

	c := newFakeClientBuilder().WithScheme(scheme).WithObjects(&base).Build()
	validator := NewPackageRevisionValidator(c, configtypes.LifecycleOptions{AllowDirectPublicationFromDraft: true})

	_, err := validator.ValidateUpdate(context.Background(), &base, &proposed)
	assert.NoError(t, err)
}

// TestFormatBlockersCapsList verifies that long blocker lists are capped with an overflow count.
func TestFormatBlockersCapsList(t *testing.T) {
	var all []string
	for i := 0; i < maxBlockersListed+5; i++ {
		all = append(all, "ns/pkg-"+strconv.Itoa(i))
	}
	got := formatBlockers(all)
	assert.Contains(t, got, "ns/pkg-0, ")
	assert.Contains(t, got, "ns/pkg-19")
	assert.NotContains(t, got, "ns/pkg-20")
	assert.Contains(t, got, "... (5 more)")

	assert.Equal(t, "ns/a, ns/b", formatBlockers([]string{"ns/a", "ns/b"}))
}

// TestSubpackageOperationChangedForceUpgrade checks that flipping forceUpgrade
// on a subpackage upgrade counts as a change, so the operation runs again.
func TestSubpackageOperationChangedForceUpgrade(t *testing.T) {
	op := func(force bool) *v1alpha2.SubpackageOperation {
		return &v1alpha2.SubpackageOperation{
			SubpackageDir: "sub",
			Upgrade: &v1alpha2.PackageUpgradeSpec{
				OldUpstream:    v1alpha2.PackageRevisionRef{Name: "old"},
				NewUpstream:    v1alpha2.PackageRevisionRef{Name: "new"},
				CurrentPackage: v1alpha2.PackageRevisionRef{Name: "current"},
				ForceUpgrade:   force,
			},
		}
	}

	assert.False(t, subpackageOperationChanged(op(false), op(false)))
	assert.True(t, subpackageOperationChanged(op(false), op(true)))
	assert.True(t, subpackageOperationChanged(op(true), op(false)))
}

const (
	testControllerUser = "system:serviceaccount:porch-system:porch-controllers"
	testOtherUser      = "kubernetes-admin"
)

func metadataPR(lc v1alpha2.PackageRevisionLifecycle, meta *v1alpha2.PackageMetadata) *v1alpha2.PackageRevision {
	return &v1alpha2.PackageRevision{
		ObjectMeta: metav1.ObjectMeta{Name: "repo.pkg.ws", Namespace: "default"},
		Spec: v1alpha2.PackageRevisionSpec{
			RepositoryName:  "repo",
			PackageName:     "pkg",
			WorkspaceName:   "ws",
			Lifecycle:       lc,
			PackageMetadata: meta,
		},
	}
}

func labelsMeta(kv ...string) *v1alpha2.PackageMetadata {
	labels := map[string]string{}
	for i := 0; i+1 < len(kv); i += 2 {
		labels[kv[i]] = kv[i+1]
	}
	return &v1alpha2.PackageMetadata{Labels: labels}
}

func updateRequest(t *testing.T, username string, oldPR, newPR *v1alpha2.PackageRevision) admission.Request {
	t.Helper()
	oldBytes, err := json.Marshal(oldPR)
	assert.NoError(t, err)
	newBytes, err := json.Marshal(newPR)
	assert.NoError(t, err)
	return admission.Request{
		AdmissionRequest: admissionv1.AdmissionRequest{
			Operation: admissionv1.Update,
			UserInfo:  authenticationv1.UserInfo{Username: username},
			OldObject: runtime.RawExtension{Raw: oldBytes},
			Object:    runtime.RawExtension{Raw: newBytes},
		},
	}
}

// TestPackageMetadataUpdateByLifecycle runs the same spec.packageMetadata edit through
// the webhook for each lifecycle and for both a user and the controllers.
func TestPackageMetadataUpdateByLifecycle(t *testing.T) {
	validator := NewPackageRevisionValidator(newFakeClientBuilder().Build(), configtypes.LifecycleOptions{}).
		WithControllerUsername(testControllerUser)

	tests := []struct {
		name       string
		oldLC      v1alpha2.PackageRevisionLifecycle
		newLC      v1alpha2.PackageRevisionLifecycle
		oldMeta    *v1alpha2.PackageMetadata
		newMeta    *v1alpha2.PackageMetadata
		username   string
		wantDenied bool
	}{
		{
			name:  "user edits Draft",
			oldLC: v1alpha2.PackageRevisionLifecycleDraft, newLC: v1alpha2.PackageRevisionLifecycleDraft,
			oldMeta: nil, newMeta: labelsMeta("a", "1"), username: testOtherUser,
		},
		{
			name:  "user edits Proposed",
			oldLC: v1alpha2.PackageRevisionLifecycleProposed, newLC: v1alpha2.PackageRevisionLifecycleProposed,
			oldMeta: nil, newMeta: labelsMeta("a", "1"), username: testOtherUser, wantDenied: true,
		},
		{
			name:  "user edits Published",
			oldLC: v1alpha2.PackageRevisionLifecyclePublished, newLC: v1alpha2.PackageRevisionLifecyclePublished,
			oldMeta: labelsMeta("a", "1"), newMeta: labelsMeta("a", "2"), username: testOtherUser, wantDenied: true,
		},
		{
			name:  "user removes all metadata from Published",
			oldLC: v1alpha2.PackageRevisionLifecyclePublished, newLC: v1alpha2.PackageRevisionLifecyclePublished,
			oldMeta: labelsMeta("a", "1"), newMeta: nil, username: testOtherUser, wantDenied: true,
		},
		{
			name:  "user edits DeletionProposed",
			oldLC: v1alpha2.PackageRevisionLifecycleDeletionProposed, newLC: v1alpha2.PackageRevisionLifecycleDeletionProposed,
			oldMeta: nil, newMeta: labelsMeta("a", "1"), username: testOtherUser, wantDenied: true,
		},
		{
			name:  "user edits while moving Draft to Proposed",
			oldLC: v1alpha2.PackageRevisionLifecycleDraft, newLC: v1alpha2.PackageRevisionLifecycleProposed,
			oldMeta: nil, newMeta: labelsMeta("a", "1"), username: testOtherUser, wantDenied: true,
		},
		{
			name:  "user edits while moving Proposed back to Draft",
			oldLC: v1alpha2.PackageRevisionLifecycleProposed, newLC: v1alpha2.PackageRevisionLifecycleDraft,
			oldMeta: nil, newMeta: labelsMeta("a", "1"), username: testOtherUser,
		},
		{
			name:  "controllers seed Published",
			oldLC: v1alpha2.PackageRevisionLifecyclePublished, newLC: v1alpha2.PackageRevisionLifecyclePublished,
			oldMeta: nil, newMeta: labelsMeta("a", "1"), username: testControllerUser,
		},
		{
			name:  "user without a controller name is not exempt",
			oldLC: v1alpha2.PackageRevisionLifecyclePublished, newLC: v1alpha2.PackageRevisionLifecyclePublished,
			oldMeta: nil, newMeta: labelsMeta("a", "1"), username: "", wantDenied: true,
		},
		{
			name:  "no metadata change on Published",
			oldLC: v1alpha2.PackageRevisionLifecyclePublished, newLC: v1alpha2.PackageRevisionLifecyclePublished,
			oldMeta: labelsMeta("a", "1"), newMeta: labelsMeta("a", "1"), username: testOtherUser,
		},
		{
			name:  "nil and empty metadata are the same",
			oldLC: v1alpha2.PackageRevisionLifecyclePublished, newLC: v1alpha2.PackageRevisionLifecyclePublished,
			oldMeta: nil, newMeta: &v1alpha2.PackageMetadata{}, username: testOtherUser,
		},
		{
			name:  "lifecycle change without metadata change",
			oldLC: v1alpha2.PackageRevisionLifecyclePublished, newLC: v1alpha2.PackageRevisionLifecycleDeletionProposed,
			oldMeta: labelsMeta("a", "1"), newMeta: labelsMeta("a", "1"), username: testOtherUser,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			oldPR := metadataPR(tt.oldLC, tt.oldMeta)
			newPR := metadataPR(tt.newLC, tt.newMeta)

			resp := validator.handleUpdate(context.Background(), updateRequest(t, tt.username, oldPR, newPR))

			if tt.wantDenied {
				assert.False(t, resp.Allowed, "expected the request to be denied")
				assert.Contains(t, resp.Result.Message, "spec.packageMetadata can only be changed while the package is a Draft")
			} else {
				assert.True(t, resp.Allowed, "expected the request to be allowed: %v", resp.Result)
			}
		})
	}
}

// TestValidateUpdateWithoutUserIsNotExempt checks the public ValidateUpdate, which has no user.
func TestValidateUpdateWithoutUserIsNotExempt(t *testing.T) {
	validator := NewPackageRevisionValidator(newFakeClientBuilder().Build(), configtypes.LifecycleOptions{}).
		WithControllerUsername(testControllerUser)

	oldPR := metadataPR(v1alpha2.PackageRevisionLifecyclePublished, nil)
	newPR := metadataPR(v1alpha2.PackageRevisionLifecyclePublished, labelsMeta("a", "1"))

	_, err := validator.ValidateUpdate(context.Background(), oldPR, newPR)
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "package metadata validation failed")
}

// TestPackageMetadataChanged covers the nil handling of the comparison.
func TestPackageMetadataChanged(t *testing.T) {
	assert.False(t, packageMetadataChanged(nil, nil))
	assert.False(t, packageMetadataChanged(nil, &v1alpha2.PackageMetadata{}))
	assert.False(t, packageMetadataChanged(&v1alpha2.PackageMetadata{Labels: map[string]string{}}, nil))
	assert.True(t, packageMetadataChanged(nil, labelsMeta("a", "1")))
	assert.True(t, packageMetadataChanged(labelsMeta("a", "1"), labelsMeta("a", "2")))
	assert.True(t, packageMetadataChanged(
		&v1alpha2.PackageMetadata{Annotations: map[string]string{"x": "1"}}, &v1alpha2.PackageMetadata{}))
}

// TestValidateCreateNames checks the package and workspace name rules on CREATE,
// for both user-created (Source set) and repo-discovered (Source nil) revisions.
func TestValidateCreateNames(t *testing.T) {
	// newFakeClientBuilder registers the v1alpha2 types and the indexes the webhook queries.
	builder := newFakeClientBuilder()
	assert.NoError(t, configapi.AddToScheme(clientgoscheme.Scheme))
	repo := &configapi.Repository{
		ObjectMeta: metav1.ObjectMeta{
			Name: "test-repo", Namespace: "default",
			Annotations: map[string]string{configapi.AnnotationKeyV1Alpha2Migration: configapi.AnnotationValueMigrationEnabled},
		},
	}
	validator := NewPackageRevisionValidator(
		builder.WithObjects(repo).Build(),
		configtypes.LifecycleOptions{})

	tests := []struct {
		name      string
		pkg       string
		workspace string
		wantErr   string // empty means the create is allowed
	}{
		{name: "plain names", pkg: "pkg", workspace: "ws1"},
		{name: "dashes", pkg: "my-pkg", workspace: "my-ws-1"},
		{name: "nested package path", pkg: "parent/child", workspace: "ws1"},
		{name: "63 character workspace", pkg: "pkg", workspace: strings.Repeat("a", 63)},
		{name: "dot in workspace", pkg: "pkg", workspace: "dot.ws", wantErr: "spec.workspaceName"},
		{name: "version-like workspace", pkg: "pkg", workspace: "v1.2", wantErr: "spec.workspaceName"},
		{name: "uppercase workspace", pkg: "pkg", workspace: "Bad", wantErr: "spec.workspaceName"},
		{name: "underscore workspace", pkg: "pkg", workspace: "bad_ws", wantErr: "spec.workspaceName"},
		{name: "64 character workspace", pkg: "pkg", workspace: strings.Repeat("a", 64), wantErr: "spec.workspaceName"},
		{name: "leading dash workspace", pkg: "pkg", workspace: "-ws", wantErr: "spec.workspaceName"},
		{name: "dot in package", pkg: "pk.g", workspace: "ws1", wantErr: "spec.packageName"},
		{name: "uppercase package", pkg: "Pkg", workspace: "ws1", wantErr: "spec.packageName"},
		{name: "double slash in package", pkg: "a//b", workspace: "ws1", wantErr: "spec.packageName"},
		{name: "dot in package path part", pkg: "parent/ch.ild", workspace: "ws1", wantErr: "spec.packageName"},
	}

	sources := map[string]*v1alpha2.PackageSource{
		"user-created":    {Init: &v1alpha2.PackageInitSpec{}},
		"repo-discovered": nil,
	}

	for kind, source := range sources {
		for _, tt := range tests {
			t.Run(kind+"/"+tt.name, func(t *testing.T) {
				pr := &v1alpha2.PackageRevision{
					ObjectMeta: metav1.ObjectMeta{Name: "test-repo.x.y", Namespace: "default"},
					Spec: v1alpha2.PackageRevisionSpec{
						RepositoryName: "test-repo",
						PackageName:    tt.pkg,
						WorkspaceName:  tt.workspace,
						Lifecycle:      v1alpha2.PackageRevisionLifecycleDraft,
						Source:         source,
					},
				}

				_, err := validator.ValidateCreate(context.Background(), pr)

				if tt.wantErr == "" {
					assert.NoError(t, err)
					return
				}
				assert.Error(t, err)
				assert.Contains(t, err.Error(), "name validation failed")
				assert.Contains(t, err.Error(), tt.wantErr)
			})
		}
	}
}

// TestValidateCreateNestedPackageNameLength checks that a nested package whose path and basename
// are each valid, but whose combined length is over 63, is refused on user create (as in v1alpha1)
// and accepted for repo-discovered revisions (as in the Git layer).
func TestValidateCreateNestedPackageNameLength(t *testing.T) {
	builder := newFakeClientBuilder()
	assert.NoError(t, configapi.AddToScheme(clientgoscheme.Scheme))
	repo := &configapi.Repository{
		ObjectMeta: metav1.ObjectMeta{
			Name: "test-repo", Namespace: "default",
			Annotations: map[string]string{configapi.AnnotationKeyV1Alpha2Migration: configapi.AnnotationValueMigrationEnabled},
		},
	}
	validator := NewPackageRevisionValidator(builder.WithObjects(repo).Build(), configtypes.LifecycleOptions{})

	nested := strings.Repeat("d", 40) + "/" + strings.Repeat("b", 40)
	tooLongBase := "parent/" + strings.Repeat("b", 64)
	tests := []struct {
		name        string
		pkg         string
		source      *v1alpha2.PackageSource
		wantAllowed bool
	}{
		{name: "user-created 40/40 nested", pkg: nested, source: &v1alpha2.PackageSource{Init: &v1alpha2.PackageInitSpec{}}},
		{name: "repo-discovered 40/40 nested", pkg: nested, wantAllowed: true},
		{name: "repo-discovered basename over 63", pkg: tooLongBase},
		{name: "repo-discovered path over 63", pkg: strings.Repeat("d", 64) + "/pkg"},
		{name: "repo-discovered empty basename", pkg: "parent/"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			pr := &v1alpha2.PackageRevision{
				ObjectMeta: metav1.ObjectMeta{Name: "test-repo.x.y", Namespace: "default"},
				Spec: v1alpha2.PackageRevisionSpec{
					RepositoryName: "test-repo",
					PackageName:    tt.pkg,
					WorkspaceName:  "ws1",
					Lifecycle:      v1alpha2.PackageRevisionLifecycleDraft,
					Source:         tt.source,
				},
			}

			_, err := validator.ValidateCreate(context.Background(), pr)

			if tt.wantAllowed {
				assert.NoError(t, err)
				return
			}
			assert.Error(t, err)
			assert.Contains(t, err.Error(), "spec.packageName")
		})
	}
}

// TestValidateUpdateIgnoresNames checks that a package that already exists with a name
// that would be refused today can still be updated, so it stays editable and deletable.
func TestValidateUpdateIgnoresNames(t *testing.T) {
	validator := NewPackageRevisionValidator(newFakeClientBuilder().Build(), configtypes.LifecycleOptions{})

	oldPR := metadataPR(v1alpha2.PackageRevisionLifecycleDraft, nil)
	oldPR.Spec.WorkspaceName = "dot.ws"
	newPR := oldPR.DeepCopy()
	newPR.Spec.Lifecycle = v1alpha2.PackageRevisionLifecycleProposed

	_, err := validator.ValidateUpdate(context.Background(), oldPR, newPR)
	assert.NoError(t, err)
}

// TestLeavingDraftRequiresSyncedPackageMetadata covers the check that stops a Draft from being
// proposed while its spec.packageMetadata edit is not yet in the Kptfile.
func TestLeavingDraftRequiresSyncedPackageMetadata(t *testing.T) {
	validator := NewPackageRevisionValidator(newFakeClientBuilder().Build(), configtypes.LifecycleOptions{AllowDirectPublicationFromDraft: true}).
		WithControllerUsername(testControllerUser)
	meta := labelsMeta("a", "1")

	tests := []struct {
		name       string
		oldLC      v1alpha2.PackageRevisionLifecycle
		newLC      v1alpha2.PackageRevisionLifecycle
		meta       *v1alpha2.PackageMetadata
		syncedHash string
		wantDenied bool
	}{
		{name: "synced edit can be proposed", oldLC: v1alpha2.PackageRevisionLifecycleDraft, newLC: v1alpha2.PackageRevisionLifecycleProposed,
			meta: meta, syncedHash: v1alpha2.PackageMetadataHash(meta)},
		{name: "unsynced edit cannot be proposed", oldLC: v1alpha2.PackageRevisionLifecycleDraft, newLC: v1alpha2.PackageRevisionLifecycleProposed,
			meta: meta, syncedHash: v1alpha2.PackageMetadataHash(labelsMeta("a", "0")), wantDenied: true},
		{name: "never-synced edit cannot be proposed", oldLC: v1alpha2.PackageRevisionLifecycleDraft, newLC: v1alpha2.PackageRevisionLifecycleProposed,
			meta: meta, wantDenied: true},
		{name: "unsynced edit cannot be published directly", oldLC: v1alpha2.PackageRevisionLifecycleDraft, newLC: v1alpha2.PackageRevisionLifecyclePublished,
			meta: meta, wantDenied: true},
		{name: "no metadata needs no sync", oldLC: v1alpha2.PackageRevisionLifecycleDraft, newLC: v1alpha2.PackageRevisionLifecycleProposed},
		{name: "only leaving Draft is checked", oldLC: v1alpha2.PackageRevisionLifecycleProposed, newLC: v1alpha2.PackageRevisionLifecyclePublished,
			meta: meta},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			oldPR := metadataPR(tt.oldLC, tt.meta)
			oldPR.Status.SyncedPackageMetadataHash = tt.syncedHash
			newPR := metadataPR(tt.newLC, tt.meta)
			newPR.Status.SyncedPackageMetadataHash = tt.syncedHash

			resp := validator.handleUpdate(context.Background(), updateRequest(t, testOtherUser, oldPR, newPR))

			if tt.wantDenied {
				assert.False(t, resp.Allowed, "expected the request to be denied")
				assert.Contains(t, resp.Result.Message, "spec.packageMetadata change is written to the Kptfile")
			} else {
				assert.True(t, resp.Allowed, "expected the request to be allowed: %v", resp.Result)
			}
		})
	}
}

// A typed client (porchctl rpkg propose) drops an empty labels map because of omitempty. The
// stored object still has it, and that is what was synced, so the propose must be allowed.
func TestLeavingDraftAllowsTypedUpdateOfSyncedEmptyMap(t *testing.T) {
	validator := NewPackageRevisionValidator(newFakeClientBuilder().Build(), configtypes.LifecycleOptions{}).
		WithControllerUsername(testControllerUser)

	stored := metadataPR(v1alpha2.PackageRevisionLifecycleDraft, &v1alpha2.PackageMetadata{})
	stored.Status.SyncedPackageMetadataHash = v1alpha2.PackageMetadataHash(&v1alpha2.PackageMetadata{Labels: map[string]string{}})
	typed := metadataPR(v1alpha2.PackageRevisionLifecycleProposed, &v1alpha2.PackageMetadata{Labels: map[string]string{}})
	typed.Status.SyncedPackageMetadataHash = stored.Status.SyncedPackageMetadataHash

	req := updateRequest(t, testOtherUser, stored, typed)
	// json.Marshal drops the empty map too, so put it back into the stored object only.
	oldRaw := strings.Replace(string(req.OldObject.Raw), `"packageMetadata":{}`, `"packageMetadata":{"labels":{}}`, 1)
	require.Contains(t, oldRaw, `"labels":{}`)
	req.OldObject.Raw = []byte(oldRaw)
	require.NotContains(t, string(req.Object.Raw), `"labels"`, "the typed update must not carry the empty map")

	resp := validator.handleUpdate(context.Background(), req)

	assert.True(t, resp.Allowed, "expected the request to be allowed: %v", resp.Result)
}
