/*
Copyright 2026 The Kubernetes Authors.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package vke

import (
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	apiv1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/informers"
	"k8s.io/client-go/kubernetes/fake"
	corelisters "k8s.io/client-go/listers/core/v1"
	"k8s.io/client-go/tools/cache"
	kube_record "k8s.io/client-go/tools/record"
	"sigs.k8s.io/cluster-autoscaler/pkg/cloudprovider"
	"sigs.k8s.io/cluster-autoscaler/pkg/clusterstate"
	"sigs.k8s.io/cluster-autoscaler/pkg/clusterstate/utils"
	"sigs.k8s.io/cluster-autoscaler/pkg/config"
	"sigs.k8s.io/cluster-autoscaler/pkg/processors/nodegroupconfig"
	"sigs.k8s.io/cluster-autoscaler/pkg/simulator/framework"
	"sigs.k8s.io/cluster-autoscaler/pkg/utils/backoff"
)

// setClusterNodes sets the Kubernetes nodes that the manager sees.
func setClusterNodes(m *VKEManager, nodes ...*apiv1.Node) {
	indexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
	for _, node := range nodes {
		_ = indexer.Add(node)
	}
	m.nodes = &nodeLister{lister: corelisters.NewNodeLister(indexer), hasSynced: func() bool { return true }}
}

// clusterNode returns a ready Kubernetes node.
func clusterNode(name, providerID, systemUUID string) *apiv1.Node {
	return &apiv1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Spec:       apiv1.NodeSpec{ProviderID: providerID},
		Status: apiv1.NodeStatus{
			Conditions: []apiv1.NodeCondition{{Type: apiv1.NodeReady, Status: apiv1.ConditionTrue}},
			NodeInfo:   apiv1.NodeSystemInfo{SystemUUID: systemUUID},
		},
	}
}

func joined(id string) *apiv1.Node {
	return clusterNode("node-"+id, providerIDPrefix+id, id)
}

type noTemplates struct{}

func (noTemplates) GetNodeInfo(string) (*framework.NodeInfo, bool) { return nil, false }

// newRegistry returns the component of the autoscaler core that finds the nodes to delete.
func newRegistry(provider cloudprovider.CloudProvider) *clusterstate.ClusterStateRegistry {
	recorder, _ := utils.NewStatusMapRecorder(&fake.Clientset{}, "kube-system", kube_record.NewFakeRecorder(5), false, "status")
	return clusterstate.NewClusterStateRegistry(provider, recorder,
		backoff.NewIdBasedExponentialBackoff(5*time.Minute, 30*time.Minute, 3*time.Hour),
		nodegroupconfig.NewDefaultNodeGroupConfigProcessor(config.NodeGroupAutoscalingOptions{MaxNodeProvisionTime: 15 * time.Minute}),
		noTemplates{})
}

func unregisteredIDs(csr *clusterstate.ClusterStateRegistry) []string {
	ids := []string{}
	for _, node := range csr.GetUnregisteredNodes() {
		ids = append(ids, node.Node.Spec.ProviderID)
	}
	return ids
}

// TestNodeThatNeverJoins runs the real core registry on the provider: a3 never joins the cluster.
func TestNodeThatNeverJoins(t *testing.T) {
	for _, test := range []struct {
		status string
		// scaledUp is whether the autoscaler added the node, and not somebody else.
		scaledUp bool
	}{
		{"ACTIVE", true}, {"ACTIVE", false}, {"BUILD", true}, {"ERROR", true}, {"SHUTOFF", true}, {"UNKNOWN", true},
	} {
		t.Run(fmt.Sprintf("%s, scaled up %t", test.status, test.scaledUp), func(t *testing.T) {
			provider, api, clock := newCacheTest(t)
			// The status is the same for a joined node, which must not be affected by it.
			api.statuses = map[string]string{"a1": test.status, "a3": test.status}
			nodes := []*apiv1.Node{joined("a1"), joined("a2"), joined("b1")}
			setClusterNodes(provider.manager, nodes...)
			csr := newRegistry(provider)
			if test.scaledUp {
				csr.RegisterScaleUp(provider.NodeGroups()[0], 1, clock.Now())
			}

			for minute := 0; minute <= 16; minute += 2 {
				assert.NoError(t, provider.manager.refreshNodePools())
				assert.NoError(t, csr.UpdateNodes(nodes, clock.Now()))
				assert.Equal(t, []string{"openstack:///a3"}, unregisteredIDs(csr))
				assert.Empty(t, csr.GetCreatedNodesWithErrors(), "nodes in this list are deleted at once")
				assert.Nil(t, csr.GetIncorrectNodeGroupSize("pool-a"), "an incorrect size stops the autoscaler")

				upcoming, _ := csr.GetUpcomingNodes()
				want := 0
				if test.scaledUp && minute < 15 {
					want = 1
				}
				assert.Equal(t, want, upcoming["pool-a"], "minute %d", minute)
				clock.advance(2 * time.Minute)
			}

			// What the core does with the unregistered nodes after 15 minutes.
			unregistered := csr.GetUnregisteredNodes()[0].Node
			ng, err := provider.NodeGroupForNode(unregistered)
			assert.NoError(t, err)
			assert.NoError(t, ng.DeleteNodes([]*apiv1.Node{unregistered}))
			assert.Equal(t, []string{"a1", "a2"}, api.nodes["a"])
			assert.Equal(t, 2, targetSize(t, ng))

			csr.InvalidateNodeInstancesCacheEntry(ng)
			assert.NoError(t, csr.UpdateNodes(nodes, clock.Now()))
			assert.Empty(t, csr.GetUnregisteredNodes())
		})
	}
}

func TestNodeThatJoinsLateIsNotUnregistered(t *testing.T) {
	provider, _, clock := newCacheTest(t)
	csr := newRegistry(provider)
	nodes := []*apiv1.Node{joined("a1"), joined("a2"), joined("b1")}
	assert.NoError(t, csr.UpdateNodes(nodes, clock.Now()))
	assert.Len(t, csr.GetUnregisteredNodes(), 1)

	clock.advance(14 * time.Minute)
	assert.NoError(t, csr.UpdateNodes(append(nodes, joined("a3")), clock.Now()))
	assert.Empty(t, csr.GetUnregisteredNodes())
}

func TestUnregisteredNodeIsKept(t *testing.T) {
	others := []*apiv1.Node{joined("a1"), joined("a2"), joined("b1")}
	tests := map[string]struct {
		nodes []*apiv1.Node
		setup func(*VKEManager)
		want  string
	}{
		"regional provider ID": {
			nodes: []*apiv1.Node{clusterNode("late", "openstack://region/A3", "")},
			want:  "node late runs on it",
		},
		"no provider ID, same system UUID": {
			nodes: []*apiv1.Node{clusterNode("late", "", "A3")},
			want:  "runs on it, but has provider ID",
		},
		"empty server ID in the provider ID": {
			nodes: []*apiv1.Node{clusterNode("late", providerIDPrefix, "a3")},
			want:  "runs on it, but has provider ID",
		},
		"no provider ID, unknown system UUID": {
			nodes: []*apiv1.Node{clusterNode("late", "", "something-else")},
			want:  "may run on it",
		},
		"no provider ID, no system UUID": {
			nodes: []*apiv1.Node{clusterNode("late", "", "")},
			want:  "may run on it",
		},
		"provider ID of another cloud, same system UUID": {
			nodes: []*apiv1.Node{clusterNode("late", "rke2://late", "a3")},
			want:  "runs on it, but has provider ID",
		},
		"provider ID of another cloud, unknown system UUID": {
			nodes: []*apiv1.Node{clusterNode("late", "rke2://late", "something-else")},
			want:  "may run on it",
		},
		"provider ID without scheme": {
			nodes: []*apiv1.Node{clusterNode("late", "late", "")},
			want:  "may run on it",
		},
		"control plane": {
			setup: func(m *VKEManager) { m.state.pools[0].Type = "master" },
			want:  "control plane",
		},
		"control plane in capitals": {
			setup: func(m *VKEManager) { m.state.pools[0].Type = "MASTER" },
			want:  "control plane",
		},
		"no node lister": {
			setup: func(m *VKEManager) { m.nodes = nil },
			want:  "not available",
		},
		"node lister not synced": {
			setup: func(m *VKEManager) { m.nodes.hasSynced = func() bool { return false } },
			want:  "not synced",
		},
		"minimum size": {
			setup: func(m *VKEManager) { m.state.pools[0].MinNodes = 3 },
			want:  "below minimum size",
		},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			provider, api, _ := newCacheTest(t)
			ng := view(t, provider, "a3")
			setClusterNodes(provider.manager, append(test.nodes, others...)...)
			if test.setup != nil {
				test.setup(provider.manager)
			}

			assert.ErrorContains(t, ng.DeleteNodes([]*apiv1.Node{k8sNode("a3")}), test.want)
			assert.Zero(t, api.deletes)
			assert.Equal(t, 3, targetSize(t, ng))
		})
	}
}

func TestNodeOnAnotherServerDoesNotMatter(t *testing.T) {
	for _, providerID := range []string{"", "rke2://new", "openstack://region/a2"} {
		t.Run(providerID, func(t *testing.T) {
			provider, api, _ := newCacheTest(t)
			ng := view(t, provider, "a3")
			// The new node runs on a2, so it says nothing about a3.
			setClusterNodes(provider.manager, joined("a1"), clusterNode("new", providerID, "A2"))

			assert.NoError(t, ng.DeleteNodes([]*apiv1.Node{k8sNode("a3")}))
			assert.Equal(t, []string{"a1", "a2"}, api.nodes["a"])
		})
	}
}

func TestKeptNodeDoesNotBlockTheOthers(t *testing.T) {
	provider, api, _ := newCacheTest(t)
	ng := view(t, provider, "a3")
	setClusterNodes(provider.manager, joined("a1"), clusterNode("late", "openstack://region/a2", ""))

	assert.ErrorContains(t, ng.DeleteNodes([]*apiv1.Node{k8sNode("a2"), k8sNode("a3")}), "node late runs on it")
	assert.Equal(t, []string{"a1", "a2"}, api.nodes["a"])
	assert.Equal(t, 2, targetSize(t, ng))
}

func TestScaleDownOfRegisteredNodes(t *testing.T) {
	provider, api, _ := newCacheTest(t)
	ng := view(t, provider, "a1")
	// Neither a node without provider ID nor an earlier attempt matters for a node that is certainly the right one.
	setClusterNodes(provider.manager, joined("a1"), joined("a2"), clusterNode("late", "", ""))

	api.failDelete = 1
	assert.ErrorIs(t, ng.DeleteNodes([]*apiv1.Node{joined("a1")}), errAPI)
	assert.NoError(t, ng.DeleteNodes([]*apiv1.Node{joined("a1")}))
	assert.Equal(t, 2, api.deletes)
	assert.Equal(t, []string{"a2", "a3"}, api.nodes["a"])
}

func TestUnregisteredDeletionIsNotRepeated(t *testing.T) {
	for name, failure := range map[string]error{"after success": nil, "after failure": errAPI} {
		t.Run(name, func(t *testing.T) {
			provider, api, clock := newCacheTest(t)
			ng := view(t, provider, "a3")
			if failure != nil {
				api.failDelete = 1
			}

			for i := 0; i < 3; i++ {
				assert.ErrorIs(t, ng.DeleteNodes([]*apiv1.Node{k8sNode("a3")}), failure)
			}
			assert.Equal(t, 1, api.deletes)

			clock.advance(unregisteredDeleteInterval)
			assert.NoError(t, ng.DeleteNodes([]*apiv1.Node{k8sNode("a3")}))
			assert.Equal(t, 2, api.deletes)

			// Old attempts are forgotten.
			clock.advance(unregisteredDeleteInterval)
			provider.manager.recordUnregisteredDelete("other", nil)
			assert.Len(t, provider.manager.state.unregisteredDeletes, 1)
		})
	}
}

func TestInstanceWithoutIDIsIgnored(t *testing.T) {
	provider, api, _ := newCacheTest(t)
	api.nodes["a"] = []string{"a1", ""}
	instances, err := provider.NodeGroups()[0].Nodes()
	assert.NoError(t, err)
	assert.Len(t, instances, 1)
}

func TestNodeListerFromInformerFactory(t *testing.T) {
	assert.Nil(t, newNodeLister(nil))

	factory := informers.NewSharedInformerFactory(fake.NewClientset(joined("a1")), 0)
	lister := newNodeLister(factory)
	_, err := lister.list()
	assert.ErrorContains(t, err, "not synced")

	stop := make(chan struct{})
	defer close(stop)
	factory.Start(stop)
	factory.WaitForCacheSync(stop)
	nodes, err := lister.list()
	assert.NoError(t, err)
	assert.Len(t, nodes, 1)
}

func TestConcurrentUnregisteredDeletions(t *testing.T) {
	provider, api, _ := newCacheTest(t)
	indexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
	provider.manager.nodes = &nodeLister{lister: corelisters.NewNodeLister(indexer), hasSynced: func() bool { return true }}
	ng := view(t, provider, "a1")

	var wg sync.WaitGroup
	for i := 0; i < 20; i++ {
		wg.Add(2)
		go func() {
			defer wg.Done()
			_ = ng.DeleteNodes([]*apiv1.Node{k8sNode(fmt.Sprintf("a%d", i%3+1))})
		}()
		go func() {
			defer wg.Done()
			_ = indexer.Add(joined(fmt.Sprintf("other-%d", i)))
		}()
	}
	wg.Wait()
	assert.Equal(t, 2, api.deletes, "the minimum size is 1")
	assert.Equal(t, 1, targetSize(t, ng))
}
