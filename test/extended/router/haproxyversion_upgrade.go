package router

import (
	"context"
	"fmt"
	"os"
	"slices"
	"strings"
	"time"

	g "github.com/onsi/ginkgo/v2"
	o "github.com/onsi/gomega"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/version"
	"k8s.io/client-go/kubernetes"
	"k8s.io/kubernetes/test/e2e/framework"
	"k8s.io/kubernetes/test/e2e/upgrades"

	configv1 "github.com/openshift/api/config/v1"
	operatorv1 "github.com/openshift/api/operator/v1"
	operatorv1client "github.com/openshift/client-go/operator/clientset/versioned"
	exutil "github.com/openshift/origin/test/extended/util"
)

// HAProxyVersionUpgradeTest verifies that HAProxy version selection behaves
// as expected during upgrades.
// Mode is a test parameter that should define how the HAProxy version
// should be configured before the upgrade.
type HAProxyVersionUpgradeTest struct {
	Mode HAProxyUpgradeMode

	// internal state
	oc             *exutil.CLI
	operatorClient operatorv1client.Interface
	controllers    *ingressControllers
	versionConfig  haproxyVersionConfig
	pinnedVersion  operatorv1.HAProxyVersion
	precheckErr    error
	ic             types.NamespacedName
}

// HAProxyUpgradeMode is the mode of the HAProxy upgrade.
type HAProxyUpgradeMode string

const (
	// HAProxyUpgradeModeUnset defines the HAProxy version as unpinned before the upgrade.
	HAProxyUpgradeModeUnset HAProxyUpgradeMode = "unset"
	// HAProxyUpgradeModeDefault defines the HAProxy version with the default version before the upgrade.
	HAProxyUpgradeModeDefault HAProxyUpgradeMode = "default"
	// HAProxyUpgradeModeNonDefault defines the HAProxy version with a non default but supported version before the upgrade.
	HAProxyUpgradeModeNonDefault HAProxyUpgradeMode = "non-default"
)

func (h *HAProxyVersionUpgradeTest) Name() string {
	return "haproxy-version-upgrade-" + string(h.Mode)
}

func (h *HAProxyVersionUpgradeTest) DisplayName() string {
	return fmt.Sprintf("[sig-network-edge][Feature:Router][apigroup:route.openshift.io] Verify HAProxy %s version state during upgrade", h.Mode)
}

// Skip returns true when the test cannot safely run: the API lacks the haproxyVersion field, the upgrade
// is a multi-hop chain with a pinned version, or (for NonDefault) no safe non-default version is available.
func (h *HAProxyVersionUpgradeTest) Skip(upgctx upgrades.UpgradeContext) bool {
	framework.Logf("Upgrade config: %+v", upgctx)

	if h.Mode != HAProxyUpgradeModeUnset && len(upgctx.Versions) > 2 {
		// We could have a deprecation and dropping version in the middle of a
		// multi-hop upgrade, so we cannot safely run the test having HAProxy pinned.
		framework.Logf("skipping: cannot test a multi-hop upgrade with HAProxy pinned. mode=%q, versions=%d", h.Mode, len(upgctx.Versions))
		return true
	}

	// A 5-minute timeout avoids some of the calls hanging forever,
	// which would impact all the other tests running in the same suite.
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()

	oc := exutil.NewCLIForMonitorTest(h.Name() + "-skip").AsAdmin()

	var versionSetMinorChange bool
	if h.Mode != HAProxyUpgradeModeUnset {
		// A pinned version could be deprecated and then dropped by a release we never
		// stop at, either in a multi-hop chain or in a forced skip-level jump
		// (e.g. 4.22 -> 5.1), so only single minor steps are safe.
		//
		// Checking for Force instead would not work: the upgrade suite always forces,
		// because CI payloads are neither signed nor part of the update graph, so the
		// release distance is what tells a safe upgrade apart. CI also passes the target
		// as a pull-spec, hence the need to read its version from the release image.
		hops, err := resolveUpgradeVersions(ctx, oc, upgctx)
		if err != nil {
			h.precheckErr = fmt.Errorf("error resolving upgrade versions: %w", err)
			return false
		}
		if len(hops) > 2 {
			framework.Logf("skipping: cannot test a multi-hop upgrade with HAProxy pinned. mode=%q, versions=%v", h.Mode, hops)
			return true
		}
		if len(hops) == 2 && !isSingleMinorStep(hops[0], hops[1]) {
			framework.Logf("skipping: cannot test a skip-level upgrade with HAProxy pinned. mode=%q, from=%s, to=%s", h.Mode, hops[0], hops[1])
			return true
		}
		versionSetMinorChange = len(hops) == 2 && (hops[0].Major() != hops[1].Major() || hops[0].Minor() != hops[1].Minor())
	}
	hasField, err := apiHasHAProxyVersionField(ctx, oc)
	if err != nil {
		h.precheckErr = fmt.Errorf("error checking for HAProxy version API: %w", err)
		return false
	}
	if !hasField {
		framework.Logf("skipping: IngressController API is missing the haproxyVersion field")
		return true
	}

	versions, err := getHAProxyVersionConfig(ctx, oc)
	if err != nil {
		h.precheckErr = fmt.Errorf("error getting HAProxy version config: %w", err)
		return false
	}
	framework.Logf("HAProxy version config: %+v", versions)

	if h.Mode == HAProxyUpgradeModeNonDefault && len(versions.getNonDefaultVersions()) == 0 {
		framework.Logf("skipping: cannot use non default: there are no non default versions")
		return true
	}

	if h.Mode == HAProxyUpgradeModeNonDefault && versionSetMinorChange && len(versions.getNonDefaultUpgradeableVersions()) == 0 {
		// A deprecated version can be dropped by the next minor release. The ingress
		// operator would block that upgrade with Upgradeable=False, but the suite forces
		// it through. A z-stream upgrade keeps deprecated versions, so it is still tested.
		framework.Logf("skipping: cannot use non default: the only available non default version is deprecated and the upgrade changes the minor version")
		return true
	}

	h.versionConfig = versions
	h.precheckErr = nil
	return false
}

// Setup configures all the test attributes and creates an IngressController
// resource that should be verified after the upgrade.
func (h *HAProxyVersionUpgradeTest) Setup(ctx context.Context, f *framework.Framework) {
	o.Expect(h.precheckErr).NotTo(o.HaveOccurred(), "Skip() precheck failed: could not determine if HAProxy version upgrade test should run")

	g.By("Setting up HAProxy version test")

	h.oc = exutil.NewCLIWithFramework(f).AsAdmin()
	h.operatorClient = h.oc.AdminOperatorClient()
	h.controllers = &ingressControllers{}

	var haproxyVersion operatorv1.HAProxyVersion
	// Default and NonDefault cases should have their versions inverted in case
	// the default version is overridden, see getHAProxyVersionConfig().
	switch h.Mode {
	case HAProxyUpgradeModeUnset:
		haproxyVersion = ""
	case HAProxyUpgradeModeDefault:
		haproxyVersion = h.versionConfig.defaultVersion
	case HAProxyUpgradeModeNonDefault:
		// Skip() guarantees a non-deprecated version on minor upgrades;
		// z-stream upgrades can fall back to a deprecated one.
		if upgradeable := h.versionConfig.getNonDefaultUpgradeableVersions(); len(upgradeable) > 0 {
			haproxyVersion = upgradeable[0]
		} else {
			haproxyVersion = h.versionConfig.getNonDefaultVersions()[0]
		}
	default:
		framework.Failf("unsupported test mode: %q", h.Mode)
	}

	g.By("Creating the IngressController resource")

	ic, err := h.controllers.createIngressController(ctx, h.oc, func(controller *operatorv1.IngressController) {
		controller.Spec.HAProxyVersion = haproxyVersion
	})
	o.Expect(err).NotTo(o.HaveOccurred(), "error creating IngressController resource")
	h.ic = types.NamespacedName{
		Namespace: ic.Namespace,
		Name:      ic.Name,
	}
	h.pinnedVersion = haproxyVersion

	framework.Logf("Created IngressController %s with spec.haproxyVersion=%q", h.ic.String(), haproxyVersion)

	g.By("Checking HAProxy version for Ingress " + h.ic.String())

	waitingVersion := haproxyVersion
	if waitingVersion == "" {
		waitingVersion = h.versionConfig.defaultVersion
	}
	err = waitForHAProxyVersion(ctx, h.oc, ic.Name, waitingVersion)
	o.Expect(err).NotTo(o.HaveOccurred(), "error getting HAProxy version from runtime API")
}

// Test verifies that the expected HAProxy version is found after the upgrade.
// Current version is read from the IngressController status and from the
// HAProxy's runtime API.
func (h *HAProxyVersionUpgradeTest) Test(ctx context.Context, f *framework.Framework, done <-chan struct{}, upgrade upgrades.UpgradeType) {
	defer g.GinkgoRecover()

	g.By("Waiting for upgrade to complete")
	<-done

	err := waitForIngressControllerReady(ctx, h.oc, h.ic)
	o.Expect(err).NotTo(o.HaveOccurred(), fmt.Sprintf("error waiting for IngressController %s to be ready", h.ic.String()))

	g.By("Validating HAProxy version after upgrade")

	versions, err := getHAProxyVersionConfig(ctx, h.oc)
	o.Expect(err).NotTo(o.HaveOccurred(), "error getting HAProxy version config")
	framework.Logf("HAProxy version config: %+v", versions)

	var expectedVersion operatorv1.HAProxyVersion
	switch h.Mode {
	case HAProxyUpgradeModeUnset:
		expectedVersion = versions.defaultVersion
	case HAProxyUpgradeModeDefault, HAProxyUpgradeModeNonDefault:
		expectedVersion = h.pinnedVersion
	default:
		framework.Failf("unsupported test mode: %q", h.Mode)
	}

	framework.Logf("Post-upgrade HAProxy version check: expected=%s", expectedVersion)

	const rollingOutTimeout = 15 * time.Minute
	err = waitForEffectiveHAProxyVersion(ctx, h.operatorClient, h.ic, expectedVersion, rollingOutTimeout)
	o.Expect(err).NotTo(o.HaveOccurred(), "error waiting for EffectiveHAProxyVersion")

	g.By("Validating HAProxy version from runtime API")

	err = waitForHAProxyVersion(ctx, h.oc, h.ic.Name, expectedVersion)
	o.Expect(err).NotTo(o.HaveOccurred(), "error getting HAProxy version from runtime API")
}

// Teardown removes the configured IngressController after the test runs.
func (h *HAProxyVersionUpgradeTest) Teardown(ctx context.Context, f *framework.Framework) {
	if h.operatorClient == nil {
		framework.Logf("Skipping cleanup because setup did not initialize test resources")
		return
	}
	if err := h.controllers.deleteAll(ctx, h.operatorClient); err != nil {
		framework.Logf("error deleting IngressController resource: %s", err.Error())
	}
}

// haproxyVersionConfig has HAProxy version configuration from the Ingress operator.
type haproxyVersionConfig struct {
	defaultVersion     operatorv1.HAProxyVersion
	deprecatedVersions []operatorv1.HAProxyVersion
	availableVersions  []operatorv1.HAProxyVersion
}

// getHAProxyVersionConfig parses the current Ingress operator configuration and extracts
// the HAProxy version configuration. The default version can be overridden if the cluster
// has an unsupported HAProxy version override annotation set.
func getHAProxyVersionConfig(ctx context.Context, oc *exutil.CLI) (haproxyVersionConfig, error) {
	kubeClient := oc.AdminKubeClient()
	operatorNamespace := "openshift-ingress-operator"
	operatorName := "ingress-operator"
	topology, err := exutil.GetControlPlaneTopology(oc)
	if err != nil {
		return haproxyVersionConfig{}, fmt.Errorf("error getting control plane topology: %w", err)
	}
	if *topology == configv1.ExternalTopologyMode {
		mgmtKubeconfig, hcpNamespace, err := exutil.GetHypershiftManagementClusterConfigAndNamespace()
		if err != nil {
			return haproxyVersionConfig{}, fmt.Errorf("error getting HyperShift management cluster config: %w", err)
		}
		mgmtConfig, err := exutil.GetClientConfig(mgmtKubeconfig)
		if err != nil {
			return haproxyVersionConfig{}, fmt.Errorf("error loading HyperShift management cluster config: %w", err)
		}
		if kubeClient, err = kubernetes.NewForConfig(mgmtConfig); err != nil {
			return haproxyVersionConfig{}, fmt.Errorf("error building HyperShift management cluster client: %w", err)
		}
		operatorNamespace = hcpNamespace
	}

	deploy, err := kubeClient.AppsV1().Deployments(operatorNamespace).Get(ctx, operatorName, metav1.GetOptions{})
	if err != nil {
		return haproxyVersionConfig{}, err
	}

	containers := deploy.Spec.Template.Spec.Containers
	if len(containers) < 1 {
		return haproxyVersionConfig{}, fmt.Errorf("ingress-operator deployment is missing the operator container")
	}

	operator := containers[0]
	if operator.Name != operatorName {
		return haproxyVersionConfig{}, fmt.Errorf("ingress-operator deployment has an unexpected container name: %s", operator.Name)
	}

	// Checking if HAProxy version is being overridden:
	//
	//   oc annotate ingress.config cluster \
	//     unsupported.ingress.openshift.io/default-haproxy-version="${HAPROXY_VERSION}" \
	//     --overwrite
	//
	// https://github.com/openshift/release/blob/6833a2362a7e48156c4872d669a018b06123da2c/ci-operator/step-registry/ingress/conf/haproxy-version/ingress-conf-haproxy-version-commands.sh#L17-L19
	ingCluster, err := oc.AdminConfigClient().ConfigV1().Ingresses().Get(ctx, "cluster", metav1.GetOptions{})
	if err != nil {
		return haproxyVersionConfig{}, fmt.Errorf("error reading Ingress cluster config for HAProxy version override check: %w", err)
	}

	// missing ingress.config/cluster annotation means not overridden, so defaultVersion remains empty.
	var defaultVersion operatorv1.HAProxyVersion
	if overrideVersion := ingCluster.Annotations["unsupported.ingress.openshift.io/default-haproxy-version"]; overrideVersion != "" {
		framework.Logf("HAProxy default version overridden to %q via ingress.config/cluster annotation", overrideVersion)
		defaultVersion = operatorv1.HAProxyVersion(overrideVersion)
	}

	// Read default and deprecated versions from Env
	var deprecatedVersions []operatorv1.HAProxyVersion
	for _, env := range operator.Env {
		switch env.Name {
		case "DEFAULT_HAPROXY_VERSION":
			if defaultVersion == "" {
				// update only if not being overridden.
				defaultVersion = operatorv1.HAProxyVersion(env.Value)
			}
		case "DEPRECATED_HAPROXY_VERSION":
			for versionStr := range strings.SplitSeq(env.Value, ",") {
				if version := strings.TrimSpace(versionStr); version != "" {
					deprecatedVersions = append(deprecatedVersions, operatorv1.HAProxyVersion(version))
				}
			}
		}
	}
	if defaultVersion == "" {
		// envvar not found and version not overridden, so this is pre 4.23/5.0, assume "2.8"
		defaultVersion = "2.8"
	}

	// Read available versions from Command.
	// The available versions are configured this way:
	//
	// command:
	// - ...
	// - --haproxy-image
	// - "2.8=$(HAPROXY_28_IMAGE)[,...]"
	// - --haproxy-image
	// - "3.2=$(HAPROXY_32_IMAGE)[,...]"
	//
	availableVersions := parseHAProxyImageVersions(operator.Command)
	if len(availableVersions) == 0 {
		// --haproxy-image not configured, so this is pre 4.23/5.0, assume [defaultVersion]
		availableVersions = []operatorv1.HAProxyVersion{defaultVersion}
	}

	// a sanity check ensures default and deprecated are valid versions.
	if !slices.Contains(availableVersions, defaultVersion) {
		return haproxyVersionConfig{},
			fmt.Errorf("the available versions list %v does not include the default version %q", availableVersions, defaultVersion)
	}
	for _, deprecatedVersion := range deprecatedVersions {
		if !slices.Contains(availableVersions, deprecatedVersion) {
			return haproxyVersionConfig{},
				fmt.Errorf("the available versions list %v does not include the deprecated version %q", availableVersions, deprecatedVersion)
		}
	}

	return haproxyVersionConfig{
		defaultVersion:     defaultVersion,
		deprecatedVersions: deprecatedVersions,
		availableVersions:  availableVersions,
	}, nil
}

// parseHAProxyImageVersions extracts the HAProxy versions from the --haproxy-image arguments of the
// ingress operator command. Each argument may hold a single "version=image" pair or a comma-separated list.
func parseHAProxyImageVersions(cmds []string) []operatorv1.HAProxyVersion {
	var versions []operatorv1.HAProxyVersion
	for i := range cmds {
		arg := strings.TrimSpace(cmds[i])
		params, found := strings.CutPrefix(arg, "--haproxy-image=")
		if !found {
			if arg != "--haproxy-image" || len(cmds) <= i+1 {
				continue
			}
			params = cmds[i+1]
		}
		for entry := range strings.SplitSeq(params, ",") {
			v, _, _ := strings.Cut(strings.TrimSpace(entry), "=")
			if v != "" {
				versions = append(versions, operatorv1.HAProxyVersion(v))
			}
		}
	}
	return versions
}

// getNonDefaultVersions creates a list of non default versions, derived from the default and the available ones.
func (h *haproxyVersionConfig) getNonDefaultVersions() []operatorv1.HAProxyVersion {
	return slices.DeleteFunc(slices.Clone(h.availableVersions), func(v operatorv1.HAProxyVersion) bool {
		return v == h.defaultVersion
	})
}

// getNonDefaultUpgradeableVersions creates a list of non default and upgradeable versions, derived from the default, the deprecated, and the available ones.
func (h *haproxyVersionConfig) getNonDefaultUpgradeableVersions() []operatorv1.HAProxyVersion {
	return slices.DeleteFunc(slices.Clone(h.availableVersions), func(v operatorv1.HAProxyVersion) bool {
		return v == h.defaultVersion || slices.Contains(h.deprecatedVersions, v)
	})
}

// crossMajorTargets maps the last minors of a major release to the minor of the next
// major release they upgrade to, since the 4.x and 5.x streams overlap.
var crossMajorTargets = map[uint]map[uint]uint{
	4: {22: 0, 23: 1},
}

// isSingleMinorStep reports whether to is the same or the next minor release of from.
func isSingleMinorStep(from, to *version.Version) bool {
	switch to.Major() {
	case from.Major():
		return to.Minor() <= from.Minor()+1
	case from.Major() + 1:
		if targets, ok := crossMajorTargets[from.Major()]; ok {
			next, ok := targets[from.Minor()]
			return ok && to.Minor() == next
		}
		return to.Minor() == 0
	}
	return false
}

// resolveUpgradeVersions returns the version of every hop, reading it from the release
// payload when the hop was given as a pull-spec.
func resolveUpgradeVersions(ctx context.Context, oc *exutil.CLI, upgctx upgrades.UpgradeContext) ([]*version.Version, error) {
	var hops []*version.Version
	for _, vc := range upgctx.Versions {
		if len(vc.Version.Components()) > 0 {
			v := vc.Version
			hops = append(hops, &v)
			continue
		}
		if vc.NodeImage == "" {
			return nil, fmt.Errorf("upgrade hop has neither a version nor an image")
		}
		raw, err := releaseVersionFromImage(ctx, oc, vc.NodeImage)
		if err != nil {
			return nil, err
		}
		v, err := version.ParseGeneric(raw)
		if err != nil {
			return nil, fmt.Errorf("parsing version %q of %s: %w", raw, vc.NodeImage, err)
		}
		hops = append(hops, v)
	}
	return hops, nil
}

// releaseVersionFromImage reads the release version from a payload pull-spec.
func releaseVersionFromImage(ctx context.Context, oc *exutil.CLI, image string) (string, error) {
	args := []string{image, "-o=jsonpath={.metadata.version}"}
	// ci-op-* and quay payloads usually allow anonymous pulls; fall back to the cluster pull secret.
	out, err := oc.Run("adm", "release", "info").Args(args...).WithContext(ctx).Output()
	if err == nil && strings.TrimSpace(out) != "" {
		return strings.TrimSpace(out), nil
	}
	secret, serr := oc.AdminKubeClient().CoreV1().Secrets("openshift-config").Get(ctx, "pull-secret", metav1.GetOptions{})
	if serr != nil {
		return "", fmt.Errorf("release info for %s failed (%v) and pull secret is unavailable: %w", image, err, serr)
	}
	f, err := os.CreateTemp("", "haproxy-upgrade-pull-secret")
	if err != nil {
		return "", err
	}
	defer func() {
		if err := os.Remove(f.Name()); err != nil {
			framework.Logf("failed to remove temporary pull secret %s: %v", f.Name(), err)
		}
	}()
	_, err = f.Write(secret.Data[".dockerconfigjson"])
	cerr := f.Close()
	if err != nil {
		return "", err
	}
	if cerr != nil {
		return "", cerr
	}
	out, err = oc.Run("adm", "release", "info").Args(append(args, "--registry-config", f.Name())...).WithContext(ctx).Output()
	if err != nil {
		return "", fmt.Errorf("release info for %s: %w", image, err)
	}
	return strings.TrimSpace(out), nil
}
