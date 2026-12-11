// Copyright 2024-2026 The kpt Authors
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

package suiteutils

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/google/go-cmp/cmp"
	kptfilev1 "github.com/kptdev/kpt/api/kptfile/v1"
	kptfileko "github.com/kptdev/kpt/api/kubeobject/kptfile"
	"github.com/kptdev/kpt/api/runneroptions"
	porchapi "github.com/kptdev/porch/api/porch/v1alpha1"
	configapi "github.com/kptdev/porch/api/porchconfig/v1alpha1"
	"github.com/kptdev/porch/pkg/renderscheduler"
	"github.com/prometheus/common/expfmt"
	"github.com/prometheus/common/model"
	coreapi "k8s.io/api/core/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/util/retry"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/yaml"
)

var (
	PackageRevisionGVK = porchapi.SchemeGroupVersion.WithKind("PackageRevision")
)

type MetricsCollectionResults struct {
	PorchServerMetrics         string
	PorchControllerMetrics     string
	PorchFunctionRunnerMetrics string
	PorchWrapperServerMetrics  string
}

type ParsedMetricsResults struct {
	PorchServerMetrics         map[string][]MetricResult
	PorchControllerMetrics     map[string][]MetricResult
	PorchFunctionRunnerMetrics map[string][]MetricResult
	PorchWrapperServerMetrics  map[string][]MetricResult
}

type MetricResult struct {
	Value      model.SampleValue
	Attributes model.LabelSet
}

func (r *MetricsCollectionResults) Parse() (*ParsedMetricsResults, error) {
	parsed := &ParsedMetricsResults{
		PorchServerMetrics:         make(map[string][]MetricResult),
		PorchControllerMetrics:     make(map[string][]MetricResult),
		PorchFunctionRunnerMetrics: make(map[string][]MetricResult),
		PorchWrapperServerMetrics:  make(map[string][]MetricResult),
	}
	metricsParser := expfmt.NewTextParser(model.LegacyValidation)

	for _, pair := range []struct {
		raw          string
		parsedResult map[string][]MetricResult
		nameForError string
	}{
		{r.PorchServerMetrics, parsed.PorchServerMetrics, "PorchServerMetrics"},
		{r.PorchControllerMetrics, parsed.PorchControllerMetrics, "PorchControllerMetrics"},
		{r.PorchFunctionRunnerMetrics, parsed.PorchFunctionRunnerMetrics, "PorchFunctionRunnerMetrics"},
		{r.PorchWrapperServerMetrics, parsed.PorchWrapperServerMetrics, "PorchWrapperServerMetrics"},
	} {
		if pair.raw == "" {
			continue
		}

		metricFamilies, err := metricsParser.TextToMetricFamilies(strings.NewReader(pair.raw))
		if err != nil {
			return nil, fmt.Errorf("error extracting metrics from %s text: %w", pair.nameForError, err)
		}

		for metricName, family := range metricFamilies {
			samples, err := expfmt.ExtractSamples(&expfmt.DecodeOptions{}, family)
			if err != nil {
				return nil, fmt.Errorf("error extracting %s metric sample for %q: %w", pair.nameForError, metricName, err)
			}

			for _, sample := range samples {
				pair.parsedResult[string(sample.Metric["__name__"])] = append(pair.parsedResult[string(sample.Metric["__name__"])], MetricResult{
					Value:      sample.Value,
					Attributes: model.LabelSet(sample.Metric),
				})
			}
		}
	}

	return parsed, nil
}

// FilterSamplesByLabel returns the samples whose label equals value. It copies,
// so the caller's slice is untouched.
func FilterSamplesByLabel(samples []MetricResult, filters map[model.LabelName]string) []MetricResult {
	return slices.DeleteFunc(slices.Clone(samples), func(s MetricResult) bool {
		for label, value := range filters {
			if s.Attributes[label] != model.LabelValue(value) {
				return true
			}
		}
		return false
	})
}

type TestSuiteWithGit struct {
	TestSuite
	gitConfig            GitConfig
	UseGitea             bool
	KrmFunctionsRegistry string
}

func (t *TestSuiteWithGit) SetupSuite() {
	t.KrmFunctionsRegistry = runneroptions.GHCRImagePrefix
	t.SetupEnvVars()
	t.TestSuite.SetupSuite()
	if !t.UseGitea {
		// This is using the legacy stubbed git server
		// which is no longer supported. Use the test gitea repo instead.
		t.gitConfig = t.CreateGitRepo()
	}
}

func (t *TestSuiteWithGit) SetupEnvVars() {
	if customRegistry := os.Getenv("KRM_FN_REGISTRY_URL"); customRegistry != "" {
		t.KrmFunctionsRegistry = strings.TrimSuffix(customRegistry, "/")
	} else if customRegistry = os.Getenv("PORCH_GHCR_PREFIX_URL"); customRegistry != "" {
		t.KrmFunctionsRegistry = strings.TrimSuffix(customRegistry, "/")
	}
}

func (t *TestSuite) ValidateFinalizers(name string, finalizers []string) {
	t.T().Helper()
	var pr porchapi.PackageRevision
	t.GetF(client.ObjectKey{
		Namespace: t.Namespace,
		Name:      name,
	}, &pr)

	if len(finalizers) != len(pr.Finalizers) {
		diff := cmp.Diff(finalizers, pr.Finalizers)
		t.Errorf("Expected %d finalizers, but got %s", len(finalizers), diff)
	}

	for _, finalizer := range finalizers {
		var found bool
		for _, f := range pr.Finalizers {
			if f == finalizer {
				found = true
			}
		}
		if !found {
			t.Errorf("Expected finalizer %v, but didn't find it", finalizer)
		}
	}
}

func (t *TestSuite) ValidateOwnerReferences(name string, ownerRefs []metav1.OwnerReference) {
	t.T().Helper()
	var pr porchapi.PackageRevision
	t.GetF(client.ObjectKey{
		Namespace: t.Namespace,
		Name:      name,
	}, &pr)

	if len(ownerRefs) != len(pr.OwnerReferences) {
		diff := cmp.Diff(ownerRefs, pr.OwnerReferences)
		t.Errorf("Expected %d ownerReferences, but got %s", len(ownerRefs), diff)
	}

	for _, ownerRef := range ownerRefs {
		var found bool
		for _, or := range pr.OwnerReferences {
			if or == ownerRef {
				found = true
			}
		}
		if !found {
			t.Errorf("Expected ownerRef %v, but didn't find it", ownerRef)
		}
	}
}

func (t *TestSuite) ValidateLabelsAndAnnos(name string, labels, annos map[string]string) {
	t.T().Helper()
	var pr porchapi.PackageRevision
	t.GetF(client.ObjectKey{
		Namespace: t.Namespace,
		Name:      name,
	}, &pr)

	actualLabels := pr.Labels
	actualAnnos := pr.Annotations

	// Make this check to handle empty vs nil maps
	if len(labels) != 0 || len(actualLabels) != 0 {
		if diff := cmp.Diff(actualLabels, labels); diff != "" {
			t.Errorf("Unexpected result (-want, +got): %s", diff)
		}
	}

	if len(annos) != 0 || len(actualAnnos) != 0 {
		if diff := cmp.Diff(actualAnnos, annos); diff != "" {
			t.Errorf("Unexpected result (-want, +got): %s", diff)
		}
	}
}

func (t *TestSuite) MustHaveLabels(name string, labels map[string]string) {
	t.T().Helper()
	var pr porchapi.PackageRevision
	t.GetF(client.ObjectKey{
		Namespace: t.Namespace,
		Name:      name,
	}, &pr)

	for labelKey, labelValue := range labels {
		actualValue, ok := pr.Labels[labelKey]
		if !ok {
			t.Errorf("Expected PR %s to have label %s, but didn't find it", pr.Name, labelKey)
		}
		if actualValue != labelValue {
			t.Errorf("Expected PR %s to have label %s value %s but got %s", pr.Name, labelKey, labelValue, actualValue)
		}
	}
}

func (t *TestSuite) MustNotHaveLabels(name string, labels []string) {
	t.T().Helper()
	var pr porchapi.PackageRevision
	t.GetF(client.ObjectKey{
		Namespace: t.Namespace,
		Name:      name,
	}, &pr)

	for _, label := range labels {
		_, ok := pr.Labels[label]
		if ok {
			t.Errorf("Expected PR %s not to have label %s, but found it", pr.Name, label)
		}
	}
}

func (t *TestSuite) RegisterGitRepositoryF(repo, name, directory string, username string, password Password, opts ...RepositoryOptions) {
	t.T().Helper()
	config := GitConfig{
		Repo:      repo,
		Branch:    "main",
		Directory: directory,
		Username:  username,
		Password:  password,
	}
	t.registerGitRepositoryFromConfigF(name, config, opts...)
}

func (t *TestSuite) registerGitRepositoryFromConfigF(name string, config GitConfig, opts ...RepositoryOptions) {
	t.T().Helper()

	repo := &configapi.Repository{
		TypeMeta: metav1.TypeMeta{
			Kind:       configapi.TypeRepository.Kind,
			APIVersion: configapi.GroupVersion.Identifier(),
		},
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: t.Namespace,
		},
		Spec: configapi.RepositorySpec{
			Description: "Porch Test Repository Description",
			Type:        configapi.RepositoryTypeGit,
			Git: &configapi.GitRepository{
				Repo:      config.Repo,
				Branch:    config.Branch,
				Directory: config.Directory,
				SecretRef: configapi.SecretRef{
					Name: t.CreateOrUpdateSecret(name, config.Username, config.Password, opts...),
				},
			},
		},
	}

	// Apply options
	for _, opt := range opts {
		if opt.RepOpts != nil {
			opt.RepOpts(repo)
		}
	}

	// Register repository
	t.CreateF(repo)

	t.Cleanup(func() {
		t.DeleteE(repo)
		t.WaitUntilRepositoryDeleted(name, repo.Namespace)
		t.WaitUntilAllPackagesDeleted(name, repo.Namespace)
		if IsPorchTestRepo(config.Repo) {
			t.RecreateGiteaTestRepo()
		}
	})

	// Make sure the repository is ready before we test to (hopefully)
	// avoid flakiness.
	t.WaitUntilRepositoryReady(repo.Name, repo.Namespace)
	t.Logf("Repository %s/%s is ready", repo.Namespace, repo.Name)
}

func (t *TestSuite) CreateOrUpdateSecret(name string, username string, password Password, opts ...RepositoryOptions) string {
	t.T().Helper()

	if username == "" && password == "" {
		return ""
	}

	secretName := fmt.Sprintf("%s-auth", name)
	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      secretName,
			Namespace: t.Namespace,
		},
		Immutable: new(true),
		Data: map[string][]byte{
			"username": []byte(username),
			"password": []byte(password),
		},
		Type: corev1.SecretTypeBasicAuth,
	}
	for _, opt := range opts {
		if opt.SecOpts != nil {
			opt.SecOpts(secret)
		}
	}
	t.CreateOrUpdateF(secret)
	t.Cleanup(func() {
		t.T().Helper()
		t.DeleteE(secret)
	})
	return secretName
}

type RepositoryOptions struct {
	RepOpts RepositoryOption
	SecOpts SecretOption
}

type RepositoryOption func(*configapi.Repository)

type SecretOption func(*corev1.Secret)

func WithBranch(branch string) RepositoryOption {
	return func(r *configapi.Repository) {
		r.Spec.Git.Branch = branch
	}
}

func WithDeployment() RepositoryOption {
	return func(r *configapi.Repository) {
		r.Spec.Deployment = true
	}
}

func WithType(t configapi.RepositoryType) RepositoryOption {
	return func(r *configapi.Repository) {
		r.Spec.Type = t
	}
}

func InNamespace(ns string) RepositoryOption {
	return func(repo *configapi.Repository) {
		repo.Namespace = ns
	}
}

func SecretInNamespace(ns string) SecretOption {
	return func(secret *corev1.Secret) {
		secret.Namespace = ns
	}
}

// Creates an empty package draft by initializing an empty package
func (t *TestSuite) CreatePackageDraftF(repository, packageName, workspace string) *porchapi.PackageRevision {
	t.T().Helper()
	pr := t.CreatePackageSkeleton(repository, packageName, workspace)
	pr.Spec.Tasks = []porchapi.Task{
		{
			Type: porchapi.TaskTypeInit,
			Init: &porchapi.PackageInitTaskSpec{
				Description: packageName + " description",
			},
		},
	}
	if t.UsingAsyncMode {
		t.CreateAndWaitForRender(pr)
	} else {
		t.CreateF(pr)
	}
	return pr
}

// CreatePackageCloneF creates a package revision with a clone task.
// Assumes the GitePackage.SecretRef was created by t.RegisterGitRepositoryF.
func (t *TestSuite) CreatePackageCloneF(repoName, packageName, workspace, ref, directory string) *porchapi.PackageRevision {
	t.T().Helper()
	pr := t.CreatePackageSkeleton(repoName, packageName, workspace)
	pr.Spec.Tasks = []porchapi.Task{
		{
			Type: porchapi.TaskTypeClone,
			Clone: &porchapi.PackageCloneTaskSpec{
				Upstream: porchapi.UpstreamPackage{
					Type: porchapi.RepositoryTypeGit,
					Git: &porchapi.GitPackage{
						Repo:      t.GetTestBlueprintsRepoURL(),
						Ref:       ref,
						Directory: directory,
						SecretRef: porchapi.SecretRef{
							Name: fmt.Sprintf("%s-auth", repoName),
						},
					},
				},
			},
		},
	}
	if t.UsingAsyncMode {
		t.CreateAndWaitForRender(pr)
	} else {
		t.CreateF(pr)
	}
	return pr
}

func (t *TestSuite) CreatePackageSkeleton(repoName, packageName, workspace string) *porchapi.PackageRevision {
	return &porchapi.PackageRevision{
		TypeMeta: metav1.TypeMeta{
			Kind:       PackageRevisionGVK.Kind,
			APIVersion: porchapi.SchemeGroupVersion.String(),
		},
		ObjectMeta: metav1.ObjectMeta{
			Namespace: t.Namespace,
			Name:      fmt.Sprintf("%s.%s.%s", repoName, packageName, workspace),
		},
		Spec: porchapi.PackageRevisionSpec{
			PackageName:    packageName,
			WorkspaceName:  workspace,
			RepositoryName: repoName,
			// empty tasks list - set them as needed in the particular usage
			Tasks: []porchapi.Task{},
		},
	}
}

func (t *TestSuite) MustExist(key client.ObjectKey, obj client.Object) {
	t.T().Helper()
	t.Logf("Checking existence of %q...", key)
	t.GetF(key, obj)
	if got, want := obj.GetName(), key.Name; got != want {
		t.Errorf("%T.Name: got %q, want %q", obj, got, want)
	}
	if got, want := obj.GetNamespace(), key.Namespace; got != want {
		t.Errorf("%T.Namespace: got %q, want %q", obj, got, want)
	}
}

func (t *TestSuite) MustNotExist(obj client.Object) {
	t.T().Helper()
	switch err := t.Reader.Get(t.GetContext(), client.ObjectKeyFromObject(obj), obj); {
	case err == nil:
		t.Errorf("No error returned getting a deleted package; expected error")
	case !apierrors.IsNotFound(err):
		t.Errorf("Expected NotFound error. got %v", err)
	}
}

// WaitUntilRepositoryReady waits for up to 300 seconds for the repository with the
// provided name and namespace is ready, i.e. the Ready condition is true.
// It also queries for PackageRevisions, to ensure these are also
// ready - this is an artifact of the way we've implemented the aggregated apiserver,
// where the first fetch can sometimes be synchronous.
func (t *TestSuite) WaitUntilRepositoryReady(name, namespace string) {
	t.T().Helper()
	nn := types.NamespacedName{
		Name:      name,
		Namespace: namespace,
	}
	var innerErr error
	err := wait.PollUntilContextTimeout(t.GetContext(), time.Second, 300*time.Second, true, func(ctx context.Context) (bool, error) {
		var repo configapi.Repository
		if err := t.Reader.Get(ctx, nn, &repo); err != nil {
			innerErr = err
			return false, nil
		}
		// Require the status to reflect the current generation. Otherwise a
		// stale Ready=True left over from a previous generation (e.g. right
		// after a spec change such as a rehome, before the re-sync completes)
		// would satisfy the condition check without the new spec having been
		// synced.
		if repo.Status.ObservedGeneration != repo.Generation {
			innerErr = fmt.Errorf("status.observedGeneration %d has not caught up to metadata.generation %d",
				repo.Status.ObservedGeneration, repo.Generation)
			return false, nil
		}
		for _, c := range repo.Status.Conditions {
			if c.Type == configapi.RepositoryReady {
				if c.Status == metav1.ConditionTrue {
					return true, nil
				} else {
					innerErr = fmt.Errorf("error condition is false: %s", c.Message)
					return false, nil
				}
			}
		}
		return false, nil
	})
	if err != nil {
		t.Fatalf("Repository not ready after wait: %v", innerErr)
	}

	// While we're using an aggregated apiserver, make sure we can query the generated objects
	if err := wait.PollUntilContextTimeout(t.GetContext(), time.Second, 32*time.Second, true, func(ctx context.Context) (bool, error) {
		var revisions porchapi.PackageRevisionList
		if err := t.Reader.List(ctx, &revisions, client.InNamespace(nn.Namespace)); err != nil {
			innerErr = err
			return false, nil
		}
		return true, nil
	}); err != nil {
		t.Fatalf("unable to query PackageRevisions after wait: %v", innerErr)
	}
}

// WaitUntilRepositoryInError waits for up to 300 seconds for the repository with
// the provided name and namespace to settle into an error state, i.e. the Ready
// condition is False with Reason=Error. If messageSubstring is non-empty, the
// condition message must contain it. This is the error-case counterpart to
// WaitUntilRepositoryReady (which treats a False condition as a hard failure).
//
// The repository transitions through a transient Reconciling (Ready=False,
// Reason=Reconciling) state during sync, so this polls until the Reason settles
// on Error rather than reacting to the first False condition.
func (t *TestSuite) WaitUntilRepositoryInError(name, namespace, messageSubstring string) {
	t.T().Helper()
	nn := types.NamespacedName{Name: name, Namespace: namespace}
	var lastMessage string
	err := wait.PollUntilContextTimeout(t.GetContext(), time.Second, 300*time.Second, true, func(ctx context.Context) (bool, error) {
		var repo configapi.Repository
		if err := t.Reader.Get(ctx, nn, &repo); err != nil {
			return false, nil
		}
		for _, c := range repo.Status.Conditions {
			if c.Type != configapi.RepositoryReady {
				continue
			}
			lastMessage = c.Message
			if c.Status == metav1.ConditionFalse && c.Reason == configapi.ReasonError {
				if messageSubstring == "" || strings.Contains(c.Message, messageSubstring) {
					return true, nil
				}
			}
		}
		return false, nil
	})
	if err != nil {
		t.Fatalf("Repository %s/%s did not reach error state (want message containing %q); last message: %q",
			namespace, name, messageSubstring, lastMessage)
	}
}

// RehomeRepo points an existing Repository at a new git URL by mutating
// spec.git.repo and updating it. This bumps the generation, which the repository
// controller detects as a spec change and responds to with a full sync. The
// update is accepted unconditionally at the API level; validation (including the
// commit-hash match) happens asynchronously during that sync. Conflicts from
// concurrent controller status writes are retried.
func (t *TestSuite) RehomeRepo(name, newRepoURL string) {
	t.T().Helper()
	key := client.ObjectKey{Namespace: t.Namespace, Name: name}
	err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
		var repo configapi.Repository
		if err := t.Client.Get(t.GetContext(), key, &repo); err != nil {
			return err
		}
		repo.Spec.Git.Repo = newRepoURL
		return t.Client.Update(t.GetContext(), &repo)
	})
	if err != nil {
		t.Fatalf("RehomeRepo: failed to update spec.git.repo for %s/%s to %q: %v", t.Namespace, name, newRepoURL, err)
	}
	t.Logf("RehomeRepo: repointed repository %s/%s to %q", t.Namespace, name, newRepoURL)
}

func (t *TestSuite) WaitUntilMultipleRepositoriesReady(waitingRepos []configapi.Repository) {
	t.T().Helper()

	repoNames := func() (names []string) {
		for _, repo := range waitingRepos {
			names = append(names, repo.Name)
		}
		return
	}()

	t.Logf("Waiting for %d repositories in namespace %q to be ready: %s", len(repoNames), t.Namespace, repoNames)

	var innerErr error
	err := wait.PollUntilContextTimeout(t.GetContext(), time.Second, 300*time.Second, true, func(ctx context.Context) (bool, error) {
		var repos configapi.RepositoryList
		if err := t.Reader.List(t.GetContext(), &repos, client.InNamespace(t.Namespace)); err != nil {
			innerErr = err
			return false, err
		}

		for _, each := range repoNames {
			if !slices.ContainsFunc(repos.Items, func(aRepo configapi.Repository) bool { return aRepo.Name == each }) {
				return false, nil
			}
		}

		allReady := !slices.ContainsFunc(repos.Items, func(aRepo configapi.Repository) bool {
			return slices.Contains(repoNames, aRepo.Name) &&
				(aRepo.Status.Conditions == nil ||
					slices.ContainsFunc(aRepo.Status.Conditions, func(aCondition metav1.Condition) bool {
						return aCondition.Type == configapi.RepositoryReady && aCondition.Status != metav1.ConditionTrue
					}))
		})
		return allReady, nil
	})
	if err != nil {
		t.Fatalf("Repositories not ready after wait: %w (inner error: %w)", err, innerErr)
	}
}

func (t *TestSuite) WaitUntilAllPackageVariantsReady() {
	t.T().Helper()

	var innerErr error
	err := wait.PollUntilContextTimeout(t.GetContext(), time.Second, 300*time.Second, true, func(ctx context.Context) (bool, error) {
		var repos configapi.PackageVariantList
		if err := t.Reader.List(t.GetContext(), &repos, client.InNamespace(t.Namespace)); err != nil {
			innerErr = err
			return false, err
		}

		allReady := !slices.ContainsFunc(repos.Items, func(aRepo configapi.PackageVariant) bool {
			return aRepo.Status.Conditions == nil || slices.ContainsFunc(aRepo.Status.Conditions, func(aCondition metav1.Condition) bool {
				return aCondition.Type == configapi.RepositoryReady && aCondition.Status != metav1.ConditionTrue
			})
		})
		return allReady, nil
	})
	if err != nil {
		t.Fatalf("Repositories not ready after wait: %v", innerErr)
	}
}

func (t *TestSuite) WaitUntilRepositoryDeleted(name, namespace string) {
	t.T().Helper()
	err := wait.PollUntilContextTimeout(t.GetContext(), time.Second, 20*time.Second, true, func(ctx context.Context) (done bool, err error) {
		var repo configapi.Repository
		nn := types.NamespacedName{
			Name:      name,
			Namespace: namespace,
		}
		if err := t.Reader.Get(ctx, nn, &repo); err != nil {
			if apierrors.IsNotFound(err) {
				return true, nil
			}
			return false, nil
		}
		return false, nil
	})
	if err != nil {
		t.Fatalf("Repository %s/%s not deleted", namespace, name)
	}
}

func (t *TestSuite) WaitUntilAllPackageRevisionsDeleted(repoName string, namespace string) {
	t.T().Helper()
	err := wait.PollUntilContextTimeout(t.GetContext(), time.Second, 60*time.Second, true, func(ctx context.Context) (done bool, err error) {
		var pkgRevList porchapi.PackageRevisionList
		if err := t.Reader.List(ctx, &pkgRevList, client.InNamespace(namespace)); err != nil {
			t.Logf("error listing PackageRevisions: %v", err)
			return false, nil
		}
		for _, pkgRev := range pkgRevList.Items {
			if pkgRev.Spec.RepositoryName == repoName {
				t.Logf("Found PackageRevision %s from repo %s", pkgRev.Name, repoName)
				return false, nil
			}
		}
		return true, nil
	})
	if err != nil {
		t.Fatalf("PackageRevisions from repo %s still remain", repoName)
	}
}

func (t *TestSuite) WaitUntilAllPackageRevsDeleted(repoName string, namespace string) {
	t.T().Helper()
	err := wait.PollUntilContextTimeout(t.GetContext(), time.Second, 60*time.Second, true, func(ctx context.Context) (done bool, err error) {
		var internalPkgRevList configapi.PackageRevList
		if err := t.Reader.List(ctx, &internalPkgRevList, client.InNamespace(namespace), client.MatchingLabels{
			"internal.porch.kpt.dev/repository": repoName,
		}); err != nil {
			t.Logf("error listing PackageRevs: %v", err)
			return false, nil
		}
		if len(internalPkgRevList.Items) > 0 {
			t.Logf("Found %d PackageRevs from repo %s", len(internalPkgRevList.Items), repoName)
			for i := range internalPkgRevList.Items {
				t.forceDeletePkgRev(ctx, &internalPkgRevList.Items[i])
			}
			return false, nil
		}
		return true, nil
	})
	if err != nil {
		t.Fatalf("PackageRevs from repo %s still remain", repoName)
	}
}

func (t *TestSuite) WaitUntilAllPackagesDeleted(repoName string, namespace string) {
	t.T().Helper()
	t.WaitUntilAllPackageRevisionsDeleted(repoName, namespace)
	t.WaitUntilAllPackageRevsDeleted(repoName, namespace)
}

func (t *TestSuite) WaitUntilObjectDeleted(gvk schema.GroupVersionKind, namespacedName types.NamespacedName, d time.Duration) {
	t.T().Helper()
	var innerErr error
	err := wait.PollUntilContextTimeout(t.GetContext(), time.Second, d, true, func(ctx context.Context) (bool, error) {
		var u unstructured.Unstructured
		u.SetGroupVersionKind(gvk)
		if err := t.Reader.Get(ctx, namespacedName, &u); err != nil {
			if apierrors.IsNotFound(err) {
				return true, nil
			}
			innerErr = err
			return false, err
		}
		return false, nil
	})
	if err != nil {
		t.Errorf("Object %s not deleted after %s: %v", namespacedName.String(), d.String(), innerErr)
	}
}

func (t *TestSuite) WaitUntilPackageRevisionFulfillingConditionExists(
	timeout time.Duration,
	condition func(porchapi.PackageRevision) bool,
) (*porchapi.PackageRevision, error) {

	t.T().Helper()
	var foundPkgRev *porchapi.PackageRevision
	err := wait.PollUntilContextTimeout(t.GetContext(), time.Second, timeout, true, func(ctx context.Context) (done bool, err error) {
		var pkgRevList porchapi.PackageRevisionList
		if err := t.Reader.List(ctx, &pkgRevList); err != nil {
			t.Logf("error listing packages: %v", err)
			return false, nil
		}
		for _, pkgRev := range pkgRevList.Items {
			if condition(pkgRev) {
				foundPkgRev = &pkgRev
				return true, nil
			}
		}
		return false, nil
	})
	return foundPkgRev, err
}

func (t *TestSuite) WaitUntilPackageRevisionExists(repository string, pkgName string, revision int) *porchapi.PackageRevision {
	t.T().Helper()
	t.Logf("Waiting for package revision (%v/%v/%v) to exist", repository, pkgName, revision)
	timeout := 120 * time.Second
	foundPkgRev, err := t.WaitUntilPackageRevisionFulfillingConditionExists(timeout, func(pkgRev porchapi.PackageRevision) bool {
		return pkgRev.Spec.RepositoryName == repository &&
			pkgRev.Spec.PackageName == pkgName &&
			pkgRev.Spec.Revision == revision
	})
	if err != nil {
		t.Fatalf("Package revision (%v/%v/%v) not found in time (%v)", repository, pkgName, revision, timeout)
	}
	return foundPkgRev
}

func (t *TestSuite) WaitUntilPackageRevisionResourcesExists(
	key types.NamespacedName,
) *porchapi.PackageRevisionResources {

	t.T().Helper()
	t.Logf("Waiting for PackageRevisionResources object %v to exist", key)
	timeout := 120 * time.Second
	var foundPrr *porchapi.PackageRevisionResources
	err := wait.PollUntilContextTimeout(t.GetContext(), time.Second, timeout, true, func(ctx context.Context) (done bool, err error) {
		var prrList porchapi.PackageRevisionResourcesList
		if err := t.Reader.List(ctx, &prrList); err != nil {
			t.Logf("error listing package revision resources: %v", err)
			return false, nil
		}
		for _, prr := range prrList.Items {
			if client.ObjectKeyFromObject(&prr) == key {
				foundPrr = &prr
				return true, nil
			}
		}
		return false, nil
	})
	if err != nil {
		t.Fatalf("PackageRevisionResources object wasn't found for package %v in time (%v)", key, timeout)
	}
	return foundPrr
}

func (t *TestSuite) GetPackageRevision(repo string, pkgName string, revision int) *porchapi.PackageRevision {
	t.T().Helper()
	var prList porchapi.PackageRevisionList
	selector := client.MatchingFields(fields.Set{
		"spec.repository":  repo,
		"spec.packageName": pkgName,
		"spec.revision":    strconv.Itoa(revision),
	})
	t.ListF(&prList, selector, client.InNamespace(t.Namespace))

	if len(prList.Items) == 0 {
		t.Fatalf("PackageRevision object wasn't found for package revision %v/%v/%d", repo, pkgName, revision)
	}
	if len(prList.Items) > 1 {
		t.Fatalf("Multiple PackageRevision objects were found for package revision %v/%v/%d", repo, pkgName, revision)
	}
	return &prList.Items[0]
}

type PackageRevisionFilter struct {
	Revision  int
	Workspace string
}

func (t *TestSuite) GetPackageRevisionWithWS(repoName, packageName, workspace string) *porchapi.PackageRevision {
	t.T().Helper()
	return t.GetPackageRevisionWithFilter(repoName, packageName, PackageRevisionFilter{Workspace: workspace})
}

func (t *TestSuite) GetPackageRevisionWithFilter(repo, pkgName string, filter PackageRevisionFilter) *porchapi.PackageRevision {
	t.T().Helper()
	var prList porchapi.PackageRevisionList
	fieldSet := fields.Set{
		"spec.repository":  repo,
		"spec.packageName": pkgName,
	}
	if filter.Revision != 0 {
		fieldSet["spec.revision"] = strconv.Itoa(filter.Revision)
	}
	if filter.Workspace != "" {
		fieldSet["spec.workspaceName"] = filter.Workspace
	}
	t.ListF(&prList, client.MatchingFields(fieldSet), client.InNamespace(t.Namespace))

	if len(prList.Items) == 0 {
		t.Fatalf("PackageRevision object wasn't found for package revision %v/%v with filter %+v", repo, pkgName, filter)
	}
	if len(prList.Items) > 1 {
		t.Fatalf("Multiple PackageRevision objects were found for package revision %v/%v with filter %+v", repo, pkgName, filter)
	}
	return &prList.Items[0]
}

func (t *TestSuite) WaitForRender(obj client.Object, opts ...WaitForRenderOption) {
	t.T().Helper()

	cfg := applyWaitForRenderOptions(opts)

	var prKey client.ObjectKey

	switch ob := obj.(type) {
	case *porchapi.PackageRevision, *porchapi.PackageRevisionResources:
		prKey = client.ObjectKeyFromObject(ob)
	default:
		return
	}

	start := time.Now()
	defer func() {
		t.Logf("Render took %s", time.Since(start))
	}()

	t.Logf("Waiting for package revision %q to be rendered", prKey.Name)
	pkgRev := &porchapi.PackageRevision{}
	err := wait.PollUntilContextTimeout(t.GetContext(), time.Second, cfg.timeout, true, func(ctx context.Context) (done bool, err error) {
		getErr := t.Client.Get(t.GetContext(), prKey, pkgRev)
		if getErr != nil {
			return false, getErr
		}
		return pkgRev.IsStatusConditionTrue(renderscheduler.RenderFinishedConditionType), nil
	})

	if err != nil {
		pkgRevJson, _ := json.MarshalIndent(pkgRev, "", "  ")
		t.Logf("Last package revision status was:\n%s", string(pkgRevJson))
		t.Fatalf("Package revision %q wasn't rendered in time (%v): %v", prKey.Name, cfg.timeout, err)
	}

	if err := t.CheckRenderError(pkgRev); err != nil {
		t.Logf("Found render error: %v", err)
	}

	switch ob := obj.(type) {
	case *porchapi.PackageRevision:
		*ob = *pkgRev
	case *porchapi.PackageRevisionResources:
		t.GetF(prKey, ob)
	default:
		return
	}
}

// WaitUntilRenderInProgress polls until the package revision's RenderFinished condition is false,
// indicating an async render pipeline is running.
func (t *TestSuite) WaitUntilRenderInProgress(pr *porchapi.PackageRevision) {
	t.T().Helper()
	prKey := client.ObjectKeyFromObject(pr)
	t.Logf("Waiting until render is in progress for %q...", prKey.Name)
	timeout := 60 * time.Second
	err := wait.PollUntilContextTimeout(t.GetContext(), time.Second, timeout, true, func(ctx context.Context) (bool, error) {
		getErr := t.Client.Get(t.GetContext(), prKey, pr)
		if getErr != nil {
			return false, getErr
		}
		return pr.IsStatusConditionFalse(renderscheduler.RenderFinishedConditionType), nil
	})
	if err != nil {
		t.Fatalf("Package revision %q did not enter render in time (%v): %v", prKey.Name, timeout, err)
	}
}

func (t *TestSuite) CheckRenderError(pkgRev *porchapi.PackageRevision) error {
	if !pkgRev.IsStatusConditionTrue(renderscheduler.RenderFinishedConditionType) {
		return fmt.Errorf("package revision %q has not been rendered yet", pkgRev.Name)
	}
	result := pkgRev.FindStatusCondition(renderscheduler.RenderedConditionType)
	if result == nil {
		return fmt.Errorf("missing Rendered condition in %q", pkgRev.Name)
	}
	if result.Status != porchapi.ConditionTrue {
		return fmt.Errorf("package revision %q failed to render: %v", pkgRev.Name, result.Message)
	}
	return nil
}

// RequestRepoSync schedules a one-time repository sync via spec.sync.runOnceAt.
// Unlike TriggerRepoSync, it does not wait for the sync to complete.
func (t *TestSuite) RequestRepoSync(repoName string) time.Time {
	t.T().Helper()
	repoKey := client.ObjectKey{Namespace: t.Namespace, Name: repoName}

	var repo configapi.Repository
	t.GetF(repoKey, &repo)

	if repo.Spec.Sync == nil {
		repo.Spec.Sync = &configapi.RepositorySync{}
	}
	// Schedule runOnceAt slightly in the past so the controller's isOneTimeSyncDue
	// check triggers a full sync on the next reconcile without an extra delay.
	// Truncate to seconds: the API stores metav1.Time at second precision, so the
	// returned value must match Status.ObservedRunOnceAt exactly for WaitForNextRepoSync.
	runOnceAt := metav1.NewTime(time.Now().Add(-1 * time.Second).Truncate(time.Second))
	repo.Spec.Sync.RunOnceAt = new(runOnceAt)
	t.UpdateF(&repo)

	t.Logf("RequestRepoSync: set runOnceAt for repo %s", repoName)
	return runOnceAt.Time
}

func (t *TestSuite) TriggerRepoSync(repoName string, timeout time.Duration) {
	t.T().Helper()
	repoKey := client.ObjectKey{Namespace: t.Namespace, Name: repoName}

	var repo configapi.Repository
	t.GetF(repoKey, &repo)

	baselineLastSync := time.Time{}
	if repo.Status.LastFullSyncTime != nil {
		baselineLastSync = repo.Status.LastFullSyncTime.Time
	}

	runOnceAt := t.RequestRepoSync(repoName)

	t.Logf("TriggerRepoSync: waiting for sync to complete for repo %s", repoName)
	t.WaitForNextRepoSync(repoName, timeout, baselineLastSync, runOnceAt)
}

func (t *TestSuite) WaitForNextRepoSync(repoName string, timeout time.Duration, baselineLastSync, triggeredRunOnceAt time.Time) {
	t.T().Helper()
	repoKey := client.ObjectKey{Namespace: t.Namespace, Name: repoName}

	t.Logf("WaitForNextRepoSync: waiting for repo %s full sync after LastFullSyncTime %v (timeout %v)",
		repoName, baselineLastSync, timeout)
	waitErr := wait.PollUntilContextTimeout(t.GetContext(), 1*time.Second, timeout, false, func(ctx context.Context) (bool, error) {
		var latest configapi.Repository
		if err := t.Reader.Get(ctx, repoKey, &latest); err != nil {
			return false, err
		}

		ready := false
		for _, cond := range latest.Status.Conditions {
			if cond.Type == configapi.RepositoryReady && cond.Status == metav1.ConditionTrue {
				ready = true
				break
			}
		}
		if !ready {
			return false, nil
		}

		if latest.Status.LastFullSyncTime != nil && latest.Status.LastFullSyncTime.Time.After(baselineLastSync) {
			t.Logf("WaitForNextRepoSync: repo %s sync completed (LastFullSyncTime=%s)",
				repoName, latest.Status.LastFullSyncTime.Time.Format(time.RFC3339))
			return true, nil
		}

		if latest.Status.ObservedRunOnceAt != nil && latest.Status.ObservedRunOnceAt.Time.Equal(triggeredRunOnceAt) {
			t.Logf("WaitForNextRepoSync: repo %s runOnceAt sync completed (ObservedRunOnceAt=%s)",
				repoName, latest.Status.ObservedRunOnceAt.Time.Format(time.RFC3339))
			return true, nil
		}

		return false, nil
	})

	if waitErr != nil {
		t.Errorf("WaitForNextRepoSync: repo %s sync did not complete within %v: %v", repoName, timeout, waitErr)
	}
}

func (t *TestSuite) RetriggerBackgroundJobForRepo(repoName string) {
	repoKey := client.ObjectKey{
		Namespace: t.Namespace,
		Name:      repoName,
	}
	var repo configapi.Repository
	t.GetF(repoKey, &repo)
	repo.ResourceVersion = ""

	// Delete and recreate repository to trigger background job on it
	t.DeleteE(&repo)
	t.WaitUntilRepositoryDeleted(repo.Name, t.Namespace)
	time.Sleep(2 * time.Second)
	t.CreateE(&repo)
	t.WaitUntilRepositoryReady(repo.Name, t.Namespace)
}

type MutatorOption func(*kptfilev1.Function)

func WithConfigmap(configMap map[string]string) MutatorOption {
	return func(r *kptfilev1.Function) {
		r.ConfigMap = configMap
	}
}

func WithConfigPath(configPath string) MutatorOption {
	return func(r *kptfilev1.Function) {
		r.ConfigPath = configPath
	}
}

func SplitContainerFullName(fullName string) (repo, image, tag string) {
	slash := strings.LastIndex(fullName, "/")
	repo = fullName[:slash+1]
	imageAndTag := fullName[slash+1:]
	colon := strings.LastIndex(imageAndTag, ":")
	if colon >= 0 {
		return repo, imageAndTag[:colon], imageAndTag[colon:]
	} else {
		return repo, imageAndTag, ""
	}
}

func (t *TestSuite) FindFirstContainerByImageName(ns string, wantedImages ...string) *coreapi.Container {
	var pods coreapi.PodList
	if err := t.Client.List(t.GetContext(), &pods, client.InNamespace(ns)); err != nil {
		t.Logf("FindFirstContainerByImageName: Failed to list pods in namespace %s: %v", ns, err)
		return nil
	}

	t.ListF(&pods, client.InNamespace(ns))
	for _, pod := range pods.Items {
		for _, container := range pod.Spec.Containers {
			_, imageGot, _ := SplitContainerFullName(container.Image)
			for _, imageWanted := range wantedImages {
				if strings.Contains(imageGot, imageWanted) {
					return container.DeepCopy()
				}
			}
		}
	}
	return nil
}

func (t *TestSuite) FnNamespaceName() string {
	defaultNamespace := "porch-fn-system"

	porchSvcKey := t.PorchServerServiceKey()

	container := t.FindFirstContainerByImageName(porchSvcKey.Namespace, "porch-server")
	if container != nil {
		for _, arg := range container.Args {
			if strings.Contains(arg, "pod-namespace") {
				elements := strings.Split(arg, "=")
				return elements[len(elements)-1]
			}
		}
		for _, command := range container.Command {
			if strings.Contains(command, "pod-namespace") {
				elements := strings.Split(command, "=")
				return elements[len(elements)-1]
			}
		}

	}

	return defaultNamespace
}

func (t *TestSuiteWithGit) AddSleepFunctionToPipeline(prKey client.ObjectKey, sleepDuration time.Duration) error {
	t.T().Helper()
	resources := &porchapi.PackageRevisionResources{}
	err := t.Client.Get(t.GetContext(), prKey, resources)
	if err != nil {
		return err
	}
	kptfile, err := kptfileko.NewFromPackage(resources.Spec.Resources)
	if err != nil {
		return err
	}

	err = kptfile.UpsertMutatorFunctions([]kptfilev1.Function{
		{
			Name:  "test-sleep",
			Image: "sleep",
			ConfigMap: map[string]string{
				"duration": sleepDuration.String(),
			},
		},
	}, -1)
	if err != nil {
		return err
	}

	err = kptfile.WriteToPackage(resources.Spec.Resources)
	if err != nil {
		return err
	}

	err = t.Client.Update(t.GetContext(), resources)
	if err != nil {
		return err
	}

	err = t.CheckRenderStatus(&resources.Status.RenderStatus)
	if err != nil {
		return err
	}

	return nil
}

func (t *TestSuite) CheckRenderStatus(rs *kptfilev1.RenderStatus) error {
	if rs.ErrorSummary != "" {
		return fmt.Errorf("failed to render package: %s", rs.ErrorSummary)
	}

	var errorDetails strings.Builder
	for _, step := range append(rs.MutationSteps, rs.ValidationSteps...) {
		if step.ExitCode != 0 {
			errorDetails.WriteString(fmt.Sprintf("\n  - Function %q failed with exit code %d. Stderr: %s", step.Image, step.ExitCode, step.Stderr))
		}
	}
	if errorDetails.Len() > 0 {
		return fmt.Errorf("render pipeline failed:%s", errorDetails.String())
	}

	return nil
}

// addMutator adds a mutator to the Kptfile pipeline of the resources (in-place)
func (t *TestSuite) AddMutator(resources *porchapi.PackageRevisionResources, image string, opts ...MutatorOption) {
	t.T().Helper()
	kptf, ok := resources.Spec.Resources[kptfilev1.KptFileName]
	if !ok {
		t.Fatalf("Kptfile not found in resources")
	}
	parsed := &kptfilev1.KptFile{}
	if err := yaml.Unmarshal([]byte(kptf), parsed); err != nil {
		t.Fatalf("Failed to unmarshal Kptfile: %v", err)
	}

	if parsed.Pipeline == nil {
		parsed.Pipeline = &kptfilev1.Pipeline{}
	}

	if parsed.Pipeline.Mutators == nil {
		parsed.Pipeline.Mutators = make([]kptfilev1.Function, 0, 1)
	}

	parsed.Pipeline.Mutators = append(parsed.Pipeline.Mutators, kptfilev1.Function{Image: image})
	mut := &parsed.Pipeline.Mutators[len(parsed.Pipeline.Mutators)-1]

	for _, opt := range opts {
		opt(mut)
	}

	marshalled, err := yaml.Marshal(parsed)
	if err != nil {
		t.Fatalf("Failed to marshal Kptfile: %v", err)
	}

	resources.Spec.Resources[kptfilev1.KptFileName] = string(marshalled)
}

func (t *TestSuite) AddResourceToPackage(resources *porchapi.PackageRevisionResources, filePath string, name string) {
	t.T().Helper()
	file, err := os.ReadFile(filePath)
	if err != nil {
		t.Fatalf("Failed to read file from %q: %v", filePath, err)
	}
	resources.Spec.Resources[name] = string(file)
}

func (t *TestSuite) CollectMetricsFromPods() *ParsedMetricsResults {
	results, err := CollectMetricsFromPods(t.T().Context(), t.KubeClient)
	t.Require().NoError(err, "failed to collect metrics from pods: %v", err)
	parsedResults, err := results.Parse()
	t.Require().NoError(err, "failed to parse collected metrics: %v", err)
	return parsedResults
}

func CollectMetricsFromPods(ctx context.Context, kubeClient kubernetes.Interface) (*MetricsCollectionResults, error) {
	podList, err := kubeClient.CoreV1().Pods("porch-system").List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, fmt.Errorf("failed to list pods in porch-system: %w", err)
	}
	if len(podList.Items) == 0 {
		return nil, fmt.Errorf("no pods found in porch-system namespace")
	}
	var porchServerPod *corev1.Pod
	var porchControllersPod *corev1.Pod
	var porchFunctionRunnerPod *corev1.Pod

	for _, pod := range podList.Items {
		if strings.HasPrefix(pod.Name, "porch-server") {
			porchServerPod = &pod
		}
		if strings.HasPrefix(pod.Name, "porch-controllers") {
			porchControllersPod = &pod
		}
		if strings.HasPrefix(pod.Name, "function-runner") {
			porchFunctionRunnerPod = &pod
		}
	}

	collectionResults := &MetricsCollectionResults{}

	functionPodList, err := kubeClient.CoreV1().Pods("porch-fn-system").List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, fmt.Errorf("failed to list pods in porch-fn-system: %w", err)
	}
	var functionPod *corev1.Pod
	if len(functionPodList.Items) > 0 {
		functionPod = &(functionPodList.Items[0])
	}

	if porchServerPod == nil || porchControllersPod == nil || porchFunctionRunnerPod == nil {
		return nil, fmt.Errorf("failed to find a required pod")
	}

	resp, err := kubeClient.CoreV1().Pods("porch-system").ProxyGet("", porchServerPod.Name, "9464", "metrics", nil).DoRaw(ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to get metrics for Porch server: %w", err)
	}
	collectionResults.PorchServerMetrics = string(resp)

	resp, err = kubeClient.CoreV1().Pods("porch-system").ProxyGet("", porchControllersPod.Name, "9464", "metrics", nil).DoRaw(ctx)

	if err != nil {
		return nil, fmt.Errorf("failed to get metrics for porch-controllers: %w", err)
	}
	collectionResults.PorchControllerMetrics = string(resp)

	resp, err = kubeClient.CoreV1().Pods("porch-system").ProxyGet("", porchFunctionRunnerPod.Name, "9464", "metrics", nil).DoRaw(ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to get metrics for function-runner: %w", err)
	}
	collectionResults.PorchFunctionRunnerMetrics = string(resp)

	if functionPod != nil {
		resp, err = kubeClient.CoreV1().Pods("porch-fn-system").ProxyGet("", functionPod.Name, "9464", "metrics", nil).DoRaw(ctx)
		if err != nil {
			return nil, fmt.Errorf("failed to get metrics for wrapper-server: %w", err)
		}
		collectionResults.PorchWrapperServerMetrics = string(resp)
	}

	return collectionResults, nil
}

func (t *TestSuite) TimingHelper(operationDescription string, toTime func(t *TestSuite)) {
	t.T().Helper()
	start := time.Now()

	defer func() {
		t.T().Helper()
		descForLog := func() string {
			if operationDescription != "" {
				return " to " + operationDescription
			}
			return ""
		}()
		t.Logf("took %v%s", time.Since(start), descForLog)
	}()

	toTime(t)
}

func RunInParallel(functions ...func() any) []any {
	var group sync.WaitGroup
	var mu sync.Mutex
	results := make([]any, len(functions))

	startSignal := make(chan struct{})

	for i, eachFunction := range functions {
		group.Add(1)
		go func(index int, fn func() any) {
			defer group.Done()

			<-startSignal

			var result any
			if reflect.TypeFor[func() any]().NumOut() == 0 {
				fn()
				result = nil
			} else {
				result = fn()
			}

			mu.Lock()
			results[index] = result
			mu.Unlock()
		}(i, eachFunction)
	}
	close(startSignal)

	group.Wait()
	return results
}

// forceDeletePkgRev drains an orphaned internal PackageRev CR by deleting it and
// clearing any finalizers. Idempotent; called each teardown poll until gone.
func (t *TestSuite) forceDeletePkgRev(ctx context.Context, pkgRev *configapi.PackageRev) {
	key := client.ObjectKeyFromObject(pkgRev)

	// Issue the delete first so a deletionTimestamp is set even if the object
	// currently has no finalizers.
	if err := t.Client.Delete(ctx, pkgRev); err != nil && !apierrors.IsNotFound(err) {
		t.Logf("failed to delete orphaned PackageRev %s/%s: %v", pkgRev.Namespace, pkgRev.Name, err)
	}

	// Clear finalizers so the pending deletion can complete. Retry on conflict
	// with a fresh read, since the object may be updated concurrently.
	for range 3 {
		if len(pkgRev.Finalizers) == 0 {
			return
		}
		t.Logf("clearing finalizers from orphaned PackageRev %s/%s", pkgRev.Namespace, pkgRev.Name)
		pkgRev.Finalizers = []string{}
		if err := t.Client.Update(ctx, pkgRev); err != nil {
			if apierrors.IsNotFound(err) {
				return
			}
			if apierrors.IsConflict(err) {
				if getErr := t.Client.Get(ctx, key, pkgRev); getErr != nil {
					if apierrors.IsNotFound(getErr) {
						return
					}
					continue
				}
				continue
			}
			t.Logf("failed to clear finalizers from PackageRev %s/%s: %v", pkgRev.Namespace, pkgRev.Name, err)
			return
		}
		return
	}
}

// renderSchedulerLogTailLines is the number of log lines fetched when inspecting the render
const renderSchedulerLogTailLines = int64(20000)

// podLogs returns the last tailLines log lines for the named pod in the porch system namespace.
func (t *TestSuite) podLogs(podName string, tailLines int64) string {
	t.T().Helper()
	req := t.KubeClient.CoreV1().Pods(t.PorchSystemNs).GetLogs(podName, &corev1.PodLogOptions{TailLines: &tailLines})
	stream, err := req.Stream(t.GetContext())
	t.Require().NoError(err, "failed to retrieve log stream for pod %q", podName)
	defer stream.Close()
	var buf bytes.Buffer
	_, err = io.Copy(&buf, stream)
	t.Require().NoError(err, "failed to read log stream for pod %q", podName)
	return buf.String()
}

// PorchServerLogs returns recent porch-server logs from every porch-server pod.
func (t *TestSuite) PorchServerLogs() string {
	t.T().Helper()
	var pods corev1.PodList
	t.ListF(&pods, client.InNamespace(t.PorchSystemNs))
	var buf bytes.Buffer
	for _, pod := range pods.Items {
		for _, container := range pod.Spec.Containers {
			_, image, _ := SplitContainerFullName(container.Image)
			if strings.Contains(image, "porch-server") {
				buf.WriteString(t.podLogs(pod.Name, renderSchedulerLogTailLines))
				break
			}
		}
	}
	return buf.String()
}

// RenderSchedulerCounts holds render-scheduler log counts for a specific package revision.
type RenderSchedulerCounts struct {
	Scheduling int
	Cancelling int
}

// RenderSchedulerSnapshot captures the current render scheduler log counts for prName.
// Call before an operation, then pass the result to AssertNoAdditionalRenderScheduled.
func (t *TestSuite) RenderSchedulerSnapshot(prName string) RenderSchedulerCounts {
	t.T().Helper()
	logs := t.PorchServerLogs()
	return RenderSchedulerCounts{
		Scheduling: strings.Count(logs, fmt.Sprintf("Scheduling render for %q", prName)),
		Cancelling: strings.Count(logs, fmt.Sprintf("Cancelling ongoing render for %q", prName)),
	}
}

// AssertNoAdditionalRenderScheduled verifies that no new render was scheduled and no ongoing
// render was cancelled for prName since the baseline snapshot was taken.
func (t *TestSuite) AssertNoAdditionalRenderScheduled(prName string, baseline RenderSchedulerCounts) {
	t.T().Helper()
	logs := t.PorchServerLogs()
	scheduling := strings.Count(logs, fmt.Sprintf("Scheduling render for %q", prName))
	cancelling := strings.Count(logs, fmt.Sprintf("Cancelling ongoing render for %q", prName))
	t.Equal(baseline.Scheduling, scheduling, "metadata-only update must not schedule a new render")
	t.Equal(baseline.Cancelling, cancelling, "metadata-only update must not cancel the ongoing render")
}
