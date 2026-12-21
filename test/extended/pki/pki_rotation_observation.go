package pki

import (
	"context"
	"time"

	g "github.com/onsi/ginkgo/v2"
	o "github.com/onsi/gomega"

	"k8s.io/client-go/kubernetes"
	e2e "k8s.io/kubernetes/test/e2e/framework"

	pkiv1client "github.com/openshift/client-go/pki/clientset/versioned/typed/pki/v1"
	exutil "github.com/openshift/origin/test/extended/util"
)

const (
	// managedConfigNamespace holds the platform-managed copies of CA bundles that the
	// kube-apiserver operator publishes for other components to consume.
	managedConfigNamespace = "openshift-config-managed"

	// extensionAPIServerAuthenticationNamespace and extensionAPIServerAuthenticationName
	// identify the ConfigMap in which kube-apiserver republishes its request-header CA for
	// the aggregated apiservers. Seeing the rotated signer here means the trust change has
	// reached the consumers of the aggregator chain, not just the pki.openshift.io view.
	extensionAPIServerAuthenticationNamespace = "kube-system"
	extensionAPIServerAuthenticationName      = "extension-apiserver-authentication"
	requestHeaderClientCAKey                  = "requestheader-client-ca-file"

	// signerRotationTimeout bounds how long the signer half of the chain may take.
	// Expiring the signer secret makes library-go regenerate it, and the observation
	// controller must then publish a new SigningCertificate.
	signerRotationTimeout = 10 * time.Minute

	// caBundlePropagationTimeout bounds propagation of a new signer thumbprint into
	// the CABundle that coalesces it.
	caBundlePropagationTimeout = 10 * time.Minute

	// leafRotationTimeout bounds the leaf half of the chain.
	leafRotationTimeout = 10 * time.Minute

	// nextOrdinalTimeout bounds how long the definition's status may lag behind the
	// creation of a new SigningCertificate instance.
	nextOrdinalTimeout = 2 * time.Minute

	// trustPropagationTimeout bounds how long kube-apiserver may take to reload the rotated
	// request-header CA and republish it for the aggregated apiservers.
	trustPropagationTimeout = 10 * time.Minute
)

// rotationTarget is the single signer -> CA bundle -> leaf chain this test rotates. It is
// identified by its backing Secrets and ConfigMap because Definition names are a producer
// convention. A later whole-cluster rotation test would replace this with every Definition.
//
// The aggregator front-proxy chain is chosen because every hop in it is in-cluster and
// hot-reloaded, so rotating it should not register as observed disruption:
//
//   - aggregator-client-ca is an UnrevisionedResource (CertConfigMaps) and aggregator-client
//     is an UnrevisionedResource (CertSecrets) in cluster-kube-apiserver-operator, so neither
//     rotation rolls out a new kube-apiserver revision.
//   - The CA reaches its consumers over a short in-cluster path: the operator writes
//     openshift-config-managed/kube-apiserver-aggregator-client-ca, resource-sync copies it to
//     openshift-kube-apiserver/aggregator-client-ca, the cert-syncer writes it into the static
//     pod directory, and kube-apiserver reloads --requestheader-client-ca-file dynamically and
//     republishes it in kube-system/extension-apiserver-authentication, which the aggregated
//     apiservers watch. No machine-config-operator hop and no node reboot.
//
// By contrast the kube-apiserver-to-kubelet chain this test previously rotated publishes its
// CA to the kubelets through the machine-config-operator. That takes minutes, during which
// kube-apiserver -> kubelet calls (oc logs, exec, port-forward) can fail cluster-wide, which
// is the disruption this variant is trying to avoid.
var rotationTarget = rotationTargetRefs{
	SignerSecret:      objectRef{Namespace: kubeAPIServerOperatorNamespace, Name: "aggregator-client-signer"},
	CABundleConfigMap: objectRef{Namespace: managedConfigNamespace, Name: "kube-apiserver-aggregator-client-ca"},
	LeafSecret:        objectRef{Namespace: kubeAPIServerNamespace, Name: "aggregator-client"},
}

var _ = g.Describe("[sig-kube-apiserver][OCPFeatureGate:ClusterWideCertRotation][Serial][Disruptive][Suite:openshift/pkiconfig] PKI rotation observation", g.Label("Disruptive", "OCPFeatureGate:ClusterWideCertRotation", "Serial", "sig-kube-apiserver"), g.Serial, func() {
	oc := exutil.NewCLIWithoutNamespace("pki-rotation-observation")

	g.It("should observe a signer rotation, its propagation into the CA bundle, and a dependent leaf rotation [apigroup:pki.openshift.io][Skipped:MicroShift]", g.Label("Skipped:MicroShift", "apigroup:pki.openshift.io"), func(ctx context.Context) {
		testRotationIsObservable(ctx, oc.AdminKubeClient(), oc.AdminPKIClient().PkiV1())
	})
})

// testRotationIsObservable drives the rotation-observation scenario end to end:
//
//  1. resolve the *Definition resources for the rotationTarget chain
//  2. record the current state from the instances of those definitions
//  3. trigger a signer rotation
//  4. observe a new SigningCertificate instance with a different thumbprint
//  5. observe that thumbprint propagate into the CABundle instance
//  6. wait for the rotated signer to reach the consumers of the chain before touching the
//     leaf, so the leaf is never presented to a peer that does not yet trust its issuer
//  7. trigger a leaf rotation
//  8. observe a new LeafCertificate instance whose thumbprint changed and whose issuer
//     references the new signer thumbprint
func testRotationIsObservable(ctx context.Context, kubeClient kubernetes.Interface, pkiClient pkiv1client.PkiV1Interface) {
	// ---- Step 1: resolve the Definition resources for the target chain -------------
	g.By("resolving the Definition resources for the signer -> CA bundle -> leaf chain")

	chain, err := resolveRotationChain(ctx, pkiClient, rotationTarget)
	o.Expect(err).NotTo(o.HaveOccurred(), "the rotation chain cannot be observed end to end")
	logChain(chain)

	// ---- Step 2: get current state from the instances of those definitions ---------
	g.By("recording the current state of the instances")

	signerBefore, err := currentSigningCertificate(ctx, pkiClient, chain.Signer.Name)
	o.Expect(err).NotTo(o.HaveOccurred(), "error reading current SigningCertificate for %q", chain.Signer.Name)
	o.Expect(signerBefore).NotTo(o.BeNil(), "SigningCertificateDefinition %q has no SigningCertificate instance", chain.Signer.Name)
	o.Expect(signerBefore.Spec.Thumbprint).NotTo(o.BeEmpty(),
		"SigningCertificate %q has no thumbprint, so a rotation cannot be distinguished", signerBefore.Name)

	caBundleBefore, err := currentCABundle(ctx, pkiClient, chain.CABundle.Name)
	o.Expect(err).NotTo(o.HaveOccurred(), "error reading current CABundle for %q", chain.CABundle.Name)
	o.Expect(caBundleBefore).NotTo(o.BeNil(), "CABundleDefinition %q has no CABundle instance", chain.CABundle.Name)
	o.Expect(caBundleBefore.Spec.CertificateThumbprints).To(o.ContainElement(signerBefore.Spec.Thumbprint),
		"CABundle %q should already contain the current signer thumbprint %s before rotation",
		caBundleBefore.Name, signerBefore.Spec.Thumbprint)

	leafBefore, err := currentLeafCertificate(ctx, pkiClient, chain.Leaf.Name)
	o.Expect(err).NotTo(o.HaveOccurred(), "error reading current LeafCertificate for %q", chain.Leaf.Name)
	o.Expect(leafBefore).NotTo(o.BeNil(), "LeafCertificateDefinition %q has no LeafCertificate instance", chain.Leaf.Name)
	o.Expect(leafBefore.Spec.Thumbprint).NotTo(o.BeEmpty(),
		"LeafCertificate %q has no thumbprint, so a rotation cannot be distinguished", leafBefore.Name)

	e2e.Logf("  before rotation:")
	e2e.Logf("    SigningCertificate %q thumbprint %s", signerBefore.Name, signerBefore.Spec.Thumbprint)
	e2e.Logf("    CABundle           %q thumbprint %s (%d certificates)",
		caBundleBefore.Name, caBundleBefore.Spec.Thumbprint, len(caBundleBefore.Spec.CertificateThumbprints))
	e2e.Logf("    LeafCertificate    %q thumbprint %s issued by %s",
		leafBefore.Name, leafBefore.Spec.Thumbprint, leafBefore.Status.Issuer.Thumbprint)

	// ---- Step 3: trigger a signer rotation -----------------------------------------
	g.By("triggering a rotation of the signing certificate")

	err = expireCertificateSecret(ctx, kubeClient, chain.Signer.Spec.Secret.Namespace, chain.Signer.Spec.Secret.Name)
	o.Expect(err).NotTo(o.HaveOccurred(), "failed to expire signer secret %s/%s",
		chain.Signer.Spec.Secret.Namespace, chain.Signer.Spec.Secret.Name)
	e2e.Logf("  marked signer secret %s/%s as expired", chain.Signer.Spec.Secret.Namespace, chain.Signer.Spec.Secret.Name)

	// ---- Step 4: a new instance with a different thumbprint ------------------------
	g.By("observing a new SigningCertificate instance with a different thumbprint")

	signerAfter, err := waitForNewSigningCertificate(ctx, pkiClient, chain.Signer.Name, signerBefore, signerRotationTimeout)
	o.Expect(err).NotTo(o.HaveOccurred(), "the signer rotation was not observable through pki.openshift.io")

	o.Expect(signerAfter.Name).NotTo(o.Equal(signerBefore.Name),
		"rotation must produce a new SigningCertificate instance, not mutate the existing one")
	o.Expect(signerAfter.Spec.Thumbprint).NotTo(o.Equal(signerBefore.Spec.Thumbprint),
		"the rotated SigningCertificate must carry a different thumbprint")
	o.Expect(ordinalFromName(signerAfter.Name)).To(o.BeNumerically(">", ordinalFromName(signerBefore.Name)),
		"the rotated SigningCertificate %q must have a higher ordinal than %q", signerAfter.Name, signerBefore.Name)

	// The definition's status must advance past the instance that was just created so
	// the next rotation does not collide on the same name. The status update can land
	// after the new instance appears, so poll for it.
	o.Eventually(func() (int64, error) {
		return signingCertificateDefinitionNextOrdinal(ctx, pkiClient, chain.Signer.Name)
	}).WithContext(ctx).WithTimeout(nextOrdinalTimeout).WithPolling(5*time.Second).
		Should(o.BeNumerically(">", ordinalFromName(signerAfter.Name)),
			"SigningCertificateDefinition %q status.nextSigningCertificateOrdinal must advance past the "+
				"ordinal of the instance it just created", chain.Signer.Name)

	e2e.Logf("  observed new SigningCertificate %q thumbprint %s (was %q / %s)",
		signerAfter.Name, signerAfter.Spec.Thumbprint, signerBefore.Name, signerBefore.Spec.Thumbprint)

	// ---- Step 5: propagation into the CABundle instance ----------------------------
	g.By("observing the new signer thumbprint propagate into the CABundle instance")

	caBundleAfter, err := waitForCABundleContainingThumbprint(
		ctx, pkiClient, chain.CABundle.Name, signerAfter.Spec.Thumbprint, caBundlePropagationTimeout)
	o.Expect(err).NotTo(o.HaveOccurred(), "the rotated signer did not propagate into CABundleDefinition %q", chain.CABundle.Name)

	o.Expect(caBundleAfter.Spec.CertificateThumbprints).To(o.ContainElement(signerAfter.Spec.Thumbprint),
		"CABundle %q must list the rotated signer thumbprint %s", caBundleAfter.Name, signerAfter.Spec.Thumbprint)
	o.Expect(caBundleAfter.Spec.Thumbprint).NotTo(o.Equal(caBundleBefore.Spec.Thumbprint),
		"the CABundle digest must change when its contents change")

	e2e.Logf("  observed CABundle %q thumbprint %s now contains the rotated signer (%d certificates)",
		caBundleAfter.Name, caBundleAfter.Spec.Thumbprint, len(caBundleAfter.Spec.CertificateThumbprints))

	// ---- Step 6: wait for the rotated trust to reach the chain's consumers ----------
	//
	// A CABundle instance says the operator published the new signer, not that the peers
	// which verify the leaf have loaded it. Rotating the leaf before they have would make
	// kube-apiserver present a certificate the aggregated apiservers reject, which is
	// exactly the disruption this chain was chosen to avoid. kube-apiserver republishes
	// its --requestheader-client-ca-file into kube-system/extension-apiserver-authentication
	// once the reload lands, so that ConfigMap is the checkpoint.
	g.By("waiting for the rotated signer to reach the aggregated apiservers' trust store")

	err = waitForRequestHeaderCATrust(ctx, kubeClient, string(signerAfter.Spec.Thumbprint), trustPropagationTimeout)
	o.Expect(err).NotTo(o.HaveOccurred(),
		"the rotated signer did not reach %s/%s, so rotating the leaf now would break the front proxy",
		extensionAPIServerAuthenticationNamespace, extensionAPIServerAuthenticationName)

	e2e.Logf("  observed rotated signer %s in %s/%s[%s]", signerAfter.Spec.Thumbprint,
		extensionAPIServerAuthenticationNamespace, extensionAPIServerAuthenticationName, requestHeaderClientCAKey)

	// ---- Step 7: trigger a leaf rotation -------------------------------------------
	g.By("triggering a rotation of the dependent leaf certificate")

	err = expireCertificateSecret(ctx, kubeClient, chain.Leaf.Spec.Secret.Namespace, chain.Leaf.Spec.Secret.Name)
	o.Expect(err).NotTo(o.HaveOccurred(), "failed to expire leaf secret %s/%s",
		chain.Leaf.Spec.Secret.Namespace, chain.Leaf.Spec.Secret.Name)
	e2e.Logf("  marked leaf secret %s/%s as expired", chain.Leaf.Spec.Secret.Namespace, chain.Leaf.Spec.Secret.Name)

	// ---- Step 8: new leaf thumbprint referencing the new signer --------------------
	g.By("observing a new LeafCertificate instance that references the rotated signer")

	leafAfter, err := waitForNewLeafCertificate(ctx, pkiClient, chain.Leaf.Name, leafBefore, leafRotationTimeout)
	o.Expect(err).NotTo(o.HaveOccurred(), "the leaf rotation was not observable through pki.openshift.io")

	o.Expect(leafAfter.Spec.Thumbprint).NotTo(o.Equal(leafBefore.Spec.Thumbprint),
		"the rotated LeafCertificate must carry a different thumbprint")
	o.Expect(leafAfter.Status.Issuer.Thumbprint).To(o.Equal(signerAfter.Spec.Thumbprint),
		"the rotated LeafCertificate %q must be issued by the rotated signer: issuer thumbprint %s should be %s",
		leafAfter.Name, leafAfter.Status.Issuer.Thumbprint, signerAfter.Spec.Thumbprint)
	o.Expect(leafAfter.Status.Issuer.Thumbprint).NotTo(o.Equal(leafBefore.Status.Issuer.Thumbprint),
		"the rotated LeafCertificate must no longer reference the pre-rotation signer thumbprint")

	// issuer.signingCertificate is optional: it is set only when the controller can
	// attribute the issuing certificate to an observed SigningCertificate instance.
	// When it is set it must point at the instance created by this rotation.
	if leafAfter.Status.Issuer.SigningCertificate.Name != "" {
		o.Expect(leafAfter.Status.Issuer.SigningCertificate.Name).To(o.Equal(signerAfter.Name),
			"LeafCertificate %q issuer.signingCertificate should reference the rotated SigningCertificate %q",
			leafAfter.Name, signerAfter.Name)
	}

	e2e.Logf("  observed new LeafCertificate %q thumbprint %s issued by %s (signingCertificate %q)",
		leafAfter.Name, leafAfter.Spec.Thumbprint, leafAfter.Status.Issuer.Thumbprint, leafAfter.Status.Issuer.SigningCertificate.Name)
	e2e.Logf("rotation observation completed successfully")
}
