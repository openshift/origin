package singletonplacementcollector

import (
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/utils/ptr"
)

const bytesPerMB = 1024 * 1024

var testNow = time.Date(2026, 10, 15, 12, 0, 0, 0, time.UTC)

func node(name string, roles ...string) *corev1.Node {
	labels := map[string]string{}
	for _, role := range roles {
		labels["node-role.kubernetes.io/"+role] = ""
	}
	return &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: name, Labels: labels}}
}

func threeMasters() []runtime.Object {
	return []runtime.Object{node("master-0", "master"), node("master-1", "master"), node("master-2", "control-plane"), node("worker-0", "worker")}
}

// singleton creates a Deployment, its ReplicaSet and one Running pod with the given memory
// requests per container, created an hour before testNow.
func singleton(namespace, name, nodeName string, replicas int32, memoryRequests ...string) []runtime.Object {
	rsName := name + "-abc123"
	var containers []corev1.Container
	for _, req := range memoryRequests {
		containers = append(containers, corev1.Container{
			Resources: corev1.ResourceRequirements{Requests: corev1.ResourceList{corev1.ResourceMemory: resource.MustParse(req)}},
		})
	}
	return []runtime.Object{
		&appsv1.Deployment{
			ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: name},
			Spec:       appsv1.DeploymentSpec{Replicas: ptr.To(replicas)},
		},
		&appsv1.ReplicaSet{ObjectMeta: metav1.ObjectMeta{
			Namespace:       namespace,
			Name:            rsName,
			OwnerReferences: []metav1.OwnerReference{{Kind: "Deployment", Name: name, Controller: ptr.To(true)}},
		}},
		&corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Namespace:         namespace,
				Name:              rsName + "-xyz",
				CreationTimestamp: metav1.NewTime(testNow.Add(-time.Hour)),
				OwnerReferences:   []metav1.OwnerReference{{Kind: "ReplicaSet", Name: rsName, Controller: ptr.To(true)}},
			},
			Spec:   corev1.PodSpec{NodeName: nodeName, Containers: containers},
			Status: corev1.PodStatus{Phase: corev1.PodRunning},
		},
	}
}

func withPhase(objs []runtime.Object, phase corev1.PodPhase) []runtime.Object {
	objs[2].(*corev1.Pod).Status.Phase = phase
	return objs
}

// replaced moves the singleton's pod to a new name and node, as if it was rescheduled.
func replaced(objs []runtime.Object, podName, nodeName string) []runtime.Object {
	pod := objs[2].(*corev1.Pod)
	pod.Name = podName
	pod.Spec.NodeName = nodeName
	return objs
}

func objects(groups ...[]runtime.Object) []runtime.Object {
	var ret []runtime.Object
	for _, g := range groups {
		ret = append(ret, g...)
	}
	return ret
}
