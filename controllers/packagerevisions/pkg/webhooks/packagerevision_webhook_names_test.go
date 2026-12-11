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
	"strings"
	"testing"

	"github.com/kptdev/porch/api/porch/v1alpha2"
	configapi "github.com/kptdev/porch/api/porchconfig/v1alpha1"
	configtypes "github.com/kptdev/porch/config/types"
	"github.com/stretchr/testify/assert"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
)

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
