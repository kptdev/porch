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
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/go-logr/logr"
	"github.com/kptdev/kpt/api/runneroptions"
	"github.com/kptdev/porch/controllers/packagerevisions/pkg/webhooks"
	"github.com/kptdev/porch/pkg/content"
	"github.com/kptdev/porch/pkg/engine"
	"github.com/kptdev/porch/pkg/registry/porch"
	authenticationv1 "k8s.io/api/authentication/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	authenticationv1client "k8s.io/client-go/kubernetes/typed/authentication/v1"
	"k8s.io/client-go/rest"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/manager"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"
)

// Init wires runtime dependencies (credential resolvers, renderer)
// that require the manager. ContentAccess must be set before calling Init.
func (r *PackageRevisionReconciler) Init(mgr ctrl.Manager) error {
	log := ctrl.Log.WithName(r.Name())

	r.logConfig(&log)

	coreClient := mgr.GetClient()
	credResolver := porch.NewCredentialResolver(coreClient, []porch.Resolver{
		porch.NewBasicAuthResolver(),
		porch.NewBearerTokenAuthResolver(),
	})
	caBundleResolver := porch.NewCredentialResolver(coreClient, []porch.Resolver{
		porch.NewCaBundleResolver(),
	})
	r.ExternalPackageFetcher = content.NewExternalPackageFetcher(
		credResolver, caBundleResolver, r.Cfg.RepoOperationRetryAttempts,
	)

	functionRuntime, err := engine.NewMultiFunctionRuntime(context.Background(), engine.MultiFunctionRuntimeOptions{
		GRPCAddress:         r.Cfg.FunctionRunnerAddress,
		PodEvaluatorAddress: r.Cfg.PodEvaluatorAddress,
		FunctionConfigStore: r.FunctionConfigStore,
		Global:              r.GCfg,
	})
	if err != nil {
		return fmt.Errorf("failed to create function runtime: %w", err)
	}
	opts := runneroptions.RunnerOptions{}
	opts.InitDefaults(r.GCfg.DefaultImagePrefix)
	r.Renderer = newKptRenderer(functionRuntime, opts)
	switch {
	case r.Cfg.FunctionRunnerAddress != "" && r.Cfg.PodEvaluatorAddress != "":
		log.Info("function runtime enabled (builtin + fn-runner + porch-server pod evaluator)",
			"fnRunner", r.Cfg.FunctionRunnerAddress, "podEvaluator", r.Cfg.PodEvaluatorAddress)
	case r.Cfg.FunctionRunnerAddress != "":
		log.Info("function runtime enabled (builtin + fn-runner)", "address", r.Cfg.FunctionRunnerAddress)
	case r.Cfg.PodEvaluatorAddress != "":
		log.Info("function runtime enabled (builtin + porch-server pod evaluator)", "podEvaluator", r.Cfg.PodEvaluatorAddress)
	default:
		log.Info("function runtime enabled (builtin only)")
	}

	// Register PackageRevision validating webhook.
	// The validator implements admission.Handler interface via its Handle method.
	// Webhook TLS certificates are mounted from Secret at /etc/webhook/certs (see deployment).
	if r.resolveIdentity == nil {
		restCfg := mgr.GetConfig()
		r.resolveIdentity = func(ctx context.Context) (string, error) { return selfUsername(ctx, restCfg) }
	}
	controllerUsername := r.controllerUsername(log)
	validator := webhooks.NewPackageRevisionValidator(coreClient, r.GCfg.LifecyclePolicy).
		WithControllerUsername(controllerUsername)

	mgr.GetWebhookServer().Register(
		"/validate-porch-kpt-dev-v1alpha2-packagerevision",
		&admission.Webhook{
			Handler: validator,
		})
	log.Info("PackageRevision validating webhook registered")

	// Verify the registration once the manager has started. A missing registration is
	// logged, not fatal: the controller still serves, but deletes are unguarded.
	if err := mgr.Add(manager.RunnableFunc(func(ctx context.Context) error {
		if err := verifyWebhookRegistration(ctx, mgr.GetAPIReader()); err != nil {
			log.Error(err, "PackageRevision deletion guard is not verified")
			return nil
		}
		log.Info("PackageRevision validating webhook configuration verified")
		return nil
	})); err != nil {
		return err
	}

	return nil
}

const (
	// defaultControllerServiceAccount is the name of the service account in deployments/porch/9-controllers.yaml.
	defaultControllerServiceAccount = "porch-controllers"
	// serviceAccountNamespaceFile is where Kubernetes mounts the pod's own namespace.
	serviceAccountNamespaceFile = "/var/run/secrets/kubernetes.io/serviceaccount/namespace"
	// fallbackControllerNamespace is used when the pod's namespace cannot be read.
	fallbackControllerNamespace = "porch-system"
	// identityLookupTimeout bounds the SelfSubjectReview call at startup.
	identityLookupTimeout = 10 * time.Second
)

// controllerUsername returns the username the API server sees for the controllers' own requests.
// The webhook exempts it from the Draft-only spec.packageMetadata rule, because the controllers
// mirror the Kptfile into the CR. If the lookup fails, it falls back to the default service account.
func (r *PackageRevisionReconciler) controllerUsername(log logr.Logger) string {
	ctx, cancel := context.WithTimeout(context.Background(), identityLookupTimeout)
	defer cancel()
	username, err := r.resolveIdentity(ctx)
	if err == nil && username != "" {
		log.Info("PackageRevision webhook exempts the controllers' own identity from the Draft-only packageMetadata rule", "username", username)
		return username
	}
	fallback := fallbackControllerUsername(serviceAccountNamespaceFile)
	log.Error(err, "could not resolve the controllers' identity; Kptfile metadata mirroring on non-Draft packages is denied if this fallback is wrong",
		"fallbackUsername", fallback)
	return fallback
}

// selfUsername asks the API server who the given config authenticates as.
func selfUsername(ctx context.Context, cfg *rest.Config) (string, error) {
	authClient, err := authenticationv1client.NewForConfig(cfg)
	if err != nil {
		return "", fmt.Errorf("create authentication client: %w", err)
	}
	review, err := authClient.SelfSubjectReviews().Create(ctx, &authenticationv1.SelfSubjectReview{}, metav1.CreateOptions{})
	if err != nil {
		return "", fmt.Errorf("create SelfSubjectReview: %w", err)
	}
	return review.Status.UserInfo.Username, nil
}

// fallbackControllerUsername builds the default service account username from the pod's namespace.
func fallbackControllerUsername(namespaceFile string) string {
	namespace := fallbackControllerNamespace
	if data, err := os.ReadFile(namespaceFile); err == nil {
		if ns := strings.TrimSpace(string(data)); ns != "" {
			namespace = ns
		}
	}
	return "system:serviceaccount:" + namespace + ":" + defaultControllerServiceAccount
}

func (r *PackageRevisionReconciler) logConfig(log *logr.Logger) {
	confstr, _ := json.MarshalIndent(r.Cfg, "", "  ")
	gconfstr, _ := json.MarshalIndent(r.GCfg, "", "  ")
	log.Info(fmt.Sprintf("PackageRevision controller configuration:\n%s\n%s", confstr, gconfstr))
}
