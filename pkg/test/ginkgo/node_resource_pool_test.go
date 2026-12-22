package ginkgo

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"reflect"
	"testing"

	configv1 "github.com/openshift/api/config/v1"
	machinev1beta1 "github.com/openshift/api/machine/v1beta1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	k8sfake "k8s.io/client-go/kubernetes/fake"
	"k8s.io/client-go/rest"
	"k8s.io/utils/ptr"
)

func TestNodeResourcePoolSize(t *testing.T) {
	tests := []struct {
		name string
		env  string
		want int
	}{
		{name: "unset uses default", env: "", want: defaultNodeResourcePoolSize},
		{name: "valid override", env: "5", want: 5},
		{name: "zero falls back to default", env: "0", want: defaultNodeResourcePoolSize},
		{name: "negative falls back to default", env: "-2", want: defaultNodeResourcePoolSize},
		{name: "non-numeric falls back to default", env: "abc", want: defaultNodeResourcePoolSize},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv(nodeResourcePoolSizeEnvVar, tt.env)
			if got := nodeResourcePoolSize(); got != tt.want {
				t.Errorf("nodeResourcePoolSize() = %d, want %d", got, tt.want)
			}
		})
	}
}

func newTestWorkerMachineSet(name string) *machinev1beta1.MachineSet {
	return &machinev1beta1.MachineSet{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: machineAPINamespace,
		},
		Spec: machinev1beta1.MachineSetSpec{
			Replicas: ptr.To(int32(3)),
			Selector: metav1.LabelSelector{
				MatchLabels: map[string]string{machineSetOwningLabel: name},
			},
			Template: machinev1beta1.MachineTemplateSpec{
				ObjectMeta: machinev1beta1.ObjectMeta{
					Labels: map[string]string{
						machineSetOwningLabel: name,
						machineRoleLabel:      "worker",
					},
				},
				Spec: machinev1beta1.MachineSpec{
					ObjectMeta: machinev1beta1.ObjectMeta{
						Labels: map[string]string{"existing-label": "keep-me"},
					},
					ProviderID: ptr.To("aws:///us-east-1a/i-0123456789"),
					ProviderSpec: machinev1beta1.ProviderSpec{
						Value: &runtime.RawExtension{Raw: []byte(`{"kind":"AWSMachineProviderConfig"}`)},
					},
				},
			},
		},
	}
}

func TestBuildPoolMachineSet(t *testing.T) {
	template := newTestWorkerMachineSet("worker-us-east-1a")

	pool := buildPoolMachineSet(template, 3)

	if pool.Name == template.Name {
		t.Errorf("pool MachineSet must get its own name, got the template's name %q", pool.Name)
	}
	if pool.Namespace != machineAPINamespace {
		t.Errorf("pool.Namespace = %q, want %q", pool.Namespace, machineAPINamespace)
	}
	if pool.Spec.Replicas == nil || *pool.Spec.Replicas != 3 {
		t.Errorf("pool.Spec.Replicas = %v, want 3", pool.Spec.Replicas)
	}
	if pool.Spec.Selector.MatchLabels[machineSetOwningLabel] != pool.Name {
		t.Errorf("pool selector must match the pool's own name, got %v", pool.Spec.Selector.MatchLabels)
	}
	if pool.Spec.Template.Labels[machineSetOwningLabel] != pool.Name {
		t.Errorf("pool.Spec.Template.Labels must reference the pool's own name, got %v", pool.Spec.Template.Labels)
	}
	if got := pool.Spec.Template.Spec.Labels[nodeResourcePoolLabelKey]; got != nodeResourcePoolLabelValue {
		t.Errorf("pool.Spec.Template.Spec.Labels[%q] = %q, want %q", nodeResourcePoolLabelKey, got, nodeResourcePoolLabelValue)
	}
	if got := pool.Spec.Template.Spec.Labels["existing-label"]; got != "keep-me" {
		t.Errorf("buildPoolMachineSet must preserve unrelated node labels from the template, got %v", pool.Spec.Template.Spec.Labels)
	}
	if pool.Spec.Template.Spec.ProviderID != nil {
		t.Errorf("pool.Spec.Template.Spec.ProviderID must be cleared, got %v", *pool.Spec.Template.Spec.ProviderID)
	}
	if pool.Spec.Template.Spec.ProviderSpec.Value == nil {
		t.Errorf("buildPoolMachineSet must preserve the template's providerSpec")
	}

	if template.Spec.Template.Spec.Labels[nodeResourcePoolLabelKey] != "" {
		t.Errorf("buildPoolMachineSet must not mutate the template MachineSet, got %v", template.Spec.Template.Spec.Labels)
	}
	if template.Spec.Template.Spec.ProviderID == nil {
		t.Errorf("buildPoolMachineSet must not clear the template's ProviderID")
	}
}

func TestIsPlainWorkerNode(t *testing.T) {
	plain := corev1.Node{ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{workerNodeRoleLabel: ""}}}
	if !isPlainWorkerNode(plain) {
		t.Error("expected plain worker node")
	}
	dual := corev1.Node{ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{
		workerNodeRoleLabel: "",
		infraNodeRoleLabel:  "",
	}}}
	if isPlainWorkerNode(dual) {
		t.Error("worker+infra node must not be a plain worker pool template source")
	}
	custom := corev1.Node{ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{
		workerNodeRoleLabel:                   "",
		"node-role.kubernetes.io/custom-test": "",
	}}}
	if isPlainWorkerNode(custom) {
		t.Error("worker with extra role must not be a plain worker")
	}
}

// CAPI worker MachineSet from e2e-aws-nodes-isolated-techpreview payload.
const tpCAPIWorkerMachineSet = `{"apiVersion":"cluster.x-k8s.io/v1beta2","kind":"MachineSet","metadata":{"name":"ci-op-nlnvxgz5-ead97-m8dxb-worker-us-west-2a","namespace":"openshift-cluster-api","labels":{"cluster.x-k8s.io/cluster-name":"ci-op-nlnvxgz5-ead97-m8dxb","machineconfiguration.openshift.io/osstream":"rhel-10"},"ownerReferences":[{"apiVersion":"cluster.x-k8s.io/v1beta2","kind":"Cluster","name":"ci-op-nlnvxgz5-ead97-m8dxb","uid":"45ee4cce-0732-4719-bedf-00c3d8d12db4"}],"resourceVersion":"41189","uid":"26c680cd-4138-4325-8e6e-0d8f60a0a661"},"spec":{"clusterName":"ci-op-nlnvxgz5-ead97-m8dxb","replicas":2,"selector":{"matchLabels":{"cluster.x-k8s.io/cluster-name":"ci-op-nlnvxgz5-ead97-m8dxb","cluster.x-k8s.io/set-name":"ci-op-nlnvxgz5-ead97-m8dxb-worker-us-west-2a"}},"template":{"metadata":{"labels":{"cluster.x-k8s.io/cluster-name":"ci-op-nlnvxgz5-ead97-m8dxb","cluster.x-k8s.io/set-name":"ci-op-nlnvxgz5-ead97-m8dxb-worker-us-west-2a","machineconfiguration.openshift.io/osstream":"rhel-10","node-role.kubernetes.io/worker":""}},"spec":{"bootstrap":{"dataSecretName":"worker-user-data"},"clusterName":"ci-op-nlnvxgz5-ead97-m8dxb","failureDomain":"us-west-2a","infrastructureRef":{"apiGroup":"infrastructure.cluster.x-k8s.io","kind":"AWSMachineTemplate","name":"ci-op-nlnvxgz5-ead97-m8dxb-worker-us-west-2a"}}}}}`

func capiMS(t *testing.T) *unstructured.Unstructured {
	t.Helper()
	u := &unstructured.Unstructured{}
	if err := json.Unmarshal([]byte(tpCAPIWorkerMachineSet), &u.Object); err != nil {
		t.Fatal(err)
	}
	return u
}

func TestBuildPoolCAPIMachineSet(t *testing.T) {
	template := capiMS(t)
	pool := buildPoolCAPIMachineSet(template, 3)

	if pool.GetName() == template.GetName() {
		t.Errorf("pool must get its own name")
	}
	sel, _, _ := unstructured.NestedStringMap(pool.Object, "spec", "selector", "matchLabels")
	tpl, _, _ := unstructured.NestedStringMap(pool.Object, "spec", "template", "metadata", "labels")
	for k, v := range sel {
		if tpl[k] != v {
			t.Errorf("selector %s=%s does not match template labels %v", k, v, tpl)
		}
	}
	if sel[capiMachineSetLabel] != pool.GetName() {
		t.Errorf("selector set-name = %q, want %q", sel[capiMachineSetLabel], pool.GetName())
	}
	if r, _, _ := unstructured.NestedInt64(pool.Object, "spec", "replicas"); r != 3 {
		t.Errorf("replicas = %d, want 3", r)
	}
	if !capiMachineSetIsNodeResourcePool(pool) {
		t.Errorf("pool must be recognized as a NodeResource pool")
	}
	if len(pool.GetOwnerReferences()) != 0 || pool.GetResourceVersion() != "" || pool.GetUID() != "" {
		t.Errorf("pool must drop ownerRefs/resourceVersion/uid")
	}
	if _, ok := tpl[workerNodeRoleLabel]; !ok {
		t.Errorf("pool must keep the worker node-role label")
	}
	if capiMachineSetIsNodeResourcePool(template) {
		t.Errorf("template must not be mutated")
	}
}

func TestFindCAPITemplateWorkerMachineSetSkipsPool(t *testing.T) {
	template := capiMS(t)
	leaked := buildPoolCAPIMachineSet(template, 3)
	leaked.SetName("a-sorts-first")
	dc := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(),
		map[schema.GroupVersionResource]string{capiMachineSetGVR: "MachineSetList"}, template, leaked)
	got, err := findCAPITemplateWorkerMachineSet(context.Background(), dc)
	if err != nil {
		t.Fatal(err)
	}
	if got == nil || got.GetName() != template.GetName() {
		t.Fatalf("got %v, want %s", got, template.GetName())
	}
}

// poolNode builds a worker node fixture on top of readyNode.
func poolNode(name string, labels map[string]string) *corev1.Node {
	node := readyNode(name)
	node.Labels = map[string]string{workerNodeRoleLabel: ""}
	for k, v := range labels {
		node.Labels[k] = v
	}
	return node
}

func masterNode(name string) *corev1.Node {
	node := poolNode(name, nil)
	delete(node.Labels, workerNodeRoleLabel)
	node.Labels["node-role.kubernetes.io/master"] = ""
	return node
}

func TestCreateExistingWorkersPool(t *testing.T) {
	tests := []struct {
		name    string
		nodes   func() []runtime.Object
		want    []string
		wantErr error
	}{
		{
			name: "uses all plain ready workers in sorted order",
			nodes: func() []runtime.Object {
				return []runtime.Object{
					poolNode("worker-b", nil),
					poolNode("worker-a", nil),
					masterNode("master-0"),
					poolNode("worker-2", map[string]string{infraNodeRoleLabel: ""}),
				}
			},
			want: []string{"worker-a", "worker-b"},
		},
		{
			name: "skips a not ready worker",
			nodes: func() []runtime.Object {
				notReady := poolNode("worker-1", nil)
				notReady.Status.Conditions[0].Status = corev1.ConditionFalse
				return []runtime.Object{notReady, poolNode("worker-a", nil)}
			},
			want: []string{"worker-a"},
		},
		{
			name: "skips cordoned worker",
			nodes: func() []runtime.Object {
				cordoned := poolNode("worker-a", nil)
				cordoned.Spec.Unschedulable = true
				return []runtime.Object{cordoned, poolNode("worker-b", nil)}
			},
			want: []string{"worker-b"},
		},
		{
			name: "no usable worker",
			nodes: func() []runtime.Object {
				cordoned := poolNode("worker-1", nil)
				cordoned.Spec.Unschedulable = true
				return []runtime.Object{masterNode("master-0"), poolNode("worker-2", map[string]string{infraNodeRoleLabel: ""}), cordoned}
			},
			wantErr: errNoUsableWorkers,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			pool, err := createExistingWorkersPool(context.Background(), k8sfake.NewSimpleClientset(tt.nodes()...))
			if tt.wantErr != nil {
				if !errors.Is(err, tt.wantErr) {
					t.Fatalf("createExistingWorkersPool() error = %v, want %v", err, tt.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("createExistingWorkersPool() unexpected error: %v", err)
			}
			if pool.machineSetName != "" {
				t.Errorf("existing worker pool must not own a MachineSet, got %q", pool.machineSetName)
			}
			if !reflect.DeepEqual(pool.nodeNames, tt.want) {
				t.Errorf("pool nodes = %v, want %v", pool.nodeNames, tt.want)
			}
		})
	}
}

func TestCreateNodeResourcePoolReusesExistingWorkers(t *testing.T) {
	pool, err := createNodeResourcePool(
		context.Background(),
		nil,
		k8sfake.NewSimpleClientset(
			poolNode("worker-d", nil),
			poolNode("worker-b", nil),
			poolNode("worker-a", nil),
			poolNode("worker-c", nil),
		),
		defaultNodeResourcePoolSize,
	)
	if err != nil {
		t.Fatalf("createNodeResourcePool() error = %v", err)
	}
	if !reflect.DeepEqual(pool.nodeNames, []string{"worker-a", "worker-b", "worker-c", "worker-d"}) {
		t.Errorf("pool nodes = %v, want all four workers", pool.nodeNames)
	}
}

func TestCreateNodeResourcePoolWithoutWorkersOnBareMetal(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/apis/config.openshift.io/v1/infrastructures/cluster" {
			t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
		}
		w.Header().Set("Content-Type", "application/json")
		err := json.NewEncoder(w).Encode(&configv1.Infrastructure{
			TypeMeta: metav1.TypeMeta{APIVersion: "config.openshift.io/v1", Kind: "Infrastructure"},
			Status: configv1.InfrastructureStatus{
				PlatformStatus: &configv1.PlatformStatus{Type: configv1.BareMetalPlatformType},
			},
		})
		if err != nil {
			t.Errorf("failed to encode Infrastructure: %v", err)
		}
	}))
	defer server.Close()

	cordoned := poolNode("worker-1", nil)
	cordoned.Spec.Unschedulable = true
	pool, err := createNodeResourcePool(context.Background(), &rest.Config{Host: server.URL}, k8sfake.NewSimpleClientset(cordoned), defaultNodeResourcePoolSize)
	if pool != nil {
		t.Fatalf("createNodeResourcePool() pool = %#v, want nil", pool)
	}
	if !errors.Is(err, errNoUsableWorkers) {
		t.Fatalf("createNodeResourcePool() error = %v, want %v", err, errNoUsableWorkers)
	}
}

func TestPlatformIsBareMetal(t *testing.T) {
	withPlatform := func(platform configv1.PlatformType) *configv1.Infrastructure {
		return &configv1.Infrastructure{Status: configv1.InfrastructureStatus{PlatformStatus: &configv1.PlatformStatus{Type: platform}}}
	}

	tests := []struct {
		name  string
		infra *configv1.Infrastructure
		want  bool
	}{
		{name: "baremetal", infra: withPlatform(configv1.BareMetalPlatformType), want: true},
		{name: "aws", infra: withPlatform(configv1.AWSPlatformType), want: false},
		{name: "no platform status", infra: &configv1.Infrastructure{}, want: false},
		{name: "nil infrastructure", infra: nil, want: false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := platformIsBareMetal(tt.infra); got != tt.want {
				t.Errorf("platformIsBareMetal() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestIsBareMetalClusterReturnsInfrastructureReadError(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/apis/config.openshift.io/v1/infrastructures/cluster" {
			t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
		}
		http.Error(w, "injected infrastructure read failure", http.StatusInternalServerError)
	}))
	defer server.Close()

	bareMetal, err := isBareMetalCluster(context.Background(), &rest.Config{Host: server.URL})
	if err == nil {
		t.Fatal("isBareMetalCluster() error = nil, want infrastructure read error")
	}
	if bareMetal {
		t.Fatal("isBareMetalCluster() = true on infrastructure read error")
	}
}
