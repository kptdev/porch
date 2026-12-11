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
	"testing"

	admissionv1 "k8s.io/api/admission/v1"
	authenticationv1 "k8s.io/api/authentication/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"

	"github.com/kptdev/porch/api/porch/v1alpha2"
	configtypes "github.com/kptdev/porch/config/types"
	"github.com/stretchr/testify/assert"
)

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
