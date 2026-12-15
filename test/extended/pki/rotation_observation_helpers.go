package pki

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
	e2e "k8s.io/kubernetes/test/e2e/framework"

	"github.com/openshift/library-go/pkg/operator/certrotation"
)

// The pki.openshift.io/v1 observation APIs (openshift/api#3233) are reached through the
// dynamic client rather than a generated clientset: openshift/client-go does not yet
// publish a pki clientset, and origin's vendored openshift/api predates the pki package.
// Switching to a typed client later is a mechanical change confined to this file.
var (
	signingCertificateDefinitionGVR = schema.GroupVersionResource{Group: "pki.openshift.io", Version: "v1", Resource: "signingcertificatedefinitions"}
	signingCertificateGVR           = schema.GroupVersionResource{Group: "pki.openshift.io", Version: "v1", Resource: "signingcertificates"}
	caBundleDefinitionGVR           = schema.GroupVersionResource{Group: "pki.openshift.io", Version: "v1", Resource: "cabundledefinitions"}
	caBundleGVR                     = schema.GroupVersionResource{Group: "pki.openshift.io", Version: "v1", Resource: "cabundles"}
	leafCertificateDefinitionGVR    = schema.GroupVersionResource{Group: "pki.openshift.io", Version: "v1", Resource: "leafcertificatedefinitions"}
	leafCertificateGVR              = schema.GroupVersionResource{Group: "pki.openshift.io", Version: "v1", Resource: "leafcertificates"}
)

// signingCertificateDefinitionInfo projects the fields of a SigningCertificateDefinition
// that the rotation-observation tests depend on.
type signingCertificateDefinitionInfo struct {
	Name            string
	SecretNamespace string
	SecretName      string
	NextOrdinal     int64
}

// signingCertificateInfo projects an observed SigningCertificate instance.
type signingCertificateInfo struct {
	Name           string
	DefinitionName string
	Thumbprint     string
	Algorithm      string
	Ordinal        int64
}

// caBundleDefinitionInfo projects a CABundleDefinition, including which
// SigningCertificateDefinitions it directly coalesces.
type caBundleDefinitionInfo struct {
	Name                              string
	ConfigMapNamespace                string
	ConfigMapName                     string
	SigningCertificateDefinitionNames []string
	NextOrdinal                       int64
}

// caBundleInfo projects an observed CABundle instance.
type caBundleInfo struct {
	Name                   string
	DefinitionName         string
	Thumbprint             string
	CertificateThumbprints []string
	Ordinal                int64
}

// leafCertificateDefinitionInfo projects a LeafCertificateDefinition.
type leafCertificateDefinitionInfo struct {
	Name                             string
	SigningCertificateDefinitionName string
	SecretNamespace                  string
	SecretName                       string
	NextOrdinal                      int64
}

// leafCertificateInfo projects an observed LeafCertificate instance.
type leafCertificateInfo struct {
	Name                         string
	DefinitionName               string
	Thumbprint                   string
	IssuerThumbprint             string
	IssuerSigningCertificateName string
	Ordinal                      int64
}

// objectRef names a namespaced Secret or ConfigMap.
type objectRef struct {
	Namespace string
	Name      string
}

// rotationTargetRefs identifies a signer -> CA bundle -> leaf chain by the Secrets and
// ConfigMap that back it.
type rotationTargetRefs struct {
	SignerSecret      objectRef
	CABundleConfigMap objectRef
	LeafSecret        objectRef
}

// rotationChain is the resolved signer -> CA bundle -> leaf graph of Definition resources.
// The tests drive a rotation at the signer and leaf ends of this chain and observe the
// result through the instances.
type rotationChain struct {
	Signer   signingCertificateDefinitionInfo
	CABundle caBundleDefinitionInfo
	Leaf     leafCertificateDefinitionInfo
}

func nestedString(obj map[string]interface{}, fields ...string) string {
	v, found, err := unstructured.NestedString(obj, fields...)
	if err != nil || !found {
		return ""
	}
	return v
}

func nestedInt64(obj map[string]interface{}, fields ...string) int64 {
	v, found, err := unstructured.NestedInt64(obj, fields...)
	if err != nil || !found {
		return 0
	}
	return v
}

// ordinalFromName extracts the trailing ordinal from an instance name. Instance names
// are always "<definition name>-<ordinal>". A name without a parseable numeric suffix
// yields -1 so callers can still order deterministically without crashing.
func ordinalFromName(name string) int64 {
	idx := strings.LastIndex(name, "-")
	if idx < 0 || idx == len(name)-1 {
		return -1
	}
	ordinal, err := strconv.ParseInt(name[idx+1:], 10, 64)
	if err != nil {
		return -1
	}
	return ordinal
}

func listSigningCertificateDefinitions(ctx context.Context, dynamicClient dynamic.Interface) ([]signingCertificateDefinitionInfo, error) {
	list, err := dynamicClient.Resource(signingCertificateDefinitionGVR).List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, fmt.Errorf("failed to list SigningCertificateDefinitions: %w", err)
	}

	definitions := make([]signingCertificateDefinitionInfo, 0, len(list.Items))
	for _, item := range list.Items {
		definitions = append(definitions, signingCertificateDefinitionInfo{
			Name:            item.GetName(),
			SecretNamespace: nestedString(item.Object, "spec", "secret", "namespace"),
			SecretName:      nestedString(item.Object, "spec", "secret", "name"),
			NextOrdinal:     nestedInt64(item.Object, "status", "nextSigningCertificateOrdinal"),
		})
	}
	return definitions, nil
}

func listCABundleDefinitions(ctx context.Context, dynamicClient dynamic.Interface) ([]caBundleDefinitionInfo, error) {
	list, err := dynamicClient.Resource(caBundleDefinitionGVR).List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, fmt.Errorf("failed to list CABundleDefinitions: %w", err)
	}

	definitions := make([]caBundleDefinitionInfo, 0, len(list.Items))
	for _, item := range list.Items {
		definition := caBundleDefinitionInfo{
			Name:               item.GetName(),
			ConfigMapNamespace: nestedString(item.Object, "spec", "configMap", "namespace"),
			ConfigMapName:      nestedString(item.Object, "spec", "configMap", "name"),
			NextOrdinal:        nestedInt64(item.Object, "status", "nextCABundleOrdinal"),
		}

		sources, _, _ := unstructured.NestedSlice(item.Object, "spec", "sources")
		for _, raw := range sources {
			source, ok := raw.(map[string]interface{})
			if !ok {
				continue
			}
			// Only direct SigningCertificateDefinition sources are followed. Nested
			// CABundleDefinition sources form aggregator chains that the tests do not
			// need to resolve transitively to observe a rotation.
			if nestedString(source, "type") != "SigningCertificateDefinition" {
				continue
			}
			if name := nestedString(source, "signingCertificateDefinition", "name"); name != "" {
				definition.SigningCertificateDefinitionNames = append(definition.SigningCertificateDefinitionNames, name)
			}
		}
		definitions = append(definitions, definition)
	}
	return definitions, nil
}

func listLeafCertificateDefinitions(ctx context.Context, dynamicClient dynamic.Interface) ([]leafCertificateDefinitionInfo, error) {
	list, err := dynamicClient.Resource(leafCertificateDefinitionGVR).List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, fmt.Errorf("failed to list LeafCertificateDefinitions: %w", err)
	}

	definitions := make([]leafCertificateDefinitionInfo, 0, len(list.Items))
	for _, item := range list.Items {
		definitions = append(definitions, leafCertificateDefinitionInfo{
			Name:                             item.GetName(),
			SigningCertificateDefinitionName: nestedString(item.Object, "spec", "signingCertificateDefinition", "name"),
			SecretNamespace:                  nestedString(item.Object, "spec", "secret", "namespace"),
			SecretName:                       nestedString(item.Object, "spec", "secret", "name"),
			NextOrdinal:                      nestedInt64(item.Object, "status", "nextLeafCertificateOrdinal"),
		})
	}
	return definitions, nil
}

// currentSigningCertificate returns the highest-ordinal SigningCertificate instance
// belonging to the named definition. found is false when the definition has no
// instances yet.
func currentSigningCertificate(ctx context.Context, dynamicClient dynamic.Interface, definitionName string) (signingCertificateInfo, bool, error) {
	list, err := dynamicClient.Resource(signingCertificateGVR).List(ctx, metav1.ListOptions{})
	if err != nil {
		return signingCertificateInfo{}, false, fmt.Errorf("failed to list SigningCertificates: %w", err)
	}

	var newest signingCertificateInfo
	found := false
	for _, item := range list.Items {
		if nestedString(item.Object, "spec", "signingCertificateDefinition", "name") != definitionName {
			continue
		}
		candidate := signingCertificateInfo{
			Name:           item.GetName(),
			DefinitionName: definitionName,
			Thumbprint:     nestedString(item.Object, "spec", "thumbprint"),
			Algorithm:      nestedString(item.Object, "spec", "algorithm"),
			Ordinal:        ordinalFromName(item.GetName()),
		}
		if !found || candidate.Ordinal > newest.Ordinal {
			newest = candidate
			found = true
		}
	}
	return newest, found, nil
}

// currentCABundle returns the highest-ordinal CABundle instance for the named definition.
func currentCABundle(ctx context.Context, dynamicClient dynamic.Interface, definitionName string) (caBundleInfo, bool, error) {
	list, err := dynamicClient.Resource(caBundleGVR).List(ctx, metav1.ListOptions{})
	if err != nil {
		return caBundleInfo{}, false, fmt.Errorf("failed to list CABundles: %w", err)
	}

	var newest caBundleInfo
	found := false
	for _, item := range list.Items {
		if nestedString(item.Object, "spec", "caBundleDefinition", "name") != definitionName {
			continue
		}
		candidate := caBundleInfo{
			Name:           item.GetName(),
			DefinitionName: definitionName,
			Thumbprint:     nestedString(item.Object, "spec", "thumbprint"),
			Ordinal:        ordinalFromName(item.GetName()),
		}

		thumbprints, _, _ := unstructured.NestedSlice(item.Object, "spec", "certificateThumbprints")
		for _, raw := range thumbprints {
			entry, ok := raw.(map[string]interface{})
			if !ok {
				continue
			}
			if thumbprint := nestedString(entry, "thumbprint"); thumbprint != "" {
				candidate.CertificateThumbprints = append(candidate.CertificateThumbprints, thumbprint)
			}
		}

		if !found || candidate.Ordinal > newest.Ordinal {
			newest = candidate
			found = true
		}
	}
	return newest, found, nil
}

// currentLeafCertificate returns the highest-ordinal LeafCertificate instance for the
// named definition.
func currentLeafCertificate(ctx context.Context, dynamicClient dynamic.Interface, definitionName string) (leafCertificateInfo, bool, error) {
	list, err := dynamicClient.Resource(leafCertificateGVR).List(ctx, metav1.ListOptions{})
	if err != nil {
		return leafCertificateInfo{}, false, fmt.Errorf("failed to list LeafCertificates: %w", err)
	}

	var newest leafCertificateInfo
	found := false
	for _, item := range list.Items {
		if nestedString(item.Object, "spec", "leafCertificateDefinition", "name") != definitionName {
			continue
		}
		candidate := leafCertificateInfo{
			Name:                         item.GetName(),
			DefinitionName:               definitionName,
			Thumbprint:                   nestedString(item.Object, "spec", "thumbprint"),
			IssuerThumbprint:             nestedString(item.Object, "spec", "issuer", "thumbprint"),
			IssuerSigningCertificateName: nestedString(item.Object, "spec", "issuer", "signingCertificate", "name"),
			Ordinal:                      ordinalFromName(item.GetName()),
		}
		if !found || candidate.Ordinal > newest.Ordinal {
			newest = candidate
			found = true
		}
	}
	return newest, found, nil
}

// resolveRotationChain finds the Definition resources backing target and checks that they
// form a chain: the CABundleDefinition sources the signer and the LeafCertificateDefinition
// names it as its issuer. Every missing or mismatched piece is reported in one error.
func resolveRotationChain(ctx context.Context, dynamicClient dynamic.Interface, target rotationTargetRefs) (rotationChain, error) {
	signers, err := listSigningCertificateDefinitions(ctx, dynamicClient)
	if err != nil {
		return rotationChain{}, err
	}
	caBundles, err := listCABundleDefinitions(ctx, dynamicClient)
	if err != nil {
		return rotationChain{}, err
	}
	leaves, err := listLeafCertificateDefinitions(ctx, dynamicClient)
	if err != nil {
		return rotationChain{}, err
	}

	var chain rotationChain
	var problems []string

	signerIdx := slices.IndexFunc(signers, func(s signingCertificateDefinitionInfo) bool {
		return s.SecretNamespace == target.SignerSecret.Namespace && s.SecretName == target.SignerSecret.Name
	})
	if signerIdx < 0 {
		problems = append(problems, fmt.Sprintf("no SigningCertificateDefinition for Secret %s/%s",
			target.SignerSecret.Namespace, target.SignerSecret.Name))
	} else {
		chain.Signer = signers[signerIdx]
	}

	caBundleIdx := slices.IndexFunc(caBundles, func(c caBundleDefinitionInfo) bool {
		return c.ConfigMapNamespace == target.CABundleConfigMap.Namespace && c.ConfigMapName == target.CABundleConfigMap.Name
	})
	switch {
	case caBundleIdx < 0:
		problems = append(problems, fmt.Sprintf("no CABundleDefinition for ConfigMap %s/%s",
			target.CABundleConfigMap.Namespace, target.CABundleConfigMap.Name))
	case signerIdx >= 0 && !slices.Contains(caBundles[caBundleIdx].SigningCertificateDefinitionNames, chain.Signer.Name):
		problems = append(problems, fmt.Sprintf("CABundleDefinition %q does not source SigningCertificateDefinition %q",
			caBundles[caBundleIdx].Name, chain.Signer.Name))
	default:
		chain.CABundle = caBundles[caBundleIdx]
	}

	leafIdx := slices.IndexFunc(leaves, func(l leafCertificateDefinitionInfo) bool {
		return l.SecretNamespace == target.LeafSecret.Namespace && l.SecretName == target.LeafSecret.Name
	})
	switch {
	case leafIdx < 0:
		problems = append(problems, fmt.Sprintf("no LeafCertificateDefinition for Secret %s/%s",
			target.LeafSecret.Namespace, target.LeafSecret.Name))
	case signerIdx >= 0 && leaves[leafIdx].SigningCertificateDefinitionName != chain.Signer.Name:
		problems = append(problems, fmt.Sprintf("LeafCertificateDefinition %q names signer %q, expected %q",
			leaves[leafIdx].Name, leaves[leafIdx].SigningCertificateDefinitionName, chain.Signer.Name))
	default:
		chain.Leaf = leaves[leafIdx]
	}

	if len(problems) > 0 {
		return rotationChain{}, errors.New(strings.Join(problems, "; "))
	}
	return chain, nil
}

// signingCertificateDefinitionNextOrdinal returns status.nextSigningCertificateOrdinal of the
// named SigningCertificateDefinition.
func signingCertificateDefinitionNextOrdinal(ctx context.Context, dynamicClient dynamic.Interface, name string) (int64, error) {
	item, err := dynamicClient.Resource(signingCertificateDefinitionGVR).Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		return 0, fmt.Errorf("failed to get SigningCertificateDefinition %q: %w", name, err)
	}
	return nestedInt64(item.Object, "status", "nextSigningCertificateOrdinal"), nil
}

// expireCertificateSecret triggers rotation of a library-go managed certificate by setting
// its not-after annotation to a time in the past. library-go then treats the certificate as
// expired and regenerates it in place, so the Secret never goes missing.
func expireCertificateSecret(ctx context.Context, kubeClient kubernetes.Interface, namespace, name string) error {
	patch, err := json.Marshal(map[string]any{
		"metadata": map[string]any{
			"annotations": map[string]string{
				certrotation.CertificateNotAfterAnnotation: time.Now().Add(-time.Hour).UTC().Format(time.RFC3339),
			},
		},
	})
	if err != nil {
		return err
	}
	_, err = kubeClient.CoreV1().Secrets(namespace).Patch(ctx, name, types.MergePatchType, patch, metav1.PatchOptions{})
	return err
}

// waitForNewSigningCertificate blocks until a SigningCertificate instance for the
// definition appears that is distinct from previous and carries a different thumbprint.
func waitForNewSigningCertificate(
	ctx context.Context,
	dynamicClient dynamic.Interface,
	definitionName string,
	previous signingCertificateInfo,
	timeout time.Duration,
) (signingCertificateInfo, error) {
	var observed signingCertificateInfo
	err := wait.PollUntilContextTimeout(ctx, 5*time.Second, timeout, true, func(ctx context.Context) (bool, error) {
		current, found, err := currentSigningCertificate(ctx, dynamicClient, definitionName)
		if err != nil || !found {
			return false, nil
		}
		if current.Name == previous.Name {
			return false, nil
		}
		// A new instance with an unset thumbprint means the controller has created the
		// object but not yet observed the certificate; keep waiting for the digest.
		if current.Thumbprint == "" || current.Thumbprint == previous.Thumbprint {
			return false, nil
		}
		observed = current
		return true, nil
	})
	if err != nil {
		return signingCertificateInfo{}, fmt.Errorf("timed out waiting for a new SigningCertificate for definition %q (previous instance %q/%s): %w",
			definitionName, previous.Name, previous.Thumbprint, err)
	}
	return observed, nil
}

// waitForCABundleContainingThumbprint blocks until a CABundle instance for the definition
// lists the given certificate thumbprint.
func waitForCABundleContainingThumbprint(
	ctx context.Context,
	dynamicClient dynamic.Interface,
	definitionName string,
	thumbprint string,
	timeout time.Duration,
) (caBundleInfo, error) {
	var observed caBundleInfo
	err := wait.PollUntilContextTimeout(ctx, 5*time.Second, timeout, true, func(ctx context.Context) (bool, error) {
		current, found, err := currentCABundle(ctx, dynamicClient, definitionName)
		if err != nil || !found {
			return false, nil
		}
		for _, candidate := range current.CertificateThumbprints {
			if candidate == thumbprint {
				observed = current
				return true, nil
			}
		}
		return false, nil
	})
	if err != nil {
		return caBundleInfo{}, fmt.Errorf("timed out waiting for CABundle for definition %q to include thumbprint %s: %w",
			definitionName, thumbprint, err)
	}
	return observed, nil
}

// waitForNewLeafCertificate blocks until a LeafCertificate instance for the definition
// appears that is distinct from previous and carries a different thumbprint.
func waitForNewLeafCertificate(
	ctx context.Context,
	dynamicClient dynamic.Interface,
	definitionName string,
	previous leafCertificateInfo,
	timeout time.Duration,
) (leafCertificateInfo, error) {
	var observed leafCertificateInfo
	err := wait.PollUntilContextTimeout(ctx, 5*time.Second, timeout, true, func(ctx context.Context) (bool, error) {
		current, found, err := currentLeafCertificate(ctx, dynamicClient, definitionName)
		if err != nil || !found {
			return false, nil
		}
		if current.Name == previous.Name {
			return false, nil
		}
		if current.Thumbprint == "" || current.Thumbprint == previous.Thumbprint {
			return false, nil
		}
		observed = current
		return true, nil
	})
	if err != nil {
		return leafCertificateInfo{}, fmt.Errorf("timed out waiting for a new LeafCertificate for definition %q (previous instance %q/%s): %w",
			definitionName, previous.Name, previous.Thumbprint, err)
	}
	return observed, nil
}

// logChain records the chain under test so a failed run shows which definitions were
// selected without needing to re-list the cluster.
func logChain(chain rotationChain) {
	e2e.Logf("  rotation chain:")
	e2e.Logf("    SigningCertificateDefinition %q -> secret %s/%s",
		chain.Signer.Name, chain.Signer.SecretNamespace, chain.Signer.SecretName)
	e2e.Logf("    CABundleDefinition           %q -> configmap %s/%s",
		chain.CABundle.Name, chain.CABundle.ConfigMapNamespace, chain.CABundle.ConfigMapName)
	e2e.Logf("    LeafCertificateDefinition    %q -> secret %s/%s",
		chain.Leaf.Name, chain.Leaf.SecretNamespace, chain.Leaf.SecretName)
}
