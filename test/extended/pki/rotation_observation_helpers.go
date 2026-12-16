package pki

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/kubernetes"
	e2e "k8s.io/kubernetes/test/e2e/framework"

	pkiv1 "github.com/openshift/api/pki/v1"
	pkiv1client "github.com/openshift/client-go/pki/clientset/versioned/typed/pki/v1"
	"github.com/openshift/library-go/pkg/operator/certrotation"
)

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
	Signer   *pkiv1.SigningCertificateDefinition
	CABundle *pkiv1.CABundleDefinition
	Leaf     *pkiv1.LeafCertificateDefinition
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

// newestByOrdinal returns the element of items with the highest instance ordinal, or nil
// when items is empty. Instances are immutable, so the highest ordinal is the current one.
func newestByOrdinal[T any](items []T, name func(*T) string) *T {
	var newest *T
	for i := range items {
		if newest == nil || ordinalFromName(name(&items[i])) > ordinalFromName(name(newest)) {
			newest = &items[i]
		}
	}
	return newest
}

// currentSigningCertificate returns the highest-ordinal SigningCertificate instance
// belonging to the named definition, or nil when the definition has no instances yet.
func currentSigningCertificate(ctx context.Context, client pkiv1client.PkiV1Interface, definitionName string) (*pkiv1.SigningCertificate, error) {
	list, err := client.SigningCertificates().List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, fmt.Errorf("failed to list SigningCertificates: %w", err)
	}
	owned := slices.DeleteFunc(list.Items, func(sc pkiv1.SigningCertificate) bool {
		return sc.Spec.SigningCertificateDefinition.Name != definitionName
	})
	return newestByOrdinal(owned, func(sc *pkiv1.SigningCertificate) string { return sc.Name }), nil
}

// currentCABundle returns the highest-ordinal CABundle instance for the named definition,
// or nil when the definition has no instances yet.
func currentCABundle(ctx context.Context, client pkiv1client.PkiV1Interface, definitionName string) (*pkiv1.CABundle, error) {
	list, err := client.CABundles().List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, fmt.Errorf("failed to list CABundles: %w", err)
	}
	owned := slices.DeleteFunc(list.Items, func(cb pkiv1.CABundle) bool {
		return cb.Spec.CABundleDefinition.Name != definitionName
	})
	return newestByOrdinal(owned, func(cb *pkiv1.CABundle) string { return cb.Name }), nil
}

// currentLeafCertificate returns the highest-ordinal LeafCertificate instance for the
// named definition, or nil when the definition has no instances yet.
func currentLeafCertificate(ctx context.Context, client pkiv1client.PkiV1Interface, definitionName string) (*pkiv1.LeafCertificate, error) {
	list, err := client.LeafCertificates().List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, fmt.Errorf("failed to list LeafCertificates: %w", err)
	}
	owned := slices.DeleteFunc(list.Items, func(lc pkiv1.LeafCertificate) bool {
		return lc.Spec.LeafCertificateDefinition.Name != definitionName
	})
	return newestByOrdinal(owned, func(lc *pkiv1.LeafCertificate) string { return lc.Name }), nil
}

// caBundleThumbprints flattens the certificate thumbprints of a CABundle so assertions and
// failure messages can treat the bundle as the set of certificates it carries.
func caBundleThumbprints(caBundle *pkiv1.CABundle) []string {
	thumbprints := make([]string, 0, len(caBundle.Spec.CertificateThumbprints))
	for _, certificate := range caBundle.Spec.CertificateThumbprints {
		thumbprints = append(thumbprints, certificate.Thumbprint)
	}
	return thumbprints
}

// resolveRotationChain finds the Definition resources backing target and checks that they
// form a chain: the CABundleDefinition sources the signer and the LeafCertificateDefinition
// names it as its issuer. Every missing or mismatched piece is reported in one error.
func resolveRotationChain(ctx context.Context, client pkiv1client.PkiV1Interface, target rotationTargetRefs) (rotationChain, error) {
	signers, err := client.SigningCertificateDefinitions().List(ctx, metav1.ListOptions{})
	if err != nil {
		return rotationChain{}, fmt.Errorf("failed to list SigningCertificateDefinitions: %w", err)
	}
	caBundles, err := client.CABundleDefinitions().List(ctx, metav1.ListOptions{})
	if err != nil {
		return rotationChain{}, fmt.Errorf("failed to list CABundleDefinitions: %w", err)
	}
	leaves, err := client.LeafCertificateDefinitions().List(ctx, metav1.ListOptions{})
	if err != nil {
		return rotationChain{}, fmt.Errorf("failed to list LeafCertificateDefinitions: %w", err)
	}

	var chain rotationChain
	var problems []string

	signerIdx := slices.IndexFunc(signers.Items, func(s pkiv1.SigningCertificateDefinition) bool {
		return s.Spec.Secret.Namespace == target.SignerSecret.Namespace && s.Spec.Secret.Name == target.SignerSecret.Name
	})
	if signerIdx < 0 {
		problems = append(problems, fmt.Sprintf("no SigningCertificateDefinition for Secret %s/%s",
			target.SignerSecret.Namespace, target.SignerSecret.Name))
	} else {
		chain.Signer = &signers.Items[signerIdx]
	}

	caBundleIdx := slices.IndexFunc(caBundles.Items, func(c pkiv1.CABundleDefinition) bool {
		return c.Spec.ConfigMap.Namespace == target.CABundleConfigMap.Namespace && c.Spec.ConfigMap.Name == target.CABundleConfigMap.Name
	})
	switch {
	case caBundleIdx < 0:
		problems = append(problems, fmt.Sprintf("no CABundleDefinition for ConfigMap %s/%s",
			target.CABundleConfigMap.Namespace, target.CABundleConfigMap.Name))
	case signerIdx >= 0 && !sourcesSigner(&caBundles.Items[caBundleIdx], chain.Signer.Name):
		problems = append(problems, fmt.Sprintf("CABundleDefinition %q does not source SigningCertificateDefinition %q",
			caBundles.Items[caBundleIdx].Name, chain.Signer.Name))
	default:
		chain.CABundle = &caBundles.Items[caBundleIdx]
	}

	leafIdx := slices.IndexFunc(leaves.Items, func(l pkiv1.LeafCertificateDefinition) bool {
		return l.Spec.Secret.Namespace == target.LeafSecret.Namespace && l.Spec.Secret.Name == target.LeafSecret.Name
	})
	switch {
	case leafIdx < 0:
		problems = append(problems, fmt.Sprintf("no LeafCertificateDefinition for Secret %s/%s",
			target.LeafSecret.Namespace, target.LeafSecret.Name))
	case signerIdx >= 0 && leaves.Items[leafIdx].Spec.SigningCertificateDefinition.Name != chain.Signer.Name:
		problems = append(problems, fmt.Sprintf("LeafCertificateDefinition %q names signer %q, expected %q",
			leaves.Items[leafIdx].Name, leaves.Items[leafIdx].Spec.SigningCertificateDefinition.Name, chain.Signer.Name))
	default:
		chain.Leaf = &leaves.Items[leafIdx]
	}

	if len(problems) > 0 {
		return rotationChain{}, errors.New(strings.Join(problems, "; "))
	}
	return chain, nil
}

// sourcesSigner reports whether definition directly coalesces the named
// SigningCertificateDefinition. Nested CABundleDefinition sources form aggregator chains
// that the tests do not need to resolve transitively to observe a rotation.
func sourcesSigner(definition *pkiv1.CABundleDefinition, signerName string) bool {
	return slices.ContainsFunc(definition.Spec.Sources, func(source pkiv1.CABundleDefinitionSource) bool {
		return source.Type == pkiv1.CABundleDefinitionSourceTypeSigningCertificateDefinition &&
			source.SigningCertificateDefinition.Name == signerName
	})
}

// signingCertificateDefinitionNextOrdinal returns status.nextSigningCertificateOrdinal of the
// named SigningCertificateDefinition. A definition whose status has not been written yet
// reports 0, which callers poll past rather than treat as an error.
func signingCertificateDefinitionNextOrdinal(ctx context.Context, client pkiv1client.PkiV1Interface, name string) (int64, error) {
	definition, err := client.SigningCertificateDefinitions().Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		return 0, fmt.Errorf("failed to get SigningCertificateDefinition %q: %w", name, err)
	}
	if definition.Status == nil {
		return 0, nil
	}
	return definition.Status.NextSigningCertificateOrdinal, nil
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
	client pkiv1client.PkiV1Interface,
	definitionName string,
	previous *pkiv1.SigningCertificate,
	timeout time.Duration,
) (*pkiv1.SigningCertificate, error) {
	var observed *pkiv1.SigningCertificate
	err := wait.PollUntilContextTimeout(ctx, 5*time.Second, timeout, true, func(ctx context.Context) (bool, error) {
		current, err := currentSigningCertificate(ctx, client, definitionName)
		if err != nil || current == nil {
			return false, nil
		}
		if current.Name == previous.Name {
			return false, nil
		}
		// A new instance with an unset thumbprint means the controller has created the
		// object but not yet observed the certificate; keep waiting for the digest.
		if current.Spec.Thumbprint == "" || current.Spec.Thumbprint == previous.Spec.Thumbprint {
			return false, nil
		}
		observed = current
		return true, nil
	})
	if err != nil {
		return nil, fmt.Errorf("timed out waiting for a new SigningCertificate for definition %q (previous instance %q/%s): %w",
			definitionName, previous.Name, previous.Spec.Thumbprint, err)
	}
	return observed, nil
}

// waitForCABundleContainingThumbprint blocks until a CABundle instance for the definition
// lists the given certificate thumbprint.
func waitForCABundleContainingThumbprint(
	ctx context.Context,
	client pkiv1client.PkiV1Interface,
	definitionName string,
	thumbprint string,
	timeout time.Duration,
) (*pkiv1.CABundle, error) {
	var observed *pkiv1.CABundle
	err := wait.PollUntilContextTimeout(ctx, 5*time.Second, timeout, true, func(ctx context.Context) (bool, error) {
		current, err := currentCABundle(ctx, client, definitionName)
		if err != nil || current == nil {
			return false, nil
		}
		if !slices.Contains(caBundleThumbprints(current), thumbprint) {
			return false, nil
		}
		observed = current
		return true, nil
	})
	if err != nil {
		return nil, fmt.Errorf("timed out waiting for CABundle for definition %q to include thumbprint %s: %w",
			definitionName, thumbprint, err)
	}
	return observed, nil
}

// pemThumbprints returns the pki.openshift.io thumbprint of every CERTIFICATE block in a
// PEM bundle: the lowercase hex SHA-256 of the certificate's DER bytes. Non-certificate
// blocks are skipped so a bundle carrying other material still yields its certificates.
func pemThumbprints(bundlePEM []byte) []string {
	var thumbprints []string
	for rest := bundlePEM; len(rest) > 0; {
		var block *pem.Block
		block, rest = pem.Decode(rest)
		if block == nil {
			break
		}
		if block.Type != "CERTIFICATE" {
			continue
		}
		sum := sha256.Sum256(block.Bytes)
		thumbprints = append(thumbprints, hex.EncodeToString(sum[:]))
	}
	return thumbprints
}

// waitForRequestHeaderCATrust blocks until the given signer thumbprint appears in the
// request-header CA that kube-apiserver republishes for the aggregated apiservers.
//
// This is deliberately read from the consumers' side rather than from pki.openshift.io. A
// CABundle instance records that the operator published the rotated signer; this ConfigMap
// records that kube-apiserver has actually reloaded it and handed it to the aggregated
// apiservers, which is the condition that makes rotating the aggregator-client leaf safe.
func waitForRequestHeaderCATrust(
	ctx context.Context,
	kubeClient kubernetes.Interface,
	thumbprint string,
	timeout time.Duration,
) error {
	var lastObserved []string
	err := wait.PollUntilContextTimeout(ctx, 5*time.Second, timeout, true, func(ctx context.Context) (bool, error) {
		configMap, err := kubeClient.CoreV1().
			ConfigMaps(extensionAPIServerAuthenticationNamespace).
			Get(ctx, extensionAPIServerAuthenticationName, metav1.GetOptions{})
		if err != nil {
			// The ConfigMap is rewritten by kube-apiserver; a transient read error during
			// its own rollout is expected, so keep polling rather than failing the test.
			return false, nil
		}
		lastObserved = pemThumbprints([]byte(configMap.Data[requestHeaderClientCAKey]))
		return slices.Contains(lastObserved, thumbprint), nil
	})
	if err != nil {
		return fmt.Errorf("timed out waiting for thumbprint %s to appear in %s/%s[%s] (observed %v): %w",
			thumbprint, extensionAPIServerAuthenticationNamespace, extensionAPIServerAuthenticationName,
			requestHeaderClientCAKey, lastObserved, err)
	}
	return nil
}

// waitForNewLeafCertificate blocks until a LeafCertificate instance for the definition
// appears that is distinct from previous and carries a different thumbprint.
func waitForNewLeafCertificate(
	ctx context.Context,
	client pkiv1client.PkiV1Interface,
	definitionName string,
	previous *pkiv1.LeafCertificate,
	timeout time.Duration,
) (*pkiv1.LeafCertificate, error) {
	var observed *pkiv1.LeafCertificate
	err := wait.PollUntilContextTimeout(ctx, 5*time.Second, timeout, true, func(ctx context.Context) (bool, error) {
		current, err := currentLeafCertificate(ctx, client, definitionName)
		if err != nil || current == nil {
			return false, nil
		}
		if current.Name == previous.Name {
			return false, nil
		}
		if current.Spec.Thumbprint == "" || current.Spec.Thumbprint == previous.Spec.Thumbprint {
			return false, nil
		}
		observed = current
		return true, nil
	})
	if err != nil {
		return nil, fmt.Errorf("timed out waiting for a new LeafCertificate for definition %q (previous instance %q/%s): %w",
			definitionName, previous.Name, previous.Spec.Thumbprint, err)
	}
	return observed, nil
}

// logChain records the chain under test so a failed run shows which definitions were
// selected without needing to re-list the cluster.
func logChain(chain rotationChain) {
	e2e.Logf("  rotation chain:")
	e2e.Logf("    SigningCertificateDefinition %q -> secret %s/%s",
		chain.Signer.Name, chain.Signer.Spec.Secret.Namespace, chain.Signer.Spec.Secret.Name)
	e2e.Logf("    CABundleDefinition           %q -> configmap %s/%s",
		chain.CABundle.Name, chain.CABundle.Spec.ConfigMap.Namespace, chain.CABundle.Spec.ConfigMap.Name)
	e2e.Logf("    LeafCertificateDefinition    %q -> secret %s/%s",
		chain.Leaf.Name, chain.Leaf.Spec.Secret.Namespace, chain.Leaf.Spec.Secret.Name)
}
