package router

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"net"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	g "github.com/onsi/ginkgo/v2"
	o "github.com/onsi/gomega"

	configv1 "github.com/openshift/api/config/v1"
	operatoringressv1 "github.com/openshift/api/operatoringress/v1"

	exutil "github.com/openshift/origin/test/extended/util"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
	e2e "k8s.io/kubernetes/test/e2e/framework"
	admissionapi "k8s.io/pod-security-admission/api"
	utilnet "k8s.io/utils/net"
	"k8s.io/utils/pointer"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/apiserver/pkg/storage/names"
	"k8s.io/client-go/util/retry"
	gatewayapiv1 "sigs.k8s.io/gateway-api/apis/v1"
)

const (
	// Max time duration for the DNS resolution
	dnsResolutionTimeout = 10 * time.Minute
	// Max time duration for the Load balancer address
	loadBalancerReadyTimeout = 10 * time.Minute
	// ingressNamespace is the name of the "openshift-ingress" operand
	// namespace.
	ingressNamespace = "openshift-ingress"
	// istioName is the name of the Istio CR.
	istioName        = "openshift-gateway"
	istiodDeployment = "istiod-openshift-gateway"
	// The name of the default gatewayclass, which is used to install OSSM.
	gatewayClassName = "openshift-default"

	// The expected OSSM subscription name.
	expectedSubscriptionName = "servicemeshoperator3"
	// The expected OSSM operator name.
	serviceMeshOperatorName = expectedSubscriptionName + ".openshift-operators"
	// Expected Subscription Source
	expectedSubscriptionSource = "redhat-operators"
	// The expected OSSM operator namespace.
	expectedSubscriptionNamespace = "openshift-operators"
	// The expected OSSM operator deployment name.
	deploymentOSSMName = "servicemesh-operator3"

	gatewayClassCRDsReadyConditionType           = "CRDsReady"
	gatewayClassControllerInstalledConditionType = "ControllerInstalled"

	gatewayClassConditions = "gatewayclass-conditions"
	gatewayClassFinalizer  = "gatewayclass-finalizer"
	noOLMResourcesPresent  = "no-olm-resources"
	istioCRDsManagedbyCIO  = "cio-manages-istio"
	istiodLabel            = "istiod-label"

	ossmAndOLMResourcesCreated         = "ensure-resources-are-created"
	defaultGatewayclassAccepted        = "ensure-default-gatewayclass-is-accepted"
	customGatewayclassAccepted         = "ensure-custom-gatewayclass-is-accepted"
	lbAndServiceAndDnsrecordAreCreated = "ensure-lb-and-service-and-dnsrecord-are-created"
	httprouteObjectCreated             = "ensure-httproute-object-is-created"
	gieEnabled                         = "ensure-gie-is-enabled"
)

var (
	olmCapabilities = []configv1.ClusterVersionCapability{
		configv1.ClusterVersionCapabilityMarketplace,
		configv1.ClusterVersionCapabilityOperatorLifecycleManager,
	}
	// testNames is a list of names that are used to track when tests are
	// done in order to check whether it is safe to clean up resources that
	// these tests share, such as the gatewayclass and Istio CR.  These
	// names are embedded within annotation keys of the form test-%s-done.
	// Because annotation keys are limited to 63 characters, each of these
	// names must be no longer than 53 characters.
	testNames = []string{
		gatewayClassConditions,
		gatewayClassFinalizer,
		noOLMResourcesPresent,
		istioCRDsManagedbyCIO,
		istiodLabel,
		ossmAndOLMResourcesCreated,
		defaultGatewayclassAccepted,
		customGatewayclassAccepted,
		lbAndServiceAndDnsrecordAreCreated,
		httprouteObjectCreated,
		gieEnabled,
	}
)

var _ = g.Describe("[sig-network-edge][OCPFeatureGate:GatewayAPIController][Feature:Router][apigroup:gateway.networking.k8s.io]", func() {
	defer g.GinkgoRecover()
	var (
		oc                    = exutil.NewCLIWithPodSecurityLevel("gatewayapi-controller", admissionapi.LevelBaseline)
		err                   error
		infPoolCRD            = "https://raw.githubusercontent.com/kubernetes-sigs/gateway-api-inference-extension/main/config/crd/bases/inference.networking.k8s.io_inferencepools.yaml"
		managedDNS            bool
		loadBalancerSupported bool
		noOLM                 bool
	)

	const (
		// gatewayClassControllerName is the name that must be used to create a supported gatewayClass.
		gatewayClassControllerName  = "openshift.io/gateway-controller/v1"
		openshiftOperatorsNamespace = "openshift-operators"
	)
	g.BeforeEach(func() {
		noOLM, err = isNoOLMFeatureGateEnabled(oc)
		o.Expect(err).NotTo(o.HaveOccurred())

		// Check platform support, capabilities, and skip conditions
		skip, reason, err := shouldSkipGatewayAPITests(oc, noOLM)
		o.Expect(err).NotTo(o.HaveOccurred())
		if skip {
			g.Skip(reason)
		}
		loadBalancerSupported, managedDNS = getPlatformCapabilities(oc)
		// create the default gatewayClass
		gatewayClass := buildGatewayClass(gatewayClassName, gatewayClassControllerName)
		_, err = oc.AdminGatewayApiClient().GatewayV1().GatewayClasses().Create(context.TODO(), gatewayClass, metav1.CreateOptions{})
		if err != nil && !apierrors.IsAlreadyExists(err) {
			e2e.Failf("Failed to create GatewayClass %q: %v", gatewayClassName, err)
		}
	})

	g.AfterEach(func() {
		if !checkAllTestsDone(oc) {
			e2e.Logf("Skipping cleanup while not all GatewayAPIController tests are done")
		} else {
			g.By("Deleting the GatewayClass")

			if err := oc.AdminGatewayApiClient().GatewayV1().GatewayClasses().Delete(context.Background(), gatewayClassName, metav1.DeleteOptions{}); err != nil && !apierrors.IsNotFound(err) {
				e2e.Failf("Failed to delete GatewayClass %q", gatewayClassName)
			}
			if noOLM {
				g.By("Waiting for the istiod pod to be deleted")
				waitForIstiodPodDeletion(oc)
			} else {
				g.By("Deleting the Istio CR")

				// Explicitly deleting the Istio CR should not strictly be
				// necessary; the Istio CR has an owner reference on the
				// gatewayclass, and so deleting the gatewayclass should cause
				// the garbage collector to delete the Istio CR.  However, it
				// has been observed that the Istio CR sometimes does not get
				// deleted, and so we have an explicit delete command here just
				// in case.  The --ignore-not-found option should prevent errors
				// if garbage collection has already deleted the object.
				o.Expect(oc.AsAdmin().WithoutNamespace().Run("delete").Args("--ignore-not-found=true", "istio", istioName).Execute()).Should(o.Succeed())

				g.By("Waiting for the istiod pod to be deleted")
				waitForIstiodPodDeletion(oc)

				g.By("Deleting the OSSM Operator resources")

				gvr := schema.GroupVersionResource{
					Group:    "operators.coreos.com",
					Version:  "v1",
					Resource: "operators",
				}
				operator, err := oc.KubeFramework().DynamicClient.Resource(gvr).Get(context.Background(), serviceMeshOperatorName, metav1.GetOptions{})
				o.Expect(err).NotTo(o.HaveOccurred(), "Failed to get Operator %q", serviceMeshOperatorName)

				refs, ok, err := unstructured.NestedSlice(operator.Object, "status", "components", "refs")
				o.Expect(err).NotTo(o.HaveOccurred())
				o.Expect(ok).To(o.BeTrue(), "Failed to find status.components.refs in Operator %q", serviceMeshOperatorName)
				restmapper := oc.AsAdmin().RESTMapper()
				for _, ref := range refs {
					ref := extractObjectReference(ref.(map[string]any))
					mapping, err := restmapper.RESTMapping(ref.GroupVersionKind().GroupKind())
					o.Expect(err).NotTo(o.HaveOccurred())

					e2e.Logf("Deleting %s %s/%s...", ref.Kind, ref.Namespace, ref.Name)
					err = oc.KubeFramework().DynamicClient.Resource(mapping.Resource).Namespace(ref.Namespace).Delete(context.Background(), ref.Name, metav1.DeleteOptions{})
					o.Expect(err).Should(o.Or(o.Not(o.HaveOccurred()), o.MatchError(apierrors.IsNotFound, "IsNotFound")), "Failed to delete %s %q: %v", ref.GroupVersionKind().Kind, ref.Name, err)
				}

				o.Expect(oc.AsAdmin().WithoutNamespace().Run("delete").Args("operators", serviceMeshOperatorName).Execute()).Should(o.Succeed())

			}
		}
	})

	g.It("[OCPFeatureGate:GatewayAPIWithoutOLM] Ensure GatewayClass contains CIO management conditions after creation", func() {
		defer markTestDone(oc, gatewayClassConditions)

		g.By("Check if default GatewayClass is accepted")
		errCheck := checkGatewayClassCondition(oc, gatewayClassName, string(gatewayapiv1.GatewayClassConditionStatusAccepted), metav1.ConditionTrue)
		o.Expect(errCheck).NotTo(o.HaveOccurred(), "GatewayClass %q was not installed and accepted", gatewayClassName)

		g.By("Check the GatewayClass conditions to confirm OSSM is provisioned by CIO")
		errCheck = checkGatewayClassCondition(oc, gatewayClassName, gatewayClassControllerInstalledConditionType, metav1.ConditionTrue)
		o.Expect(errCheck).NotTo(o.HaveOccurred(), "GatewayClass %q does not have the ControllerInstalled condition", gatewayClassName)

		errCheck = checkGatewayClassCondition(oc, gatewayClassName, gatewayClassCRDsReadyConditionType, metav1.ConditionTrue)
		o.Expect(errCheck).NotTo(o.HaveOccurred(), "GatewayClass %q does not have the CRDsReady condition", gatewayClassName)
	})

	g.JustAfterEach(func() {
		if g.CurrentSpecReport().Failed() {
			e2e.Logf("=== Dumping Gateway API debug info after test failure ===")

			exutil.DumpPodLogsStartingWithInNamespace(istiodDeployment, ingressNamespace, oc)

			if output, err := oc.AsAdmin().WithoutNamespace().Run("get").Args("gateways.gateway.networking.k8s.io", "-n", ingressNamespace, "-o", "yaml").Output(); err == nil {
				e2e.Logf("Gateways in %s:\n%s", ingressNamespace, output)
			} else {
				e2e.Logf("Failed to get gateways in %s: %v", ingressNamespace, err)
			}

			if output, err := oc.AsAdmin().WithoutNamespace().Run("get").Args("deployments,services", "-n", ingressNamespace, "-o", "wide").Output(); err == nil {
				e2e.Logf("Deployments and services in %s:\n%s", ingressNamespace, output)
			} else {
				e2e.Logf("Failed to get deployments/services in %s: %v", ingressNamespace, err)
			}

			if output, err := oc.AsAdmin().WithoutNamespace().Run("get").Args("gatewayclasses.gateway.networking.k8s.io", gatewayClassName, "-o", "yaml").Output(); err == nil {
				e2e.Logf("GatewayClass %s:\n%s", gatewayClassName, output)
			} else {
				e2e.Logf("Failed to get GatewayClass %s: %v", gatewayClassName, err)
			}
		}
	})

	g.It("[OCPFeatureGate:GatewayAPIWithoutOLM] Ensure GatewayClass contains sail finalizer after creation", func() {
		defer markTestDone(oc, gatewayClassFinalizer)

		g.By("Check if default GatewayClass is accepted")
		errCheck := checkGatewayClassCondition(oc, gatewayClassName, string(gatewayapiv1.GatewayClassConditionStatusAccepted), metav1.ConditionTrue)

		o.Expect(errCheck).NotTo(o.HaveOccurred(), "GatewayClass %q was not installed and accepted", gatewayClassName)

		g.By("Confirm that the GatewayClass has the correct finalizer")
		errCheck = checkGatewayClassFinalizer(oc, gatewayClassName, "openshift.io/ingress-operator-sail-finalizer")
		o.Expect(errCheck).NotTo(o.HaveOccurred(), "GatewayClass %q does not have the finalizer", gatewayClassName)
	})

	g.It("[OCPFeatureGate:GatewayAPIWithoutOLM] Ensure Sail operator resources are not installed", func() {
		defer markTestDone(oc, noOLMResourcesPresent)

		g.By("Check if default GatewayClass is accepted")
		errCheck := checkGatewayClassCondition(oc, gatewayClassName, string(gatewayapiv1.GatewayClassConditionStatusAccepted), metav1.ConditionTrue)
		o.Expect(errCheck).NotTo(o.HaveOccurred(), "GatewayClass %q was not installed and accepted", gatewayClassName)

		g.By("Confirm that the Sail Operator Subscription, CSV and Deployment do not exist")
		ensureSailOperatorResourceDoesNotExist(oc, "subscription")
		ensureSailOperatorResourceDoesNotExist(oc, "csv")
		ensureSailOperatorResourceDoesNotExist(oc, "deployment")

		g.By("Confirm there is no Istio CR present")
		_, err = oc.AsAdmin().Run("get").Args("istio", istioName).Output()
		o.Expect(err).To(o.HaveOccurred(), "Istio CR %q should not exist", istioName)
	})

	g.It("[OCPFeatureGate:GatewayAPIWithoutOLM] Ensure Istio CRDs are managed by CIO and istiod deployment exists", func() {
		defer markTestDone(oc, istioCRDsManagedbyCIO)

		g.By("Check if default GatewayClass is accepted")
		errCheck := checkGatewayClassCondition(oc, gatewayClassName, string(gatewayapiv1.GatewayClassConditionStatusAccepted), metav1.ConditionTrue)
		o.Expect(errCheck).NotTo(o.HaveOccurred(), "GatewayClass %q was not installed and accepted", gatewayClassName)

		g.By("Ensure the istiod Deployment is present and running")
		errCheck = checkIstiodRunning(oc, 5*time.Minute)
		o.Expect(errCheck).NotTo(o.HaveOccurred(), "istiod deployment %s is not running", istiodDeployment)

		g.By("Check the corresponding Istio CRDs are managed by CIO")
		err := assertIstioCRDsOwnedByCIO(oc)
		o.Expect(err).NotTo((o.HaveOccurred()))
	})

	g.It("[OCPFeatureGate:GatewayAPIWithoutOLM] Ensure istiod Deployment contains the correct label", func() {
		defer markTestDone(oc, istiodLabel)

		g.By("Check if default GatewayClass is accepted")
		errCheck := checkGatewayClassCondition(oc, gatewayClassName, string(gatewayapiv1.GatewayClassConditionStatusAccepted), metav1.ConditionTrue)
		o.Expect(errCheck).NotTo(o.HaveOccurred(), "GatewayClass %q was not installed and accepted", gatewayClassName)

		g.By("Confirm the istiod Deployment contains the correct managed label")
		err := checkIstiodManagedBySailLibrary(oc)
		o.Expect(err).NotTo(o.HaveOccurred())

	})

	g.It("Ensure OSSM and OLM related resources are created after creating GatewayClass", func() {
		defer markTestDone(oc, ossmAndOLMResourcesCreated)
		// these will fail since no OLM Resources will be available
		if noOLM {
			g.Skip("Skip this test since it requires OLM resources")
		}

		// Validate OSSM is installed via OLM
		validateOLMBasedOSSM(oc, 20*time.Minute)
	})

	g.It("Ensure default gatewayclass is accepted", func() {
		defer markTestDone(oc, defaultGatewayclassAccepted)

		g.By("Check if default GatewayClass is accepted after OLM resources are successful")
		errCheck := checkGatewayClassCondition(oc, gatewayClassName, string(gatewayapiv1.GatewayClassConditionStatusAccepted), metav1.ConditionTrue)
		o.Expect(errCheck).NotTo(o.HaveOccurred(), "GatewayClass %q was not installed and accepted", gatewayClassName)
	})

	g.It("Ensure custom gatewayclass can be accepted", func() {
		defer markTestDone(oc, customGatewayclassAccepted)

		customGatewayClassName := "custom-gatewayclass"

		g.By("Create Custom GatewayClass")
		gatewayClass := buildGatewayClass(customGatewayClassName, gatewayClassControllerName)
		gwc, err := oc.AdminGatewayApiClient().GatewayV1().GatewayClasses().Create(context.TODO(), gatewayClass, metav1.CreateOptions{})
		if err != nil {
			e2e.Logf("Failed to create GatewayClass %q: %v; checking its status...", customGatewayClassName, err)
		}
		errCheck := checkGatewayClassCondition(oc, customGatewayClassName, string(gatewayapiv1.GatewayClassConditionStatusAccepted), metav1.ConditionTrue)
		o.Expect(errCheck).NotTo(o.HaveOccurred(), "GatewayClass %q was not installed and accepted", gwc.Name)

		if noOLM {
			g.By("Check the GatewayClass conditions")
			errCheck = checkGatewayClassCondition(oc, customGatewayClassName, gatewayClassControllerInstalledConditionType, metav1.ConditionTrue)
			o.Expect(errCheck).NotTo(o.HaveOccurred(), "GatewayClass %q does not have the ControllerInstalled condition", customGatewayClassName)

			errCheck = checkGatewayClassCondition(oc, customGatewayClassName, gatewayClassCRDsReadyConditionType, metav1.ConditionTrue)
			o.Expect(errCheck).NotTo(o.HaveOccurred(), "GatewayClass %q does not have the CRDsReady condition", customGatewayClassName)

			g.By("Confirm that the GatewayClass has the finalizer")
			errCheck = checkGatewayClassFinalizer(oc, customGatewayClassName, "openshift.io/ingress-operator-sail-finalizer")
			o.Expect(errCheck).NotTo(o.HaveOccurred(), "GatewayClass %q does not have the finalizer", customGatewayClassName)
		}

		g.By("Deleting Custom GatewayClass and confirming that it is no longer there")
		err = oc.AdminGatewayApiClient().GatewayV1().GatewayClasses().Delete(context.Background(), customGatewayClassName, metav1.DeleteOptions{})
		o.Expect(err).NotTo(o.HaveOccurred())

		// Wait for the GatewayClass to be fully deleted (finalizers processed)
		o.Eventually(func() bool {
			_, err := oc.AdminGatewayApiClient().GatewayV1().GatewayClasses().Get(context.Background(), customGatewayClassName, metav1.GetOptions{})
			return apierrors.IsNotFound(err)
		}).WithTimeout(1*time.Minute).WithPolling(2*time.Second).Should(o.BeTrue(), "custom-gatewayclass should be deleted")

		g.By("check if default gatewayClass is accepted")
		defaultCheck := checkGatewayClassCondition(oc, gatewayClassName, string(gatewayapiv1.GatewayClassConditionStatusAccepted), metav1.ConditionTrue)
		o.Expect(defaultCheck).NotTo(o.HaveOccurred())

		if !noOLM {
			g.By("Confirm that ISTIO CR is created and in healthy state")
			waitForIstioHealthy(oc, 20*time.Minute)
		}

		g.By("Confirm that the istiod deployment still exists")
		_, errIstio := checkIstiodExists(oc, 5*time.Minute)
		o.Expect(errIstio).NotTo(o.HaveOccurred(), "istiod deployment %s does not exist", istiodDeployment)

	})

	g.It("Ensure LB, service, and dnsRecord are created for a Gateway object", func() {
		defer markTestDone(oc, lbAndServiceAndDnsrecordAreCreated)

		g.By("Ensure default GatewayClass is accepted")
		errCheck := checkGatewayClassCondition(oc, gatewayClassName, string(gatewayapiv1.GatewayClassConditionStatusAccepted), metav1.ConditionTrue)
		o.Expect(errCheck).NotTo(o.HaveOccurred(), "GatewayClass %q was not installed and accepted", gatewayClassName)

		g.By("Getting the default domain")
		defaultIngressDomain, err := getDefaultIngressClusterDomainName(oc, time.Minute)
		o.Expect(err).NotTo(o.HaveOccurred(), "failed to find default domain name")
		defaultDomain := strings.Replace(defaultIngressDomain, "apps.", "gw-default.", 1)

		g.By("Create the default Gateway")
		gw := names.SimpleNameGenerator.GenerateName("gateway-")
		defer deleteGatewayAndWaitForCleanup(oc, gw)
		_, gwerr := createAndCheckGateway(oc, gw, gatewayClassName, defaultDomain, loadBalancerSupported)
		o.Expect(gwerr).NotTo(o.HaveOccurred(), "failed to create Gateway")

		g.By("Verify the gateway's LoadBalancer service and DNSRecords")
		if loadBalancerSupported {
			assertGatewayLoadbalancerReady(oc, gw, gw+"-openshift-default")
		}

		// check the dns record is created and status of the published dnsrecord of all zones are True
		if managedDNS {
			assertDNSRecordStatus(oc, gw)
		}
	})

	g.It("Ensure HTTPRoute object is created", func() {
		defer markTestDone(oc, httprouteObjectCreated)

		g.By("Ensure default GatewayClass is accepted")
		errCheck := checkGatewayClassCondition(oc, gatewayClassName, string(gatewayapiv1.GatewayClassConditionStatusAccepted), metav1.ConditionTrue)
		o.Expect(errCheck).NotTo(o.HaveOccurred(), "GatewayClass %q was not installed and accepted", gatewayClassName)

		g.By("Getting the default domain")
		defaultIngressDomain, err := getDefaultIngressClusterDomainName(oc, time.Minute)
		o.Expect(err).NotTo(o.HaveOccurred(), "Failed to find default domain name")
		customDomain := strings.Replace(defaultIngressDomain, "apps.", "gw-custom.", 1)

		g.By("Create a custom Gateway for the HTTPRoute")
		gw := names.SimpleNameGenerator.GenerateName("gateway-")
		defer deleteGatewayAndWaitForCleanup(oc, gw)
		_, gwerr := createAndCheckGateway(oc, gw, gatewayClassName, customDomain, loadBalancerSupported)
		o.Expect(gwerr).NotTo(o.HaveOccurred(), "Failed to create Gateway")

		// make sure the DNSRecord is ready to use
		if managedDNS {
			assertDNSRecordStatus(oc, gw)
		}

		g.By("Create the http route using the custom gateway")
		defaultRoutename := "test-hostname." + customDomain
		createHttpRoute(oc, gw, "test-httproute", defaultRoutename, "echo-pod-"+gw)

		g.By("Checking the http route using the default gateway is accepted")
		assertHttpRouteSuccessful(oc, gw, "test-httproute")

		g.By("Validating the http connectivity to the backend application")
		if loadBalancerSupported && managedDNS {
			assertHttpRouteConnection(defaultRoutename)
		}
	})

	g.It("Ensure GIE is enabled after creating an inferencePool CRD", func() {
		defer markTestDone(oc, gieEnabled)

		errCheck := checkGatewayClassCondition(oc, gatewayClassName, string(gatewayapiv1.GatewayClassConditionStatusAccepted), metav1.ConditionTrue)
		o.Expect(errCheck).NotTo(o.HaveOccurred(), "GatewayClass %q was not installed and accepted", gatewayClassName)

		g.By("Install the GIE CRD")
		err := oc.AsAdmin().Run("create").Args("-f", infPoolCRD).Execute()
		o.Expect(err).NotTo(o.HaveOccurred())

		g.By("Confirm istiod deployment contains the env variable")
		// check the istiod deployment so this test can be ran with and without gatewayAPIWithoutOLM featuregate
		waitIstioErr := wait.PollUntilContextTimeout(context.Background(), 1*time.Second, 5*time.Minute, false, func(context context.Context) (bool, error) {
			istiod, err := oc.AdminKubeClient().AppsV1().Deployments(ingressNamespace).Get(context, istiodDeployment, metav1.GetOptions{})
			if err != nil {
				e2e.Logf("Failed to get istiod deployment %q: %v; retrying...", istiodDeployment, err)
				return false, nil
			}
			envVar := istiod.Spec.Template.Spec.Containers[0].Env
			for _, env := range envVar {
				if env.Name == "ENABLE_GATEWAY_API_INFERENCE_EXTENSION" {
					if env.Value == "true" {
						e2e.Logf("GIE has been enabled, and the env variable is present in Istiod deployment resource")
						return true, nil
					}
				}
			}
			e2e.Logf("GIE env variable is not present, retrying...")
			return false, nil
		})
		o.Expect(waitIstioErr).NotTo(o.HaveOccurred(), "Timed out waiting for Istiod Deployment to have GIE env variable")

		g.By("Uninstall the GIE CRD and confirm the env variable is removed")
		err = oc.AsAdmin().Run("delete").Args("-f", infPoolCRD).Execute()
		o.Expect(err).NotTo(o.HaveOccurred())
		waitIstioErr = wait.PollUntilContextTimeout(context.Background(), 1*time.Second, 5*time.Minute, false, func(context context.Context) (bool, error) {
			istiod, err := oc.AdminKubeClient().AppsV1().Deployments(ingressNamespace).Get(context, istiodDeployment, metav1.GetOptions{})
			if err != nil {
				e2e.Logf("Failed to get istiod deployment %q: %v; retrying...", istiodDeployment, err)
				return false, nil
			}
			envVar := istiod.Spec.Template.Spec.Containers[0].Env
			for _, env := range envVar {
				if env.Name == "ENABLE_GATEWAY_API_INFERENCE_EXTENSION" {
					e2e.Logf("GIE env variable is still present in Istiod deployment resource, retrying...")
					return false, nil
				}
			}
			e2e.Logf("GIE env variable has been removed from the Istio resource")
			return true, nil
		})
		o.Expect(waitIstioErr).NotTo(o.HaveOccurred(), "Timed out waiting for Istiod to remove GIE env variable")
	})

	g.It("Ensure istiod deployment and the istio could be deleted and then get recreated [Serial]", func() {
		// delete the istiod deployment and then checked if it is restored
		g.By(fmt.Sprintf("Try to delete the istiod deployment in %s namespace", ingressNamespace))
		pollWaitDeploymentReady(oc, ingressNamespace, istiodDeployment)
		deployment, err := oc.AdminKubeClient().AppsV1().Deployments(ingressNamespace).Get(context.Background(), istiodDeployment, metav1.GetOptions{})
		o.Expect(err).NotTo(o.HaveOccurred())
		err = oc.AdminKubeClient().AppsV1().Deployments(ingressNamespace).Delete(context.Background(), istiodDeployment, metav1.DeleteOptions{})
		o.Expect(err).NotTo(o.HaveOccurred())

		g.By(fmt.Sprintf("Wait until the istiod deployment in %s namespace is automatically created successfully", ingressNamespace))
		pollWaitDeploymentCreated(oc, ingressNamespace, istiodDeployment, deployment.CreationTimestamp)

		if !noOLM {
			// delete the istio and check if it is restored
			g.By(fmt.Sprintf("Try to delete the istio %s", istioName))
			istioOriginalCreatedTimestamp, err := oc.AsAdmin().WithoutNamespace().Run("get").Args("-n", ingressNamespace, "istio/"+istioName, `-o=jsonpath={.metadata.creationTimestamp}`).Output()
			o.Expect(err).NotTo(o.HaveOccurred())
			_, err = oc.AsAdmin().WithoutNamespace().Run("delete").Args("-n", ingressNamespace, "istio/"+istioName).Output()
			o.Expect(err).NotTo(o.HaveOccurred())

			g.By(fmt.Sprintf("Wait until the the istiod %s is automatically created successfully", istioName))
			pollWaitIstioCreated(oc, ingressNamespace, istioName, istioOriginalCreatedTimestamp)
		} else {
			e2e.Logf("Not checking the Istio CR, due to NO OLM featuregate being enabled")
		}

	})

	g.It("Ensure gateway loadbalancer service and dnsrecords could be deleted and then get recreated [Serial]", func() {
		if !loadBalancerSupported || !managedDNS {
			g.Skip("Skipping LoadBalancer and DNS deletion test - platform does not support these features")
		}

		g.By("Getting the default domain for creating a custom Gateway")
		defaultIngressDomain, err := getDefaultIngressClusterDomainName(oc, time.Minute)
		o.Expect(err).NotTo(o.HaveOccurred(), "Failed to find default domain name")
		customDomain := strings.Replace(defaultIngressDomain, "apps.", "gw-custom.", 1)

		g.By("Create a custom Gateway")
		gw := names.SimpleNameGenerator.GenerateName("gateway-")
		defer deleteGatewayAndWaitForCleanup(oc, gw)
		_, gwerr := createAndCheckGateway(oc, gw, gatewayClassName, customDomain, loadBalancerSupported)
		o.Expect(gwerr).NotTo(o.HaveOccurred(), "Failed to create Gateway")

		// verify the gateway's LoadBalancer service
		assertGatewayLoadbalancerReady(oc, gw, gw+"-openshift-default")
		gatewayLbService := gw + "-openshift-default"

		// make sure the DNSRecord is ready to use.
		assertDNSRecordStatus(oc, gw)

		g.By(fmt.Sprintf("Try to delete the gateway lb service %s", gatewayLbService))
		lbService, err := oc.AdminKubeClient().CoreV1().Services(ingressNamespace).Get(context.Background(), gatewayLbService, metav1.GetOptions{})
		o.Expect(err).NotTo(o.HaveOccurred())
		err = oc.AdminKubeClient().CoreV1().Services(ingressNamespace).Delete(context.Background(), gatewayLbService, metav1.DeleteOptions{})
		o.Expect(err).NotTo(o.HaveOccurred())

		g.By(fmt.Sprintf("Wait until the gateway lb service %s is automatically recreated successfully", gatewayLbService))
		pollWaitGWLBServiceRecreated(oc, ingressNamespace, gatewayLbService, lbService.ObjectMeta.CreationTimestamp)

		// make sure the DNSRecord is ready to use.
		assertDNSRecordStatus(oc, gw)

		// delete the gateway dnsrecords then checked if it is restored
		g.By(fmt.Sprintf("Get some info of the gateway dnsrecords in %s namespace, then try to delete it", ingressNamespace))
		dnsrecordList, err := oc.AdminIngressClient().IngressV1().DNSRecords(ingressNamespace).List(context.Background(), metav1.ListOptions{})
		o.Expect(err).NotTo(o.HaveOccurred())

		dnsrecord, err := getGWDNSRecords(dnsrecordList, gw)
		o.Expect(err).NotTo(o.HaveOccurred())
		err = oc.AdminIngressClient().IngressV1().DNSRecords(ingressNamespace).Delete(context.Background(), dnsrecord.ObjectMeta.Name, metav1.DeleteOptions{})
		o.Expect(err).NotTo(o.HaveOccurred())

		g.By(fmt.Sprintf("Wait unitl the gateway dnsrecords in %s namespace is automatically created successfully", ingressNamespace))
		pollWaitGWDNSRecordsRecreated(oc, gw, ingressNamespace, getSortedString(dnsrecord.Spec.Targets), dnsrecord.ObjectMeta.CreationTimestamp)
	})
})

// shouldSkipGatewayAPITests checks if Gateway API tests should be skipped on this cluster.
// It returns (skip bool, reason string, err error). An error indicates a failure to
// determine skip status and should be treated as a test failure, not a skip.
// This function avoids calling g.Skip() or o.Expect() so it is safe to call from
// upgrade test Skip() methods that run outside of Ginkgo leaf nodes.
func shouldSkipGatewayAPITests(oc *exutil.CLI, noOLM bool) (bool, string, error) {
	// TODO: Determine if we can enable and start testing OKD with Sail Library
	isokd, err := isOKD(oc)
	if err != nil {
		return false, "", fmt.Errorf("failed to determine if release is OKD: %v", err)
	}
	if isokd {
		return true, "Skipping on OKD cluster as OSSM is not available as a community operator", nil
	}

	infra, err := oc.AdminConfigClient().ConfigV1().Infrastructures().Get(context.Background(), "cluster", metav1.GetOptions{})
	if err != nil {
		return false, "", fmt.Errorf("failed to get infrastructure: %v", err)
	}

	if infra.Status.PlatformStatus == nil {
		return false, "", fmt.Errorf("infrastructure PlatformStatus is nil")
	}
	platformType := infra.Status.PlatformStatus.Type
	switch platformType {
	case configv1.AWSPlatformType,
		configv1.AzurePlatformType,
		configv1.GCPPlatformType,
		configv1.IBMCloudPlatformType,
		configv1.VSpherePlatformType,
		configv1.BareMetalPlatformType,
		configv1.EquinixMetalPlatformType:
		// supported
	default:
		return true, fmt.Sprintf("Skipping on unsupported platform type %q", platformType), nil
	}

	ipv6, err := isIPv6OrDualStack(oc)
	if err != nil {
		return false, "", fmt.Errorf("failed to check IPv6/dual-stack: %v", err)
	}
	if ipv6 {
		return true, "Skipping Gateway API tests on IPv6/dual-stack cluster", nil
	}

	if !noOLM {
		enabled, err := exutil.AllCapabilitiesEnabled(oc, olmCapabilities...)
		if err != nil {
			return false, "", fmt.Errorf("failed to check OLM capabilities: %v", err)
		}
		if !enabled {
			return true, "Skipping: OLM/Marketplace capabilities are not enabled and GatewayAPIWithoutOLM is not enabled", nil
		}
	}

	return false, "", nil
}

// getPlatformCapabilities returns platform capabilities for LoadBalancer services and managed DNS.
func getPlatformCapabilities(oc *exutil.CLI) (loadBalancerSupported bool, managedDNS bool) {
	infra, err := oc.AdminConfigClient().ConfigV1().Infrastructures().Get(context.Background(), "cluster", metav1.GetOptions{})
	o.Expect(err).NotTo(o.HaveOccurred())
	o.Expect(infra.Status.PlatformStatus).NotTo(o.BeNil())

	switch infra.Status.PlatformStatus.Type {
	case configv1.AWSPlatformType, configv1.AzurePlatformType, configv1.GCPPlatformType, configv1.IBMCloudPlatformType:
		loadBalancerSupported = true
	case configv1.VSpherePlatformType, configv1.BareMetalPlatformType, configv1.EquinixMetalPlatformType:
		loadBalancerSupported = false
	}

	managedDNS = isDNSManaged(oc)

	e2e.Logf("Platform: %s, LoadBalancer supported: %t, DNS managed: %t", infra.Status.PlatformStatus.Type, loadBalancerSupported, managedDNS)
	return loadBalancerSupported, managedDNS
}

// isDNSManaged checks if the cluster has DNS zones configured (public or private).
// On platforms like vSphere without external DNS, DNS records cannot be managed.
func isDNSManaged(oc *exutil.CLI) bool {
	dnsConfig, err := oc.AdminConfigClient().ConfigV1().DNSes().Get(context.Background(), "cluster", metav1.GetOptions{})
	o.Expect(err).NotTo(o.HaveOccurred(), "Failed to get DNS config")
	return dnsConfig.Spec.PrivateZone != nil || dnsConfig.Spec.PublicZone != nil
}

// isIPv6OrDualStack checks if the cluster is using IPv6 or dual-stack networking.
// Returns true if any ServiceNetwork CIDR is IPv6 (indicates IPv6-only or dual-stack).
func isIPv6OrDualStack(oc *exutil.CLI) (bool, error) {
	networkConfig, err := oc.AdminOperatorClient().OperatorV1().Networks().Get(context.Background(), "cluster", metav1.GetOptions{})
	if err != nil {
		return false, fmt.Errorf("failed to get network config: %v", err)
	}

	for _, cidr := range networkConfig.Spec.ServiceNetwork {
		if utilnet.IsIPv6CIDRString(cidr) {
			return true, nil
		}
	}
	return false, nil
}

// gatewayAPIWithoutOLMFeatureGate is the name of the feature gate that selects
// CIO-based (NO-OLM) Gateway API provisioning.  The name is spelled out rather
// than taken from the vendored openshift/api features package so that this
// helper keeps compiling after the graduated gate is removed from that package.
const gatewayAPIWithoutOLMFeatureGate = "GatewayAPIWithoutOLM"

// gatewayAPIWithoutOLMGateState describes what the FeatureGate status reports
// for the GatewayAPIWithoutOLM feature gate at a particular version.
type gatewayAPIWithoutOLMGateState string

const (
	gatewayAPIWithoutOLMGateEnabled gatewayAPIWithoutOLMGateState = "enabled"
	// gatewayAPIWithoutOLMGateRemoved means the status for the version lists
	// feature gates but not this one, which happens once the gate has been
	// removed after graduation; the feature is then always on.  Releases from
	// before the gate existed would look the same, but every release that this
	// branch tests or upgrades from lists the gate.
	gatewayAPIWithoutOLMGateRemoved  gatewayAPIWithoutOLMGateState = "removed"
	gatewayAPIWithoutOLMGateDisabled gatewayAPIWithoutOLMGateState = "disabled"
	// gatewayAPIWithoutOLMGateUnknown means the status has no populated entry
	// for the version, for example while an upgrade is still in progress.
	gatewayAPIWithoutOLMGateUnknown gatewayAPIWithoutOLMGateState = "unknown"
)

// gatewayAPIWithoutOLMState returns the state of the GatewayAPIWithoutOLM
// feature gate in the given FeatureGate status details for version.
func gatewayAPIWithoutOLMState(details []configv1.FeatureGateDetails, version string) gatewayAPIWithoutOLMGateState {
	for _, fg := range details {
		if fg.Version != version || (len(fg.Enabled) == 0 && len(fg.Disabled) == 0) {
			continue
		}
		for _, enabledFG := range fg.Enabled {
			if enabledFG.Name == gatewayAPIWithoutOLMFeatureGate {
				return gatewayAPIWithoutOLMGateEnabled
			}
		}
		for _, disabledFG := range fg.Disabled {
			if disabledFG.Name == gatewayAPIWithoutOLMFeatureGate {
				return gatewayAPIWithoutOLMGateDisabled
			}
		}
		return gatewayAPIWithoutOLMGateRemoved
	}
	return gatewayAPIWithoutOLMGateUnknown
}

// isNoOLMFeatureGateEnabled reports whether Gateway API is provisioned without
// OLM on the cluster's desired version: true when the GatewayAPIWithoutOLM gate
// is enabled or has been removed after graduation, and false when it is
// explicitly disabled.  If the FeatureGate status does not yet have an entry for
// the desired version, it waits briefly and then returns an error instead of
// guessing.
func isNoOLMFeatureGateEnabled(oc *exutil.CLI) (bool, error) {
	var (
		currentVersion string
		state          gatewayAPIWithoutOLMGateState
		statusVersions []string
	)
	err := wait.PollUntilContextTimeout(context.Background(), 5*time.Second, 2*time.Minute, true, func(ctx context.Context) (bool, error) {
		cv, err := oc.AdminConfigClient().ConfigV1().ClusterVersions().Get(ctx, "version", metav1.GetOptions{})
		if err != nil {
			return false, fmt.Errorf("failed to get ClusterVersion: %v", err)
		}
		currentVersion = cv.Status.Desired.Version

		fgs, err := oc.AdminConfigClient().ConfigV1().FeatureGates().Get(ctx, "cluster", metav1.GetOptions{})
		if err != nil {
			return false, fmt.Errorf("failed to get cluster FeatureGates: %v", err)
		}
		statusVersions = nil
		for _, fg := range fgs.Status.FeatureGates {
			statusVersions = append(statusVersions, fg.Version)
		}
		state = gatewayAPIWithoutOLMState(fgs.Status.FeatureGates, currentVersion)
		if state == gatewayAPIWithoutOLMGateUnknown {
			e2e.Logf("FeatureGate status has no entry for desired version %s yet (versions present: %v)", currentVersion, statusVersions)
			return false, nil
		}
		return true, nil
	})
	if err != nil {
		if wait.Interrupted(err) {
			return false, fmt.Errorf("cannot determine the %s feature gate state: FeatureGate status has no entry for desired version %q (versions present: %v)", gatewayAPIWithoutOLMFeatureGate, currentVersion, statusVersions)
		}
		return false, err
	}

	e2e.Logf("%s featuregate is %s for version %s", gatewayAPIWithoutOLMFeatureGate, state, currentVersion)
	return state != gatewayAPIWithoutOLMGateDisabled, nil
}

func waitForIstioHealthy(oc *exutil.CLI, timeout time.Duration) {
	err := wait.PollUntilContextTimeout(context.Background(), 10*time.Second, timeout, false, func(context context.Context) (bool, error) {
		istioStatus, errIstio := oc.AsAdmin().Run("get").Args("istio", istioName, "-o=jsonpath={.status.state}").Output()
		if errIstio != nil {
			e2e.Logf("Failed to get Istio CR %q: %v; retrying...", istioName, errIstio)
			return false, nil
		}
		if istioStatus != "Healthy" {
			e2e.Logf("Istio CR %q is not healthy, retrying...", istioName)
			return false, nil
		}
		e2e.Logf("Istio CR %q is healthy", istioName)
		return true, nil
	})
	o.Expect(err).NotTo(o.HaveOccurred(), "Istio CR %q did not reach healthy state within %v", istioName, timeout)
}

// buildGatewayClass initializes the GatewayClass and returns its address.
func buildGatewayClass(name, controllerName string) *gatewayapiv1.GatewayClass {
	return &gatewayapiv1.GatewayClass{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Spec: gatewayapiv1.GatewayClassSpec{
			ControllerName: gatewayapiv1.GatewayController(controllerName),
		},
	}
}

// createAndCheckGateway build and creates the Gateway.
func createAndCheckGateway(oc *exutil.CLI, gwname, gwclassname, domain string, loadBalancerSupported bool) (*gatewayapiv1.Gateway, error) {
	// Build the gateway object
	gatewaybuild := buildGateway(gwname, ingressNamespace, gwclassname, "All", domain)

	// Create the gateway object
	_, errGwObj := oc.AdminGatewayApiClient().GatewayV1().Gateways(ingressNamespace).Create(context.TODO(), gatewaybuild, metav1.CreateOptions{})
	if errGwObj != nil {
		return nil, errGwObj
	}

	// Confirm the gateway is up and running
	return checkGatewayStatus(oc, gwname, ingressNamespace, loadBalancerSupported)
}

func checkGatewayStatus(oc *exutil.CLI, gwname, ingressNameSpace string, loadBalancerSupported bool) (*gatewayapiv1.Gateway, error) {
	// Determine which condition to wait for based on platform capabilities
	// Without LoadBalancer support, Gateway reaches Accepted but not Programmed (reason: AddressNotAssigned)
	var expectedCondition gatewayapiv1.GatewayConditionType
	if loadBalancerSupported {
		expectedCondition = gatewayapiv1.GatewayConditionProgrammed
	} else {
		expectedCondition = gatewayapiv1.GatewayConditionAccepted
	}

	programmedGateway := &gatewayapiv1.Gateway{}
	timeout := 20 * time.Minute
	if err := wait.PollUntilContextTimeout(context.Background(), 10*time.Second, timeout, false, func(context context.Context) (bool, error) {
		gateway, err := oc.AdminGatewayApiClient().GatewayV1().Gateways(ingressNameSpace).Get(context, gwname, metav1.GetOptions{})
		if err != nil {
			e2e.Logf("Failed to get gateway %q: %v, retrying...", gwname, err)
			return false, nil
		}
		for _, condition := range gateway.Status.Conditions {
			if condition.Type == string(expectedCondition) {
				if condition.Status == metav1.ConditionTrue {
					e2e.Logf("Gateway %q has condition %s=True", gwname, expectedCondition)
					programmedGateway = gateway
					return true, nil
				}
			}
		}
		e2e.Logf("Found gateway %q but condition %s is not yet True, retrying...", gwname, expectedCondition)
		return false, nil
	}); err != nil {
		return nil, fmt.Errorf("timed out after %v waiting for gateway %q to have condition %s=True: %w", timeout, gwname, expectedCondition, err)
	}
	e2e.Logf("Gateway %q successfully has condition %s=True", gwname, expectedCondition)
	return programmedGateway, nil
}

// buildGateway initializes the Gateway and returns its address.
func buildGateway(name, namespace, gcname, fromNs, domain string) *gatewayapiv1.Gateway {
	hostname := gatewayapiv1.Hostname("*." + domain)
	fromNamespace := gatewayapiv1.FromNamespaces(fromNs)
	// Tell the gateway listener to allow routes from the namespace/s in the fromNamespaces variable, which could be "All".
	allowedRoutes := gatewayapiv1.AllowedRoutes{Namespaces: &gatewayapiv1.RouteNamespaces{From: &fromNamespace}}
	listener1 := gatewayapiv1.Listener{Name: "http", Hostname: &hostname, Port: 80, Protocol: "HTTP", AllowedRoutes: &allowedRoutes}

	return &gatewayapiv1.Gateway{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace},
		Spec: gatewayapiv1.GatewaySpec{
			GatewayClassName: gatewayapiv1.ObjectName(gcname),
			Listeners:        []gatewayapiv1.Listener{listener1},
		},
	}
}

// assertGatewayLoadbalancerReady verifies that the given gateway has the service's load balancer address assigned,
// and returns that address so callers can reach the gateway directly without depending on public DNS propagation
// of the gateway's own hostname (see assertHttpRouteConnectionViaAddress).
func assertGatewayLoadbalancerReady(oc *exutil.CLI, gwName, gwServiceName string) string {
	// check gateway LB service, note that External-IP might be hostname (AWS) or IP (Azure/GCP)
	var lbAddress string
	err := wait.PollUntilContextTimeout(context.Background(), 1*time.Second, loadBalancerReadyTimeout, false, func(context context.Context) (bool, error) {
		lbService, err := oc.AdminKubeClient().CoreV1().Services(ingressNamespace).Get(context, gwServiceName, metav1.GetOptions{})
		if err != nil {
			e2e.Logf("Failed to get service %q: %v, retrying...", gwServiceName, err)
			return false, nil
		}
		if len(lbService.Status.LoadBalancer.Ingress) == 0 {
			e2e.Logf("Service %q has no load balancer; retrying...", gwServiceName)
			return false, nil
		}
		if lbService.Status.LoadBalancer.Ingress[0].Hostname != "" {
			lbAddress = lbService.Status.LoadBalancer.Ingress[0].Hostname
		} else {
			lbAddress = lbService.Status.LoadBalancer.Ingress[0].IP
		}
		if lbAddress == "" {
			e2e.Logf("No load balancer address for service %q, retrying", gwServiceName)
			return false, nil
		}
		e2e.Logf("Got load balancer address for service %q: %v", gwServiceName, lbAddress)

		gw, err := oc.AdminGatewayApiClient().GatewayV1().Gateways(ingressNamespace).Get(context, gwName, metav1.GetOptions{})
		if err != nil {
			e2e.Logf("Failed to get gateway %q: %v; retrying...", err, gwName)
			return false, nil
		}
		for _, gwAddr := range gw.Status.Addresses {
			if gwAddr.Value == lbAddress {
				return true, nil
			}
		}

		e2e.Logf("Gateway %q does not have service load balancer address, retrying...", gwName)
		return false, nil
	})
	o.Expect(err).NotTo(o.HaveOccurred(), "Timed out waiting for gateway %q to get load balancer address of service %q", gwName, gwServiceName)
	return lbAddress
}

// assertDNSRecordStatus polls until the DNSRecord's status in the default operand namespace is True.
func assertDNSRecordStatus(oc *exutil.CLI, gatewayName string) {
	// find the DNS Record and confirm its zone status is True
	err := wait.PollUntilContextTimeout(context.Background(), 2*time.Second, 10*time.Minute, false, func(context context.Context) (bool, error) {
		gatewayDNSRecord := &operatoringressv1.DNSRecord{}
		gatewayDNSRecords, err := oc.AdminIngressClient().IngressV1().DNSRecords(ingressNamespace).List(context, metav1.ListOptions{})
		if err != nil {
			e2e.Logf("Failed to list DNS records for gateway %q: %v, retrying...", gatewayName, err)
			return false, nil
		}

		// get the desired DNS records of the given gateway
		for _, record := range gatewayDNSRecords.Items {
			if record.Labels["gateway.networking.k8s.io/gateway-name"] == gatewayName {
				gatewayDNSRecord = &record
				break
			}
		}

		// checking the gateway DNS record status
		for _, zone := range gatewayDNSRecord.Status.Zones {
			for _, condition := range zone.Conditions {
				if condition.Type == "Published" && condition.Status == "True" {
					return true, nil
				}
			}
		}
		e2e.Logf("DNS record %q is not ready, retrying...", gatewayDNSRecord.Name)
		return false, nil
	})
	o.Expect(err).NotTo(o.HaveOccurred(), "Timed out waiting for gateway %q DNSRecord to become ready", gatewayName)
}

// createHttpRoute checks if the HTTPRoute can be created.
// If it can't an error is returned.
func createHttpRoute(oc *exutil.CLI, gwName, routeName, hostname, backendRefname string) (*gatewayapiv1.HTTPRoute, error) {
	namespace := oc.Namespace()
	gateway, errGwStatus := oc.AdminGatewayApiClient().GatewayV1().Gateways(ingressNamespace).Get(context.TODO(), gwName, metav1.GetOptions{})
	if errGwStatus != nil || gateway == nil {
		e2e.Failf("Unable to create httpRoute, no gateway available during route assertion %v", errGwStatus)
	}

	// Create the backend (deployment and service) needed for the route to have resolvedRefs=true.
	// The httproute, service, and deployment are cleaned up when the namespace is automatically deleted.
	// buildEchoDeployment builds a deployment that listens on port 8080.
	// Use admin client to create deployment, service and httproute.
	echoDeployment := buildEchoDeployment(backendRefname, namespace)
	_, deployErr := oc.AdminKubeClient().AppsV1().Deployments(namespace).Create(context.TODO(), echoDeployment, metav1.CreateOptions{})
	o.Expect(deployErr).NotTo(o.HaveOccurred())

	// Wait for deployment to be ready
	deployReadyErr := wait.PollUntilContextTimeout(context.Background(), 1*time.Second, 2*time.Minute, false, func(context context.Context) (bool, error) {
		dep, err := oc.AdminKubeClient().AppsV1().Deployments(namespace).Get(context, backendRefname, metav1.GetOptions{})
		if err != nil {
			return false, nil
		}
		if dep.Status.ReadyReplicas > 0 {
			e2e.Logf("Deployment %s is ready with %d replicas", backendRefname, dep.Status.ReadyReplicas)
			return true, nil
		}
		e2e.Logf("Waiting for deployment %s to be ready...", backendRefname)
		return false, nil
	})
	o.Expect(deployReadyErr).NotTo(o.HaveOccurred(), "Deployment %s never became ready", backendRefname)

	// buildEchoService builds a service that targets port 8080.
	echoService := buildEchoService(backendRefname, namespace, echoDeployment.Spec.Template.ObjectMeta.Labels)
	_, echoServiceErr := oc.AdminKubeClient().CoreV1().Services(namespace).Create(context.Background(), echoService, metav1.CreateOptions{})
	o.Expect(echoServiceErr).NotTo(o.HaveOccurred())

	// Create the HTTPRoute
	buildHTTPRoute := buildHTTPRoute(routeName, namespace, gateway.Name, ingressNamespace, hostname, backendRefname)
	httpRoute, err := oc.GatewayApiClient().GatewayV1().HTTPRoutes(namespace).Create(context.Background(), buildHTTPRoute, metav1.CreateOptions{})
	o.Expect(err).NotTo(o.HaveOccurred())

	// Confirm the HTTPRoute is up
	waitErr := wait.PollUntilContextTimeout(context.Background(), 1*time.Second, 4*time.Minute, false, func(context context.Context) (bool, error) {
		checkHttpRoute, err := oc.GatewayApiClient().GatewayV1().HTTPRoutes(namespace).Get(context, httpRoute.Name, metav1.GetOptions{})
		if err != nil {
			e2e.Logf("Failed to get HTTPRoute %q: %v; retrying...", httpRoute.Name, err)
			return false, nil
		}
		if len(checkHttpRoute.Status.Parents) > 0 {
			for _, condition := range checkHttpRoute.Status.Parents[0].Conditions {
				if condition.Type == string(gatewayapiv1.RouteConditionAccepted) {
					if condition.Status == metav1.ConditionTrue {
						return true, nil
					}
				}
			}
		}
		e2e.Logf("HTTPRoute %s is not ready, retrying...", checkHttpRoute.Name)
		return false, nil
	})
	if waitErr != nil {
		e2e.Failf("HTTPRoute never ready")
	}
	return httpRoute, nil
}

// buildEchoPod returns a pod definition for an socat-based echo server.
func buildEchoPod(name, namespace string) *corev1.Pod {
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Labels: map[string]string{
				"app": name,
			},
			Name:      name,
			Namespace: namespace,
		},
		Spec: corev1.PodSpec{
			Containers: []corev1.Container{
				{
					// Note that HTTP/1.0 will strip the HSTS response header
					Args: []string{
						"TCP4-LISTEN:8080,reuseaddr,fork",
						`EXEC:'/bin/bash -c \"printf \\\"HTTP/1.0 200 OK\r\n\r\n\\\"; sed -e \\\"/^\r/q\\\"\"'`,
					},
					Command: []string{"/bin/socat"},
					Image:   "image-registry.openshift-image-registry.svc:5000/openshift/tools:latest",
					Name:    "echo",
					Ports: []corev1.ContainerPort{
						{
							ContainerPort: int32(8080),
							Protocol:      corev1.ProtocolTCP,
						},
					},
					SecurityContext: &corev1.SecurityContext{
						AllowPrivilegeEscalation: pointer.Bool(false),
						Capabilities: &corev1.Capabilities{
							Drop: []corev1.Capability{"ALL"},
						},
						RunAsNonRoot: pointer.Bool(true),
						SeccompProfile: &corev1.SeccompProfile{
							Type: corev1.SeccompProfileTypeRuntimeDefault,
						},
					},
				},
			},
		},
	}
}

// buildEchoDeployment returns a deployment for an socat-based echo server.
func buildEchoDeployment(name, namespace string) *appsv1.Deployment {
	pod := buildEchoPod(name, namespace)
	return &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: namespace,
		},
		Spec: appsv1.DeploymentSpec{
			Replicas: pointer.Int32(1),
			Selector: &metav1.LabelSelector{
				MatchLabels: pod.ObjectMeta.Labels,
			},
			Template: corev1.PodTemplateSpec{
				ObjectMeta: pod.ObjectMeta,
				Spec:       pod.Spec,
			},
		},
	}
}

// buildEchoService returns a service definition for an HTTP service.
func buildEchoService(name, namespace string, labels map[string]string) *corev1.Service {
	return &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: namespace,
		},
		Spec: corev1.ServiceSpec{
			Ports: []corev1.ServicePort{
				{
					Name:       "http",
					Port:       int32(80),
					Protocol:   corev1.ProtocolTCP,
					TargetPort: intstr.FromInt(8080),
				},
			},
			Selector: labels,
		},
	}
}

// buildHTTPRoute initializes the HTTPRoute and returns its address.
func buildHTTPRoute(routeName, namespace, parentgateway, parentNamespace, hostname, backendRefname string) *gatewayapiv1.HTTPRoute {
	parentns := gatewayapiv1.Namespace(parentNamespace)
	parent := gatewayapiv1.ParentReference{Name: gatewayapiv1.ObjectName(parentgateway), Namespace: &parentns}
	port := gatewayapiv1.PortNumber(int32(80))
	rule := gatewayapiv1.HTTPRouteRule{
		BackendRefs: []gatewayapiv1.HTTPBackendRef{{
			BackendRef: gatewayapiv1.BackendRef{
				BackendObjectReference: gatewayapiv1.BackendObjectReference{
					Name: gatewayapiv1.ObjectName(backendRefname),
					Port: &port,
				},
			},
		}},
	}

	return &gatewayapiv1.HTTPRoute{
		ObjectMeta: metav1.ObjectMeta{Name: routeName, Namespace: namespace},
		Spec: gatewayapiv1.HTTPRouteSpec{
			CommonRouteSpec: gatewayapiv1.CommonRouteSpec{ParentRefs: []gatewayapiv1.ParentReference{parent}},
			Hostnames:       []gatewayapiv1.Hostname{gatewayapiv1.Hostname(hostname)},
			Rules:           []gatewayapiv1.HTTPRouteRule{rule},
		},
	}
}

// assertHttpRouteSuccessful checks if the http route was created and has parent conditions that indicate
// it was accepted successfully.  A parent is usually a gateway.  Returns an error not accepted and/or not resolved.
func assertHttpRouteSuccessful(oc *exutil.CLI, gwName, name string) (*gatewayapiv1.HTTPRoute, error) {
	namespace := oc.Namespace()
	checkHttpRoute := &gatewayapiv1.HTTPRoute{}
	gateway, errGwStatus := oc.AdminGatewayApiClient().GatewayV1().Gateways(ingressNamespace).Get(context.TODO(), gwName, metav1.GetOptions{})
	if errGwStatus != nil || gateway == nil {
		e2e.Failf("Unable to assert httproute, no gateway available, error %v", errGwStatus)
	}

	// Wait up to 4 minutes for parent(s) to update.
	err := wait.PollUntilContextTimeout(context.Background(), 2*time.Second, 4*time.Minute, false, func(context context.Context) (bool, error) {
		checkHttpRoute, err := oc.GatewayApiClient().GatewayV1().HTTPRoutes(namespace).Get(context, name, metav1.GetOptions{})
		if err != nil {
			e2e.Logf("Failed to get HTTPRoute %s/%s: %v; retrying...", namespace, name, err)
			return false, nil
		}

		numParents := len(checkHttpRoute.Status.Parents)
		if numParents == 0 {
			e2e.Logf("HTTPRoute %s/%s has no parent conditions, retrying...", namespace, name)
			return false, nil
		}
		e2e.Logf("Found httproute %s/%s with %d parent/s", namespace, name, numParents)
		return true, nil
	})
	if err != nil {
		return nil, err
	}
	e2e.Logf("HTTPRoute %s/%s successful", namespace, name)
	return checkHttpRoute, nil
}

// assertHttpRouteConnection checks if the http route of the given name replies successfully,
// and returns an error if not
func assertHttpRouteConnection(hostname string) {
	// Create the http client to check the response status code.
	client := &http.Client{
		Timeout: 10 * time.Second,
		Transport: &http.Transport{
			TLSClientConfig: &tls.Config{InsecureSkipVerify: true},
		},
	}

	err := wait.PollUntilContextTimeout(context.Background(), 20*time.Second, dnsResolutionTimeout, false, func(context context.Context) (bool, error) {
		_, err := net.LookupHost(hostname)
		if err != nil {
			e2e.Logf("[%v] Failed to resolve HTTP route's hostname %q: %v, retrying...", time.Now(), hostname, err)
			return false, nil
		}
		return true, nil
	})
	o.Expect(err).NotTo(o.HaveOccurred(), "Timed out waiting for HTTP route's hostname %q to be resolved: %v", hostname, err)

	// Wait for http route to respond, and when it does, check for the status code.
	err = wait.PollUntilContextTimeout(context.Background(), 5*time.Second, 5*time.Minute, false, func(context context.Context) (bool, error) {
		statusCode, err := getHttpResponse(client, hostname)
		if err != nil {
			e2e.Logf("HTTP GET request to %q failed: %v, retrying...", hostname, err)
			return false, nil
		}
		if statusCode != http.StatusOK {
			e2e.Logf("Unexpected status code for HTTP GET request to %q: %v, retrying...", hostname, statusCode)
			return false, nil // retry on 503 as pod/service may not be ready
		}
		return true, nil
	})
	o.Expect(err).NotTo(o.HaveOccurred(), "Timed out waiting for successful HTTP GET response from %q: %v", hostname, err)
}

// assertHttpRouteConnectionViaAddress checks HTTP reachability by connecting
// directly to the load balancer address and overriding the Host header,
// mirroring the approach classic Route reachability tests use (see
// expectRouteStatusCodeExec in scoped.go). This avoids depending on public
// DNS propagation of the route's own hostname, which can lag well behind
// the load balancer's own (already-resolvable) address.
func assertHttpRouteConnectionViaAddress(lbAddress, hostname string) {
	client := &http.Client{
		Timeout: 10 * time.Second,
	}

	err := wait.PollUntilContextTimeout(context.Background(), 5*time.Second, 5*time.Minute, false, func(ctx context.Context) (bool, error) {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+lbAddress+"/", nil)
		if err != nil {
			return false, err
		}
		req.Host = hostname

		resp, err := client.Do(req)
		if err != nil {
			e2e.Logf("HTTP GET request to %q (Host: %q) failed: %v, retrying...", lbAddress, hostname, err)
			return false, nil
		}
		defer resp.Body.Close()

		if resp.StatusCode != http.StatusOK {
			e2e.Logf("Unexpected status code for HTTP GET request to %q (Host: %q): %v, retrying...", lbAddress, hostname, resp.StatusCode)
			return false, nil
		}
		return true, nil
	})
	o.Expect(err).NotTo(o.HaveOccurred(), "Timed out waiting for successful HTTP GET response from %q (Host: %q): %v", lbAddress, hostname, err)
}

func getHttpResponse(client *http.Client, hostname string) (int, error) {
	// Send the HTTP request.
	response, err := client.Get("http://" + hostname)
	if err != nil {
		return 0, err
	}

	// Close response body.
	defer response.Body.Close()

	return response.StatusCode, nil
}

// Check for the existence of the okd-scos string in the version name to determine if it is OKD
func isOKD(oc *exutil.CLI) (bool, error) {
	current, err := exutil.GetCurrentVersion(context.TODO(), oc.AdminConfig())
	if err != nil {
		return false, err
	}
	if strings.Contains(current, "okd-scos") {
		return true, nil
	}
	return false, nil
}

// annotationKeyForTest returns the key for an annotation on the default
// gatewayclass that indicates whether the specified test is done.
func annotationKeyForTest(testName string) string {
	return fmt.Sprintf("test-%s-done", testName)
}

// markTestDone adds an annotation to the default gatewayclass that all the
// GatewayAPIController tests use to indicate that a particular test has ended.
// These annotations are used to determine whether it is safe to clean up the
// gatewayclass and other shared resources.
func markTestDone(oc *exutil.CLI, testName string) {
	err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
		gwc, err := oc.AdminGatewayApiClient().GatewayV1().GatewayClasses().Get(context.Background(), gatewayClassName, metav1.GetOptions{})
		if err != nil {
			return err
		}

		if gwc.Annotations == nil {
			gwc.Annotations = map[string]string{}
		}
		gwc.Annotations[annotationKeyForTest(testName)] = ""
		_, err = oc.AdminGatewayApiClient().GatewayV1().GatewayClasses().Update(context.Background(), gwc, metav1.UpdateOptions{})
		return err
	})
	o.Expect(err).NotTo(o.HaveOccurred())
}

// checkAllTestsDone checks the annotations on the default gatewayclass that all
// the GatewayAPIController tests use to determine whether all the tests are
// done.
func checkAllTestsDone(oc *exutil.CLI) bool {
	gwc, err := oc.AdminGatewayApiClient().GatewayV1().GatewayClasses().Get(context.Background(), gatewayClassName, metav1.GetOptions{})
	o.Expect(err).NotTo(o.HaveOccurred())

	for _, testName := range testNames {
		if _, ok := gwc.Annotations[annotationKeyForTest(testName)]; !ok {
			return false
		}
	}

	return true
}

// getNestedString returns a string value of a nested field value of an
// unstructured.Unstructured object.  If the named field is of a non-string
// type, getNestedString returns the empty string.
func getNestedString(obj map[string]any, field string) string {
	val, found, err := unstructured.NestedString(obj, field)
	if !found || err != nil {
		return ""
	}
	return val
}

// extractObjectReference returns a ObjectReference value of a nested field
// value of an unstructured.Unstructured object.
func extractObjectReference(v map[string]any) corev1.ObjectReference {
	return corev1.ObjectReference{
		Kind:            getNestedString(v, "kind"),
		Namespace:       getNestedString(v, "namespace"),
		Name:            getNestedString(v, "name"),
		UID:             types.UID(getNestedString(v, "uid")),
		APIVersion:      getNestedString(v, "apiVersion"),
		ResourceVersion: getNestedString(v, "resourceVersion"),
		FieldPath:       getNestedString(v, "fieldPath"),
	}
}

// used to wait for a deployment is ready
func pollWaitDeploymentReady(oc *exutil.CLI, ns, deploymentName string) {
	err := wait.Poll(3*time.Second, 300*time.Second, func() (bool, error) {
		deployment, err := oc.AdminKubeClient().AppsV1().Deployments(ns).Get(context.Background(), deploymentName, metav1.GetOptions{})
		if err != nil {
			e2e.Logf("Failed to get %q deployment: %v, retrying...", deploymentName, err)
			return false, nil
		}

		if readyReplicas := deployment.Status.ReadyReplicas; readyReplicas < 1 {
			e2e.Logf(`The deployment %s in %s namespace is not ready(ReadyReplicas: %v), retrying...`, deploymentName, ns, readyReplicas)
			return false, nil
		}

		return true, nil
	})
	o.Expect(err).NotTo(o.HaveOccurred())
}

// used to wait for a deployment is automatically recreated
func pollWaitDeploymentCreated(oc *exutil.CLI, ns, deploymentName string, originalCreatedTime metav1.Time) {
	err := wait.Poll(3*time.Second, 300*time.Second, func() (bool, error) {
		deployment, err := oc.AdminKubeClient().AppsV1().Deployments(ns).Get(context.Background(), deploymentName, metav1.GetOptions{})
		if err != nil {
			e2e.Logf("Failed to get %q deployment: %v, retrying...", deploymentName, err)
			return false, nil
		}

		if deployment.CreationTimestamp == originalCreatedTime {
			e2e.Logf("Orignal deployment %q in namespace %q is not deleted yet, retrying...", deploymentName, ns)
			return false, nil
		}

		if readyReplicas := deployment.Status.ReadyReplicas; readyReplicas < 1 {
			e2e.Logf(`The deployment %s in %s namespace is not ready(ReadyReplicas: %v), retrying...`, deploymentName, ns, readyReplicas)
			return false, nil
		}

		return true, nil
	})
	o.Expect(err).NotTo(o.HaveOccurred())
}

// used to wait for the istio is created successfully by checking its readyReplicas
func pollWaitIstioCreated(oc *exutil.CLI, ingressNamespace, istioName, originalCreatedTimestamp string) {
	err := wait.Poll(3*time.Second, 300*time.Second, func() (bool, error) {
		readyReplicasStr, err := oc.AsAdmin().WithoutNamespace().Run("get").Args("-n", ingressNamespace, "istio/"+istioName, `-o=jsonpath={.status.revisions.ready}`).Output()
		if err != nil {
			e2e.Logf("Failed to check istio %q, error: %v, retrying...", istioName, err)
			return false, nil
		}

		readyReplicas, err := strconv.Atoi(readyReplicasStr)
		if err != nil {
			e2e.Logf("Failed to convert readyReplicasStr %q to int, error: %v, retrying...", readyReplicasStr, err)
			return false, nil
		}

		if readyReplicas < 1 {
			e2e.Logf("No ready replicas found for istio %q", istioName)
			return false, nil
		}

		currentCreatedTimestamp, err := oc.AsAdmin().WithoutNamespace().Run("get").Args("-n", ingressNamespace, "istio/"+istioName, `-o=jsonpath={.metadata.creationTimestamp}`).Output()
		if err != nil {
			e2e.Logf("Failed to check istio %q, error: %v, retrying...", istioName, err)
			return false, nil
		}

		if currentCreatedTimestamp == originalCreatedTimestamp {
			e2e.Logf("Original istio %q in namespace %q is not deleted yet, retrying...", istioName, ingressNamespace)
			return false, nil
		}

		return true, nil
	})
	o.Expect(err).NotTo(o.HaveOccurred())
}

// used to wait for the gateway lb service is automatically recreated successfully
func pollWaitGWLBServiceRecreated(oc *exutil.CLI, ingressNamespace, gatewayLbService string, originalCreatedTime metav1.Time) {
	var lbAddress string
	err := wait.Poll(3*time.Second, 300*time.Second, func() (bool, error) {
		lbService, err := oc.AdminKubeClient().CoreV1().Services(ingressNamespace).Get(context.Background(), gatewayLbService, metav1.GetOptions{})
		if err != nil {
			e2e.Logf("Failed to get the gateway lb service %q: %v, retrying...", gatewayLbService, err)
			return false, nil
		}

		if lbService.ObjectMeta.CreationTimestamp == originalCreatedTime {
			e2e.Logf("Original gateway lb service %q is not deleted yet, retrying...", gatewayLbService)
			return false, nil
		}

		if len(lbService.Status.LoadBalancer.Ingress) == 0 {
			e2e.Logf("New gateway lb service %q is created, but without lb hostname or ip, retrying...", gatewayLbService)
			return false, nil
		}

		if lbService.Status.LoadBalancer.Ingress[0].Hostname != "" {
			lbAddress = lbService.Status.LoadBalancer.Ingress[0].Hostname
		} else {
			lbAddress = lbService.Status.LoadBalancer.Ingress[0].IP
		}
		if lbAddress == "" {
			e2e.Logf("No load balancer address for service %q, retrying...", gatewayLbService)
			return false, nil
		}

		e2e.Logf("Got load balancer address for service %q: %v", gatewayLbService, lbAddress)
		return true, nil
	})
	o.Expect(err).NotTo(o.HaveOccurred())
}

// used to get a gateway dnsrecord from a given dnsrecordList
func getGWDNSRecords(dnsrecordList *operatoringressv1.DNSRecordList, gwName string) (operatoringressv1.DNSRecord, error) {
	for _, dnsrecord := range dnsrecordList.Items {
		if strings.Contains(dnsrecord.ObjectMeta.Name, gwName+"-") {
			return dnsrecord, nil
		}
	}

	return operatoringressv1.DNSRecord{}, errors.New("Could not get the name of the gw dnsrecord")
}

// used to wait for the gateway dnsrecord is automatically recreated successfully
func pollWaitGWDNSRecordsRecreated(oc *exutil.CLI, gwName, ingressNamespace, expectedtargets string, originalCreatedTime metav1.Time) {
	err := wait.Poll(3*time.Second, 300*time.Second, func() (bool, error) {
		dnsrecordList, err := oc.AdminIngressClient().IngressV1().DNSRecords(ingressNamespace).List(context.Background(), metav1.ListOptions{})
		if err != nil {
			e2e.Logf("Failed to List DNSRecords in namespace %q: %v, retrying...", ingressNamespace, err)
			return false, nil
		}

		dnsrecord, err := getGWDNSRecords(dnsrecordList, gwName)
		if err != nil {
			e2e.Logf("Failed to get the DNSRecord name for gateway %q in namespace %q: %v, retrying...", gwName, ingressNamespace, err)
			return false, nil
		}

		if dnsrecord.ObjectMeta.CreationTimestamp == originalCreatedTime {
			e2e.Logf("Original DNSRecord of GW %q is not deleted yet, retrying...", gwName)
			return false, nil
		}

		currentTargets := getSortedString(dnsrecord.Spec.Targets)
		if currentTargets != expectedtargets {
			e2e.Logf("Current DNSRecord targets %q for gateway %q differ from expected %q, retrying...", currentTargets, gwName, expectedtargets)
			return false, nil
		}

		for _, zone := range dnsrecord.Status.Zones {
			for _, condition := range zone.Conditions {
				if condition.Type == "Published" && condition.Status != "True" {
					e2e.Logf(`DNSRecord %q is not published in zone %q, retrying...`, dnsrecord.Name, zone)
					return false, nil
				}
			}
		}
		return true, nil
	})
	o.Expect(err).NotTo(o.HaveOccurred())
}

// used to sort string type of slice or string which can be split to the slice by the space character
func getSortedString(obj interface{}) string {
	objList := []string{}
	str, ok := obj.(string)
	if ok {
		objList = strings.Split(str, " ")
	}
	strList, ok := obj.([]string)
	if ok {
		objList = strList
	}
	sort.Strings(objList)
	return strings.Join(objList, " ")
}

func waitForIstiodPodDeletion(oc *exutil.CLI) {
	o.Eventually(func(g o.Gomega) {
		podsList, err := oc.AdminKubeClient().CoreV1().Pods(ingressNamespace).List(context.Background(), metav1.ListOptions{LabelSelector: "app=istiod"})
		g.Expect(err).NotTo(o.HaveOccurred())
		g.Expect(podsList.Items).Should(o.BeEmpty())
	}).WithTimeout(10 * time.Minute).WithPolling(10 * time.Second).Should(o.Succeed())
}

// waitForGatewayDeploymentDeletion waits for a Gateway's deployment to be
// deleted. The deployment is cascade-deleted by GC after the Gateway is
// removed, but this is asynchronous. Must complete before removing the
// GatewayClass or istiod to prevent gateway pods from crash-looping.
func waitForGatewayDeploymentDeletion(oc *exutil.CLI, gatewayName, className string) error {
	deploymentName := gatewayName + "-" + className
	e2e.Logf("Waiting for gateway deployment %q in namespace %q to be deleted", deploymentName, ingressNamespace)
	return wait.PollUntilContextTimeout(context.Background(), 5*time.Second, 5*time.Minute, true, func(ctx context.Context) (bool, error) {
		_, err := oc.AdminKubeClient().AppsV1().Deployments(ingressNamespace).Get(ctx, deploymentName, metav1.GetOptions{})
		if apierrors.IsNotFound(err) {
			e2e.Logf("Gateway deployment %q has been deleted", deploymentName)
			return true, nil
		}
		if err != nil {
			e2e.Logf("Error checking gateway deployment %q: %v, retrying...", deploymentName, err)
			return false, nil
		}
		e2e.Logf("Gateway deployment %q still exists, waiting for GC cascade deletion...", deploymentName)
		return false, nil
	})
}

// deleteGatewayAndWaitForCleanup deletes a Gateway and waits for its proxy deployment to be removed by GC.
func deleteGatewayAndWaitForCleanup(oc *exutil.CLI, gatewayName string) {
	e2e.Logf("Deleting Gateway %q", gatewayName)
	err := oc.AdminGatewayApiClient().GatewayV1().Gateways(ingressNamespace).Delete(context.Background(), gatewayName, metav1.DeleteOptions{})
	if err != nil && !apierrors.IsNotFound(err) {
		e2e.Failf("Failed to delete Gateway %q: %v", gatewayName, err)
	}
	if err := waitForGatewayDeploymentDeletion(oc, gatewayName, gatewayClassName); err != nil {
		e2e.Failf("Failed: Gateway deployment for %q was not deleted: %v", gatewayName, err)
	}
}

// validateOLMBasedOSSM validates that Gateway API is using OLM-based provisioning.
func validateOLMBasedOSSM(oc *exutil.CLI, timeout time.Duration) {
	pollInterval := 5 * time.Second

	//check the catalogSource
	g.By("Check OLM catalogSource, subscription, CSV and Deployment")
	waitCatalogErr := wait.PollUntilContextTimeout(context.Background(), pollInterval, timeout, false, func(context context.Context) (bool, error) {
		catalog, err := oc.AsAdmin().Run("get").Args("-n", "openshift-marketplace", "catalogsource", expectedSubscriptionSource, "-o=jsonpath={.status.connectionState.lastObservedState}").Output()
		if err != nil {
			e2e.Logf("Failed to get CatalogSource %q: %v; retrying...", expectedSubscriptionSource, err)
			return false, nil
		}
		if catalog != "READY" {
			e2e.Logf("CatalogSource %q is not in ready state, retrying...", expectedSubscriptionSource)
			return false, nil
		}
		e2e.Logf("CatalogSource %q is ready!", expectedSubscriptionSource)
		return true, nil
	})
	o.Expect(waitCatalogErr).NotTo(o.HaveOccurred(), "Timed out waiting for CatalogSource %q to become ready", expectedSubscriptionSource)

	// check Subscription
	var csvName string
	var err error
	waitVersionErr := wait.PollUntilContextTimeout(context.Background(), pollInterval, timeout, false, func(context context.Context) (bool, error) {
		csvName, err = oc.AsAdmin().Run("get").Args("-n", expectedSubscriptionNamespace, "subscription", expectedSubscriptionName, "-o=jsonpath={.status.installedCSV}").Output()
		if err != nil {
			e2e.Logf("Failed to get Subscription %q: %v; retrying...", expectedSubscriptionName, err)
			return false, nil
		}
		if csvName == "" {
			e2e.Logf("Subscription %q doesn't have installed CSV, retrying...", expectedSubscriptionName)
			return false, nil
		}
		e2e.Logf("Subscription %q has installed CSV: %s", expectedSubscriptionName, csvName)
		return true, nil
	})
	o.Expect(waitVersionErr).NotTo(o.HaveOccurred(), "Timed out waiting for the ClusterServiceVersion to install")

	waitCSVErr := wait.PollUntilContextTimeout(context.Background(), pollInterval, timeout, false, func(context context.Context) (bool, error) {
		csvStatus, err := oc.AsAdmin().Run("get").Args("-n", expectedSubscriptionNamespace, "clusterserviceversion", csvName, "-o=jsonpath={.status.phase}").Output()
		if err != nil {
			e2e.Logf("Failed to get ClusterServiceVersion %q: %v; retrying...", csvName, err)
			return false, nil
		}
		if csvStatus != "Succeeded" {
			e2e.Logf("Cluster Service Version %q is not successful, retrying...", csvName)
			return false, nil
		}
		e2e.Logf("Cluster Service Version %q has succeeded!", csvName)
		return true, nil
	})
	o.Expect(waitCSVErr).NotTo(o.HaveOccurred(), "Cluster Service Version %s never reached succeeded status", csvName)

	// get OSSM Operator deployment
	waitErr := wait.PollUntilContextTimeout(context.Background(), pollInterval, timeout, false, func(context context.Context) (bool, error) {
		deployOSSM, err := oc.AdminKubeClient().AppsV1().Deployments(expectedSubscriptionNamespace).Get(context, deploymentOSSMName, metav1.GetOptions{})
		if err != nil {
			e2e.Logf("Failed to get OSSM operator deployment %q: %v; retrying...", deploymentOSSMName, err)
			return false, nil
		}
		if deployOSSM.Status.ReadyReplicas < 1 {
			e2e.Logf("OSSM operator deployment %q is not ready, retrying...", deploymentOSSMName)
			return false, nil
		}
		e2e.Logf("OSSM operator deployment %q is ready", deploymentOSSMName)
		return true, nil
	})
	o.Expect(waitErr).NotTo(o.HaveOccurred(), "OSSM Operator deployment %q did not successfully deploy its pod", deploymentOSSMName)

	g.By("Confirm that Istio CR is created and in healthy state")
	waitForIstioHealthy(oc, timeout)

	g.By("Verifying Istiod control plane is running")
	err = checkIstiodRunning(oc, timeout)
	o.Expect(err).NotTo(o.HaveOccurred())

	g.By("Verifying Istio CRDs are managed by OLM")
	err = assertIstioCRDsOwnedByOLM(oc)
	o.Expect(err).NotTo(o.HaveOccurred(), "Istio CRDs should be OLM-managed")
}

func checkIstiodExists(oc *exutil.CLI, timeout time.Duration) (*appsv1.Deployment, error) {
	var deployment *appsv1.Deployment
	waitErr := wait.PollUntilContextTimeout(context.Background(), 1*time.Second, timeout, false, func(context context.Context) (bool, error) {
		istiod, err := oc.AdminKubeClient().AppsV1().Deployments(ingressNamespace).Get(context, istiodDeployment, metav1.GetOptions{})
		if err != nil {
			e2e.Logf("Failed to get istiod deployment %q: %v; retrying...", istiodDeployment, err)
			return false, nil
		}
		e2e.Logf("Successfully found the istiod Deployment: %s", istiod)
		deployment = istiod
		return true, nil
	})
	if waitErr != nil {
		return nil, fmt.Errorf("timed out looking for the deployment %q: %w", istiodDeployment, waitErr)
	}
	return deployment, nil
}

// checkIstiodRunning verifies that at least one istiod pod is ready
func checkIstiodRunning(oc *exutil.CLI, timeout time.Duration) error {
	ctx := context.Background()

	// Wait for Istiod deployment to exist
	deployment, err := checkIstiodExists(oc, timeout)
	if err != nil {
		return err
	}

	// Verify at least one istiod pod is ready
	err = wait.PollUntilContextTimeout(ctx, 2*time.Second, timeout, false, func(ctx context.Context) (bool, error) {
		pods, err := oc.AdminKubeClient().CoreV1().Pods(ingressNamespace).List(ctx, metav1.ListOptions{
			LabelSelector: metav1.FormatLabelSelector(deployment.Spec.Selector),
		})
		if err != nil {
			return false, nil
		}
		if len(pods.Items) < 1 {
			e2e.Logf("Waiting for istiod pods to be created...")
			return false, nil
		}
		for _, pod := range pods.Items {
			if podConditionStatus(&pod, corev1.PodReady) == corev1.ConditionTrue {
				return true, nil
			}
		}
		e2e.Logf("Waiting for at least one istiod pod to be ready...")
		return false, nil
	})
	if err != nil {
		return fmt.Errorf("at least one istiod pod should be ready: %w", err)
	}

	return nil
}

// ensureSailOperatorResourceDoesNotExist checks that no Sail Operator resources of the given type exist
// by querying for resources with the Sail Operator label in the openshift-operators namespace
func ensureSailOperatorResourceDoesNotExist(oc *exutil.CLI, resourceType string) {
	labelSelector := fmt.Sprintf("operators.coreos.com/%s", serviceMeshOperatorName)
	output, err := oc.AsAdmin().Run("get").Args("-n", expectedSubscriptionNamespace, resourceType, "-l", labelSelector, "-o", "name").Output()

	// If the CRD doesn't exist (OLM not installed), that's fine - no resources exist
	if err != nil && strings.Contains(err.Error(), "the server doesn't have a resource type") {
		return
	}

	o.Expect(err).NotTo(o.HaveOccurred(), "Failed to query %s with label %s in namespace %s", resourceType, labelSelector, expectedSubscriptionNamespace)
	o.Expect(strings.TrimSpace(output)).To(o.BeEmpty(),
		"Expected no Sail Operator %s with label %s in namespace %s, but found:\n%s", resourceType, labelSelector, expectedSubscriptionNamespace, output)
}

func checkGatewayClassCondition(oc *exutil.CLI, name string, conditionType string, conditionStatus metav1.ConditionStatus) error {
	timeout := 20 * time.Minute
	waitErr := wait.PollUntilContextTimeout(context.Background(), 10*time.Second, timeout, false, func(context context.Context) (bool, error) {
		gwc, err := oc.AdminGatewayApiClient().GatewayV1().GatewayClasses().Get(context, name, metav1.GetOptions{})
		if err != nil {
			e2e.Logf("Failed to get gatewayclass %s: %v; retrying...", name, err)
			return false, nil
		}
		for _, condition := range gwc.Status.Conditions {
			if condition.Type == conditionType && condition.Status == conditionStatus {
				e2e.Logf("GatewayClass %q has condition %s=%s", name, conditionType, conditionStatus)
				return true, nil
			}
		}
		e2e.Logf("Found gatewayclass %s but condition %s is not %s, retrying...", name, conditionType, conditionStatus)
		return false, nil
	})

	o.Expect(waitErr).NotTo(o.HaveOccurred(), "GatewayClass %q condition %s=%s was not met within %v", name, conditionType, conditionStatus, timeout)
	return nil
}

func checkGatewayClassFinalizer(oc *exutil.CLI, name string, expectedFinalizer string) error {
	timeout := 5 * time.Minute
	waitErr := wait.PollUntilContextTimeout(context.Background(), 10*time.Second, timeout, false, func(context context.Context) (bool, error) {
		gwc, err := oc.AdminGatewayApiClient().GatewayV1().GatewayClasses().Get(context, name, metav1.GetOptions{})
		if err != nil {
			e2e.Logf("Failed to get gatewayclass %s: %v; retrying...", name, err)
			return false, nil
		}
		for _, finalizer := range gwc.Finalizers {
			if finalizer == expectedFinalizer {
				e2e.Logf("The gatewayClass, %q has the expected finalizer %s", name, expectedFinalizer)
				return true, nil
			}
		}
		e2e.Logf("The gatewayclass %s, does not have the expected finalizer, retrying...", name)
		return false, nil
	})

	o.Expect(waitErr).NotTo(o.HaveOccurred(), "GatewayClass %q could not find the expected finalizer within %v", name, timeout)
	return nil
}

// assertIstioCRDsHaveLabel verifies that all Istio CRDs have the specified label with expected value
func assertIstioCRDsHaveLabel(oc *exutil.CLI, labelKey string, expectedValue string, owner string) error {
	crdList, err := oc.AdminApiextensionsClient().ApiextensionsV1().CustomResourceDefinitions().List(context.Background(), metav1.ListOptions{})
	if err != nil {
		return fmt.Errorf("failed to list CRDs: %w", err)
	}

	istioFound := false
	for _, crd := range crdList.Items {
		if strings.HasSuffix(crd.Name, "istio.io") {
			istioFound = true
			if value, ok := crd.Labels[labelKey]; ok && value == expectedValue {
				e2e.Logf("CRD %s has label %s=%s", crd.Name, labelKey, value)
				continue
			}
			return fmt.Errorf("CRD %s is not managed by %s (expected label %s=%s)", crd.Name, owner, labelKey, expectedValue)
		}
	}

	if !istioFound {
		return fmt.Errorf("no istio.io CRDs found")
	}
	return nil
}

func assertIstioCRDsOwnedByCIO(oc *exutil.CLI) error {
	return assertIstioCRDsHaveLabel(oc, "ingress.operator.openshift.io/owned", "true", "CIO")
}

func assertIstioCRDsOwnedByOLM(oc *exutil.CLI) error {
	return assertIstioCRDsHaveLabel(oc, "olm.managed", "true", "OLM")
}

// checkIstiodManagedBySailLibrary verifies that the istiod deployment has the managed-by: sail-library label
func checkIstiodManagedBySailLibrary(oc *exutil.CLI) error {
	waitErr := wait.PollUntilContextTimeout(context.Background(), 1*time.Second, 5*time.Minute, false, func(context context.Context) (bool, error) {
		istiod, err := oc.AdminKubeClient().AppsV1().Deployments(ingressNamespace).Get(context, istiodDeployment, metav1.GetOptions{})
		if err != nil {
			e2e.Logf("Failed to get istiod deployment %q: %v; retrying...", istiodDeployment, err)
			return false, nil
		}
		labels := istiod.ObjectMeta.Labels
		e2e.Logf("istiod deployment labels: %s", labels)
		if value, ok := labels["managed-by"]; ok && value == "sail-library" {
			e2e.Logf("The istiod deployment %q is managed by the sail library", istiodDeployment)
			return true, nil
		}
		e2e.Logf("The istiod deployment %q does not have managed-by=sail-library label, retrying...", istiodDeployment)
		return false, nil
	})
	if waitErr != nil {
		return fmt.Errorf("timed out waiting for istiod deployment to have managed-by=sail-library label: %w", waitErr)
	}
	return nil
}
