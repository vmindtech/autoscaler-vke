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
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	authorizationv1 "k8s.io/api/authorization/v1"
	resourcev1 "k8s.io/api/resource/v1"
	storagev1 "k8s.io/api/storage/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/informers"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
	"sigs.k8s.io/cluster-autoscaler/pkg/config"
	draprovider "sigs.k8s.io/cluster-autoscaler/pkg/simulator/dynamicresources/provider"
	"sigs.k8s.io/cluster-autoscaler/pkg/simulator/framework"
	kube_util "sigs.k8s.io/cluster-autoscaler/pkg/utils/kubernetes"
)

const (
	storageV1  = "storage.k8s.io/v1"
	resourceV1 = "resource.k8s.io/v1"
)

// newCluster returns a cluster with one object of each optional resource. It serves the given API groups and does not
// let the autoscaler use the denied "verb resource" pairs.
func newCluster(served []string, denied ...string) *fake.Clientset {
	client := fake.NewClientset(
		&storagev1.VolumeAttachment{ObjectMeta: metav1.ObjectMeta{Name: "a"}},
		&resourcev1.ResourceClaim{ObjectMeta: metav1.ObjectMeta{Name: "a", Namespace: "default"}},
		&resourcev1.ResourceSlice{ObjectMeta: metav1.ObjectMeta{Name: "a"}},
		&resourcev1.DeviceClass{ObjectMeta: metav1.ObjectMeta{Name: "a"}},
	)
	client.Resources = nil
	isServed := map[string]bool{}
	for _, gv := range served {
		isServed[gv] = true
		client.Resources = append(client.Resources, &metav1.APIResourceList{GroupVersion: gv})
	}
	isDenied := map[string]bool{}
	for _, d := range denied {
		isDenied[d] = true
	}

	client.PrependReactor("create", "selfsubjectaccessreviews", func(action k8stesting.Action) (bool, runtime.Object, error) {
		review := action.(k8stesting.CreateAction).GetObject().(*authorizationv1.SelfSubjectAccessReview).DeepCopy()
		attributes := review.Spec.ResourceAttributes
		review.Status.Allowed = !isDenied[attributes.Verb+" "+attributes.Resource]
		return true, review, nil
	})
	client.PrependReactor("list", "*", func(action k8stesting.Action) (bool, runtime.Object, error) {
		gvr := action.GetResource()
		if gvr.Group == "resource.k8s.io" && !isServed[gvr.GroupVersion().String()] {
			return true, nil, apierrors.NewNotFound(gvr.GroupResource(), "")
		}
		if isDenied["list "+gvr.Resource] || isDenied["watch "+gvr.Resource] {
			return true, nil, apierrors.NewForbidden(gvr.GroupResource(), "", errors.New("denied"))
		}
		return false, nil, nil
	})
	return client
}

// startCore registers the informers that the core uses and returns the ones that did not sync.
func startCore(t *testing.T, factory informers.SharedInformerFactory, timeout time.Duration) []string {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	t.Cleanup(cancel)
	_, err := framework.NewHandle(ctx, factory, nil, true, false)
	assert.NoError(t, err)
	draprovider.NewProviderFromInformers(factory)
	kube_util.NewListerRegistryWithDefaultListers(factory)

	factory.Start(ctx.Done())
	missing := []string{}
	for informerType, synced := range factory.WaitForCacheSync(ctx.Done()) {
		if !synced {
			missing = append(missing, informerType.String())
		}
	}
	return missing
}

func TestAdaptToCluster(t *testing.T) {
	deniedDRA := []string{"list resourceclaims", "list resourceslices", "list deviceclasses"}
	tests := map[string]struct {
		served []string
		denied []string
		// Number of objects that the core sees.
		attachments, dra int
	}{
		"current cluster":                      {served: []string{storageV1, resourceV1}, attachments: 1, dra: 1},
		"before 1.34":                          {served: []string{storageV1}, attachments: 1},
		"before 1.34, without permission":      {served: []string{storageV1}, denied: []string{"list volumeattachments"}},
		"current cluster, without permissions": {served: []string{storageV1, resourceV1}, denied: append(deniedDRA, "list volumeattachments")},
		"list without watch":                   {served: []string{storageV1, resourceV1}, denied: []string{"watch volumeattachments"}, dra: 1},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			client := newCluster(test.served, test.denied...)
			factory := informers.NewSharedInformerFactory(client, 0)
			options := config.AutoscalingOptions{DynamicResourceAllocationEnabled: true}
			assert.NoError(t, AdaptToCluster(context.Background(), client, factory, &options))
			assert.Equal(t, test.dra > 0, options.DynamicResourceAllocationEnabled)
			assert.Empty(t, startCore(t, factory, 30*time.Second))

			attachments, err := factory.Storage().V1().VolumeAttachments().Lister().List(labels.Everything())
			assert.NoError(t, err)
			assert.Len(t, attachments, test.attachments)
			claims, err := factory.Resource().V1().ResourceClaims().Lister().ResourceClaims("default").List(labels.Everything())
			assert.NoError(t, err)
			assert.Len(t, claims, test.dra)
			slices, err := factory.Resource().V1().ResourceSlices().Lister().List(labels.Everything())
			assert.NoError(t, err)
			assert.Len(t, slices, test.dra)
			classes, err := factory.Resource().V1().DeviceClasses().Lister().List(labels.Everything())
			assert.NoError(t, err)
			assert.Len(t, classes, test.dra)
		})
	}
}

// TestCoreNeedsMissingResources fails when a new core does not need this package anymore.
func TestCoreNeedsMissingResources(t *testing.T) {
	client := newCluster([]string{storageV1}, "list volumeattachments")
	missing := startCore(t, informers.NewSharedInformerFactory(client, 0), 3*time.Second)
	assert.ElementsMatch(t, []string{"*v1.ResourceClaim", "*v1.ResourceSlice", "*v1.DeviceClass", "*v1.VolumeAttachment"}, missing)
}

func TestAdaptToClusterFailsWithoutAnswer(t *testing.T) {
	errAPI := errors.New("API error")
	for _, resource := range []schema.GroupVersionResource{{Resource: "resource"}, {Resource: "selfsubjectaccessreviews"}} {
		t.Run(resource.Resource, func(t *testing.T) {
			client := newCluster([]string{storageV1, resourceV1})
			client.PrependReactor("*", resource.Resource, func(k8stesting.Action) (bool, runtime.Object, error) {
				return true, nil, errAPI
			})
			factory := informers.NewSharedInformerFactory(client, 0)
			options := config.AutoscalingOptions{}
			assert.ErrorIs(t, AdaptToCluster(context.Background(), client, factory, &options), errAPI)
		})
	}
}
