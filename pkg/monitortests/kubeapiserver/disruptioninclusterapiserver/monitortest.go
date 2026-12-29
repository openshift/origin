package disruptioninclusterapiserver

import (
	"context"
	_ "embed"
	"fmt"
	"net/url"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/sirupsen/logrus"
	utilerrors "k8s.io/apimachinery/pkg/util/errors"

	"github.com/openshift/origin/pkg/monitortestlibrary/disruptionlibrary"
	"github.com/openshift/origin/pkg/monitortestlibrary/utility"
	"github.com/openshift/origin/pkg/test/extensions"
	"github.com/openshift/origin/test/extended/util/payload"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/selection"

	corev1 "k8s.io/api/core/v1"

	exutil "github.com/openshift/origin/test/extended/util"

	configv1 "github.com/openshift/api/config/v1"
	configclient "github.com/openshift/client-go/config/clientset/versioned"
	"github.com/openshift/library-go/pkg/operator/resource/resourceread"
	"github.com/openshift/origin/pkg/monitor/monitorapi"
	"github.com/openshift/origin/pkg/monitortestframework"
	"github.com/openshift/origin/pkg/test/ginkgo/junitapi"
	appsv1 "k8s.io/api/apps/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/apimachinery/pkg/watch"
	"k8s.io/client-go/kubernetes"
	rbacv1client "k8s.io/client-go/kubernetes/typed/rbac/v1"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/cache"
	watchtools "k8s.io/client-go/tools/watch"
)

var (
	//go:embed manifests/namespace.yaml
	namespaceYaml []byte
	//go:embed manifests/crb-privileged.yaml
	rbacPrivilegedYaml []byte
	//go:embed manifests/clusterrole-monitor.yaml
	rbacMonitorClusterRoleYaml []byte
	//go:embed manifests/role-monitor.yaml
	rbacMonitorRoleYaml []byte
	//go:embed manifests/rb-monitor.yaml
	rbacMonitorRBYaml []byte
	//go:embed manifests/crb-monitor.yaml
	rbacListOauthClientCRBYaml []byte
	//go:embed manifests/serviceaccount.yaml
	serviceAccountYaml []byte
	//go:embed manifests/dep-internal-lb.yaml
	internalLBDeploymentYaml []byte
	//go:embed manifests/pdb-internal-lb.yaml
	internalLBPDBYaml []byte
	//go:embed manifests/dep-service-network.yaml
	serviceNetworkDeploymentYaml []byte
	//go:embed manifests/pdb-service-network.yaml
	serviceNetworkPDBYaml []byte
	//go:embed manifests/dep-localhost.yaml
	localhostDeploymentYaml    []byte
	rbacPrivilegedCRBName      string
	rbacMonitorClusterRoleName string
	rbacMonitorCRBName         string
)

// HostedClusterType represents the type of cluster hosting model
type HostedClusterType string

const (
	// HostedClusterTypeStandalone represents a standard OpenShift cluster with self-hosted control plane
	HostedClusterTypeStandalone HostedClusterType = "Standalone"
	// HostedClusterTypeAROHCP represents an ARO HCP (Azure Red Hat OpenShift Hosted Control Plane) cluster
	HostedClusterTypeAROHCP HostedClusterType = "AROHCP"
	// HostedClusterTypeBareMetal represents a bare metal HyperShift hosted cluster
	HostedClusterTypeBareMetal HostedClusterType = "BareMetal"
	// HostedClusterTypeOther represents other HyperShift hosted cluster types
	HostedClusterTypeOther HostedClusterType = "Other"
)

type InvariantInClusterDisruption struct {
	namespaceName               string
	openshiftTestsImagePullSpec string
	payloadImagePullSpec        string
	notSupportedReason          error
	replicas                    int32
	controlPlaneNodes           int32
	hostedClusterType           HostedClusterType
	adminRESTConfig             *rest.Config
	kubeClient                  kubernetes.Interface

	// clusterProxy holds the cluster-wide egress proxy configuration (from
	// proxies.config.openshift.io/cluster status). On topologies where the
	// apiserver endpoint the internal-lb poller targets is only reachable via
	// the cluster proxy (e.g. NodePort-published HyperShift control planes behind
	// a proxy), the poller pods must honor it; otherwise their direct dial to the
	// apiserver times out and the monitor reports missing sampler output.
	clusterProxyHTTPSProxy string
	clusterProxyHTTPProxy  string
	clusterProxyNoProxy    string
}

func NewInvariantInClusterDisruption(info monitortestframework.MonitorTestInitializationInfo) monitortestframework.MonitorTest {
	return &InvariantInClusterDisruption{
		payloadImagePullSpec: info.UpgradeTargetPayloadImagePullSpec,
	}
}

// parseAdminRESTConfigHost parses the adminRESTConfig.Host URL and returns hostname and port
func (i *InvariantInClusterDisruption) parseAdminRESTConfigHost() (hostname, port string, err error) {
	parsedURL, err := url.Parse(i.adminRESTConfig.Host)
	if err != nil {
		return "", "", fmt.Errorf("failed to parse adminRESTConfig.Host %q: %v", i.adminRESTConfig.Host, err)
	}

	hostname = parsedURL.Hostname()
	if hostname == "" {
		return "", "", fmt.Errorf("no hostname found in adminRESTConfig.Host %q", i.adminRESTConfig.Host)
	}

	port = parsedURL.Port()
	if port == "" {
		port = "6443" // default port
	}

	return hostname, port, nil
}

// setKubernetesServiceEnvVars sets the KUBERNETES_SERVICE_HOST and KUBERNETES_SERVICE_PORT environment variables
// based on the hosted cluster type
func (i *InvariantInClusterDisruption) setKubernetesServiceEnvVars(envVars []corev1.EnvVar, apiIntHost, apiIntPort string) []corev1.EnvVar {
	// Parse adminRESTConfig.Host once for bare metal HyperShift
	var bareMetalHost, bareMetalPort string
	var bareMetalErr error
	if i.hostedClusterType == HostedClusterTypeBareMetal {
		bareMetalHost, bareMetalPort, bareMetalErr = i.parseAdminRESTConfigHost()
		if bareMetalErr != nil {
			logrus.WithError(bareMetalErr).Errorf("Failed to parse adminRESTConfig.Host for bare metal HyperShift")
		}
	}

	for j, env := range envVars {
		switch env.Name {
		case "KUBERNETES_SERVICE_HOST":
			if i.hostedClusterType == HostedClusterTypeBareMetal {
				if bareMetalErr != nil {
					envVars[j].Value = apiIntHost
				} else {
					envVars[j].Value = bareMetalHost
				}
			} else {
				envVars[j].Value = apiIntHost
			}
		case "KUBERNETES_SERVICE_PORT":
			if i.hostedClusterType == HostedClusterTypeAROHCP {
				// ARO HCP uses port 7443 for the internal API server load balancer
				envVars[j].Value = "7443"
			} else if i.hostedClusterType == HostedClusterTypeBareMetal {
				if bareMetalErr != nil {
					envVars[j].Value = apiIntPort
				} else {
					envVars[j].Value = bareMetalPort
				}
			} else {
				envVars[j].Value = apiIntPort
			}
		}
	}
	return envVars
}

// setProxyEnvVars appends HTTP_PROXY/HTTPS_PROXY/NO_PROXY to the container env when
// the cluster has an egress proxy configured. The poller's sampler transport uses
// http.ProxyFromEnvironment, so these env vars make it route apiserver requests
// through the proxy on topologies where the targeted endpoint is only reachable
// that way (e.g. a NodePort-published HyperShift control plane behind a proxy).
//
// This is intentionally scoped to hosted clusters: there the poller targets the
// control-plane endpoint parsed from adminRESTConfig.Host, which on a proxied
// NodePort-published control plane is only reachable via the proxy. On standalone
// clusters the poller targets the internal LB (api-int), which the Proxy operator
// always excludes from noProxy and which nodes reach directly, so injecting proxy
// env there is unnecessary and we avoid any change to that path.
//
// When no proxy is configured, or on a non-hosted cluster, the env is returned
// unchanged (no-op). Existing proxy entries (if any) are replaced to keep a single
// authoritative value.
func (i *InvariantInClusterDisruption) setProxyEnvVars(envVars []corev1.EnvVar) []corev1.EnvVar {
	isHostedCluster := i.hostedClusterType == HostedClusterTypeAROHCP ||
		i.hostedClusterType == HostedClusterTypeBareMetal ||
		i.hostedClusterType == HostedClusterTypeOther
	if !isHostedCluster {
		return envVars
	}
	if i.clusterProxyHTTPSProxy == "" && i.clusterProxyHTTPProxy == "" {
		return envVars
	}

	proxyValues := map[string]string{}
	if i.clusterProxyHTTPProxy != "" {
		proxyValues["HTTP_PROXY"] = i.clusterProxyHTTPProxy
	}
	if i.clusterProxyHTTPSProxy != "" {
		proxyValues["HTTPS_PROXY"] = i.clusterProxyHTTPSProxy
	}
	if i.clusterProxyNoProxy != "" {
		proxyValues["NO_PROXY"] = i.clusterProxyNoProxy
	}

	// Drop any pre-existing proxy entries so we don't leave stale duplicates.
	filtered := envVars[:0:0]
	for _, env := range envVars {
		if _, isProxy := proxyValues[env.Name]; isProxy {
			continue
		}
		filtered = append(filtered, env)
	}
	for name, value := range proxyValues {
		filtered = append(filtered, corev1.EnvVar{Name: name, Value: value})
	}
	return filtered
}

func (i *InvariantInClusterDisruption) createDeploymentAndWaitToRollout(ctx context.Context, deploymentObj *appsv1.Deployment) error {
	deploymentID := uuid.New().String()
	deploymentObj = disruptionlibrary.UpdateDeploymentENVs(deploymentObj, deploymentID, "")

	client := i.kubeClient.AppsV1().Deployments(deploymentObj.Namespace)
	if err := utility.RetryWithExponentialBackoff(ctx, func() error {
		_, createErr := client.Create(ctx, deploymentObj, metav1.CreateOptions{})
		if apierrors.IsAlreadyExists(createErr) {
			return nil
		}
		return createErr
	}); err != nil {
		return fmt.Errorf("error creating deployment %s: %v", deploymentObj.Name, err)
	}

	timeLimitedCtx, cancel := context.WithTimeout(ctx, 10*time.Minute)
	defer cancel()

	if _, watchErr := watchtools.UntilWithSync(timeLimitedCtx,
		cache.NewListWatchFromClient(
			i.kubeClient.AppsV1().RESTClient(), "deployments", deploymentObj.Namespace, fields.OneTermEqualSelector("metadata.name", deploymentObj.Name)),
		&appsv1.Deployment{},
		nil,
		func(event watch.Event) (bool, error) {
			deployment := event.Object.(*appsv1.Deployment)
			return deployment.Status.AvailableReplicas == *deployment.Spec.Replicas, nil
		},
	); watchErr != nil {
		return fmt.Errorf("deployment %s didn't roll out: %v", deploymentObj.Name, watchErr)
	}
	return nil
}

func (i *InvariantInClusterDisruption) createInternalLBDeployment(ctx context.Context, apiIntHost, apiIntPort string) error {
	deploymentObj := resourceread.ReadDeploymentV1OrDie(internalLBDeploymentYaml)
	deploymentObj.SetNamespace(i.namespaceName)
	// set amount of deployment replicas to make sure it runs on all nodes
	deploymentObj.Spec.Replicas = &i.replicas
	// we need to use the openshift-tests image of the destination during an upgrade.
	deploymentObj.Spec.Template.Spec.Containers[0].Image = i.openshiftTestsImagePullSpec

	// Set the correct host and port for internal API server based on cluster type
	deploymentObj.Spec.Template.Spec.Containers[0].Env = i.setKubernetesServiceEnvVars(
		deploymentObj.Spec.Template.Spec.Containers[0].Env, apiIntHost, apiIntPort)

	// On a hosted cluster behind an egress proxy, the poller targets the
	// control-plane endpoint from adminRESTConfig.Host, which may only be reachable
	// through that proxy (e.g. a NodePort-published HyperShift control plane). The
	// poller's sampler transport honors http.ProxyFromEnvironment, so pass the proxy
	// settings through as env. This is a no-op on standalone or non-proxied clusters.
	deploymentObj.Spec.Template.Spec.Containers[0].Env = i.setProxyEnvVars(
		deploymentObj.Spec.Template.Spec.Containers[0].Env)

	err := i.createDeploymentAndWaitToRollout(ctx, deploymentObj)
	if err != nil {
		return err
	}

	pdbObj := resourceread.ReadPodDisruptionBudgetV1OrDie(internalLBPDBYaml)
	pdbObj.SetNamespace(i.namespaceName)
	if err := utility.RetryWithExponentialBackoff(ctx, func() error {
		_, createErr := i.kubeClient.PolicyV1().PodDisruptionBudgets(i.namespaceName).Create(ctx, pdbObj, metav1.CreateOptions{})
		if apierrors.IsAlreadyExists(createErr) {
			return nil
		}
		return createErr
	}); err != nil {
		return fmt.Errorf("error creating PDB %s: %v", pdbObj.Name, err)
	}
	return nil
}

func (i *InvariantInClusterDisruption) createServiceNetworkDeployment(ctx context.Context) error {
	deploymentObj := resourceread.ReadDeploymentV1OrDie(serviceNetworkDeploymentYaml)
	deploymentObj.SetNamespace(i.namespaceName)
	// set amount of deployment replicas to make sure it runs on all nodes
	deploymentObj.Spec.Replicas = &i.replicas
	// we need to use the openshift-tests image of the destination during an upgrade.
	deploymentObj.Spec.Template.Spec.Containers[0].Image = i.openshiftTestsImagePullSpec

	err := i.createDeploymentAndWaitToRollout(ctx, deploymentObj)
	if err != nil {
		return err
	}

	pdbObj := resourceread.ReadPodDisruptionBudgetV1OrDie(serviceNetworkPDBYaml)
	pdbObj.SetNamespace(i.namespaceName)
	if err := utility.RetryWithExponentialBackoff(ctx, func() error {
		_, createErr := i.kubeClient.PolicyV1().PodDisruptionBudgets(i.namespaceName).Create(ctx, pdbObj, metav1.CreateOptions{})
		if apierrors.IsAlreadyExists(createErr) {
			return nil
		}
		return createErr
	}); err != nil {
		return fmt.Errorf("error creating PDB %s: %v", pdbObj.Name, err)
	}
	return nil
}

func (i *InvariantInClusterDisruption) createLocalhostDeployment(ctx context.Context) error {
	// Don't start localhost deployment on hypershift
	if i.controlPlaneNodes == 0 {
		return nil
	}

	deploymentObj := resourceread.ReadDeploymentV1OrDie(localhostDeploymentYaml)
	deploymentObj.SetNamespace(i.namespaceName)
	// set amount of deployment replicas to make sure it runs on control plane nodes
	deploymentObj.Spec.Replicas = &i.controlPlaneNodes
	// we need to use the openshift-tests image of the destination during an upgrade.
	deploymentObj.Spec.Template.Spec.Containers[0].Image = i.openshiftTestsImagePullSpec

	return i.createDeploymentAndWaitToRollout(ctx, deploymentObj)
}

func (i *InvariantInClusterDisruption) createRBACPrivileged(ctx context.Context) error {
	rbacPrivilegedObj := resourceread.ReadClusterRoleBindingV1OrDie(rbacPrivilegedYaml)
	rbacPrivilegedObj.Subjects[0].Namespace = i.namespaceName

	client := i.kubeClient.RbacV1().ClusterRoleBindings()
	var created *rbacv1.ClusterRoleBinding
	if err := utility.RetryWithExponentialBackoff(ctx, func() error {
		var createErr error
		created, createErr = client.Create(ctx, rbacPrivilegedObj, metav1.CreateOptions{})
		if apierrors.IsAlreadyExists(createErr) {
			return nil
		}
		return createErr
	}); err != nil {
		return fmt.Errorf("error creating privileged SCC CRB: %v", err)
	}
	if created != nil {
		rbacPrivilegedCRBName = created.Name
	} else {
		name, err := findClusterRoleBindingByPrefix(ctx, client, rbacPrivilegedObj.GenerateName)
		if err != nil {
			return fmt.Errorf("error finding existing privileged SCC CRB: %v", err)
		}
		rbacPrivilegedCRBName = name
	}
	return nil
}

func (i *InvariantInClusterDisruption) createMonitorClusterRole(ctx context.Context) error {
	rbacMonitorRoleObj := resourceread.ReadClusterRoleV1OrDie(rbacMonitorClusterRoleYaml)

	client := i.kubeClient.RbacV1().ClusterRoles()
	if err := utility.RetryWithExponentialBackoff(ctx, func() error {
		_, createErr := client.Create(ctx, rbacMonitorRoleObj, metav1.CreateOptions{})
		if apierrors.IsAlreadyExists(createErr) {
			return nil
		}
		return createErr
	}); err != nil {
		return fmt.Errorf("error creating oauthclients list role: %v", err)
	}
	rbacMonitorClusterRoleName = rbacMonitorRoleObj.Name
	return nil
}

func (i *InvariantInClusterDisruption) createMonitorRole(ctx context.Context) error {
	rbacMonitorRoleObj := resourceread.ReadRoleV1OrDie(rbacMonitorRoleYaml)
	rbacMonitorRoleObj.Namespace = i.namespaceName

	client := i.kubeClient.RbacV1().Roles(i.namespaceName)
	if err := utility.RetryWithExponentialBackoff(ctx, func() error {
		_, createErr := client.Create(ctx, rbacMonitorRoleObj, metav1.CreateOptions{})
		if apierrors.IsAlreadyExists(createErr) {
			return nil
		}
		return createErr
	}); err != nil {
		return fmt.Errorf("error creating oauthclients list role: %v", err)
	}
	return nil
}

func (i *InvariantInClusterDisruption) createMonitorCRB(ctx context.Context) error {
	rbacMonitorCRBObj := resourceread.ReadClusterRoleBindingV1OrDie(rbacListOauthClientCRBYaml)
	rbacMonitorCRBObj.Subjects[0].Namespace = i.namespaceName

	client := i.kubeClient.RbacV1().ClusterRoleBindings()
	var created *rbacv1.ClusterRoleBinding
	if err := utility.RetryWithExponentialBackoff(ctx, func() error {
		var createErr error
		created, createErr = client.Create(ctx, rbacMonitorCRBObj, metav1.CreateOptions{})
		if apierrors.IsAlreadyExists(createErr) {
			return nil
		}
		return createErr
	}); err != nil {
		return fmt.Errorf("error creating oauthclients list CRB: %v", err)
	}
	if created != nil {
		rbacMonitorCRBName = created.Name
	} else {
		name, err := findClusterRoleBindingByPrefix(ctx, client, rbacMonitorCRBObj.GenerateName)
		if err != nil {
			return fmt.Errorf("error finding existing monitor CRB: %v", err)
		}
		rbacMonitorCRBName = name
	}
	return nil
}

func (i *InvariantInClusterDisruption) createMonitorRB(ctx context.Context) error {
	rbacMonitorRBObj := resourceread.ReadRoleBindingV1OrDie(rbacMonitorRBYaml)
	rbacMonitorRBObj.Subjects[0].Namespace = i.namespaceName

	client := i.kubeClient.RbacV1().RoleBindings(i.namespaceName)
	if err := utility.RetryWithExponentialBackoff(ctx, func() error {
		_, createErr := client.Create(ctx, rbacMonitorRBObj, metav1.CreateOptions{})
		if apierrors.IsAlreadyExists(createErr) {
			return nil
		}
		return createErr
	}); err != nil {
		return fmt.Errorf("error creating monitor RB: %v", err)
	}
	return nil
}

func (i *InvariantInClusterDisruption) createServiceAccount(ctx context.Context) error {
	serviceAccountObj := resourceread.ReadServiceAccountV1OrDie(serviceAccountYaml)
	serviceAccountObj.SetNamespace(i.namespaceName)

	client := i.kubeClient.CoreV1().ServiceAccounts(i.namespaceName)
	if err := utility.RetryWithExponentialBackoff(ctx, func() error {
		_, createErr := client.Create(ctx, serviceAccountObj, metav1.CreateOptions{})
		if apierrors.IsAlreadyExists(createErr) {
			return nil
		}
		return createErr
	}); err != nil {
		return fmt.Errorf("error creating service account: %v", err)
	}
	return nil
}

func findClusterRoleBindingByPrefix(ctx context.Context, client rbacv1client.ClusterRoleBindingInterface, prefix string) (string, error) {
	list, err := client.List(ctx, metav1.ListOptions{})
	if err != nil {
		return "", err
	}
	for _, crb := range list.Items {
		if strings.HasPrefix(crb.Name, prefix) {
			return crb.Name, nil
		}
	}
	return "", fmt.Errorf("no ClusterRoleBinding found with prefix %q", prefix)
}

func (i *InvariantInClusterDisruption) createNamespace(ctx context.Context) (string, error) {
	log := logrus.WithField("monitorTest", "apiserver-incluster-availability").WithField("namespace", i.namespaceName).WithField("func", "createNamespace")

	namespaceObj := resourceread.ReadNamespaceV1OrDie(namespaceYaml)

	client := i.kubeClient.CoreV1().Namespaces()
	var actualNamespace *corev1.Namespace
	if err := utility.RetryWithExponentialBackoff(ctx, func() error {
		var createErr error
		actualNamespace, createErr = client.Create(ctx, namespaceObj, metav1.CreateOptions{})
		return createErr
	}); err != nil {
		return "", fmt.Errorf("error creating namespace: %v", err)
	}
	log.Infof("created namespace %s", actualNamespace.Name)
	return actualNamespace.Name, nil
}

func (i *InvariantInClusterDisruption) removeExistingMonitorNamespaces(ctx context.Context) error {
	log := logrus.WithField("monitorTest", "apiserver-incluster-availability").WithField("namespace", i.namespaceName).WithField("func", "namespaceAlreadyCreated")
	namespaces, err := i.kubeClient.CoreV1().Namespaces().List(ctx, metav1.ListOptions{
		LabelSelector: labels.Set{"apiserver.openshift.io/incluster-disruption": "true"}.AsSelector().String(),
	})
	if err != nil {
		log.Infof("error: %v", err)
		return err
	}
	for _, ns := range namespaces.Items {
		if err := i.deleteNamespace(ctx, ns.Name); err != nil {
			return err
		}
	}
	return nil
}

func (i *InvariantInClusterDisruption) deleteNamespace(ctx context.Context, name string) error {
	log := logrus.WithField("monitorTest", "apiserver-incluster-availability").WithField("namespace", name).WithField("func", "deleteNamespace")
	log.Infof("removing monitoring namespace")
	nsClient := i.kubeClient.CoreV1().Namespaces()
	err := nsClient.Delete(ctx, name, metav1.DeleteOptions{})
	if err != nil && !apierrors.IsNotFound(err) {
		return fmt.Errorf("error removing namespace %s: %v", name, err)
	}
	if !apierrors.IsNotFound(err) {
		log.Infof("Namespace %s removed", name)
	}
	return nil
}

func (i *InvariantInClusterDisruption) PrepareCollection(ctx context.Context, adminRESTConfig *rest.Config, recorder monitorapi.RecorderWriter) error {
	return nil
}

func (i *InvariantInClusterDisruption) StartCollection(ctx context.Context, adminRESTConfig *rest.Config, _ monitorapi.RecorderWriter) error {
	var err error
	log := logrus.WithField("monitorTest", "apiserver-incluster-availability").WithField("namespace", i.namespaceName).WithField("func", "StartCollection")
	i.adminRESTConfig = adminRESTConfig

	i.kubeClient, err = kubernetes.NewForConfig(i.adminRESTConfig)
	if err != nil {
		log.WithError(err).Error("error constructing kube client in disruptionclusterapiserver monitortest")
		return fmt.Errorf("error constructing kube client: %v", err)
	}
	isMicroShift, err := exutil.IsMicroShiftCluster(i.kubeClient)
	if err != nil {
		return fmt.Errorf("unable to determine whether cluster is MicroShift: %v", err)
	}

	if isMicroShift {
		i.notSupportedReason = &monitortestframework.NotSupportedError{Reason: "microshift clusters don't have load balancers"}
		log.Infof("IsMicroShiftCluster: %v", i.notSupportedReason)
		return nil
	}

	configClient, err := configclient.NewForConfig(i.adminRESTConfig)
	if err != nil {
		return fmt.Errorf("error constructing openshift config client: %v", err)
	}
	var infra *configv1.Infrastructure
	if err := utility.RetryWithExponentialBackoff(ctx, func() error {
		var getErr error
		infra, getErr = configClient.ConfigV1().Infrastructures().Get(ctx, "cluster", metav1.GetOptions{})
		return getErr
	}); err != nil {
		return fmt.Errorf("error getting openshift infrastructure: %v", err)
	}
	if extensions.IsROSACluster(infra.Status.PlatformStatus) {
		i.notSupportedReason = &monitortestframework.NotSupportedError{Reason: "platform ROSA not supported"}
		return nil
	}

	// Determine hosted cluster type
	oc := exutil.NewCLI("apiserver-incluster-availability").AsAdmin()
	i.hostedClusterType = HostedClusterTypeStandalone // Default to standalone

	isHypershift, _ := exutil.IsHypershift(ctx, oc.AdminConfigClient())
	if isHypershift {
		_, hcpNamespace, err := exutil.GetHypershiftManagementClusterConfigAndNamespace()
		if err != nil {
			logrus.WithError(err).Error("failed to get hypershift management cluster config and namespace")
			return err
		}

		// For Hypershift, only skip if it's specifically ARO HCP
		// Use management cluster client to check the control-plane-operator deployment
		managementOC := exutil.NewHypershiftManagementCLI(hcpNamespace)
		var isAROHCPcluster bool
		if isAROHCPcluster, err = exutil.IsAroHCP(ctx, hcpNamespace, managementOC.AdminKubeClient()); err != nil {
			logrus.WithError(err).Warning("Failed to check if ARO HCP, assuming it's not")
		} else if isAROHCPcluster {
			i.notSupportedReason = &monitortestframework.NotSupportedError{Reason: "platform Hypershift - ARO HCP not supported"}
			return nil
		}

		// Determine the specific HyperShift variant
		if isAROHCPcluster {
			i.hostedClusterType = HostedClusterTypeAROHCP
		} else {
			// Check if this is a bare metal HyperShift cluster
			isBareMetalHypershift, err := exutil.IsBareMetalHyperShiftCluster(ctx, managementOC)
			if err != nil {
				logrus.WithError(err).Warning("Failed to check if bare metal HyperShift, assuming other HyperShift type")
				i.hostedClusterType = HostedClusterTypeOther
			} else if isBareMetalHypershift {
				i.hostedClusterType = HostedClusterTypeBareMetal
			} else {
				i.hostedClusterType = HostedClusterTypeOther
			}
		}
	}

	// On hosted clusters the internal-lb poller targets the control-plane endpoint
	// from adminRESTConfig.Host, which on a NodePort-published HyperShift control
	// plane behind a proxy is only reachable via the cluster egress proxy. Read the
	// proxy so the poller pods can be given these values; their sampler transport
	// (http.ProxyFromEnvironment) then routes through the proxy instead of dialing
	// the endpoint directly. Read status (the effective, operator-computed values,
	// including the generated noProxy) and tolerate its absence. This read is gated
	// on hosted clusters because the env is only injected there (setProxyEnvVars);
	// standalone pollers target the internal LB, which the Proxy operator excludes
	// from noProxy and nodes reach directly.
	isHostedCluster := i.hostedClusterType == HostedClusterTypeAROHCP ||
		i.hostedClusterType == HostedClusterTypeBareMetal ||
		i.hostedClusterType == HostedClusterTypeOther
	if isHostedCluster {
		var clusterProxy *configv1.Proxy
		if err := utility.RetryWithExponentialBackoff(ctx, func() error {
			var getErr error
			clusterProxy, getErr = configClient.ConfigV1().Proxies().Get(ctx, "cluster", metav1.GetOptions{})
			return getErr
		}); err != nil {
			log.WithError(err).Warning("could not read proxies.config.openshift.io/cluster; proceeding without proxy settings for pollers")
		} else if clusterProxy != nil {
			i.clusterProxyHTTPSProxy = clusterProxy.Status.HTTPSProxy
			i.clusterProxyHTTPProxy = clusterProxy.Status.HTTPProxy
			i.clusterProxyNoProxy = clusterProxy.Status.NoProxy
		}
	}

	if len(i.payloadImagePullSpec) == 0 {
		i.payloadImagePullSpec, err = extensions.DetermineReleasePayloadImage()
		if err != nil {
			return err
		}

		if len(i.payloadImagePullSpec) == 0 {
			log.Info("unable to determine payloadImagePullSpec")
			i.notSupportedReason = &monitortestframework.NotSupportedError{Reason: "no image pull spec specified"}
			return nil
		}
	}

	log.Infof("payload image pull spec is %s", i.payloadImagePullSpec)

	// Replace namespaces left behind by an earlier supported test run.
	if err := i.removeExistingMonitorNamespaces(ctx); err != nil {
		log.Infof("removeExistingMonitorNamespaces returned error %v", err)
		return err
	}

	// Extract the openshift-tests image from the release payload
	oc = exutil.NewCLIForMonitorTest("default")
	i.openshiftTestsImagePullSpec, err = payload.ExtractImageFromReleasePayload(ctx, i.payloadImagePullSpec, "tests", oc)
	if err != nil {
		return fmt.Errorf("unable to determine openshift-tests image: %s: %v", i.payloadImagePullSpec, err)
	}
	log.Infof("openshift-tests image pull spec is %v", i.openshiftTestsImagePullSpec)

	log.Infof("starting monitoring deployments")
	var apiIntHost string
	var apiIntPort string
	// Hosted clusters use adminRESTConfig.Host, standalone clusters use APIServerInternalURL
	if isHostedCluster {
		apiIntHost, apiIntPort, err = i.parseAdminRESTConfigHost()
		if err != nil {
			return fmt.Errorf("failed to parse adminRESTConfig.Host: %v", err)
		}
	} else {
		internalAPI, err := url.Parse(infra.Status.APIServerInternalURL)
		if err != nil {
			return fmt.Errorf("error parsing api int url: %v", err)
		}
		apiIntHost = internalAPI.Hostname()
		if internalAPI.Port() != "" {
			apiIntPort = internalAPI.Port()
		} else {
			apiIntPort = "6443" // default port
		}
	}

	var allNodes *corev1.NodeList
	if err := utility.RetryWithExponentialBackoff(ctx, func() error {
		var listErr error
		allNodes, listErr = i.kubeClient.CoreV1().Nodes().List(ctx, metav1.ListOptions{})
		return listErr
	}); err != nil {
		return fmt.Errorf("error getting nodes: %v", err)
	}
	i.replicas = 2
	if len(allNodes.Items) == 1 {
		i.replicas = 1
	}
	var controlPlaneNodes *corev1.NodeList
	if err := utility.RetryWithExponentialBackoff(ctx, func() error {
		var listErr error
		controlPlaneNodes, listErr = i.kubeClient.CoreV1().Nodes().List(ctx, metav1.ListOptions{
			LabelSelector: labels.Set{"node-role.kubernetes.io/master": ""}.AsSelector().String(),
		})
		return listErr
	}); err != nil {
		return fmt.Errorf("error getting control plane nodes: %v", err)
	}
	i.controlPlaneNodes = int32(len(controlPlaneNodes.Items))

	namespace, err := i.createNamespace(ctx)
	if err != nil {
		return fmt.Errorf("error creating namespace: %v", err)
	}
	i.namespaceName = namespace

	err = i.createServiceAccount(ctx)
	if err != nil {
		return fmt.Errorf("error creating service accounts: %v", err)
	}
	err = i.createRBACPrivileged(ctx)
	if err != nil {
		return fmt.Errorf("error creating privileged SCC rolebinding: %v", err)
	}
	err = i.createMonitorClusterRole(ctx)
	if err != nil {
		return fmt.Errorf("error creating monitor cluster role: %v", err)
	}
	err = i.createMonitorCRB(ctx)
	if err != nil {
		return fmt.Errorf("error creating monitor rolebinding: %v", err)
	}
	err = i.createMonitorRole(ctx)
	if err != nil {
		return fmt.Errorf("error creating monitor role: %v", err)
	}
	err = i.createMonitorRB(ctx)
	if err != nil {
		return fmt.Errorf("error creating monitor rolebinding: %v", err)
	}
	err = i.createServiceNetworkDeployment(ctx)
	if err != nil {
		return fmt.Errorf("error creating service network deployment: %v", err)
	}
	time.Sleep(2 * time.Second)
	err = i.createLocalhostDeployment(ctx)
	if err != nil {
		return fmt.Errorf("error creating localhost: %v", err)
	}
	time.Sleep(2 * time.Second)
	err = i.createInternalLBDeployment(ctx, apiIntHost, apiIntPort)
	if err != nil {
		return fmt.Errorf("error creating internal LB: %v", err)
	}
	log.Infof("monitoring deployments started")
	return nil
}

func (i *InvariantInClusterDisruption) CollectData(ctx context.Context, storageDir string, beginning time.Time, end time.Time) (monitorapi.Intervals, []*junitapi.JUnitTestCase, error) {
	log := logrus.WithField("monitorTest", "apiserver-incluster-availability").WithField("namespace", i.namespaceName).WithField("func", "CollectData")

	if i.notSupportedReason != nil {
		return nil, nil, nil
	}

	log.Infof("creating flag configmap")

	// create the stop collecting configmap and wait for 30s to thing to have stopped.  the 30s is just a guess
	if _, err := i.kubeClient.CoreV1().ConfigMaps(i.namespaceName).Create(ctx, &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: "stop-collecting"},
	}, metav1.CreateOptions{}); err != nil {
		return nil, nil, err
	}

	// TODO create back-pressure on the configmap
	select {
	case <-time.After(30 * time.Second):
	case <-ctx.Done():
		return nil, nil, ctx.Err()
	}

	log.Infof("collecting data from the deployments")

	pollerLabel, err := labels.NewRequirement("apiserver.openshift.io/disruption-actor", selection.Equals, []string{"poller"})
	if err != nil {
		return nil, nil, err
	}

	intervals, junits, errs := disruptionlibrary.CollectIntervalsForPods(ctx, i.kubeClient, "Jira: \"kube-apiserver\"", i.namespaceName, labels.NewSelector().Add(*pollerLabel))
	log.Infof("intervals collected")
	return intervals, junits, utilerrors.NewAggregate(errs)
}

func (i *InvariantInClusterDisruption) ConstructComputedIntervals(ctx context.Context, startingIntervals monitorapi.Intervals, _ monitorapi.ResourcesMap, beginning time.Time, end time.Time) (constructedIntervals monitorapi.Intervals, err error) {
	return nil, nil
}

func (i *InvariantInClusterDisruption) EvaluateTestsFromConstructedIntervals(ctx context.Context, finalIntervals monitorapi.Intervals) ([]*junitapi.JUnitTestCase, error) {
	return nil, nil
}

func (i *InvariantInClusterDisruption) WriteContentToStorage(ctx context.Context, storageDir, timeSuffix string, finalIntervals monitorapi.Intervals, finalResourceState monitorapi.ResourcesMap) error {
	return nil
}

func (i *InvariantInClusterDisruption) Cleanup(ctx context.Context) error {
	log := logrus.WithField("monitorTest", "apiserver-incluster-availability").WithField("namespace", i.namespaceName).WithField("func", "Cleanup")
	if i.notSupportedReason != nil {
		return nil
	}

	if i.kubeClient == nil {
		return nil
	}

	log.Infof("removing monitoring namespace")
	nsClient := i.kubeClient.CoreV1().Namespaces()
	err := nsClient.Delete(ctx, i.namespaceName, metav1.DeleteOptions{})
	if err != nil && !apierrors.IsNotFound(err) {
		return fmt.Errorf("error removing namespace %s: %v", i.namespaceName, err)
	}
	if !apierrors.IsNotFound(err) {
		log.Infof("Namespace %s removed", i.namespaceName)
	}

	log.Infof("removing monitoring cluster roles and bindings")
	crbClient := i.kubeClient.RbacV1().ClusterRoleBindings()
	if rbacPrivilegedCRBName != "" {
		err = crbClient.Delete(ctx, rbacPrivilegedCRBName, metav1.DeleteOptions{})
		if err != nil && !apierrors.IsNotFound(err) {
			return fmt.Errorf("error removing cluster reader CRB: %v", err)
		}
		if !apierrors.IsNotFound(err) {
			log.Infof("CRB %s removed", rbacPrivilegedCRBName)
		}
	}

	if rbacMonitorCRBName != "" {
		err = crbClient.Delete(ctx, rbacMonitorCRBName, metav1.DeleteOptions{})
		if err != nil && !apierrors.IsNotFound(err) {
			return fmt.Errorf("error removing monitor CRB: %v", err)
		}
		if !apierrors.IsNotFound(err) {
			log.Infof("CRB %s removed", rbacMonitorCRBName)
		}
	}

	rolesClient := i.kubeClient.RbacV1().ClusterRoles()
	if rbacMonitorClusterRoleName != "" {
		err = rolesClient.Delete(ctx, rbacMonitorClusterRoleName, metav1.DeleteOptions{})
		if err != nil && !apierrors.IsNotFound(err) {
			return fmt.Errorf("error removing monitor role: %v", err)
		}
		if !apierrors.IsNotFound(err) {
			log.Infof("Role %s removed", rbacMonitorClusterRoleName)
		}
	}
	log.Infof("collect data completed")
	return nil
}
