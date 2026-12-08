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
	"sync"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/metadata"
	"k8s.io/client-go/metadata/metadatainformer"
	"k8s.io/client-go/tools/cache"
)

// PodNetworkWatcher watches the pod network objects of the resource types referenced by PodNetworkKinds.
// The resource types are implementation-defined, so one informer is run per watched GroupKind.
type PodNetworkWatcher struct {
	metadataClient metadata.Interface
	// onChange is called with the GroupKind of a pod network object when it is created or deleted.
	onChange func(groupKind schema.GroupKind)

	mu        sync.Mutex
	informers map[schema.GroupKind]podNetworkInformer
}

type podNetworkInformer struct {
	resource schema.GroupVersionResource
	informer cache.SharedIndexInformer
	stop     chan struct{}
}

// NewPodNetworkWatcher creates a new PodNetworkWatcher.
func NewPodNetworkWatcher(metadataClient metadata.Interface, onChange func(groupKind schema.GroupKind)) *PodNetworkWatcher {
	return &PodNetworkWatcher{
		metadataClient: metadataClient,
		onChange:       onChange,
		informers:      map[schema.GroupKind]podNetworkInformer{},
	}
}

// Watch starts watching the pod network objects of the GroupKind served by the resource.
// It does nothing if they are already watched.
func (pnw *PodNetworkWatcher) Watch(groupKind schema.GroupKind, resource schema.GroupVersionResource) error {
	pnw.mu.Lock()
	defer pnw.mu.Unlock()

	if current, exists := pnw.informers[groupKind]; exists {
		if current.resource == resource {
			return nil
		}
		// The resource serving the GroupKind has changed (e.g. another version is now served).
		close(current.stop)
		delete(pnw.informers, groupKind)
	}

	informer := metadatainformer.NewFilteredMetadataInformer(
		pnw.metadataClient, resource, metav1.NamespaceAll, 0, cache.Indexers{}, nil,
	).Informer()

	if _, err := informer.AddEventHandler(cache.ResourceEventHandlerFuncs{
		AddFunc:    func(interface{}) { pnw.onChange(groupKind) },
		DeleteFunc: func(interface{}) { pnw.onChange(groupKind) },
	}); err != nil {
		return fmt.Errorf("failed to add event handler for %s: %w", resource.GroupResource(), err)
	}

	stop := make(chan struct{})
	go informer.Run(stop)

	pnw.informers[groupKind] = podNetworkInformer{resource: resource, informer: informer, stop: stop}

	return nil
}

// errPodNetworksNotSynced is returned while the pod network objects of a GroupKind are not yet known,
// for example when the watch has just started or when the RBAC permissions to list and watch them are missing.
var errPodNetworksNotSynced = errors.New("pod networks are not synced")

// Exist returns true if at least one pod network object of the GroupKind exists.
func (pnw *PodNetworkWatcher) Exist(ctx context.Context, groupKind schema.GroupKind) (bool, error) {
	pnw.mu.Lock()
	current, exists := pnw.informers[groupKind]
	pnw.mu.Unlock()

	if !exists || !current.informer.HasSynced() {
		return false, fmt.Errorf("%w: %s", errPodNetworksNotSynced, groupKind)
	}

	if len(current.informer.GetStore().ListKeys()) > 0 {
		return true, nil
	}

	// The cache may be late, the absence of pod network objects is confirmed with the API server.
	list, err := pnw.metadataClient.Resource(current.resource).List(ctx, metav1.ListOptions{Limit: 1})
	if err != nil {
		return false, fmt.Errorf("failed to list %s: %w", current.resource.GroupResource(), err)
	}

	return len(list.Items) > 0, nil
}

// Stop stops watching the pod network objects of the GroupKind.
func (pnw *PodNetworkWatcher) Stop(groupKind schema.GroupKind) {
	pnw.StopFunc(func(gk schema.GroupKind) bool { return gk == groupKind })
}

// StopAll stops watching all pod network objects.
func (pnw *PodNetworkWatcher) StopAll() {
	pnw.StopFunc(func(schema.GroupKind) bool { return true })
}

// StopFunc stops watching the pod network objects of the GroupKinds for which shouldStop returns true.
func (pnw *PodNetworkWatcher) StopFunc(shouldStop func(groupKind schema.GroupKind) bool) {
	pnw.mu.Lock()
	defer pnw.mu.Unlock()

	for groupKind, current := range pnw.informers {
		if shouldStop(groupKind) {
			close(current.stop)
			delete(pnw.informers, groupKind)
		}
	}
}
