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
	"errors"
	"fmt"
	"strings"
	"time"

	apiv1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/client-go/informers"
	corelisters "k8s.io/client-go/listers/core/v1"
	"k8s.io/klog/v2"
)

// The autoscaler core deletes the instances that have no Kubernetes node after --max-node-provision-time.
// It only compares provider IDs, so a healthy node whose provider ID is missing or written differently looks like
// an instance that never joined. The checks in this file keep such a node from being deleted.

const (
	// masterNodePoolType is the type of the node pool of the control plane.
	masterNodePoolType = "master"
	// openStackScheme starts the provider IDs that name a server. The region is optional: openstack://[region]/server.
	openStackScheme = "openstack://"
	// unregisteredDeleteInterval is the minimum time between two attempts to delete the same unregistered instance.
	unregisteredDeleteInterval = time.Minute
)

// nodeLister reads the Kubernetes nodes from the informer cache of the autoscaler.
type nodeLister struct {
	lister    corelisters.NodeLister
	hasSynced func() bool
}

// newNodeLister registers the node informer. It must be called before the informer factory is started.
func newNodeLister(factory informers.SharedInformerFactory) *nodeLister {
	if factory == nil {
		return nil
	}
	nodes := factory.Core().V1().Nodes()
	return &nodeLister{lister: nodes.Lister(), hasSynced: nodes.Informer().HasSynced}
}

func (l *nodeLister) list() ([]*apiv1.Node, error) {
	if l == nil {
		return nil, errors.New("the Kubernetes nodes are not available")
	}
	if !l.hasSynced() {
		return nil, errors.New("the Kubernetes nodes are not synced yet")
	}
	return l.lister.List(labels.Everything())
}

// unregisteredDelete is the last attempt to delete an unregistered instance.
type unregisteredDelete struct {
	at  time.Time
	err error
}

// instanceUUID returns the server ID at the end of a provider ID, with or without a region.
func instanceUUID(providerID string) string {
	return strings.ToLower(strings.TrimSpace(providerID[strings.LastIndex(providerID, "/")+1:]))
}

// isRegistered returns whether a Kubernetes node has exactly the given provider ID, as the core understands it.
func isRegistered(nodes []*apiv1.Node, providerID string) bool {
	for _, node := range nodes {
		if node.Spec.ProviderID == providerID {
			return true
		}
	}
	return false
}

// checkUnregistered returns an error unless it is certain that no Kubernetes node runs on the instance.
func (m *VKEManager) checkUnregistered(nodes []*apiv1.Node, poolType, providerID string) error {
	// Without a type, the control plane is still protected by its minimum size, which is its size.
	if strings.EqualFold(poolType, masterNodePoolType) {
		return errors.New("it belongs to the control plane")
	}

	uuid := instanceUUID(providerID)
	if uuid == "" {
		return errors.New("it has no server ID")
	}
	for _, node := range nodes {
		nodeUUID := instanceUUID(node.Spec.ProviderID)
		if nodeUUID == uuid {
			return fmt.Errorf("node %s runs on it with provider ID %q", node.Name, node.Spec.ProviderID)
		}
		if nodeUUID != "" && strings.HasPrefix(node.Spec.ProviderID, openStackScheme) {
			continue
		}

		// The provider ID does not name the server of this node: it is not set yet, or another cloud controller
		// manager set it, such as the one built into RKE2 (rke2://node-name). OpenStack exposes the server ID as
		// the system UUID, which tells the server of the node if it is one that the API returned.
		systemUUID := strings.ToLower(strings.TrimSpace(node.Status.NodeInfo.SystemUUID))
		if systemUUID == uuid {
			return fmt.Errorf("node %s runs on it, but has provider ID %q", node.Name, node.Spec.ProviderID)
		}
		if !m.isKnownInstance(systemUUID) {
			return fmt.Errorf("node %s may run on it, its provider ID %q does not tell", node.Name, node.Spec.ProviderID)
		}
	}
	return nil
}

// isKnownInstance returns whether a server ID is in the last node listings.
func (m *VKEManager) isKnownInstance(uuid string) bool {
	m.state.mu.Lock()
	defer m.state.mu.Unlock()
	_, ok := m.state.poolByProviderID[providerIDPrefix+uuid]
	return ok
}

// lastUnregisteredDelete returns the last attempt to delete an unregistered instance, if it is recent.
func (m *VKEManager) lastUnregisteredDelete(providerID string) (unregisteredDelete, bool) {
	m.state.mu.Lock()
	defer m.state.mu.Unlock()
	last, ok := m.state.unregisteredDeletes[providerID]
	if !ok || m.now().Sub(last.at) >= unregisteredDeleteInterval {
		return unregisteredDelete{}, false
	}
	return last, true
}

// recordUnregisteredDelete remembers an attempt and forgets the ones that do not matter anymore.
func (m *VKEManager) recordUnregisteredDelete(providerID string, err error) {
	s := &m.state
	now := m.now()
	s.mu.Lock()
	defer s.mu.Unlock()
	for id, last := range s.unregisteredDeletes {
		if now.Sub(last.at) >= unregisteredDeleteInterval {
			delete(s.unregisteredDeletes, id)
		}
	}
	s.unregisteredDeletes[providerID] = unregisteredDelete{at: now, err: err}
}

// deletableNodes splits the nodes to delete into the registered ones, which are a normal scale-down, and the instances
// that never joined the cluster. The instances that must not be deleted (again) are left out, and the error tells why.
func (ng *NodeGroup) deletableNodes(nodes []*apiv1.Node) (registered, unregistered []*apiv1.Node, err error) {
	m := ng.Manager
	clusterNodes, err := m.nodes.list()
	if err != nil {
		return nil, nil, fmt.Errorf("refusing to delete nodes of node pool %s: %w", ng.ID, err)
	}
	poolType := ng.current().Type

	var errs []error
	for _, node := range nodes {
		providerID := node.Spec.ProviderID
		if isRegistered(clusterNodes, providerID) {
			registered = append(registered, node)
			continue
		}
		if last, ok := m.lastUnregisteredDelete(providerID); ok {
			// The API lists a server for a while after its deletion, so a successful attempt is not repeated either.
			if last.err != nil {
				errs = append(errs, last.err)
			}
			continue
		}
		if vetoErr := m.checkUnregistered(clusterNodes, poolType, providerID); vetoErr != nil {
			vetoErr = fmt.Errorf("instance %s of node pool %s is not registered, but is not deleted: %w", providerID, ng.ID, vetoErr)
			klog.Warning(vetoErr)
			m.recordUnregisteredDelete(providerID, vetoErr)
			m.countUnregistered(false)
			errs = append(errs, vetoErr)
			continue
		}
		unregistered = append(unregistered, node)
	}
	return registered, unregistered, errors.Join(errs...)
}

// countUnregistered counts an unregistered instance that was deleted, or kept by a check.
func (m *VKEManager) countUnregistered(deleted bool) {
	m.state.mu.Lock()
	defer m.state.mu.Unlock()
	if deleted {
		m.state.stats.unregisteredDeleted++
	} else {
		m.state.stats.unregisteredKept++
	}
}
