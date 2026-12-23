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

// Package compat lets the autoscaler run on clusters that are older than its core.
package compat

import (
	"context"
	"fmt"
	"time"

	authorizationv1 "k8s.io/api/authorization/v1"
	resourcev1 "k8s.io/api/resource/v1"
	storagev1 "k8s.io/api/storage/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/watch"
	"k8s.io/client-go/informers"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/tools/cache"
	"k8s.io/klog/v2"
	"sigs.k8s.io/cluster-autoscaler/pkg/config"
)

// optionalResource is a resource that the core waits for at startup, but can do without.
type optionalResource struct {
	schema.GroupVersionResource
	object runtime.Object
	list   runtime.Object
	// impact tells what does not work without the resource.
	impact string
}

func optionalResources() []optionalResource {
	const noDRA = "dynamic resource allocation is turned off, nodes are not added for pods that use it, and nodes that run them are not removed"
	// A list needs a resource version to be accepted.
	meta := metav1.ListMeta{ResourceVersion: "1"}
	return []optionalResource{
		// Kubernetes serves this API since 1.34.
		{resourcev1.SchemeGroupVersion.WithResource("resourceclaims"), &resourcev1.ResourceClaim{}, &resourcev1.ResourceClaimList{ListMeta: meta}, noDRA},
		{resourcev1.SchemeGroupVersion.WithResource("resourceslices"), &resourcev1.ResourceSlice{}, &resourcev1.ResourceSliceList{ListMeta: meta}, noDRA},
		{resourcev1.SchemeGroupVersion.WithResource("deviceclasses"), &resourcev1.DeviceClass{}, &resourcev1.DeviceClassList{ListMeta: meta}, noDRA},
		// Older installations of the autoscaler do not have the permission to read it.
		{storagev1.SchemeGroupVersion.WithResource("volumeattachments"), &storagev1.VolumeAttachment{}, &storagev1.VolumeAttachmentList{ListMeta: meta}, "volumes that are attached to a node without a pod using them do not count towards its volume limit"},
	}
}

// AdaptToCluster registers an informer without objects for each optional resource that the cluster does not serve or
// that the autoscaler may not read. The core would otherwise wait for them forever. It must be called before anything
// else uses the factory, because the factory keeps the first informer of each type.
//
// It also turns dynamic resource allocation off in the options if one of its resources is missing. With it, a single pod
// whose resource claim cannot be found would make every loop of the autoscaler fail.
//
// The cluster is checked only once: the autoscaler must be restarted to use a resource that becomes available later.
func AdaptToCluster(ctx context.Context, client kubernetes.Interface, factory informers.SharedInformerFactory, options *config.AutoscalingOptions) error {
	served := map[schema.GroupVersion]bool{}
	for _, resource := range optionalResources() {
		gv := resource.GroupVersion()
		if _, checked := served[gv]; !checked {
			// Only a clear answer counts. Any other error must not turn a feature off that the cluster has.
			_, err := client.Discovery().ServerResourcesForGroupVersion(gv.String())
			if err != nil && !apierrors.IsNotFound(err) {
				return fmt.Errorf("failed to check whether the cluster serves %s: %w", gv, err)
			}
			served[gv] = err == nil
		}

		if !served[gv] {
			klog.Infof("The cluster does not serve %s in %s: %s", resource.Resource, gv, resource.impact)
		} else {
			allowed, err := canRead(ctx, client, resource.GroupResource())
			if err != nil {
				return err
			}
			if allowed {
				continue
			}
			klog.Warningf("No permission to list and watch %s in %s, add it to the cluster role of the autoscaler: %s", resource.Resource, gv, resource.impact)
		}
		factory.InformerFor(resource.object, newEmptyInformer(resource.object, resource.list))
		if gv.Group == resourcev1.GroupName {
			options.DynamicResourceAllocationEnabled = false
		}
	}
	return nil
}

func canRead(ctx context.Context, client kubernetes.Interface, resource schema.GroupResource) (bool, error) {
	for _, verb := range []string{"list", "watch"} {
		review, err := client.AuthorizationV1().SelfSubjectAccessReviews().Create(ctx, &authorizationv1.SelfSubjectAccessReview{
			Spec: authorizationv1.SelfSubjectAccessReviewSpec{
				ResourceAttributes: &authorizationv1.ResourceAttributes{Group: resource.Group, Resource: resource.Resource, Verb: verb},
			},
		}, metav1.CreateOptions{})
		if err != nil {
			return false, fmt.Errorf("failed to check the permission to %s %s: %w", verb, resource, err)
		}
		if !review.Status.Allowed {
			return false, nil
		}
	}
	return true, nil
}

func newEmptyInformer(object, list runtime.Object) func(kubernetes.Interface, time.Duration) cache.SharedIndexInformer {
	return func(_ kubernetes.Interface, resync time.Duration) cache.SharedIndexInformer {
		return cache.NewSharedIndexInformer(emptyListWatch{&cache.ListWatch{
			ListFunc:  func(metav1.ListOptions) (runtime.Object, error) { return list.DeepCopyObject(), nil },
			WatchFunc: func(metav1.ListOptions) (watch.Interface, error) { return watch.NewFake(), nil },
		}}, object, resync, cache.Indexers{cache.NamespaceIndex: cache.MetaNamespaceIndexFunc})
	}
}

// emptyListWatch is a source without objects.
type emptyListWatch struct {
	*cache.ListWatch
}

// IsWatchListSemanticsUnSupported makes the informer call list. It would otherwise wait for a watch event that marks
// the end of the existing objects.
func (emptyListWatch) IsWatchListSemanticsUnSupported() bool {
	return true
}
