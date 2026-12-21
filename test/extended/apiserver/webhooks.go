package apiserver

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"regexp"
	"strconv"
	"strings"
	"time"

	g "github.com/onsi/ginkgo/v2"
	o "github.com/onsi/gomega"
	ote "github.com/openshift-eng/openshift-tests-extension/pkg/ginkgo"
	"github.com/openshift/origin/test/extended/apiserverauth"
	exutil "github.com/openshift/origin/test/extended/util"
	compat_otp "github.com/openshift/origin/test/extended/util/compat_otp"
	"github.com/openshift/origin/test/extended/util/compat_otp/architecture"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/apimachinery/pkg/util/wait"
	e2e "k8s.io/kubernetes/test/e2e/framework"
)

var _ = g.Describe("[sig-api-machinery][Feature:APIServer][Feature:Webhooks]", g.Label("Feature:APIServer", "Feature:Webhooks", "sig-api-machinery"), func() {
	defer g.GinkgoRecover()

	oc := exutil.NewCLIWithoutNamespace("apiserver-webhooks")
	var tmpdir string

	g.BeforeEach(func() {
		tmpdir = filepath.Join(os.TempDir(), "apiserver-webhooks-"+compat_otp.GetRandomString()+"/")
		o.Expect(os.MkdirAll(tmpdir, 0755)).To(o.Succeed())
	})

	g.AfterEach(func() {
		os.RemoveAll(tmpdir)
	})

	setupOPAWebhook := func(webhookConfigFile string) {
		skipIfBaselineCapsMissingCapabilities(oc, "Build", "DeploymentConfig")

		errNS := oc.WithoutNamespace().AsAdmin().Run("delete").Args("ns", "opa", "--ignore-not-found").Execute()
		o.Expect(errNS).NotTo(o.HaveOccurred())

		var (
			caKeypem          = tmpdir + "/caKey.pem"
			caCertpem         = tmpdir + "/caCert.pem"
			serverKeypem      = tmpdir + "/serverKey.pem"
			serverconf        = tmpdir + "/server.conf"
			serverWithSANcsr  = tmpdir + "/serverWithSAN.csr"
			serverCertWithSAN = tmpdir + "/serverCertWithSAN.pem"
		)

		g.By("Check if it's a proxy cluster with techpreview")
		featureTech, err := getResource(oc, asAdmin, withoutNamespace, "featuregate", "cluster", "-o=jsonpath={.spec.featureSet}")
		o.Expect(err).NotTo(o.HaveOccurred())
		httpProxy, _, _ := getGlobalProxy(oc)
		if strings.Contains(httpProxy, "http") && strings.Contains(featureTech, "TechPreview") {
			g.Skip("Skip for proxy platform with techpreview")
		}

		architecture.SkipNonAmd64SingleArch(oc)

		g.By("Create certificates with SAN")
		for _, cmd := range []string{
			fmt.Sprintf("openssl genrsa -out %v 2048", caKeypem),
			fmt.Sprintf(`openssl req -x509 -new -nodes -key %v -days 100000 -out %v -subj "/CN=wb_ca"`, caKeypem, caCertpem),
			fmt.Sprintf("openssl genrsa -out %v 2048", serverKeypem),
		} {
			_, err := exec.Command("bash", "-c", cmd).Output()
			o.Expect(err).NotTo(o.HaveOccurred())
		}

		serverconfCMD := fmt.Sprintf(`cat > %v << EOF
[req]
req_extensions = v3_req
distinguished_name = req_distinguished_name
[req_distinguished_name]
[ v3_req ]
basicConstraints = CA:FALSE
keyUsage = nonRepudiation, digitalSignature, keyEncipherment
extendedKeyUsage = clientAuth, serverAuth
subjectAltName = @alt_names
[alt_names]
IP.1 = 127.0.0.1
DNS.1 = opa.opa.svc
EOF`, serverconf)
		_, err = exec.Command("bash", "-c", serverconfCMD).Output()
		o.Expect(err).NotTo(o.HaveOccurred())

		for _, cmd := range []string{
			fmt.Sprintf(`openssl req -new -key %v -out %v -subj "/CN=opa.opa.svc" -config %v`, serverKeypem, serverWithSANcsr, serverconf),
			fmt.Sprintf(`openssl x509 -req -in %v -CA %v -CAkey %v -CAcreateserial -out %v -days 100000 -extensions v3_req -extfile %s`, serverWithSANcsr, caCertpem, caKeypem, serverCertWithSAN, serverconf),
		} {
			_, err := exec.Command("bash", "-c", cmd).Output()
			o.Expect(err).NotTo(o.HaveOccurred())
		}

		g.By("Create new secret with SAN cert")
		opaOutput, opaerr := oc.Run("create").Args("namespace", "opa").Output()
		o.Expect(opaerr).NotTo(o.HaveOccurred())
		o.Expect(opaOutput).Should(o.ContainSubstring("namespace/opa created"))
		_, opaerr = oc.Run("create").Args("secret", "tls", "opa-server", "--cert="+serverCertWithSAN, "--key="+serverKeypem, "-n", "opa").Output()
		o.Expect(opaerr).NotTo(o.HaveOccurred())

		g.By("Create admission webhook")
		policyOutput, policyerr := oc.WithoutNamespace().Run("adm").Args("policy", "add-scc-to-user", "privileged", "-z", "default", "-n", "opa").Output()
		o.Expect(policyerr).NotTo(o.HaveOccurred())
		o.Expect(policyOutput).Should(o.ContainSubstring(`clusterrole.rbac.authorization.k8s.io/system:openshift:scc:privileged added: "default"`))

		admissionTemplate := apiserverAuthFixture("ocp55494-admission-controller.yaml")
		admissionOutput, admissionerr := oc.AsAdmin().WithoutNamespace().Run("apply").Args("-f", admissionTemplate).Output()
		o.Expect(admissionerr).NotTo(o.HaveOccurred())
		admissionOutput1 := regexp.MustCompile(`\n`).ReplaceAllString(admissionOutput, "")
		admissionOutput2 := `clusterrolebinding.rbac.authorization.k8s.io/opa-viewer.*role.rbac.authorization.k8s.io/configmap-modifier.*rolebinding.rbac.authorization.k8s.io/opa-configmap-modifier.*service/opa.*deployment.apps/opa.*configmap/opa-default-system-main`
		o.Expect(admissionOutput1).Should(o.MatchRegexp(admissionOutput2))

		g.By("Create webhook with certificates with SAN")
		csrpemcmd := `cat ` + serverCertWithSAN + ` | base64 | tr -d '\n'`
		csrpemcert, csrpemErr := exec.Command("bash", "-c", csrpemcmd).Output()
		o.Expect(csrpemErr).NotTo(o.HaveOccurred())
		webhookTemplate := apiserverAuthFixture(webhookConfigFile)
		compat_otp.CreateClusterResourceFromTemplate(oc.NotShowInfo(), "--ignore-unknown-parameters=true", "-f", webhookTemplate, "-n", "opa", "-p", `SERVERCERT=`+string(csrpemcert))

		g.By("Wait for OPA deployment to be ready")
		opaPodsReadyErr := wait.PollUntilContextTimeout(context.Background(), 10*time.Second, 300*time.Second, false, func(ctx context.Context) (bool, error) {
			opaPodsOutput, err := oc.Run("get").Args("-n", "opa", "pods", "-l", "app=opa", "-o", `jsonpath={.items[?(@.status.phase=="Running")].metadata.name}`).Output()
			if err != nil || strings.TrimSpace(opaPodsOutput) == "" {
				return false, nil
			}
			opaPodsReadyOutput, err := oc.Run("get").Args("-n", "opa", "pods", "-l", "app=opa", "-o", `jsonpath={.items[*].status.conditions[?(@.type=="Ready")].status}`).Output()
			if err != nil {
				return false, nil
			}
			for _, status := range strings.Fields(opaPodsReadyOutput) {
				if status != "True" {
					return false, nil
				}
			}
			return true, nil
		})
		compat_otp.AssertWaitPollNoErr(opaPodsReadyErr, "OPA deployment not ready")
	}

	g.It("[OTP][OCP-55494] When using webhooks fails to rollout latest deploymentconfig [APIServer_Disruptive][Disruptive][apigroup:apps.openshift.io]", g.Label("Disruptive", "apigroup:apps.openshift.io"),
		ote.Informing(), func() {
			randomStr := compat_otp.GetRandomString()
			dcpolicyrepo := tmpdir + "/dc-policy.repo"

			defer oc.WithoutNamespace().AsAdmin().Run("delete").Args("ns", "opa", "--ignore-not-found").Execute()
			defer oc.WithoutNamespace().AsAdmin().Run("delete").Args("ns", "test-ns"+randomStr, "--ignore-not-found").Execute()
			defer oc.AsAdmin().WithoutNamespace().Run("delete").Args("ValidatingWebhookConfiguration", "opa-validating-webhook", "--ignore-not-found").Execute()
			defer oc.AsAdmin().WithoutNamespace().Run("delete").Args("clusterrolebinding.rbac.authorization.k8s.io/opa-viewer", "--ignore-not-found").Execute()
			defer oc.WithoutNamespace().AsAdmin().Run("adm").Args("policy", "remove-scc-from-user", "privileged", "-z", "default", "-n", "opa").Execute()

			setupOPAWebhook("ocp55494-webhook-configuration.yaml")

			g.By("Check rollout latest deploymentconfig")
			tmpnsOutput, tmpnserr := oc.Run("create").Args("ns", "test-ns"+randomStr).Output()
			o.Expect(tmpnserr).NotTo(o.HaveOccurred())
			o.Expect(tmpnsOutput).Should(o.ContainSubstring(fmt.Sprintf("namespace/test-ns%v created", randomStr)))

			tmplabelOutput, tmplabelerr := oc.Run("label").Args("ns", "test-ns"+randomStr, "openpolicyagent.org/webhook=ignore").Output()
			o.Expect(tmplabelerr).NotTo(o.HaveOccurred())
			o.Expect(tmplabelOutput).Should(o.ContainSubstring(fmt.Sprintf("namespace/test-ns%v labeled", randomStr)))

			var deployerr error
			deployconfigerr := wait.PollUntilContextTimeout(context.Background(), 30*time.Second, 300*time.Second, false, func(ctx context.Context) (bool, error) {
				_, deployerr = oc.WithoutNamespace().AsAdmin().Run("create").Args("deploymentconfig", "mydc", "--image", "quay.io/openshifttest/hello-openshift@sha256:4200f438cf2e9446f6bcff9d67ceea1f69ed07a2f83363b7fb52529f7ddd8a83", "-n", "test-ns"+randomStr).Output()
				return deployerr == nil, nil
			})
			compat_otp.AssertWaitPollNoErr(deployconfigerr, fmt.Sprintf("Not able to create mydc deploymentconfig :: %v", deployerr))

			waiterrRollout := wait.PollUntilContextTimeout(context.Background(), 30*time.Second, 300*time.Second, false, func(ctx context.Context) (bool, error) {
				rollOutput, _ := oc.WithoutNamespace().AsAdmin().Run("rollout").Args("latest", "dc/mydc", "-n", "test-ns"+randomStr).Output()
				return strings.Contains(rollOutput, "rolled out"), nil
			})
			compat_otp.AssertWaitPollNoErr(waiterrRollout, "deploymentconfig.apps.openshift.io/mydc not rolled out")

			g.By("Change configmap policy and rollout")
			dcpolicycmd := fmt.Sprintf(`cat > %v << EOF
package kubernetes.admission
deny[msg] {
    input.request.kind.kind == "DeploymentConfig"
    msg:= "No entry for you"
}
EOF`, dcpolicyrepo)
			_, dcpolicycmdErr := exec.Command("bash", "-c", dcpolicycmd).Output()
			o.Expect(dcpolicycmdErr).NotTo(o.HaveOccurred())
			dcpolicyOutput, dcpolicyerr := oc.WithoutNamespace().Run("create").Args("configmap", "dc-policy", `--from-file=`+dcpolicyrepo, "-n", "opa").Output()
			o.Expect(dcpolicyerr).NotTo(o.HaveOccurred())
			o.Expect(dcpolicyOutput).Should(o.ContainSubstring(`configmap/dc-policy created`))

			waiterrRollout = wait.PollUntilContextTimeout(context.Background(), 30*time.Second, 300*time.Second, false, func(ctx context.Context) (bool, error) {
				rollOutput, _ := oc.WithoutNamespace().AsAdmin().Run("rollout").Args("latest", "dc/mydc", "-n", "test-ns"+randomStr).Output()
				return strings.Contains(rollOutput, "No entry for you"), nil
			})
			compat_otp.AssertWaitPollNoErr(waiterrRollout, "deploymentconfig not rolled out with new policy")
		})

	g.It("[OTP][OCP-77919] HPA/oc scale and DeploymentConfig should be working with OPA webhooks [APIServer_Disruptive][Disruptive][apigroup:apps.openshift.io]", g.Label("Disruptive", "apigroup:apps.openshift.io"),
		ote.Informing(), func() {
			randomStr := compat_otp.GetRandomString()

			defer oc.WithoutNamespace().AsAdmin().Run("delete").Args("ns", "opa", "--ignore-not-found").Execute()
			defer oc.WithoutNamespace().AsAdmin().Run("delete").Args("ns", "test-ns"+randomStr, "--ignore-not-found").Execute()
			defer oc.AsAdmin().WithoutNamespace().Run("delete").Args("ValidatingWebhookConfiguration", "opa-validating-webhook", "--ignore-not-found").Execute()
			defer oc.AsAdmin().WithoutNamespace().Run("delete").Args("clusterrolebinding.rbac.authorization.k8s.io/opa-viewer", "--ignore-not-found").Execute()
			defer oc.WithoutNamespace().AsAdmin().Run("adm").Args("policy", "remove-scc-from-user", "privileged", "-z", "default", "-n", "opa").Execute()

			setupOPAWebhook("ocp77919-webhook-configuration.yaml")

			g.By("Check rollout latest deploymentconfig")
			tmpnsOutput, tmpnserr := oc.Run("create").Args("ns", "test-ns"+randomStr).Output()
			o.Expect(tmpnserr).NotTo(o.HaveOccurred())
			o.Expect(tmpnsOutput).Should(o.ContainSubstring(fmt.Sprintf("namespace/test-ns%v created", randomStr)))

			tmplabelOutput, tmplabelErr := oc.Run("label").Args("ns", "test-ns"+randomStr, "openpolicyagent.org/webhook=ignore").Output()
			o.Expect(tmplabelErr).NotTo(o.HaveOccurred())
			o.Expect(tmplabelOutput).Should(o.ContainSubstring(fmt.Sprintf("namespace/test-ns%v labeled", randomStr)))

			var deployErr error
			deployConfigErr := wait.PollUntilContextTimeout(context.Background(), 30*time.Second, 300*time.Second, false, func(ctx context.Context) (bool, error) {
				_, deployErr = oc.WithoutNamespace().AsAdmin().Run("create").Args("deploymentconfig", "mydc", "--image", "quay.io/openshifttest/hello-openshift@sha256:4200f438cf2e9446f6bcff9d67ceea1f69ed07a2f83363b7fb52529f7ddd8a83", "-n", "test-ns"+randomStr).Output()
				return deployErr == nil, nil
			})
			compat_otp.AssertWaitPollNoErr(deployConfigErr, fmt.Sprintf("Not able to create mydc deploymentconfig :: %v", deployErr))

			waiterrRollout := wait.PollUntilContextTimeout(context.Background(), 30*time.Second, 300*time.Second, false, func(ctx context.Context) (bool, error) {
				rollOutput, _ := oc.WithoutNamespace().AsAdmin().Run("rollout").Args("latest", "dc/mydc", "-n", "test-ns"+randomStr).Output()
				return strings.Contains(rollOutput, "rolled out"), nil
			})
			compat_otp.AssertWaitPollNoErr(waiterrRollout, "deploymentconfig.apps.openshift.io/mydc not rolled out")

			g.By("Try to scale deployment config, oc scale should work without error")
			waitScaleErr := wait.PollUntilContextTimeout(context.Background(), 30*time.Second, 120*time.Second, false, func(ctx context.Context) (bool, error) {
				scaleErr := oc.WithoutNamespace().AsAdmin().Run("scale").Args("dc/mydc", "--replicas=10", "-n", "test-ns"+randomStr).Execute()
				return scaleErr == nil, nil
			})
			compat_otp.AssertWaitPollNoErr(waitScaleErr, "deploymentconfig.apps.openshift.io/mydc not scaled out")
		})

	g.It("[OTP][OCP-53230] Kubernetes validating admission webhook bypass [Serial][apigroup:admissionregistration.k8s.io]", g.Label("Serial", "apigroup:admissionregistration.k8s.io"), g.Serial,
		ote.Informing(), func() {
			skipIfProxyCluster(oc)

			g.By("Get a node name required by test")
			nodeName, getNodeErr := compat_otp.GetFirstMasterNode(oc)
			o.Expect(getNodeErr).NotTo(o.HaveOccurred())
			o.Expect(nodeName).NotTo(o.Equal(""))

			g.By("Create custom webhook and service")
			webhookDeployTemplate := apiserverAuthFixture("webhook-deploy.yaml")
			defer oc.AsAdmin().WithoutNamespace().Run("delete").Args("-f", webhookDeployTemplate).Execute()
			err := oc.AsAdmin().WithoutNamespace().Run("create").Args("-f", webhookDeployTemplate).Execute()
			o.Expect(err).NotTo(o.HaveOccurred())
			podName := getPodsList(oc.AsAdmin(), "validationwebhook")
			o.Expect(podName).NotTo(o.BeEmpty())
			compat_otp.AssertPodToBeReady(oc, podName[0], "validationwebhook")

			caBundle := execCommandOnPod(oc, podName[0], "validationwebhook", `cat /usr/src/app/ca.crt | base64 | tr -d "\n"`)
			o.Expect(caBundle).NotTo(o.BeEmpty())

			g.By("Register the above created webhook")
			webhookRegistrationTemplate := apiserverAuthFixture("webhook-registration.yaml")
			params := []string{"-n", "validationwebhook", "-f", webhookRegistrationTemplate, "-p", "NAME=validationwebhook.validationwebhook.svc", "NAMESPACE=validationwebhook", "CABUNDLE=" + caBundle}
			webhookRegistrationConfigFile := compat_otp.ProcessTemplate(oc, params...)
			defer func() {
				err := oc.AsAdmin().WithoutNamespace().Run("delete").Args("-f", webhookRegistrationConfigFile).Execute()
				o.Expect(err).NotTo(o.HaveOccurred())
			}()
			err = oc.AsAdmin().WithoutNamespace().Run("create").Args("-f", webhookRegistrationConfigFile).Execute()
			o.Expect(err).NotTo(o.HaveOccurred())

			parameters := []string{
				`{"changeAllowed": "false"}`,
				`{"changeAllowed": "true"}`,
			}

			for index, param := range parameters {
				g.By(fmt.Sprintf("Node label addition fails due to validation webhook denial %d", index+1))
				out, err := oc.AsAdmin().WithoutNamespace().Run("patch").Args("node", nodeName, "-p", fmt.Sprintf(`{"metadata": {"labels": %s}}`, param)).Output()
				o.Expect(err).To(o.HaveOccurred())
				o.Expect(out).Should(o.ContainSubstring("denied the request: Validation failed"))
			}
		})
})

var _ = g.Describe("[sig-api-machinery][Feature:APIServer][Feature:UpgradeWebhooks]", g.Label("Feature:APIServer", "Feature:UpgradeWebhooks", "sig-api-machinery"), func() {
	defer g.GinkgoRecover()

	oc := exutil.NewCLIWithoutNamespace("apiserver-upgrade-webhooks")

	g.It("[OTP][OCP-50362] Verify cluster handles bad admission webhooks correctly [APIServer_Disruptive][Serial][apigroup:config.openshift.io][apigroup:admissionregistration.k8s.io][apigroup:apiextensions.k8s.io]", g.Label("Serial", "apigroup:admissionregistration.k8s.io", "apigroup:apiextensions.k8s.io", "apigroup:config.openshift.io"), g.Serial,
		ote.Informing(), func() {
			var (
				namespace                    = "ocp-50362-" + compat_otp.GetRandomString()
				serviceName                  = "example-service"
				serviceNamespace             = "example-namespace"
				badValidatingWebhookName     = "test-validating-cfg"
				badMutatingWebhookName       = "test-mutating-cfg"
				badCrdWebhookName            = "testcrdwebhooks.tests.com"
				kubeApiserverCoStatus        = map[string]string{"Available": "True", "Progressing": "False", "Degraded": "False"}
				kasRolloutStatus             = map[string]string{"Available": "True", "Progressing": "True", "Degraded": "False"}
				webHookErrorConditionTypes   = []string{"ValidatingAdmissionWebhookConfigurationError", "MutatingAdmissionWebhookConfigurationError", "CRDConversionWebhookConfigurationError"}
				status                       = "True"
				webhookServiceFailureReasons = []string{"WebhookServiceNotFound", "WebhookServiceNotReady", "WebhookServiceConnectionError"}
			)

			validatingWebHook := admissionWebhook{
				name: badValidatingWebhookName, webhookname: "test.validating.com",
				servicenamespace: serviceNamespace, servicename: serviceName, namespace: namespace,
				apigroups: "", apiversions: "v1", operations: "CREATE", resources: "pods",
				template: apiserverAuthFixture("ValidatingWebhookConfigurationTemplate.yaml"),
			}
			mutatingWebHook := admissionWebhook{
				name: badMutatingWebhookName, webhookname: "test.mutating.com",
				servicenamespace: serviceNamespace, servicename: serviceName, namespace: namespace,
				apigroups: "authorization.k8s.io", apiversions: "v1", operations: "*", resources: "subjectaccessreviews",
				template: apiserverAuthFixture("MutatingWebhookConfigurationTemplate.yaml"),
			}
			crdWebHook := admissionWebhook{
				name: badCrdWebhookName, webhookname: "tests.com",
				servicenamespace: serviceNamespace, servicename: serviceName, namespace: namespace,
				apigroups: "", apiversions: "v1", operations: "CREATE", resources: "pods",
				template: apiserverAuthFixture("CRDWebhookConfigurationTemplate.yaml"),
			}

			ownedWebhookNames := []string{validatingWebHook.webhookname, mutatingWebHook.webhookname, crdWebHook.name}

			defer func() {
				_ = oc.Run("delete").Args("ValidatingWebhookConfiguration", badValidatingWebhookName, "--ignore-not-found").Execute()
				_ = oc.Run("delete").Args("MutatingWebhookConfiguration", badMutatingWebhookName, "--ignore-not-found").Execute()
				_ = oc.Run("delete").Args("crd", badCrdWebhookName, "--ignore-not-found").Execute()
				_ = oc.WithoutNamespace().Run("delete").Args("project", namespace, "--ignore-not-found").Execute()
			}()

			kasStatusBefore := getCoStatus(oc, "kube-apiserver", kubeApiserverCoStatus)
			if !reflect.DeepEqual(kasStatusBefore, kubeApiserverCoStatus) && !reflect.DeepEqual(kasStatusBefore, kasRolloutStatus) {
				g.Skip("kube-apiserver operator is not in a stable status")
			}

			g.By("1 - Create bad admission webhook configurations")
			o.Expect(oc.WithoutNamespace().Run("new-project").Args(namespace).Execute()).To(o.Succeed())
			validatingWebHook.createAdmissionWebhookFromTemplate(oc)
			_, isAvailable := checkIfResourceAvailable(oc, "ValidatingWebhookConfiguration", []string{badValidatingWebhookName}, "")
			o.Expect(isAvailable).To(o.BeTrue())

			mutatingWebHook.createAdmissionWebhookFromTemplate(oc)
			_, isAvailable = checkIfResourceAvailable(oc, "MutatingWebhookConfiguration", []string{badMutatingWebhookName}, "")
			o.Expect(isAvailable).To(o.BeTrue())

			crdWebHook.createAdmissionWebhookFromTemplate(oc)
			_, isAvailable = checkIfResourceAvailable(oc, "crd", []string{badCrdWebhookName}, "")
			o.Expect(isAvailable).To(o.BeTrue())

			g.By("2 - Verify kube-apiserver reports webhook configuration errors and remains stable")
			compareAPIServerWebhookConditions(oc, webhookServiceFailureReasons, status, webHookErrorConditionTypes, ownedWebhookNames...)
			compareAPIServerWebhookConditions(oc, "AdmissionWebhookMatchesVirtualResource", status, []string{"VirtualResourceAdmissionError"}, ownedWebhookNames...)

			currentKAStatus := getCoStatus(oc, "kube-apiserver", kubeApiserverCoStatus)
			if !(reflect.DeepEqual(currentKAStatus, kasStatusBefore) || reflect.DeepEqual(currentKAStatus, kubeApiserverCoStatus)) {
				e2e.Failf("kube-apiserver operator status changed after creating bad admission webhooks")
			}

			g.By("3 - Delete bad webhooks and verify errors clear")
			_ = oc.Run("delete").Args("ValidatingWebhookConfiguration", badValidatingWebhookName, "--ignore-not-found").Execute()
			_ = oc.Run("delete").Args("MutatingWebhookConfiguration", badMutatingWebhookName, "--ignore-not-found").Execute()
			_ = oc.Run("delete").Args("crd", badCrdWebhookName, "--ignore-not-found").Execute()

			allWebhookErrors := append(webHookErrorConditionTypes, "VirtualResourceAdmissionError")
			compareAPIServerWebhookConditions(oc, "", "False", allWebhookErrors, ownedWebhookNames...)

			currentKAStatus = getCoStatus(oc, "kube-apiserver", kubeApiserverCoStatus)
			if !(reflect.DeepEqual(currentKAStatus, kasStatusBefore) || reflect.DeepEqual(currentKAStatus, kubeApiserverCoStatus)) {
				e2e.Failf("kube-apiserver operator status changed after deleting bad webhooks")
			}
		})

	g.It("[OTP][OCP-50223] Checks on different bad admission webhook errors and kube-apiserver status [APIServer_Disruptive][Serial][apigroup:admissionregistration.k8s.io][apigroup:apiextensions.k8s.io][Timeout:15m]", g.Label("Serial", "apigroup:admissionregistration.k8s.io", "apigroup:apiextensions.k8s.io"), g.Serial,
		ote.Informing(), func() {
			var (
				validatingWebhookNameNotFound     = "test-validating-notfound-cfg"
				mutatingWebhookNameNotFound       = "test-mutating-notfound-cfg"
				crdWebhookNameNotFound            = "testcrdwebhooks.tests.com"
				validatingWebhookNameNotReachable = "test-validating-notreachable-cfg2"
				mutatingWebhookNameNotReachable   = "test-mutating-notreachable-cfg2"
				crdWebhookNameNotReachable        = "testcrdwebhoks.tsts.com"
				serviceName                       = "example-service"
				serviceNameNotFound               = "service-unknown"
				kubeApiserverCoStatus             = map[string]string{"Available": "True", "Progressing": "False", "Degraded": "False"}
				webhookConditionErrors            = []string{"ValidatingAdmissionWebhookConfigurationError", "MutatingAdmissionWebhookConfigurationError", "CRDConversionWebhookConfigurationError"}
				webhookServiceFailureReasons      = []string{"WebhookServiceNotFound", "WebhookServiceNotReady", "WebhookServiceConnectionError"}
			)

			preConfigKasStatus := getCoStatus(oc, "kube-apiserver", kubeApiserverCoStatus)
			if preConfigKasStatus["Available"] != "True" {
				g.Skip(fmt.Sprintf("kube-apiserver operator is not Available: %v", preConfigKasStatus))
			}

			oc.SetupProject()

			validatingWebHook := admissionWebhook{
				name: validatingWebhookNameNotFound, webhookname: "test.validating.com",
				servicenamespace: oc.Namespace(), servicename: serviceName, namespace: oc.Namespace(),
				apigroups: "", apiversions: "v1", operations: "CREATE", resources: "pods",
				template: apiserverAuthFixture("ValidatingWebhookConfigurationTemplate.yaml"),
			}
			mutatingWebHook := admissionWebhook{
				name: mutatingWebhookNameNotFound, webhookname: "test.mutating.com",
				servicenamespace: oc.Namespace(), servicename: serviceName, namespace: oc.Namespace(),
				apigroups: "", apiversions: "v1", operations: "CREATE", resources: "pods",
				template: apiserverAuthFixture("MutatingWebhookConfigurationTemplate.yaml"),
			}
			crdWebHook := admissionWebhook{
				name: crdWebhookNameNotFound, webhookname: "tests.com",
				servicenamespace: oc.Namespace(), servicename: serviceName, namespace: oc.Namespace(),
				apigroups: "", apiversions: "v1", operations: "CREATE", resources: "pods",
				singularname: "testcrdwebhooks", pluralname: "testcrdwebhooks", kind: "TestCrdWebhook", shortname: "tcw", version: "v1beta1",
				template: apiserverAuthFixture("CRDWebhookConfigurationCustomTemplate.yaml"),
			}

			ownedWebhookNames := []string{validatingWebHook.webhookname, mutatingWebHook.webhookname, crdWebHook.name}

			defer func() {
				_ = oc.AsAdmin().WithoutNamespace().Run("delete").Args("ValidatingWebhookConfiguration", validatingWebhookNameNotFound, "--ignore-not-found").Execute()
				_ = oc.AsAdmin().WithoutNamespace().Run("delete").Args("MutatingWebhookConfiguration", mutatingWebhookNameNotFound, "--ignore-not-found").Execute()
				_ = oc.AsAdmin().WithoutNamespace().Run("delete").Args("crd", crdWebhookNameNotFound, "--ignore-not-found").Execute()
				_ = oc.AsAdmin().WithoutNamespace().Run("delete").Args("ValidatingWebhookConfiguration", validatingWebhookNameNotReachable, "--ignore-not-found").Execute()
				_ = oc.AsAdmin().WithoutNamespace().Run("delete").Args("MutatingWebhookConfiguration", mutatingWebhookNameNotReachable, "--ignore-not-found").Execute()
				_ = oc.AsAdmin().WithoutNamespace().Run("delete").Args("crd", crdWebhookNameNotReachable, "--ignore-not-found").Execute()
				_ = oc.AsAdmin().Run("delete").Args("service", serviceName, "-n", oc.Namespace(), "--ignore-not-found").Execute()
			}()

			g.By("Cleanup any existing webhook resources from previous runs")
			_ = oc.AsAdmin().WithoutNamespace().Run("delete").Args("ValidatingWebhookConfiguration", validatingWebhookNameNotFound, "--ignore-not-found").Execute()
			_ = oc.AsAdmin().WithoutNamespace().Run("delete").Args("MutatingWebhookConfiguration", mutatingWebhookNameNotFound, "--ignore-not-found").Execute()
			_ = oc.AsAdmin().WithoutNamespace().Run("delete").Args("crd", crdWebhookNameNotFound, "--ignore-not-found").Execute()

			validatingWebHook.createAdmissionWebhookFromTemplate(oc)
			mutatingWebHook.createAdmissionWebhookFromTemplate(oc)
			crdWebHook.createAdmissionWebhookFromTemplate(oc)

			compareAPIServerWebhookConditions(oc, webhookServiceFailureReasons, "True", webhookConditionErrors, ownedWebhookNames...)
			kasOperatorCheckForStep(oc, preConfigKasStatus, "6", "bad admission webhooks configured")

			clusterIP, err := oc.AsAdmin().Run("get").Args("service", "kubernetes", "-o=jsonpath={.spec.clusterIP}", "-n", "default").Output()
			o.Expect(err).NotTo(o.HaveOccurred())
			newServiceIP := getServiceIP(oc, clusterIP)

			webhookService := webhookService{
				name: serviceName, clusterip: newServiceIP, namespace: oc.Namespace(),
				template: apiserverAuthFixture("ServiceTemplate.yaml"),
			}
			preConfigKasStatus = getCoStatus(oc, "kube-apiserver", kubeApiserverCoStatus)
			webhookService.createServiceFromTemplate(oc)
			kasOperatorCheckForStep(oc, preConfigKasStatus, "8", "creating services for admission webhooks")
			compareAPIServerWebhookConditions(oc, webhookServiceFailureReasons, "True", webhookConditionErrors, ownedWebhookNames...)

			validatingWebHookUnknown := admissionWebhook{
				name: validatingWebhookNameNotReachable, webhookname: "test.validating2.com",
				servicenamespace: oc.Namespace(), servicename: serviceNameNotFound, namespace: oc.Namespace(),
				apigroups: "", apiversions: "v1", operations: "CREATE", resources: "pods",
				template: apiserverAuthFixture("ValidatingWebhookConfigurationTemplate.yaml"),
			}
			mutatingWebHookUnknown := admissionWebhook{
				name: mutatingWebhookNameNotReachable, webhookname: "test.mutating2.com",
				servicenamespace: oc.Namespace(), servicename: serviceNameNotFound, namespace: oc.Namespace(),
				apigroups: "", apiversions: "v1", operations: "CREATE", resources: "pods",
				template: apiserverAuthFixture("MutatingWebhookConfigurationTemplate.yaml"),
			}
			crdWebHookUnknown := admissionWebhook{
				name: crdWebhookNameNotReachable, webhookname: "tsts.com",
				servicenamespace: oc.Namespace(), servicename: serviceNameNotFound, namespace: oc.Namespace(),
				apigroups: "", apiversions: "v1", operations: "CREATE", resources: "pods",
				singularname: "testcrdwebhoks", pluralname: "testcrdwebhoks", kind: "TestCrdwebhok", shortname: "tcwk", version: "v1beta1",
				template: apiserverAuthFixture("CRDWebhookConfigurationCustomTemplate.yaml"),
			}
			ownedWebhookNames = append(ownedWebhookNames, validatingWebHookUnknown.webhookname, mutatingWebHookUnknown.webhookname, crdWebHookUnknown.name)

			preConfigKasStatus = getCoStatus(oc, "kube-apiserver", kubeApiserverCoStatus)
			validatingWebHookUnknown.createAdmissionWebhookFromTemplate(oc)
			mutatingWebHookUnknown.createAdmissionWebhookFromTemplate(oc)
			crdWebHookUnknown.createAdmissionWebhookFromTemplate(oc)
			kasOperatorCheckForStep(oc, preConfigKasStatus, "10", "creating webhook configurations with unknown service references")
			compareAPIServerWebhookConditions(oc, webhookServiceFailureReasons, "True", webhookConditionErrors, ownedWebhookNames...)

			preConfigKasStatus = getCoStatus(oc, "kube-apiserver", kubeApiserverCoStatus)
			for _, args := range [][]string{
				{"ValidatingWebhookConfiguration", validatingWebhookNameNotReachable},
				{"MutatingWebhookConfiguration", mutatingWebhookNameNotReachable},
				{"crd", crdWebhookNameNotReachable},
				{"ValidatingWebhookConfiguration", validatingWebhookNameNotFound},
				{"MutatingWebhookConfiguration", mutatingWebhookNameNotFound},
				{"crd", crdWebhookNameNotFound},
			} {
				o.Expect(oc.AsAdmin().WithoutNamespace().Run("delete").Args(args...).Execute()).To(o.Succeed())
			}
			_ = oc.AsAdmin().Run("delete").Args("service", serviceName, "-n", oc.Namespace(), "--ignore-not-found").Execute()
			kasOperatorCheckForStep(oc, preConfigKasStatus, "12", "deleting bad webhooks")
			compareAPIServerWebhookConditions(oc, "", "False", webhookConditionErrors, ownedWebhookNames...)
		})

	g.It("[OTP][OCP-50188] Prepare upgrade cluster under APF stress [APIServer_Disruptive][Slow][Disruptive][apigroup:config.openshift.io][Timeout:40m]", g.Label("Disruptive", "Slow", "apigroup:config.openshift.io"),
		ote.Informing(), func() {
			dirname := "/tmp/-OCP-40667/"
			exceptions := "panicked: false"
			defer os.RemoveAll(dirname)
			architecture.SkipNonAmd64SingleArch(oc)
			o.Expect(os.MkdirAll(dirname, 0755)).To(o.Succeed())

			if err := clusterHealthcheck(oc, "OCP-40667/log"); err != nil {
				g.Skip(fmt.Sprintf("cluster health check failed before APF stress preparation: %v", err))
			}

			g.By("Verify priority level configuration")
			for _, plc := range []struct{ name, shares string }{
				{"workload-low", "100"},
				{"global-default", "20"},
			} {
				output, err := oc.AsAdmin().WithoutNamespace().Run("get").Args("prioritylevelconfiguration", plc.name, "-o", `jsonpath={.spec.limited.nominalConcurrencyShares}`).Output()
				o.Expect(err).NotTo(o.HaveOccurred())
				o.Expect(output).To(o.Equal(plc.shares))
			}

			cpuAvgWorker, memAvgWorker := checkClusterLoad(oc, "worker", dirname+"nodes.log")
			cpuAvgMaster, memAvgMaster := checkClusterLoad(oc, "master", dirname+"nodes.log")
			if cpuAvgMaster >= 70 || memAvgMaster >= 70 || cpuAvgWorker >= 60 || memAvgWorker >= 60 {
				g.Skip(fmt.Sprintf("cluster load too high for stress test: master CPU=%d%% MEM=%d%%, worker CPU=%d%% MEM=%d%%", cpuAvgMaster, memAvgMaster, cpuAvgWorker, memAvgWorker))
			}
			stressNs := loadCPUMemWorkload(oc, 1200)
			defer oc.AsAdmin().Run("delete").Args("namespace", stressNs, "--ignore-not-found=true").Output()

			g.By("Verify kube-burner stress pods complete and cluster remains healthy")
			errPod := wait.PollUntilContextTimeout(context.Background(), 15*time.Second, 1500*time.Second, false, func(ctx context.Context) (bool, error) {
				podOutput, err := oc.AsAdmin().WithoutNamespace().Run("get").Args("pods", "-A").Output()
				if err != nil {
					e2e.Logf("transient error listing pods, will retry: %v", err)
					return false, nil
				}
				_ = os.WriteFile(dirname+"pod.log", []byte(podOutput), 0644)
				cmd := fmt.Sprintf(`cat %s | grep -iE 'cpu-stress' | grep -i 'Running' || true`, dirname+"pod.log")
				podLogs, err := exec.Command("bash", "-c", cmd).Output()
				if err != nil {
					e2e.Logf("transient error checking pod status, will retry: %v", err)
					return false, nil
				}
				return len(podLogs) == 0, nil
			})
			compat_otp.AssertWaitPollNoErr(errPod, "kube-burner stress pods did not complete successfully")

			o.Expect(clusterNodesHealthcheck(oc, 100, dirname+"log")).To(o.Succeed())
			o.Expect(clusterOperatorHealthcheck(oc, 500, dirname+"log")).To(o.Succeed())

			podList, err := compat_otp.GetAllPodsWithLabel(oc, "openshift-kube-apiserver", "apiserver")
			o.Expect(err).NotTo(o.HaveOccurred())
			for _, kasPod := range podList {
				kasOutput, _ := oc.AsAdmin().WithoutNamespace().Run("logs").Args("-n", "openshift-kube-apiserver", string(kasPod)).Output()
				_ = os.WriteFile(dirname+"kas.log."+string(kasPod), []byte(kasOutput), 0644)
			}
			noRouteLogs, _ := exec.Command("bash", "-c", fmt.Sprintf(`cat %s | grep -iE 'apf_controller.go|apf_filter.go' | grep 'no route' || true`, dirname+"kas.log.*")).Output()
			panicLogs, _ := exec.Command("bash", "-c", fmt.Sprintf(`cat %s | grep -i 'panic' | grep -Ev "%s" || true`, dirname+"kas.log.*", exceptions)).Output()
			cpuAvgVal, memAvgVal := 0, 0
			errLoad := wait.PollUntilContextTimeout(context.Background(), 15*time.Second, 300*time.Second, false, func(ctx context.Context) (bool, error) {
				cpuAvgVal, memAvgVal = checkClusterLoad(oc, "master", dirname+"nodes_new.log")
				return cpuAvgVal <= 70 && memAvgVal <= 75, nil
			})
			compat_otp.AssertWaitPollNoErr(errLoad, fmt.Sprintf("master node CPU %d%% or memory %d%% remained high", cpuAvgVal, memAvgVal))

			if cpuAvgVal > 70 || memAvgVal > 75 || len(noRouteLogs) > 0 || len(panicLogs) > 0 {
				e2e.Failf("APF stress verification failed")
			}
		})

	g.It("[OTP] ClusterResourceQuota objects validation [apigroup:quota.openshift.io][apigroup:monitoring.coreos.com]", g.Label("apigroup:monitoring.coreos.com", "apigroup:quota.openshift.io"),
		ote.Informing(), func() {
			const caseID = "ocp-54745"
			namespace := caseID + "-quota-test-" + compat_otp.GetRandomString()
			clusterQuotaName := caseID + "-crq-test"
			crqLimits := map[string]string{
				"pods": "4", "secrets": "10", "cpu": "7", "memory": "5Gi",
				"requests.cpu": "6", "requests.memory": "6Gi", "limits.cpu": "6", "limits.memory": "6Gi",
				"configmaps": "5", "count/deployments.apps": "1",
				"count/templates.template.openshift.io": "3", "count/servicemonitors.monitoring.coreos.com": "1",
			}

			defer func() {
				err := oc.AsAdmin().WithoutNamespace().Run("delete", "project").Args(namespace, "--ignore-not-found").Execute()
				o.Expect(err).NotTo(o.HaveOccurred(), "failed to delete namespace %s", namespace)
				err = oc.WithoutNamespace().AsAdmin().Run("delete").Args("clusterresourcequota", clusterQuotaName, "--ignore-not-found").Execute()
				o.Expect(err).NotTo(o.HaveOccurred(), "failed to delete ClusterResourceQuota %s", clusterQuotaName)
			}()

			o.Expect(oc.WithoutNamespace().AsAdmin().Run("create").Args("ns", namespace).Execute()).To(o.Succeed())
			o.Expect(oc.WithoutNamespace().AsAdmin().Run("create").Args("-n", namespace, "-f", apiserverAuthFixture("clusterresourcequota.yaml")).Execute()).To(o.Succeed())

			params := []string{"-n", namespace, "clusterresourequotaremplate", "-p",
				"NAME=" + clusterQuotaName, "LABEL=" + namespace,
				"PODS_LIMIT=" + crqLimits["pods"], "SECRETS_LIMIT=" + crqLimits["secrets"],
				"CPU_LIMIT=" + crqLimits["cpu"], "MEMORY_LIMIT=" + crqLimits["memory"],
				"REQUESTS_CPU=" + crqLimits["requests.cpu"], "REQUEST_MEMORY=" + crqLimits["requests.memory"],
				"LIMITS_CPU=" + crqLimits["limits.cpu"], "LIMITS_MEMORY=" + crqLimits["limits.memory"],
				"CONFIGMAPS_LIMIT=" + crqLimits["configmaps"],
				"TEMPLATE_COUNT=" + crqLimits["count/templates.template.openshift.io"],
				"SERVICE_MONITOR=" + crqLimits["count/servicemonitors.monitoring.coreos.com"],
				"DEPLOYMENT=" + crqLimits["count/deployments.apps"],
			}
			quotaConfigFile := compat_otp.ProcessTemplate(oc, params...)
			o.Expect(oc.WithoutNamespace().AsAdmin().Run("create").Args("-n", namespace, "-f", quotaConfigFile).Execute()).To(o.Succeed())

			// Wait for ClusterResourceQuota to sync and determine baseline secrets count
			skipSecretsValidation := false
			var baselineSecrets int
			err := wait.PollUntilContextTimeout(context.Background(), 2*time.Second, 60*time.Second, false, func(ctx context.Context) (bool, error) {
				baselineSecretsStr, err := oc.Run("get").Args("-n", namespace, "clusterresourcequota", clusterQuotaName, "-o", `jsonpath={.status.namespaces[*].status.used.secrets}`).Output()
				if err != nil {
					e2e.Logf("Error reading baseline secrets count, will retry: %v", err)
					return false, nil
				}
				baselineSecretsStr = strings.TrimSpace(baselineSecretsStr)
				if baselineSecretsStr == "" {
					e2e.Logf("Baseline secrets count is empty, quota not synced yet")
					return false, nil
				}
				baselineQty, err := resource.ParseQuantity(baselineSecretsStr)
				if err != nil {
					e2e.Logf("Failed to parse baseline secrets '%s', will retry: %v", baselineSecretsStr, err)
					return false, nil
				}
				baselineSecrets = int(baselineQty.Value())
				e2e.Logf("Baseline secrets count: %d", baselineSecrets)
				return true, nil
			})
			o.Expect(err).NotTo(o.HaveOccurred(), "Failed to get valid baseline secrets count from ClusterResourceQuota")

			// Skip secrets validation if environment has excessive default secrets
			secretsLimit, err := strconv.Atoi(crqLimits["secrets"])
			o.Expect(err).NotTo(o.HaveOccurred(), "failed to parse secrets limit %s", crqLimits["secrets"])
			if baselineSecrets >= secretsLimit-2 {
				e2e.Logf("Skipping secrets quota validation: baseline %d exceeds testable range for limit %d", baselineSecrets, secretsLimit)
				skipSecretsValidation = true
			}

			if !skipSecretsValidation {
				createSecretsWithQuotaValidation(oc, namespace, clusterQuotaName, crqLimits, caseID)
			}

			podsCount, err := oc.Run("get").Args("-n", namespace, "clusterresourcequota", clusterQuotaName, "-o", `jsonpath={.status.namespaces[*].status.used.pods}`).Output()
			o.Expect(err).NotTo(o.HaveOccurred())
			existingPodCount, err := strconv.Atoi(strings.TrimSpace(podsCount))
			o.Expect(err).NotTo(o.HaveOccurred(), "failed to parse existing pod count %s", strings.TrimSpace(podsCount))
			limits, err := strconv.Atoi(crqLimits["pods"])
			o.Expect(err).NotTo(o.HaveOccurred(), "failed to parse pods limit %s", crqLimits["pods"])
			podTemplate := apiserverAuthFixture("ocp54745-pod.yaml")
			for i := existingPodCount; i < limits-2; i++ {
				podname := fmt.Sprintf("%s-pod-%d", caseID, i)
				podParams := []string{"-n", namespace, "-f", podTemplate, "-p", "NAME=" + podname, "REQUEST_MEMORY=1Gi", "REQUEST_CPU=1", "LIMITS_MEMORY=1Gi", "LIMITS_CPU=1"}
				podConfigFile := compat_otp.ProcessTemplate(oc, podParams...)
				o.Expect(oc.AsAdmin().WithoutNamespace().Run("-n", namespace, "create").Args("-f", podConfigFile).Execute()).To(o.Succeed())
			}

			// Wait for ClusterResourceQuota to sync the pod count
			expectedPodCount := limits - 2
			e2e.Logf("Waiting for ClusterResourceQuota to sync pod count to %d", expectedPodCount)
			err = wait.PollUntilContextTimeout(context.Background(), 2*time.Second, 300*time.Second, false, func(ctx context.Context) (bool, error) {
				podsCount, err := oc.Run("get").Args("-n", namespace, "clusterresourcequota", clusterQuotaName, "-o", `jsonpath={.status.namespaces[*].status.used.pods}`).Output()
				if err != nil {
					return false, nil
				}
				currentPodCount, _ := strconv.Atoi(strings.TrimSpace(podsCount))
				e2e.Logf("Current pod count in quota: %d, expected: %d", currentPodCount, expectedPodCount)
				return currentPodCount >= expectedPodCount, nil
			})
			o.Expect(err).NotTo(o.HaveOccurred(), "ClusterResourceQuota did not sync pod count in time")

			o.Expect(oc.WithoutNamespace().AsAdmin().Run("create").Args("-n", namespace, "-f", apiserverAuthFixture("service-monitor.yaml")).Execute()).To(o.Succeed())
			image := "quay.io/openshifttest/hello-openshift@sha256:4200f438cf2e9446f6bcff9d67ceea1f69ed07a2f83363b7fb52529f7ddd8a83"
			deploymentLimit, err := strconv.Atoi(crqLimits["count/deployments.apps"])
			o.Expect(err).NotTo(o.HaveOccurred(), "failed to parse deployment limit %s", crqLimits["count/deployments.apps"])
			for count := 1; count < 3; count++ {
				appName := fmt.Sprintf("%s-app-%d", caseID, count)
				output, err := oc.AsAdmin().WithoutNamespace().Run("create").Args("deployment", appName, "--image="+image, "-n", namespace).Output()
				if count <= deploymentLimit {
					o.Expect(err).NotTo(o.HaveOccurred())
				} else {
					o.Expect(output).To(o.MatchRegexp(`deployments\.apps.*forbidden: exceeded quota`))
				}
				smParams := []string{"-n", namespace, "servicemonitortemplate", "-p",
					fmt.Sprintf("NAME=%s-service-monitor-%d", caseID, count),
					"DEPLOYMENT=" + crqLimits["count/deployments.apps"],
				}
				serviceMonitor := compat_otp.ProcessTemplate(oc, smParams...)
				output, err = oc.WithoutNamespace().AsAdmin().Run("create").Args("-n", namespace, "-f", serviceMonitor).Output()
				smLimit, err := strconv.Atoi(crqLimits["count/servicemonitors.monitoring.coreos.com"])
				o.Expect(err).NotTo(o.HaveOccurred(), "failed to parse servicemonitor limit %s", crqLimits["count/servicemonitors.monitoring.coreos.com"])
				if count <= smLimit {
					o.Expect(err).NotTo(o.HaveOccurred())
				} else {
					o.Expect(output).To(o.MatchRegexp(`servicemonitors.*forbidden: exceeded quota`))
				}
			}

			// Re-check pod count (deployment won't create pods without resource requests)
			podsCount, err = oc.Run("get").Args("-n", namespace, "clusterresourcequota", clusterQuotaName, "-o", `jsonpath={.status.namespaces[*].status.used.pods}`).Output()
			o.Expect(err).NotTo(o.HaveOccurred())
			currentPodCount, _ := strconv.Atoi(strings.TrimSpace(podsCount))
			e2e.Logf("Current pod count after all resource creation: %d, limit: %d", currentPodCount, limits)

			// Additional validation - test quota limits by creating more resources
			g.By("Verify quota limits by attempting to exceed them")
			for i := currentPodCount; i <= limits; i++ {
				podname := fmt.Sprintf("%s-pod-%d", caseID, i)
				podParams := []string{"-n", namespace, "-f", podTemplate, "-p", "NAME=" + podname, "REQUEST_MEMORY=1Gi", "REQUEST_CPU=1", "LIMITS_MEMORY=1Gi", "LIMITS_CPU=1"}
				podConfigFile := compat_otp.ProcessTemplate(oc, podParams...)
				output, err := oc.AsAdmin().WithoutNamespace().Run("-n", namespace, "create").Args("-f", podConfigFile).Output()
				if i < limits {
					o.Expect(err).NotTo(o.HaveOccurred())
				} else {
					o.Expect(output).To(o.MatchRegexp(`pods.*forbidden: exceeded quota`))
				}
			}

			cmLimit, err := strconv.Atoi(crqLimits["configmaps"])
			o.Expect(err).NotTo(o.HaveOccurred(), "failed to parse configmaps limit %s", crqLimits["configmaps"])
			cmCount, err := oc.Run("get").Args("-n", namespace, "clusterresourcequota", clusterQuotaName, "-o", `jsonpath={.status.namespaces[*].status.used.configmaps}`).Output()
			o.Expect(err).NotTo(o.HaveOccurred())
			cmUsedCount, _ := strconv.Atoi(strings.TrimSpace(cmCount))
			for i := cmUsedCount; i <= cmLimit; i++ {
				configmapName := fmt.Sprintf("%s-configmap-%d", caseID, i)
				output, err := oc.Run("create").Args("-n", namespace, "configmap", configmapName).Output()
				if i < cmLimit {
					o.Expect(err).NotTo(o.HaveOccurred())
				} else {
					o.Expect(output).To(o.MatchRegexp(`configmaps.*forbidden: exceeded quota`))
				}
			}

			g.By("Verify all resource quotas are within limits")
			for _, resourceName := range []string{"pods", "cpu", "memory", "configmaps"} {
				usedStr, err := oc.Run("get").Args("-n", namespace, "clusterresourcequota", clusterQuotaName, "-o", fmt.Sprintf(`jsonpath={.status.namespaces[*].status.used.%s}`, resourceName)).Output()
				o.Expect(err).NotTo(o.HaveOccurred())
				usedStr = strings.TrimSpace(usedStr)
				o.Expect(usedStr).NotTo(o.BeEmpty(), "resource %s used value should not be empty", resourceName)

				usedQty, err := resource.ParseQuantity(usedStr)
				o.Expect(err).NotTo(o.HaveOccurred(), "failed to parse used %s: %s", resourceName, usedStr)

				limitQty, err := resource.ParseQuantity(crqLimits[resourceName])
				o.Expect(err).NotTo(o.HaveOccurred(), "failed to parse limit %s: %s", resourceName, crqLimits[resourceName])

				e2e.Logf("Resource %s: used=%s, limit=%s", resourceName, usedQty.String(), limitQty.String())
				o.Expect(usedQty.Sign()).To(o.BeNumerically(">", 0), "resource %s used should be > 0", resourceName)
				o.Expect(usedQty.Cmp(limitQty)).To(o.BeNumerically("<=", 0), "resource %s used %s exceeds limit %s", resourceName, usedQty.String(), limitQty.String())
			}

			if !skipSecretsValidation {
				// Delete pods to trigger service account token secret garbage collection
				g.By("Delete all pods to clean up service account token secrets")
				err = wait.PollUntilContextTimeout(context.Background(), 2*time.Second, 180*time.Second, false, func(ctx context.Context) (bool, error) {
					podList, err := oc.Run("get").Args("-n", namespace, "pods", "-o", "name").Output()
					if err != nil {
						e2e.Logf("Transient error listing pods, will retry: %v", err)
						return false, nil
					}
					remainingPods := strings.TrimSpace(podList)
					if len(remainingPods) == 0 {
						e2e.Logf("All pods deleted successfully")
						return true, nil
					}
					// Delete each discovered pod
					e2e.Logf("Deleting pods: %s", remainingPods)
					for _, podName := range strings.Split(remainingPods, "\n") {
						if podName == "" {
							continue
						}
						err := oc.Run("delete").Args("-n", namespace, podName, "--ignore-not-found=true", "--grace-period=0", "--force").Execute()
						if err != nil {
							e2e.Logf("Error deleting pod %s: %v", podName, err)
							return false, err
						}
					}
					return false, nil
				})
				o.Expect(err).NotTo(o.HaveOccurred(), "Pods did not delete in time")

				// Wait for service account token secrets to be garbage collected
				secretsLimitQty, err := resource.ParseQuantity(crqLimits["secrets"])
				o.Expect(err).NotTo(o.HaveOccurred(), "failed to parse secrets limit")
				e2e.Logf("Waiting for secrets quota to stabilize at or below limit %s", secretsLimitQty.String())
				err = wait.PollUntilContextTimeout(context.Background(), 2*time.Second, 300*time.Second, false, func(ctx context.Context) (bool, error) {
					secretsCountStr, err := oc.Run("get").Args("-n", namespace, "clusterresourcequota", clusterQuotaName, "-o", `jsonpath={.status.namespaces[*].status.used.secrets}`).Output()
					if err != nil {
						e2e.Logf("Transient error getting secrets count, will retry: %v", err)
						return false, nil
					}
					secretsCountStr = strings.TrimSpace(secretsCountStr)
					if secretsCountStr == "" {
						e2e.Logf("Secrets count is empty, will retry")
						return false, nil
					}
					currentSecretsQty, err := resource.ParseQuantity(secretsCountStr)
					if err != nil {
						e2e.Logf("Failed to parse secrets count '%s', will retry: %v", secretsCountStr, err)
						return false, nil
					}
					e2e.Logf("Current secrets count in quota: %s, limit: %s", currentSecretsQty.String(), secretsLimitQty.String())
					// Verify secrets are within limit after cleanup
					return currentSecretsQty.Cmp(secretsLimitQty) <= 0, nil
				})
				o.Expect(err).NotTo(o.HaveOccurred(), "ClusterResourceQuota secrets count did not stabilize after pod deletion")

				g.By("Verify secrets quota is within limits after pod cleanup")
				usedSecretsStr, err := oc.Run("get").Args("-n", namespace, "clusterresourcequota", clusterQuotaName, "-o", `jsonpath={.status.namespaces[*].status.used.secrets}`).Output()
				o.Expect(err).NotTo(o.HaveOccurred())
				usedSecretsStr = strings.TrimSpace(usedSecretsStr)
				o.Expect(usedSecretsStr).NotTo(o.BeEmpty(), "secrets used value should not be empty")

				usedSecretsQty, err := resource.ParseQuantity(usedSecretsStr)
				o.Expect(err).NotTo(o.HaveOccurred(), "failed to parse used secrets: %s", usedSecretsStr)

				secretsLimitQty2, err := resource.ParseQuantity(crqLimits["secrets"])
				o.Expect(err).NotTo(o.HaveOccurred(), "failed to parse secrets limit")

				e2e.Logf("Final secrets count: used=%s, limit=%s", usedSecretsQty.String(), secretsLimitQty2.String())
				o.Expect(usedSecretsQty.Sign()).To(o.BeNumerically(">", 0), "secrets count should be greater than 0")
				o.Expect(usedSecretsQty.Cmp(secretsLimitQty2)).To(o.BeNumerically("<=", 0), "secrets count should be within limit")
			}
		})

	// OCP-50362 Pre-upgrade: create bad webhooks and leave them for post-upgrade
	// validation. Run via the openshift/upgrade-validation/pre suite.
	g.It("[OTP][OCP-50362][PreChkUpgrade] should create bad admission webhooks before upgrade [Serial][apigroup:config.openshift.io][apigroup:admissionregistration.k8s.io][apigroup:apiextensions.k8s.io][Suite:openshift/upgrade-validation]", g.Label("Serial", "apigroup:admissionregistration.k8s.io", "apigroup:apiextensions.k8s.io", "apigroup:config.openshift.io"), g.Serial,
		ote.Informing(), func() {
			var (
				namespace                    = "ocp-50362-upgrade"
				serviceName                  = "example-service"
				serviceNamespace             = "example-namespace"
				badValidatingWebhookName     = "test-validating-upgrade-cfg"
				badMutatingWebhookName       = "test-mutating-upgrade-cfg"
				badCrdWebhookName            = "testcrdwebhooks-upgrade.tests-upgrade.com"
				kubeApiserverCoStatus        = map[string]string{"Available": "True", "Progressing": "False", "Degraded": "False"}
				kasRolloutStatus             = map[string]string{"Available": "True", "Progressing": "True", "Degraded": "False"}
				webHookErrorConditionTypes   = []string{"ValidatingAdmissionWebhookConfigurationError", "MutatingAdmissionWebhookConfigurationError", "CRDConversionWebhookConfigurationError"}
				status                       = "True"
				webhookServiceFailureReasons = []string{"WebhookServiceNotFound", "WebhookServiceNotReady", "WebhookServiceConnectionError"}
			)

			validatingWebHook := admissionWebhook{
				name: badValidatingWebhookName, webhookname: "test.validating.upgrade.com",
				servicenamespace: serviceNamespace, servicename: serviceName, namespace: namespace,
				apigroups: "", apiversions: "v1", operations: "CREATE", resources: "pods",
				template: apiserverAuthFixture("ValidatingWebhookConfigurationTemplate.yaml"),
			}
			mutatingWebHook := admissionWebhook{
				name: badMutatingWebhookName, webhookname: "test.mutating.upgrade.com",
				servicenamespace: serviceNamespace, servicename: serviceName, namespace: namespace,
				apigroups: "authorization.k8s.io", apiversions: "v1", operations: "*", resources: "subjectaccessreviews",
				template: apiserverAuthFixture("MutatingWebhookConfigurationTemplate.yaml"),
			}
			crdWebHook := admissionWebhook{
				name: badCrdWebhookName, webhookname: "tests-upgrade.com",
				servicenamespace: serviceNamespace, servicename: serviceName, namespace: namespace,
				apigroups: "", apiversions: "v1", operations: "CREATE", resources: "pods",
				singularname: "testcrdwebhooks-upgrade", pluralname: "testcrdwebhooks-upgrade", kind: "TestCrdWebhook", shortname: "tcw", version: "v1beta1",
				template: apiserverAuthFixture("CRDWebhookConfigurationTemplate.yaml"),
			}

			ownedWebhookNames := []string{validatingWebHook.webhookname, mutatingWebHook.webhookname, crdWebHook.name}

			kasStatusBefore := getCoStatus(oc, "kube-apiserver", kubeApiserverCoStatus)
			if !reflect.DeepEqual(kasStatusBefore, kubeApiserverCoStatus) && !reflect.DeepEqual(kasStatusBefore, kasRolloutStatus) {
				g.Skip("kube-apiserver operator is not in a stable status")
			}

			g.By("1 - Create custom namespace for admission hook references")
			// Clean up any existing namespace from previous runs
			oc.WithoutNamespace().Run("delete").Args("project", namespace, "--ignore-not-found").Execute()
			// Wait a bit for namespace deletion to complete
			time.Sleep(5 * time.Second)
			o.Expect(oc.WithoutNamespace().Run("new-project").Args(namespace).Execute()).To(o.Succeed())

			g.By("2 - Create bad ValidatingWebhookConfiguration with invalid service and namespace references")
			validatingWebHook.createAdmissionWebhookFromTemplate(oc)
			_, isAvailable := checkIfResourceAvailable(oc, "ValidatingWebhookConfiguration", []string{badValidatingWebhookName}, "")
			o.Expect(isAvailable).To(o.BeTrue())

			g.By("3 - Create bad MutatingWebhookConfiguration with invalid service and namespace references")
			mutatingWebHook.createAdmissionWebhookFromTemplate(oc)
			_, isAvailable = checkIfResourceAvailable(oc, "MutatingWebhookConfiguration", []string{badMutatingWebhookName}, "")
			o.Expect(isAvailable).To(o.BeTrue())

			g.By("4 - Create bad CRDWebhookConfiguration with invalid service and namespace references")
			crdWebHook.createAdmissionWebhookFromTemplate(oc)
			_, isAvailable = checkIfResourceAvailable(oc, "crd", []string{badCrdWebhookName}, "")
			o.Expect(isAvailable).To(o.BeTrue())

			g.By("5 - Check for information error message on kube-apiserver cluster w.r.t bad resource reference for admission webhooks")
			compareAPIServerWebhookConditions(oc, webhookServiceFailureReasons, status, webHookErrorConditionTypes, ownedWebhookNames...)
			compareAPIServerWebhookConditions(oc, "AdmissionWebhookMatchesVirtualResource", status, []string{"VirtualResourceAdmissionError"}, ownedWebhookNames...)

			g.By("6 - Check for kube-apiserver operator status after bad validating webhook added")
			currentKAStatus := getCoStatus(oc, "kube-apiserver", kubeApiserverCoStatus)
			if !(reflect.DeepEqual(currentKAStatus, kasStatusBefore) || reflect.DeepEqual(currentKAStatus, kubeApiserverCoStatus)) {
				e2e.Failf("kube-apiserver operator status changed after creating bad admission webhooks")
			}

			e2e.Logf("Pre-upgrade test passed. Bad webhooks created and will persist through upgrade.")
		})

	// OCP-50362 Post-upgrade: verify bad webhooks survived the upgrade. Run via
	// the openshift/upgrade-validation/post suite.
	g.It("[OTP][OCP-50362][PstChkUpgrade] should verify bad admission webhooks persisted through upgrade [Serial][apigroup:config.openshift.io][apigroup:admissionregistration.k8s.io][apigroup:apiextensions.k8s.io][Suite:openshift/upgrade-validation]", g.Label("Serial", "apigroup:admissionregistration.k8s.io", "apigroup:apiextensions.k8s.io", "apigroup:config.openshift.io"), g.Serial,
		ote.Informing(), func() {
			var (
				namespace                  = "ocp-50362-upgrade"
				badValidatingWebhookName   = "test-validating-upgrade-cfg"
				badMutatingWebhookName     = "test-mutating-upgrade-cfg"
				badCrdWebhookName          = "testcrdwebhooks-upgrade.tests-upgrade.com"
				kubeApiserverCoStatus      = map[string]string{"Available": "True", "Progressing": "False", "Degraded": "False"}
				kasRolloutStatus           = map[string]string{"Available": "True", "Progressing": "True", "Degraded": "False"}
				webHookErrorConditionTypes = []string{"ValidatingAdmissionWebhookConfigurationError", "MutatingAdmissionWebhookConfigurationError", "CRDConversionWebhookConfigurationError", "VirtualResourceAdmissionError"}
				status                     = "True"
			)

			// webhook and CRD names created by the pre-upgrade counterpart of this test
			ownedWebhookNames := []string{"test.validating.upgrade.com", "test.mutating.upgrade.com", badCrdWebhookName}

			defer func() {
				_ = oc.Run("delete").Args("ValidatingWebhookConfiguration", badValidatingWebhookName, "--ignore-not-found").Execute()
				_ = oc.Run("delete").Args("MutatingWebhookConfiguration", badMutatingWebhookName, "--ignore-not-found").Execute()
				_ = oc.Run("delete").Args("crd", badCrdWebhookName, "--ignore-not-found").Execute()
				_ = oc.WithoutNamespace().Run("delete").Args("project", namespace, "--ignore-not-found").Execute()
			}()

			kasStatusBefore := getCoStatus(oc, "kube-apiserver", kubeApiserverCoStatus)
			if !reflect.DeepEqual(kasStatusBefore, kubeApiserverCoStatus) && !reflect.DeepEqual(kasStatusBefore, kasRolloutStatus) {
				g.Skip("kube-apiserver operator is not in a stable status")
			}

			g.By("1 - Check presence of admission webhooks created in pre-upgrade steps")
			output, available := checkIfResourceAvailable(oc, "ValidatingWebhookConfiguration", []string{badValidatingWebhookName}, "")
			if !available && strings.Contains(output, "not found") {
				g.Skip(fmt.Sprintf("Resources not found in PstChk when PreChk may have failed :: %s", output))
			}

			output, available = checkIfResourceAvailable(oc, "MutatingWebhookConfiguration", []string{badMutatingWebhookName}, "")
			if !available && strings.Contains(output, "not found") {
				g.Skip(fmt.Sprintf("Resources not found in PstChk when PreChk may have failed :: %s", output))
			}

			output, available = checkIfResourceAvailable(oc, "crd", []string{badCrdWebhookName}, "")
			if !available && strings.Contains(output, "not found") {
				g.Skip(fmt.Sprintf("Resources not found in PstChk when PreChk may have failed :: %s", output))
			}

			g.By("2 - Check for information message after upgrade on kube-apiserver cluster when bad admission webhooks are present")
			webhookServiceFailureReasons := []string{"WebhookServiceNotFound", "WebhookServiceNotReady", "WebhookServiceConnectionError", "AdmissionWebhookMatchesVirtualResource"}
			compareAPIServerWebhookConditions(oc, webhookServiceFailureReasons, status, webHookErrorConditionTypes, ownedWebhookNames...)

			g.By("3 - Check for kube-apiserver operator status after upgrade when cluster has bad webhooks present")
			currentKAStatus := getCoStatus(oc, "kube-apiserver", kubeApiserverCoStatus)
			if !(reflect.DeepEqual(currentKAStatus, kasStatusBefore) || reflect.DeepEqual(currentKAStatus, kubeApiserverCoStatus)) {
				e2e.Failf("kube-apiserver operator status changed post-upgrade with bad webhooks")
			}

			g.By("4 - Delete all bad webhooks from upgraded cluster")
			_ = oc.Run("delete").Args("ValidatingWebhookConfiguration", badValidatingWebhookName, "--ignore-not-found").Execute()
			_ = oc.Run("delete").Args("MutatingWebhookConfiguration", badMutatingWebhookName, "--ignore-not-found").Execute()
			_ = oc.Run("delete").Args("crd", badCrdWebhookName, "--ignore-not-found").Execute()

			g.By("5 - Check for informational error message presence after deletion of bad webhooks in upgraded cluster")
			compareAPIServerWebhookConditions(oc, "", "False", webHookErrorConditionTypes, ownedWebhookNames...)

			g.By("6 - Check for kube-apiserver operator status after deletion of bad webhooks in upgraded cluster")
			currentKAStatus = getCoStatus(oc, "kube-apiserver", kubeApiserverCoStatus)
			if !(reflect.DeepEqual(currentKAStatus, kasStatusBefore) || reflect.DeepEqual(currentKAStatus, kubeApiserverCoStatus)) {
				e2e.Failf("kube-apiserver operator status changed after deleting bad webhooks post-upgrade")
			}

			e2e.Logf("Post-upgrade test passed. Bad webhooks persisted through upgrade and cleaned up successfully.")
		})

	// OCP-54745 Pre-upgrade: create a ClusterResourceQuota for post-upgrade
	// validation. Run via the openshift/upgrade-validation/pre suite.
	g.It("[OTP][OCP-54745][PreChkUpgrade] should create ClusterResourceQuota before upgrade [apigroup:quota.openshift.io][apigroup:monitoring.coreos.com][Suite:openshift/upgrade-validation]", g.Label("apigroup:monitoring.coreos.com", "apigroup:quota.openshift.io"),
		ote.Informing(), func() {
			const caseID = "ocp-54745"
			namespace := caseID + "-quota-upgrade-test"
			clusterQuotaName := caseID + "-crq-upgrade-test"
			crqLimits := map[string]string{
				"pods": "4", "secrets": "10", "cpu": "7", "memory": "5Gi",
				"requests.cpu": "6", "requests.memory": "6Gi", "limits.cpu": "6", "limits.memory": "6Gi",
				"configmaps": "5", "count/deployments.apps": "1",
				"count/templates.template.openshift.io": "3", "count/servicemonitors.monitoring.coreos.com": "1",
			}

			g.By("1 - Create custom project for Pre & Post Upgrade ClusterResourceQuota test")
			o.Expect(oc.WithoutNamespace().AsAdmin().Run("create").Args("ns", namespace).Execute()).To(o.Succeed())

			g.By("2 - Create ClusterResourceQuota resource")
			o.Expect(oc.WithoutNamespace().AsAdmin().Run("create").Args("-n", namespace, "-f", apiserverAuthFixture("clusterresourcequota.yaml")).Execute()).To(o.Succeed())
			params := []string{"-n", namespace, "clusterresourequotaremplate", "-p",
				"NAME=" + clusterQuotaName, "LABEL=" + namespace,
				"PODS_LIMIT=" + crqLimits["pods"], "SECRETS_LIMIT=" + crqLimits["secrets"],
				"CPU_LIMIT=" + crqLimits["cpu"], "MEMORY_LIMIT=" + crqLimits["memory"],
				"REQUESTS_CPU=" + crqLimits["requests.cpu"], "REQUEST_MEMORY=" + crqLimits["requests.memory"],
				"LIMITS_CPU=" + crqLimits["limits.cpu"], "LIMITS_MEMORY=" + crqLimits["limits.memory"],
				"CONFIGMAPS_LIMIT=" + crqLimits["configmaps"],
				"TEMPLATE_COUNT=" + crqLimits["count/templates.template.openshift.io"],
				"SERVICE_MONITOR=" + crqLimits["count/servicemonitors.monitoring.coreos.com"],
				"DEPLOYMENT=" + crqLimits["count/deployments.apps"],
			}
			quotaConfigFile := compat_otp.ProcessTemplate(oc, params...)
			o.Expect(oc.WithoutNamespace().AsAdmin().Run("create").Args("-n", namespace, "-f", quotaConfigFile).Execute()).To(o.Succeed())

			g.By("3 - Create multiple secrets to test ClusterResourceQuota")
			createSecretsWithQuotaValidation(oc, namespace, clusterQuotaName, crqLimits, caseID)

			g.By("4 - Create pods before upgrade (remaining will be created post-upgrade)")
			podsCount, err := oc.Run("get").Args("-n", namespace, "clusterresourcequota", clusterQuotaName, "-o", `jsonpath={.status.namespaces[*].status.used.pods}`).Output()
			o.Expect(err).NotTo(o.HaveOccurred())
			existingPodCount, _ := strconv.Atoi(strings.TrimSpace(podsCount))
			limits, _ := strconv.Atoi(crqLimits["pods"])
			podTemplate := apiserverAuthFixture("ocp54745-pod.yaml")
			for i := existingPodCount; i < limits-2; i++ {
				podname := fmt.Sprintf("%s-pod-%d", caseID, i)
				params := []string{"-n", namespace, "-f", podTemplate, "-p", "NAME=" + podname, "REQUEST_MEMORY=1Gi", "REQUEST_CPU=1", "LIMITS_MEMORY=1Gi", "LIMITS_CPU=1"}
				podConfigFile := compat_otp.ProcessTemplate(oc, params...)
				o.Expect(oc.AsAdmin().WithoutNamespace().Run("-n", namespace, "create").Args("-f", podConfigFile).Execute()).To(o.Succeed())
			}

			e2e.Logf("Pre-upgrade test passed. ClusterResourceQuota created with resources and will persist through upgrade.")
		})

	// OCP-54745 Post-upgrade: verify the ClusterResourceQuota survived the upgrade.
	// Run via the openshift/upgrade-validation/post suite.
	g.It("[OTP][OCP-54745][PstChkUpgrade] should verify ClusterResourceQuota persisted through upgrade [apigroup:quota.openshift.io][apigroup:monitoring.coreos.com][Suite:openshift/upgrade-validation]", g.Label("apigroup:monitoring.coreos.com", "apigroup:quota.openshift.io"),
		ote.Informing(), func() {
			const caseID = "ocp-54745"
			namespace := caseID + "-quota-upgrade-test"
			clusterQuotaName := caseID + "-crq-upgrade-test"
			crqLimits := map[string]string{
				"pods": "4", "secrets": "10", "cpu": "7", "memory": "5Gi",
				"configmaps": "5",
			}

			defer func() {
				_ = oc.AsAdmin().WithoutNamespace().Run("delete", "project").Args(namespace, "--ignore-not-found").Execute()
				_ = oc.WithoutNamespace().AsAdmin().Run("delete").Args("clusterresourcequota", clusterQuotaName, "--ignore-not-found").Execute()
			}()

			g.By("1 - Verify ClusterResourceQuota exists from pre-upgrade")
			_, isAvailable := checkIfResourceAvailable(oc, "clusterresourcequota", []string{clusterQuotaName}, "")
			if !isAvailable {
				g.Skip("ClusterResourceQuota not found - PreChk may have failed")
			}

			g.By("2 - Create remaining pods post-upgrade to validate quota limits")
			podsCount, err := oc.Run("get").Args("-n", namespace, "clusterresourcequota", clusterQuotaName, "-o", `jsonpath={.status.namespaces[*].status.used.pods}`).Output()
			o.Expect(err).NotTo(o.HaveOccurred())
			existingPodCount, _ := strconv.Atoi(strings.TrimSpace(podsCount))
			limits, _ := strconv.Atoi(crqLimits["pods"])
			podTemplate := apiserverAuthFixture("ocp54745-pod.yaml")
			for i := existingPodCount; i <= limits; i++ {
				podname := fmt.Sprintf("%s-pod-%d", caseID, i)
				params := []string{"-n", namespace, "-f", podTemplate, "-p", "NAME=" + podname, "REQUEST_MEMORY=1Gi", "REQUEST_CPU=1", "LIMITS_MEMORY=1Gi", "LIMITS_CPU=1"}
				podConfigFile := compat_otp.ProcessTemplate(oc, params...)
				output, err := oc.AsAdmin().WithoutNamespace().Run("-n", namespace, "create").Args("-f", podConfigFile).Output()
				if i < limits {
					o.Expect(err).NotTo(o.HaveOccurred())
				} else {
					o.Expect(output).To(o.MatchRegexp("pods.*forbidden: exceeded quota"))
				}
			}

			g.By("3 - Create configmaps to test quota limits post-upgrade")
			cmCount, err := oc.Run("get").Args("-n", namespace, "clusterresourcequota", clusterQuotaName, "-o", `jsonpath={.status.namespaces[*].status.used.configmaps}`).Output()
			o.Expect(err).NotTo(o.HaveOccurred())
			cmUsedCount, _ := strconv.Atoi(strings.TrimSpace(cmCount))
			cmLimits, _ := strconv.Atoi(crqLimits["configmaps"])
			for i := cmUsedCount; i <= cmLimits; i++ {
				configmapName := fmt.Sprintf("%s-configmap-%d", caseID, i)
				output, err := oc.Run("create").Args("-n", namespace, "configmap", configmapName).Output()
				if i < cmLimits {
					o.Expect(err).NotTo(o.HaveOccurred())
				} else {
					o.Expect(output).To(o.MatchRegexp("configmaps.*forbidden: exceeded quota"))
				}
			}

			e2e.Logf("Post-upgrade test passed. ClusterResourceQuota persisted and quota limits still enforced.")
		})

	// OCP-50188: An informational error on kube-apiserver in case an admission webhook is installed for a virtual resource
	g.It("[OTP][OCP-50188] should show informational error when admission webhook is installed for a virtual resource [Serial]", g.Label("Serial"), g.Serial, ote.Informing(), func() {
		var (
			validatingWebhookName = "test-validating-cfg"
			mutatingWebhookName   = "test-mutating-cfg"
			validatingWebhook     = apiserverAuthFixture("ValidatingWebhookConfigurationTemplate.yaml")
			mutatingWebhook       = apiserverAuthFixture("MutatingWebhookConfigurationTemplate.yaml")
			kubeApiserverCoStatus = map[string]string{"Available": "True", "Progressing": "False", "Degraded": "False"}
			serviceName           = "testservice"
			serviceNamespace      = "testnamespace"
			reason                = "AdmissionWebhookMatchesVirtualResource"
		)

		compat_otp.By("Pre-requisities step : Create new namespace for the tests.")
		oc.SetupProject()

		validatingWebHook := admissionWebhook{
			name:             validatingWebhookName,
			webhookname:      "test.validating.com",
			servicenamespace: serviceNamespace,
			servicename:      serviceName,
			namespace:        oc.Namespace(),
			apigroups:        "authorization.k8s.io",
			apiversions:      "v1",
			operations:       "*",
			resources:        "subjectaccessreviews",
			template:         validatingWebhook,
		}

		mutatingWebHook := admissionWebhook{
			name:             mutatingWebhookName,
			webhookname:      "test.mutating.com",
			servicenamespace: serviceNamespace,
			servicename:      serviceName,
			namespace:        oc.Namespace(),
			apigroups:        "authorization.k8s.io",
			apiversions:      "v1",
			operations:       "*",
			resources:        "subjectaccessreviews",
			template:         mutatingWebhook,
		}

		ownedWebhookNames := []string{validatingWebHook.webhookname, mutatingWebHook.webhookname}

		compat_otp.By("1) Create a ValidatingWebhookConfiguration with virtual resource reference.")
		defer func() {
			oc.AsAdmin().WithoutNamespace().Run("delete").Args("ValidatingWebhookConfiguration", validatingWebhookName, "--ignore-not-found").Execute()
		}()
		preConfigKasStatus := getCoStatus(oc, "kube-apiserver", kubeApiserverCoStatus)
		validatingWebHook.createAdmissionWebhookFromTemplate(oc)
		_, isAvailable := apiserverauth.CheckIfResourceAvailable(oc, "ValidatingWebhookConfiguration", []string{validatingWebhookName}, "")
		o.Expect(isAvailable).Should(o.BeTrue())
		e2e.Logf("Test step-1 has passed : Creation of ValidatingWebhookConfiguration with virtual resource reference succeeded.")

		compat_otp.By("2) Check for kube-apiserver operator status after virtual resource reference for a validating webhook added.")
		kasOperatorCheckForStep(oc, preConfigKasStatus, "2", "virtual resource reference for a validating webhook added")
		e2e.Logf("Test step-2 has passed : Kube-apiserver operator are in normal after virtual resource reference for a validating webhook added.")

		compat_otp.By("3) Check for information message on kube-apiserver cluster w.r.t virtual resource reference for a validating webhook")
		compareAPIServerWebhookConditions(oc, reason, "True", []string{`VirtualResourceAdmissionError`}, ownedWebhookNames...)
		validatingDelErr := oc.AsAdmin().WithoutNamespace().Run("delete").Args("ValidatingWebhookConfiguration", validatingWebhookName).Execute()
		o.Expect(validatingDelErr).NotTo(o.HaveOccurred())
		e2e.Logf("Test step-3 has passed : Kube-apiserver reports expected informational errors after virtual resource reference for a validating webhook added.")

		compat_otp.By("4) Create a MutatingWebhookConfiguration with a virtual resource reference.")
		defer func() {
			oc.AsAdmin().WithoutNamespace().Run("delete").Args("MutatingWebhookConfiguration", mutatingWebhookName, "--ignore-not-found").Execute()
		}()
		preConfigKasStatus = getCoStatus(oc, "kube-apiserver", kubeApiserverCoStatus)
		mutatingWebHook.createAdmissionWebhookFromTemplate(oc)
		_, isAvailable = apiserverauth.CheckIfResourceAvailable(oc, "MutatingWebhookConfiguration", []string{mutatingWebhookName}, "")
		o.Expect(isAvailable).Should(o.BeTrue())
		e2e.Logf("Test step-4 has passed : Creation of MutatingWebhookConfiguration with virtual resource reference succeeded.")

		compat_otp.By("5) Check for kube-apiserver operator status after virtual resource reference for a Mutating webhook added.")
		kasOperatorCheckForStep(oc, preConfigKasStatus, "5", "virtual resource reference for a Mutating webhook added")
		e2e.Logf("Test step-5 has passed : Kube-apiserver operators are in normal after virtual resource reference for a mutating webhook added.")

		compat_otp.By("6) Check for information message on kube-apiserver cluster w.r.t virtual resource reference for mutating webhook")
		compareAPIServerWebhookConditions(oc, reason, "True", []string{`VirtualResourceAdmissionError`}, ownedWebhookNames...)
		preConfigKasStatus = getCoStatus(oc, "kube-apiserver", kubeApiserverCoStatus)
		mutatingDelErr := oc.AsAdmin().WithoutNamespace().Run("delete").Args("MutatingWebhookConfiguration", mutatingWebhookName).Execute()
		o.Expect(mutatingDelErr).NotTo(o.HaveOccurred())
		e2e.Logf("Test step-6 has passed : Kube-apiserver reports expected informational errors after deleting webhooks.")

		compat_otp.By("7) Check for webhook admission error free kube-apiserver cluster after deleting webhooks.")
		compareAPIServerWebhookConditions(oc, "", "False", []string{`VirtualResourceAdmissionError`}, ownedWebhookNames...)
		kasOperatorCheckForStep(oc, preConfigKasStatus, "7", "deleting webhooks")
		e2e.Logf("Test step-7 has passed : No webhook admission error seen after purging webhooks.")
		e2e.Logf("All test case steps are passed.!")
	})

	// OCP-53095: RapiDAST API Security Scan for OpenShift and Kubernetes API endpoints
	g.It("[OTP][OCP-53095] should perform RapiDAST API security scan for OpenShift and Kubernetes API endpoints [APIServer_Disruptive][Slow]", g.Label("Slow"), ote.Informing(), func() {
		tmpdir := filepath.Join(os.TempDir(), "rapidast-"+compat_otp.GetRandomString())
		defer os.RemoveAll(tmpdir)
		o.Expect(os.MkdirAll(tmpdir, 0755)).To(o.Succeed())

		oc.SetupProject()
		configFile := exutil.FixturePath("testdata", "oap", "certmanager", "rapidast-config.yaml")
		apiserverauth.RapidastScan(oc, oc.Namespace(), configFile, tmpdir)
	})
})
