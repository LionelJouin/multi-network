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
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/wait"
	k8stesting "k8s.io/client-go/testing"
)

func TestPodNetworkWatcher(t *testing.T) {
	groupKind := schema.GroupKind{Group: "example.com", Kind: "MyNetwork"}
	resource := schema.GroupVersionResource{Group: "example.com", Version: "v1", Resource: "mynetworks"}
	podNetwork := &metav1.PartialObjectMetadata{
		TypeMeta:   metav1.TypeMeta{APIVersion: "example.com/v1", Kind: "MyNetwork"},
		ObjectMeta: metav1.ObjectMeta{Name: "my-network", Namespace: "default"},
	}

	waitFor := func(t *testing.T, description string, condition func() bool) {
		t.Helper()
		if err := wait.PollUntilContextTimeout(t.Context(), time.Millisecond, 2*time.Second, true, func(context.Context) (bool, error) {
			return condition(), nil
		}); err != nil {
			t.Fatalf("timed out waiting for %s", description)
		}
	}

	t.Run("not synced when not watched", func(t *testing.T) {
		podNetworkWatcher := NewPodNetworkWatcher(newFakeMetadataClient(podNetwork), func(schema.GroupKind) {})

		if _, err := podNetworkWatcher.Exist(t.Context(), groupKind); !errors.Is(err, errPodNetworksNotSynced) {
			t.Errorf("expected error %v, got %v", errPodNetworksNotSynced, err)
		}
	})

	t.Run("reports existing pod networks and notifies their creation and deletion", func(t *testing.T) {
		fakeMetadataClient := newFakeMetadataClient(podNetwork)
		changed := make(chan schema.GroupKind, 2)
		podNetworkWatcher := NewPodNetworkWatcher(fakeMetadataClient, func(gk schema.GroupKind) { changed <- gk })
		expectChange := func(description string) {
			t.Helper()
			select {
			case gk := <-changed:
				if gk != groupKind {
					t.Errorf("expected %s of %v to be notified, got %v", description, groupKind, gk)
				}
			case <-time.After(2 * time.Second):
				t.Fatalf("timed out waiting for the %s to be notified", description)
			}
		}
		t.Cleanup(podNetworkWatcher.StopAll)

		if err := podNetworkWatcher.Watch(groupKind, resource); err != nil {
			t.Fatalf("Watch() error = %v", err)
		}
		// Watching again the same resource is a no-op.
		if err := podNetworkWatcher.Watch(groupKind, resource); err != nil {
			t.Fatalf("Watch() error = %v", err)
		}

		expectChange("creation")
		waitFor(t, "a pod network to exist", func() bool {
			exist, _ := podNetworkWatcher.Exist(t.Context(), groupKind)
			return exist
		})

		if err := fakeMetadataClient.Resource(resource).Namespace("default").Delete(t.Context(), "my-network", metav1.DeleteOptions{}); err != nil {
			t.Fatalf("failed to delete pod network: %v", err)
		}

		expectChange("deletion")
		if exist, err := podNetworkWatcher.Exist(t.Context(), groupKind); exist || err != nil {
			t.Errorf("expected no pod network to exist, got exist=%v err=%v", exist, err)
		}
	})

	t.Run("absence of pod networks is confirmed with the API server", func(t *testing.T) {
		fakeMetadataClient := newFakeMetadataClient()
		podNetworkWatcher := NewPodNetworkWatcher(fakeMetadataClient, func(schema.GroupKind) {})
		t.Cleanup(podNetworkWatcher.StopAll)

		if err := podNetworkWatcher.Watch(groupKind, resource); err != nil {
			t.Fatalf("Watch() error = %v", err)
		}
		waitFor(t, "pod networks to be synced", func() bool {
			_, err := podNetworkWatcher.Exist(t.Context(), groupKind)
			return err == nil
		})

		fakeMetadataClient.PrependReactor("list", "mynetworks", func(k8stesting.Action) (bool, runtime.Object, error) {
			return true, nil, fmt.Errorf("list failed")
		})
		if _, err := podNetworkWatcher.Exist(t.Context(), groupKind); err == nil || errors.Is(err, errPodNetworksNotSynced) {
			t.Errorf("expected a list error, got %v", err)
		}
	})

	t.Run("watch is restarted when the resource changes", func(t *testing.T) {
		podNetworkWatcher := NewPodNetworkWatcher(newFakeMetadataClient(podNetwork), func(schema.GroupKind) {})
		t.Cleanup(podNetworkWatcher.StopAll)

		otherResource := schema.GroupVersionResource{Group: "example.com", Version: "v2", Resource: "mynetworks"}
		if err := podNetworkWatcher.Watch(groupKind, otherResource); err != nil {
			t.Fatalf("Watch() error = %v", err)
		}
		if err := podNetworkWatcher.Watch(groupKind, resource); err != nil {
			t.Fatalf("Watch() error = %v", err)
		}

		waitFor(t, "a pod network to exist", func() bool {
			exist, _ := podNetworkWatcher.Exist(t.Context(), groupKind)
			return exist
		})
	})

	t.Run("stop", func(t *testing.T) {
		podNetworkWatcher := NewPodNetworkWatcher(newFakeMetadataClient(podNetwork), func(schema.GroupKind) {})
		t.Cleanup(podNetworkWatcher.StopAll)

		otherGroupKind := schema.GroupKind{Group: "example.com", Kind: "OtherNetwork"}
		otherResource := schema.GroupVersionResource{Group: "example.com", Version: "v1", Resource: "othernetworks"}
		for gk, r := range map[schema.GroupKind]schema.GroupVersionResource{groupKind: resource, otherGroupKind: otherResource} {
			if err := podNetworkWatcher.Watch(gk, r); err != nil {
				t.Fatalf("Watch() error = %v", err)
			}
		}

		podNetworkWatcher.Stop(groupKind)
		if len(podNetworkWatcher.informers) != 1 {
			t.Errorf("expected 1 watch after Stop, got %d", len(podNetworkWatcher.informers))
		}

		podNetworkWatcher.StopAll()
		if len(podNetworkWatcher.informers) != 0 {
			t.Errorf("expected no watch after StopAll, got %d", len(podNetworkWatcher.informers))
		}
	})
}
