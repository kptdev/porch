package packagerevision

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/go-logr/logr"
	"github.com/kptdev/porch/config/loader"
	configtypes "github.com/kptdev/porch/config/types"
	"github.com/kptdev/porch/controllers/functionconfigs"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

// init r only once
func newPrReconciler(t *testing.T) *PackageRevisionReconciler {
	t.Helper()

	cfg := configtypes.PackageRevisionController{}
	gcfg := configtypes.Global{}
	require.NoError(t, loader.ApplyDefaults(&cfg))
	require.NoError(t, loader.ApplyDefaults(&gcfg))

	return &PackageRevisionReconciler{
		Cfg:  cfg,
		GCfg: gcfg,

		FunctionConfigStore: functionconfigs.NewFunctionConfigStore(""),
		resolveIdentity: func(context.Context) (string, error) {
			return "system:serviceaccount:porch-system:porch-controllers", nil
		},
	}
}

func TestInit_NilCache(t *testing.T) {
	// Cache guard is now in main.go's enableReconcilers, not in Init.
	// Init no longer checks for nil Cache — it only wires cred resolvers and renderer.
	client := fake.NewClientBuilder().Build()
	mgr := &fakeManager{client: client}

	r := newPrReconciler(t)

	err := r.Init(mgr)
	require.NoError(t, err)
}

func TestInit_SetsCredResolverAndFetcher(t *testing.T) {
	client := fake.NewClientBuilder().Build()
	mgr := &fakeManager{client: client}

	r := newPrReconciler(t)

	err := r.Init(mgr)
	require.NoError(t, err)
	assert.NotNil(t, r.ExternalPackageFetcher, "ExternalPackageFetcher should be set")
	assert.NotNil(t, r.Renderer, "Renderer should be set (builtin-only when FUNCTION_RUNNER_ADDRESS is not set)")
}

func TestInit_RendererEnabledWithFnRunner(t *testing.T) {
	// We can't test a real gRPC connection, but we can verify Init attempts
	// to create the runtime and fails with a connection error.
	client := fake.NewClientBuilder().Build()
	mgr := &fakeManager{client: client}

	r := newPrReconciler(t)
	r.Cfg.FunctionRunnerAddress = "localhost:0"

	err := r.Init(mgr)
	// Init should succeed — NewMultiFunctionRuntime doesn't dial eagerly.
	require.NoError(t, err)
	assert.NotNil(t, r.Renderer, "Renderer should be set when FUNCTION_RUNNER_ADDRESS is provided")
}

func TestInit_RendererEnabledWithPodEvaluator(t *testing.T) {
	client := fake.NewClientBuilder().Build()
	mgr := &fakeManager{client: client}

	r := newPrReconciler(t)
	r.Cfg.PodEvaluatorAddress = "localhost:0"

	err := r.Init(mgr)
	require.NoError(t, err)
	assert.NotNil(t, r.Renderer, "Renderer should be set when POD_EVALUATOR_ADDRESS is provided")
}

func TestControllerUsername(t *testing.T) {
	r := newPrReconciler(t)

	// The identity reported by the API server is used as is.
	r.resolveIdentity = func(context.Context) (string, error) { return "system:serviceaccount:custom:renamed", nil }
	assert.Equal(t, "system:serviceaccount:custom:renamed", r.controllerUsername(logr.Discard()))

	// A failed lookup falls back to the default service account.
	r.resolveIdentity = func(context.Context) (string, error) { return "", errors.New("forbidden") }
	assert.Equal(t, fallbackControllerUsername(serviceAccountNamespaceFile), r.controllerUsername(logr.Discard()))

	// An empty username is treated as a failed lookup.
	r.resolveIdentity = func(context.Context) (string, error) { return "", nil }
	assert.Equal(t, fallbackControllerUsername(serviceAccountNamespaceFile), r.controllerUsername(logr.Discard()))
}

func TestFallbackControllerUsername(t *testing.T) {
	nsFile := filepath.Join(t.TempDir(), "namespace")
	require.NoError(t, os.WriteFile(nsFile, []byte("my-porch\n"), 0o600))

	// Built from the pod's namespace.
	assert.Equal(t, "system:serviceaccount:my-porch:porch-controllers", fallbackControllerUsername(nsFile))
	// With no namespace file it falls back to porch-system.
	assert.Equal(t, "system:serviceaccount:porch-system:porch-controllers",
		fallbackControllerUsername(filepath.Join(t.TempDir(), "missing")))
}
