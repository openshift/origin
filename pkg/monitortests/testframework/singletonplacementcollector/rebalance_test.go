package singletonplacementcollector

import (
	"context"
	"errors"
	"sort"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	policyv1 "k8s.io/api/policy/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"
	clienttesting "k8s.io/client-go/testing"
)

func TestPodsToRebalance(t *testing.T) {
	masters := []string{"master-0", "master-1", "master-2"}
	pod := func(name, nodeName string, requestMB int64) controlPlanePod {
		return controlPlanePod{namespace: "openshift-a", podName: name, nodeName: nodeName, memoryRequestBytes: requestMB * bytesPerMB}
	}

	tests := []struct {
		name     string
		pods     []controlPlanePod
		expected []string
	}{
		{
			name: "balanced",
			pods: []controlPlanePod{pod("a", "master-0", 50), pod("b", "master-1", 50), pod("c", "master-2", 50), pod("d", "master-0", 50)},
		},
		{
			name: "one overloaded master sheds down to an even share, largest requests first",
			pods: []controlPlanePod{
				pod("a", "master-0", 10), pod("b", "master-0", 300), pod("c", "master-0", 50),
				pod("d", "master-0", 100), pod("e", "master-0", 50), pod("f", "master-1", 50),
			},
			expected: []string{"b", "d", "c"},
		},
		{
			name: "empty master after upgrade, both loaded masters shed",
			pods: []controlPlanePod{
				pod("a", "master-0", 50), pod("b", "master-0", 50), pod("c", "master-0", 50), pod("d", "master-0", 50), pod("e", "master-0", 50),
				pod("f", "master-1", 50), pod("g", "master-1", 50), pod("h", "master-1", 50), pod("i", "master-1", 50),
			},
			expected: []string{"a", "b", "f"},
		},
		{
			name: "uneven count, only the most loaded master keeps the extra pod",
			pods: []controlPlanePod{
				pod("a", "master-0", 50), pod("b", "master-0", 50),
				pod("c", "master-1", 50), pod("d", "master-1", 50),
			},
			expected: []string{"c"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var names []string
			for _, p := range podsToRebalance(masters, tt.pods) {
				names = append(names, p.podName)
			}
			assert.Equal(t, tt.expected, names)
		})
	}
}

func readyMasters(notReady ...string) []runtime.Object {
	skip := map[string]bool{}
	for _, name := range notReady {
		skip[name] = true
	}
	objs := threeMasters()
	for _, obj := range objs {
		n := obj.(*corev1.Node)
		status := corev1.ConditionTrue
		if skip[n.Name] {
			status = corev1.ConditionFalse
		}
		n.Status.Conditions = []corev1.NodeCondition{{Type: corev1.NodeReady, Status: status}}
	}
	return objs
}

// readySingleton is a singleton whose Deployment reports one ready replica, as it would once the
// replacement for a deleted pod is up.
func readySingleton(namespace, name, nodeName string) []runtime.Object {
	objs := singleton(namespace, name, nodeName, 1, "50Mi")
	objs[0].(*appsv1.Deployment).Status = appsv1.DeploymentStatus{Replicas: 1, UpdatedReplicas: 1, ReadyReplicas: 1, AvailableReplicas: 1}
	return objs
}

// evictPods stands in for the eviction subresource and the ReplicaSet controller: an evicted pod
// is removed and, when replacementNode is not empty, a Ready replacement is created on that node
// in the same ReplicaSet.
func evictPods(t *testing.T, client *fake.Clientset, replacementNode string) {
	client.PrependReactor("create", "pods", func(action clienttesting.Action) (bool, runtime.Object, error) {
		if action.GetSubresource() != "eviction" {
			return false, nil, nil
		}
		gvr := corev1.SchemeGroupVersion.WithResource("pods")
		name := action.(clienttesting.CreateAction).GetObject().(*policyv1.Eviction).Name
		obj, err := client.Tracker().Get(gvr, action.GetNamespace(), name)
		require.NoError(t, err)
		require.NoError(t, client.Tracker().Delete(gvr, action.GetNamespace(), name))
		if replacementNode != "" {
			replacement := obj.(*corev1.Pod).DeepCopy()
			replacement.Name += "-new"
			replacement.Spec.NodeName = replacementNode
			replacement.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}
			require.NoError(t, client.Tracker().Add(replacement))
		}
		return true, nil, nil
	})
}

// denyEvictions makes every eviction fail the way a violated PodDisruptionBudget does.
func denyEvictions(client *fake.Clientset) {
	client.PrependReactor("create", "pods", func(action clienttesting.Action) (bool, runtime.Object, error) {
		if action.GetSubresource() != "eviction" {
			return false, nil, nil
		}
		return true, nil, apierrors.NewTooManyRequests("Cannot evict pod as it would violate the pod's disruption budget.", 10)
	})
}

// evictedPods returns the namespaces of the pods an eviction was requested for, and fails the
// test if any pod was deleted directly, which would bypass PodDisruptionBudgets.
func evictedPods(t *testing.T, client *fake.Clientset) []string {
	var names []string
	for _, action := range client.Actions() {
		if action.GetResource().Resource != "pods" {
			continue
		}
		if action.GetVerb() == "delete" {
			t.Errorf("pod %s/%s was deleted directly instead of evicted", action.GetNamespace(), action.(clienttesting.DeleteAction).GetName())
		}
		if action.GetVerb() == "create" && action.GetSubresource() == "eviction" {
			names = append(names, action.GetNamespace())
		}
	}
	sort.Strings(names)
	return names
}

func TestRebalanceSingletons(t *testing.T) {
	overloaded := func(nodes []runtime.Object) []runtime.Object {
		objs := nodes
		objs = append(objs, readySingleton("openshift-a", "a", "master-0")...)
		objs = append(objs, readySingleton("openshift-b", "b", "master-0")...)
		objs = append(objs, readySingleton("openshift-c", "c", "master-0")...)
		objs = append(objs, readySingleton("openshift-d", "d", "master-1")...)
		return objs
	}

	t.Run("evicts the excess from the overloaded master", func(t *testing.T) {
		client := fake.NewSimpleClientset(overloaded(readyMasters())...)
		evictPods(t, client, "master-2")
		require.NoError(t, rebalanceSingletons(context.Background(), client, time.Millisecond, time.Second))
		// 4 pods over 3 masters: master-0 keeps 2, so one of its three equal pods is evicted (first by name)
		assert.Equal(t, []string{"openshift-a"}, evictedPods(t, client))
	})

	t.Run("leaves pods whose eviction a PodDisruptionBudget denies", func(t *testing.T) {
		client := fake.NewSimpleClientset(overloaded(readyMasters())...)
		denyEvictions(client)
		require.NoError(t, rebalanceSingletons(context.Background(), client, time.Millisecond, 50*time.Millisecond))
		assert.Equal(t, []string{"openshift-a"}, evictedPods(t, client))
		pods, err := client.CoreV1().Pods("openshift-a").List(context.Background(), metav1.ListOptions{})
		require.NoError(t, err)
		assert.Len(t, pods.Items, 1, "the denied pod must still be there")
	})

	t.Run("waits for the pods already evicted when a later eviction fails", func(t *testing.T) {
		// six pods on master-0 leaves it with two, so four are evicted in name order: a, b, c, d
		objs := readyMasters()
		for _, name := range []string{"a", "b", "c", "d", "e", "f"} {
			objs = append(objs, readySingleton("openshift-"+name, name, "master-0")...)
		}
		client := fake.NewSimpleClientset(objs...)
		evictPods(t, client, "master-1")
		client.PrependReactor("create", "pods", func(action clienttesting.Action) (bool, runtime.Object, error) {
			if action.GetSubresource() == "eviction" && action.GetNamespace() == "openshift-b" {
				return true, nil, apierrors.NewInternalError(errors.New("boom"))
			}
			return false, nil, nil
		})
		err := rebalanceSingletons(context.Background(), client, time.Millisecond, time.Second)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "failed to evict pod openshift-b/b-abc123-xyz")
		// the pod evicted before the failure was waited on: recovery reads its Deployment, which only
		// happens once a Ready replacement was found. Nothing after the failure was evicted.
		var checkedDeployment bool
		for _, action := range client.Actions() {
			if action.GetVerb() == "get" && action.GetResource().Resource == "deployments" && action.GetNamespace() == "openshift-a" {
				checkedDeployment = true
			}
		}
		assert.True(t, checkedDeployment, "recovery of the pod evicted before the failure was not awaited")
		assert.Equal(t, []string{"openshift-a", "openshift-b"}, evictedPods(t, client))
	})

	t.Run("skips when a master is not ready", func(t *testing.T) {
		client := fake.NewSimpleClientset(overloaded(readyMasters("master-2"))...)
		evictPods(t, client, "master-2")
		require.NoError(t, rebalanceSingletons(context.Background(), client, time.Millisecond, time.Second))
		assert.Empty(t, evictedPods(t, client))
	})

	t.Run("errors when no replacement pod comes up", func(t *testing.T) {
		client := fake.NewSimpleClientset(overloaded(readyMasters())...)
		evictPods(t, client, "")
		err := rebalanceSingletons(context.Background(), client, time.Millisecond, 50*time.Millisecond)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "no ready replacement for openshift-a/a-abc123-xyz")
	})

	t.Run("errors when the deployment never reports ready", func(t *testing.T) {
		objs := overloaded(readyMasters())
		objs[len(threeMasters())].(*appsv1.Deployment).Status.ReadyReplicas = 0
		client := fake.NewSimpleClientset(objs...)
		evictPods(t, client, "master-2")
		err := rebalanceSingletons(context.Background(), client, time.Millisecond, 50*time.Millisecond)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "deployment openshift-a/a not ready")
	})

	t.Run("errors when the replacement lands back on the overloaded master", func(t *testing.T) {
		client := fake.NewSimpleClientset(overloaded(readyMasters())...)
		evictPods(t, client, "master-0")
		err := rebalanceSingletons(context.Background(), client, time.Millisecond, time.Second)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "did not improve placement")
	})
}
