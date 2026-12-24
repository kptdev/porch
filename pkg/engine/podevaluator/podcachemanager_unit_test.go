// Copyright 2025-2026 The kpt Authors
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package podevaluator

import (
	"fmt"
	"net"
	"os"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kptdev/kpt/api/runneroptions"
	configapi "github.com/kptdev/porch/api/porchconfig/v1alpha1"
	fnconf "github.com/kptdev/porch/controllers/functionconfigs"
	imageutil "github.com/kptdev/porch/pkg/util/image"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

// makePodInfoWithLoad creates a functionPodInfo with the specified concurrent evaluation count.
func makePodInfoWithLoad(load int32) functionPodInfo {
	counter := &atomic.Int32{}
	counter.Store(load)
	return functionPodInfo{
		concurrentEvaluations: counter,
		lastActivity:          time.Now(),
		waitlist:              []chan<- *connectionResponse{},
	}
}

// makeReadyPodInfo creates a functionPodInfo with podData, for testing functions that require a ready pod.
func makeReadyPodInfo(image string, podKey, serviceKey client.ObjectKey, grpcConn *grpc.ClientConn, load int32) functionPodInfo {
	counter := &atomic.Int32{}
	counter.Store(load)
	return functionPodInfo{
		podData: &podData{
			image:          image,
			podKey:         &podKey,
			serviceKey:     &serviceKey,
			grpcConnection: grpcConn,
		},
		concurrentEvaluations: counter,
		lastActivity:          time.Now(),
		waitlist:              []chan<- *connectionResponse{},
	}
}

func TestFindBestPod(t *testing.T) {
	pcm := &podCacheManager{}

	tests := []struct {
		name             string
		fn               *functionInfo
		expectedIdx      int
		expectedWaitlist int
	}{
		{
			name:             "nil function info returns -1",
			fn:               nil,
			expectedIdx:      -1,
			expectedWaitlist: 0,
		},
		{
			name:             "empty pods returns -1",
			fn:               &functionInfo{pods: []functionPodInfo{}},
			expectedIdx:      -1,
			expectedWaitlist: 0,
		},
		{
			name: "single pod with no load",
			fn: &functionInfo{pods: []functionPodInfo{
				makePodInfoWithLoad(0),
			}},
			expectedIdx:      0,
			expectedWaitlist: 0,
		},
		{
			name: "single pod with load",
			fn: &functionInfo{pods: []functionPodInfo{
				makePodInfoWithLoad(5),
			}},
			expectedIdx:      0,
			expectedWaitlist: 5,
		},
		{
			name: "multiple pods selects least loaded",
			fn: &functionInfo{pods: []functionPodInfo{
				makePodInfoWithLoad(5),
				makePodInfoWithLoad(1),
				makePodInfoWithLoad(8),
			}},
			expectedIdx:      1,
			expectedWaitlist: 1,
		},
		{
			name: "multiple pods with equal load selects first",
			fn: &functionInfo{pods: []functionPodInfo{
				makePodInfoWithLoad(3),
				makePodInfoWithLoad(3),
				makePodInfoWithLoad(3),
			}},
			expectedIdx:      0,
			expectedWaitlist: 3,
		},
		{
			name: "last pod is least loaded",
			fn: &functionInfo{pods: []functionPodInfo{
				makePodInfoWithLoad(10),
				makePodInfoWithLoad(7),
				makePodInfoWithLoad(2),
			}},
			expectedIdx:      2,
			expectedWaitlist: 2,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			idx, waitlist := pcm.findBestPod(tt.fn)
			assert.Equal(t, tt.expectedIdx, idx)
			assert.Equal(t, tt.expectedWaitlist, waitlist)
		})
	}
}

func makeFunctionConfig(name string, ttl time.Duration, maxWaitlistLength, maxParallelPodsPerFunction int) *configapi.FunctionConfig {
	return &configapi.FunctionConfig{
		Spec: configapi.FunctionConfigSpec{
			Image: name,
			Prefixes: []string{
				"",
				runneroptions.GHCRImagePrefix,
			},
			PodExecutor: &configapi.PodExecutorConfig{
				Tags:                    []string{"*"},
				TimeToLive:              metav1.Duration{Duration: ttl},
				MaxParallelExecutions:   maxParallelPodsPerFunction,
				PreferredMaxQueueLength: maxWaitlistLength,
			},
		},
	}
}

func TestGetParamsForImage(t *testing.T) {
	functionConfigStore := fnconf.NewFunctionConfigStore(runneroptions.GHCRImagePrefix)
	functionConfigStore.UpsertFunctionConfig("full-override", makeFunctionConfig(
		"full-override",
		5*time.Minute,
		10,
		5,
	))
	functionConfigStore.UpsertFunctionConfig("partial-override", makeFunctionConfig(
		"partial-override",
		3*time.Minute,
		0,
		0,
	))
	functionConfigStore.UpsertFunctionConfig("zero-ttl", makeFunctionConfig(
		"zero-ttl",
		0,
		1,
		1,
	))
	rangeLimited := makeFunctionConfig("range-limited", 7*time.Minute, 4, 2)
	rangeLimited.Spec.PodExecutor.Tags = []string{"~0.4"}
	functionConfigStore.UpsertFunctionConfig("range-limited", rangeLimited)
	pcm := &podCacheManager{
		podTTL:                     10 * time.Minute,
		maxWaitlistLength:          2,
		maxParallelPodsPerFunction: 3,
		functionConfigMap:          functionConfigStore,
	}

	tests := []struct {
		name             string
		image            string
		expectedTTL      time.Duration
		expectedWaitlist int
		expectedMaxPods  int
	}{
		{
			name:             "full override from configMap",
			image:            "full-override",
			expectedTTL:      5 * time.Minute,
			expectedWaitlist: 10,
			expectedMaxPods:  5,
		},
		{
			name:             "partial override falls back to defaults for zero values",
			image:            "partial-override",
			expectedTTL:      3 * time.Minute,
			expectedWaitlist: 2, // default
			expectedMaxPods:  3, // default
		},
		{
			name:             "zero TTL falls back to default TTL",
			image:            "zero-ttl",
			expectedTTL:      10 * time.Minute, // default
			expectedWaitlist: 1,
			expectedMaxPods:  1,
		},
		{
			name:             "image not in configMap uses all defaults",
			image:            "unknown-image",
			expectedTTL:      10 * time.Minute,
			expectedWaitlist: 2,
			expectedMaxPods:  3,
		},
		{
			name:             "tag outside podExecutor constraints uses defaults",
			image:            "range-limited:v0.1.0",
			expectedTTL:      10 * time.Minute,
			expectedWaitlist: 2,
			expectedMaxPods:  3,
		},
		{
			name:             "tag inside podExecutor constraints uses overrides",
			image:            "range-limited:v0.4.2",
			expectedTTL:      7 * time.Minute,
			expectedWaitlist: 4,
			expectedMaxPods:  2,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ttl, maxWaitlist, maxPods := pcm.getParamsForImage(tt.image)
			assert.Equal(t, tt.expectedTTL, ttl)
			assert.Equal(t, tt.expectedWaitlist, maxWaitlist)
			assert.Equal(t, tt.expectedMaxPods, maxPods)
		})
	}
}

func TestNewPodInfo(t *testing.T) {
	t.Run("nil channel creates pod with empty waitlist", func(t *testing.T) {
		pod := NewPodInfo(nil)
		assert.Nil(t, pod.podData)
		assert.Empty(t, pod.waitlist)
		assert.Equal(t, int32(0), pod.concurrentEvaluations.Load())
	})

	t.Run("non-nil channel adds to waitlist and increments counter", func(t *testing.T) {
		ch := make(chan *connectionResponse, 1)
		pod := NewPodInfo(ch)
		assert.Nil(t, pod.podData)
		assert.Len(t, pod.waitlist, 1)
		assert.Equal(t, int32(1), pod.concurrentEvaluations.Load())
	})
}

func TestSendResponse(t *testing.T) {
	t.Run("sends error when err is not nil", func(t *testing.T) {
		pod := &functionPodInfo{
			podData:               &podData{image: "test"},
			concurrentEvaluations: &atomic.Int32{},
		}
		ch := make(chan *connectionResponse, 1)
		testErr := fmt.Errorf("test error")

		pod.SendResponse(ch, testErr)

		resp := <-ch
		assert.Error(t, resp.err)
		assert.Equal(t, "test error", resp.err.Error())
	})

	t.Run("sends error when podData is nil", func(t *testing.T) {
		pod := &functionPodInfo{
			podData:               nil,
			concurrentEvaluations: &atomic.Int32{},
		}
		ch := make(chan *connectionResponse, 1)

		pod.SendResponse(ch, nil)

		resp := <-ch
		assert.Error(t, resp.err)
		assert.Contains(t, resp.err.Error(), "pod is not ready")
	})

	t.Run("sends success with podData", func(t *testing.T) {
		conn, err := grpc.NewClient("localhost:9446", grpc.WithTransportCredentials(insecure.NewCredentials()))
		require.NoError(t, err)

		podKey := client.ObjectKey{Name: "test-pod", Namespace: "test-ns"}
		serviceKey := client.ObjectKey{Name: "test-svc", Namespace: "test-ns"}
		pod := &functionPodInfo{
			podData: &podData{
				image:          "test-image",
				grpcConnection: conn,
				podKey:         &podKey,
				serviceKey:     &serviceKey,
			},
			concurrentEvaluations: &atomic.Int32{},
		}
		ch := make(chan *connectionResponse, 1)

		pod.SendResponse(ch, nil)

		resp := <-ch
		assert.NoError(t, resp.err)
		assert.Equal(t, "test-image", resp.podData.image)
		assert.NotNil(t, resp.grpcConnection)
		assert.NotNil(t, resp.concurrentEvaluations)
	})
}

func TestWaitlistLen(t *testing.T) {
	counter := &atomic.Int32{}
	counter.Store(7)
	pod := functionPodInfo{
		concurrentEvaluations: counter,
	}
	assert.Equal(t, 7, pod.WaitlistLen())

	counter.Store(0)
	assert.Equal(t, 0, pod.WaitlistLen())
}

func TestFunctionInfo(t *testing.T) {
	pcm := &podCacheManager{
		functions: map[string]*functionInfo{},
	}

	t.Run("creates new entry for unknown image", func(t *testing.T) {
		fn := pcm.FunctionInfo("new-image")
		assert.NotNil(t, fn)
		assert.Empty(t, fn.pods)
		// Verify it was stored in the map
		stored, ok := pcm.functions["new-image"]
		assert.True(t, ok)
		assert.Equal(t, fn, stored)
	})

	t.Run("returns existing entry for known image", func(t *testing.T) {
		existing := &functionInfo{pods: []functionPodInfo{makePodInfoWithLoad(1)}}
		pcm.functions["existing-image"] = existing

		fn := pcm.FunctionInfo("existing-image")
		assert.Equal(t, existing, fn)
		assert.Len(t, fn.pods, 1)
	})
}

func TestWarmupCache(t *testing.T) {
	defaultPrefix := runneroptions.GHCRImagePrefix

	t.Run("empty store reserves no pods", func(t *testing.T) {
		pcm, _ := newWarmupTestPCM(fnconf.NewFunctionConfigStore(defaultPrefix))

		err := pcm.warmupCache(defaultPrefix)

		require.NoError(t, err)
		assert.Empty(t, pcm.functions)
	})

	t.Run("skips configs that cannot be warmed", func(t *testing.T) {
		store := fnconf.NewFunctionConfigStore(defaultPrefix)
		store.UpsertFunctionConfig("go-only", &configapi.FunctionConfig{
			Spec: configapi.FunctionConfigSpec{
				Image:      "go-only",
				GoExecutor: &configapi.GoExecutorConfig{Tags: []string{"v1"}},
			},
		})
		store.UpsertFunctionConfig("empty-tags", &configapi.FunctionConfig{
			Spec: configapi.FunctionConfigSpec{
				Image:       "empty-tags",
				PodExecutor: &configapi.PodExecutorConfig{Tags: []string{}},
			},
		})
		pcm, _ := newWarmupTestPCM(store)

		err := pcm.warmupCache(defaultPrefix)

		require.NoError(t, err)
		assert.Empty(t, pcm.functions)
	})

	t.Run("reserves one placeholder using the default prefix", func(t *testing.T) {
		image := imageutil.Join(defaultPrefix, "set-namespace:v0.4.1")
		store := fnconf.NewFunctionConfigStore(defaultPrefix)
		store.UpsertFunctionConfig("set-namespace", warmupPodExecutorConfig("set-namespace", []string{""}, []string{"v0.4.1"}))
		pcm, readyCh := newWarmupTestPCM(store)
		storeWarmupImageMetadata(pcm, image)

		err := pcm.warmupCache(defaultPrefix)

		require.NoError(t, err)
		require.Contains(t, pcm.functions, image)
		assert.Len(t, pcm.functions[image].pods, 1)
		assert.Nil(t, pcm.functions[image].pods[0].podData)
		waitForWarmupClients(t, readyCh, 1)
	})

	t.Run("reserves one placeholder using the first configured prefix", func(t *testing.T) {
		customPrefix := "example.com/catalog"
		image := imageutil.Join(customPrefix, "apply-setters:v0.2.2")
		store := fnconf.NewFunctionConfigStore(defaultPrefix)
		store.UpsertFunctionConfig("apply-setters", warmupPodExecutorConfig("apply-setters", []string{customPrefix}, []string{"v0.2.2"}))
		pcm, readyCh := newWarmupTestPCM(store)
		storeWarmupImageMetadata(pcm, image)

		err := pcm.warmupCache(defaultPrefix)

		require.NoError(t, err)
		require.Contains(t, pcm.functions, image)
		assert.NotContains(t, pcm.functions, imageutil.Join(defaultPrefix, "apply-setters:v0.2.2"))
		waitForWarmupClients(t, readyCh, 1)
	})

	t.Run("uses the first prefix without a glob", func(t *testing.T) {
		literalPrefix := "example.com/catalog"
		image := imageutil.Join(literalPrefix, "apply-setters:v0.2.2")
		store := fnconf.NewFunctionConfigStore(defaultPrefix)
		store.UpsertFunctionConfig("apply-setters", warmupPodExecutorConfig("apply-setters", []string{"repo-*.example.com/catalog", literalPrefix, ""}, []string{"v0.2.2"}))
		pcm, readyCh := newWarmupTestPCM(store)
		storeWarmupImageMetadata(pcm, image)

		err := pcm.warmupCache(defaultPrefix)

		require.NoError(t, err)
		assert.Len(t, pcm.functions, 1)
		require.Contains(t, pcm.functions, image)
		waitForWarmupClients(t, readyCh, 1)
	})

	t.Run("skips configs whose prefixes are all globs", func(t *testing.T) {
		store := fnconf.NewFunctionConfigStore(defaultPrefix)
		store.UpsertFunctionConfig("apply-setters", warmupPodExecutorConfig("apply-setters", []string{"repo-*.example.com/catalog"}, []string{"v0.2.2"}))
		pcm, _ := newWarmupTestPCM(store)

		err := pcm.warmupCache(defaultPrefix)

		require.NoError(t, err)
		assert.Empty(t, pcm.functions)
	})

	t.Run("leaves the repository untagged when the first tag is empty", func(t *testing.T) {
		image := imageutil.Join(defaultPrefix, "starlark")
		store := fnconf.NewFunctionConfigStore(defaultPrefix)
		store.UpsertFunctionConfig("starlark", warmupPodExecutorConfig("starlark", nil, []string{""}))
		pcm, readyCh := newWarmupTestPCM(store)
		storeWarmupImageMetadata(pcm, image)

		err := pcm.warmupCache(defaultPrefix)

		require.NoError(t, err)
		require.Contains(t, pcm.functions, image)
		select {
		case resp := <-readyCh:
			if resp.err != nil {
				require.NotContains(t, resp.err.Error(), "unable to get the entrypoint")
			}
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for warmup pod client")
		}

		var pods corev1.PodList
		require.NoError(t, pcm.podManager.kubeClient.List(t.Context(), &pods))
		require.Len(t, pods.Items, 1)
		var functionImage string
		for _, container := range pods.Items[0].Spec.Containers {
			if container.Name == functionContainerName {
				functionImage = container.Image
			}
		}
		require.Equal(t, image, functionImage)
	})

	t.Run("does not reserve a second pod when the image is already cached", func(t *testing.T) {
		image := imageutil.Join(defaultPrefix, "set-namespace:v0.4.1")
		store := fnconf.NewFunctionConfigStore(defaultPrefix)
		store.UpsertFunctionConfig("set-namespace", warmupPodExecutorConfig("set-namespace", []string{""}, []string{"v0.4.1"}))
		pcm, readyCh := newWarmupTestPCM(store)
		existing := NewPodInfo(nil)
		pcm.functions[image] = &functionInfo{pods: []functionPodInfo{existing}}

		err := pcm.warmupCache(defaultPrefix)

		require.NoError(t, err)
		require.Len(t, pcm.functions[image].pods, 1)
		assert.Same(t, existing.concurrentEvaluations, pcm.functions[image].pods[0].concurrentEvaluations)
		assert.Empty(t, readyCh)
	})

	t.Run("starts a background client when the store lookup by image misses", func(t *testing.T) {
		image := imageutil.Join(defaultPrefix, "set-annotations:v0.1.4")
		store := fnconf.NewFunctionConfigStore(defaultPrefix)
		store.UpsertFunctionConfig("other-name", warmupPodExecutorConfig("set-annotations", []string{""}, []string{"v0.1.4"}))
		pcm, readyCh := newWarmupTestPCM(store)
		storeWarmupImageMetadata(pcm, image)

		err := pcm.warmupCache(defaultPrefix)

		require.NoError(t, err)
		require.Contains(t, pcm.functions, image)
		waitForWarmupClients(t, readyCh, 1)
	})

	t.Run("reserves a placeholder for each warmable config", func(t *testing.T) {
		first := imageutil.Join(defaultPrefix, "set-namespace:v0.4.1")
		second := imageutil.Join(defaultPrefix, "apply-replacements:v0.1.1")
		store := fnconf.NewFunctionConfigStore(defaultPrefix)
		store.UpsertFunctionConfig("set-namespace", warmupPodExecutorConfig("set-namespace", []string{""}, []string{"v0.4.1"}))
		store.UpsertFunctionConfig("apply-replacements", warmupPodExecutorConfig("apply-replacements", []string{""}, []string{"v0.1.1"}))
		pcm, readyCh := newWarmupTestPCM(store)
		storeWarmupImageMetadata(pcm, first)
		storeWarmupImageMetadata(pcm, second)

		err := pcm.warmupCache(defaultPrefix)

		require.NoError(t, err)
		assert.Len(t, pcm.functions, 2)
		require.Contains(t, pcm.functions, first)
		require.Contains(t, pcm.functions, second)
		waitForWarmupClients(t, readyCh, 2)
	})
}

func TestRemoveUnhealthyPods(t *testing.T) {
	const testNs = "test-ns"

	t.Run("nil function info is no-op", func(t *testing.T) {
		pcm := &podCacheManager{
			podTTL:            10 * time.Minute,
			functionConfigMap: fnconf.NewFunctionConfigStore(runneroptions.GHCRImagePrefix),
			podManager: &podManager{
				kubeClient: fake.NewClientBuilder().Build(),
			},
		}
		// Should not panic
		pcm.removeUnhealthyPods(nil, false)
	})

	t.Run("pod under creation (nil podData) is kept", func(t *testing.T) {
		pcm := &podCacheManager{
			podTTL:            10 * time.Minute,
			functionConfigMap: fnconf.NewFunctionConfigStore(runneroptions.GHCRImagePrefix),
			podManager: &podManager{
				kubeClient: fake.NewClientBuilder().Build(),
			},
		}
		fn := &functionInfo{
			pods: []functionPodInfo{
				{
					podData:               nil, // under creation
					concurrentEvaluations: &atomic.Int32{},
				},
			},
		}
		pcm.removeUnhealthyPods(fn, false)
		assert.Len(t, fn.pods, 1, "pod under creation should be kept")
	})

	t.Run("pod not found in k8s is removed", func(t *testing.T) {
		// Pod exists in cache but NOT in fake k8s client
		podKey := client.ObjectKey{Name: "gone-pod", Namespace: testNs}
		serviceKey := client.ObjectKey{Name: "gone-svc", Namespace: testNs}
		serviceUrl := serviceKey.Name + "." + serviceKey.Namespace + serviceDnsNameSuffix
		address := net.JoinHostPort(serviceUrl, defaultWrapperServerPort)
		conn, _ := grpc.NewClient(address, grpc.WithTransportCredentials(insecure.NewCredentials()))

		pcm := &podCacheManager{
			podTTL:            10 * time.Minute,
			functionConfigMap: fnconf.NewFunctionConfigStore(runneroptions.GHCRImagePrefix),
			podManager: &podManager{
				kubeClient: fake.NewClientBuilder().Build(), // empty - no pods
				namespace:  testNs,
			},
		}
		fn := &functionInfo{
			pods: []functionPodInfo{
				makeReadyPodInfo("test-image", podKey, serviceKey, conn, 0),
			},
		}
		pcm.removeUnhealthyPods(fn, false)
		assert.Empty(t, fn.pods, "pod not found in k8s should be removed")
	})

	t.Run("pod in Failed state is removed", func(t *testing.T) {
		podKey := client.ObjectKey{Name: "failed-pod", Namespace: testNs}
		serviceKey := client.ObjectKey{Name: "failed-svc", Namespace: testNs}
		serviceUrl := serviceKey.Name + "." + serviceKey.Namespace + serviceDnsNameSuffix
		address := net.JoinHostPort(serviceUrl, defaultWrapperServerPort)
		conn, _ := grpc.NewClient(address, grpc.WithTransportCredentials(insecure.NewCredentials()))

		k8sPod := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Name: "failed-pod", Namespace: testNs},
			Status:     corev1.PodStatus{Phase: corev1.PodFailed},
		}
		k8sSvc := &corev1.Service{
			ObjectMeta: metav1.ObjectMeta{Name: "failed-svc", Namespace: testNs},
		}

		pcm := &podCacheManager{
			podTTL:            10 * time.Minute,
			functionConfigMap: fnconf.NewFunctionConfigStore(runneroptions.GHCRImagePrefix),
			podManager: &podManager{
				kubeClient: fake.NewClientBuilder().WithObjects(k8sPod, k8sSvc).Build(),
				namespace:  testNs,
			},
		}
		fn := &functionInfo{
			pods: []functionPodInfo{
				makeReadyPodInfo("test-image", podKey, serviceKey, conn, 0),
			},
		}
		pcm.removeUnhealthyPods(fn, false)
		assert.Empty(t, fn.pods, "pod in Failed state should be removed")
	})

	t.Run("healthy pod is kept", func(t *testing.T) {
		podKey := client.ObjectKey{Name: "healthy-pod", Namespace: testNs}
		serviceKey := client.ObjectKey{Name: "healthy-svc", Namespace: testNs}
		serviceUrl := serviceKey.Name + "." + serviceKey.Namespace + serviceDnsNameSuffix
		address := net.JoinHostPort(serviceUrl, defaultWrapperServerPort)
		conn, _ := grpc.NewClient(address, grpc.WithTransportCredentials(insecure.NewCredentials()))

		k8sPod := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Name: "healthy-pod", Namespace: testNs},
			Status:     corev1.PodStatus{Phase: corev1.PodRunning},
		}
		k8sSvc := &corev1.Service{
			ObjectMeta: metav1.ObjectMeta{Name: "healthy-svc", Namespace: testNs},
		}

		pcm := &podCacheManager{
			podTTL:            10 * time.Minute,
			functionConfigMap: fnconf.NewFunctionConfigStore(runneroptions.GHCRImagePrefix),
			podManager: &podManager{
				kubeClient: fake.NewClientBuilder().WithObjects(k8sPod, k8sSvc).Build(),
				namespace:  testNs,
			},
		}
		fn := &functionInfo{
			pods: []functionPodInfo{
				makeReadyPodInfo("test-image", podKey, serviceKey, conn, 0),
			},
		}
		pcm.removeUnhealthyPods(fn, false)
		assert.Len(t, fn.pods, 1, "healthy pod should be kept")
	})

	t.Run("idle pod past TTL removed when removeIdle is true", func(t *testing.T) {
		podKey := client.ObjectKey{Name: "idle-pod", Namespace: testNs}
		serviceKey := client.ObjectKey{Name: "idle-svc", Namespace: testNs}
		serviceUrl := serviceKey.Name + "." + serviceKey.Namespace + serviceDnsNameSuffix
		address := net.JoinHostPort(serviceUrl, defaultWrapperServerPort)
		conn, _ := grpc.NewClient(address, grpc.WithTransportCredentials(insecure.NewCredentials()))

		k8sPod := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Name: "idle-pod", Namespace: testNs},
			Status:     corev1.PodStatus{Phase: corev1.PodRunning},
		}
		k8sSvc := &corev1.Service{
			ObjectMeta: metav1.ObjectMeta{Name: "idle-svc", Namespace: testNs},
		}

		pcm := &podCacheManager{
			podTTL:            10 * time.Minute,
			functionConfigMap: fnconf.NewFunctionConfigStore(runneroptions.GHCRImagePrefix),
			podManager: &podManager{
				kubeClient: fake.NewClientBuilder().WithObjects(k8sPod, k8sSvc).Build(),
				namespace:  testNs,
			},
		}

		podInfo := makeReadyPodInfo("test-image", podKey, serviceKey, conn, 0)
		podInfo.lastActivity = time.Now().Add(-15 * time.Minute) // past TTL
		fn := &functionInfo{pods: []functionPodInfo{podInfo}}

		pcm.removeUnhealthyPods(fn, true)
		assert.Empty(t, fn.pods, "idle pod past TTL should be removed when removeIdle=true")
	})

	t.Run("idle pod past TTL kept when removeIdle is false", func(t *testing.T) {
		podKey := client.ObjectKey{Name: "idle-pod2", Namespace: testNs}
		serviceKey := client.ObjectKey{Name: "idle-svc2", Namespace: testNs}
		serviceUrl := serviceKey.Name + "." + serviceKey.Namespace + serviceDnsNameSuffix
		address := net.JoinHostPort(serviceUrl, defaultWrapperServerPort)
		conn, _ := grpc.NewClient(address, grpc.WithTransportCredentials(insecure.NewCredentials()))

		k8sPod := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Name: "idle-pod2", Namespace: testNs},
			Status:     corev1.PodStatus{Phase: corev1.PodRunning},
		}
		k8sSvc := &corev1.Service{
			ObjectMeta: metav1.ObjectMeta{Name: "idle-svc2", Namespace: testNs},
		}

		pcm := &podCacheManager{
			podTTL:            10 * time.Minute,
			functionConfigMap: fnconf.NewFunctionConfigStore(runneroptions.GHCRImagePrefix),
			podManager: &podManager{
				kubeClient: fake.NewClientBuilder().WithObjects(k8sPod, k8sSvc).Build(),
				namespace:  testNs,
			},
		}

		podInfo := makeReadyPodInfo("test-image", podKey, serviceKey, conn, 0)
		podInfo.lastActivity = time.Now().Add(-15 * time.Minute) // past TTL
		fn := &functionInfo{pods: []functionPodInfo{podInfo}}

		pcm.removeUnhealthyPods(fn, false)
		assert.Len(t, fn.pods, 1, "idle pod past TTL should be kept when removeIdle=false")
	})
}

func TestGarbageCollectorUnit(t *testing.T) {
	const testNs = "test-ns"

	podKey := client.ObjectKey{Name: "gc-pod", Namespace: testNs}
	serviceKey := client.ObjectKey{Name: "gc-svc", Namespace: testNs}
	serviceUrl := serviceKey.Name + "." + serviceKey.Namespace + serviceDnsNameSuffix
	address := net.JoinHostPort(serviceUrl, defaultWrapperServerPort)
	conn, _ := grpc.NewClient(address, grpc.WithTransportCredentials(insecure.NewCredentials()))

	k8sPod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "gc-pod", Namespace: testNs},
		Status:     corev1.PodStatus{Phase: corev1.PodRunning},
	}
	k8sSvc := &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{Name: "gc-svc", Namespace: testNs},
	}

	t.Run("removes empty function entries from map", func(t *testing.T) {
		pcm := &podCacheManager{
			podTTL:            1 * time.Minute,
			functionConfigMap: fnconf.NewFunctionConfigStore(runneroptions.GHCRImagePrefix),
			podManager: &podManager{
				kubeClient: fake.NewClientBuilder().WithObjects(k8sPod, k8sSvc).Build(),
				namespace:  testNs,
			},
			functions: map[string]*functionInfo{
				"expired-image": {
					pods: []functionPodInfo{
						func() functionPodInfo {
							p := makeReadyPodInfo("expired-image", podKey, serviceKey, conn, 0)
							p.lastActivity = time.Now().Add(-5 * time.Minute)
							return p
						}(),
					},
				},
			},
		}

		pcm.garbageCollector()
		// Allow background deletion goroutines to execute
		time.Sleep(100 * time.Millisecond)

		assert.Empty(t, pcm.functions, "expired function entry should be removed from map")
	})
}

func TestRedistributeLoad(t *testing.T) {
	const testNs = "test-ns"

	t.Run("redistributes connections to available pods", func(t *testing.T) {
		podKey := client.ObjectKey{Name: "redist-pod", Namespace: testNs}
		serviceKey := client.ObjectKey{Name: "redist-svc", Namespace: testNs}
		serviceUrl := serviceKey.Name + "." + serviceKey.Namespace + serviceDnsNameSuffix
		address := net.JoinHostPort(serviceUrl, defaultWrapperServerPort)
		conn, _ := grpc.NewClient(address, grpc.WithTransportCredentials(insecure.NewCredentials()))

		k8sPod := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Name: "redist-pod", Namespace: testNs},
			Status:     corev1.PodStatus{Phase: corev1.PodRunning},
		}
		k8sSvc := &corev1.Service{
			ObjectMeta: metav1.ObjectMeta{Name: "redist-svc", Namespace: testNs},
		}

		pcm := &podCacheManager{
			podTTL:            10 * time.Minute,
			functionConfigMap: fnconf.NewFunctionConfigStore(runneroptions.GHCRImagePrefix),
			podManager: &podManager{
				kubeClient: fake.NewClientBuilder().WithObjects(k8sPod, k8sSvc).Build(),
				namespace:  testNs,
			},
			functions: map[string]*functionInfo{},
		}

		readyPod := makeReadyPodInfo("test-image", podKey, serviceKey, conn, 0)
		fn := &functionInfo{pods: []functionPodInfo{readyPod}}
		pcm.functions["test-image"] = fn

		// Create connection channels to redistribute
		ch1 := make(chan *connectionResponse, 1)
		ch2 := make(chan *connectionResponse, 1)

		result := pcm.redistributeLoad("test-image", fn, []chan<- *connectionResponse{ch1, ch2})
		assert.True(t, result, "should redistribute successfully")

		// Both channels should receive responses
		resp1 := <-ch1
		assert.NoError(t, resp1.err)
		resp2 := <-ch2
		assert.NoError(t, resp2.err)
	})

	t.Run("returns false when no pods available", func(t *testing.T) {
		pcm := &podCacheManager{
			podTTL:            10 * time.Minute,
			functionConfigMap: fnconf.NewFunctionConfigStore(runneroptions.GHCRImagePrefix),
			podManager: &podManager{
				kubeClient: fake.NewClientBuilder().Build(),
				namespace:  testNs,
			},
			functions: map[string]*functionInfo{},
		}
		fn := &functionInfo{pods: []functionPodInfo{}}
		pcm.functions["empty-image"] = fn

		ch := make(chan *connectionResponse, 1)
		result := pcm.redistributeLoad("empty-image", fn, []chan<- *connectionResponse{ch})
		assert.False(t, result, "should return false with no pods")
	})
}

func TestDeletePodWithServiceInBackgroundByObjectKey(t *testing.T) {
	t.Run("deletes both pod and service", func(t *testing.T) {
		k8sPod := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Name: "pd-pod", Namespace: "test-ns"},
		}
		k8sSvc := &corev1.Service{
			ObjectMeta: metav1.ObjectMeta{Name: "pd-svc", Namespace: "test-ns"},
		}
		kubeClient := fake.NewClientBuilder().WithObjects(k8sPod, k8sSvc).Build()
		pcm := &podCacheManager{
			podManager: &podManager{
				kubeClient: kubeClient,
			},
		}

		podKey := client.ObjectKeyFromObject(k8sPod)
		serviceKey := client.ObjectKeyFromObject(k8sSvc)
		pd := podData{
			podKey:     &podKey,
			serviceKey: &serviceKey,
		}

		pcm.DeletePodWithServiceInBackgroundByObjectKey(pd)
		time.Sleep(200 * time.Millisecond)

		var pod corev1.Pod
		err := kubeClient.Get(t.Context(), podKey, &pod)
		assert.Error(t, err, "pod should be deleted")

		var svc corev1.Service
		err = kubeClient.Get(t.Context(), serviceKey, &svc)
		assert.Error(t, err, "service should be deleted")
	})

	t.Run("handles nil keys gracefully", func(t *testing.T) {
		pcm := &podCacheManager{
			podManager: &podManager{
				kubeClient: fake.NewClientBuilder().Build(),
			},
		}
		pd := podData{
			podKey:     nil,
			serviceKey: nil,
		}
		// Should not panic
		pcm.DeletePodWithServiceInBackgroundByObjectKey(pd)
		time.Sleep(50 * time.Millisecond)
	})
}

func TestDeletePodAndWait(t *testing.T) {
	t.Run("deletes pod and waits for removal", func(t *testing.T) {
		k8sPod := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Name: "wait-pod", Namespace: "test-ns"},
		}
		kubeClient := fake.NewClientBuilder().WithObjects(k8sPod).Build()
		pcm := &podCacheManager{
			podManager: &podManager{
				kubeClient:      kubeClient,
				namespace:       "test-ns",
				podReadyTimeout: 5 * time.Second,
			},
		}

		err := pcm.deletePodAndWait(k8sPod)
		assert.NoError(t, err)

		var pod corev1.Pod
		getErr := kubeClient.Get(t.Context(), client.ObjectKeyFromObject(k8sPod), &pod)
		assert.Error(t, getErr, "pod should be deleted")
	})
}

func TestEnsureCustomAuthSecret(t *testing.T) {
	dockerConfig := `{"auths":{"registry.example.com":{"auth":"dGVzdDp0ZXN0"}}}`

	tmpFile, err := os.CreateTemp("", "dockerconfig-*.json")
	require.NoError(t, err)
	defer os.Remove(tmpFile.Name())
	_, err = tmpFile.WriteString(dockerConfig)
	require.NoError(t, err)
	require.NoError(t, tmpFile.Close())

	kubeClient := fake.NewClientBuilder().Build()
	pm := &podManager{
		kubeClient: kubeClient,
		namespace:  "test-ns",
	}

	err = pm.ensureCustomAuthSecret(t.Context(), tmpFile.Name(), "test-secret")
	assert.NoError(t, err)

	// Verify secret was created
	var secret corev1.Secret
	err = kubeClient.Get(t.Context(), client.ObjectKey{Name: "test-secret", Namespace: "test-ns"}, &secret)
	assert.NoError(t, err)
}

func TestDeletePodInBackground(t *testing.T) {
	t.Run("nil pod does not panic", func(t *testing.T) {
		pcm := &podCacheManager{
			podManager: &podManager{
				kubeClient: fake.NewClientBuilder().Build(),
			},
		}
		// Should not panic
		pcm.DeletePodInBackground(nil)
		time.Sleep(50 * time.Millisecond)
	})

	t.Run("pod with empty name is skipped", func(t *testing.T) {
		pcm := &podCacheManager{
			podManager: &podManager{
				kubeClient: fake.NewClientBuilder().Build(),
			},
		}
		pod := &corev1.Pod{}
		pcm.DeletePodInBackground(pod)
		time.Sleep(50 * time.Millisecond)
	})

	t.Run("normal pod is deleted", func(t *testing.T) {
		k8sPod := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Name: "to-delete", Namespace: "test-ns"},
		}
		kubeClient := fake.NewClientBuilder().WithObjects(k8sPod).Build()
		pcm := &podCacheManager{
			podManager: &podManager{
				kubeClient: kubeClient,
			},
		}
		pcm.DeletePodInBackground(k8sPod)
		time.Sleep(100 * time.Millisecond)

		var pod corev1.Pod
		err := kubeClient.Get(t.Context(), client.ObjectKeyFromObject(k8sPod), &pod)
		assert.Error(t, err, "pod should be deleted")
	})
}

func TestDeleteServiceInBackground(t *testing.T) {
	t.Run("nil service does not panic", func(t *testing.T) {
		pcm := &podCacheManager{
			podManager: &podManager{
				kubeClient: fake.NewClientBuilder().Build(),
			},
		}
		pcm.DeleteServiceInBackground(nil)
		time.Sleep(50 * time.Millisecond)
	})

	t.Run("service with empty name is skipped", func(t *testing.T) {
		pcm := &podCacheManager{
			podManager: &podManager{
				kubeClient: fake.NewClientBuilder().Build(),
			},
		}
		svc := &corev1.Service{}
		pcm.DeleteServiceInBackground(svc)
		time.Sleep(50 * time.Millisecond)
	})

	t.Run("normal service is deleted", func(t *testing.T) {
		k8sSvc := &corev1.Service{
			ObjectMeta: metav1.ObjectMeta{Name: "to-delete-svc", Namespace: "test-ns"},
		}
		kubeClient := fake.NewClientBuilder().WithObjects(k8sSvc).Build()
		pcm := &podCacheManager{
			podManager: &podManager{
				kubeClient: kubeClient,
			},
		}
		pcm.DeleteServiceInBackground(k8sSvc)
		time.Sleep(100 * time.Millisecond)

		var svc corev1.Service
		err := kubeClient.Get(t.Context(), client.ObjectKeyFromObject(k8sSvc), &svc)
		assert.Error(t, err, "service should be deleted")
	})
}

func warmupPodExecutorConfig(image string, prefixes, tags []string) *configapi.FunctionConfig {
	return &configapi.FunctionConfig{
		Spec: configapi.FunctionConfigSpec{
			Image:    image,
			Prefixes: prefixes,
			PodExecutor: &configapi.PodExecutorConfig{
				Tags: tags,
			},
		},
	}
}

func newWarmupTestPCM(store *fnconf.FunctionConfigStore) (*podCacheManager, chan *podReadyResponse) {
	readyCh := make(chan *podReadyResponse, 8)
	return &podCacheManager{
		functions:         map[string]*functionInfo{},
		functionConfigMap: store,
		podManager: &podManager{
			kubeClient:         fake.NewClientBuilder().Build(),
			namespace:          defaultNamespace,
			wrapperServerImage: defaultWrapperServerImage,
			imageMetadataCache: sync.Map{},
			podReadyCh:         readyCh,
			podReadyTimeout:    2 * time.Second,
			managerNamespace:   defaultNamespace,
			skipGrpcReadyCheck: true,
		},
	}, readyCh
}

func storeWarmupImageMetadata(pcm *podCacheManager, image string) {
	pcm.podManager.imageMetadataCache.Store(image, &digestAndEntrypoint{
		digest:     "5245a52778d684fa698f69861fb2e058b308f6a74fed5bf2fe77d97bad5e071c",
		entrypoint: []string{"/fn"},
	})
}

func waitForWarmupClients(t *testing.T, readyCh <-chan *podReadyResponse, n int) {
	t.Helper()
	for i := 0; i < n; i++ {
		select {
		case <-readyCh:
		case <-time.After(5 * time.Second):
			t.Fatalf("timed out waiting for warmup pod client %d of %d", i+1, n)
		}
	}
}
