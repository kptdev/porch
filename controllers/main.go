// Copyright 2022-2026 The kpt Authors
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

package main

//go:generate go run sigs.k8s.io/controller-tools/cmd/controller-gen@v0.22.0 rbac:headerFile=../scripts/boilerplate.yaml.txt,roleName=porch-controllers,year=$YEAR_GEN webhook paths="."

import (
	"context"
	"flag"
	"fmt"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	"slices"

	"github.com/kptdev/porch/controllers/functionconfigs"
	"github.com/kptdev/porch/controllers/sharding"

	// Import all Kubernetes client auth plugins (e.g. Azure, GCP, OIDC, etc.)
	// to ensure that exec-entrypoint and run can make use of them.
	"go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp"
	"go.opentelemetry.io/otel"

	"github.com/spf13/pflag"
	"k8s.io/apimachinery/pkg/types"
	_ "k8s.io/client-go/plugin/pkg/client/auth"
	"k8s.io/client-go/tools/leaderelection/resourcelock"
	"k8s.io/klog/v2"
	"k8s.io/klog/v2/textlogger"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/webhook"

	"github.com/kptdev/kpt/api/runneroptions"
	"github.com/kptdev/porch/config/loader"
	configtypes "github.com/kptdev/porch/config/types"
	"github.com/kptdev/porch/controllers/packagerevisions/pkg/controllers/packagerevision"
	"github.com/kptdev/porch/controllers/packagevariants/pkg/controllers/packagevariant"
	"github.com/kptdev/porch/controllers/packagevariantsets/pkg/controllers/packagevariantset"
	"github.com/kptdev/porch/controllers/repositories/pkg/controllers/repository"
	"github.com/kptdev/porch/pkg/content"
	"github.com/kptdev/porch/pkg/controllerrestmapper"
	"k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/healthz"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	porchapi "github.com/kptdev/porch/api/porch/v1alpha1"
	porchv1alpha2 "github.com/kptdev/porch/api/porch/v1alpha2"
	configapi "github.com/kptdev/porch/api/porchconfig/v1alpha1"
	"github.com/kptdev/porch/internal/telemetry"
	//+kubebuilder:scaffold:imports
)

const errInitScheme = "error initializing scheme: %w"

var (

	// repoReconciler and prReconciler are declared separately so main can
	// inject the shared cache: prReconciler.Cache = repoReconciler.Cache.
	// Repo must be set up first because it creates the cache.
	repoReconciler = &repository.RepositoryReconciler{}
	prReconciler   = &packagerevision.PackageRevisionReconciler{}

	reconcilers = buildReconcilerMap(
		repoReconciler,
		prReconciler,
		&packagevariant.PackageVariantReconciler{},
		&packagevariantset.PackageVariantSetReconciler{},
	)

	certDir       string
	cfgPath       string
	controllerCfg configtypes.Controllers
	globalCfg     configtypes.Global
)

// Reconciler is the interface implemented by (our) reconcilers, which includes some configuration and initialization.
type Reconciler interface {
	reconcile.Reconciler

	// Name returns the reconciler's unique name (used as map key, flag prefix, logger name).
	Name() string

	// SetupWithManager registers the reconciler to run under the specified manager
	SetupWithManager(ctrl.Manager) error
}

// Initializer is an optional interface for reconcilers that need to wire
// runtime dependencies (caches, credential resolvers, etc.) after the
// manager is created but before SetupWithManager.
type Initializer interface {
	Init(ctrl.Manager) error
}

// We include our lease / events permissions in the main RBAC role

//+kubebuilder:rbac:groups=coordination.k8s.io,resources=leases,verbs=get;list;watch;create;update;patch;delete
//+kubebuilder:rbac:groups="",resources=events,verbs=create;patch
//+kubebuilder:rbac:groups=apps,resources=statefulsets,verbs=get;list;watch  // Needed to watch the shard count

func main() {
	if err := run(context.Background()); err != nil {
		fmt.Fprintf(os.Stderr, "%v\n", err)
		os.Exit(1)
	}
}

func run(ctx context.Context) error {
	enabledReconcilersString, err := parseFlags(os.Args[1:])
	if err != nil {
		return err
	}
	if err := telemetry.ApplyEnv(globalCfg.Telemetry); err != nil {
		return err
	}

	scheme, err := initScheme()
	if err != nil {
		return err
	}

	otel.SetLogger(klog.NewKlogr())
	otelResources, err := telemetry.SetupOpenTelemetry(ctx)
	if err != nil {
		return fmt.Errorf("error setting up OpenTelemetry: %w", err)
	}
	defer func() {
		if shutdownErr := otelResources.ShutdownWithTimeout(10 * time.Second); shutdownErr != nil {
			klog.Warningf("failed to gracefully shutdown OpenTelemetry: %v", shutdownErr)
		}
	}()

	mgr, err := newManager(scheme)
	if err != nil {
		return err
	}

	if err := enableReconcilers(ctx, mgr, enabledReconcilersString); err != nil {
		return err
	}

	//+kubebuilder:scaffold:builder
	if err := mgr.AddHealthzCheck("healthz", healthz.Ping); err != nil {
		return fmt.Errorf("error adding health check: %w", err)
	}
	if err := mgr.AddReadyzCheck("readyz", healthz.Ping); err != nil {
		return fmt.Errorf("error adding ready check: %w", err)
	}

	klog.Infof("starting manager")
	if err := mgr.Start(ctrl.SetupSignalHandler()); err != nil {
		return fmt.Errorf("error running manager: %w", err)
	}
	return nil
}

// --- Flag parsing ---

func parseFlags(args []string) (string, error) {
	fs := pflag.NewFlagSet("porch-controllers", pflag.ContinueOnError)
	klogFlags := flag.NewFlagSet("klog", flag.ContinueOnError)
	klog.InitFlags(klogFlags)
	fs.AddGoFlagSet(klogFlags)
	fs.AddGoFlagSet(flag.CommandLine)

	var cfg configtypes.Controllers
	var global configtypes.Global
	if err := loader.Bind(fs, &cfg); err != nil {
		return "", err
	}
	if err := loader.Bind(fs, &global); err != nil {
		return "", err
	}
	fs.StringVar(&cfgPath, "config", "", "Path to the porch configuration file.")
	if err := fs.Parse(args); err != nil {
		return "", err
	}
	doc, err := loader.ReadFile(cfgPath)
	if err != nil {
		return "", err
	}
	if err := loader.OverlaySection(fs, &cfg, doc, "controllers"); err != nil {
		return "", err
	}
	if err := loader.OverlaySection(fs, &global, doc, "global"); err != nil {
		return "", err
	}

	controllerCfg = cfg
	globalCfg = global
	certDir = cfg.CertDir
	repoReconciler.Cfg = cfg.Repository
	prReconciler.Cfg = cfg.PackageRevision
	prReconciler.GCfg = global
	return cfg.Reconcilers, nil
}

// --- Scheme ---

func initScheme() (*runtime.Scheme, error) {
	scheme := runtime.NewScheme()
	for _, addToScheme := range []func(*runtime.Scheme) error{
		clientgoscheme.AddToScheme,
		porchapi.AddToScheme,
		porchv1alpha2.AddToScheme,
		configapi.AddToScheme,
	} {
		if err := addToScheme(scheme); err != nil {
			return nil, fmt.Errorf(errInitScheme, err)
		}
	}
	return scheme, nil
}

// --- Manager ---

func newManager(scheme *runtime.Scheme) (ctrl.Manager, error) {
	config := textlogger.NewConfig(
		textlogger.Verbosity(controllerCfg.LogVerbosity),
		textlogger.Output(os.Stdout),
	)
	ctrl.SetLogger(textlogger.NewLogger(config))

	cfg := ctrl.GetConfigOrDie()
	cfg.WrapTransport = func(rt http.RoundTripper) http.RoundTripper {
		klog.Infof("Wrapping client-go transport with OpenTelemetry")
		return otelhttp.NewTransport(rt)
	}

	mgr, err := ctrl.NewManager(cfg, ctrl.Options{
		Scheme: scheme,
		// Disable controller-runtime's default :8080 /metrics listener. Port 8080 is reserved for
		// optional pprof (PORCH_PPROF_PORT); controller-runtime metrics are exposed on :9464 via OpenTelemetry.
		Metrics: metricsserver.Options{
			BindAddress: "0",
		},
		WebhookServer: webhook.NewServer(webhook.Options{
			Port:    9443,
			CertDir: certDir,
		}),
		HealthProbeBindAddress:     ":8081",
		LeaderElection:             false,
		LeaderElectionID:           "porch-operators.config.porch.kpt.dev",
		LeaderElectionResourceLock: resourcelock.LeasesResourceLock,
		MapperProvider:             controllerrestmapper.New,
		Client: client.Options{
			Cache: &client.CacheOptions{
				DisableFor: []client.Object{
					&porchapi.PackageRevisionResources{}},
			},
		},
	})
	if err != nil {
		return nil, fmt.Errorf("error creating manager: %w", err)
	}
	return mgr, nil
}

// --- Reconciler setup ---

func enableReconcilers(ctx context.Context, mgr ctrl.Manager, enabledReconcilersString string) error {
	enabled := strings.Split(enabledReconcilersString, ",")
	var started []string

	// Initialize sharding from the StatefulSet, if the controllers run as one.
	shard, err := initializeSharding(mgr)
	if err != nil {
		return err
	}

	// Assign shared Sharding to both reconcilers (always, regardless of watcher setup).
	repoReconciler.Shard = shard
	prReconciler.Shard = shard

	// Set up repo controller first — it creates the shared cache.
	started, err = setupReconciler(mgr, enabled, repoReconciler, started)
	if err != nil {
		return err
	}

	// Wire shared cache into PR controller before setup.
	if reconcilerIsEnabled(enabled, prReconciler.Name()) {
		if repoReconciler.Cache == nil {
			return fmt.Errorf("%s reconciler requires %s reconciler (shared cache)", prReconciler.Name(), repoReconciler.Name())
		}
		// A shard reads clone and upgrade upstreams from repositories another shard owns.
		prReconciler.ContentAccess = content.NewAccessor(repoReconciler.Cache, repoReconciler.PRRStore,
			content.WithUnownedReads(mgr.GetClient(), shard.Owns))
		prReconciler.PRRStore = repoReconciler.PRRStore

		// The PR controller is a v1alpha2/DB-cache feature; it has no meaning
		// without a PRRStore. Fail fast so downstream code can treat PRRStore as
		// always present rather than nil-guarding every use.
		if prReconciler.PRRStore == nil {
			return fmt.Errorf("%s reconciler requires a PRRStore; v1alpha2 support requires the database cache", prReconciler.Name())
		}

		functionConfigStore, err := setupFunctionConfigReconciler(mgr)
		if err != nil {
			return err
		}
		prReconciler.FunctionConfigStore = functionConfigStore
	}
	started, err = setupReconciler(mgr, enabled, prReconciler, started)
	if err != nil {
		return err
	}

	// Set up remaining controllers (no ordering dependency).
	for _, reconciler := range reconcilers {
		if reconciler.Name() == repoReconciler.Name() || reconciler.Name() == prReconciler.Name() {
			continue
		}
		started, err = setupReconciler(mgr, enabled, reconciler, started)
		if err != nil {
			return err
		}
	}

	if len(started) == 0 {
		klog.Warningf("no reconcilers are enabled; did you forget to pass the --reconcilers flag?")
	} else {
		klog.Infof("enabled reconcilers: %v", strings.Join(started, ","))
	}
	return nil
}

// initializeSharding derives shard identity from pod name and StatefulSet, and records
// the StatefulSet the controllers watch for count changes. Returns a configured Sharding (sharding may be
// disabled if pod is a Deployment or StatefulSet discovery fails).
func initializeSharding(mgr ctrl.Manager) (*sharding.Sharding, error) {
	// Derive shard identity from pod name and StatefulSet count.
	// Count is discovered from StatefulSet spec.replicas: sharding is off unless replicas > 1.
	podName := sharding.PodNameFromEnv()
	shardID, err := sharding.ResolveShardID(podName)
	if err != nil {
		return nil, fmt.Errorf("resolving shard id: %w", err)
	}

	// Create shared Sharding for both reconcilers. Prime from StatefulSet first.
	shard := sharding.NewSharding(shardID, 1)

	// Try to discover StatefulSet name. On Deployment pods this fails (no numeric ordinal),
	// which is fine — sharding will be disabled anyway.
	stsName, err := controllerStatefulSetName()
	if err != nil {
		// Not a StatefulSet pod; sharding disabled.
		klog.V(3).Infof("not a StatefulSet pod, sharding disabled: %v", err)
		return shard, nil
	}

	// StatefulSet pod detected — discover its namespace.
	ns, err := controllerNamespace()
	if err != nil {
		// Namespace discovery failed — likely not in-cluster or misconfigured.
		// Sharding is off.
		klog.Warningf("namespace discovery failed, sharding disabled: %v", err)
		return shard, nil
	}

	// Namespace discovered — read the initial shard count.
	membership := sharding.NewMembershipProvider(mgr.GetClient(), ns, stsName, shard)
	if err := membership.Prime(context.Background(), mgr.GetAPIReader()); err != nil {
		// Failed to read StatefulSet (either not found, forbidden, or other error).
		// Sharding disabled. Continue without watching the StatefulSet.
		// The controller will still work; it just won't be sharded.
		klog.Warningf("StatefulSet %s/%s read failed, sharding disabled: %v", ns, stsName, err)
		return shard, nil
	}

	// The controllers watch this StatefulSet for count changes, also from 1 replica so a later scale-up shards.
	shard.StatefulSet = types.NamespacedName{Namespace: ns, Name: stsName}
	if !shard.Disabled() {
		klog.Infof("sharding enabled: shard %d of %d (pod %q)", shard.ShardID, shard.NumShards(), podName)
	}

	return shard, nil
}

func setupReconciler(mgr ctrl.Manager, enabled []string, r Reconciler, started []string) ([]string, error) {
	if !reconcilerIsEnabled(enabled, r.Name()) {
		return started, nil
	}
	name := r.Name()
	if init, ok := r.(Initializer); ok {
		if err := init.Init(mgr); err != nil {
			return started, fmt.Errorf("error initializing %s reconciler: %w", name, err)
		}
	}
	ctrl.Log.WithName(name).Info("setting up controller")
	if err := r.SetupWithManager(mgr); err != nil {
		return started, fmt.Errorf("error creating %s reconciler: %w", name, err)
	}
	return append(started, name), nil
}

func setupFunctionConfigReconciler(mgr ctrl.Manager) (*functionconfigs.FunctionConfigStore, error) {
	prefix := globalCfg.DefaultImagePrefix
	if prefix == "" {
		prefix = runneroptions.GHCRImagePrefix
	}
	functionConfigStore := functionconfigs.NewFunctionConfigStore(prefix)

	rec := &functionconfigs.Reconciler{
		Client:              mgr.GetClient(),
		FunctionConfigStore: functionConfigStore,
		For:                 functionconfigs.ReconcilerForController,
	}

	if err := rec.SetupWithManager(mgr); err != nil {
		return nil, fmt.Errorf("error creating FunctionConfig controller: %w", err)
	}

	prePopulateFunctionConfigStore(mgr.GetAPIReader(), functionConfigStore)

	klog.Infof("FunctionConfig reconciler registered (for: %s)", functionconfigs.ReconcilerForController)
	return functionConfigStore, nil
}

// prePopulateFunctionConfigStore loads all FunctionConfigs into the store
// synchronously so the exec cache is ready before the PR controller starts.
// Without this, a pod restart leaves the cache empty until the async
// informer triggers reconciliation.
func prePopulateFunctionConfigStore(reader client.Reader, store *functionconfigs.FunctionConfigStore) {
	var fcList configapi.FunctionConfigList
	if err := reader.List(context.Background(), &fcList); err != nil {
		klog.Warningf("FunctionConfig pre-population failed (non-fatal): %v", err)
		return
	}
	for i := range fcList.Items {
		obj := &fcList.Items[i]
		store.UpsertFunctionConfig(obj.Name, obj)
		if obj.Spec.GoExecutor != nil {
			if err := functionconfigs.ValidateTags(obj.Spec.GoExecutor.Tags, false); err != nil {
				klog.Warningf("Skipping Go executor cache for FunctionConfig %q: %v", obj.Name, err)
			} else {
				store.UpdateExecCache(obj.Name, obj)
			}
		}
		if obj.Spec.BinaryExecutor != nil {
			if err := functionconfigs.ValidateTags(obj.Spec.BinaryExecutor.Tags, false); err != nil {
				klog.Warningf("Skipping binary executor cache for FunctionConfig %q: %v", obj.Name, err)
			} else {
				store.UpdateBinaryCache(&obj.Spec)
			}
		}
	}
	klog.Infof("FunctionConfig store pre-populated with %d configs", len(fcList.Items))
}

// --- Helper functions ---

// controllerStatefulSetName derives the StatefulSet name from the pod name.
// For StatefulSet pods named "porch-controllers-0", "porch-controllers-1", etc.,
// returns "porch-controllers". For non-StatefulSet pods, returns the pod name as-is.
func controllerStatefulSetName() (string, error) {
	podName := sharding.PodNameFromEnv()
	if podName == "" {
		return "", fmt.Errorf("pod name not available")
	}
	// StatefulSet pod names are "name-ordinal". Extract the name part.
	if i := strings.LastIndex(podName, "-"); i > 0 {
		if _, err := strconv.Atoi(podName[i+1:]); err == nil {
			// Valid ordinal suffix: this is a StatefulSet pod.
			return podName[:i], nil
		}
	}
	// Not a StatefulSet pod; use the pod name as the workload name.
	return podName, nil
}

// controllerNamespace reads the ServiceAccount namespace file injected into every pod.
// This is the authoritative source for the pod's own namespace.
func controllerNamespace() (string, error) {
	ns, err := readNamespaceFile()
	if err != nil {
		return "", fmt.Errorf("read namespace from ServiceAccount: %w", err)
	}
	if ns = strings.TrimSpace(ns); ns != "" {
		return ns, nil
	}
	return "", fmt.Errorf("namespace file is empty")
}

// readNamespaceFile reads the ServiceAccount namespace file.
// Extracted for testability; can be mocked in tests.
var readNamespaceFile = func() (string, error) {
	b, err := os.ReadFile("/var/run/secrets/kubernetes.io/serviceaccount/namespace")
	if err != nil {
		return "", err
	}
	return string(b), nil
}

func buildReconcilerMap(reconcilers ...Reconciler) map[string]Reconciler {
	m := make(map[string]Reconciler, len(reconcilers))
	for _, r := range reconcilers {
		m[r.Name()] = r
	}
	return m
}

func reconcilerIsEnabled(reconcilers []string, reconciler string) bool {
	if slices.Contains(reconcilers, "*") || slices.Contains(reconcilers, reconciler) {
		return true
	}
	if enabledByConfig(reconciler) {
		return true
	}
	envVar := fmt.Sprintf("ENABLE_%s", strings.ToUpper(reconciler))
	val := strings.ToLower(os.Getenv(envVar))
	return val == "true" || val == "1" || val == "yes"
}

func enabledByConfig(reconciler string) bool {
	switch reconciler {
	case "repositories":
		return controllerCfg.EnableRepositories
	case "packagerevisions":
		return controllerCfg.EnablePackageRevisions
	case "packagevariants":
		return controllerCfg.EnablePackageVariants
	case "packagevariantsets":
		return controllerCfg.EnablePackageVariantSets
	default:
		return false
	}
}
