// Copyright 2026 The HAMi Authors.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//	http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package brgpu

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/Project-HAMi/biren-device-plugin/pkg/utils"
	"github.com/Project-HAMi/biren-device-plugin/pkg/utils/nodelock"
	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	pluginapi "k8s.io/kubelet/pkg/apis/deviceplugin/v1beta1"
)

type fakeKubeState struct {
	mu         sync.Mutex
	node       *v1.Node
	pods       map[string]*v1.Pod
	onPodPatch func(pod *v1.Pod, annos map[string]*string)
}

func (s *fakeKubeState) reset(node *v1.Node, pods ...*v1.Pod) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.node = node
	s.pods = make(map[string]*v1.Pod, len(pods))
	for _, p := range pods {
		s.pods[p.Namespace+"/"+p.Name] = p
	}
	s.onPodPatch = nil
}

func (s *fakeKubeState) getPod(ns, name string) *v1.Pod {
	s.mu.Lock()
	defer s.mu.Unlock()
	p := s.pods[ns+"/"+name]
	if p == nil {
		return nil
	}
	return p.DeepCopy()
}

func (s *fakeKubeState) getNode() *v1.Node {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.node == nil {
		return nil
	}
	return s.node.DeepCopy()
}

func (s *fakeKubeState) serveHTTP(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()

	w.Header().Set("Content-Type", "application/json")
	path := r.URL.Path

	switch {
	case strings.HasPrefix(path, "/api/v1/nodes/"):
		name := strings.TrimPrefix(path, "/api/v1/nodes/")
		if s.node == nil || s.node.Name != name {
			http.Error(w, `{"kind":"Status","apiVersion":"v1","status":"Failure","reason":"NotFound","code":404}`, http.StatusNotFound)
			return
		}
		if r.Method == http.MethodPatch {
			applyAnnotationMergePatch(r, &s.node.Annotations)
		}
		_ = json.NewEncoder(w).Encode(s.node)

	case path == "/api/v1/pods":
		list := v1.PodList{
			TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "PodList"},
		}
		for _, p := range s.pods {
			list.Items = append(list.Items, *p.DeepCopy())
		}
		_ = json.NewEncoder(w).Encode(list)

	case strings.HasPrefix(path, "/api/v1/namespaces/"):
		// /api/v1/namespaces/<ns>/pods/<name>
		parts := strings.Split(strings.TrimPrefix(path, "/api/v1/namespaces/"), "/")
		if len(parts) != 3 || parts[1] != "pods" {
			http.NotFound(w, r)
			return
		}
		key := parts[0] + "/" + parts[2]
		pod := s.pods[key]
		if pod == nil {
			http.Error(w, `{"kind":"Status","apiVersion":"v1","status":"Failure","reason":"NotFound","code":404}`, http.StatusNotFound)
			return
		}
		if r.Method == http.MethodPatch {
			annos := applyAnnotationMergePatch(r, &pod.Annotations)
			if s.onPodPatch != nil {
				s.onPodPatch(pod, annos)
			}
		}
		_ = json.NewEncoder(w).Encode(pod)

	default:
		http.NotFound(w, r)
	}
}

func applyAnnotationMergePatch(r *http.Request, target *map[string]string) map[string]*string {
	body, _ := io.ReadAll(r.Body)
	var patch struct {
		Metadata struct {
			Annotations map[string]*string `json:"annotations"`
		} `json:"metadata"`
	}
	_ = json.Unmarshal(body, &patch)
	if *target == nil {
		*target = make(map[string]string)
	}
	for k, v := range patch.Metadata.Annotations {
		if v == nil {
			delete(*target, k)
		} else {
			(*target)[k] = *v
		}
	}
	return patch.Metadata.Annotations
}

var (
	sharedFakeOnce    sync.Once
	sharedFakeState   = &fakeKubeState{}
	sharedFakeServer  *httptest.Server
	sharedFakeTempDir string
)

func TestMain(m *testing.M) {
	code := m.Run()
	if sharedFakeServer != nil {
		sharedFakeServer.Close()
	}
	if sharedFakeTempDir != "" {
		_ = os.RemoveAll(sharedFakeTempDir)
	}
	os.Exit(code)
}

func setupFakeKube(t *testing.T, node string) *fakeKubeState {
	t.Helper()
	sharedFakeOnce.Do(func() {
		sharedFakeServer = httptest.NewServer(http.HandlerFunc(sharedFakeState.serveHTTP))
		dir, err := os.MkdirTemp("", "biren-kubeconfig-*")
		if err != nil {
			t.Fatalf("mkdir temp: %v", err)
		}
		sharedFakeTempDir = dir
		kcPath := filepath.Join(dir, "config")
		kc := fmt.Sprintf(`apiVersion: v1
kind: Config
clusters:
- name: fake
  cluster:
    server: %s
contexts:
- name: fake
  context:
    cluster: fake
    user: fake
current-context: fake
users:
- name: fake
  user: {}
`, sharedFakeServer.URL)
		if err := os.WriteFile(kcPath, []byte(kc), 0600); err != nil {
			t.Fatalf("write kubeconfig: %v", err)
		}
		_ = os.Setenv("KUBECONFIG", kcPath)
	})
	origNode := *nodeName
	*nodeName = node
	t.Cleanup(func() {
		*nodeName = origNode
	})
	return sharedFakeState
}

func newTestPlugin() *Plugin {
	return &Plugin{
		Runtime: string(RuntimeRunc),
		BRGPUs: DevicesInfoList{
			{
				Instances: []Instance{
					{CardID: "card-0"},
					{CardID: "card-1"},
				},
			},
		},
	}
}

func newTestPod(ns, name, node, allocAnno string, containers int) *v1.Pod {
	ctrs := make([]v1.Container, containers)
	for i := 0; i < containers; i++ {
		ctrs[i] = v1.Container{Name: fmt.Sprintf("c%d", i)}
	}
	return &v1.Pod{
		TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "Pod"},
		ObjectMeta: metav1.ObjectMeta{
			Namespace: ns,
			Name:      name,
			Annotations: map[string]string{
				utils.BindTimeAnnotations:                "1700000000",
				utils.DeviceBindPhase:                    utils.DeviceBindAllocating,
				utils.AssignedNodeAnnotations:            node,
				utils.InRequestDevices[utils.DeviceType]: allocAnno,
			},
		},
		Spec:   v1.PodSpec{NodeName: node, Containers: ctrs},
		Status: v1.PodStatus{Phase: v1.PodPending},
	}
}

func newTestNode(name, lockVal string) *v1.Node {
	annos := map[string]string{}
	if lockVal != "" {
		annos[nodelock.NodeLockKey] = lockVal
	}
	return &v1.Node{
		TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "Node"},
		ObjectMeta: metav1.ObjectMeta{
			Name:            name,
			ResourceVersion: "1",
			Annotations:     annos,
		},
	}
}

func TestAllocate(t *testing.T) {
	const testNode = "node-1"
	state := setupFakeKube(t, testNode)

	t.Run("no pending pod returns error without panic", func(t *testing.T) {
		state.reset(newTestNode(testNode, ""))
		p := newTestPlugin()

		resp, err := p.Allocate(context.Background(), &pluginapi.AllocateRequest{
			ContainerRequests: []*pluginapi.ContainerAllocateRequest{
				{DevicesIDs: []string{"card-0"}},
			},
		})
		if err == nil {
			t.Fatalf("expected error, got resp=%+v", resp)
		}
	})

	t.Run("single container sets bind-phase to success and releases own node lock", func(t *testing.T) {
		pod := newTestPod("default", "p1", testNode, "card-0,Biren,1024,10:", 1)
		lock := "2026-12-25T10:00:00Z,default,p1"
		state.reset(newTestNode(testNode, lock), pod)
		p := newTestPlugin()

		resp, err := p.Allocate(context.Background(), &pluginapi.AllocateRequest{
			ContainerRequests: []*pluginapi.ContainerAllocateRequest{
				{DevicesIDs: []string{"card-0"}},
			},
		})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if len(resp.ContainerResponses) != 1 {
			t.Fatalf("got %d container responses, want 1", len(resp.ContainerResponses))
		}

		gotPod := state.getPod("default", "p1")
		if phase := gotPod.Annotations[utils.DeviceBindPhase]; phase != utils.DeviceBindSuccess {
			t.Errorf("bind-phase = %q, want %q", phase, utils.DeviceBindSuccess)
		}
		gotNode := state.getNode()
		if _, exists := gotNode.Annotations[nodelock.NodeLockKey]; exists {
			t.Errorf("expected node lock to be released, still %q", gotNode.Annotations[nodelock.NodeLockKey])
		}
	})

	t.Run("multi-container pod sets bind-phase to success only after last container", func(t *testing.T) {
		pod := newTestPod("default", "p2", testNode, "card-0,Biren,1024,10:;card-1,Biren,1024,10:;", 2)
		lock := "2026-12-25T10:00:00Z,default,p2"
		state.reset(newTestNode(testNode, lock), pod)
		p := newTestPlugin()

		// First container
		if _, err := p.Allocate(context.Background(), &pluginapi.AllocateRequest{
			ContainerRequests: []*pluginapi.ContainerAllocateRequest{
				{DevicesIDs: []string{"card-0"}},
			},
		}); err != nil {
			t.Fatalf("first container Allocate error: %v", err)
		}

		afterFirst := state.getPod("default", "p2")
		if phase := afterFirst.Annotations[utils.DeviceBindPhase]; phase != utils.DeviceBindAllocating {
			t.Errorf("after first container, bind-phase = %q, want %q", phase, utils.DeviceBindAllocating)
		}
		if _, exists := state.getNode().Annotations[nodelock.NodeLockKey]; !exists {
			t.Errorf("after first container, node lock should still be held")
		}

		// Second (last) container
		if _, err := p.Allocate(context.Background(), &pluginapi.AllocateRequest{
			ContainerRequests: []*pluginapi.ContainerAllocateRequest{
				{DevicesIDs: []string{"card-1"}},
			},
		}); err != nil {
			t.Fatalf("second container Allocate error: %v", err)
		}

		afterSecond := state.getPod("default", "p2")
		if phase := afterSecond.Annotations[utils.DeviceBindPhase]; phase != utils.DeviceBindSuccess {
			t.Errorf("after second container, bind-phase = %q, want %q", phase, utils.DeviceBindSuccess)
		}
		if _, exists := state.getNode().Annotations[nodelock.NodeLockKey]; exists {
			t.Errorf("after second container, expected node lock to be released")
		}
	})

	t.Run("does not release node lock owned by another pod", func(t *testing.T) {
		pod := newTestPod("default", "p3", testNode, "card-0,Biren,1024,10:", 1)
		lock := "2026-12-25T10:00:00Z,default,p3"
		otherLock := "2026-12-25T10:01:00Z,default,other-pod"
		state.reset(newTestNode(testNode, lock), pod)
		// Simulate another pod taking ownership of the node lock before defer runs.
		state.mu.Lock()
		state.onPodPatch = func(_ *v1.Pod, annos map[string]*string) {
			if _, ok := annos[utils.InRequestDevices[utils.DeviceType]]; ok {
				state.node.Annotations[nodelock.NodeLockKey] = otherLock
			}
		}
		state.mu.Unlock()
		p := newTestPlugin()

		if _, err := p.Allocate(context.Background(), &pluginapi.AllocateRequest{
			ContainerRequests: []*pluginapi.ContainerAllocateRequest{
				{DevicesIDs: []string{"card-0"}},
			},
		}); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}

		if got := state.getNode().Annotations[nodelock.NodeLockKey]; got != otherLock {
			t.Errorf("node lock = %q, want %q (must not bypass owner check)", got, otherLock)
		}
	})

	t.Run("failed allocation does not set bind-phase to success", func(t *testing.T) {
		pod := newTestPod("default", "p4", testNode, "card-unknown,Biren,1024,10:", 1)
		lock := "2026-12-25T10:00:00Z,default,p4"
		state.reset(newTestNode(testNode, lock), pod)
		p := newTestPlugin()

		if _, err := p.Allocate(context.Background(), &pluginapi.AllocateRequest{
			ContainerRequests: []*pluginapi.ContainerAllocateRequest{
				{DevicesIDs: []string{"card-unknown"}},
			},
		}); err == nil {
			t.Fatalf("expected error for unknown device")
		}

		gotPod := state.getPod("default", "p4")
		if phase := gotPod.Annotations[utils.DeviceBindPhase]; phase == utils.DeviceBindSuccess {
			t.Errorf("failed allocation must not set bind-phase to %q", utils.DeviceBindSuccess)
		}
	})
}
