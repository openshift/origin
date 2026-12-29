package opnet

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/client-go/dynamic"

	exutil "github.com/openshift/origin/test/extended/util"
)

// The MetalLB coexistence fixture used by the BGP VIP day-2 timer test: a
// day-2 MetalLB operator in frr-k8s-external mode, peering with the same ToR
// as bgp-vip. The fixture peers are the only MetalLB objects the test may
// touch; everything else is positively rejected.
const (
	bgpVIPMetalLBNamespace = "metallb-system"
	bgpVIPMetalLBName      = "metallb"
	bgpVIPMetalLBBackend   = "frr-k8s-external"
	// bgpVIPMetalLBManager is the managedFields manager of the FRRConfigurations
	// the MetalLB speaker generates, one metallb-<node> object per node.
	bgpVIPMetalLBManager = "speaker"
	// bgpVIPMetalLBPrefix is the name prefix of those generated objects.
	bgpVIPMetalLBPrefix = "metallb-"
	// bgpVIPMetalLBTransitionTimeout bounds the pause/restore waits. The
	// speaker reacts in seconds; this only catches a stuck controller.
	bgpVIPMetalLBTransitionTimeout = 2 * time.Minute
)

var (
	metalLBGVR = schema.GroupVersionResource{Group: "metallb.io", Version: "v1beta1", Resource: "metallbs"}
	bgpPeerGVR = schema.GroupVersionResource{Group: "metallb.io", Version: "v1beta2", Resource: "bgppeers"}
)

// detectBGPVIPMetalLBFixture returns the MetalLB BGPPeers that define the
// same ToR sessions as bgp-vip. It returns nil when the cluster is not the
// frr-k8s-external MetalLB fixture. If the fixture is present but a peer is
// missing, ambiguous, or does not match the bgp-vip ASNs, it returns an error
// and never selects a peer to mutate.
func detectBGPVIPMetalLBFixture(ctx context.Context, dyn dynamic.Interface, localASN int64, peers []bgpVIPPeer) ([]*unstructured.Unstructured, error) {
	metalLB, err := dyn.Resource(metalLBGVR).Namespace(bgpVIPMetalLBNamespace).Get(ctx, bgpVIPMetalLBName, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read MetalLB %s/%s: %w", bgpVIPMetalLBNamespace, bgpVIPMetalLBName, err)
	}
	backend, _, _ := unstructured.NestedString(metalLB.Object, "spec", "bgpBackend")
	frrNamespace, _, _ := unstructured.NestedString(metalLB.Object, "spec", "frrk8sConfig", "namespace")
	if backend != bgpVIPMetalLBBackend || frrNamespace != bgpVIPFRRNamespace {
		return nil, nil
	}

	list, err := dyn.Resource(bgpPeerGVR).Namespace(bgpVIPMetalLBNamespace).List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, fmt.Errorf("list BGPPeers in %s: %w", bgpVIPMetalLBNamespace, err)
	}
	byAddress := map[string][]*unstructured.Unstructured{}
	for i := range list.Items {
		item := list.Items[i].DeepCopy()
		spec, _, _ := unstructured.NestedMap(item.Object, "spec")
		address := stringField(spec, "peerAddress")
		byAddress[address] = append(byAddress[address], item)
	}

	seen := map[string]bool{}
	selected := make([]*unstructured.Unstructured, 0, len(peers))
	for _, peer := range peers {
		if seen[peer.Address] {
			return nil, fmt.Errorf("bgp-vip declares peer %s more than once; refusing to mutate the MetalLB fixture", peer.Address)
		}
		seen[peer.Address] = true

		matches := byAddress[peer.Address]
		switch {
		case len(matches) == 0:
			return nil, fmt.Errorf("MetalLB is %s but no BGPPeer declares the bgp-vip peer %s; refusing to mutate", bgpVIPMetalLBBackend, peer.Address)
		case len(matches) > 1:
			return nil, fmt.Errorf("MetalLB is %s but %d BGPPeers declare the bgp-vip peer %s; refusing to mutate an ambiguous fixture", bgpVIPMetalLBBackend, len(matches), peer.Address)
		}
		spec, _, _ := unstructured.NestedMap(matches[0].Object, "spec")
		peerASN, err := intField(spec, "peerASN")
		if err != nil {
			return nil, fmt.Errorf("BGPPeer %s: %w", matches[0].GetName(), err)
		}
		myASN, err := intField(spec, "myASN")
		if err != nil {
			return nil, fmt.Errorf("BGPPeer %s: %w", matches[0].GetName(), err)
		}
		if peerASN != peer.ASN || myASN != localASN {
			return nil, fmt.Errorf("BGPPeer %s does not match the bgp-vip session for %s (peerASN %d, want %d; myASN %d, want %d); refusing to mutate",
				matches[0].GetName(), peer.Address, peerASN, peer.ASN, myASN, localASN)
		}
		selected = append(selected, matches[0])
	}
	sort.Slice(selected, func(i, j int) bool {
		a, _, _ := unstructured.NestedString(selected[i].Object, "spec", "peerAddress")
		b, _, _ := unstructured.NestedString(selected[j].Object, "spec", "peerAddress")
		return a < b
	})
	return selected, nil
}

// bgpVIPMetalLBPeerAddresses returns the peer addresses of saved BGPPeers.
func bgpVIPMetalLBPeerAddresses(saved []*unstructured.Unstructured) []string {
	out := make([]string, 0, len(saved))
	for _, peer := range saved {
		address, _, _ := unstructured.NestedString(peer.Object, "spec", "peerAddress")
		out = append(out, address)
	}
	sort.Strings(out)
	return out
}

// bgpVIPMetalLBGenerated reports whether obj is one of the per-node
// FRRConfigurations the MetalLB speaker generates. The managedFields manager
// is the positive signal; the name prefix covers a speaker-created object
// whose manager has not been recorded yet.
func bgpVIPMetalLBGenerated(obj *unstructured.Unstructured) bool {
	managers, _, _ := unstructured.NestedSlice(obj.Object, "metadata", "managedFields")
	for _, entry := range managers {
		manager, _ := entry.(map[string]interface{})
		if stringField(manager, "manager") == bgpVIPMetalLBManager {
			return true
		}
	}
	return strings.HasPrefix(obj.GetName(), bgpVIPMetalLBPrefix)
}

// frrConfigurationNeighbors returns every neighbor of every router in obj.
func frrConfigurationNeighbors(obj *unstructured.Unstructured) ([]map[string]interface{}, error) {
	routers, _, err := unstructured.NestedSlice(obj.Object, "spec", "bgp", "routers")
	if err != nil {
		return nil, err
	}
	var out []map[string]interface{}
	for i, router := range routers {
		routerMap, ok := router.(map[string]interface{})
		if !ok {
			return nil, fmt.Errorf("spec.bgp.routers[%d] is not an object", i)
		}
		neighbors, _, err := unstructured.NestedSlice(routerMap, "neighbors")
		if err != nil {
			return nil, fmt.Errorf("spec.bgp.routers[%d].neighbors: %w", i, err)
		}
		for _, neighbor := range neighbors {
			neighborMap, ok := neighbor.(map[string]interface{})
			if !ok {
				return nil, fmt.Errorf("spec.bgp.routers[%d].neighbors entry is not an object", i)
			}
			out = append(out, neighborMap)
		}
	}
	return out, nil
}

func neighborByAddress(neighbors []map[string]interface{}, address string) (map[string]interface{}, bool) {
	for _, neighbor := range neighbors {
		if stringField(neighbor, "address") == address {
			return neighbor, true
		}
	}
	return nil, false
}

// durationSecondsField parses a metav1.Duration string such as "90s" or
// "1m30s" as whole seconds. An absent field is zero.
func durationSecondsField(fields map[string]interface{}, key string) (int64, error) {
	value := stringField(fields, key)
	if value == "" {
		return 0, nil
	}
	parsed, err := time.ParseDuration(value)
	if err != nil {
		return 0, fmt.Errorf("parse %s %q: %w", key, value, err)
	}
	return int64(parsed / time.Second), nil
}

// bgpVIPMetalLBDefinitionsPaused returns nil when no MetalLB-generated
// FRRConfiguration declares any of the addresses. The object may be empty or
// absent. Non-MetalLB FRRConfigurations, including bgp-vip itself, are
// ignored: the VIP neighbor must remain configured.
func bgpVIPMetalLBDefinitionsPaused(ctx context.Context, dyn dynamic.Interface, addresses []string) error {
	list, err := dyn.Resource(frrConfigurationGVR).Namespace(bgpVIPFRRNamespace).List(ctx, metav1.ListOptions{})
	if err != nil {
		return fmt.Errorf("list FRRConfigurations in %s: %w", bgpVIPFRRNamespace, err)
	}
	wanted := map[string]bool{}
	for _, address := range addresses {
		wanted[address] = true
	}
	for i := range list.Items {
		obj := &list.Items[i]
		if !bgpVIPMetalLBGenerated(obj) {
			continue
		}
		neighbors, err := frrConfigurationNeighbors(obj)
		if err != nil {
			return fmt.Errorf("%s: %w", obj.GetName(), err)
		}
		for _, neighbor := range neighbors {
			if address := stringField(neighbor, "address"); wanted[address] {
				return fmt.Errorf("%s still declares ToR neighbor %s", obj.GetName(), address)
			}
		}
	}
	return nil
}

// bgpVIPMetalLBDefinitionsHavePeers returns nil when every named
// metallb-<node> definition exists and declares every peer with the peer's
// timers.
func bgpVIPMetalLBDefinitionsHavePeers(ctx context.Context, dyn dynamic.Interface, nodes []string, peers []bgpVIPPeer) error {
	for _, node := range nodes {
		name := bgpVIPMetalLBPrefix + node
		obj, err := dyn.Resource(frrConfigurationGVR).Namespace(bgpVIPFRRNamespace).Get(ctx, name, metav1.GetOptions{})
		if err != nil {
			return fmt.Errorf("read FRRConfiguration %s: %w", name, err)
		}
		neighbors, err := frrConfigurationNeighbors(obj)
		if err != nil {
			return fmt.Errorf("%s: %w", name, err)
		}
		for _, peer := range peers {
			neighbor, ok := neighborByAddress(neighbors, peer.Address)
			if !ok {
				return fmt.Errorf("%s has no ToR neighbor %s", name, peer.Address)
			}
			hold, err := durationSecondsField(neighbor, "holdTime")
			if err != nil {
				return fmt.Errorf("%s neighbor %s: %w", name, peer.Address, err)
			}
			keepalive, err := durationSecondsField(neighbor, "keepaliveTime")
			if err != nil {
				return fmt.Errorf("%s neighbor %s: %w", name, peer.Address, err)
			}
			if peer.HoldTimeSeconds != 0 && hold != peer.HoldTimeSeconds {
				return fmt.Errorf("%s neighbor %s has hold time %ds, want %ds", name, peer.Address, hold, peer.HoldTimeSeconds)
			}
			if peer.KeepaliveTimeSeconds != 0 && keepalive != peer.KeepaliveTimeSeconds {
				return fmt.Errorf("%s neighbor %s has keepalive time %ds, want %ds", name, peer.Address, keepalive, peer.KeepaliveTimeSeconds)
			}
		}
	}
	return nil
}

// bgpVIPMetalLBPrefixes returns the sorted prefixes the MetalLB-generated
// definitions advertise to the shared ToR sessions.
func bgpVIPMetalLBPrefixes(ctx context.Context, dyn dynamic.Interface) ([]string, error) {
	list, err := dyn.Resource(frrConfigurationGVR).Namespace(bgpVIPFRRNamespace).List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, fmt.Errorf("list FRRConfigurations in %s: %w", bgpVIPFRRNamespace, err)
	}
	found := map[string]bool{}
	for i := range list.Items {
		obj := &list.Items[i]
		if !bgpVIPMetalLBGenerated(obj) {
			continue
		}
		neighbors, err := frrConfigurationNeighbors(obj)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", obj.GetName(), err)
		}
		for _, neighbor := range neighbors {
			prefixes, _, err := unstructured.NestedStringSlice(neighbor, "toAdvertise", "allowed", "prefixes")
			if err != nil {
				return nil, fmt.Errorf("%s: %w", obj.GetName(), err)
			}
			for _, prefix := range prefixes {
				found[prefix] = true
			}
		}
	}
	out := make([]string, 0, len(found))
	for prefix := range found {
		out = append(out, prefix)
	}
	sort.Strings(out)
	return out, nil
}

// pauseBGPVIPMetalLBPeers deletes the saved fixture peers and waits until no
// MetalLB-generated definition on any node declares any of their addresses.
// The VIP side (bgp-vip) is never touched.
func pauseBGPVIPMetalLBPeers(ctx context.Context, dyn dynamic.Interface, saved []*unstructured.Unstructured) error {
	addresses := bgpVIPMetalLBPeerAddresses(saved)
	return bgpVIPEventually(ctx, bgpVIPMetalLBTransitionTimeout, "delete the MetalLB peers and see the generated definitions clear", func(ctx context.Context) error {
		var errs []error
		for _, peer := range saved {
			err := dyn.Resource(bgpPeerGVR).Namespace(peer.GetNamespace()).Delete(ctx, peer.GetName(), metav1.DeleteOptions{})
			if err != nil && !apierrors.IsNotFound(err) {
				errs = append(errs, fmt.Errorf("delete BGPPeer %s/%s: %w", peer.GetNamespace(), peer.GetName(), err))
			}
		}
		if err := errors.Join(errs...); err != nil {
			return err
		}
		return bgpVIPMetalLBDefinitionsPaused(ctx, dyn, addresses)
	})
}

// restoreBGPVIPMetalLBPeers creates or updates every saved peer with the
// timers of the peer with the same address. Every peer is attempted and the
// errors are joined, so one failed peer cannot hide another's restore.
func restoreBGPVIPMetalLBPeers(ctx context.Context, dyn dynamic.Interface, saved []*unstructured.Unstructured, timers []bgpVIPPeer) error {
	byAddress := make(map[string]bgpVIPPeer, len(timers))
	for _, peer := range timers {
		byAddress[peer.Address] = peer
	}
	var errs []error
	for _, peer := range saved {
		spec, _, _ := unstructured.NestedMap(peer.Object, "spec")
		address := stringField(spec, "peerAddress")
		timer, ok := byAddress[address]
		if !ok {
			errs = append(errs, fmt.Errorf("BGPPeer %s: no timers for peer %s", peer.GetName(), address))
			continue
		}
		desired := cleanBGPVIPMetalLBPeer(peer, timer)
		if err := applyBGPVIPMetalLBPeer(ctx, dyn, desired); err != nil {
			errs = append(errs, fmt.Errorf("restore BGPPeer %s/%s: %w", desired.GetNamespace(), desired.GetName(), err))
		}
	}
	return errors.Join(errs...)
}

// cleanBGPVIPMetalLBPeer builds a create-ready copy of a saved BGPPeer with
// the timer fields set from peer, dropping the saved object's server-side
// metadata.
func cleanBGPVIPMetalLBPeer(saved *unstructured.Unstructured, peer bgpVIPPeer) *unstructured.Unstructured {
	spec, _, _ := unstructured.NestedMap(saved.Object, "spec")
	spec = runtime.DeepCopyJSONValue(spec).(map[string]interface{})
	if peer.HoldTimeSeconds > 0 {
		spec["holdTime"] = fmt.Sprintf("%ds", peer.HoldTimeSeconds)
	} else {
		delete(spec, "holdTime")
	}
	if peer.KeepaliveTimeSeconds > 0 {
		spec["keepaliveTime"] = fmt.Sprintf("%ds", peer.KeepaliveTimeSeconds)
	} else {
		delete(spec, "keepaliveTime")
	}
	return &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": saved.GetAPIVersion(),
		"kind":       saved.GetKind(),
		"metadata": map[string]interface{}{
			"name":      saved.GetName(),
			"namespace": saved.GetNamespace(),
		},
		"spec": spec,
	}}
}

// applyBGPVIPMetalLBPeer creates the peer, or updates the existing one in
// place so a partial restore converges without a duplicate error.
func applyBGPVIPMetalLBPeer(ctx context.Context, dyn dynamic.Interface, desired *unstructured.Unstructured) error {
	resource := dyn.Resource(bgpPeerGVR).Namespace(desired.GetNamespace())
	current, err := resource.Get(ctx, desired.GetName(), metav1.GetOptions{})
	switch {
	case apierrors.IsNotFound(err):
		_, err = resource.Create(ctx, desired, metav1.CreateOptions{})
		return err
	case err != nil:
		return err
	}
	current.Object["spec"] = runtime.DeepCopyJSONValue(desired.Object["spec"])
	_, err = resource.Update(ctx, current, metav1.UpdateOptions{})
	return err
}

// waitBGPVIPMetalLBRoutes waits until the ToR has a path to every prefix the
// MetalLB-generated definitions advertise from every node. Those are the same
// node-to-ToR sessions that carry the VIPs, so this proves the MetalLB routes
// returned on the shared sessions.
func waitBGPVIPMetalLBRoutes(ctx context.Context, h *bgpVIPHypervisor, oc *exutil.CLI, nodes []string, peers []bgpVIPPeer) error {
	if h == nil {
		return fmt.Errorf("the hypervisor is required to verify the shared MetalLB sessions")
	}
	var prefixes []string
	if err := bgpVIPEventually(ctx, bgpVIPMetalLBTransitionTimeout, "see the MetalLB-generated definitions advertise every family", func(ctx context.Context) error {
		var err error
		prefixes, err = bgpVIPMetalLBPrefixes(ctx, oc.AdminDynamicClient())
		if err != nil {
			return err
		}
		if len(prefixes) == 0 {
			return fmt.Errorf("the MetalLB-generated definitions advertise no prefix")
		}
		seen := map[bool]bool{}
		for _, prefix := range prefixes {
			seen[strings.Contains(prefix, ":")] = true
		}
		for _, peer := range peers {
			if !seen[peer.IPv6()] {
				return fmt.Errorf("the MetalLB-generated definitions advertise no prefix matching peer %s", peer.Address)
			}
		}
		return nil
	}); err != nil {
		return err
	}
	want := sets.New(nodes...)
	nodeIPs := bgpVIPNodeIPs(ctx, oc)
	for _, prefix := range prefixes {
		host, _, _ := strings.Cut(prefix, "/")
		if err := bgpVIPEventually(ctx, bgpVIPMetalLBTransitionTimeout, "see the ToR's paths to "+host+" from every node", func(ctx context.Context) error {
			return checkTorPaths(ctx, h, host, want, nodeIPs)
		}); err != nil {
			return err
		}
	}
	return nil
}
