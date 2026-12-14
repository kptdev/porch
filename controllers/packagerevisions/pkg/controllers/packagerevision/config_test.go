package packagerevision

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/go-logr/logr"
	"github.com/kptdev/porch/config/loader"
	configtypes "github.com/kptdev/porch/config/types"
	"github.com/kptdev/porch/controllers/functionconfigs"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	authenticationv1 "k8s.io/api/authentication/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/rest"
	clientcmdapi "k8s.io/client-go/tools/clientcmd/api"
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

// newSelfSubjectReviewServer fakes the API server's SelfSubjectReview endpoint.
func newSelfSubjectReviewServer(t *testing.T, status int, username string) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		assert.Equal(t, http.MethodPost, req.Method)
		assert.Equal(t, "/apis/authentication.k8s.io/v1/selfsubjectreviews", req.URL.Path)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		if status != http.StatusCreated {
			_, _ = w.Write([]byte(`{"kind":"Status","apiVersion":"v1","status":"Failure","reason":"Forbidden","code":403}`))
			return
		}
		review := authenticationv1.SelfSubjectReview{
			TypeMeta: metav1.TypeMeta{Kind: "SelfSubjectReview", APIVersion: "authentication.k8s.io/v1"},
			Status:   authenticationv1.SelfSubjectReviewStatus{UserInfo: authenticationv1.UserInfo{Username: username}},
		}
		require.NoError(t, json.NewEncoder(w).Encode(review))
	}))
	t.Cleanup(srv.Close)
	return srv
}

func TestSelfUsername(t *testing.T) {
	srv := newSelfSubjectReviewServer(t, http.StatusCreated, "system:serviceaccount:custom:renamed")

	username, err := selfUsername(context.Background(), &rest.Config{Host: srv.URL})

	require.NoError(t, err)
	assert.Equal(t, "system:serviceaccount:custom:renamed", username)
}

func TestSelfUsernameRequestFails(t *testing.T) {
	srv := newSelfSubjectReviewServer(t, http.StatusForbidden, "")

	_, err := selfUsername(context.Background(), &rest.Config{Host: srv.URL})

	require.Error(t, err)
	assert.Contains(t, err.Error(), "create SelfSubjectReview")
}

func TestSelfUsernameInvalidConfig(t *testing.T) {
	_, err := selfUsername(context.Background(), &rest.Config{Host: "http://invalid", ExecProvider: &clientcmdapi.ExecConfig{}, AuthProvider: &clientcmdapi.AuthProviderConfig{}})

	require.Error(t, err)
	assert.Contains(t, err.Error(), "create authentication client")
}

// Init looks up the controllers' identity from the manager's config when none is injected.
func TestInit_ResolvesIdentityFromManagerConfig(t *testing.T) {
	var called bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		called = true
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(`{"kind":"SelfSubjectReview","apiVersion":"authentication.k8s.io/v1","status":{"userInfo":{"username":"system:serviceaccount:porch-system:porch-controllers"}}}`))
	}))
	t.Cleanup(srv.Close)

	mgr := &fakeManager{client: fake.NewClientBuilder().Build(), config: &rest.Config{Host: srv.URL}}
	r := newPrReconciler(t)
	r.resolveIdentity = nil

	require.NoError(t, r.Init(mgr))
	assert.True(t, called, "Init should ask the API server for the controllers' identity")
	require.NotNil(t, r.resolveIdentity)
}
