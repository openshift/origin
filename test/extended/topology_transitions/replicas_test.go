package topology_transitions

import (
	"strings"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"
)

func TestCheckStandaloneInfrastructureReplicas(t *testing.T) {
	for _, tc := range []struct {
		name                                string
		want, router, console, alertmanager int32
		stalePrometheus                     bool
		wantError                           string
	}{
		{"source", 1, 1, 2, 1, false, ""},
		{"target", 2, 2, 2, 2, false, ""},
		{"router not ready", 2, 1, 2, 2, false, "router-default"},
		{"console follows HA control plane", 1, 1, 1, 1, false, "openshift-console/console"},
		{"stale Prometheus generation", 2, 2, 2, 2, true, "has not observed generation"},
		{"Alertmanager not ready", 2, 2, 2, 1, false, "alertmanager-main"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			deployment := func(namespace, name string, desired, ready int32) runtime.Object {
				return &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: name, Generation: 2},
					Spec: appsv1.DeploymentSpec{Replicas: &desired}, Status: appsv1.DeploymentStatus{ObservedGeneration: 2, ReadyReplicas: ready}}
			}
			statefulSet := func(name string, observed int64, ready int32) runtime.Object {
				return &appsv1.StatefulSet{ObjectMeta: metav1.ObjectMeta{Namespace: "openshift-monitoring", Name: name, Generation: 2},
					Spec: appsv1.StatefulSetSpec{Replicas: &tc.want}, Status: appsv1.StatefulSetStatus{ObservedGeneration: observed, ReadyReplicas: ready}}
			}
			observed := int64(2)
			if tc.stalePrometheus {
				observed = 1
			}
			client := fake.NewSimpleClientset(
				deployment("openshift-ingress", "router-default", tc.want, tc.router),
				deployment("openshift-console", "console", 2, tc.console),
				statefulSet("prometheus-k8s", observed, tc.want), statefulSet("alertmanager-main", 2, tc.alertmanager),
			)
			err := checkStandaloneInfrastructureReplicas(t.Context(), client.AppsV1(), tc.want)
			if tc.wantError == "" {
				if err != nil {
					t.Fatal(err)
				}
			} else if err == nil || !strings.Contains(err.Error(), tc.wantError) {
				t.Fatalf("got %v, want error containing %q", err, tc.wantError)
			}
		})
	}
}
