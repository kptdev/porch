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

package telemetry

import (
	"context"
	neturl "net/url"
	"os"
	"strconv"
	"time"

	"github.com/kptdev/porch/api/porch"
	"github.com/kptdev/porch/api/porch/key"
	"github.com/kptdev/porch/api/porch/v1alpha1"
	"github.com/kptdev/porch/api/porch/v1alpha2"
	"github.com/kptdev/porch/config/types/datasize"
	porchcontext "github.com/kptdev/porch/pkg/util/context"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
	"golang.org/x/text/cases"
	"golang.org/x/text/language"
	genericapirequest "k8s.io/apiserver/pkg/endpoints/request"
	"k8s.io/klog/v2"
)

const meterName = "github.com/kptdev/porch"

const (
	ControllerUser = "packagerevision-controller"

	ResourcePackageRevision          = "PackageRevision"
	ResourcePackageRevisionApproval  = "PackageRevisionApproval"
	ResourcePackageRevisionResources = "PackageRevisionResources"
	ResourceExternalRepo             = "ExternalRepo"

	apiCallDurationStartingBucket = 0.001
	apiCallDurationBucketCount    = 16

	packageSizeStartingBucket = datasize.KiB
	packageSizeBucketCount    = 21 // doubling boundaries after the initial zero bucket

	// This environment variable, when set to a truthy value (1/true), causes API
	// operation measurement (API operation duration; in-flight API operations) to record
	// additional high-cardinality attributes: namespace, repository, package, workspace_name,
	// lifecycle_after, desired_lifecycle. It is OFF by default because those labels add
	// one time series per operation per package revision. This scales significantly with
	// the number of revisions and operations, uses additional RAM, and, on OTel SDKs with
	// a cardinality limit, silently collapses excess records into an overflow bucket with
	// no attributes. Enable only for targeted debugging on small repositories.
	apiOpsDetailedEnv = "PORCH_API_OPERATIONS_DETAILED"

	// packageSizeDetailedEnv, when set to a truthy value (1/true), makes the
	// per-package-revision gauge carry high-cardinality attributes (repository,
	// package, workspace_name). It is OFF by default because those labels add
	// one time series per package revision, which scales linearly with the
	// number of revisions and, on OTel SDKs with a cardinality limit, silently
	// collapses excess revisions into an overflow bucket. Enable only for
	// targeted debugging on small repositories.
	packageSizeDetailedEnv = "PORCH_METRICS_PACKAGE_SIZE_DETAILED"
)

var (
	APIVersionV1Alpha1 = v1alpha1.SchemeGroupVersion.Version
	APIVersionV1Alpha2 = v1alpha2.SchemeGroupVersion.Version

	porchApiOpDurationSeconds metric.Float64Histogram
	porchInFlightApiOps       metric.Int64UpDownCounter
	requestsTotal             metric.Float64Counter
	prResourceSizeHistogram   metric.Int64Histogram
	prResourceSizeGauge       metric.Int64Gauge

	// apiOpsDetailed is read once at InitMetrics time from
	// PORCH_API_OPERATIONS_DETAILED and controls whether the
	// porchApiOpDurationSeconds and porchInFlightApiOps instruments
	// record high-cardinality attributes. See apiOpsDetailedEnv.
	apiOpsDetailed       bool
	shardReconcilesTotal metric.Int64Counter

	// packageSizeDetailed is read once at InitMetrics time from
	// PORCH_METRICS_PACKAGE_SIZE_DETAILED and controls whether the per-revision
	// gauge records high-cardinality attributes. See packageSizeDetailedEnv.
	packageSizeDetailed bool
)

func InitMetrics() (err error) {
	m := otel.Meter(meterName)

	apiOpsDetailed = parseBoolEnv(os.Getenv(apiOpsDetailedEnv))
	if apiOpsDetailed {
		klog.Warningf(
			"%s is enabled: porch_api_call_duration_seconds_bucket, porch_api_call_duration_seconds_count, "+
				"porch_api_call_duration_seconds_sum, and porch_in_flight_api_operations will carry additional "+
				"per-package-revision labels (namespace, repository, package, workspace_name, lifecycle_after, "+
				"desired_lifecycle). This adds one time series per revision and can produce very high metric "+
				"cardinality on large repositories.", apiOpsDetailedEnv)
	}
	packageSizeDetailed = parseBoolEnv(os.Getenv(packageSizeDetailedEnv))
	if packageSizeDetailed {
		klog.Warningf(
			"%s is enabled: porch_package_size_bytes_total will carry per-package-revision labels "+
				"(repository, package, workspace_name). This adds one time series per revision and can "+
				"produce very high metric cardinality on large repositories.", packageSizeDetailedEnv)
	}

	porchApiOpDurationSeconds, err = m.Float64Histogram(
		"porch_api_call_duration_seconds",
		metric.WithDescription("Duration of Porch API operations in seconds."),
		metric.WithUnit("s"),
		metric.WithExplicitBucketBoundaries(doublingBucketBoundaries(apiCallDurationStartingBucket, apiCallDurationBucketCount)...),
	)
	if err != nil {
		klog.Errorf("failed to create porch_api_call_duration_seconds: %v", err)
		return
	}

	porchInFlightApiOps, err = m.Int64UpDownCounter(
		"porch_in_flight_api_operations",
		metric.WithDescription("Number of in-flight (currently in progress) Porch API operations"),
	)
	if err != nil {
		klog.Errorf("failed to create porch_in_flight_api_operations: %v", err)
		return
	}

	requestsTotal, err = m.Float64Counter(
		"porch_api_requests_by_user",
		metric.WithDescription("Total number of requests tracked by BurstCounter, broken down by resource, operation, and user."),
	)
	if err != nil {
		klog.Errorf("failed to create porch_api_requests_by_user: %v", err)
		return
	}

	prResourceSizeHistogram, err = m.Int64Histogram(
		"porch_package_size_bytes",
		metric.WithUnit("By"),
		metric.WithDescription("Distribution of package revision resource sizes, in bytes, aggregated per namespace"),
		metric.WithExplicitBucketBoundaries(packageSizeBucketBoundaries()...),
	)
	if err != nil {
		klog.Errorf("failed to create porch_package_size_bytes histogram: %v", err)
		return
	}

	prResourceSizeGauge, err = m.Int64Gauge(
		"porch_package_size_bytes_total",
		metric.WithUnit("By"),
		metric.WithDescription("Current total resource size, in bytes, of package revisions. Aggregated per namespace and repository by default; set "+packageSizeDetailedEnv+"=true to break down per package revision."),
	)
	if err != nil {
		klog.Errorf("failed to create porch_package_size_bytes gauge: %v", err)
		return
	}

	shardReconcilesTotal, err = m.Int64Counter(
		"porch_controller_shard_reconciles_total",
		metric.WithDescription("Count of controller reconciles broken down by shard and whether this shard owns the repository (action=owned|skipped)."),
	)
	if err != nil {
		klog.Errorf("failed to create porch_controller_shard_reconciles_total: %v", err)
		return
	}

	return nil
}

// RecordShardReconcile records a reconcile decision for sharding observability.
// action is "owned" when this shard handled the object, "skipped" when another
// shard owns it. shardID is this instance's shard index.
func RecordShardReconcile(resource string, shardID int, owned bool) {
	if shardReconcilesTotal == nil {
		return
	}
	action := "skipped"
	if owned {
		action = "owned"
	}
	shardReconcilesTotal.Add(context.Background(), 1,
		metric.WithAttributes(
			attribute.String("resource", resource),
			attribute.Int("shard_id", shardID),
			attribute.String("action", action),
		),
	)
}

// Porch server and function runner metric recording functions
func RecordAPIOperationDuration(ctx context.Context, resource, verb, porchOperation, apiVersion string, duration time.Duration, err error, lifecycleAfter porch.PackageRevisionLifecycle, prKey *key.PackageRevisionKey) {
	if porchApiOpDurationSeconds == nil {
		klog.Warning("porchApiOpDurationSeconds is nil - was InitMetrics() called?")
		return
	}

	seconds := duration.Seconds()

	attrSlice := []attribute.KeyValue{
		attribute.String("resource", resource),
		attribute.String("verb", verb),
		attribute.String("operation", porchOperation),
		attribute.String("operation_outcome", string(perfStatusLabel(err))),
		attribute.String("api_version", apiVersion),
	}

	if apiOpsDetailed {
		attrSlice = append(attrSlice, attribute.String("lifecycle_after", string(lifecycleAfter)))
		attrSlice = append(attrSlice, attributesFromPrKey(ctx, prKey).ToSlice()...)
	}

	attributes := attribute.NewSet(attrSlice...)

	if klog.V(3).Enabled() {
		klog.Infof(
			"Recording %f seconds duration for Porch API operation with attributes %v",
			seconds, attributes.MarshalLog())
	}

	porchApiOpDurationSeconds.Record(ctx, seconds,
		metric.WithAttributeSet(attributes),
	)
}

func TrackInFlightOperation(ctx context.Context, resource, verb, porchOperation, apiVersion string, desiredLifecycle porch.PackageRevisionLifecycle, prKey *key.PackageRevisionKey) func() {
	if porchInFlightApiOps == nil {
		klog.Warning("porchInFlightApiOps is nil - was InitMetrics() called?")
		return func() {}
	}

	attrSlice := []attribute.KeyValue{
		attribute.String("resource", resource),
		attribute.String("verb", verb),
		attribute.String("operation", porchOperation),
		attribute.String("api_version", apiVersion),
	}

	if apiOpsDetailed {
		attrSlice = append(attrSlice, attribute.String("desired_lifecycle", string(desiredLifecycle)))
		attrSlice = append(attrSlice, (attributesFromPrKey(ctx, prKey).ToSlice())...)
	}

	attributes := attribute.NewSet(attrSlice...)

	if klog.V(3).Enabled() {
		klog.Infof(
			"Tracking START of in-flight Porch API operation with attributes %v",
			attributes.MarshalLog())
	}
	porchInFlightApiOps.Add(ctx, 1,
		metric.WithAttributeSet(attributes),
	)

	return func() {
		if klog.V(3).Enabled() {
			klog.Infof(
				"Tracking END of in-flight Porch API operation with attributes %v",
				attributes.MarshalLog())
		}
		porchInFlightApiOps.Add(ctx, -1,
			metric.WithAttributeSet(attributes),
		)
	}
}

// operationFinishFunc completes the recording of an operation. Defer it immediately after
// starting the operation. It reads the final error through errPtr (so callers can
// record the error assigned later in the function) and resolves the post-operation
// lifecycle through lifecycleAfter. Pass a nil lifecycleAfter to reuse the desired
// lifecycle supplied when the operation started.
type operationFinishFunc func(errPtr *error, lifecycleAfter func() porch.PackageRevisionLifecycle)

// MeasureAPIOperation starts timing and in-flight tracking for a single Porch API
// operation and returns a finish function to defer, allowing tracking of an error variable
// and a closure function to determine the final lifecycle of an affected package revision
// (where applicable). This is collapsed into one call in the API operation code:
//
//	defer telemetry.MeasureAPIOperation(ctx, op, resource, apiVersion, desiredLifecycle, &key)(&err, nil)
//
// The op supplies both the verb (op.AllCaps) and, combined with resource, the
// porch operation name (op.TitleCase + resource). Pass a non-nil lifecycleAfter
// closure when the recorded lifecycle differs from the desired one or must be
// computed from the final error.
func MeasureAPIOperation(ctx context.Context, op OperationVerbs, resource, apiVersion string, desiredLifecycle porch.PackageRevisionLifecycle, prKey *key.PackageRevisionKey) operationFinishFunc {
	verb := op.AllCaps
	porchOperation := op.TitleCase + resource

	start := time.Now()
	stopInFlightTracking := TrackInFlightOperation(ctx, resource, verb, porchOperation, apiVersion, desiredLifecycle, prKey)

	return func(errPtr *error, lifecycleAfter func() porch.PackageRevisionLifecycle) {
		stopInFlightTracking()

		var err error
		if errPtr != nil {
			err = *errPtr
		}
		lifecycle := desiredLifecycle
		if lifecycleAfter != nil {
			lifecycle = lifecycleAfter()
		}
		RecordAPIOperationDuration(ctx, resource, verb, porchOperation, apiVersion, time.Since(start), err, lifecycle, prKey)
	}
}

func RecordServerRequestCount(ctx context.Context, resource, op string) {
	recordRequestCount(ctx, resource, op, APIVersionV1Alpha1, porchcontext.GetK8sUserName(ctx))
}

func RecordControllerRequestCount(ctx context.Context, resource, op string) {
	recordRequestCount(ctx, resource, op, APIVersionV1Alpha2, ControllerUser)
}

func recordRequestCount(ctx context.Context, resource, op, apiVersion, user string) {
	if requestsTotal == nil {
		klog.Warning("requestsTotal is nil - was InitMetrics() called?")
		return
	}
	requestsTotal.Add(ctx, 1,
		metric.WithAttributes(
			attribute.String("resource", resource),
			attribute.String("op", op),
			attribute.String("user", user),
			attribute.String("api_version", apiVersion),
		),
	)
}

// External git operations are shared infrastructure and are not tagged with api_version.
func RecordExternalRepoOperation(ctx context.Context, op string, start time.Time) {
	recordExternalRepoDuration(ctx, op, time.Since(start).Seconds())
	RecordExternalRepoRequestCount(ctx, op)
}

func recordExternalRepoDuration(ctx context.Context, op string, durationSeconds float64) {
	if porchApiOpDurationSeconds == nil {
		klog.Warning("porchApiOpDurationSeconds is nil - was InitMetrics() called?")
		return
	}
	porchApiOpDurationSeconds.Record(ctx, durationSeconds,
		metric.WithAttributes(
			attribute.String("resource", ResourceExternalRepo),
			attribute.String("verb", op),
		),
	)
}

func RecordExternalRepoRequestCount(ctx context.Context, op string) {
	if requestsTotal == nil {
		klog.Warning("requestsTotal is nil - was InitMetrics() called?")
		return
	}
	requestsTotal.Add(ctx, 1,
		metric.WithAttributes(
			attribute.String("resource", ResourceExternalRepo),
			attribute.String("op", op),
			attribute.String("user", porchcontext.GetK8sUserName(ctx)),
		),
	)
}

// RecordPackageRevisionResourcesSize records the resource size of a single
// package revision.
//
// To keep metric cardinality bounded, the labels are deliberately limited:
//   - The histogram (porch_package_size_bytes) is aggregated per namespace only,
//     so it stays a meaningful distribution with at most one series set per
//     namespace, regardless of the number of package revisions.
//   - The gauge (porch_package_size_bytes_total) is aggregated per namespace and
//     repository by default. Only when PORCH_METRICS_PACKAGE_SIZE_DETAILED is
//     enabled does it additionally carry the high-cardinality package and
//     workspace_name labels, producing one series per package revision.
func RecordPackageRevisionResourcesSize(ctx context.Context, prKey key.PackageRevisionKey, resourcesSize int64) {
	namespace := prKey.RKey().Namespace
	repositoryName := prKey.RKey().Name

	if prResourceSizeHistogram == nil {
		klog.Warning("prResourceSizeHistogram is nil - was InitMetrics() called?")
		return
	}

	// Histogram: distribution of sizes, aggregated per namespace only.
	histAttrs := attribute.NewSet(
		attribute.String("namespace", namespace),
	)

	if klog.V(3).Enabled() {
		klog.Infof(
			"Recording package resources size %dB for repository %q/%q (detailed=%t)",
			resourcesSize, namespace, repositoryName, packageSizeDetailed)
	}

	prResourceSizeHistogram.Record(ctx, resourcesSize, metric.WithAttributeSet(histAttrs))

	// The per-revision gauge is only emitted in detailed mode. A gauge records a
	// last-write-wins value per attribute set, which is only meaningful when the
	// attribute set uniquely identifies a single package revision. Aggregating it
	// to namespace+repository would make concurrent revisions overwrite each
	// other's value (not a sum), so in the default low-cardinality mode we rely
	// on the per-namespace histogram (which exposes _sum and _count) instead and
	// skip the gauge entirely.
	if !packageSizeDetailed {
		return
	}

	if prResourceSizeGauge == nil {
		klog.Warning("prResourceSizeGauge is nil - was InitMetrics() called?")
		return
	}

	gaugeAttrs := *attributesFromPrKey(ctx, &prKey)

	prResourceSizeGauge.Record(ctx, resourcesSize, metric.WithAttributeSet(gaugeAttrs))
}

// parseBoolEnv parses a boolean-ish environment variable value. Empty or
// unparseable values are treated as false.
func parseBoolEnv(v string) bool {
	// strconv.ParseBool returns an error (and false) for "" and any
	// unparseable value, which is exactly the fallback we want.
	b, _ := strconv.ParseBool(v)
	return b
}

func doublingBucketBoundaries(start float64, count int) []float64 {
	buckets := make([]float64, count)
	v := start
	for i := range buckets {
		buckets[i] = v
		v *= 2
	}
	return buckets
}

func packageSizeBucketBoundaries() []float64 {
	doubled := doublingBucketBoundaries(float64(packageSizeStartingBucket), packageSizeBucketCount)
	buckets := make([]float64, 1+len(doubled))
	buckets[0] = 0
	copy(buckets[1:], doubled)
	return buckets
}

func perfStatusLabel(err error) OperationOutcomeValue {
	if err != nil {
		return OperationOutcomes.Error
	}
	return OperationOutcomes.Success
}

func ParsePkgRevK8sName2Key(k8sNamespace, k8sName string) key.PackageRevisionKey {
	url, err := neturl.Parse(k8sName)
	if err != nil {
		return key.PackageRevisionKey{}
	}
	resourceName := url.Path
	key, _ := key.PkgRevK8sName2Key(k8sNamespace, resourceName)
	return key
}

func attributesFromPrKey(ctx context.Context, prKey *key.PackageRevisionKey) *attribute.Set {
	if prKey == nil {
		namespace, _ := genericapirequest.NamespaceFrom(ctx)
		namespaceOnly := attribute.NewSet(
			attribute.String("namespace", namespace))
		return &namespaceOnly
	}
	prPath := func() string {
		if prKey.PKey().Path != "" {
			return prKey.PKey().Path + "/"
		}
		return ""
	}()
	attributes := attribute.NewSet(
		attribute.String("namespace", prKey.RKey().Namespace),
		attribute.String("repository", prKey.RKey().Name),
		attribute.String("package", prPath+prKey.PKey().Package),
		attribute.String("workspace_name", prKey.WorkspaceName),
	)
	return &attributes
}

type OperationOutcomeValue string

var OperationOutcomes = struct {
	Success, Error OperationOutcomeValue
}{
	Success: "success",
	Error:   "error",
}

type OperationVerbs struct {
	AllCaps, TitleCase string
}

func ParseOperation(baseString string) OperationVerbs {
	return OperationVerbs{
		AllCaps:   cases.Upper(language.English).String(baseString),
		TitleCase: cases.Title(language.English).String(baseString),
	}
}

var Operations = struct {
	List, Get, Create, Update, Delete OperationVerbs
}{
	List:   ParseOperation("list"),
	Get:    ParseOperation("get"),
	Create: ParseOperation("create"),
	Update: ParseOperation("update"),
	Delete: ParseOperation("delete"),
}
