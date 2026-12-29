package opnet

import (
	"context"
	"errors"
	"reflect"
	"sort"
	"strings"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	k8stesting "k8s.io/client-go/testing"
)

const testLocalASN = int64(64512)

func newTestMetalLB(backend, frrNamespace string) *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": "metallb.io/v1beta1",
		"kind":       "MetalLB",
		"metadata": map[string]interface{}{
			"name":      bgpVIPMetalLBName,
			"namespace": bgpVIPMetalLBNamespace,
		},
		"spec": map[string]interface{}{
			"bgpBackend": backend,
			"frrk8sConfig": map[string]interface{}{
				"namespace": frrNamespace,
			},
		},
	}}
}

func newTestBGPPeer(name, address string, peerASN, myASN int64, hold, keepalive string) *unstructured.Unstructured {
	spec := map[string]interface{}{
		"peerAddress":  address,
		"peerASN":      peerASN,
		"myASN":        myASN,
		"password":     "not-a-real-password",
		"ebgpMultiHop": true,
		"peerPort":     int64(179),
	}
	if hold != "" {
		spec["holdTime"] = hold
	}
	if keepalive != "" {
		spec["keepaliveTime"] = keepalive
	}
	return &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": "metallb.io/v1beta2",
		"kind":       "BGPPeer",
		"metadata": map[string]interface{}{
			"name":            name,
			"namespace":       bgpVIPMetalLBNamespace,
			"uid":             "stale-uid",
			"resourceVersion": "999",
		},
		"spec": spec,
	}}
}

func newTestFRRConfiguration(name, manager string, neighbors []map[string]interface{}) *unstructured.Unstructured {
	obj := &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": "frrk8s.metallb.io/v1beta1",
		"kind":       "FRRConfiguration",
		"metadata": map[string]interface{}{
			"name":      name,
			"namespace": bgpVIPFRRNamespace,
		},
	}}
	if manager != "" {
		obj.Object["metadata"].(map[string]interface{})["managedFields"] = []interface{}{
			map[string]interface{}{"manager": manager},
		}
	}
	if len(neighbors) > 0 {
		obj.Object["spec"] = map[string]interface{}{
			"bgp": map[string]interface{}{
				"routers": []interface{}{
					map[string]interface{}{
						"asn":       testLocalASN,
						"neighbors": toInterfaceSlice(neighbors),
					},
				},
			},
		}
	}
	return obj
}

func toInterfaceSlice[T any](in []T) []interface{} {
	out := make([]interface{}, 0, len(in))
	for i := range in {
		out = append(out, in[i])
	}
	return out
}

func newTestFRRNeighbor(address, hold, keepalive string, prefixes ...string) map[string]interface{} {
	n := map[string]interface{}{
		"address": address,
		"asn":     int64(64513),
	}
	if hold != "" {
		n["holdTime"] = hold
	}
	if keepalive != "" {
		n["keepaliveTime"] = keepalive
	}
	if len(prefixes) > 0 {
		n["toAdvertise"] = map[string]interface{}{
			"allowed": map[string]interface{}{
				"prefixes": toInterfaceSlice(prefixes),
			},
		}
	}
	return n
}

func newTestDynamicClient(t *testing.T, objects ...runtime.Object) *dynamicfake.FakeDynamicClient {
	t.Helper()
	return dynamicfake.NewSimpleDynamicClientWithCustomListKinds(
		runtime.NewScheme(),
		map[schema.GroupVersionResource]string{
			metalLBGVR:          "MetalLBList",
			bgpPeerGVR:          "BGPPeerList",
			frrConfigurationGVR: "FRRConfigurationList",
		},
		objects...,
	)
}

func bgpPeerAddresses(objects []*unstructured.Unstructured) []string {
	var out []string
	for _, obj := range objects {
		addr, _, _ := unstructured.NestedString(obj.Object, "spec", "peerAddress")
		out = append(out, addr)
	}
	sort.Strings(out)
	return out
}

func TestDetectBGPVIPMetalLBFixture(t *testing.T) {
	peers := []bgpVIPPeer{
		{Address: "192.168.111.1", ASN: 64513},
		{Address: "fd2e:6f44:5dd8:c956::1", ASN: 64513},
	}
	ctx := context.Background()

	t.Run("detects the frr-k8s-external fixture", func(t *testing.T) {
		client := newTestDynamicClient(t,
			newTestMetalLB("frr-k8s-external", bgpVIPFRRNamespace),
			newTestBGPPeer("tor", "192.168.111.1", 64513, testLocalASN, "90s", "30s"),
			newTestBGPPeer("tor-v6", "fd2e:6f44:5dd8:c956::1", 64513, testLocalASN, "90s", "30s"),
			newTestBGPPeer("unrelated", "192.168.111.3", 64512, testLocalASN, "", ""),
		)
		got, err := detectBGPVIPMetalLBFixture(ctx, client, testLocalASN, peers)
		if err != nil {
			t.Fatalf("detect: %v", err)
		}
		if want := []string{"192.168.111.1", "fd2e:6f44:5dd8:c956::1"}; !reflect.DeepEqual(bgpPeerAddresses(got), want) {
			t.Fatalf("selected peers %v, want %v", bgpPeerAddresses(got), want)
		}
	})

	t.Run("no MetalLB fixture is not an error", func(t *testing.T) {
		got, err := detectBGPVIPMetalLBFixture(ctx, newTestDynamicClient(t), testLocalASN, peers)
		if err != nil || got != nil {
			t.Fatalf("got %v, %v; want nil, nil", got, err)
		}
	})

	t.Run("a different backend is not the fixture", func(t *testing.T) {
		client := newTestDynamicClient(t, newTestMetalLB("native", ""))
		got, err := detectBGPVIPMetalLBFixture(ctx, client, testLocalASN, peers)
		if err != nil || got != nil {
			t.Fatalf("got %v, %v; want nil, nil", got, err)
		}
	})

	t.Run("a different frr-k8s namespace is not the fixture", func(t *testing.T) {
		client := newTestDynamicClient(t, newTestMetalLB("frr-k8s-external", "somewhere-else"))
		got, err := detectBGPVIPMetalLBFixture(ctx, client, testLocalASN, peers)
		if err != nil || got != nil {
			t.Fatalf("got %v, %v; want nil, nil", got, err)
		}
	})

	t.Run("a missing family refuses to mutate anything", func(t *testing.T) {
		client := newTestDynamicClient(t,
			newTestMetalLB("frr-k8s-external", bgpVIPFRRNamespace),
			newTestBGPPeer("tor", "192.168.111.1", 64513, testLocalASN, "90s", "30s"),
		)
		if _, err := detectBGPVIPMetalLBFixture(ctx, client, testLocalASN, peers); err == nil {
			t.Fatal("detect selected a partial fixture, want an error")
		}
	})

	t.Run("a mismatched ASN refuses to mutate anything", func(t *testing.T) {
		client := newTestDynamicClient(t,
			newTestMetalLB("frr-k8s-external", bgpVIPFRRNamespace),
			newTestBGPPeer("tor", "192.168.111.1", 65000, testLocalASN, "90s", "30s"),
			newTestBGPPeer("tor-v6", "fd2e:6f44:5dd8:c956::1", 64513, testLocalASN, "90s", "30s"),
		)
		if _, err := detectBGPVIPMetalLBFixture(ctx, client, testLocalASN, peers); err == nil {
			t.Fatal("detect selected a peer with the wrong ASN, want an error")
		}
	})

	t.Run("an ambiguous address refuses to mutate anything", func(t *testing.T) {
		client := newTestDynamicClient(t,
			newTestMetalLB("frr-k8s-external", bgpVIPFRRNamespace),
			newTestBGPPeer("tor", "192.168.111.1", 64513, testLocalASN, "90s", "30s"),
			newTestBGPPeer("tor-again", "192.168.111.1", 64513, testLocalASN, "30s", "10s"),
			newTestBGPPeer("tor-v6", "fd2e:6f44:5dd8:c956::1", 64513, testLocalASN, "90s", "30s"),
		)
		if _, err := detectBGPVIPMetalLBFixture(ctx, client, testLocalASN, peers); err == nil {
			t.Fatal("detect selected an ambiguous fixture, want an error")
		}
	})
}

func TestBGPVIPMetalLBDefinitionsPaused(t *testing.T) {
	addresses := []string{"192.168.111.1", "fd2e:6f44:5dd8:c956::1"}
	ctx := context.Background()

	t.Run("a speaker definition still holds a peer", func(t *testing.T) {
		client := newTestDynamicClient(t,
			newTestFRRConfiguration("metallb-master-0", "speaker", []map[string]interface{}{
				newTestFRRNeighbor("192.168.111.1", "90s", "30s"),
			}),
		)
		err := bgpVIPMetalLBDefinitionsPaused(ctx, client, addresses)
		if err == nil || !strings.Contains(err.Error(), "metallb-master-0") || !strings.Contains(err.Error(), "192.168.111.1") {
			t.Fatalf("got %v, want an error naming the object and peer", err)
		}
	})

	t.Run("non-speaker definitions do not count", func(t *testing.T) {
		client := newTestDynamicClient(t,
			newTestFRRConfiguration("bgp-vip", "cluster-network-operator/operconfig", []map[string]interface{}{
				newTestFRRNeighbor("192.168.111.1", "90s", "30s"),
			}),
			newTestFRRConfiguration("ovnk-generated-x", "clustermanager-routeadvertisements-controller", []map[string]interface{}{
				newTestFRRNeighbor("192.168.111.3", "", ""),
			}),
		)
		if err := bgpVIPMetalLBDefinitionsPaused(ctx, client, addresses); err != nil {
			t.Fatalf("non-speaker definitions blocked the pause: %v", err)
		}
	})

	t.Run("an empty speaker definition is paused", func(t *testing.T) {
		client := newTestDynamicClient(t,
			newTestFRRConfiguration("metallb-master-0", "speaker", nil),
		)
		if err := bgpVIPMetalLBDefinitionsPaused(ctx, client, addresses); err != nil {
			t.Fatalf("empty definition is not paused: %v", err)
		}
	})

	t.Run("an absent speaker definition is paused", func(t *testing.T) {
		if err := bgpVIPMetalLBDefinitionsPaused(ctx, newTestDynamicClient(t), addresses); err != nil {
			t.Fatalf("absent definition is not paused: %v", err)
		}
	})
}

func TestRestoreBGPVIPMetalLBPeers(t *testing.T) {
	saved := []*unstructured.Unstructured{
		newTestBGPPeer("tor", "192.168.111.1", 64513, testLocalASN, "90s", "30s"),
		newTestBGPPeer("tor-v6", "fd2e:6f44:5dd8:c956::1", 64513, testLocalASN, "90s", "30s"),
	}
	newPeers := []bgpVIPPeer{
		{Address: "192.168.111.1", ASN: 64513, HoldTimeSeconds: 30, KeepaliveTimeSeconds: 10},
		{Address: "fd2e:6f44:5dd8:c956::1", ASN: 64513, HoldTimeSeconds: 30, KeepaliveTimeSeconds: 10},
	}
	ctx := context.Background()

	assertPeerTimers := func(t *testing.T, client *dynamicfake.FakeDynamicClient, name, wantHold, wantKeepalive string, wantFresh bool) {
		t.Helper()
		obj, err := client.Resource(bgpPeerGVR).Namespace(bgpVIPMetalLBNamespace).Get(ctx, name, metav1.GetOptions{})
		if err != nil {
			t.Fatalf("get %s: %v", name, err)
		}
		if got, _, _ := unstructured.NestedString(obj.Object, "spec", "holdTime"); got != wantHold {
			t.Errorf("%s holdTime = %q, want %q", name, got, wantHold)
		}
		if got, _, _ := unstructured.NestedString(obj.Object, "spec", "keepaliveTime"); got != wantKeepalive {
			t.Errorf("%s keepaliveTime = %q, want %q", name, got, wantKeepalive)
		}
		if wantFresh {
			if got := obj.GetResourceVersion(); got == "999" {
				t.Errorf("%s kept the saved resourceVersion", name)
			}
			if got := obj.GetUID(); got == "stale-uid" {
				t.Errorf("%s kept the saved uid", name)
			}
		}
	}

	t.Run("creates both missing peers with the new timers", func(t *testing.T) {
		client := newTestDynamicClient(t)
		if err := restoreBGPVIPMetalLBPeers(ctx, client, saved, newPeers); err != nil {
			t.Fatalf("restore: %v", err)
		}
		assertPeerTimers(t, client, "tor", "30s", "10s", true)
		assertPeerTimers(t, client, "tor-v6", "30s", "10s", true)
		obj, _ := client.Resource(bgpPeerGVR).Namespace(bgpVIPMetalLBNamespace).Get(ctx, "tor", metav1.GetOptions{})
		if got, _, _ := unstructured.NestedString(obj.Object, "spec", "password"); got != "not-a-real-password" {
			t.Errorf("restored peer lost its password")
		}
		if got, _, _ := unstructured.NestedInt64(obj.Object, "spec", "peerPort"); got != 179 {
			t.Errorf("restored peer lost its port: %d", got)
		}
	})

	t.Run("updates a peer left at the old timers", func(t *testing.T) {
		client := newTestDynamicClient(t,
			newTestBGPPeer("tor", "192.168.111.1", 64513, testLocalASN, "90s", "30s"),
		)
		if err := restoreBGPVIPMetalLBPeers(ctx, client, saved, newPeers); err != nil {
			t.Fatalf("restore: %v", err)
		}
		assertPeerTimers(t, client, "tor", "30s", "10s", false)
		assertPeerTimers(t, client, "tor-v6", "30s", "10s", true)
	})

	t.Run("reports a partial create failure and still creates the other peer", func(t *testing.T) {
		client := newTestDynamicClient(t)
		client.PrependReactor("create", "bgppeers", func(action k8stesting.Action) (bool, runtime.Object, error) {
			obj := action.(k8stesting.CreateAction).GetObject().(*unstructured.Unstructured)
			if obj.GetName() == "tor-v6" {
				return true, nil, errors.New("injected create failure")
			}
			return false, nil, nil
		})
		err := restoreBGPVIPMetalLBPeers(ctx, client, saved, newPeers)
		if err == nil || !strings.Contains(err.Error(), "tor-v6") {
			t.Fatalf("got %v, want an error naming tor-v6", err)
		}
		assertPeerTimers(t, client, "tor", "30s", "10s", true)
		if _, err := client.Resource(bgpPeerGVR).Namespace(bgpVIPMetalLBNamespace).Get(ctx, "tor-v6", metav1.GetOptions{}); err == nil {
			t.Fatal("tor-v6 exists despite the injected create failure")
		}
	})

	t.Run("is idempotent when both peers already have the new timers", func(t *testing.T) {
		client := newTestDynamicClient(t,
			newTestBGPPeer("tor", "192.168.111.1", 64513, testLocalASN, "30s", "10s"),
			newTestBGPPeer("tor-v6", "fd2e:6f44:5dd8:c956::1", 64513, testLocalASN, "30s", "10s"),
		)
		if err := restoreBGPVIPMetalLBPeers(ctx, client, saved, newPeers); err != nil {
			t.Fatalf("restore: %v", err)
		}
		assertPeerTimers(t, client, "tor", "30s", "10s", false)
		assertPeerTimers(t, client, "tor-v6", "30s", "10s", false)
	})
}

func TestBGPVIPMetalLBDefinitionsHavePeers(t *testing.T) {
	nodes := []string{"master-0"}
	peers := []bgpVIPPeer{
		{Address: "192.168.111.1", HoldTimeSeconds: 30, KeepaliveTimeSeconds: 10},
		{Address: "fd2e:6f44:5dd8:c956::1", HoldTimeSeconds: 30, KeepaliveTimeSeconds: 10},
	}
	ctx := context.Background()

	t.Run("both peers with the new timers", func(t *testing.T) {
		client := newTestDynamicClient(t,
			newTestFRRConfiguration("metallb-master-0", "speaker", []map[string]interface{}{
				newTestFRRNeighbor("192.168.111.1", "30s", "10s"),
				newTestFRRNeighbor("fd2e:6f44:5dd8:c956::1", "30s", "10s"),
			}),
		)
		if err := bgpVIPMetalLBDefinitionsHavePeers(ctx, client, nodes, peers); err != nil {
			t.Fatalf("definitions not restored: %v", err)
		}
	})

	t.Run("one family missing", func(t *testing.T) {
		client := newTestDynamicClient(t,
			newTestFRRConfiguration("metallb-master-0", "speaker", []map[string]interface{}{
				newTestFRRNeighbor("192.168.111.1", "30s", "10s"),
			}),
		)
		if err := bgpVIPMetalLBDefinitionsHavePeers(ctx, client, nodes, peers); err == nil {
			t.Fatal("missing family was accepted")
		}
	})

	t.Run("old timers", func(t *testing.T) {
		client := newTestDynamicClient(t,
			newTestFRRConfiguration("metallb-master-0", "speaker", []map[string]interface{}{
				newTestFRRNeighbor("192.168.111.1", "90s", "30s"),
				newTestFRRNeighbor("fd2e:6f44:5dd8:c956::1", "90s", "30s"),
			}),
		)
		if err := bgpVIPMetalLBDefinitionsHavePeers(ctx, client, nodes, peers); err == nil {
			t.Fatal("old timers were accepted")
		}
	})

	t.Run("the node definition is missing", func(t *testing.T) {
		if err := bgpVIPMetalLBDefinitionsHavePeers(ctx, newTestDynamicClient(t), nodes, peers); err == nil {
			t.Fatal("missing definition was accepted")
		}
	})
}

func TestBGPVIPMetalLBPrefixes(t *testing.T) {
	client := newTestDynamicClient(t,
		newTestFRRConfiguration("metallb-master-0", "speaker", []map[string]interface{}{
			newTestFRRNeighbor("192.168.111.1", "30s", "10s", "192.168.111.70/32"),
		}),
		newTestFRRConfiguration("metallb-master-1", "speaker", []map[string]interface{}{
			newTestFRRNeighbor("fd2e:6f44:5dd8:c956::1", "30s", "10s", "fd2e:6f44:5dd8:c956::70/128"),
		}),
		newTestFRRConfiguration("bgp-vip", "cluster-network-operator/operconfig", []map[string]interface{}{
			newTestFRRNeighbor("192.168.111.1", "90s", "30s", "192.168.111.5/32"),
		}),
	)
	got, err := bgpVIPMetalLBPrefixes(context.Background(), client)
	if err != nil {
		t.Fatalf("prefixes: %v", err)
	}
	want := []string{"192.168.111.70/32", "fd2e:6f44:5dd8:c956::70/128"}
	sort.Strings(want)
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}
}
