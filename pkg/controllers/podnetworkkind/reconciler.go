/*
Copyright (c) 2026 The Kubernetes Authors.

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

package podnetworkkind

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/discovery"
	clientset "k8s.io/client-go/kubernetes"
	"k8s.io/client-go/tools/cache"
	"sigs.k8s.io/multi-network-api/apis/v1alpha1"
	v1alpha1client "sigs.k8s.io/multi-network-api/pkg/client/clientset/versioned/typed/apis/v1alpha1"
	v1alpha1networkkindlisters "sigs.k8s.io/multi-network-api/pkg/client/listers/apis/v1alpha1"
)

// PodNetworkKindFinalizer is attached to a PodNetworkKind to prevent deletion
// while pod network objects belonging to it still exist in the cluster.
const PodNetworkKindFinalizer = "multinetwork.networking.x-k8s.io/pod-network-kind-protection"

// PodNetworkKindReconciler reconciles PodNetworkKind resources to ensure their implementation types exist and are ready,
// and protects them from deletion while pod network objects belonging to them exist.
type PodNetworkKindReconciler struct {
	customResourceDefinitionIndexer cache.Indexer
	podNetworkKindIndexer           cache.Indexer
	podNetworkKindLister            v1alpha1networkkindlisters.PodNetworkKindLister
	podNetworkKindClient            v1alpha1client.PodNetworkKindInterface
	clientset                       clientset.Interface
	podNetworkWatcher               *PodNetworkWatcher
}

// NewPodNetworkKindReconciler creates a new PodNetworkKindReconciler.
func NewPodNetworkKindReconciler(
	customResourceDefinitionIndexer cache.Indexer,
	podNetworkKindIndexer cache.Indexer,
	podNetworkKindLister v1alpha1networkkindlisters.PodNetworkKindLister,
	podNetworkKindClient v1alpha1client.PodNetworkKindInterface,
	clientset clientset.Interface,
	podNetworkWatcher *PodNetworkWatcher,
) *PodNetworkKindReconciler {
	return &PodNetworkKindReconciler{
		customResourceDefinitionIndexer: customResourceDefinitionIndexer,
		podNetworkKindIndexer:           podNetworkKindIndexer,
		podNetworkKindLister:            podNetworkKindLister,
		podNetworkKindClient:            podNetworkKindClient,
		clientset:                       clientset,
		podNetworkWatcher:               podNetworkWatcher,
	}
}

// Reconcile manages the deletion protection finalizer of the specified PodNetworkKind and updates its
// ImplementationTypeReady condition.
func (pnkr *PodNetworkKindReconciler) Reconcile(ctx context.Context, podNetworkKindName string) error {
	pnk, err := pnkr.podNetworkKindLister.Get(podNetworkKindName)
	if err != nil {
		if apierrors.IsNotFound(err) {
			// The pod network objects of a GroupKind are no longer watched once no PodNetworkKind references it.
			pnkr.podNetworkWatcher.StopFunc(func(groupKind schema.GroupKind) bool {
				objs, err := pnkr.podNetworkKindIndexer.ByIndex(implementationTypePodNetworkKindIndex, groupKind.String())
				return err == nil && len(objs) == 0
			})
			return nil
		}
		return fmt.Errorf("failed to get PodNetworkKind: %w", err)
	}

	podNetworkKind := pnk.DeepCopy()

	deleting := !podNetworkKind.DeletionTimestamp.IsZero()
	hasFinalizer := slices.Contains(podNetworkKind.Finalizers, PodNetworkKindFinalizer)

	// The finalizer is added first so the PodNetworkKind is protected regardless of the steps below.
	if !deleting && !hasFinalizer {
		podNetworkKind.Finalizers = append(podNetworkKind.Finalizers, PodNetworkKindFinalizer)
		_, err = pnkr.podNetworkKindClient.Update(ctx, podNetworkKind, metav1.UpdateOptions{})
		if err != nil {
			return fmt.Errorf("failed to add finalizer to PodNetworkKind: %w", err)
		}
		// The update triggers a new reconciliation which handles the status.
		return nil
	}

	group := podNetworkKind.Spec.ImplementationType.Group
	kind := podNetworkKind.Spec.ImplementationType.Kind

	gvr, found, err := pnkr.findResourceType(group, kind)
	if err != nil {
		return fmt.Errorf("failed to find resource type: %w", err)
	}

	// Pod network objects are watched so the deletion of the last one unblocks the deletion of the PodNetworkKind.
	groupKind := schema.GroupKind{Group: group, Kind: kind}
	if found && gvr.Version != "" {
		if err := pnkr.podNetworkWatcher.Watch(groupKind, gvr); err != nil {
			return fmt.Errorf("failed to watch pod networks: %w", err)
		}
	} else {
		pnkr.podNetworkWatcher.Stop(groupKind)
	}

	if deleting && hasFinalizer {
		exist, err := pnkr.podNetworksExist(ctx, groupKind, gvr, found)
		if err != nil {
			return fmt.Errorf("failed to check for existing pod networks: %w", err)
		}
		if !exist {
			podNetworkKind.Finalizers = slices.DeleteFunc(podNetworkKind.Finalizers, func(f string) bool {
				return f == PodNetworkKindFinalizer
			})
			_, err = pnkr.podNetworkKindClient.Update(ctx, podNetworkKind, metav1.UpdateOptions{})
			if err != nil {
				return fmt.Errorf("failed to remove finalizer from PodNetworkKind: %w", err)
			}
			return nil
		}
		// Deletion is blocked until the last pod network object is deleted.
	}

	conflict, err := pnkr.hasTypeConflict(podNetworkKind)
	if err != nil {
		return fmt.Errorf("failed to check for type conflict: %w", err)
	}

	if pnkr.setImplementationTypeReadyCondition(podNetworkKind, found, conflict) {
		_, err := pnkr.podNetworkKindClient.UpdateStatus(ctx, podNetworkKind, metav1.UpdateOptions{})
		if err != nil {
			return fmt.Errorf("failed to update PodNetworkKind status: %w", err)
		}
	}

	return nil
}

// podNetworksExist returns true if at least one pod network object of the GroupKind exists in the cluster.
// No object can exist if the resource type itself does not exist.
func (pnkr *PodNetworkKindReconciler) podNetworksExist(ctx context.Context, groupKind schema.GroupKind, gvr schema.GroupVersionResource, found bool) (bool, error) {
	if !found {
		return false, nil
	}

	if gvr.Version == "" {
		return false, fmt.Errorf("no served version for resource type %s", gvr.GroupResource())
	}

	return pnkr.podNetworkWatcher.Exist(ctx, groupKind)
}

// findResourceType returns the resource (with a served version) for a group and kind.
// It checks CRDs first, then falls back to discovery for built-in resources.
func (pnkr *PodNetworkKindReconciler) findResourceType(group, kind string) (schema.GroupVersionResource, bool, error) {
	objs, err := pnkr.customResourceDefinitionIndexer.ByIndex(
		groupKindCustomResourceDefinitionIndex,
		schema.GroupKind{Group: group, Kind: kind}.String(),
	)
	if err != nil {
		return schema.GroupVersionResource{}, false, fmt.Errorf("failed to get CustomResourceDefinition: %w", err)
	}

	// In Kubernetes, apiextensions-apiserver enforces Group/Kind uniqueness across CRDs,
	// so more than one CRD matching the same GroupKind should be impossible in practice.
	if len(objs) > 1 {
		return schema.GroupVersionResource{}, false, fmt.Errorf("multiple CustomResourceDefinitions found for GroupKind %s/%s", group, kind)
	}

	if len(objs) == 1 {
		crd, ok := objs[0].(*apiextensionsv1.CustomResourceDefinition)
		if !ok {
			return schema.GroupVersionResource{}, false, fmt.Errorf("unexpected type for CustomResourceDefinition: %T", objs[0])
		}
		gvr := schema.GroupVersionResource{Group: group, Resource: crd.Spec.Names.Plural}
		for _, version := range crd.Spec.Versions {
			if version.Served {
				gvr.Version = version.Name
				break
			}
		}
		return gvr, true, nil
	}

	// Fall back to discovery for built-in resources as CRDs were not found.
	if pnkr.clientset != nil && pnkr.clientset.Discovery() != nil {
		_, resourceLists, err := pnkr.clientset.Discovery().ServerGroupsAndResources()
		if err != nil {
			if !discovery.IsGroupDiscoveryFailedError(err) {
				return schema.GroupVersionResource{}, false, fmt.Errorf("failed to discover server resources: %w", err)
			}
			var discoveryErr *discovery.ErrGroupDiscoveryFailed
			if errors.As(err, &discoveryErr) {
				for gv, groupErr := range discoveryErr.Groups {
					if gv.Group == group {
						return schema.GroupVersionResource{}, false, fmt.Errorf("failed to discover resources for group %q: %w", group, groupErr)
					}
				}
			}
		}
		for _, rl := range resourceLists {
			gv, err := schema.ParseGroupVersion(rl.GroupVersion)
			if err != nil {
				continue
			}
			if gv.Group != group {
				continue
			}
			for _, r := range rl.APIResources {
				// Subresources (e.g. pods/status) share the kind of their parent resource.
				if r.Kind == kind && !strings.Contains(r.Name, "/") {
					return gv.WithResource(r.Name), true, nil
				}
			}
		}
	}

	return schema.GroupVersionResource{}, false, nil
}

func (pnkr *PodNetworkKindReconciler) setImplementationTypeReadyCondition(podNetworkKind *v1alpha1.PodNetworkKind, found, conflict bool) bool {
	status := metav1.ConditionTrue
	reason := v1alpha1.PodNetworkKindReasonCompliant
	message := ""

	switch {
	case !found:
		status = metav1.ConditionFalse
		reason = v1alpha1.PodNetworkKindReasonResourceTypeNotFound
		message = "Resource Type not found"
	case conflict:
		status = metav1.ConditionFalse
		reason = v1alpha1.PodNetworkKindReasonTypeConflict
		message = "Another PodNetworkKind already references the same ImplementationType"
	}

	return meta.SetStatusCondition(&podNetworkKind.Status.Conditions, metav1.Condition{
		Type:               v1alpha1.PodNetworkKindConditionImplementationTypeReady,
		Status:             status,
		ObservedGeneration: podNetworkKind.Generation,
		Reason:             reason,
		Message:            message,
	})
}

func (pnkr *PodNetworkKindReconciler) hasTypeConflict(podNetworkKind *v1alpha1.PodNetworkKind) (bool, error) {
	objs, err := pnkr.podNetworkKindIndexer.ByIndex(
		implementationTypePodNetworkKindIndex,
		podNetworkKind.Spec.ImplementationType.String(),
	)
	if err != nil {
		return false, fmt.Errorf("failed to get PodNetworkKinds by implementationType: %w", err)
	}

	for _, obj := range objs {
		other, ok := obj.(*v1alpha1.PodNetworkKind)
		if !ok {
			continue
		}
		if other.Name == podNetworkKind.Name {
			continue
		}

		if other.CreationTimestamp.Before(&podNetworkKind.CreationTimestamp) ||
			other.CreationTimestamp.Equal(&podNetworkKind.CreationTimestamp) {
			return true, nil
		}
	}

	return false, nil
}
