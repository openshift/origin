// Package singletonplacementcollector contains the singleton operator pod rebalance that runs
// before the e2e suite starts, working around control plane pods piling up on one master after
// rolling reboots during install and upgrade (OCPBUGS-131892).
//
// On main this package also hosts a monitor test that collects placement data. That collector was
// not backported to this release, so only the helpers the rebalance needs live here.
package singletonplacementcollector

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
)

type singletonPod struct {
	namespace          string
	deployment         string
	podName            string
	nodeName           string
	memoryRequestBytes int64
	podAge             time.Duration
}

// listSingletonPods returns the sorted master node names and the running pods on them that belong
// to single-replica Deployments in openshift-* namespaces.
func listSingletonPods(ctx context.Context, kubeClient kubernetes.Interface, now time.Time) ([]string, []singletonPod, error) {
	nodes, err := kubeClient.CoreV1().Nodes().List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, nil, fmt.Errorf("failed to list nodes: %w", err)
	}
	masterSet := map[string]bool{}
	for _, node := range nodes.Items {
		if isMaster(&node) {
			masterSet[node.Name] = true
		}
	}
	masters := make([]string, 0, len(masterSet))
	for name := range masterSet {
		masters = append(masters, name)
	}
	sort.Strings(masters)
	if len(masters) == 0 {
		return masters, nil, nil
	}

	deployments, err := kubeClient.AppsV1().Deployments("").List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, nil, fmt.Errorf("failed to list deployments: %w", err)
	}
	singletonDeployments := map[string]bool{}
	for _, d := range deployments.Items {
		if !strings.HasPrefix(d.Namespace, "openshift-") {
			continue
		}
		// replicas defaults to 1 when unset
		if d.Spec.Replicas == nil || *d.Spec.Replicas == 1 {
			singletonDeployments[d.Namespace+"/"+d.Name] = true
		}
	}

	replicaSets, err := kubeClient.AppsV1().ReplicaSets("").List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, nil, fmt.Errorf("failed to list replicasets: %w", err)
	}
	rsToDeployment := map[string]string{}
	for _, rs := range replicaSets.Items {
		if owner := metav1.GetControllerOf(&rs); owner != nil && owner.Kind == "Deployment" {
			rsToDeployment[rs.Namespace+"/"+rs.Name] = owner.Name
		}
	}

	podList, err := kubeClient.CoreV1().Pods("").List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, nil, fmt.Errorf("failed to list pods: %w", err)
	}
	var pods []singletonPod
	for _, pod := range podList.Items {
		if pod.Status.Phase != corev1.PodRunning || !masterSet[pod.Spec.NodeName] {
			continue
		}
		owner := metav1.GetControllerOf(&pod)
		if owner == nil || owner.Kind != "ReplicaSet" {
			continue
		}
		deployment, ok := rsToDeployment[pod.Namespace+"/"+owner.Name]
		if !ok || !singletonDeployments[pod.Namespace+"/"+deployment] {
			continue
		}
		var memoryRequest int64
		for _, c := range pod.Spec.Containers {
			if q, ok := c.Resources.Requests[corev1.ResourceMemory]; ok {
				memoryRequest += q.Value()
			}
		}
		pods = append(pods, singletonPod{
			namespace:          pod.Namespace,
			deployment:         deployment,
			podName:            pod.Name,
			nodeName:           pod.Spec.NodeName,
			memoryRequestBytes: memoryRequest,
			podAge:             now.Sub(pod.CreationTimestamp.Time),
		})
	}
	return masters, pods, nil
}

func isMaster(node *corev1.Node) bool {
	if _, ok := node.Labels["node-role.kubernetes.io/master"]; ok {
		return true
	}
	_, ok := node.Labels["node-role.kubernetes.io/control-plane"]
	return ok
}
