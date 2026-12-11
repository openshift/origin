package authentication

import (
	"context"
	"fmt"
	"reflect"
	"strings"
	"time"

	g "github.com/onsi/ginkgo/v2"
	configv1 "github.com/openshift/api/config/v1"
	operatorv1 "github.com/openshift/api/operator/v1"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/errors"
	"k8s.io/apimachinery/pkg/util/rand"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/util/retry"
	"k8s.io/utils/ptr"

	"github.com/openshift/origin/test/extended/authentication/authproxy"
	operatorwait "github.com/openshift/origin/test/extended/authentication/operatorwait"
	exutil "github.com/openshift/origin/test/extended/util"
)

const componentProxyCAConfigMapName = "v4-0-config-system-auth-proxy-ca"

// saveAndRestoreAuthState snapshots the proxy and identity providers changed by
// these tests, returning a cleanup function that restores them without replacing
// operator-owned configuration. If either changed, it waits for stabilization.
// The returned proxy snapshot lets callers assert a clean starting state.
func saveAndRestoreAuthState(ctx context.Context, oc *exutil.CLI) (originalProxy operatorv1.AuthenticationProxyConfig, cleanup removalFunc, err error) {
	operatorClient := oc.AdminOperatorClient()
	oauthClient := oc.AdminConfigClient().ConfigV1().OAuths()

	auth, err := operatorClient.OperatorV1().Authentications().Get(ctx, "cluster", metav1.GetOptions{})
	if err != nil {
		return operatorv1.AuthenticationProxyConfig{}, nil, fmt.Errorf("getting authentication/cluster: %w", err)
	}
	originalProxy = auth.Spec.DeepCopy().Proxy

	oauth, err := oauthClient.Get(ctx, "cluster", metav1.GetOptions{})
	if err != nil {
		return operatorv1.AuthenticationProxyConfig{}, nil, fmt.Errorf("getting oauth/cluster: %w", err)
	}
	originalIdentityProviders := oauth.Spec.DeepCopy().IdentityProviders

	return originalProxy, func(ctx context.Context) error {
		var changed bool
		var errs []error

		g.GinkgoWriter.Println("cleanup: restoring authentication/cluster")
		if err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
			fresh, err := operatorClient.OperatorV1().Authentications().Get(ctx, "cluster", metav1.GetOptions{})
			if err != nil {
				return err
			}
			if reflect.DeepEqual(fresh.Spec.Proxy, originalProxy) {
				return nil
			}
			changed = true
			fresh.Spec.Proxy = originalProxy
			_, err = operatorClient.OperatorV1().Authentications().Update(ctx, fresh, metav1.UpdateOptions{})
			return err
		}); err != nil {
			errs = append(errs, fmt.Errorf("restoring authentication/cluster: %w", err))
		}

		g.GinkgoWriter.Println("cleanup: restoring oauth/cluster")
		if err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
			fresh, err := oauthClient.Get(ctx, "cluster", metav1.GetOptions{})
			if err != nil {
				return err
			}
			if reflect.DeepEqual(fresh.Spec.IdentityProviders, originalIdentityProviders) {
				return nil
			}
			changed = true
			fresh.Spec.IdentityProviders = originalIdentityProviders
			_, err = oauthClient.Update(ctx, fresh, metav1.UpdateOptions{})
			return err
		}); err != nil {
			errs = append(errs, fmt.Errorf("restoring oauth/cluster: %w", err))
		}

		// Both restores are attempted regardless of the other's outcome, so a failed
		// proxy restore cannot mask a pending identity-provider restore behind an early
		// return.
		if changed {
			g.GinkgoWriter.Println("cleanup: waiting for operator to stabilize")
			if err := operatorwait.WaitForOperatorToPickUpChanges(ctx, oc, "authentication"); err != nil {
				errs = append(errs, fmt.Errorf("operator did not recover after restore: %w", err))
			}
		}

		return errors.FilterOut(errors.NewAggregate(errs), apierrors.IsNotFound)
	}, nil
}

func createTrustedCAConfigMap(ctx context.Context, oc *exutil.CLI, caCertPEM []byte) (string, removalFunc, error) {
	const configMapName = "e2e-proxy-trusted-ca"
	kubeClient := oc.AdminKubeClient()
	_, err := kubeClient.CoreV1().ConfigMaps("openshift-config").Create(ctx, &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{
			Name:   configMapName,
			Labels: authproxy.ComponentProxyTestLabels(),
		},
		Data: map[string]string{
			"ca-bundle.crt": string(caCertPEM),
		},
	}, metav1.CreateOptions{})
	if err != nil {
		return "", nil, fmt.Errorf("failed to create trusted CA configmap \"openshift-config/%s\": %w", configMapName, err)
	}

	return configMapName, func(ctx context.Context) error {
		g.GinkgoWriter.Println("cleanup: removing trustedCA configmap")
		if err := kubeClient.CoreV1().ConfigMaps("openshift-config").Delete(ctx, configMapName, metav1.DeleteOptions{}); err != nil {
			g.GinkgoWriter.Printf("failed to clean up configmap \"openshift-config/%s\": %v\n", configMapName, err)
		}
		return nil
	}, nil
}

// keycloakProxySetup holds the results of deploying Keycloak for proxy tests,
// before the IdP is registered in OpenShift.
type keycloakProxySetup struct {
	client       *keycloakClient
	idpName      string
	namespace    string
	clientID     string
	clientSecret string
	issuerURL    string
}

func deployKeycloakForProxy(ctx context.Context, oc *exutil.CLI) (*keycloakProxySetup, []removalFunc, error) {
	namespace := fmt.Sprintf("e2e-proxy-kc-%s", rand.String(8))
	cleanups, err := deployKeycloak(ctx, oc, namespace, g.GinkgoLogr)
	if err != nil {
		return nil, cleanups, fmt.Errorf("deploying keycloak: %w", err)
	}

	setup := &keycloakProxySetup{
		idpName:   fmt.Sprintf("keycloak-proxy-test-%s", namespace),
		namespace: namespace,
	}

	// Use the route for admin API calls (the test runner may be external).
	routeURL, err := admittedURLForRoute(ctx, oc, keycloakResourceName, namespace)
	if err != nil {
		return nil, cleanups, fmt.Errorf("getting keycloak route URL: %w", err)
	}

	kcClient, err := keycloakClientFor(routeURL)
	if err != nil {
		return nil, cleanups, fmt.Errorf("creating keycloak client: %w", err)
	}
	setup.client = kcClient
	setup.issuerURL = routeURL + "/realms/master"

	err = wait.PollUntilContextTimeout(ctx, 5*time.Second, 5*time.Minute, true, func(ctx context.Context) (bool, error) {
		err := kcClient.Authenticate("admin-cli", keycloakAdminUsername, keycloakAdminPassword)
		if err != nil {
			g.GinkgoWriter.Printf("failed to authenticate to Keycloak: %v\n", err)
			return false, nil
		}
		return true, nil
	})
	if err != nil {
		return nil, cleanups, fmt.Errorf("authenticating to keycloak: %w", err)
	}

	clientList, err := kcClient.ListClients()
	if err != nil {
		return nil, cleanups, fmt.Errorf("listing keycloak clients: %w", err)
	}

	var adminClientID, passwdClientID string
	for _, c := range clientList {
		if c.ClientID == "admin-cli" {
			adminClientID = c.ID
		} else if len(c.RedirectURIs) > 0 {
			passwdClientID = c.ID
			setup.clientID = c.ClientID
		}
		if len(passwdClientID) > 0 && len(adminClientID) > 0 {
			break
		}
	}

	if adminClientID == "" {
		return nil, cleanups, fmt.Errorf("admin-cli client not found in keycloak")
	}
	if passwdClientID == "" {
		return nil, cleanups, fmt.Errorf("password-grant client (with redirectUris) not found in keycloak")
	}

	// Extend admin-cli token lifetime to 30 minutes so the token doesn't
	// expire during subsequent Keycloak API calls.
	err = wait.PollUntilContextTimeout(ctx, 5*time.Second, 5*time.Minute, true, func(ctx context.Context) (bool, error) {
		err := kcClient.UpdateClientAccessTokenTimeout(adminClientID, 60*30)
		if err != nil {
			g.GinkgoWriter.Printf("failed to update client access token timeout: %v, retrying\n", err)
			if authErr := kcClient.Authenticate("admin-cli", keycloakAdminUsername, keycloakAdminPassword); authErr != nil {
				g.GinkgoWriter.Printf("failed to re-authenticate: %v\n", authErr)
			}
			return false, nil
		}
		return true, nil
	})
	if err != nil {
		return nil, cleanups, fmt.Errorf("updating admin-cli access token timeout: %w", err)
	}

	err = kcClient.Authenticate("admin-cli", keycloakAdminUsername, keycloakAdminPassword)
	if err != nil {
		return nil, cleanups, fmt.Errorf("re-authenticating to keycloak: %w", err)
	}

	// Regenerate the client secret so we have a known value to pass to the
	// OAuth IdP configuration — the initial secret is auto-generated by Keycloak.
	err = wait.PollUntilContextTimeout(ctx, 5*time.Second, 5*time.Minute, true, func(ctx context.Context) (bool, error) {
		var err error
		setup.clientSecret, err = kcClient.RegenerateClientSecret(passwdClientID)
		if err != nil {
			g.GinkgoWriter.Printf("failed to regenerate client secret: %v, retrying\n", err)
			if authErr := kcClient.Authenticate("admin-cli", keycloakAdminUsername, keycloakAdminPassword); authErr != nil {
				g.GinkgoWriter.Printf("failed to re-authenticate: %v\n", authErr)
			}
			return false, nil
		}
		return true, nil
	})
	if err != nil {
		return nil, cleanups, fmt.Errorf("regenerating client secret: %w", err)
	}

	err = wait.PollUntilContextTimeout(ctx, 5*time.Second, 5*time.Minute, true, func(ctx context.Context) (bool, error) {
		err := kcClient.CreateClientGroupMapper(passwdClientID, "test-groups-mapper", "groups")
		if err != nil {
			g.GinkgoWriter.Printf("failed to create client group mapper: %v, retrying\n", err)
			if authErr := kcClient.Authenticate("admin-cli", keycloakAdminUsername, keycloakAdminPassword); authErr != nil {
				g.GinkgoWriter.Printf("failed to re-authenticate: %v\n", authErr)
			}
			return false, nil
		}
		return true, nil
	})
	if err != nil {
		return nil, cleanups, fmt.Errorf("creating client group mapper: %w", err)
	}

	return setup, cleanups, nil
}

func addKeycloakOIDCIdPForProxy(ctx context.Context, oc *exutil.CLI, setup *keycloakProxySetup) ([]removalFunc, error) {
	var cleanups []removalFunc
	kubeClient := oc.AdminKubeClient()

	secretName := setup.idpName + "-secret"
	_, err := kubeClient.CoreV1().Secrets("openshift-config").Create(ctx, &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:   secretName,
			Labels: authproxy.ComponentProxyTestLabels(),
		},
		Data: map[string][]byte{
			"clientSecret": []byte(setup.clientSecret),
		},
	}, metav1.CreateOptions{})
	if err != nil {
		return cleanups, fmt.Errorf("creating keycloak client secret: %w", err)
	}
	cleanups = append(cleanups, func(ctx context.Context) error {
		return kubeClient.CoreV1().Secrets("openshift-config").Delete(ctx, secretName, metav1.DeleteOptions{})
	})

	caCMName := setup.idpName + "-ca"
	caCleanup, err := syncDefaultIngressCAToConfig(ctx, oc, caCMName)
	if err != nil {
		return cleanups, fmt.Errorf("syncing default ingress CA: %w", err)
	}
	cleanups = append(cleanups, caCleanup)

	err = addIdentityProvider(ctx, oc, configv1.IdentityProvider{
		Name:          setup.idpName,
		MappingMethod: configv1.MappingMethodClaim,
		IdentityProviderConfig: configv1.IdentityProviderConfig{
			Type: configv1.IdentityProviderTypeOpenID,
			OpenID: &configv1.OpenIDIdentityProvider{
				ClientID: setup.clientID,
				ClientSecret: configv1.SecretNameReference{
					Name: secretName,
				},
				ExtraScopes: []string{"profile", "email"},
				Claims: configv1.OpenIDClaims{
					PreferredUsername: []string{"preferred_username"},
					Groups:            []configv1.OpenIDClaim{"groups"},
				},
				Issuer: setup.issuerURL,
				CA: configv1.ConfigMapNameReference{
					Name: caCMName,
				},
			},
		},
	})
	if err != nil {
		return cleanups, fmt.Errorf("adding identity provider: %w", err)
	}

	return cleanups, nil
}

// syncDefaultIngressCAToConfig copies the default ingress CA into a new
// ConfigMap in openshift-config so it can be referenced by an IdP's CA field.
func syncDefaultIngressCAToConfig(ctx context.Context, oc *exutil.CLI, name string) (removalFunc, error) {
	kubeClient := oc.AdminKubeClient()

	ca, err := kubeClient.CoreV1().ConfigMaps("openshift-config-managed").Get(ctx, "default-ingress-cert", metav1.GetOptions{})
	if err != nil {
		return nil, fmt.Errorf("getting openshift-config-managed/default-ingress-cert: %w", err)
	}

	_, err = kubeClient.CoreV1().ConfigMaps("openshift-config").Create(ctx, &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{
			Name:   name,
			Labels: authproxy.ComponentProxyTestLabels(),
		},
		Data: map[string]string{
			"ca.crt": ca.Data["ca-bundle.crt"],
		},
	}, metav1.CreateOptions{})
	if err != nil {
		return nil, fmt.Errorf("creating configmap openshift-config/%s: %w", name, err)
	}

	return func(ctx context.Context) error {
		return kubeClient.CoreV1().ConfigMaps("openshift-config").Delete(ctx, name, metav1.DeleteOptions{})
	}, nil
}

func updateAuthenticationProxy(ctx context.Context, oc *exutil.CLI, proxy operatorv1.AuthenticationProxyConfig) error {
	return retry.RetryOnConflict(retry.DefaultRetry, func() error {
		auth, err := oc.AdminOperatorClient().OperatorV1().Authentications().Get(ctx, "cluster", metav1.GetOptions{})
		if err != nil {
			return err
		}
		auth.Spec.Proxy = proxy
		_, err = oc.AdminOperatorClient().OperatorV1().Authentications().Update(ctx, auth, metav1.UpdateOptions{})
		return err
	})
}

func addIdentityProvider(ctx context.Context, oc *exutil.CLI, idp configv1.IdentityProvider) error {
	return retry.RetryOnConflict(retry.DefaultRetry, func() error {
		oauth, err := oc.AdminConfigClient().ConfigV1().OAuths().Get(ctx, "cluster", metav1.GetOptions{})
		if err != nil {
			return err
		}
		oauth.Spec.IdentityProviders = append(oauth.Spec.IdentityProviders, idp)
		_, err = oc.AdminConfigClient().ConfigV1().OAuths().Update(ctx, oauth, metav1.UpdateOptions{})
		return err
	})
}

// verifyDeploymentProxyConfig polls the target deployment until its proxy env vars and
// trustedCA volume/mount state match expected. NO_PROXY uses the superset semantics of
// authproxy.Matches because the operator appends entries beyond what is configured.
func verifyDeploymentProxyConfig(
	ctx context.Context,
	oc *exutil.CLI,
	namespace, name, containerName string,
	expected authproxy.ProxyConfig,
) error {
	kubeClient := oc.AdminKubeClient()
	expectCA := len(expected.CACertPEM) > 0

	return wait.PollUntilContextTimeout(ctx, 10*time.Second, 5*time.Minute, true, func(ctx context.Context) (bool, error) {
		deployment, err := kubeClient.AppsV1().Deployments(namespace).Get(ctx, name, metav1.GetOptions{})
		if err != nil {
			g.GinkgoWriter.Printf("failed to get %s/%s deployment: %v\n", namespace, name, err)
			return false, nil
		}

		actual, err := authproxy.DeploymentProxyConfig(ctx, namespace, name, containerName,
			corev1.ConfigMapKeySelector{
				LocalObjectReference: corev1.LocalObjectReference{Name: componentProxyCAConfigMapName},
				Key:                  "ca-bundle.crt",
			}, kubeClient.AppsV1(), kubeClient.CoreV1())
		if err != nil {
			g.GinkgoWriter.Printf("failed to get actual proxy config of %s/%s: %v\n", namespace, name, err)
			return false, nil
		}

		if !actual.Matches(expected) {
			g.GinkgoWriter.Printf("proxy env mismatch: found=%q (want %q)\n", actual, expected)
			return false, nil
		}

		foundVolume, foundMount := trustedCAVolumeState(deployment)
		if !trustedCAStateMatches(expectCA, foundVolume, foundMount) {
			g.GinkgoWriter.Printf("trustedCA volume=%v mount=%v (want present=%v)\n", foundVolume, foundMount, expectCA)
			return false, nil
		}
		return true, nil
	})
}

func verifyOAuthServerDeploymentProxyConfig(
	ctx context.Context,
	oc *exutil.CLI,
	expectedAuthProxyConfig authproxy.ProxyConfig,
) error {
	return verifyDeploymentProxyConfig(ctx, oc, "openshift-authentication", "oauth-openshift", "oauth-openshift", expectedAuthProxyConfig)
}

// trustedCAStateMatches reports whether the observed volume/mount state matches the
// expectation. Presence requires both the volume and a mount; absence requires
// neither, so a volume left without a mount satisfies neither expectation and
// fails the check either way.
func trustedCAStateMatches(expectPresence, foundVolume, foundMount bool) bool {
	if expectPresence {
		return foundVolume && foundMount
	}
	return !(foundVolume || foundMount)
}

func trustedCAVolumeState(deployment *appsv1.Deployment) (foundVolume, foundMount bool) {
	var volumeName string
	for _, vol := range deployment.Spec.Template.Spec.Volumes {
		if vol.ConfigMap != nil && vol.ConfigMap.Name == componentProxyCAConfigMapName {
			foundVolume = true
			volumeName = vol.Name
			break
		}
	}
	if !foundVolume {
		return false, false
	}

	for _, container := range deployment.Spec.Template.Spec.Containers {
		for _, mount := range container.VolumeMounts {
			if mount.Name == volumeName {
				foundMount = true
				break
			}
		}
	}

	return foundVolume, foundMount
}

// scaleDeployment scales the named Deployment to replicas with conflict retries.
func scaleDeployment(ctx context.Context, oc *exutil.CLI, namespace, name string, replicas int32) error {
	return retry.RetryOnConflict(retry.DefaultRetry, func() error {
		deployment, err := oc.AdminKubeClient().AppsV1().Deployments(namespace).Get(ctx, name, metav1.GetOptions{})
		if err != nil {
			return err
		}
		deployment.Spec.Replicas = ptr.To(replicas)
		_, err = oc.AdminKubeClient().AppsV1().Deployments(namespace).Update(ctx, deployment, metav1.UpdateOptions{})
		return err
	})
}

// waitForWarningEventMentioning polls Events in namespace until a Warning event whose
// message or reason mentions substring appears after since. The match is deliberately
// loose: it pins the enhancement contract (a Warning event, not a Degraded condition, for
// an endpoint unreachable behind a working proxy) without depending on an
// implementation-specific reason constant.
func waitForWarningEventMentioning(ctx context.Context, oc *exutil.CLI, namespace, substring string, since time.Time, timeout time.Duration) error {
	return wait.PollUntilContextTimeout(ctx, 10*time.Second, timeout, true, func(ctx context.Context) (bool, error) {
		events, err := oc.AdminKubeClient().CoreV1().Events(namespace).List(ctx, metav1.ListOptions{})
		if err != nil {
			return false, nil
		}
		for _, event := range events.Items {
			if event.Type != corev1.EventTypeWarning {
				continue
			}
			if event.EventTime.Time.After(since) || event.LastTimestamp.Time.After(since) || event.CreationTimestamp.After(since) {
				if strings.Contains(event.Message, substring) || strings.Contains(event.Reason, substring) {
					g.GinkgoWriter.Printf("found warning event: %s %s: %s\n", event.Reason, event.LastTimestamp, event.Message)
					return true, nil
				}
			}
		}
		return false, nil
	})
}

// assertBreakGlassClientCertAuthWorks proves independent administrative access survives a
// broken proxy: the client-certificate kubeconfig authenticates against the API server
// without any dependency on the OIDC token-validation path.
func assertBreakGlassClientCertAuthWorks(ctx context.Context, oc *exutil.CLI) error {
	output, err := oc.AsAdmin().Run("whoami").Output()
	if err != nil {
		return fmt.Errorf("client-certificate authentication should keep working while the proxy is broken: %w", err)
	}
	g.GinkgoWriter.Printf("break-glass client-certificate auth works: %s", output)
	return nil
}

func verifyTrustedCAConfigMapSynced(ctx context.Context, oc *exutil.CLI, namespace string) error {
	kubeClient := oc.AdminKubeClient()

	return wait.PollUntilContextTimeout(ctx, 10*time.Second, 5*time.Minute, true, func(ctx context.Context) (bool, error) {
		cm, err := kubeClient.CoreV1().
			ConfigMaps(namespace).
			Get(ctx, componentProxyCAConfigMapName, metav1.GetOptions{})
		if err != nil {
			return false, nil
		}
		return len(cm.Data) > 0, nil
	})
}
