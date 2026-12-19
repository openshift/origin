package topology_transitions

import (
	"fmt"
	"testing"

	configv1 "github.com/openshift/api/config/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"
	ktesting "k8s.io/client-go/testing"
)

func TestCordonRecoveryWorkerRetriesConflict(t *testing.T) {
	for _, tc := range []struct {
		name      string
		change    func(*corev1.Node)
		wantError bool
	}{
		{"preserves concurrent metadata", func(n *corev1.Node) { n.Annotations = map[string]string{"other": "keep"} }, false},
		{"refuses a replacement", func(n *corev1.Node) { n.UID = "replacement" }, true},
		{"refuses an unready worker", func(n *corev1.Node) { n.Status.Conditions[0].Status = corev1.ConditionFalse }, true},
		{"refuses another cordon", func(n *corev1.Node) { n.Spec.Unschedulable = true }, true},
		{"refuses another owner", func(n *corev1.Node) { n.Annotations = map[string]string{recoveryCordonAnnotation: "other"} }, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			worker := &corev1.Node{
				ObjectMeta: metav1.ObjectMeta{Name: "worker", UID: "original", ResourceVersion: "1", Labels: map[string]string{"node-role.kubernetes.io/worker": ""}},
				Status:     corev1.NodeStatus{Conditions: []corev1.NodeCondition{{Type: corev1.NodeReady, Status: corev1.ConditionTrue}}},
			}
			client := fake.NewSimpleClientset(worker)
			nodes := client.CoreV1().Nodes()
			updates := 0
			client.PrependReactor("update", "nodes", func(action ktesting.Action) (bool, runtime.Object, error) {
				updates++
				if updates != 1 {
					if got := action.(ktesting.UpdateAction).GetObject().(*corev1.Node).ResourceVersion; got != "2" {
						t.Fatalf("retry used stale resource version %q", got)
					}
					return false, nil, nil
				}
				concurrent := worker.DeepCopy()
				concurrent.ResourceVersion = "2"
				tc.change(concurrent)
				if err := client.Tracker().Update(action.GetResource(), concurrent, ""); err != nil {
					t.Fatal(err)
				}
				return true, nil, apierrors.NewConflict(action.GetResource().GroupResource(), worker.Name, fmt.Errorf("concurrent node update"))
			})
			err := cordonRecoveryWorker(t.Context(), nodes, worker, "ours")
			if tc.wantError {
				if err == nil || updates != 1 {
					t.Fatalf("wanted refusal after the conflict, got error=%v updates=%d", err, updates)
				}
				return
			}
			if err != nil || updates != 2 {
				t.Fatalf("wanted one successful retry, got error=%v updates=%d", err, updates)
			}
			current, err := nodes.Get(t.Context(), worker.Name, metav1.GetOptions{})
			if err != nil {
				t.Fatal(err)
			}
			if !current.Spec.Unschedulable || current.Annotations[recoveryCordonAnnotation] != "ours" || current.Annotations["other"] != "keep" {
				t.Fatalf("cordon did not retain ownership and concurrent metadata: %+v", current)
			}
		})
	}
}

func TestRestoreRecoveryWorkerOwnership(t *testing.T) {
	for _, tc := range []struct {
		name, owner                     string
		replaced, wantError, wantUpdate bool
	}{
		{"our cordon", "ours", false, false, true},
		{"missing marker", "", false, false, false},
		{"another owner's cordon", "other", false, false, false},
		{"replacement with the same marker", "ours", true, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			original := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "worker", UID: "original"}}
			current := original.DeepCopy()
			current.Spec.Unschedulable = true
			if tc.owner != "" {
				current.Annotations = map[string]string{recoveryCordonAnnotation: tc.owner}
			}
			if tc.replaced {
				current.UID = "replacement"
			}
			client := fake.NewSimpleClientset(current)
			nodes := client.CoreV1().Nodes()
			if err := restoreRecoveryWorker(t.Context(), nodes, original, "ours"); (err != nil) != tc.wantError {
				t.Fatalf("unexpected restore error: %v", err)
			}
			for _, action := range client.Actions() {
				if action.Matches("update", "nodes") && !tc.wantUpdate {
					t.Fatal("cleanup modified a node it did not own")
				}
			}
			after, err := nodes.Get(t.Context(), original.Name, metav1.GetOptions{})
			if err != nil {
				t.Fatal(err)
			}
			if tc.wantUpdate && (after.Spec.Unschedulable || after.Annotations[recoveryCordonAnnotation] != "") {
				t.Fatal("cleanup did not remove its cordon and ownership marker")
			}
		})
	}
}

func TestSupportsRecoveryTarget(t *testing.T) {
	ha := configv1.HighlyAvailableTopologyMode
	for _, tc := range []struct {
		name   string
		counts nodeCounts
		want   bool
	}{
		{"standalone", nodeCounts{ControlPlaneNodes: 3, ComputeNodes: 2}, true},
		{"compact", nodeCounts{ControlPlaneNodes: 3, SchedulableControlPlaneNodes: 3}, false},
		{"one worker", nodeCounts{ControlPlaneNodes: 3, ComputeNodes: 1}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			target := transitionTarget{Topology: configv1.TopologyState{ControlPlaneTopology: ha, InfrastructureTopology: ha}, nodeCounts: tc.counts}
			if got := supportsRecoveryTarget(target); got != tc.want {
				t.Fatalf("supportsRecoveryTarget = %t, want %t", got, tc.want)
			}
		})
	}
}
