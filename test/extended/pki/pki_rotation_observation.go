package pki

import (
	"context"
	"time"

	g "github.com/onsi/ginkgo/v2"
	o "github.com/onsi/gomega"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
	e2e "k8s.io/kubernetes/test/e2e/framework"

	exutil "github.com/openshift/origin/test/extended/util"
)

const (
	// signerRotationTimeout bounds how long the signer half of the chain may take.
	// Deleting a signer secret makes library-go regenerate it, and the observation
	// controller must then publish a new SigningCertificate.
	signerRotationTimeout = 10 * time.Minute

	// caBundlePropagationTimeout bounds propagation of a new signer thumbprint into
	// the CABundle that coalesces it.
	caBundlePropagationTimeout = 10 * time.Minute

	// leafRotationTimeout bounds the leaf half of the chain.
	leafRotationTimeout = 10 * time.Minute
)

var _ = g.Describe("[sig-kube-apiserver][OCPFeatureGate:ClusterWideCertRotation][Serial][Disruptive][Suite:openshift/pkiconfig] PKI rotation observation", g.Ordered, func() {
	oc := exutil.NewCLIWithoutNamespace("pki-rotation-observation")

	var (
		kubeClient    kubernetes.Interface
		dynamicClient dynamic.Interface
	)

	g.BeforeAll(func(ctx context.Context) {
		kubeClient = oc.AdminKubeClient()
		dynamicClient = oc.AdminDynamicClient()

		available, err := pkiObservationAPIAvailable(kubeClient.Discovery())
		o.Expect(err).NotTo(o.HaveOccurred(), "error discovering %s", pkiGroupVersion)
		if !available {
			g.Skip("the pki.openshift.io/v1 observation APIs are not served by this cluster; " +
				"they require the ClusterWideCertRotation feature gate (TechPreviewNoUpgrade or DevPreviewNoUpgrade)")
		}
	})

	g.It("should observe a signer rotation, its propagation into the CA bundle, and a dependent leaf rotation [apigroup:pki.openshift.io][Skipped:MicroShift]", func(ctx context.Context) {
		testRotationIsObservable(ctx, kubeClient, dynamicClient)
	})
})

// testRotationIsObservable drives the rotation-observation scenario end to end:
//
//  1. pick a set of *Definition resources forming a signer -> CA bundle -> leaf chain
//  2. record the current state from the instances of those definitions
//  3. trigger a signer rotation
//  4. observe a new SigningCertificate instance with a different thumbprint
//  5. observe that thumbprint propagate into the CABundle instance
//  6. trigger a leaf rotation
//  7. observe a new LeafCertificate instance whose thumbprint changed and whose issuer
//     references the new signer thumbprint
func testRotationIsObservable(ctx context.Context, kubeClient kubernetes.Interface, dynamicClient dynamic.Interface) {
	// ---- Step 1: pick a set of *Definition resources -------------------------------
	g.By("selecting a signer -> CA bundle -> leaf chain from the Definition resources")

	signerDefinitions, err := listSigningCertificateDefinitions(ctx, dynamicClient)
	o.Expect(err).NotTo(o.HaveOccurred(), "error listing SigningCertificateDefinitions")

	caBundleDefinitions, err := listCABundleDefinitions(ctx, dynamicClient)
	o.Expect(err).NotTo(o.HaveOccurred(), "error listing CABundleDefinitions")

	leafDefinitions, err := listLeafCertificateDefinitions(ctx, dynamicClient)
	o.Expect(err).NotTo(o.HaveOccurred(), "error listing LeafCertificateDefinitions")

	e2e.Logf("discovered %d SigningCertificateDefinitions, %d CABundleDefinitions, %d LeafCertificateDefinitions",
		len(signerDefinitions), len(caBundleDefinitions), len(leafDefinitions))

	if len(signerDefinitions) == 0 {
		g.Skip("no SigningCertificateDefinitions exist in this cluster: the pki.openshift.io CRDs are " +
			"served but no controller is populating them yet, so there is no rotation state to observe")
	}

	chains := selectRotationChains(signerDefinitions, caBundleDefinitions, leafDefinitions)
	o.Expect(chains).NotTo(o.BeEmpty(),
		"no SigningCertificateDefinition is both coalesced into a CABundleDefinition and named as the issuer "+
			"of a LeafCertificateDefinition, so no rotation chain can be observed end to end")

	chain := chains[0]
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

	signerSecret, err := kubeClient.CoreV1().Secrets(chain.Signer.SecretNamespace).
		Get(ctx, chain.Signer.SecretName, metav1.GetOptions{})
	o.Expect(err).NotTo(o.HaveOccurred(), "signer secret %s/%s must exist before rotation",
		chain.Signer.SecretNamespace, chain.Signer.SecretName)

	err = deleteCertificateSecret(ctx, kubeClient, chain.Signer.SecretNamespace, chain.Signer.SecretName)
	o.Expect(err).NotTo(o.HaveOccurred(), "failed to delete signer secret %s/%s",
		chain.Signer.SecretNamespace, chain.Signer.SecretName)
	e2e.Logf("  deleted signer secret %s/%s (uid %s)",
		chain.Signer.SecretNamespace, chain.Signer.SecretName, signerSecret.UID)

	regenCtx, cancel := context.WithTimeout(ctx, signerRotationTimeout)
	err = waitForSecretRegeneration(regenCtx, kubeClient,
		chain.Signer.SecretNamespace, chain.Signer.SecretName, "tls.crt", string(signerSecret.UID))
	cancel()
	o.Expect(err).NotTo(o.HaveOccurred(), "signer secret %s/%s was not regenerated",
		chain.Signer.SecretNamespace, chain.Signer.SecretName)
	e2e.Logf("  signer secret regenerated")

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
	// the next rotation does not collide on the same name.
	signerDefinitionsAfter, err := listSigningCertificateDefinitions(ctx, dynamicClient)
	o.Expect(err).NotTo(o.HaveOccurred(), "error re-listing SigningCertificateDefinitions")
	for _, definition := range signerDefinitionsAfter {
		if definition.Name != chain.Signer.Name {
			continue
		}
		o.Expect(definition.NextOrdinal).To(o.BeNumerically(">", signerAfter.Ordinal),
			"SigningCertificateDefinition %q status.nextSigningCertificateOrdinal must advance past the "+
				"ordinal of the instance it just created", definition.Name)
	}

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

	leafSecret, err := kubeClient.CoreV1().Secrets(chain.Leaf.SecretNamespace).
		Get(ctx, chain.Leaf.SecretName, metav1.GetOptions{})
	o.Expect(err).NotTo(o.HaveOccurred(), "leaf secret %s/%s must exist before rotation",
		chain.Leaf.SecretNamespace, chain.Leaf.SecretName)

	err = deleteCertificateSecret(ctx, kubeClient, chain.Leaf.SecretNamespace, chain.Leaf.SecretName)
	o.Expect(err).NotTo(o.HaveOccurred(), "failed to delete leaf secret %s/%s",
		chain.Leaf.SecretNamespace, chain.Leaf.SecretName)
	e2e.Logf("  deleted leaf secret %s/%s (uid %s)",
		chain.Leaf.SecretNamespace, chain.Leaf.SecretName, leafSecret.UID)

	regenCtx, cancel = context.WithTimeout(ctx, leafRotationTimeout)
	err = waitForSecretRegeneration(regenCtx, kubeClient,
		chain.Leaf.SecretNamespace, chain.Leaf.SecretName, "tls.crt", string(leafSecret.UID))
	cancel()
	o.Expect(err).NotTo(o.HaveOccurred(), "leaf secret %s/%s was not regenerated",
		chain.Leaf.SecretNamespace, chain.Leaf.SecretName)
	e2e.Logf("  leaf secret regenerated")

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
