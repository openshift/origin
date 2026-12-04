package authentication

import (
	"context"
	"fmt"
	"io"
	"net/url"
	"reflect"
	"strings"
	"time"

	g "github.com/onsi/ginkgo/v2"
	o "github.com/onsi/gomega"

	authnv1 "k8s.io/api/authentication/v1"
	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/rand"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"

	operatorv1 "github.com/openshift/api/operator/v1"
	"github.com/openshift/library-go/pkg/oauth/tokenrequest"
	"github.com/openshift/library-go/pkg/oauth/tokenrequest/challengehandlers"

	"github.com/openshift/origin/test/extended/authentication/authproxy"
	exutil "github.com/openshift/origin/test/extended/util"
	operator "github.com/openshift/origin/test/extended/util/operator"
)

// OrderedGroup runs all specs in one process, so the authentication proxy and Keycloak are deployed
// once for the whole group instead of once per spec. Everything the specs change on the cluster
// (authentication/cluster, oauth/cluster, users) is still restored after each spec. Specs that delete
// the proxy or rotate its certificates deploy their own, so the shared one stays intact.
// ContinueOnFailure keeps a failing spec from hiding the results of the remaining ones.
var _ = g.Describe("[sig-auth][Suite:openshift/conformance/serial][Jira:\"Authentication\"][OCPFeatureGate:AuthenticationComponentProxy][Serial]", g.OrderedGroup(), g.ContinueOnFailure, func() {
	oc := exutil.NewCLIWithoutNamespace("component-proxy")

	var (
		ctx                    context.Context
		authProxyComponent     authproxy.AuthenticationProxyComponent
		kcSetup                *keycloakProxySetup
		oauthServerProxyConfig authproxy.ProxyConfig

		// groupCleanups remove what BeforeAll deployed, cleanups what a single spec created.
		groupCleanups []removalFunc
		cleanups      []removalFunc
	)

	g.BeforeAll(func() {
		groupCtx := context.Background()
		appsV1 := oc.AdminKubeClient().AppsV1()
		coreV1 := oc.AdminKubeClient().CoreV1()

		g.By("Getting the actual oauth-server proxy configuration")
		var err error
		oauthServerProxyConfig, err = authproxy.DeploymentProxyConfig(groupCtx,
			"openshift-authentication", "oauth-openshift", "oauth-openshift",
			v1.ConfigMapKeySelector{
				LocalObjectReference: v1.LocalObjectReference{Name: componentProxyCAConfigMapName},
				Key:                  "ca-bundle.crt",
			}, appsV1, coreV1)
		o.Expect(err).NotTo(o.HaveOccurred(), "failed to capture the OAuth server proxy configuration")

		g.By("Deploying authentication forward proxy")
		authProxyComponent, err = authproxy.DeployAuthProxyComponent(groupCtx, oc)
		groupCleanups = append(groupCleanups, func(ctx context.Context) error {
			return authProxyComponent.Delete(ctx, 5*time.Minute)
		})
		o.Expect(err).NotTo(o.HaveOccurred())

		g.By("Deploying Keycloak (without registering IdP yet)")
		var kcCleanups []removalFunc
		kcSetup, kcCleanups, err = deployKeycloakForProxy(groupCtx, oc)
		groupCleanups = append(groupCleanups, kcCleanups...)
		o.Expect(err).NotTo(o.HaveOccurred())

		g.GinkgoWriter.Printf("Authentication Components Proxy: %q\n", authProxyComponent)
		g.GinkgoWriter.Printf("Keycloak issuer URL: %q\n", kcSetup.issuerURL)
		g.GinkgoWriter.Printf("Keycloak namespace: %q\n", kcSetup.namespace)
	})

	g.AfterAll(func() {
		groupCtx := context.Background()
		cleanupErr := removeResources(groupCtx, groupCleanups...)
		o.Expect(cleanupErr).NotTo(o.HaveOccurred(), "failed to remove the shared authentication proxy and Keycloak")
	})

	g.BeforeEach(func() {
		ctx = context.Background()
		cleanups = nil

		g.By("Saving auth state for restore after test")
		originalProxy, authRestore, err := saveAndRestoreAuthState(ctx, oc)
		cleanups = append(cleanups, authRestore)
		o.Expect(err).NotTo(o.HaveOccurred(), "failed to save the authentication state for restore")

		g.By("Checking that no earlier test left a component proxy behind")
		if !reflect.DeepEqual(originalProxy, operatorv1.AuthenticationProxyConfig{}) {
			g.Fail("authentication/cluster spec.proxy is already set, so an earlier test did not restore it")
		}

		g.By("Waiting for operators to be stable before test")
		err = operator.WaitForOperatorsToSettle(ctx, oc.AdminConfigClient(), 10)
		o.Expect(err).NotTo(o.HaveOccurred())

		g.By("Waiting for OAuth server deployment to be stable before test")
		err = verifyOAuthServerDeploymentProxyConfig(ctx, oc, oauthServerProxyConfig)
		o.Expect(err).NotTo(o.HaveOccurred())
	})

	g.AfterEach(func() {
		// Note that we are doing cleanup in a FIFO manner here.
		// This works better in this case as it resets authentication/cluster firstly.
		cleanupErr := removeResources(ctx, cleanups...)

		g.By("Waiting for operators to be stable after test")
		err := operator.WaitForOperatorsToSettle(ctx, oc.AdminConfigClient(), 10)
		o.Expect(cleanupErr).NotTo(o.HaveOccurred())
		o.Expect(err).NotTo(o.HaveOccurred())
	})

	g.It("operator should validate OIDC IdP through component proxy", func() {
		testOIDCIdPThroughComponentProxy(ctx, oc, kcSetup, authProxyComponent.HttpUrl, nil, authProxyComponent)
	})
	g.It("operator should validate OIDC IdP through component proxy with trustedCA", func() {
		testOIDCIdPThroughComponentProxy(ctx, oc, kcSetup, authProxyComponent.HttpsUrl, authProxyComponent.CACertPEM, authProxyComponent)
	})
	g.It("operator should fall back to original configuration on spec.proxy removal", func() {
		testFallbackOnProxyRemoval(ctx, oc, &cleanups, kcSetup, deploySpecAuthProxy(ctx, oc, &cleanups), oauthServerProxyConfig)
	})
	g.It("oauth-server should perform full OIDC login flow through the proxy when auth proxy config is applied", func() {
		testProxyConfigPerformOIDCLogin(ctx, oc, &cleanups, kcSetup, authProxyComponent)
	})
	g.It("oauth-server/operator should hot-reload mounted CA file on change when spec.proxy.trustedCA is set", func() {
		testHotReloadCAFileChange(ctx, oc, &cleanups, kcSetup, deploySpecAuthProxy(ctx, oc, &cleanups))
	})
	g.It("oauth-server should bypass proxy by directly connecting to idp to perform OIDC login flow when spec.proxy.noProxy contains idp", func() {
		testBypassProxyNoProxyHost(ctx, oc, &cleanups, kcSetup, deploySpecAuthProxy(ctx, oc, &cleanups))
	})
})

// deploySpecAuthProxy deploys an authentication proxy used only by the current spec, for specs that
// delete the proxy or rotate its certificates. It is removed with the spec's cleanups.
func deploySpecAuthProxy(ctx context.Context, oc *exutil.CLI, cleanups *[]removalFunc) authproxy.AuthenticationProxyComponent {
	g.GinkgoHelper()
	g.By("Deploying an authentication forward proxy for this spec only")
	authProxy, err := authproxy.DeployAuthProxyComponent(ctx, oc)
	*cleanups = append(*cleanups, func(ctx context.Context) error {
		return authProxy.Delete(ctx, 5*time.Minute)
	})
	o.Expect(err).NotTo(o.HaveOccurred(), "failed to deploy the spec's authentication proxy")
	g.GinkgoWriter.Printf("Spec Authentication Components Proxy: %q\n", authProxy)
	return authProxy
}

func testProxyConfigPerformOIDCLogin(ctx context.Context, oc *exutil.CLI, cleanups *[]removalFunc, kcSetup *keycloakProxySetup, authProxy authproxy.AuthenticationProxyComponent) {
	const namespace, name = "openshift-authentication", "oauth-openshift"
	o.Expect(authProxy.HttpUrl).
		NotTo(o.BeNil(), "authentication proxy component http url shoul be not nil")

	g.By("Setting direct access grant for oauth flow")
	err := enableDirectAccessGrant(kcSetup)
	o.Expect(err).NotTo(o.HaveOccurred(), "direct access grant should be enabled")

	g.By("Setting up Keycloak user/group")
	kcUser, kcPass, err := createKeycloakUserPassword(ctx, oc, cleanups, kcSetup)
	o.Expect(err).NotTo(o.HaveOccurred())

	g.By("Updating Auth Proxy Config")
	deployment, err := oc.AdminKubeClient().AppsV1().
		Deployments(namespace).
		Get(ctx, name, metav1.GetOptions{})
	o.Expect(err).NotTo(o.HaveOccurred())
	generationBeforeProxy := deployment.Generation

	err = updateAuthenticationProxy(ctx, oc, operatorv1.AuthenticationProxyConfig{
		HTTPSProxy: authProxy.HttpUrl.String(),
	})
	o.Expect(err).NotTo(o.HaveOccurred())

	g.By("Waiting for operator to pick up proxy changes and stabilize")
	err = waitForOperatorToPickUpChanges(ctx, oc, "authentication")
	o.Expect(err).NotTo(o.HaveOccurred())

	g.By("Waiting for OAuth server rollout after proxy changes before registering IdP")
	err = waitForDeploymentRollout(ctx, oc, name, namespace, generationBeforeProxy)
	o.Expect(err).NotTo(o.HaveOccurred())

	deployment, err = oc.AdminKubeClient().AppsV1().
		Deployments(namespace).
		Get(ctx, name, metav1.GetOptions{})
	o.Expect(err).NotTo(o.HaveOccurred())
	generationBeforeIdP := deployment.Generation

	g.By("Registering Keycloak as OIDC IdP")
	idpCleanups, err := addKeycloakOIDCIdPForProxy(ctx, oc, kcSetup)
	*cleanups = append(*cleanups, idpCleanups...)
	o.Expect(err).NotTo(o.HaveOccurred())

	g.By("Waiting for operator to pick up IdP changes and stabilize")
	err = waitForOperatorToPickUpChanges(ctx, oc, "authentication")
	o.Expect(err).NotTo(o.HaveOccurred())

	g.By("Waiting for OAuth server rollout after IdP changes")
	err = waitForDeploymentRollout(ctx, oc, name, namespace, generationBeforeIdP)
	o.Expect(err).NotTo(o.HaveOccurred())

	g.By("Verifying oauth-server has HTTPS_PROXY but not HTTP_PROXY")
	err = verifyOAuthServerDeploymentProxyConfig(ctx, oc, authproxy.ProxyConfig{
		HttpProxy:  nil,
		HttpsProxy: authProxy.HttpUrl,
		NoProxy:    authproxy.DefaultNoProxy(),
	})
	o.Expect(err).NotTo(o.HaveOccurred())

	logCutOff := time.Now()

	g.By("Performing full OIDC login flow through component proxy")
	err = assertOIDCLogin(ctx, oc, kcUser, kcPass)
	o.Expect(err).NotTo(o.HaveOccurred(), "OIDC login flow should succeed")

	g.By("Verifying Keycloak traffic from oauth-server went through the authentication proxy")
	issuerURL, err := url.Parse(kcSetup.issuerURL)
	o.Expect(err).NotTo(o.HaveOccurred())
	keycloakHost := issuerURL.Hostname()

	ips, err := getOAuthServerPodIPs(ctx, oc)
	o.Expect(err).NotTo(o.HaveOccurred(), "should be able to get oauth server pod ips")
	err = authProxy.WaitForProxyTrafficFromTo(ctx, ips, keycloakHost, logCutOff, 5*time.Minute)
	o.Expect(err).NotTo(o.HaveOccurred())
}

func testHotReloadCAFileChange(ctx context.Context, oc *exutil.CLI, cleanups *[]removalFunc, kcSetup *keycloakProxySetup, authProxy authproxy.AuthenticationProxyComponent) {
	const namespace, name = "openshift-authentication", "oauth-openshift"
	o.Expect(authProxy.HttpsUrl).
		NotTo(o.BeNil(), "authentication proxy component https url shoul be not nil")

	g.By("Setting direct access grant for oauth flow")
	err := enableDirectAccessGrant(kcSetup)
	o.Expect(err).NotTo(o.HaveOccurred(), "direct access grant should be enabled")

	g.By("Setting up Keycloak user/group")
	kcUser, kcPass, err := createKeycloakUserPassword(ctx, oc, cleanups, kcSetup)
	o.Expect(err).NotTo(o.HaveOccurred())
	kubeClient := oc.AdminKubeClient()

	g.By("Creating trustedCA ConfigMap in openshift-config")
	configMapName, cmCleanup, err := createTrustedCAConfigMap(ctx, oc, authProxy.CACertPEM)
	*cleanups = append(*cleanups, cmCleanup)
	o.Expect(err).NotTo(o.HaveOccurred())

	g.By("Setting component-scoped proxy with trustedCA")
	deployment, err := kubeClient.AppsV1().Deployments(namespace).Get(ctx, name, metav1.GetOptions{})
	o.Expect(err).NotTo(o.HaveOccurred())
	generationBeforeProxy := deployment.Generation

	err = updateAuthenticationProxy(ctx, oc, operatorv1.AuthenticationProxyConfig{
		HTTPSProxy: authProxy.HttpsUrl.String(),
		TrustedCA: operatorv1.AuthenticationConfigMapReference{
			Name: configMapName,
		},
	})
	o.Expect(err).NotTo(o.HaveOccurred())

	g.By("Waiting for operator to pick up proxy and trustedCA changes and stabilize")
	err = waitForOperatorToPickUpChanges(ctx, oc, "authentication")
	o.Expect(err).NotTo(o.HaveOccurred())

	g.By("Waiting for OAuth server rollout after proxy changes before registering IdP")
	err = waitForDeploymentRollout(ctx, oc, name, namespace, generationBeforeProxy)
	o.Expect(err).NotTo(o.HaveOccurred())

	deployment, err = kubeClient.AppsV1().Deployments(namespace).Get(ctx, name, metav1.GetOptions{})
	o.Expect(err).NotTo(o.HaveOccurred())
	generationBeforeIdP := deployment.Generation

	g.By("Registering Keycloak as OIDC IdP")
	idpCleanups, err := addKeycloakOIDCIdPForProxy(ctx, oc, kcSetup)
	*cleanups = append(*cleanups, idpCleanups...)
	o.Expect(err).NotTo(o.HaveOccurred())

	g.By("Waiting for operator to pick up IdP changes and stabilize")
	err = waitForOperatorToPickUpChanges(ctx, oc, "authentication")
	o.Expect(err).NotTo(o.HaveOccurred())

	g.By("Waiting for OAuth server rollout after IdP changes")
	err = waitForDeploymentRollout(ctx, oc, name, namespace, generationBeforeIdP)
	o.Expect(err).NotTo(o.HaveOccurred())

	g.By("Verifying trustedCA ConfigMap is synced to openshift-authentication namespace")
	err = verifyTrustedCAConfigMapSynced(ctx, oc)
	o.Expect(err).NotTo(o.HaveOccurred())

	logCutOff := time.Now()

	g.By("Verifying OIDC login works after setting proxy with trustedCA")
	err = assertOIDCLogin(ctx, oc, kcUser, kcPass)
	o.Expect(err).NotTo(o.HaveOccurred(), "OIDC login flow should succeed")

	g.By("Verifying Keycloak traffic from oauth-server went through the authentication proxy")
	issuerURL, err := url.Parse(kcSetup.issuerURL)
	o.Expect(err).NotTo(o.HaveOccurred())
	keycloakHost := issuerURL.Hostname()

	ips, err := getOAuthServerPodIPs(ctx, oc)
	o.Expect(err).NotTo(o.HaveOccurred(), "should be able to get oauth server pod ips")
	err = authProxy.WaitForProxyTrafficFromTo(ctx, ips, keycloakHost, logCutOff, 5*time.Minute)
	o.Expect(err).NotTo(o.HaveOccurred())

	g.By("Recording Deployment generation before CA rotation")
	deployment, err = kubeClient.AppsV1().Deployments(namespace).Get(ctx, name, metav1.GetOptions{})
	o.Expect(err).NotTo(o.HaveOccurred())
	generationBefore := deployment.Generation

	g.By("Rotating CA: generating new CA and server cert")
	newCACertPEM, err := authProxy.RotateProxyCertificates(ctx)
	o.Expect(err).
		NotTo(o.HaveOccurred(), "authentication proxy component certificates rotation should not fail")

	g.By("Updating trustedCA ConfigMap with new CA")
	cm, err := kubeClient.CoreV1().ConfigMaps("openshift-config").Get(ctx, configMapName, metav1.GetOptions{})
	o.Expect(err).NotTo(o.HaveOccurred())
	cm.Data["ca-bundle.crt"] = string(newCACertPEM)
	_, err = kubeClient.CoreV1().ConfigMaps("openshift-config").Update(ctx, cm, metav1.UpdateOptions{})
	o.Expect(err).NotTo(o.HaveOccurred())

	oauthServerPodList, err := kubeClient.CoreV1().
		Pods(namespace).
		List(ctx, metav1.ListOptions{LabelSelector: "app=oauth-openshift"})
	o.Expect(err).NotTo(o.HaveOccurred())
	o.Expect(oauthServerPodList.Items).NotTo(o.BeEmpty())

	g.By("Waiting for oauth-server pods to pick up the new CA file")
	// https://github.com/openshift/cluster-authentication-operator/blob/master/
	// pkg/controllers/configobservation/oauth/observe_proxy_trusted_ca.go#L15
	caFilePath := "/var/config/system/configmaps/v4-0-config-system-auth-proxy-ca/ca-bundle.crt"

	err = wait.PollUntilContextTimeout(ctx, 10*time.Second, 5*time.Minute, true, func(ctx context.Context) (bool, error) {
		for _, pod := range oauthServerPodList.Items {
			success, err := podFileContentMatches(oc, pod, name, caFilePath, newCACertPEM)
			if success {
				continue
			}
			return false, err
		}
		return true, nil
	})
	o.Expect(err).NotTo(o.HaveOccurred(), "oauth-server pods should have picked up the new CA file")

	g.By("Logging user out for next login")
	err = deleteOIDCUserAndIdentities(ctx, oc, kcUser)
	o.Expect(err).ToNot(o.HaveOccurred(), "user and identity should have been deleted")

	g.By("Verifying OIDC login works after CA rotation")
	err = assertOIDCLogin(ctx, oc, kcUser, kcPass)
	o.Expect(err).NotTo(o.HaveOccurred(), "OIDC login flow should succeed")

	g.By("Verifying oauth-openshift Deployment was not updated after CA rotation")
	deployment, err = kubeClient.AppsV1().Deployments(namespace).Get(ctx, name, metav1.GetOptions{})
	o.Expect(err).NotTo(o.HaveOccurred())
	o.Expect(deployment.Generation).To(o.Equal(generationBefore), "oauth-openshift Deployment should not have been updated after CA file change")

	g.By("Verifying operator re-syncs promptly after trustedCA ConfigMap update")
	err = operator.WaitForOperatorsToSettle(ctx, oc.AdminConfigClient(), 1)
	o.Expect(err).NotTo(o.HaveOccurred())
}

func testBypassProxyNoProxyHost(ctx context.Context, oc *exutil.CLI, cleanups *[]removalFunc, kcSetup *keycloakProxySetup, authProxy authproxy.AuthenticationProxyComponent) {
	const namespace, name = "openshift-authentication", "oauth-openshift"
	o.Expect(authProxy.HttpUrl).
		NotTo(o.BeNil(), "authentication proxy component http url shoul be not nil")

	o.Expect(authProxy.HttpsUrl).
		NotTo(o.BeNil(), "authentication proxy component https url shoul be not nil")

	g.By("Setting direct access grant for oauth flow")
	err := enableDirectAccessGrant(kcSetup)
	o.Expect(err).
		NotTo(o.HaveOccurred(), "direct access grant should be enabled")

	g.By("Setting up Keycloak user/group")
	kcUser, kcPass, err := createKeycloakUserPassword(ctx, oc, cleanups, kcSetup)
	o.Expect(err).NotTo(o.HaveOccurred())
	issuerURL, err := url.Parse(kcSetup.issuerURL)
	o.Expect(err).NotTo(o.HaveOccurred())

	g.By("Creating trustedCA ConfigMap in openshift-config")
	configMapName, cmCleanup, err := createTrustedCAConfigMap(ctx, oc, authProxy.CACertPEM)
	*cleanups = append(*cleanups, cmCleanup)
	o.Expect(err).NotTo(o.HaveOccurred())

	keycloakHost := issuerURL.Hostname()
	g.By("Setting component-scoped proxy with noProxy")
	deployment, err := oc.AdminKubeClient().AppsV1().Deployments(namespace).Get(ctx, name, metav1.GetOptions{})
	o.Expect(err).NotTo(o.HaveOccurred())
	generationBeforeProxy := deployment.Generation

	err = updateAuthenticationProxy(ctx, oc, operatorv1.AuthenticationProxyConfig{
		HTTPProxy:  authProxy.HttpUrl.String(),
		HTTPSProxy: authProxy.HttpsUrl.String(),
		TrustedCA: operatorv1.AuthenticationConfigMapReference{
			Name: configMapName,
		},
		NoProxy: []string{keycloakHost},
	})
	o.Expect(err).NotTo(o.HaveOccurred())

	g.By("Waiting for operator to pick up proxy changes and stabilize")
	err = waitForOperatorToPickUpChanges(ctx, oc, "authentication")
	o.Expect(err).NotTo(o.HaveOccurred())

	g.By("Waiting for OAuth server rollout after proxy changes before registering IdP")
	err = waitForDeploymentRollout(ctx, oc, name, namespace, generationBeforeProxy)
	o.Expect(err).NotTo(o.HaveOccurred())

	deployment, err = oc.AdminKubeClient().AppsV1().Deployments(namespace).Get(ctx, name, metav1.GetOptions{})
	o.Expect(err).NotTo(o.HaveOccurred())
	generationBeforeIdP := deployment.Generation

	g.By("Registering Keycloak as OIDC IdP")
	idpCleanups, err := addKeycloakOIDCIdPForProxy(ctx, oc, kcSetup)
	*cleanups = append(*cleanups, idpCleanups...)
	o.Expect(err).NotTo(o.HaveOccurred())

	g.By("Waiting for operator to pick up IdP changes and stabilize")
	err = waitForOperatorToPickUpChanges(ctx, oc, "authentication")
	o.Expect(err).NotTo(o.HaveOccurred())

	g.By("Waiting for OAuth server rollout after IdP changes")
	err = waitForDeploymentRollout(ctx, oc, name, namespace, generationBeforeIdP)
	o.Expect(err).NotTo(o.HaveOccurred())

	g.By("Verifying oauth-server has HTTP_PROXY, HTTPS_PROXY, and NO_PROXY with custom entry")
	err = verifyOAuthServerDeploymentProxyConfig(ctx, oc, authproxy.ProxyConfig{
		HttpProxy:  authProxy.HttpUrl,
		HttpsProxy: authProxy.HttpsUrl,
		NoProxy:    authproxy.DefaultNoProxy().Insert(keycloakHost),
		CACertPEM:  authProxy.CACertPEM,
	})
	o.Expect(err).NotTo(o.HaveOccurred())

	g.By("Deleting authentication proxy component to prove noProxy bypasses it")
	err = authProxy.Delete(ctx, 5*time.Minute)
	o.Expect(err).NotTo(o.HaveOccurred())

	g.By("Verifying OIDC login works after setting proxy with noProxy")
	err = assertOIDCLogin(ctx, oc, kcUser, kcPass)
	o.Expect(err).NotTo(o.HaveOccurred(), "OIDC login flow should succeed")
}

func testOIDCIdPThroughComponentProxy(ctx context.Context, oc *exutil.CLI, kcSetup *keycloakProxySetup,
	proxyURL *url.URL, proxyCACert []byte, authProxy authproxy.AuthenticationProxyComponent) {
	const namespace, name = "openshift-authentication", "oauth-openshift"
	o.Expect(proxyURL).
		NotTo(o.BeNil(), "authentication proxy component url should be not nil")
	withTrustedCA := len(proxyCACert) > 0

	var trustedCAConfigMapName string
	if withTrustedCA {
		g.By("Creating trustedCA ConfigMap in openshift-config")
		cmName, cmCleanup, err := createTrustedCAConfigMap(ctx, oc, proxyCACert)
		g.DeferCleanup(cmCleanup)
		o.Expect(err).NotTo(o.HaveOccurred())
		trustedCAConfigMapName = cmName
	}

	proxyTrafficStart := time.Now()

	deployment, err := oc.AdminKubeClient().AppsV1().Deployments(namespace).Get(ctx, name, metav1.GetOptions{})
	o.Expect(err).NotTo(o.HaveOccurred())
	generationBeforeProxy := deployment.Generation

	g.By("Setting component-scoped proxy")
	proxyConfig := operatorv1.AuthenticationProxyConfig{
		HTTPSProxy: proxyURL.String(),
	}
	if withTrustedCA {
		proxyConfig.TrustedCA = operatorv1.AuthenticationConfigMapReference{Name: trustedCAConfigMapName}
	}
	err = updateAuthenticationProxy(ctx, oc, proxyConfig)
	o.Expect(err).NotTo(o.HaveOccurred())

	g.By("Waiting for operator to pick up proxy changes and stabilize")
	err = waitForOperatorToPickUpChanges(ctx, oc, "authentication")
	o.Expect(err).NotTo(o.HaveOccurred())

	g.By("Waiting for OAuth server rollout after proxy changes before registering IdP")
	err = waitForDeploymentRollout(ctx, oc, name, namespace, generationBeforeProxy)
	o.Expect(err).NotTo(o.HaveOccurred())

	if withTrustedCA {
		g.By("Waiting for trustedCA ConfigMap to be synced before registering IdP")
		err = verifyTrustedCAConfigMapSynced(ctx, oc)
		o.Expect(err).NotTo(o.HaveOccurred())
	}

	deployment, err = oc.AdminKubeClient().AppsV1().Deployments(namespace).Get(ctx, name, metav1.GetOptions{})
	o.Expect(err).NotTo(o.HaveOccurred())
	generationBeforeIdP := deployment.Generation

	g.By("Registering Keycloak as OIDC IdP (operator discovers it through the proxy)")
	idpCleanups, err := addKeycloakOIDCIdPForProxy(ctx, oc, kcSetup)
	g.DeferCleanup(func() {
		_ = removeResources(ctx, idpCleanups...)
	})
	o.Expect(err).NotTo(o.HaveOccurred())

	g.By("Waiting for operator to pick up IdP changes and stabilize")
	err = waitForOperatorToPickUpChanges(ctx, oc, "authentication")
	o.Expect(err).NotTo(o.HaveOccurred())

	g.By("Waiting for OAuth server rollout after IdP changes")
	err = waitForDeploymentRollout(ctx, oc, name, namespace, generationBeforeIdP)
	o.Expect(err).NotTo(o.HaveOccurred())

	g.By("Verifying OAuth server deployment has proxy env vars and trustedCA volume/mount")
	authProxyConfig := authproxy.ProxyConfig{
		HttpProxy:  nil,
		HttpsProxy: proxyURL,
		NoProxy:    authproxy.DefaultNoProxy(),
		CACertPEM:  proxyCACert,
	}
	err = verifyOAuthServerDeploymentProxyConfig(ctx, oc, authProxyConfig)
	o.Expect(err).NotTo(o.HaveOccurred())

	g.By("Looking up operator pod IP")
	operatorPods, err := oc.AdminKubeClient().CoreV1().Pods("openshift-authentication-operator").List(ctx, metav1.ListOptions{
		LabelSelector: "app=authentication-operator",
	})
	o.Expect(err).NotTo(o.HaveOccurred())
	o.Expect(operatorPods.Items).NotTo(o.BeEmpty())
	operatorIP := operatorPods.Items[0].Status.PodIP
	o.Expect(operatorIP).NotTo(o.BeEmpty())

	g.By("Verifying operator traffic went through the authentication proxy")
	issuerUrl, err := url.Parse(kcSetup.issuerURL)
	o.Expect(err).NotTo(o.HaveOccurred())
	err = authProxy.WaitForProxyTrafficFromTo(ctx, []string{operatorIP}, issuerUrl.Hostname(), proxyTrafficStart, 5*time.Minute)
	o.Expect(err).NotTo(o.HaveOccurred())
}

func testFallbackOnProxyRemoval(ctx context.Context, oc *exutil.CLI,
	cleanups *[]removalFunc, kcSetup *keycloakProxySetup, authProxy authproxy.AuthenticationProxyComponent, oauthServerProxyConfig authproxy.ProxyConfig) {
	const namespace, name = "openshift-authentication", "oauth-openshift"
	o.Expect(authProxy.HttpUrl).
		NotTo(o.BeNil(), "authentication proxy component http url should be not nil")

	g.By("Setting direct access grant for oauth flow")
	err := enableDirectAccessGrant(kcSetup)
	o.Expect(err).NotTo(o.HaveOccurred(), "direct access grant should be enabled")

	g.By("Setting up Keycloak user/group")
	kcUser, kcPass, err := createKeycloakUserPassword(ctx, oc, cleanups, kcSetup)
	o.Expect(err).NotTo(o.HaveOccurred())

	deployment, err := oc.AdminKubeClient().AppsV1().Deployments("openshift-authentication").Get(ctx, "oauth-openshift", metav1.GetOptions{})
	o.Expect(err).NotTo(o.HaveOccurred())
	generationBeforeProxy := deployment.Generation

	g.By("Setting component-scoped proxy")
	err = updateAuthenticationProxy(ctx, oc, operatorv1.AuthenticationProxyConfig{
		HTTPSProxy: authProxy.HttpUrl.String(),
	})
	o.Expect(err).NotTo(o.HaveOccurred())

	g.By("Waiting for operator to pick up proxy changes and stabilize")
	err = waitForOperatorToPickUpChanges(ctx, oc, "authentication")
	o.Expect(err).NotTo(o.HaveOccurred())

	g.By("Waiting for OAuth server rollout after proxy changes before registering IdP")
	err = waitForDeploymentRollout(ctx, oc, name, namespace, generationBeforeProxy)
	o.Expect(err).NotTo(o.HaveOccurred())

	deployment, err = oc.AdminKubeClient().AppsV1().Deployments("openshift-authentication").Get(ctx, "oauth-openshift", metav1.GetOptions{})
	o.Expect(err).NotTo(o.HaveOccurred())
	generationBeforeIdP := deployment.Generation

	g.By("Registering Keycloak as OIDC IdP")
	idpCleanups, err := addKeycloakOIDCIdPForProxy(ctx, oc, kcSetup)
	g.DeferCleanup(func() {
		_ = removeResources(ctx, idpCleanups...)
	})
	o.Expect(err).NotTo(o.HaveOccurred())

	g.By("Waiting for operator to pick up IdP changes and stabilize")
	err = waitForOperatorToPickUpChanges(ctx, oc, "authentication")
	o.Expect(err).NotTo(o.HaveOccurred())

	g.By("Waiting for OAuth server rollout after IdP changes")
	err = waitForDeploymentRollout(ctx, oc, name, namespace, generationBeforeIdP)
	o.Expect(err).NotTo(o.HaveOccurred())

	deployment, err = oc.AdminKubeClient().AppsV1().Deployments("openshift-authentication").Get(ctx, "oauth-openshift", metav1.GetOptions{})
	o.Expect(err).NotTo(o.HaveOccurred())
	generationBeforeProxyRemoval := deployment.Generation

	g.By("Removing spec.proxy from Authentication CR")
	err = updateAuthenticationProxy(ctx, oc, operatorv1.AuthenticationProxyConfig{})
	o.Expect(err).NotTo(o.HaveOccurred())

	g.By("Waiting for operator to pick up proxy removal and stabilize")
	err = waitForOperatorToPickUpChanges(ctx, oc, "authentication")
	o.Expect(err).NotTo(o.HaveOccurred())

	g.By("Waiting for OAuth server rollout after proxy removal")
	err = waitForDeploymentRollout(ctx, oc, name, namespace, generationBeforeProxyRemoval)
	o.Expect(err).NotTo(o.HaveOccurred())

	g.By("Verifying proxy env vars are no longer set on OAuth server deployment")

	err = verifyOAuthServerDeploymentProxyConfig(ctx, oc, oauthServerProxyConfig)
	o.Expect(err).NotTo(o.HaveOccurred())

	g.By("Deleting the authentication proxy to prove the operator no longer routes through it")
	err = authProxy.Delete(ctx, 5*time.Minute)
	o.Expect(err).NotTo(o.HaveOccurred())

	g.By("Waiting for operator to remain stable after authentication proxy deletion")
	err = operator.WaitForOperatorsToSettle(ctx, oc.AdminConfigClient(), 10)
	o.Expect(err).NotTo(o.HaveOccurred())

	g.By("Verifying OIDC login succeeds after authentication proxy deletion and proxy removal")
	err = assertOIDCLogin(ctx, oc, kcUser, kcPass)
	o.Expect(err).NotTo(o.HaveOccurred(), "OIDC login flow should succeed without the proxy")
}

// createKeycloakUserPassword creates a Keycloak user for the login flows. The user is
// placed in a group so the "groups" claim the IdP asks for is non-empty, keeping the
// oauth-server's claim retrieval from Keycloak part of the traffic the proxy must carry.
func createKeycloakUserPassword(ctx context.Context, oc *exutil.CLI, cleanups *[]removalFunc, kcSetup *keycloakProxySetup) (kcUser, kcPass string, err error) {
	g.GinkgoHelper()
	testID := rand.String(8)

	kcGroup := fmt.Sprintf("e2e-proxy-kc-group-%s", testID)
	kcUser = fmt.Sprintf("e2e-proxy-kc-user-%s", testID)
	kcPass = fmt.Sprintf("e2e-proxy-kc-pass-%s", testID)

	cleanup, err := newComponentProxyUserCleanup(ctx, oc.AdminUserClient().UserV1(), kcSetup.idpName, kcUser, kcGroup)
	if err != nil {
		return "", "", err
	}
	*cleanups = append(*cleanups, cleanup)

	if err := kcSetup.client.CreateGroup(kcGroup); err != nil {
		return "", "", fmt.Errorf("unable to create group %q: %v", kcGroup, err)
	}

	if err := kcSetup.client.CreateUser(kcUser, kcPass, kcGroup); err != nil {
		return "", "", fmt.Errorf("unable to create user %q: %v", kcUser, err)
	}

	return kcUser, kcPass, nil
}

func assertOIDCLogin(ctx context.Context, oc *exutil.CLI, username, password string) error {
	g.GinkgoHelper()

	kubeConfig := oc.AdminConfig()

	routeClient := oc.AdminRouteClient()
	route, err := routeClient.RouteV1().Routes("openshift-authentication").Get(ctx, "oauth-openshift", metav1.GetOptions{})
	o.Expect(err).NotTo(o.HaveOccurred(), "should be able to get the OAuth server route")
	oauthServerURL := fmt.Sprintf("https://%s", route.Spec.Host)

	err = wait.PollUntilContextTimeout(ctx, 10*time.Second, 5*time.Minute, true, func(ctx context.Context) (bool, error) {
		tokenOpts := tokenrequest.NewRequestTokenOptions(rest.CopyConfig(kubeConfig), false)
		tokenOpts, err := tokenOpts.WithChallengeHandlers(
			challengehandlers.NewBasicChallengeHandler(oauthServerURL, "", nil, io.Discard, nil, username, password),
		)
		if err != nil {
			g.GinkgoWriter.Printf("failed to create challenge handler: %v", err)
			return false, nil
		}

		token, err := tokenOpts.RequestToken()
		if err != nil {
			g.GinkgoWriter.Printf("failed to request token: %v", err)
			return false, nil
		}
		if token == "" {
			g.GinkgoWriter.Print("received empty token")
			return false, nil
		}

		tokenConfig := rest.AnonymousClientConfig(kubeConfig)
		tokenConfig.BearerToken = token
		tokenKubeClient, err := kubernetes.NewForConfig(tokenConfig)
		if err != nil {
			g.GinkgoWriter.Printf("failed to create kube client with token: %v", err)
			return false, nil
		}

		ssr, err := tokenKubeClient.AuthenticationV1().SelfSubjectReviews().Create(ctx, &authnv1.SelfSubjectReview{}, metav1.CreateOptions{})
		if err != nil {
			g.GinkgoWriter.Printf("failed to create SelfSubjectReview: %v", err)
			return false, nil
		}

		if ssr.Status.UserInfo.Username != username {
			g.GinkgoWriter.Printf("expected username %q, got %q", username, ssr.Status.UserInfo.Username)
			return false, nil
		}

		return true, nil
	})
	return err
}

func deleteOIDCUserAndIdentities(ctx context.Context, oc *exutil.CLI, username string) error {
	g.GinkgoHelper()
	userClient := oc.AdminUserClient().UserV1()

	user, err := userClient.Users().Get(ctx, username, metav1.GetOptions{})
	if err != nil {
		return fmt.Errorf("failed to get user %q: %v", username, err)
	}

	for _, identity := range user.Identities {
		err = userClient.Identities().Delete(ctx, identity, metav1.DeleteOptions{})
		if err != nil {
			return fmt.Errorf("unable to delete identity %q: %v", identity, err)
		}
	}

	err = userClient.Users().Delete(ctx, username, metav1.DeleteOptions{})
	if err != nil {
		return fmt.Errorf("unable to delete user %q: %v", username, err)
	}
	return err
}

func getOAuthServerPodIPs(ctx context.Context, oc *exutil.CLI) ([]string, error) {
	g.GinkgoHelper()
	oauthPods, err := oc.AdminKubeClient().CoreV1().Pods("openshift-authentication").List(ctx, metav1.ListOptions{LabelSelector: "app=oauth-openshift"})
	if err != nil {
		return nil, err
	}
	if len(oauthPods.Items) < 1 {
		return nil, fmt.Errorf("the number of oauth server pods should be greater than zero")
	}
	var ips []string
	for _, p := range oauthPods.Items {
		ips = append(ips, p.Status.PodIP)
	}
	return ips, nil
}

func enableDirectAccessGrant(kcSetup *keycloakProxySetup) error {
	g.GinkgoHelper()
	kcClient, err := kcSetup.client.GetClientByClientID(kcSetup.clientID)
	if err != nil {
		return fmt.Errorf("unable to get client %q: %v", kcSetup.clientID, err)
	}
	err = kcSetup.client.UpdateClientRaw(kcClient.ID, map[string]any{
		"directAccessGrantsEnabled": true,
	})
	if err != nil {
		return fmt.Errorf("unable to enable direct access grant: %v", err)
	}
	return nil
}

func podFileContentMatches(oc *exutil.CLI, pod v1.Pod, container, caFilePath string, newCACertPEM []byte) (bool, error) {
	g.GinkgoHelper()
	output, execErr := oc.AsAdmin().Run("exec").Args(
		"-n", pod.Namespace,
		pod.Name,
		"-c", container,
		"--", "cat", caFilePath,
	).Output()
	if execErr != nil {
		g.GinkgoWriter.Printf("failed to read CA file from pod %s/%s: %v\n", pod.Namespace, pod.Name, execErr)
		return false, execErr
	}
	if !strings.Contains(strings.TrimSpace(output), strings.TrimSpace(string(newCACertPEM))) {
		return false, nil
	}
	return true, nil
}
