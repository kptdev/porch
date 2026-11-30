// Copyright 2022, 2024-2026 The kpt Authors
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

package porch

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/kptdev/porch/api/porch/key"
	porchapi "github.com/kptdev/porch/api/porch/v1alpha1"
	"github.com/kptdev/porch/internal/telemetry"
	cachetypes "github.com/kptdev/porch/pkg/cache/types"
	"github.com/kptdev/porch/pkg/repository"
	pctx "github.com/kptdev/porch/pkg/util/context"
	"go.opentelemetry.io/otel"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metainternalversion "k8s.io/apimachinery/pkg/apis/meta/internalversion"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	genericapirequest "k8s.io/apiserver/pkg/endpoints/request"
	"k8s.io/apiserver/pkg/registry/rest"
	"k8s.io/klog/v2"
)

var tracer = otel.Tracer("packagerevision")

type packageRevisions struct {
	packageCommon
	rest.TableConvertor
}

var _ rest.Storage = &packageRevisions{}
var _ rest.Lister = &packageRevisions{}
var _ rest.Getter = &packageRevisions{}
var _ rest.Scoper = &packageRevisions{}
var _ rest.Creater = &packageRevisions{}
var _ rest.Updater = &packageRevisions{}
var _ rest.GracefulDeleter = &packageRevisions{}
var _ rest.Watcher = &packageRevisions{}
var _ rest.SingularNameProvider = &packageRevisions{}

// GetSingularName implements the SingularNameProvider interface
func (r *packageRevisions) GetSingularName() string {
	return "packagerevision"
}

func (r *packageRevisions) New() runtime.Object {
	return &porchapi.PackageRevision{}
}

func (r *packageRevisions) Destroy() {}

func (r *packageRevisions) NewList() runtime.Object {
	return &porchapi.PackageRevisionList{}
}

func (r *packageRevisions) NamespaceScoped() bool {
	return true
}

// List selects resources in the storage which match to the selector. 'options' can be nil.
func (r *packageRevisions) List(ctx context.Context, options *metainternalversion.ListOptions) (runtime.Object, error) {
	op := telemetry.Operations.List
	ctx, span := tracer.Start(ctx, "[START]::packageRevisions::"+op.TitleCase)
	defer span.End()

	var err error
	defer measurePkgRevList(ctx)(&err)

	ctx = pctx.WithNewRequestID(ctx)

	klog.V(3).InfoS("[API] List operation started for PackageRevisions", pctx.LogMetadataFrom(ctx)...)

	ns, _ := genericapirequest.NamespaceFrom(ctx)

	result := &porchapi.PackageRevisionList{
		TypeMeta: metav1.TypeMeta{
			Kind:       "PackageRevisionList",
			APIVersion: porchapi.SchemeGroupVersion.Identifier(),
		},
	}

	filter, err := parsePackageRevisionFieldSelector(options, ns)
	if err != nil {
		return nil, WrapIfNotApiError(err)
	}

	if err = r.listPackageRevisions(ctx, *filter, func(ctx context.Context, p repository.PackageRevision) error {
		item, err := p.GetPackageRevision(ctx)
		if err != nil {
			// Skip package revisions that fail to fetch (stale cache, deleted, etc.)
			klog.Warningf("Failed to fetch package revision %s during list, skipping: %v", p.KubeObjectName(), err)
			return nil
		}
		result.Items = append(result.Items, *item)
		return nil
	}); err != nil {
		klog.Errorf("[API] List operation failed for PackageRevisions: %v", err)
		return nil, WrapIfNotApiError(err)
	}
	klog.V(3).InfoS("[API] List operation completed for PackageRevisions",
		pctx.LogMetadataFromWithExtras(ctx, "found", len(result.Items))...)

	return result, nil
}

// Get implements the Getter interface
func (r *packageRevisions) Get(ctx context.Context, pkgRevK8sName string, _ *metav1.GetOptions) (runtime.Object, error) {
	op := telemetry.Operations.Get
	ctx, span := tracer.Start(ctx, "[START]::packageRevisions::"+op.TitleCase)
	defer span.End()

	var (
		err        error
		apiPkgRev  *porchapi.PackageRevision
		repoPkgRev repository.PackageRevision
	)
	defer measurePkgRevGet(ctx, pkgRevK8sName, &apiPkgRev, &repoPkgRev)(&err)

	ctx = pctx.WithNewRequestIDAndPackageRevision(ctx, pkgRevK8sName)

	klog.V(3).InfoS("[API] Get operation started for PackageRevision", pctx.LogMetadataFrom(ctx)...)

	repoPkgRev, err = r.getRepoPkgRev(ctx, pkgRevK8sName)
	if err != nil {
		klog.Errorf("[API] Get operation failed for PackageRevision %s: %v", pkgRevK8sName, err)
		return nil, WrapIfNotApiError(err)
	}

	apiPkgRev, err = repoPkgRev.GetPackageRevision(ctx)
	if err != nil {
		return nil, WrapIfNotApiError(err)
	}

	klog.V(3).InfoS("[API] Get operation completed for PackageRevision", pctx.LogMetadataFrom(ctx)...)

	return apiPkgRev, nil
}

// Create implements the Creater interface.
func (r *packageRevisions) Create(ctx context.Context, runtimeObject runtime.Object, _ rest.ValidateObjectFunc,
	_ *metav1.CreateOptions) (runtime.Object, error) {
	op := telemetry.Operations.Create
	ctx, span := tracer.Start(ctx, "[START]::packageRevisions::"+op.TitleCase)
	defer span.End()

	newApiPkgRev, ok := runtimeObject.(*porchapi.PackageRevision)
	if !ok {
		var err error = apierrors.NewBadRequest(fmt.Sprintf("expected PackageRevision object, got %T", runtimeObject))
		measureServerAPIOperation(ctx, op, prTelemetryName, porchapi.PackageRevisionLifecycleDraft, "")(
			&err,
			func() porchapi.PackageRevisionLifecycle { return "" },
		)
		return nil, err
	}
	action := createAction(newApiPkgRev)

	var err error
	defer measurePkgRevCreate(ctx, &newApiPkgRev)(&err)

	ctx = pctx.WithNewRequestID(ctx)

	ns, namespaced := genericapirequest.NamespaceFrom(ctx)
	if !namespaced {
		err = apierrors.NewBadRequest("namespace must be specified")
		return nil, err
	}

	// TODO: Accept some form of client-provided name, for example using GenerateName
	// and figure out where we can store it (in Kptfile?). Porch can then append unique
	// suffix to the names while respecting client-provided value as well.
	if newApiPkgRev.Name != "" {
		klog.Warningf("Client provided metadata.name %q", newApiPkgRev.Name)
	}

	repositoryName := newApiPkgRev.Spec.RepositoryName
	if repositoryName == "" {
		err = apierrors.NewBadRequest("spec.repositoryName is required")
		return nil, err
	}

	pkgKeyStruct := key.FromFullPathname(key.RepositoryKey{Name: repositoryName}, newApiPkgRev.Spec.PackageName)

	prName := key.PackageRevisionKey{
		PkgKey:        pkgKeyStruct,
		WorkspaceName: newApiPkgRev.Spec.WorkspaceName,
	}.K8SName()
	ctx = pctx.WithPackageRevision(ctx, prName)

	repositoryObj, err := r.getRepositoryObj(ctx, types.NamespacedName{Name: repositoryName, Namespace: ns})
	if err != nil {
		return nil, err
	}

	if isV1Alpha2Repo(repositoryObj) {
		err = apierrors.NewResourceExpired(fmt.Sprintf("repository %q is managed by v1alpha2; use the v1alpha2 API", repositoryName))
		return nil, err
	}

	fieldErrors := r.createStrategy.Validate(ctx, runtimeObject)
	if len(fieldErrors) > 0 {
		err = apierrors.NewInvalid(porchapi.SchemeGroupVersion.WithKind("PackageRevision").GroupKind(), newApiPkgRev.Name, fieldErrors)
		return nil, err
	}

	klog.InfoS("[API] Operation started for PackageRevision",
		pctx.LogMetadataFromWithExtras(ctx, "action", action)...)

	var parentPackage repository.PackageRevision
	if newApiPkgRev.Spec.Parent != nil && newApiPkgRev.Spec.Parent.Name != "" {
		parentPackage, err = r.getRepoPkgRev(ctx, newApiPkgRev.Spec.Parent.Name)
		if err != nil {
			return nil, fmt.Errorf("cannot get parent package %q: %w", newApiPkgRev.Spec.Parent.Name, err)
		}
	}

	pkgMutexKey := uncreatedPackageMutexKey(newApiPkgRev)
	pkgMutex := getMutexForPackage(pkgMutexKey)

	locked := pkgMutex.TryLock()
	if !locked {
		err = creationConflictError(newApiPkgRev)
		return nil,
			apierrors.NewConflict(
				porchapi.Resource("packagerevisions"),
				"(new creation)",
				err)
	}
	defer pkgMutex.Unlock()

	createdRepoPkgRev, err := r.cad.CreatePackageRevision(ctx, repositoryObj, newApiPkgRev, parentPackage)
	if err != nil {
		return nil, WrapIfNotApiError(err)
	}

	createdApiPkgRev, err := createdRepoPkgRev.GetPackageRevision(ctx)
	if err != nil {
		return nil, WrapIfNotApiError(err)
	}
	newApiPkgRev = createdApiPkgRev

	klog.InfoS("[API] Operation completed for PackageRevision",
		pctx.LogMetadataFromWithExtras(ctx, "action", action)...)

	return createdApiPkgRev, nil
}

func createAction(pkgRev *porchapi.PackageRevision) string {
	// Nil checks
	if pkgRev == nil || pkgRev.Spec.Tasks == nil {
		return "Create"
	}
	// Check tasks for specific operation types
	var taskType []porchapi.TaskType
	for _, task := range pkgRev.Spec.Tasks {
		switch task.Type {
		case porchapi.TaskTypeInit:
			taskType = append(taskType, porchapi.TaskTypeInit)
		case porchapi.TaskTypeClone:
			taskType = append(taskType, porchapi.TaskTypeClone)
		case porchapi.TaskTypeUpgrade:
			taskType = append(taskType, porchapi.TaskTypeUpgrade)
		case porchapi.TaskTypeEdit:
			// Edit task with sourceRef indicates a copy operation
			if task.Edit != nil && task.Edit.Source != nil {
				taskType = append(taskType, porchapi.TaskTypeEdit)
			}
		}
	}
	// If multiple different task types found, return "Create"
	if len(taskType) > 1 {
		return "Create"
	}
	// If single task type found, return specific action
	if len(taskType) == 1 {
		switch taskType[0] {
		case porchapi.TaskTypeInit:
			return "Init"
		case porchapi.TaskTypeClone:
			return "Clone"
		case porchapi.TaskTypeUpgrade:
			return "Upgrade"
		case porchapi.TaskTypeEdit:
			return "Copy"
		}
	}
	return "Create"
}

// Update implements the Updater interface.

// Update finds a resource in the storage and updates it. Some implementations
// may allow updates creates the object - they should set the created boolean
// to true.
func (r *packageRevisions) Update(ctx context.Context, pkgRevK8sName string, objInfo rest.UpdatedObjectInfo, createValidation rest.ValidateObjectFunc,
	updateValidation rest.ValidateObjectUpdateFunc, forceAllowCreate bool, _ *metav1.UpdateOptions) (runtime.Object, bool, error) {
	op := telemetry.Operations.Update
	ctx, span := tracer.Start(ctx, "[START]::packageRevisions::"+op.TitleCase)
	defer span.End()

	var (
		err            error
		updatedPkgRev  *porchapi.PackageRevision
		lifecycleAfter = porchapi.PackageRevisionLifecycleDraft
	)
	defer measurePkgRevUpdate(ctx, pkgRevK8sName, objInfo, &updatedPkgRev, &lifecycleAfter)(&err)

	ctx = pctx.WithNewRequestIDAndPackageRevision(ctx, pkgRevK8sName)

	updatedPkgRev, ok, lifecycleAfter, err := r.updatePackageRevision(ctx, pkgRevK8sName, objInfo, createValidation, updateValidation, forceAllowCreate)
	if err != nil {
		klog.ErrorS(err, "[API] PackageRevision update operation failed", pctx.LogMetadataFrom(ctx)...)
	}
	return updatedPkgRev, ok, err
}

// Delete implements the GracefulDeleter interface.
// Delete finds a resource in the storage and deletes it.
// The delete attempt is validated by the deleteValidation first.
// If options are provided, the resource will attempt to honor them or return an invalid
// request error.
// Although it can return an arbitrary error value, IsNotFound(err) is true for the
// returned error value err when the specified resource is not found.
// Delete *may* return the object that was deleted, or a status object indicating additional
// information about deletion.
// It also returns a boolean which is set to true if the resource was instantly
// deleted or false if it will be deleted asynchronously.
func (r *packageRevisions) Delete(ctx context.Context, pkgRevK8sName string, deleteValidation rest.ValidateObjectFunc, _ *metav1.DeleteOptions) (runtime.Object, bool, error) {
	op := telemetry.Operations.Delete
	ctx, span := tracer.Start(ctx, "[START]::packageRevisions::"+op.TitleCase)
	defer span.End()

	var (
		err        error
		apiPkgRev  *porchapi.PackageRevision
		repoPkgRev repository.PackageRevision
	)
	defer measurePkgRevDelete(ctx, pkgRevK8sName, &apiPkgRev, &repoPkgRev)(
		&err)

	ctx = pctx.WithNewRequestIDAndPackageRevision(ctx, pkgRevK8sName)

	ns, namespaced := genericapirequest.NamespaceFrom(ctx)
	if !namespaced {
		err = apierrors.NewBadRequest("namespace must be specified")
		return nil, false, err
	}

	repoPkgRev, err = r.getRepoPkgRev(ctx, pkgRevK8sName)
	if err != nil {
		klog.Errorf("[API] Delete operation failed for PackageRevision %s: %v", pkgRevK8sName, err)
		return nil, false, err
	}

	apiPkgRev, err = repoPkgRev.GetPackageRevision(ctx)
	if err != nil {
		return nil, false, WrapIfNotApiError(err)
	}

	repositoryObj, err := r.validateDelete(ctx, deleteValidation, apiPkgRev, pkgRevK8sName, ns)
	if err != nil {
		return nil, false, err
	}

	klog.InfoS("[API] Delete operation started for PackageRevision", pctx.LogMetadataFrom(ctx)...)

	if err = r.checkIfUpstreamIsReferenced(ctx, apiPkgRev); err != nil {
		return nil, false, err
	}

	pkgMutexKey := getPackageMutexKey(ns, pkgRevK8sName)
	pkgMutex := getMutexForPackage(pkgMutexKey)

	locked := pkgMutex.TryLock()
	if !locked {
		err = fmt.Errorf(GenericConflictErrorMsg, "package revision", pkgMutexKey)
		return nil, false,
			apierrors.NewConflict(
				porchapi.Resource("packagerevisions"),
				pkgRevK8sName,
				err)
	}
	defer pkgMutex.Unlock()

	if err = r.cad.DeletePackageRevision(ctx, repositoryObj, repoPkgRev); err != nil {
		return nil, false, WrapIfNotApiError(err)
	}

	klog.InfoS("[API] Delete operation completed for PackageRevision", pctx.LogMetadataFrom(ctx)...)

	// TODO: Should we do an async delete?
	return apiPkgRev, true, nil
}

func uncreatedPackageMutexKey(newApiPkgRev *porchapi.PackageRevision) string {
	return fmt.Sprintf("%s-%s-%s-%s",
		newApiPkgRev.Namespace,
		newApiPkgRev.Spec.RepositoryName,
		newApiPkgRev.Spec.PackageName,
		newApiPkgRev.Spec.WorkspaceName,
	)
}

func creationConflictError(newApiPkgRev *porchapi.PackageRevision) error {
	return fmt.Errorf(
		fmt.Sprintf(
			ConflictErrorMsgBase,
			"to create package revision with details namespace=%q, repository=%q, package=%q,workspace=%q",
		),
		newApiPkgRev.Namespace,
		newApiPkgRev.Spec.RepositoryName,
		newApiPkgRev.Spec.PackageName,
		newApiPkgRev.Spec.WorkspaceName,
	)
}

// maxBlockersListed caps how many dependents a refused deletion lists.
const maxBlockersListed = 20

// checkIfUpstreamIsReferenced refuses deletion while dependents exist, and names them. Fails closed.
func (r *packageCommon) checkIfUpstreamIsReferenced(ctx context.Context, apiPkgRev *porchapi.PackageRevision) error {
	klog.V(3).InfoS("[API] Checking if upstream PackageRevision is referenced", pctx.LogMetadataFrom(ctx)...)
	ns, _ := genericapirequest.NamespaceFrom(ctx)
	// One extra, to detect truncation.
	refs, err := r.cad.FindAllUpstreamReferencesInRepositories(ctx, ns, apiPkgRev.Name, maxBlockersListed+1)
	if errors.Is(err, cachetypes.ErrUpstreamReferencesIncomplete) {
		klog.InfoS("[API] Upstream references of PackageRevision could not all be checked",
			pctx.LogMetadataFromWithExtras(ctx, blockerLogFields(refs)...)...)
		return apierrors.NewForbidden(porchapi.Resource("packagerevisions"), apiPkgRev.Name,
			errors.New(incompleteMessage(ns, refs)))
	}
	if err != nil {
		klog.ErrorS(err, "[API] Failed to check if upstream is referenced for PackageRevision", pctx.LogMetadataFrom(ctx)...)
		return apierrors.NewInternalError(fmt.Errorf("cannot verify upstream references (retry later): %w", err))
	}
	if len(refs) == 0 {
		klog.V(3).InfoS("[API] PackageRevision is not referenced as upstream", pctx.LogMetadataFrom(ctx)...)
		return nil
	}

	klog.InfoS("[API] PackageRevision is referenced as upstream",
		pctx.LogMetadataFromWithExtras(ctx, blockerLogFields(refs)...)...)
	return apierrors.NewForbidden(porchapi.Resource("packagerevisions"), apiPkgRev.Name,
		errors.New(blockedMessage(ns, refs)))
}

// maxBlockersLogged caps how many dependents are named in a log line. It is lower than
// maxBlockersListed because the full list is already returned to the client.
const maxBlockersLogged = 5

// blockerLogFields returns key/value pairs for logging: the dependents found (capped
// at maxBlockersLogged names) and, when names were left out, how many were omitted.
func blockerLogFields(refs []cachetypes.DownstreamReference) []any {
	shown := refs
	if len(shown) > maxBlockersLogged {
		shown = shown[:maxBlockersLogged]
	}
	names := make([]string, 0, len(shown))
	for _, ref := range shown {
		name := ref.Name
		if ref.Subpackage != "" {
			name += " (subpackage " + ref.Subpackage + ")"
		}
		names = append(names, name)
	}
	fields := []any{"referencedBy", len(refs), "blockers", names}
	if omitted := len(refs) - len(shown); omitted > 0 {
		fields = append(fields, "blockersOmitted", omitted)
	}
	return fields
}

// incompleteMessage refuses a deletion whose dependents could not all be checked.
func incompleteMessage(namespace string, refs []cachetypes.DownstreamReference) string {
	msg := "PackageRevision may be referenced by downstream packages: too many Kptfiles mention it to check them all"
	if len(refs) > 0 {
		msg += ". " + blockedMessage(namespace, refs)
	}
	return msg
}

// blockedMessage lists the dependents and the remedy.
func blockedMessage(namespace string, refs []cachetypes.DownstreamReference) string {
	truncated := len(refs) > maxBlockersListed
	if truncated {
		refs = refs[:maxBlockersListed]
	}
	viaSubpackage := false
	blockers := make([]string, 0, len(refs))
	for _, ref := range refs {
		blocker := namespace + "/" + ref.Name
		if ref.Subpackage != "" {
			viaSubpackage = true
			blocker += " (subpackage " + ref.Subpackage + ")"
		}
		blockers = append(blockers, blocker)
	}

	count := strconv.Itoa(len(blockers))
	list := strings.Join(blockers, ", ")
	if truncated {
		count = "more than " + count
		list += ", ..."
	}
	remedy := "To release it, delete the dependents"
	if viaSubpackage {
		remedy += ", or remove or upgrade the subpackage in a Draft dependent"
	}
	return fmt.Sprintf("PackageRevision referenced by %s downstream package(s): %s. %s, then retry", count, list, remedy)
}
