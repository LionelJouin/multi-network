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
	"k8s.io/apimachinery/pkg/types"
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

// PodNetworkKindInUseAnnotation is set on a PodNetworkKind while pod network objects belonging to it
// exist in the cluster. The deletion of a PodNetworkKind having this annotation is rejected by the
// ValidatingAdmissionPolicy deployed with the controller.
const PodNetworkKindInUseAnnotation = "multinetwork.networking.x-k8s.io/in-use"

// PodNetworkKindReconciler reconciles PodNetworkKind resources to ensure their implementation types exist and are ready,
// and marks them as in use while pod network objects belonging to them exist.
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

// Reconcile manages the in-use annotation of the specified PodNetworkKind and updates its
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

	group := podNetworkKind.Spec.ImplementationType.Group
	kind := podNetworkKind.Spec.ImplementationType.Kind

	gvr, found, err := pnkr.findResourceType(group, kind)
	if err != nil {
		return fmt.Errorf("failed to find resource type: %w", err)
	}

	updated, err := pnkr.reconcileInUseAnnotation(ctx, podNetworkKind, gvr, found)
	if err != nil {
		return fmt.Errorf("failed to reconcile in-use annotation: %w", err)
	}
	if updated {
		// The update triggers a new reconciliation which handles the status.
		return nil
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

// reconcileInUseAnnotation watches the pod network objects of the resource type and sets the in-use annotation
// on the PodNetworkKind if at least one exists, or removes it otherwise. It returns true if the PodNetworkKind
// has been updated.
func (pnkr *PodNetworkKindReconciler) reconcileInUseAnnotation(
	ctx context.Context,
	podNetworkKind *v1alpha1.PodNetworkKind,
	gvr schema.GroupVersionResource,
	found bool,
) (bool, error) {
	groupKind := schema.GroupKind{
		Group: podNetworkKind.Spec.ImplementationType.Group,
		Kind:  podNetworkKind.Spec.ImplementationType.Kind,
	}
	_, annotated := podNetworkKind.Annotations[PodNetworkKindInUseAnnotation]

	inUse := false
	switch {
	case !found:
		// No pod network object can exist if the resource type itself does not exist.
		pnkr.podNetworkWatcher.Stop(groupKind)
	case gvr.Version == "":
		// Pod network objects cannot be watched without a served version, the annotation is left untouched.
		pnkr.podNetworkWatcher.Stop(groupKind)
		return false, nil
	default:
		if err := pnkr.podNetworkWatcher.Watch(groupKind, gvr); err != nil {
			return false, fmt.Errorf("failed to watch pod networks: %w", err)
		}

		exist, err := pnkr.podNetworkWatcher.Exist(ctx, groupKind)
		if errors.Is(err, errPodNetworksNotSynced) && !annotated {
			// The PodNetworkKind is reconciled again when the watch reports an existing pod network object.
			return false, nil
		}
		if err != nil {
			// The annotation is left untouched until the existence of pod network objects is known.
			return false, fmt.Errorf("failed to check for existing pod networks: %w", err)
		}
		inUse = exist
	}

	if inUse == annotated {
		return false, nil
	}

	// A patch is used so that only the annotation is modified, whatever the version of the PodNetworkKind.
	patch := fmt.Sprintf(`{"metadata":{"annotations":{%q:null}}}`, PodNetworkKindInUseAnnotation)
	if inUse {
		patch = fmt.Sprintf(`{"metadata":{"annotations":{%q:"true"}}}`, PodNetworkKindInUseAnnotation)
	}

	_, err := pnkr.podNetworkKindClient.Patch(ctx, podNetworkKind.Name, types.MergePatchType, []byte(patch), metav1.PatchOptions{})
	if err != nil {
		return false, fmt.Errorf("failed to patch PodNetworkKind: %w", err)
	}

	return true, nil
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
