package node

import (
	"context"
	"fmt"

	g "github.com/onsi/ginkgo/v2"
	o "github.com/onsi/gomega"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/kubernetes/test/e2e/framework"
	e2epod "k8s.io/kubernetes/test/e2e/framework/pod"
	admissionapi "k8s.io/pod-security-admission/api"
	"k8s.io/utils/ptr"

	configv1 "github.com/openshift/api/config/v1"
	exutil "github.com/openshift/origin/test/extended/util"
)

// Kerberos authentication smoke check (OCPNODE-4785).
//
// Dummy kinit with a throwaway keytab and unreachable KDC (127.0.0.1:88) —
// no SPO/KDC/keytab infra. Uses KEYRING:persistent:%{uid} (not session; see
// testplan). FILE: control must reach the KDC stage; persistent probe must
// fail at "while getting default ccache" under RuntimeDefault. Full SPO e2e
// and hostUsers:false isolation stay manual (OCPNODE-4776).
var _ = g.Describe("[Skipped:Disconnected][sig-node][Suite:openshift/conformance/parallel] Kerberos authentication", func() {
	defer g.GinkgoRecover()

	// Baseline for the docker-strategy image build; the test pod stays restricted.
	oc := exutil.NewCLIWithPodSecurityLevel("kerberos-auth", admissionapi.LevelBaseline)

	g.BeforeEach(func(ctx context.Context) {
		SkipOnMicroShift(oc)
		// Docker-strategy build pushes to the internal registry.
		exutil.SkipIfMissingCapabilities(oc, configv1.ClusterVersionCapabilityImageRegistry)
		EnsureNodesReady(ctx, oc)
	})

	g.It("should deny a dummy Kerberos login at the kernel keyring under RuntimeDefault without Kerberos profiles", func(ctx context.Context) {
		f := oc.KubeFramework()
		name := "kerberos-client"

		g.By("building a Kerberos client image with kinit (no KDC is set up)")
		fixture := exutil.FixturePath("testdata", "node", "kerberos")
		err := oc.Run("new-build").Args("--binary", "--strategy=docker", "--name="+name).Execute()
		o.Expect(err).NotTo(o.HaveOccurred())
		br, err := exutil.StartBuildAndWait(oc, name, "--from-dir="+fixture)
		o.Expect(err).NotTo(o.HaveOccurred())
		br.AssertSuccess()
		kerberosImage := fmt.Sprintf("image-registry.openshift-image-registry.svc:5000/%s/%s", f.Namespace.Name, name)

		g.By("creating a restricted pod with RuntimeDefault seccomp (no Kerberos SPO profiles)")
		pod := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "kerberos-kinit-deny",
				Namespace: f.Namespace.Name,
			},
			Spec: corev1.PodSpec{
				RestartPolicy: corev1.RestartPolicyNever,
				Containers: []corev1.Container{{
					Name:            "test",
					Image:           kerberosImage,
					ImagePullPolicy: corev1.PullAlways,
					Command:         []string{"sleep", "infinity"},
					SecurityContext: &corev1.SecurityContext{
						AllowPrivilegeEscalation: ptr.To(false),
						Capabilities: &corev1.Capabilities{
							Drop: []corev1.Capability{"ALL"},
						},
						RunAsNonRoot: ptr.To(true),
						SeccompProfile: &corev1.SeccompProfile{
							Type: corev1.SeccompProfileTypeRuntimeDefault,
						},
					},
				}},
			},
		}
		pod = CreatePodAndWaitForRunning(ctx, oc, pod)

		g.By("running the control dummy kinit with a FILE credential cache (must reach the KDC stage)")
		stdout, stderr, err := execDummyKinit(ctx, f, pod, "control")
		framework.Logf("control dummy kinit stdout=%q stderr=%q err=%v", stdout, stderr, err)
		control := stdout + "\n" + stderr
		o.Expect(err).To(o.HaveOccurred(), "control dummy kinit unexpectedly succeeded; the KDC is unreachable by design")
		// krb5 wording: "Cannot contact any KDC" (older) or "Cannot find KDC" (newer).
		o.Expect(control).To(o.Or(
			o.ContainSubstring("Cannot contact any KDC"),
			o.ContainSubstring("Cannot find KDC"),
		), fmt.Sprintf("control FILE: ccache must reach the KDC stage; stdout=%q stderr=%q", stdout, stderr))
		o.Expect(control).NotTo(o.ContainSubstring("while getting default ccache"),
			fmt.Sprintf("control must not fail at ccache setup; stdout=%q stderr=%q", stdout, stderr))

		g.By("running the dummy kinit with the KEYRING:persistent credential cache (must be denied at the keyring step)")
		stdout, stderr, err = execDummyKinit(ctx, f, pod, "probe")
		framework.Logf("probe dummy kinit stdout=%q stderr=%q err=%v", stdout, stderr, err)
		probe := stdout + "\n" + stderr
		o.Expect(err).To(o.HaveOccurred(), "KEYRING:persistent kinit unexpectedly succeeded under RuntimeDefault")
		o.Expect(probe).NotTo(o.Or(
			o.ContainSubstring("Cannot contact any KDC"),
			o.ContainSubstring("Cannot find KDC"),
		), fmt.Sprintf("keyring writes permitted under RuntimeDefault (reached KDC stage); stdout=%q stderr=%q", stdout, stderr))
		o.Expect(probe).To(o.ContainSubstring("while getting default ccache"),
			fmt.Sprintf("probe must fail at KEYRING:persistent ccache setup; stdout=%q stderr=%q", stdout, stderr))
		// errno is layer-dependent (EPERM/EACCES/ENOSYS).
		o.Expect(probe).To(o.Or(
			o.ContainSubstring("Operation not permitted"),
			o.ContainSubstring("Permission denied"),
			o.ContainSubstring("Function not implemented"),
		), fmt.Sprintf("expected keyring denial; stdout=%q stderr=%q", stdout, stderr))
	})
})

func execDummyKinit(ctx context.Context, f *framework.Framework, pod *corev1.Pod, mode string) (string, string, error) {
	stdout, stderr, err := e2epod.Exec(f.TContext(ctx), e2epod.ExecOptions{
		Command:            []string{"bash", "-c", dummyKinitScript(), "--", mode},
		Namespace:          pod.Namespace,
		PodName:            pod.Name,
		ContainerName:      "test",
		CaptureStdout:      true,
		CaptureStderr:      true,
		PreserveWhitespace: false,
	})
	return stdout, stderr, err
}

// dummyKinitScript runs kinit -k with a local keytab and unreachable KDC.
// mode=control uses FILE: ccache; mode=probe uses KEYRING:persistent from krb5.conf.
func dummyKinitScript() string {
	return `
set -eu
mode="${1:-probe}"

cat >/tmp/krb5.conf <<'EOF'
[libdefaults]
  default_realm = EXAMPLE.COM
  dns_lookup_realm = false
  dns_lookup_kdc = false
  default_ccache_name = KEYRING:persistent:%{uid}

[realms]
  EXAMPLE.COM = {
    kdc = 127.0.0.1:88
  }
EOF

printf 'addent -password -p testuser@EXAMPLE.COM -k 1 -e aes256-cts-hmac-sha1-96\nsomepassword\nwkt /tmp/dummy.keytab\nquit\n' | ktutil >/dev/null

export KRB5_CONFIG=/tmp/krb5.conf

if [ "${mode}" = "control" ]; then
  KRB5CCNAME=FILE:/tmp/krb5cc_control kinit -k -t /tmp/dummy.keytab testuser@EXAMPLE.COM
else
  kinit -k -t /tmp/dummy.keytab testuser@EXAMPLE.COM
fi
`
}
