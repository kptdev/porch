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

package sharding

import (
	"context"
	"fmt"

	appsv1 "k8s.io/api/apps/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// MembershipProvider sets a Sharding's initial NumShards from the StatefulSet spec.replicas. Later
// changes are applied by each controller's StatefulSet watch (CountChangeHandler).
type MembershipProvider struct {
	client   client.Client
	stsKey   types.NamespacedName
	sharding *Sharding
}

// NewMembershipProvider builds a provider that watches the StatefulSet and updates Sharding's count.
func NewMembershipProvider(c client.Client, namespace, statefulSetName string, sharding *Sharding) *MembershipProvider {
	return &MembershipProvider{
		client:   c,
		stsKey:   types.NamespacedName{Namespace: namespace, Name: statefulSetName},
		sharding: sharding,
	}
}

// Prime sets the initial shard count from the StatefulSet before the watch starts.
// If the StatefulSet is absent, the shard keeps its initial count (1, disabled).
func (m *MembershipProvider) Prime(ctx context.Context, reader client.Reader) error {
	sts := &appsv1.StatefulSet{}
	if err := reader.Get(ctx, m.stsKey, sts); err != nil {
		if client.IgnoreNotFound(err) == nil {
			return nil // no StatefulSet: keep the initial count
		}
		return fmt.Errorf("priming shard membership from %s: %w", m.stsKey, err)
	}
	if sts.Spec.Replicas != nil {
		m.sharding.SetNumShards(int(*sts.Spec.Replicas))
	}
	return nil
}
