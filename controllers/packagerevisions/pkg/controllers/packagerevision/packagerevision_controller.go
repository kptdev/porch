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
	"time"

	"github.com/kptdev/porch/api/porch/key"
	porchv1alpha2 "github.com/kptdev/porch/api/porch/v1alpha2"
	configtypes "github.com/kptdev/porch/config/types"
	"github.com/kptdev/porch/controllers/functionconfigs"
	"github.com/kptdev/porch/controllers/sharding"
	"github.com/kptdev/porch/internal/telemetry"
	"github.com/kptdev/porch/pkg/prrstore"
	"github.com/kptdev/porch/pkg/repository"
	pkgerrors "github.com/pkg/errors"
	appsv1 "k8s.io/api/apps/v1"
	"k8s.io/apimachinery/pkg/runtime"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
)

//go:generate go run sigs.k8s.io/controller-tools/cmd/controller-gen@v0.22.0 rbac:headerFile=../../../../../scripts/boilerplate.yaml.txt,roleName=porch-controllers-packagerevisions,year=$YEAR_GEN webhook:headerFile=../../../../../scripts/boilerplate.yaml.txt,year=$YEAR_GEN paths="." output:rbac:artifacts:config=../../../config/rbac output:webhook:artifacts:config=../../../config/webhook

//+kubebuilder:webhookconfiguration:mutating=false,name=packagerevision-validating-webhook-configuration
//+kubebuilder:webhook:path=/validate-porch-kpt-dev-v1alpha2-packagerevision,mutating=false,failurePolicy=fail,groups=porch.kpt.dev,resources=packagerevisions,verbs=create;update;delete,versions=v1alpha2,name=packagerevision-validator.porch.kpt.dev,admissionReviewVersions=v1,sideEffects=None,serviceName=porch-controllers,serviceNamespace=porch-system,servicePort=9443,timeoutSeconds=30
//+kubebuilder:rbac:groups=porch.kpt.dev,resources=packagerevisions,verbs=get;list;watch;update;patch
//+kubebuilder:rbac:groups=porch.kpt.dev,resources=packagerevisions/status,verbs=get;update;patch
//+kubebuilder:rbac:groups=porch.kpt.dev,resources=packagerevisions/finalizers,verbs=update
//+kubebuilder:rbac:groups=config.porch.kpt.dev,resources=repositories,verbs=get
//+kubebuilder:rbac:groups=config.porch.kpt.dev,resources=functionconfigs,verbs=get;list;watch;patch
//+kubebuilder:rbac:groups=config.porch.kpt.dev,resources=functionconfigs/status,verbs=get;update;patch

const (
	reconcilerName = "packagerevisions"
)

// reconciledRetryInterval: requeue interval for transient failures (content cache, status writes, label backfills).
const reconciledRetryInterval = 100 * time.Millisecond

// PackageRevisionReconciler reconciles v1alpha2 PackageRevision CRDs, driving
// lifecycle transitions via the shared cache.
type PackageRevisionReconciler struct {
	client.Client
	Scheme                 *runtime.Scheme
	ContentAccess          repository.PackageContentAccess
	ExternalPackageFetcher repository.ExternalPackageFetcher
	FunctionConfigStore    *functionconfigs.FunctionConfigStore
	Renderer               renderer          // nil = skip rendering
	PRRStore               prrstore.PRRStore // required for v1alpha2; nil on init causes setup to fail

	Cfg  configtypes.PackageRevisionController
	GCfg configtypes.Global

	// Shard holds the package assignment (derived at startup from pod name and StatefulSet).
	Shard         *sharding.Sharding
	renderLimiter chan struct{} // bounds concurrent fn-runner calls
	apiReader     client.Reader // bypasses informer cache for direct etcd reads

	// resolveIdentity returns the controllers' own username; set in Init, overridable in tests.
	resolveIdentity func(context.Context) (string, error)
}

func (r *PackageRevisionReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	var pr porchv1alpha2.PackageRevision
	if err := r.Get(ctx, req.NamespacedName, &pr); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}

	// Only this shard acts on the PackageRevision.
	if !r.Shard.Disabled() {
		owned := r.Shard.Owns(pr.Namespace, pr.Spec.RepositoryName)
		telemetry.RecordShardReconcile(telemetry.ResourcePackageRevision, r.Shard.ShardID, owned)
		if !owned {
			log.FromContext(ctx).V(5).Info("skipping PackageRevision: not owned by this shard",
				"shardID", r.Shard.ShardID, "numShards", r.Shard.NumShards(),
				"repo", pr.Namespace+"/"+pr.Spec.RepositoryName)
			return ctrl.Result{}, nil
		}
	}

	if result, err := r.reconcileFinalizer(ctx, &pr); err != nil || result != nil {
		return resultOrDefault(result), err
	}

	desiredLifecycle := pr.Spec.Lifecycle
	if desiredLifecycle == "" {
		return ctrl.Result{}, nil
	}

	repoKey := key.RepositoryKey{
		Namespace: pr.Namespace,
		Name:      pr.Spec.RepositoryName,
	}

	// TODO: Errors from sub-reconciles are swallowed (returned as nil to controller-runtime),
	// so the work queue doesn't apply exponential backoff on persistent failures.
	// Consider returning errors to enable backoff, but note the side effects:
	// double logging, error metrics, and inconsistency with reconcileLifecycle.
	if result, err := r.reconcileSource(ctx, &pr, repoKey); err != nil || result != nil {
		return resultOrDefault(result), nil
	}

	if result, err := r.reconcilePackageMetadata(ctx, &pr, repoKey); err != nil || result != nil {
		return resultOrDefault(result), nil
	}

	if result, err := r.reconcileSubpackageOperation(ctx, &pr, repoKey); err != nil || result != nil {
		return resultOrDefault(result), nil
	}

	if result, err := r.reconcileRender(ctx, &pr, repoKey); err != nil || result != nil {
		return resultOrDefault(result), nil
	}

	// Re-read to pick up spec changes that occurred while render was in-flight.
	if err := r.Get(ctx, req.NamespacedName, &pr); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}

	return r.reconcileLifecycle(ctx, &pr, repoKey)
}

// reconcileFinalizer ensures the finalizer, ownerReference and self-healing labels,
// and handles deletion gating. Returns (nil, nil) when reconciliation should continue.
func (r *PackageRevisionReconciler) reconcileFinalizer(ctx context.Context, pr *porchv1alpha2.PackageRevision) (*ctrl.Result, error) {
	if !pr.DeletionTimestamp.IsZero() {
		return r.handleDeletion(ctx, pr)
	}
	return nil, r.ensureMetadata(ctx, pr)
}

func resultOrDefault(result *ctrl.Result) ctrl.Result {
	if result != nil {
		return *result
	}
	return ctrl.Result{}
}

func (r *PackageRevisionReconciler) Name() string { return reconcilerName }

func (r *PackageRevisionReconciler) SetupWithManager(mgr ctrl.Manager) error {
	log := ctrl.Log.WithName(r.Name())

	r.Client = mgr.GetClient()
	r.apiReader = mgr.GetAPIReader()

	if r.Cfg.MaxConcurrentRenders > 0 {
		r.renderLimiter = make(chan struct{}, r.Cfg.MaxConcurrentRenders)
	}

	if err := setupFieldIndexes(mgr.GetFieldIndexer()); err != nil {
		return pkgerrors.Wrapf(err, "failed to setup field indexes")
	}

	bld := ctrl.NewControllerManagedBy(mgr).
		For(&porchv1alpha2.PackageRevision{}).
		WithEventFilter(predicate.Or(
			predicate.GenerationChangedPredicate{},
			renderRequestChanged(),
		)).
		WithOptions(controller.Options{
			MaxConcurrentReconciles: r.Cfg.MaxConcurrentReconciles,
		})
	if r.Shard != nil && r.Shard.StatefulSet.Name != "" {
		// Own predicate: the controller's event filter applies to this watch too, and must not decide it.
		bld = bld.Watches(&appsv1.StatefulSet{}, r.Shard.CountChangeHandler(r.gainedRevisionRequests),
			builder.WithPredicates(sharding.StatefulSetPredicate(r.Shard.StatefulSet)))
	}
	err := bld.Named("packagerevision").Complete(r)

	if err == nil {
		log.V(1).Info("PackageRevision controller successfully registered")
	}
	return err
}
