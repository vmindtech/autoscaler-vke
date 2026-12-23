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

package compat

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	appsv1 "k8s.io/api/apps/v1"
	authorizationv1 "k8s.io/api/authorization/v1"
	apiv1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/informers"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	autoscalerbuilder "sigs.k8s.io/cluster-autoscaler/pkg/builder"
	testprovider "sigs.k8s.io/cluster-autoscaler/pkg/cloudprovider/test"
	"sigs.k8s.io/cluster-autoscaler/pkg/config/flags"
	"sigs.k8s.io/cluster-autoscaler/pkg/debuggingsnapshot"
	ctrl "sigs.k8s.io/controller-runtime"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"
)

// kubernetes133 lists what Kubernetes 1.33 serves and the role of older installations allows. A core that needs
// anything else does not start on these clusters.
var kubernetes133 = map[string]string{
	"/api/v1/namespaces":                           "Namespace",
	"/api/v1/nodes":                                "Node",
	"/api/v1/persistentvolumeclaims":               "PersistentVolumeClaim",
	"/api/v1/persistentvolumes":                    "PersistentVolume",
	"/api/v1/pods":                                 "Pod",
	"/api/v1/replicationcontrollers":               "ReplicationController",
	"/api/v1/services":                             "Service",
	"/apis/apps/v1/daemonsets":                     "DaemonSet",
	"/apis/apps/v1/replicasets":                    "ReplicaSet",
	"/apis/apps/v1/statefulsets":                   "StatefulSet",
	"/apis/batch/v1/jobs":                          "Job",
	"/apis/policy/v1/poddisruptionbudgets":         "PodDisruptionBudget",
	"/apis/storage.k8s.io/v1/csidrivers":           "CSIDriver",
	"/apis/storage.k8s.io/v1/csinodes":             "CSINode",
	"/apis/storage.k8s.io/v1/csistoragecapacities": "CSIStorageCapacity",
	"/apis/storage.k8s.io/v1/storageclasses":       "StorageClass",
}

// newOldCluster starts an API server that behaves like Kubernetes 1.33 with the role of older installations.
func newOldCluster(t *testing.T, nodes []*apiv1.Node, pods []*apiv1.Pod) *rest.Config {
	items := map[string][]any{"Node": {}, "Pod": {}, "ReplicaSet": {&appsv1.ReplicaSet{ObjectMeta: metav1.ObjectMeta{Name: "rs", Namespace: "default", UID: "rs"}}}}
	for _, node := range nodes {
		items["Node"] = append(items["Node"], node)
	}
	for _, pod := range pods {
		items["Pod"] = append(items["Pod"], pod)
	}

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		reply := func(code int, body any) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(code)
			_ = json.NewEncoder(w).Encode(body)
		}
		fail := func(code int32, reason metav1.StatusReason) {
			reply(int(code), metav1.Status{TypeMeta: metav1.TypeMeta{Kind: "Status", APIVersion: "v1"}, Status: metav1.StatusFailure, Reason: reason, Code: code})
		}

		if r.URL.Path == "/apis/authorization.k8s.io/v1/selfsubjectaccessreviews" {
			reply(http.StatusCreated, authorizationv1.SelfSubjectAccessReview{TypeMeta: metav1.TypeMeta{Kind: "SelfSubjectAccessReview", APIVersion: "authorization.k8s.io/v1"}})
			return
		}
		if r.URL.Path == "/apis/storage.k8s.io/v1" {
			reply(http.StatusOK, metav1.APIResourceList{TypeMeta: metav1.TypeMeta{Kind: "APIResourceList", APIVersion: "v1"}, GroupVersion: "storage.k8s.io/v1"})
			return
		}
		if name, isNode := strings.CutPrefix(r.URL.Path, "/api/v1/nodes/"); isNode {
			for _, node := range nodes {
				if node.Name == name {
					reply(http.StatusOK, node)
					return
				}
			}
		}
		kind, ok := kubernetes133[r.URL.Path]
		switch {
		case !ok || r.Method != http.MethodGet:
			fail(http.StatusNotFound, metav1.StatusReasonNotFound)
		case r.URL.Query().Has("sendInitialEvents"):
			fail(http.StatusUnprocessableEntity, metav1.StatusReasonInvalid)
		case r.URL.Query().Has("watch"):
			w.WriteHeader(http.StatusOK)
			w.(http.Flusher).Flush()
			<-r.Context().Done()
		default:
			gv := strings.TrimPrefix(strings.TrimPrefix(path.Dir(r.URL.Path), "/apis/"), "/api/")
			reply(http.StatusOK, map[string]any{"kind": kind + "List", "apiVersion": gv, "metadata": map[string]any{"resourceVersion": "1"}, "items": items[kind]})
		}
	}))
	t.Cleanup(func() {
		server.CloseClientConnections()
		server.Close()
	})
	return &rest.Config{Host: server.URL, QPS: 200, Burst: 200, ContentConfig: rest.ContentConfig{ContentType: "application/json"}}
}

func newNode(name string) *apiv1.Node {
	hourAgo := metav1.NewTime(time.Now().Add(-time.Hour))
	resources := apiv1.ResourceList{"cpu": resource.MustParse("2"), "memory": resource.MustParse("4Gi"), "pods": resource.MustParse("110")}
	return &apiv1.Node{
		TypeMeta:   metav1.TypeMeta{Kind: "Node", APIVersion: "v1"},
		ObjectMeta: metav1.ObjectMeta{Name: name, ResourceVersion: "1", CreationTimestamp: hourAgo, Labels: map[string]string{apiv1.LabelHostname: name}},
		Spec:       apiv1.NodeSpec{ProviderID: name},
		Status: apiv1.NodeStatus{Capacity: resources, Allocatable: resources, Conditions: []apiv1.NodeCondition{
			{Type: apiv1.NodeReady, Status: apiv1.ConditionTrue, LastTransitionTime: hourAgo},
		}},
	}
}

// newPod returns a pod that runs on the node, or that waits for one if the node is empty.
func newPod(name, node, cpu string) *apiv1.Pod {
	isController := true
	pod := &apiv1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name: name, Namespace: "default", ResourceVersion: "1", CreationTimestamp: metav1.NewTime(time.Now().Add(-time.Hour)),
			OwnerReferences: []metav1.OwnerReference{{APIVersion: "apps/v1", Kind: "ReplicaSet", Name: "rs", UID: "rs", Controller: &isController}},
		},
		Spec: apiv1.PodSpec{NodeName: node, SchedulerName: apiv1.DefaultSchedulerName, Containers: []apiv1.Container{
			{Name: "c", Image: "i", Resources: apiv1.ResourceRequirements{Requests: apiv1.ResourceList{"cpu": resource.MustParse(cpu)}}},
		}},
		Status: apiv1.PodStatus{Phase: apiv1.PodRunning},
	}
	if node == "" {
		pod.Status = apiv1.PodStatus{Phase: apiv1.PodPending, Conditions: []apiv1.PodCondition{
			{Type: apiv1.PodScheduled, Status: apiv1.ConditionFalse, Reason: apiv1.PodReasonUnschedulable},
		}}
	}
	return pod
}

// withClaim makes the pod use dynamic resource allocation.
func withClaim(pod *apiv1.Pod) *apiv1.Pod {
	claim := "claim"
	pod.Spec.ResourceClaims = []apiv1.PodResourceClaim{{Name: "device", ResourceClaimName: &claim}}
	return pod
}

// TestAutoscalerOnOldCluster runs the loop of the real core.
func TestAutoscalerOnOldCluster(t *testing.T) {
	for name, value := range map[string]string{
		"scale-down-unneeded-time":      "0s",
		"scale-down-delay-after-add":    "0s",
		"node-delete-delay-after-taint": "0s",
		"write-status-configmap":        "false",
	} {
		assert.NoError(t, flag.Set(name, value))
	}

	full, claimPod := newPod("full", "n1", "1500m"), withClaim(newPod("claim", "n2", "100m"))
	tests := map[string]struct {
		nodes []*apiv1.Node
		pods  []*apiv1.Pod
		want  []string
	}{
		"nothing to do":                        {nodes: []*apiv1.Node{newNode("n1")}, pods: []*apiv1.Pod{full}},
		"pending pod":                          {nodes: []*apiv1.Node{newNode("n1")}, pods: []*apiv1.Pod{full, newPod("new", "", "1500m")}, want: []string{"add 1"}},
		"empty node":                           {nodes: []*apiv1.Node{newNode("n1"), newNode("n2")}, pods: []*apiv1.Pod{full}, want: []string{"delete n2"}},
		"pending pod next to a pod with claim": {nodes: []*apiv1.Node{newNode("n1"), newNode("n2")}, pods: []*apiv1.Pod{full, claimPod, newPod("new", "", "1950m")}, want: []string{"add 1"}},
		"empty node next to a pod with claim":  {nodes: []*apiv1.Node{newNode("n1"), newNode("n2"), newNode("n3")}, pods: []*apiv1.Pod{full, claimPod}, want: []string{"delete n3"}},
		"pending pod with claim":               {nodes: []*apiv1.Node{newNode("n1")}, pods: []*apiv1.Pod{full, withClaim(newPod("new", "", "1500m"))}},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			var mu sync.Mutex
			var changes []string
			record := func(change string) error {
				mu.Lock()
				defer mu.Unlock()
				// The API server keeps showing deleted nodes, so the core deletes them again.
				if !slices.Contains(changes, change) {
					changes = append(changes, change)
				}
				return nil
			}
			provider := testprovider.NewTestCloudProviderBuilder().
				WithOnScaleUp(func(_ string, count int) error { return record(fmt.Sprintf("add %d", count)) }).
				WithOnScaleDown(func(_, node string) error { return record("delete " + node) }).
				Build()
			provider.AddNodeGroup("workers", 1, 5, len(test.nodes))
			for _, node := range test.nodes {
				provider.AddNode("workers", node)
			}

			restConfig := newOldCluster(t, test.nodes, test.pods)
			client := kubernetes.NewForConfigOrDie(restConfig)
			factory := informers.NewSharedInformerFactory(client, 0)
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			mgr, err := ctrl.NewManager(restConfig, ctrl.Options{Metrics: metricsserver.Options{BindAddress: "0"}})
			if !assert.NoError(t, err) {
				return
			}

			options := flags.AutoscalingOptions()
			assert.NoError(t, AdaptToCluster(ctx, client, factory, &options))
			autoscaler, _, err := autoscalerbuilder.New(options).
				WithDebuggingSnapshotter(debuggingsnapshot.NewDebuggingSnapshotter(false)).
				WithManager(mgr).
				WithKubeClient(client).
				WithInformerFactory(factory).
				WithCloudProvider(provider).
				Build(ctx)
			if !assert.NoError(t, err) {
				return
			}
			assert.NoError(t, autoscaler.Start())

			for i := 0; i < 4; i++ {
				assert.NoError(t, autoscaler.RunOnce(ctx, time.Now()))
				time.Sleep(300 * time.Millisecond) // Nodes are deleted in the background.
			}
			mu.Lock()
			defer mu.Unlock()
			assert.Equal(t, test.want, changes)
		})
	}
}
