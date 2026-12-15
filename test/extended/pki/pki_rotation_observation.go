package pki

import (
	"context"
	"time"

	g "github.com/onsi/ginkgo/v2"
	o "github.com/onsi/gomega"

	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
	e2e "k8s.io/kubernetes/test/e2e/framework"

	exutil "github.com/openshift/origin/test/extended/util"
)

const (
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
)

// rotationTarget is the single signer -> CA bundle -> leaf chain this test rotates. It is
// identified by its backing Secrets and ConfigMap because Definition names are a producer
// convention. A later whole-cluster rotation test would replace this with every Definition.
//
// Rotating this chain does not roll out a new kube-apiserver revision: kubelet-client is
// hot-reloaded and the CA bundle is consumed by kubelets.
var rotationTarget = rotationTargetRefs{
	SignerSecret:      objectRef{Namespace: kubeAPIServerOperatorNamespace, Name: "kube-apiserver-to-kubelet-signer"},
	CABundleConfigMap: objectRef{Namespace: kubeAPIServerOperatorNamespace, Name: "kube-apiserver-to-kubelet-client-ca"},
	LeafSecret:        objectRef{Namespace: kubeAPIServerNamespace, Name: "kubelet-client"},
}

var _ = g.Describe("[sig-kube-apiserver][OCPFeatureGate:ClusterWideCertRotation][Serial][Disruptive][Suite:openshift/pkiconfig] PKI rotation observation", func() {
	oc := exutil.NewCLIWithoutNamespace("pki-rotation-observation")

	g.It("should observe a signer rotation, its propagation into the CA bundle, and a dependent leaf rotation [apigroup:pki.openshift.io][Skipped:MicroShift]", func(ctx context.Context) {
		testRotationIsObservable(ctx, oc.AdminKubeClient(), oc.AdminDynamicClient())
	})
})

// testRotationIsObservable drives the rotation-observation scenario end to end:
//
//  1. resolve the *Definition resources for the rotationTarget chain
//  2. record the current state from the instances of those definitions
//  3. trigger a signer rotation
//  4. observe a new SigningCertificate instance with a different thumbprint
//  5. observe that thumbprint propagate into the CABundle instance
//  6. trigger a leaf rotation
//  7. observe a new LeafCertificate instance whose thumbprint changed and whose issuer
//     references the new signer thumbprint
func testRotationIsObservable(ctx context.Context, kubeClient kubernetes.Interface, dynamicClient dynamic.Interface) {
	// ---- Step 1: resolve the Definition resources for the target chain -------------
	g.By("resolving the Definition resources for the signer -> CA bundle -> leaf chain")

	chain, err := resolveRotationChain(ctx, dynamicClient, rotationTarget)
	o.Expect(err).NotTo(o.HaveOccurred(), "the rotation chain cannot be observed end to end")
	logChain(chain)

	// ---- Step 2: get current state from the instances of those definitions ---------
	g.By("recording the current state of the instances")

	signerBefore, found, err := currentSigningCertificate(ctx, dynamicClient, chain.Signer.Name)
	o.Expect(err).NotTo(o.HaveOccurred(), "error reading current SigningCertificate for %q", chain.Signer.Name)
	o.Expect(found).To(o.BeTrue(), "SigningCertificateDefinition %q has no SigningCertificate instance", chain.Signer.Name)
	o.Expect(signerBefore.Thumbprint).NotTo(o.BeEmpty(),
		"SigningCertificate %q has no thumbprint, so a rotation cannot be distinguished", signerBefore.Name)

	caBundleBefore, found, err := currentCABundle(ctx, dynamicClient, chain.CABundle.Name)
	o.Expect(err).NotTo(o.HaveOccurred(), "error reading current CABundle for %q", chain.CABundle.Name)
	o.Expect(found).To(o.BeTrue(), "CABundleDefinition %q has no CABundle instance", chain.CABundle.Name)
	o.Expect(caBundleBefore.CertificateThumbprints).To(o.ContainElement(signerBefore.Thumbprint),
		"CABundle %q should already contain the current signer thumbprint %s before rotation",
		caBundleBefore.Name, signerBefore.Thumbprint)

	leafBefore, found, err := currentLeafCertificate(ctx, dynamicClient, chain.Leaf.Name)
	o.Expect(err).NotTo(o.HaveOccurred(), "error reading current LeafCertificate for %q", chain.Leaf.Name)
	o.Expect(found).To(o.BeTrue(), "LeafCertificateDefinition %q has no LeafCertificate instance", chain.Leaf.Name)
	o.Expect(leafBefore.Thumbprint).NotTo(o.BeEmpty(),
		"LeafCertificate %q has no thumbprint, so a rotation cannot be distinguished", leafBefore.Name)

	e2e.Logf("  before rotation:")
	e2e.Logf("    SigningCertificate %q thumbprint %s", signerBefore.Name, signerBefore.Thumbprint)
	e2e.Logf("    CABundle           %q thumbprint %s (%d certificates)",
		caBundleBefore.Name, caBundleBefore.Thumbprint, len(caBundleBefore.CertificateThumbprints))
	e2e.Logf("    LeafCertificate    %q thumbprint %s issued by %s",
		leafBefore.Name, leafBefore.Thumbprint, leafBefore.IssuerThumbprint)

	// ---- Step 3: trigger a signer rotation -----------------------------------------
	g.By("triggering a rotation of the signing certificate")

	err = expireCertificateSecret(ctx, kubeClient, chain.Signer.SecretNamespace, chain.Signer.SecretName)
	o.Expect(err).NotTo(o.HaveOccurred(), "failed to expire signer secret %s/%s",
		chain.Signer.SecretNamespace, chain.Signer.SecretName)
	e2e.Logf("  marked signer secret %s/%s as expired", chain.Signer.SecretNamespace, chain.Signer.SecretName)

	// ---- Step 4: a new instance with a different thumbprint ------------------------
	g.By("observing a new SigningCertificate instance with a different thumbprint")

	signerAfter, err := waitForNewSigningCertificate(ctx, dynamicClient, chain.Signer.Name, signerBefore, signerRotationTimeout)
	o.Expect(err).NotTo(o.HaveOccurred(), "the signer rotation was not observable through pki.openshift.io")

	o.Expect(signerAfter.Name).NotTo(o.Equal(signerBefore.Name),
		"rotation must produce a new SigningCertificate instance, not mutate the existing one")
	o.Expect(signerAfter.Thumbprint).NotTo(o.Equal(signerBefore.Thumbprint),
		"the rotated SigningCertificate must carry a different thumbprint")
	o.Expect(signerAfter.Ordinal).To(o.BeNumerically(">", signerBefore.Ordinal),
		"the rotated SigningCertificate %q must have a higher ordinal than %q", signerAfter.Name, signerBefore.Name)

	// The definition's status must advance past the instance that was just created so
	// the next rotation does not collide on the same name. The status update can land
	// after the new instance appears, so poll for it.
	o.Eventually(func() (int64, error) {
		return signingCertificateDefinitionNextOrdinal(ctx, dynamicClient, chain.Signer.Name)
	}).WithContext(ctx).WithTimeout(nextOrdinalTimeout).WithPolling(5*time.Second).
		Should(o.BeNumerically(">", signerAfter.Ordinal),
			"SigningCertificateDefinition %q status.nextSigningCertificateOrdinal must advance past the "+
				"ordinal of the instance it just created", chain.Signer.Name)

	e2e.Logf("  observed new SigningCertificate %q thumbprint %s (was %q / %s)",
		signerAfter.Name, signerAfter.Thumbprint, signerBefore.Name, signerBefore.Thumbprint)

	// ---- Step 5: propagation into the CABundle instance ----------------------------
	g.By("observing the new signer thumbprint propagate into the CABundle instance")

	caBundleAfter, err := waitForCABundleContainingThumbprint(
		ctx, dynamicClient, chain.CABundle.Name, signerAfter.Thumbprint, caBundlePropagationTimeout)
	o.Expect(err).NotTo(o.HaveOccurred(), "the rotated signer did not propagate into CABundleDefinition %q", chain.CABundle.Name)

	o.Expect(caBundleAfter.CertificateThumbprints).To(o.ContainElement(signerAfter.Thumbprint),
		"CABundle %q must list the rotated signer thumbprint %s", caBundleAfter.Name, signerAfter.Thumbprint)
	o.Expect(caBundleAfter.Thumbprint).NotTo(o.Equal(caBundleBefore.Thumbprint),
		"the CABundle digest must change when its contents change")

	e2e.Logf("  observed CABundle %q thumbprint %s now contains the rotated signer (%d certificates)",
		caBundleAfter.Name, caBundleAfter.Thumbprint, len(caBundleAfter.CertificateThumbprints))

	// ---- Step 6: trigger a leaf rotation -------------------------------------------
	g.By("triggering a rotation of the dependent leaf certificate")

	err = expireCertificateSecret(ctx, kubeClient, chain.Leaf.SecretNamespace, chain.Leaf.SecretName)
	o.Expect(err).NotTo(o.HaveOccurred(), "failed to expire leaf secret %s/%s",
		chain.Leaf.SecretNamespace, chain.Leaf.SecretName)
	e2e.Logf("  marked leaf secret %s/%s as expired", chain.Leaf.SecretNamespace, chain.Leaf.SecretName)

	// ---- Step 7: new leaf thumbprint referencing the new signer --------------------
	g.By("observing a new LeafCertificate instance that references the rotated signer")

	leafAfter, err := waitForNewLeafCertificate(ctx, dynamicClient, chain.Leaf.Name, leafBefore, leafRotationTimeout)
	o.Expect(err).NotTo(o.HaveOccurred(), "the leaf rotation was not observable through pki.openshift.io")

	o.Expect(leafAfter.Thumbprint).NotTo(o.Equal(leafBefore.Thumbprint),
		"the rotated LeafCertificate must carry a different thumbprint")
	o.Expect(leafAfter.IssuerThumbprint).To(o.Equal(signerAfter.Thumbprint),
		"the rotated LeafCertificate %q must be issued by the rotated signer: issuer thumbprint %s should be %s",
		leafAfter.Name, leafAfter.IssuerThumbprint, signerAfter.Thumbprint)
	o.Expect(leafAfter.IssuerThumbprint).NotTo(o.Equal(leafBefore.IssuerThumbprint),
		"the rotated LeafCertificate must no longer reference the pre-rotation signer thumbprint")

	// issuer.signingCertificate is optional: it is set only when the controller can
	// attribute the issuing certificate to an observed SigningCertificate instance.
	// When it is set it must point at the instance created by this rotation.
	if leafAfter.IssuerSigningCertificateName != "" {
		o.Expect(leafAfter.IssuerSigningCertificateName).To(o.Equal(signerAfter.Name),
			"LeafCertificate %q issuer.signingCertificate should reference the rotated SigningCertificate %q",
			leafAfter.Name, signerAfter.Name)
	}

	e2e.Logf("  observed new LeafCertificate %q thumbprint %s issued by %s (signingCertificate %q)",
		leafAfter.Name, leafAfter.Thumbprint, leafAfter.IssuerThumbprint, leafAfter.IssuerSigningCertificateName)
	e2e.Logf("rotation observation completed successfully")
}
