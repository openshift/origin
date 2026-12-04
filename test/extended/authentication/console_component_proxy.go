package authentication

import (
	"context"
	"fmt"
	"net/url"
	"time"

	g "github.com/onsi/ginkgo/v2"
	o "github.com/onsi/gomega"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/rand"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/util/retry"
	"sigs.k8s.io/yaml"

	operatorv1 "github.com/openshift/api/operator/v1"
	libcrypto "github.com/openshift/library-go/pkg/crypto"

	"github.com/openshift/origin/test/extended/authentication/authproxy"
	"github.com/openshift/origin/test/extended/authentication/operatorwait"
	exutil "github.com/openshift/origin/test/extended/util"
)

const (
	consoleNamespace         = "openshift-console"
	consoleDeploymentName    = "console"
	consoleOperatorName      = "console"
	consoleOperatorNamespace = "openshift-console-operator"
	consoleConfigMapName     = "console-config"
	consoleConfigFileName    = "console-config.yaml"
	consoleContainerName     = "console"
	consolePodLabelSelector  = "app=console"

	// The three constants below mirror the console-operator api package: the mount
	// directory, the bundle file name, and the path the rendered console-config.yaml
	// references in auth.proxy.trustedCAFilePath.
	consoleAuthProxyCAMountPath = "/var/auth-proxy-ca"
	consoleAuthProxyCAFileName  = "ca-bundle.crt"
	consoleAuthProxyCAFilePath  = consoleAuthProxyCAMountPath + "/" + consoleAuthProxyCAFileName
)

// NoConsoleProxyConfig is the empty Console auth-proxy config used to clear spec.authProxy.
func NoConsoleProxyConfig() operatorv1.ConsoleAuthProxyConfig {
	return operatorv1.ConsoleAuthProxyConfig{}
}

// generateSelfSignedCAPEM returns a fresh self-signed CA certificate in PEM form.
func generateSelfSignedCAPEM(commonName string) ([]byte, error) {
	caConfig, err := libcrypto.MakeSelfSignedCAConfigForDuration(commonName, 2*time.Hour)
	if err != nil {
		return nil, fmt.Errorf("creating CA config: %w", err)
	}
	caCertPEM, _, err := caConfig.GetPEMBytes()
	if err != nil {
		return nil, fmt.Errorf("encoding CA cert: %w", err)
	}
	return caCertPEM, nil
}

// updateConfigMapKey sets key to value in the given ConfigMap.
func updateConfigMapKey(ctx context.Context, oc *exutil.CLI, namespace, name, key, value string) error {
	return retry.RetryOnConflict(retry.DefaultRetry, func() error {
		cm, err := oc.AdminKubeClient().CoreV1().ConfigMaps(namespace).Get(ctx, name, metav1.GetOptions{})
		if err != nil {
			return err
		}
		if cm.Data == nil {
			cm.Data = map[string]string{}
		}
		cm.Data[key] = value
		_, err = oc.AdminKubeClient().CoreV1().ConfigMaps(namespace).Update(ctx, cm, metav1.UpdateOptions{})
		return err
	})
}

// consoleDefaultNoProxy is the noProxy set the finished enhancement mandates for the
// console. console-operator emits both the plain and the trailing-dot forms, so the
// expected set keeps both. Assertions compare with superset semantics.
func consoleDefaultNoProxy() sets.Set[string] {
	return authproxy.DefaultNoProxy().Insert(".cluster.local.", ".svc.", "localhost.")
}

// updateConsoleAuthProxy sets (or, with the zero config, clears) spec.authProxy on
// console.operator.openshift.io/cluster.
func updateConsoleAuthProxy(ctx context.Context, oc *exutil.CLI, proxy operatorv1.ConsoleAuthProxyConfig) error {
	return retry.RetryOnConflict(retry.DefaultRetry, func() error {
		con, err := oc.AdminOperatorClient().OperatorV1().Consoles().Get(ctx, "cluster", metav1.GetOptions{})
		if err != nil {
			return err
		}
		con.Spec.AuthProxy = proxy
		_, err = oc.AdminOperatorClient().OperatorV1().Consoles().Update(ctx, con, metav1.UpdateOptions{})
		return err
	})
}

// getConsolePodIPs returns the pod IPs of the running console pods, or an error if none
// are found.
func getConsolePodIPs(ctx context.Context, oc *exutil.CLI) ([]string, error) {
	g.GinkgoHelper()
	pods, err := oc.AdminKubeClient().CoreV1().Pods(consoleNamespace).List(ctx, metav1.ListOptions{
		LabelSelector: consolePodLabelSelector,
	})
	if err != nil {
		return nil, err
	}
	if len(pods.Items) < 1 {
		return nil, fmt.Errorf("the number of console pods should be greater than zero")
	}
	var ips []string
	for _, p := range pods.Items {
		ips = append(ips, p.Status.PodIP)
	}
	return ips, nil
}

// ConsoleComponentProxyTests groups the console auth-proxy test cases and their shared
// collaborators: the cluster handle, the shared auth proxy component, and the composed
// operator-settle + deployment-rollout waiter. The verification carries both targets: the
// config-file target for the rendered auth.proxy block, and the Deployment target for the
// trustedCA volume/mount.
type ConsoleComponentProxyTests struct {
	oc                                          *exutil.CLI
	authProxy                                   *authproxy.AuthenticationProxyComponent
	waitForOperatorToSettleAndDeploymentRollout operatorwait.Wrapper
}

// NewConsoleComponentProxyTests builds the console test group for oc and the shared auth
// proxy component. It touches no cluster state.
func NewConsoleComponentProxyTests(oc *exutil.CLI, authProxy *authproxy.AuthenticationProxyComponent) ConsoleComponentProxyTests {
	return ConsoleComponentProxyTests{
		oc:        oc,
		authProxy: authProxy,
		waitForOperatorToSettleAndDeploymentRollout: operatorwait.Chain(
			operatorwait.RolloutWaiter{
				CLI:                 oc,
				DeploymentName:      consoleDeploymentName,
				DeploymentNamespace: consoleNamespace,
			}.MutateAndWaitForDeploymentRollout,
			operatorwait.OperatorChangesWaiter{
				CLI:          oc,
				OperatorName: consoleOperatorName,
			}.WaitChanges,
		),
	}
}

// readConsoleConfigFile parses the console-config.yaml held by the console-config
// ConfigMap.
func (t ConsoleComponentProxyTests) readConsoleConfigFile(ctx context.Context) (authProxyConfigFile, error) {
	var cfg authProxyConfigFile
	cm, err := t.oc.AdminKubeClient().CoreV1().ConfigMaps(consoleNamespace).Get(ctx, consoleConfigMapName, metav1.GetOptions{})
	if err != nil {
		return cfg, fmt.Errorf("getting %s/%s: %w", consoleNamespace, consoleConfigMapName, err)
	}
	data, ok := cm.Data[consoleConfigFileName]
	if !ok {
		return cfg, fmt.Errorf("configmap %s/%s has no %s key", consoleNamespace, consoleConfigMapName, consoleConfigFileName)
	}
	if err := yaml.Unmarshal([]byte(data), &cfg); err != nil {
		return cfg, fmt.Errorf("parsing %s: %w", consoleConfigFileName, err)
	}
	return cfg, nil
}

// authProxyConfigFile is the subset of a generated operand configuration file that
// carries the auth proxy block, in the console-config.yaml shape: an auth.proxy block
// with the proxy URLs, the resolved noProxy list, and the trustedCA file path.
type authProxyConfigFile struct {
	Auth struct {
		AuthType string `json:"authType"`
		Proxy    *struct {
			HTTPProxy         string   `json:"httpProxy,omitempty"`
			HTTPSProxy        string   `json:"httpsProxy,omitempty"`
			NoProxy           []string `json:"noProxy,omitempty"`
			TrustedCAFilePath string   `json:"trustedCAFilePath,omitempty"`
		} `json:"proxy,omitempty"`
	} `json:"auth"`
}

// assertConsoleProxyConfigInFile polls the console-config.yaml until its auth.proxy block
// matches the expected proxy URLs and noProxy set (superset semantics, because the
// operator appends internal defaults beyond what is configured) and references the
// trustedCA file path only when trustedCA is expected.
func (t ConsoleComponentProxyTests) assertConsoleProxyConfigInFile(
	ctx context.Context,
	expectedHTTPProxy, expectedHTTPSProxy string,
	expectedNoProxy sets.Set[string],
	expectTrustedCA bool,
) error {
	return wait.PollUntilContextTimeout(ctx, 10*time.Second, 5*time.Minute, true, func(ctx context.Context) (bool, error) {
		cfg, err := t.readConsoleConfigFile(ctx)
		if err != nil {
			g.GinkgoWriter.Printf("failed to read the console config file: %v\n", err)
			return false, nil
		}

		if cfg.Auth.Proxy == nil {
			g.GinkgoWriter.Printf("console config has no auth.proxy block yet\n")
			return false, nil
		}
		if cfg.Auth.Proxy.HTTPProxy != expectedHTTPProxy || cfg.Auth.Proxy.HTTPSProxy != expectedHTTPSProxy {
			g.GinkgoWriter.Printf("console config proxy mismatch: httpProxy=%q (want %q), httpsProxy=%q (want %q)\n",
				cfg.Auth.Proxy.HTTPProxy, expectedHTTPProxy, cfg.Auth.Proxy.HTTPSProxy, expectedHTTPSProxy)
			return false, nil
		}

		actualNoProxy := sets.New(cfg.Auth.Proxy.NoProxy...)
		if !actualNoProxy.IsSuperset(expectedNoProxy) {
			g.GinkgoWriter.Printf("console config noProxy mismatch: %v does not contain all of %v\n",
				cfg.Auth.Proxy.NoProxy, sets.List(expectedNoProxy))
			return false, nil
		}

		expectedCAPath := ""
		if expectTrustedCA {
			expectedCAPath = consoleAuthProxyCAFilePath
		}
		if cfg.Auth.Proxy.TrustedCAFilePath != expectedCAPath {
			g.GinkgoWriter.Printf("console config trustedCAFilePath mismatch: %q (want %q)\n", cfg.Auth.Proxy.TrustedCAFilePath, expectedCAPath)
			return false, nil
		}
		return true, nil
	})
}

// assertNoConsoleProxyConfigInFile polls the console-config.yaml until it has no
// auth.proxy block.
func (t ConsoleComponentProxyTests) assertNoConsoleProxyConfigInFile(ctx context.Context) error {
	return wait.PollUntilContextTimeout(ctx, 10*time.Second, 5*time.Minute, true, func(ctx context.Context) (bool, error) {
		cfg, err := t.readConsoleConfigFile(ctx)
		if err != nil {
			g.GinkgoWriter.Printf("failed to read the console config file: %v\n", err)
			return false, nil
		}
		if cfg.Auth.Proxy != nil {
			g.GinkgoWriter.Printf("console config still has an auth.proxy block: %+v\n", cfg.Auth.Proxy)
			return false, nil
		}
		return true, nil
	})
}

// assertConsoleDeploymentCAMount polls the console Deployment until its trustedCA
// volume/mount state matches the expectation. Presence requires both the volume and a
// mount; absence requires neither.
func (t ConsoleComponentProxyTests) assertConsoleDeploymentCAMount(ctx context.Context, expectPresent bool) error {
	return wait.PollUntilContextTimeout(ctx, 10*time.Second, 5*time.Minute, true, func(ctx context.Context) (bool, error) {
		deployment, err := t.oc.AdminKubeClient().AppsV1().
			Deployments(consoleNamespace).
			Get(ctx, consoleDeploymentName, metav1.GetOptions{})
		if err != nil {
			g.GinkgoWriter.Printf("failed to get %s/%s deployment: %v\n", consoleNamespace, consoleDeploymentName, err)
			return false, nil
		}

		foundVolume, foundMount := trustedCAVolumeState(deployment)
		if !trustedCAStateMatches(expectPresent, foundVolume, foundMount) {
			g.GinkgoWriter.Printf("trustedCA for %s/%s deployment: volume=%v mount=%v (want present=%v)\n",
				consoleNamespace, consoleDeploymentName, foundVolume, foundMount, expectPresent)
			return false, nil
		}
		return true, nil
	})
}

// deferResetProxy registers a cleanup that clears spec.authProxy and waits for the operator
// to settle. Like the oauth-apiserver group it deliberately does NOT wait for a Deployment
// rollout: the proxy may already be cleared, in which case no new rollout occurs.
func (t ConsoleComponentProxyTests) deferResetProxy() {
	g.DeferCleanup(func(ctx context.Context) error {
		if err := updateConsoleAuthProxy(ctx, t.oc, NoConsoleProxyConfig()); err != nil {
			return err
		}
		return operatorwait.WaitForOperatorToPickUpChanges(ctx, t.oc, consoleOperatorName)
	})
}

// setProxy applies the given auth-proxy config through the rollout and settle waiter and
// registers the cleanup that clears it.
func (t ConsoleComponentProxyTests) setProxy(ctx context.Context, proxyConfig operatorv1.ConsoleAuthProxyConfig) {
	g.GinkgoHelper()
	g.By("Setting console auth proxy configuration")
	err := t.waitForOperatorToSettleAndDeploymentRollout(ctx, func() error {
		return updateConsoleAuthProxy(ctx, t.oc, proxyConfig)
	})
	o.Expect(err).
		NotTo(o.HaveOccurred(), "should set console auth proxy config")
	t.deferResetProxy()
}

// testConsoleOperandProxyConfiguration verifies the console-operator renders spec.authProxy
// into the auth.proxy block of console-config.yaml and, when trustedCA is set, syncs the CA
// ConfigMap into openshift-console and mounts it on the console Deployment.
func (t ConsoleComponentProxyTests) testConsoleOperandProxyConfiguration(
	ctx context.Context,
	proxyURL string,
	trustedCACertPEM []byte,
) {
	withTrustedCA := len(trustedCACertPEM) > 0

	proxyConfig := operatorv1.ConsoleAuthProxyConfig{HTTPSProxy: proxyURL}
	if withTrustedCA {
		cmName, cmCleanup, err := createTrustedCAConfigMap(ctx, t.oc, trustedCACertPEM)
		g.DeferCleanup(cmCleanup)
		o.Expect(err).NotTo(o.HaveOccurred(), "should create trustedCA ConfigMap")
		proxyConfig.TrustedCA = operatorv1.ConsoleAuthProxyTrustedCAConfigMapReference{Name: cmName}
	}
	t.setProxy(ctx, proxyConfig)

	err := t.assertConsoleProxyConfigInFile(ctx, "", proxyURL, expectedNoProxyWithServiceIP(ctx, t.oc), withTrustedCA)
	o.Expect(err).
		NotTo(o.HaveOccurred(), "console config should carry the auth.proxy block")

	if withTrustedCA {
		g.By("Verifying the CA ConfigMap is synced to openshift-console and mounted")
		err = waitForTrustedCAConfigMapContent(ctx, t.oc, consoleNamespace, string(trustedCACertPEM))
		o.Expect(err).
			NotTo(o.HaveOccurred(), "CA content should sync to openshift-console")
		err = t.assertConsoleDeploymentCAMount(ctx, true)
		o.Expect(err).
			NotTo(o.HaveOccurred(), "console deployment should mount the auth proxy CA")
	} else {
		err = t.assertConsoleDeploymentCAMount(ctx, false)
		o.Expect(err).
			NotTo(o.HaveOccurred(), "console deployment should not mount the auth proxy CA")
	}
}

// testConsoleOperatorDegradedOnUnreachableProxy verifies the enhancement's proxy
// configuration checks for the console path: an unreachable proxy URL takes the console
// cluster operator Degraded while break-glass client-certificate authentication keeps
// working, and correcting the proxy at its source restores the operator.
// The proxyconfig controller implementing the check is external work in
// console-operator; against an operator without it this test stays red, mirroring the
// DefaultNoProxy contract.
func (t ConsoleComponentProxyTests) testConsoleOperatorDegradedOnUnreachableProxy(
	ctx context.Context,
	workingProxyURL string,
) {
	unreachableURL, err := t.authProxy.UnreachableProxyURL(ctx)
	o.Expect(err).NotTo(o.HaveOccurred(), "should build an unreachable proxy URL")

	g.By("Setting a console auth proxy URL that actively refuses connections")
	// Like the missing-CA case, the operator may not complete a Deployment rollout while
	// Degraded, so the config is applied directly instead of through the rollout wrapper.
	err = updateConsoleAuthProxy(ctx, t.oc, operatorv1.ConsoleAuthProxyConfig{HTTPSProxy: unreachableURL})
	o.Expect(err).
		NotTo(o.HaveOccurred(), "should set unreachable console auth proxy config")
	t.deferResetProxy()

	g.By("Verifying the console cluster operator goes Degraded=True")
	err = waitForClusterOperatorDegraded(ctx, t.oc, consoleOperatorName, true)
	o.Expect(err).
		NotTo(o.HaveOccurred(), "console operator should go Degraded when the proxy URL is unreachable")

	g.By("Verifying break-glass client-certificate authentication keeps working")
	err = assertBreakGlassClientCertAuthWorks(ctx, t.oc)
	o.Expect(err).
		NotTo(o.HaveOccurred(), "client-certificate authentication should keep working with an unreachable proxy")

	g.By("Correcting the proxy at its source")
	err = t.waitForOperatorToSettleAndDeploymentRollout(ctx, func() error {
		return updateConsoleAuthProxy(ctx, t.oc, operatorv1.ConsoleAuthProxyConfig{HTTPSProxy: workingProxyURL})
	})
	o.Expect(err).
		NotTo(o.HaveOccurred(), "should set a working console auth proxy config")

	g.By("Verifying the console cluster operator recovers to Degraded=False")
	err = waitForClusterOperatorDegraded(ctx, t.oc, consoleOperatorName, false)
	o.Expect(err).
		NotTo(o.HaveOccurred(), "console operator should recover after the proxy is corrected")
}

// testConsoleWarningEventOnUnreachableIssuer verifies the other half of the console proxy
// configuration checks: an issuer unreachable behind a working proxy emits a Warning
// event rather than taking the console operator Degraded. The probes run when the
// effective configuration changes, so the issuer is made unreachable before the proxy is
// set. The proxyconfig controller emitting the event is external work in console-operator;
// against an operator without it the Warning-event assertion stays red, mirroring the
// DefaultNoProxy contract.
func (t ConsoleComponentProxyTests) testConsoleWarningEventOnUnreachableIssuer(
	ctx context.Context,
	keycloakNamespace, proxyURL string,
) {
	issuerURL, err := admittedURLForRoute(ctx, t.oc, keycloakResourceName, keycloakNamespace)
	o.Expect(err).NotTo(o.HaveOccurred(), "should get keycloak route URL")
	issuerURLParsed, err := url.Parse(issuerURL)
	o.Expect(err).NotTo(o.HaveOccurred(), "should parse keycloak route URL")
	issuerHost := issuerURLParsed.Hostname()

	g.By("Making the issuer unreachable by scaling Keycloak to zero")
	err = scaleDeployment(ctx, t.oc, keycloakNamespace, keycloakResourceName, 0)
	o.Expect(err).NotTo(o.HaveOccurred(), "should scale keycloak to zero")
	g.DeferCleanup(func(ctx context.Context) error {
		return scaleDeployment(ctx, t.oc, keycloakNamespace, keycloakResourceName, 1)
	})

	eventSince := time.Now()

	g.By("Setting a working console auth proxy while the issuer is unreachable")
	err = t.waitForOperatorToSettleAndDeploymentRollout(ctx, func() error {
		return updateConsoleAuthProxy(ctx, t.oc, operatorv1.ConsoleAuthProxyConfig{HTTPSProxy: proxyURL})
	})
	o.Expect(err).
		NotTo(o.HaveOccurred(), "should set console auth proxy config")
	t.deferResetProxy()

	g.By("Verifying a Warning event mentions the unreachable issuer")
	err = waitForWarningEventMentioning(ctx, t.oc, consoleOperatorNamespace, issuerHost, eventSince, 5*time.Minute)
	o.Expect(err).
		NotTo(o.HaveOccurred(), "console operator should emit a Warning event for the unreachable issuer")

	g.By("Verifying the console cluster operator stays Degraded=False")
	err = waitForClusterOperatorDegraded(ctx, t.oc, consoleOperatorName, false)
	o.Expect(err).
		NotTo(o.HaveOccurred(), "console operator should not go Degraded for an unreachable issuer")

	g.By("Making the issuer reachable again")
	err = scaleDeployment(ctx, t.oc, keycloakNamespace, keycloakResourceName, 1)
	o.Expect(err).NotTo(o.HaveOccurred(), "should scale keycloak back to one")
	err = waitForKeycloakAvailable(ctx, t.oc, keycloakNamespace, g.GinkgoLogr)
	o.Expect(err).NotTo(o.HaveOccurred(), "keycloak should become available again")

	g.By("Verifying the console OIDC clients are healthy after the issuer recovers")
	waitForHealthyOIDCClients(ctx, t.oc)
}

// testConsoleFallbackOnProxyRemoval verifies the auth.proxy block is rendered when
// spec.authProxy is set and removed when it is cleared.
func (t ConsoleComponentProxyTests) testConsoleFallbackOnProxyRemoval(ctx context.Context, proxyURL string) {
	t.setProxy(ctx, operatorv1.ConsoleAuthProxyConfig{HTTPSProxy: proxyURL})

	err := t.assertConsoleProxyConfigInFile(ctx, "", proxyURL, consoleDefaultNoProxy(), false)
	o.Expect(err).
		NotTo(o.HaveOccurred(), "console config should carry the auth.proxy block")

	g.By("Removing spec.authProxy from the Console CR")
	err = t.waitForOperatorToSettleAndDeploymentRollout(ctx, func() error {
		return updateConsoleAuthProxy(ctx, t.oc, NoConsoleProxyConfig())
	})
	o.Expect(err).
		NotTo(o.HaveOccurred(), "should clear console auth proxy config")

	err = t.assertNoConsoleProxyConfigInFile(ctx)
	o.Expect(err).
		NotTo(o.HaveOccurred(), "console config should have no auth.proxy block")
	err = t.assertConsoleDeploymentCAMount(ctx, false)
	o.Expect(err).
		NotTo(o.HaveOccurred(), "console deployment should not mount the auth proxy CA")
}

// testConsoleOperatorDegradedOnMissingCA verifies that a spec.authProxy.trustedCA pointing
// at a non-existent ConfigMap drives the console operator Degraded=True, and that creating
// the ConfigMap clears the condition.
func (t ConsoleComponentProxyTests) testConsoleOperatorDegradedOnMissingCA(
	ctx context.Context,
	proxyURL string,
	caCertPEM []byte,
) {
	proxyConfig := operatorv1.ConsoleAuthProxyConfig{
		HTTPSProxy: proxyURL,
		TrustedCA:  operatorv1.ConsoleAuthProxyTrustedCAConfigMapReference{Name: fmt.Sprintf("does-not-exist-%s", rand.String(8))},
	}

	// With a missing trustedCA the operator goes Degraded and never completes a Deployment
	// rollout, so the rollout wrapper would block until timeout; apply the config directly.
	g.By("Setting console auth proxy with a trustedCA referencing a missing ConfigMap")
	err := updateConsoleAuthProxy(ctx, t.oc, proxyConfig)
	o.Expect(err).
		NotTo(o.HaveOccurred(), "should set console auth proxy config")
	t.deferResetProxy()

	g.By("Verifying the console cluster operator goes Degraded=True")
	err = waitForClusterOperatorDegraded(ctx, t.oc, consoleOperatorName, true)
	o.Expect(err).
		NotTo(o.HaveOccurred(), "console operator should go Degraded when the trustedCA ConfigMap is missing")

	g.By("Creating the previously missing trustedCA ConfigMap")
	err = createNamedTrustedCAConfigMap(ctx, t.oc, proxyConfig.TrustedCA.Name, caCertPEM)
	o.Expect(err).
		NotTo(o.HaveOccurred(), "should create the trustedCA ConfigMap")

	g.By("Verifying the console cluster operator recovers to Degraded=False")
	err = waitForClusterOperatorDegraded(ctx, t.oc, consoleOperatorName, false)
	o.Expect(err).
		NotTo(o.HaveOccurred(), "console operator should recover after the trustedCA ConfigMap is created")

	g.By("Verifying the console config and CA mount after recovery")
	err = t.assertConsoleProxyConfigInFile(ctx, "", proxyURL, consoleDefaultNoProxy(), true)
	o.Expect(err).
		NotTo(o.HaveOccurred(), "console config should carry the auth.proxy block with the CA path")
	err = t.assertConsoleDeploymentCAMount(ctx, true)
	o.Expect(err).
		NotTo(o.HaveOccurred(), "console deployment should mount the auth proxy CA")
}

// testConsoleOperatorResyncsTrustedCA verifies the operator syncs the initial trustedCA
// content into openshift-console and re-syncs it when the source ConfigMap changes.
func (t ConsoleComponentProxyTests) testConsoleOperatorResyncsTrustedCA(
	ctx context.Context,
	proxyURL string,
	caCertPEM []byte,
) {
	g.By("Creating trustedCA ConfigMap in openshift-config")
	configMapName, cmCleanup, err := createTrustedCAConfigMap(ctx, t.oc, caCertPEM)
	g.DeferCleanup(cmCleanup)
	o.Expect(err).NotTo(o.HaveOccurred(), "should create CA ConfigMap")

	t.setProxy(ctx, operatorv1.ConsoleAuthProxyConfig{
		HTTPSProxy: proxyURL,
		TrustedCA:  operatorv1.ConsoleAuthProxyTrustedCAConfigMapReference{Name: configMapName},
	})

	g.By("Verifying the operator synced the initial trustedCA content into openshift-console")
	err = waitForTrustedCAConfigMapContent(ctx, t.oc, consoleNamespace, string(caCertPEM))
	o.Expect(err).
		NotTo(o.HaveOccurred(), "CA content should sync")

	g.By("Generating a new CA and updating the source trustedCA ConfigMap")
	newCACertPEM, err := generateSelfSignedCAPEM("console-auth-proxy-ca-resync")
	o.Expect(err).
		NotTo(o.HaveOccurred(), "should generate new CA")
	err = updateConfigMapKey(ctx, t.oc, "openshift-config", configMapName, consoleAuthProxyCAFileName, string(newCACertPEM))
	o.Expect(err).
		NotTo(o.HaveOccurred(), "should update CA ConfigMap")

	g.By("Verifying the operator re-syncs the new trustedCA content into openshift-console")
	err = waitForTrustedCAConfigMapContent(ctx, t.oc, consoleNamespace, string(newCACertPEM))
	o.Expect(err).
		NotTo(o.HaveOccurred(), "operator should re-sync updated trustedCA content to openshift-console")
}

// testConsoleOIDCTrafficThroughProxy verifies that, with the auth proxy set, the console
// Deployment rollout puts fresh console pods online whose OIDC discovery traffic to the
// IdP goes through the Squid proxy.
func (t ConsoleComponentProxyTests) testConsoleOIDCTrafficThroughProxy(
	ctx context.Context,
	keycloakNamespace, proxyURL string,
	trustedCACertPEM []byte,
) {
	withTrustedCA := len(trustedCACertPEM) > 0
	hostname := keycloakHostname(ctx, t.oc, keycloakNamespace)

	proxyConfig := operatorv1.ConsoleAuthProxyConfig{HTTPSProxy: proxyURL}
	if withTrustedCA {
		cmName, cmCleanup, err := createTrustedCAConfigMap(ctx, t.oc, trustedCACertPEM)
		g.DeferCleanup(cmCleanup)
		o.Expect(err).NotTo(o.HaveOccurred(), "should create trustedCA ConfigMap")
		proxyConfig.TrustedCA = operatorv1.ConsoleAuthProxyTrustedCAConfigMapReference{Name: cmName}
	}

	// The rollout the proxy change triggers is itself the traffic driver: fresh console
	// pods perform OIDC discovery against the issuer on startup.
	logCutOff := time.Now()
	t.setProxy(ctx, proxyConfig)

	err := t.assertConsoleProxyConfigInFile(ctx, "", proxyURL, consoleDefaultNoProxy(), withTrustedCA)
	o.Expect(err).
		NotTo(o.HaveOccurred(), "console config should carry the auth.proxy block")

	// waitForHealthyOIDCClients covers the openshift-console/console entry in
	// Authentication.status.oidcClients, so this is the proxied-client health signal the
	// finished enhancement asks for.
	g.By("Verifying the console OIDC client stays healthy while proxied")
	waitForHealthyOIDCClients(ctx, t.oc)

	g.By("Verifying console pod traffic to the IdP went through the Squid proxy")
	ips, err := getConsolePodIPs(ctx, t.oc)
	o.Expect(err).
		NotTo(o.HaveOccurred(), "should be able to get console pod ips")
	err = t.authProxy.WaitForProxyTrafficFromTo(ctx, ips, hostname, logCutOff, 5*time.Minute)
	o.Expect(err).
		NotTo(o.HaveOccurred(), "traffic should go through proxy")
}

// testConsoleBypassNoProxyHost verifies that when spec.authProxy.noProxy contains the IdP
// host, the console reaches the IdP directly (no Squid CONNECT for that host).
func (t ConsoleComponentProxyTests) testConsoleBypassNoProxyHost(
	ctx context.Context,
	keycloakNamespace, httpProxyURL, httpsProxyURL string,
	caCertPEM []byte,
) {
	hostname := keycloakHostname(ctx, t.oc, keycloakNamespace)

	g.By("Creating trustedCA ConfigMap in openshift-config")
	configMapName, cmCleanup, err := createTrustedCAConfigMap(ctx, t.oc, caCertPEM)
	g.DeferCleanup(cmCleanup)
	o.Expect(err).NotTo(o.HaveOccurred(), "should create CA ConfigMap")

	logCutOff := time.Now()
	t.setProxy(ctx, operatorv1.ConsoleAuthProxyConfig{
		HTTPProxy:  httpProxyURL,
		HTTPSProxy: httpsProxyURL,
		TrustedCA:  operatorv1.ConsoleAuthProxyTrustedCAConfigMapReference{Name: configMapName},
		NoProxy:    []string{hostname},
	})

	err = t.assertConsoleProxyConfigInFile(ctx, httpProxyURL, httpsProxyURL, consoleDefaultNoProxy().Insert(hostname), true)
	o.Expect(err).
		NotTo(o.HaveOccurred(), "console config should include the IdP host in noProxy")

	g.By("Verifying console pod traffic to the IdP did NOT go through the Squid proxy")
	ips, err := getConsolePodIPs(ctx, t.oc)
	o.Expect(err).
		NotTo(o.HaveOccurred(), "should be able to get console pod ips")
	err = t.authProxy.AssertNoProxyTrafficFromTo(ctx, ips, hostname, logCutOff, 30*time.Second)
	o.Expect(err).
		NotTo(o.HaveOccurred(), "traffic should bypass proxy")
}

// testConsoleHotReloadCAFileChange verifies a rotated proxy CA is picked up from the
// mounted file without rolling the console Deployment: the CA content change updates the
// mounted file only, and the Deployment generation stays unchanged across the rotation.
// The post-rotation traffic check deletes the console pods: the restart proves the
// rotated CA works, while the unchanged generation proves the content change triggered
// no rollout. The in-place reload of the running process has no e2e driver and stays
// unproven here.
func (t ConsoleComponentProxyTests) testConsoleHotReloadCAFileChange(
	ctx context.Context,
	keycloakNamespace, httpsProxyURL string,
	caCertPEM []byte,
) {
	kubeClient := t.oc.AdminKubeClient()
	hostname := keycloakHostname(ctx, t.oc, keycloakNamespace)

	g.By("Creating trustedCA ConfigMap in openshift-config")
	configMapName, cmCleanup, err := createTrustedCAConfigMap(ctx, t.oc, caCertPEM)
	g.DeferCleanup(cmCleanup)
	o.Expect(err).NotTo(o.HaveOccurred(), "should create CA ConfigMap")

	t.setProxy(ctx, operatorv1.ConsoleAuthProxyConfig{
		HTTPSProxy: httpsProxyURL,
		TrustedCA:  operatorv1.ConsoleAuthProxyTrustedCAConfigMapReference{Name: configMapName},
	})

	err = t.assertConsoleProxyConfigInFile(ctx, "", httpsProxyURL, consoleDefaultNoProxy(), true)
	o.Expect(err).
		NotTo(o.HaveOccurred(), "console config should carry the auth.proxy block")

	g.By("Recording console Deployment generation before CA rotation")
	deployment, err := kubeClient.AppsV1().Deployments(consoleNamespace).Get(ctx, consoleDeploymentName, metav1.GetOptions{})
	o.Expect(err).
		NotTo(o.HaveOccurred(), "should get console deployment")
	generationBeforeCARotation := deployment.Generation

	g.By("Rotating the auth proxy CA and server certificate")
	newCACertPEM, err := t.authProxy.RotateProxyCertificates(ctx)
	o.Expect(err).
		NotTo(o.HaveOccurred(), "should rotate the auth proxy certificates")

	g.By("Updating trustedCA ConfigMap with new CA")
	err = updateConfigMapKey(ctx, t.oc, "openshift-config", configMapName, consoleAuthProxyCAFileName, string(newCACertPEM))
	o.Expect(err).
		NotTo(o.HaveOccurred(), "should update CA ConfigMap")

	g.By("Waiting for console pods to pick up the new CA file")
	caFilePath := consoleAuthProxyCAFilePath
	err = wait.PollUntilContextTimeout(ctx, 10*time.Second, 5*time.Minute, true, func(ctx context.Context) (bool, error) {
		pods, err := kubeClient.CoreV1().Pods(consoleNamespace).List(ctx, metav1.ListOptions{LabelSelector: consolePodLabelSelector})
		if err != nil {
			return false, nil
		}
		if len(pods.Items) < 1 {
			return false, nil
		}
		for _, pod := range pods.Items {
			success, err := podFileContentMatches(t.oc, pod, consoleContainerName, caFilePath, newCACertPEM)
			if success {
				continue
			}
			if err != nil {
				g.GinkgoWriter.Printf("error waiting for %s/%s pod to pick up the new CA file\n", pod.Namespace, pod.Name)
			}
			return false, nil
		}
		return true, nil
	})
	o.Expect(err).
		NotTo(o.HaveOccurred(), "console pods should have picked up the new CA file")

	g.By("Verifying console Deployment was not updated after CA rotation")
	deployment, err = kubeClient.AppsV1().Deployments(consoleNamespace).Get(ctx, consoleDeploymentName, metav1.GetOptions{})
	o.Expect(err).
		NotTo(o.HaveOccurred(), "should get console deployment")
	o.Expect(deployment.Generation).
		To(o.Equal(generationBeforeCARotation), "console Deployment should not have been updated after CA file change")

	g.By("Deleting console pods to drive fresh OIDC discovery through the rotated proxy")
	logCutOff := time.Now()
	err = t.oc.AsAdmin().Run("delete").Args("pods", "-n", consoleNamespace, "-l", consolePodLabelSelector).Execute()
	o.Expect(err).
		NotTo(o.HaveOccurred(), "should delete console pods")

	g.By("Verifying fresh console pods reach the IdP through the rotated proxy")
	ips, err := getConsolePodIPs(ctx, t.oc)
	o.Expect(err).
		NotTo(o.HaveOccurred(), "should be able to get console pod ips")
	err = t.authProxy.WaitForProxyTrafficFromTo(ctx, ips, hostname, logCutOff, 5*time.Minute)
	o.Expect(err).
		NotTo(o.HaveOccurred(), "traffic should go through the rotated proxy")
}

// testConsoleCredentialsInProxyURL verifies the operator renders a userinfo-bearing proxy
// URL verbatim into console-config.yaml and the console still reaches the IdP through it.
// The userinfo-redacted log line lives in console-operator logs behind klog V(4), which the
// e2e suite cannot assume is enabled, so this test asserts the config file and the traffic
// only.
func (t ConsoleComponentProxyTests) testConsoleCredentialsInProxyURL(
	ctx context.Context,
	keycloakNamespace, proxyURL string,
) {
	hostname := keycloakHostname(ctx, t.oc, keycloakNamespace)
	credentialedProxyURL, err := proxyURLWithCredentials(proxyURL, "e2e-proxy-user", "e2e-proxy-pass")
	o.Expect(err).NotTo(o.HaveOccurred(), "should build a credentialed proxy URL")

	logCutOff := time.Now()
	t.setProxy(ctx, operatorv1.ConsoleAuthProxyConfig{HTTPSProxy: credentialedProxyURL})

	err = t.assertConsoleProxyConfigInFile(ctx, "", credentialedProxyURL, consoleDefaultNoProxy(), false)
	o.Expect(err).
		NotTo(o.HaveOccurred(), "console config should carry the credentialed auth.proxy block")

	g.By("Verifying console pod traffic to the IdP went through the Squid proxy")
	ips, err := getConsolePodIPs(ctx, t.oc)
	o.Expect(err).
		NotTo(o.HaveOccurred(), "should be able to get console pod ips")
	err = t.authProxy.WaitForProxyTrafficFromTo(ctx, ips, hostname, logCutOff, 5*time.Minute)
	o.Expect(err).
		NotTo(o.HaveOccurred(), "traffic should go through proxy")
}
