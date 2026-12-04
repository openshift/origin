package node

import (
	"context"
	"fmt"
	"strings"

	g "github.com/onsi/ginkgo/v2"
	o "github.com/onsi/gomega"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/kubernetes/test/e2e/framework"
	e2epod "k8s.io/kubernetes/test/e2e/framework/pod"
	admissionapi "k8s.io/pod-security-admission/api"
	"k8s.io/utils/ptr"

	exutil "github.com/openshift/origin/test/extended/util"
	"github.com/openshift/origin/test/extended/util/image"
)

// Kerberos authentication smoke checks.
// Full Kerberos e2e (SPO profiles, custom SCC, in-cluster KDC, kinit/klist isolation)
// is validated manually. This case only checks that default RuntimeDefault posture
// still blocks keyring credential writes (add_key / keyctl add) used by KEYRING caches.
var _ = g.Describe("[sig-node] Kerberos authentication", func() {
	defer g.GinkgoRecover()

	oc := exutil.NewCLIWithPodSecurityLevel("kerberos-auth", admissionapi.LevelRestricted)

	g.BeforeEach(func(ctx context.Context) {
		SkipOnMicroShift(oc)
		EnsureNodesReady(ctx, oc)
	})

	g.It("should deny keyring credential writes under RuntimeDefault without Kerberos profiles", func(ctx context.Context) {
		f := oc.KubeFramework()
		podName := "kerberos-keyctl-deny"

		g.By("creating a pod with RuntimeDefault seccomp (no Kerberos SPO profiles)")
		// ShellImage maps to the cluster tools image, which ships python3 (used by the
		// add_key fallback). keyctl is optional; if neither tool is present the probe
		// fails with PROBE_UNAVAILABLE rather than a false security pass.
		pod := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Name:      podName,
				Namespace: f.Namespace.Name,
			},
			Spec: corev1.PodSpec{
				RestartPolicy: corev1.RestartPolicyNever,
				Containers: []corev1.Container{{
					Name:            "test",
					Image:           image.ShellImage(),
					ImagePullPolicy: corev1.PullIfNotPresent,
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

		// keyctl list can succeed under RuntimeDefault; Kerberos KEYRING:persistent needs
		// add_key / key writes. Probe that path instead of a harmless list.
		g.By("attempting to store a keyring credential and expecting denial")
		stdout, stderr, err := e2epod.Exec(f.TContext(ctx), e2epod.ExecOptions{
			Command:            []string{"sh", "-c", denyKeyringWriteScript()},
			Namespace:          f.Namespace.Name,
			PodName:            pod.Name,
			ContainerName:      "test",
			CaptureStdout:      true,
			CaptureStderr:      true,
			PreserveWhitespace: false,
		})
		framework.Logf("keyring write probe stdout=%q stderr=%q err=%v", stdout, stderr, err)

		combined := strings.ToLower(stdout + "\n" + stderr)
		o.Expect(combined).NotTo(o.ContainSubstring("probe_unavailable"), "need keyctl or python3 in the test image to probe keyring writes")
		o.Expect(combined).NotTo(o.ContainSubstring("probe_other_failure"), "keyring write failed for a non-permission reason; not a RuntimeDefault denial")
		o.Expect(combined).NotTo(o.ContainSubstring("unexpected_success"), "keyring credential write unexpectedly succeeded under RuntimeDefault")
		if err == nil && !strings.Contains(combined, "denied") {
			framework.Failf("expected keyring write denial under RuntimeDefault; stdout=%q stderr=%q", stdout, stderr)
		}
		o.Expect(combined).To(o.Or(
			o.ContainSubstring("operation not permitted"),
			o.ContainSubstring("permission denied"),
			o.ContainSubstring("not permitted"),
			o.ContainSubstring("eperm"),
			o.ContainSubstring("denied"),
		), fmt.Sprintf("expected seccomp/SELinux denial of keyring write; stdout=%q stderr=%q err=%v", stdout, stderr, err))
	})
})

// denyKeyringWriteScript probes the Kerberos-relevant keyring write path without a KDC/SPO.
// Prefers `keyctl add`; falls back to the add_key(2) syscall via python3.
// "denied" is emitted only for EPERM/EACCES (permission) and ENOSYS (Function not
// implemented). RuntimeDefault/seccomp and some container runtimes surface blocked
// keyring writes as ENOSYS rather than EPERM; resource errors stay PROBE_OTHER_FAILURE.
func denyKeyringWriteScript() string {
	return `
set -u
if command -v keyctl >/dev/null 2>&1; then
  set +e
  out=$(keyctl add user ocp-kerberos-probe testdata @s 2>&1)
  rc=$?
  set -e
  if [ "$rc" -eq 0 ]; then
    echo "UNEXPECTED_SUCCESS keyctl add: $out"
    exit 0
  fi
  case "$out" in
    *[Oo]peration\ not\ permitted*|*[Pp]ermission\ denied*|*[Ff]unction\ not\ implemented*)
      echo "denied keyctl add: $out"
      exit 1
      ;;
    *)
      echo "PROBE_OTHER_FAILURE keyctl add: $out"
      exit 3
      ;;
  esac
fi
if command -v python3 >/dev/null 2>&1; then
  exec python3 - <<'PY'
import ctypes, os, sys
# add_key(2) — used by KEYRING credential caches
NR = {"x86_64": 248, "aarch64": 217, "arm64": 217, "s390x": 278, "ppc64le": 269}.get(os.uname().machine)
if NR is None:
    print("PROBE_UNAVAILABLE: unsupported arch for add_key syscall probe", file=sys.stderr)
    sys.exit(2)
libc = ctypes.CDLL(None, use_errno=True)
libc.syscall.restype = ctypes.c_long
typ = b"user"
desc = b"ocp-kerberos-probe"
payload = b"testdata"
# keyring id -3 == KEY_SPEC_SESSION_KEYRING
ret = libc.syscall(
    ctypes.c_long(NR),
    ctypes.c_char_p(typ),
    ctypes.c_char_p(desc),
    ctypes.c_char_p(payload),
    ctypes.c_size_t(len(payload)),
    ctypes.c_int(-3),
)
err = ctypes.get_errno()
if ret >= 0:
    print(f"UNEXPECTED_SUCCESS add_key ret={ret}")
    sys.exit(0)
# EPERM/EACCES = permission denial; ENOSYS = blocked/unavailable keyring write
# (common under RuntimeDefault / container runtimes). Do not accept EDQUOT/ENOMEM/etc.
EPERM, EACCES, ENOSYS = 1, 13, 38
if err in (EPERM, EACCES, ENOSYS):
    print(f"denied add_key errno={err}")
    sys.exit(1)
print(f"PROBE_OTHER_FAILURE add_key errno={err}")
sys.exit(3)
PY
fi
echo "PROBE_UNAVAILABLE: neither keyctl nor python3 available" >&2
exit 2
`
}
