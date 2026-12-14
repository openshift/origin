package apiserver

import (
	"context"
	"fmt"
	"regexp"
	"strings"
	"time"

	g "github.com/onsi/ginkgo/v2"
	o "github.com/onsi/gomega"
	ote "github.com/openshift-eng/openshift-tests-extension/pkg/ginkgo"
	exutil "github.com/openshift/origin/test/extended/util"
	compat_otp "github.com/openshift/origin/test/extended/util/compat_otp"
	"github.com/openshift/origin/test/extended/util/compat_otp/architecture"
	"k8s.io/apimachinery/pkg/util/wait"
	e2e "k8s.io/kubernetes/test/e2e/framework"
)

var _ = g.Describe("[sig-api-machinery][Feature:APIServer][Feature:PullSecret]", g.Label("Feature:APIServer", "Feature:PullSecret", "sig-api-machinery"), func() {
	defer g.GinkgoRecover()

	oc := exutil.NewCLI("apiserver-pullsecret")

	g.It("[OTP][OCP-12036] User can pull a private image from a registry when a pull secret is defined [Serial][apigroup:build.openshift.io][apigroup:apps.openshift.io]", g.Label("Serial", "apigroup:apps.openshift.io", "apigroup:build.openshift.io"), g.Serial,
		ote.Informing(), func() {
			skipIfBaselineCapsMissingCapabilities(oc, "Build", "DeploymentConfig")
			skipIfProxyCluster(oc)
			architecture.SkipArchitectures(oc, architecture.MULTI)

			g.By("Create a new project required for this test execution")
			oc.SetupProject()
			namespace := oc.Namespace()

			g.By("Build hello-world from local source")
			buildName := fmt.Sprintf("pullsecret-test-%s", strings.ToLower(compat_otp.RandStr(5)))
			testBuildApp := exutil.FixturePath("testdata", "builds", "build-timing")
			err := oc.Run("new-build").Args("--binary", "--strategy=docker", "--name="+buildName, "-n", namespace).Execute()
			o.Expect(err).NotTo(o.HaveOccurred())
			br, err := exutil.StartBuildAndWait(oc, buildName, fmt.Sprintf("--from-dir=%s", testBuildApp))
			br.AssertSuccess()
			o.Expect(err).NotTo(o.HaveOccurred())

			g.By("Get dockerImageRepository value from imagestreams test")
			dockerImageRepository1, err := oc.Run("get").Args("imagestreams", buildName, "-o=jsonpath={.status.dockerImageRepository}").Output()
			o.Expect(err).NotTo(o.HaveOccurred())
			dockerServer := strings.Split(strings.TrimSpace(dockerImageRepository1), "/")
			o.Expect(dockerServer).NotTo(o.BeEmpty())

			g.By("Create another project with the second user")
			oc.SetupProject()

			g.By("Get access token")
			token, err := oc.Run("whoami").Args("-t").Output()
			o.Expect(err).NotTo(o.HaveOccurred())

			g.By("Give user admin permission")
			username := oc.Username()
			err = oc.AsAdmin().WithoutNamespace().Run("adm").Args("policy", "add-cluster-role-to-user", "cluster-admin", username).Execute()
			o.Expect(err).NotTo(o.HaveOccurred())
			defer func() {
				if err := oc.AsAdmin().WithoutNamespace().Run("adm").Args("policy", "remove-cluster-role-from-user", "cluster-admin", username).Execute(); err != nil {
					e2e.Failf("failed to remove cluster-admin from %s: %v", username, err)
				}
			}()

			g.By("Create secret for private image under project")
			err = oc.WithoutNamespace().AsAdmin().Run("create").Args("secret", "docker-registry", "user1-dockercfg", "--docker-email=any@any.com", "--docker-server="+dockerServer[0], "--docker-username="+username, "--docker-password="+token, "-n", oc.Namespace()).NotShowInfo().Execute()
			o.Expect(err).NotTo(o.HaveOccurred())

			g.By("Create new deploymentconfig from the dockerImageRepository")
			deploymentConfigYaml, err := oc.Run("create").Args("deploymentconfig", "frontend", "--image="+dockerImageRepository1, "--dry-run=client", "-o=yaml").OutputToFile("pullsecret-dc.yaml")
			o.Expect(err).NotTo(o.HaveOccurred())

			g.By("Modify the deploymentconfig and create a new deployment")
			compat_otp.ModifyYamlFileContent(deploymentConfigYaml, []compat_otp.YamlReplace{
				{Path: "spec.template.spec.containers.0.imagePullPolicy", Value: "Always"},
				{Path: "spec.template.spec.imagePullSecrets", Value: "- name: user1-dockercfg"},
			})
			err = oc.Run("create").Args("-f", deploymentConfigYaml).Execute()
			o.Expect(err).NotTo(o.HaveOccurred())

			g.By("Check if pod is properly running with expected status")
			podsList := getPodsListByLabel(oc.AsAdmin(), oc.Namespace(), "deploymentconfig=frontend")
			compat_otp.AssertPodToBeReady(oc, podsList[0], oc.Namespace())
		})

	g.It("[OTP][OCP-11905] Use well-formed pull secret with incorrect credentials will fail to build and deploy [Serial][apigroup:build.openshift.io][apigroup:apps.openshift.io]", g.Label("Serial", "apigroup:apps.openshift.io", "apigroup:build.openshift.io"), g.Serial,
		ote.Informing(), func() {
			skipIfBaselineCapsMissingCapabilities(oc, "Build", "DeploymentConfig")
			skipIfProxyCluster(oc)
			architecture.SkipArchitectures(oc, architecture.MULTI)

			g.By("Create a new project required for this test execution")
			oc.SetupProject()
			namespace := oc.Namespace()

			g.By("Build hello-world from local source")
			buildName := fmt.Sprintf("pullsecret-wrong-%s", strings.ToLower(compat_otp.RandStr(5)))
			testBuildApp := exutil.FixturePath("testdata", "builds", "build-timing")
			err := oc.Run("new-build").Args("--binary", "--strategy=docker", "--name="+buildName, "-n", namespace).Execute()
			o.Expect(err).NotTo(o.HaveOccurred())
			br, err := exutil.StartBuildAndWait(oc, buildName, fmt.Sprintf("--from-dir=%s", testBuildApp))
			br.AssertSuccess()
			o.Expect(err).NotTo(o.HaveOccurred())

			g.By("Get dockerImageRepository value from imagestreams test")
			dockerImageRepository1, err := oc.Run("get").Args("imagestreams", buildName, "-o=jsonpath={.status.dockerImageRepository}").Output()
			o.Expect(err).NotTo(o.HaveOccurred())
			dockerServer := strings.Split(strings.TrimSpace(dockerImageRepository1), "/")
			o.Expect(dockerServer).NotTo(o.BeEmpty())

			g.By("Create another project with the second user")
			oc.SetupProject()

			g.By("Give user admin permission")
			username := oc.Username()
			err = oc.AsAdmin().WithoutNamespace().Run("adm").Args("policy", "add-cluster-role-to-user", "cluster-admin", username).Execute()
			o.Expect(err).NotTo(o.HaveOccurred())
			defer func() {
				if err := oc.AsAdmin().WithoutNamespace().Run("adm").Args("policy", "remove-cluster-role-from-user", "cluster-admin", username).Execute(); err != nil {
					e2e.Failf("failed to remove cluster-admin from %s: %v", username, err)
				}
			}()

			g.By("Create secret for private image under project with wrong password")
			err = oc.WithoutNamespace().AsAdmin().Run("create").Args("secret", "docker-registry", "user1-dockercfg", "--docker-email=any@any.com", "--docker-server="+dockerServer[0], "--docker-username="+username, "--docker-password=password", "-n", oc.Namespace()).NotShowInfo().Execute()
			o.Expect(err).NotTo(o.HaveOccurred())

			g.By("Create new deploymentconfig from the dockerImageRepository")
			deploymentConfigYaml, err := oc.Run("create").Args("deploymentconfig", "frontend", "--image="+dockerImageRepository1, "--dry-run=client", "-o=yaml").OutputToFile("pullsecret-wrong-dc.yaml")
			o.Expect(err).NotTo(o.HaveOccurred())

			g.By("Modify the deploymentconfig and create a new deployment")
			compat_otp.ModifyYamlFileContent(deploymentConfigYaml, []compat_otp.YamlReplace{
				{Path: "spec.template.spec.containers.0.imagePullPolicy", Value: "Always"},
				{Path: "spec.template.spec.imagePullSecrets", Value: "- name: user1-dockercfg"},
			})
			err = oc.Run("create").Args("-f", deploymentConfigYaml).Execute()
			o.Expect(err).NotTo(o.HaveOccurred())

			g.By("Check if pod is running with the expected status")
			err = wait.PollUntilContextTimeout(context.Background(), 10*time.Second, 300*time.Second, false, func(ctx context.Context) (bool, error) {
				podOutput, err := oc.Run("get").Args("pod").Output()
				if err == nil {
					matched, _ := regexp.MatchString("frontend-1-.*(ImagePullBackOff|ErrImagePull)", podOutput)
					if matched {
						return true, nil
					}
				}
				return false, nil
			})
			compat_otp.AssertWaitPollNoErr(err, "pod did not show up with the expected status")
		})

	g.It("[OTP][OCP-11138] Deploy will fail with incorrectly formed pull secrets [apigroup:build.openshift.io][apigroup:apps.openshift.io][apigroup:image.openshift.io]", g.Label("apigroup:apps.openshift.io", "apigroup:build.openshift.io", "apigroup:image.openshift.io"),
		ote.Informing(), func() {
			skipIfBaselineCapsMissingCapabilities(oc, "Build", "DeploymentConfig", "ImageRegistry")
			skipIfProxyCluster(oc)
			architecture.SkipArchitectures(oc, architecture.MULTI)

			g.By("Create a new project required for this test execution")
			oc.SetupProject()
			namespace := oc.Namespace()

			g.By("Build hello-world from local source")
			buildName := fmt.Sprintf("pullsecret-bad-%s", strings.ToLower(compat_otp.RandStr(5)))
			testBuildApp := exutil.FixturePath("testdata", "builds", "build-timing")
			err := oc.Run("new-build").Args("--binary", "--strategy=docker", "--name="+buildName, "-n", namespace).Execute()
			o.Expect(err).NotTo(o.HaveOccurred())
			br, err := exutil.StartBuildAndWait(oc, buildName, fmt.Sprintf("--from-dir=%s", testBuildApp))
			br.AssertSuccess()
			o.Expect(err).NotTo(o.HaveOccurred())

			g.By("Get dockerImageRepository value from imagestreams test")
			dockerImageRepository1, err := oc.Run("get").Args("imagestreams", buildName, "-o=jsonpath={.status.dockerImageRepository}").Output()
			o.Expect(err).NotTo(o.HaveOccurred())

			g.By("Create another project")
			oc.SetupProject()

			g.By("Create new deploymentconfig from the dockerImageRepository")
			deploymentConfigYaml, err := oc.Run("create").Args("deploymentconfig", "frontend", "--image="+dockerImageRepository1, "--dry-run=client", "-o=yaml").OutputToFile("pullsecret-bad-dc.yaml")
			o.Expect(err).NotTo(o.HaveOccurred())

			g.By("Modify the deploymentconfig and create a new deployment with nonexistent secret")
			compat_otp.ModifyYamlFileContent(deploymentConfigYaml, []compat_otp.YamlReplace{
				{Path: "spec.template.spec.containers.0.imagePullPolicy", Value: "Always"},
				{Path: "spec.template.spec.imagePullSecrets", Value: "- name: notexist-secret"},
			})
			err = oc.Run("create").Args("-f", deploymentConfigYaml).Execute()
			o.Expect(err).NotTo(o.HaveOccurred())

			g.By("Check if pod is running with expected ImagePullBackOff status")
			err = wait.PollUntilContextTimeout(context.Background(), 5*time.Second, 60*time.Second, false, func(ctx context.Context) (bool, error) {
				podOutput, err := oc.Run("get").Args("pod").Output()
				if err == nil {
					matched, _ := regexp.MatchString("frontend-1-.*(ImagePullBackOff|ErrImagePull)", podOutput)
					return matched, nil
				}
				return false, nil
			})
			compat_otp.AssertWaitPollNoErr(err, "pod did not show up with the expected status")

			g.By("Create generic secret from deploymentconfig")
			err = oc.Run("create").Args("secret", "generic", "notmatch-secret", "--from-file="+deploymentConfigYaml).Execute()
			o.Expect(err).NotTo(o.HaveOccurred())

			g.By("Modify the deploymentconfig again and create a new deployment")
			buildName = fmt.Sprintf("pullsecret-bad-new-%s", strings.ToLower(compat_otp.RandStr(5)))
			compat_otp.ModifyYamlFileContent(deploymentConfigYaml, []compat_otp.YamlReplace{
				{Path: "metadata.name", Value: buildName},
				{Path: "spec.template.spec.containers.0.imagePullPolicy", Value: "Always"},
				{Path: "spec.template.spec.imagePullSecrets", Value: "- name: notmatch-secret"},
			})
			err = oc.Run("create").Args("-f", deploymentConfigYaml).Execute()
			o.Expect(err).NotTo(o.HaveOccurred())

			g.By("Check if pod is running with expected ImagePullBackOff status")
			err = wait.PollUntilContextTimeout(context.Background(), 5*time.Second, 60*time.Second, false, func(ctx context.Context) (bool, error) {
				podOutput, err := oc.Run("get").Args("pod").Output()
				if err == nil {
					matched, _ := regexp.MatchString(buildName+"-1-.*(ImagePullBackOff|ErrImagePull)", podOutput)
					return matched, nil
				}
				return false, nil
			})
			compat_otp.AssertWaitPollNoErr(err, "pod did not show up with the expected status")
		})

	g.It("[OTP][OCP-70369] Use bound service account tokens when generating pull secrets [apigroup:image.openshift.io]", g.Label("apigroup:image.openshift.io"),
		ote.Informing(), func() {
			randomSaAcc := "test-" + compat_otp.GetRandomString()

			oc.SetupProject()
			namespace := oc.Namespace()

			g.By("Check if Image registry is enabled")
			output, err := oc.WithoutNamespace().AsAdmin().Run("get").Args("configs.imageregistry.operator.openshift.io/cluster", "-o", `jsonpath='{.spec.managementState}'`).Output()
			o.Expect(err).NotTo(o.HaveOccurred())
			if !strings.Contains(output, "Managed") {
				g.Skip("Skipping case as registry is not enabled")
			}

			g.By("Create serviceAccount " + randomSaAcc)
			err = oc.WithoutNamespace().AsAdmin().Run("create").Args("sa", randomSaAcc, "-n", namespace).Execute()
			o.Expect(err).NotTo(o.HaveOccurred())

			g.By("Check if Token Secrets of SA are created")
			secretOutput := getResourceToBeReady(oc, asAdmin, withoutNamespace, "secrets", "-n", namespace, "-o", `jsonpath={range .items[*]}{.metadata.name}{" "}{end}`)
			o.Expect(secretOutput).ShouldNot(o.BeEmpty())
			o.Expect(secretOutput).ShouldNot(o.ContainSubstring("token"))
			o.Expect(secretOutput).Should(o.ContainSubstring("dockercfg"))

			g.By("Create a deployment that uses an image from the internal registry")
			podTemplate := apiserverAuthFixture("ocp-70369.yaml")
			params := []string{"-n", namespace, "-f", podTemplate, "-p", fmt.Sprintf("NAMESPACE=%s", namespace), "SERVICE_ACCOUNT_NAME=" + randomSaAcc}
			configFile := compat_otp.ProcessTemplate(oc, params...)
			err = oc.AsAdmin().Run("create").Args("-f", configFile, "-n", namespace).Execute()
			o.Expect(err).NotTo(o.HaveOccurred())
			podName := getPodsList(oc.AsAdmin(), namespace)
			o.Expect(podName).NotTo(o.BeEmpty())
			compat_otp.AssertPodToBeReady(oc, podName[0], namespace)

			g.By("Verify the openshift.io/internal-registry-pull-secret-ref annotation in the ServiceAccount")
			serviceCaOutput := getResourceToBeReady(oc, asAdmin, withoutNamespace, "pod", podName[0], "-n", namespace, "-o", `jsonpath={.spec.serviceAccount}`)
			o.Expect(serviceCaOutput).Should(o.ContainSubstring(randomSaAcc))
			imageSecretOutput := getResourceToBeReady(oc, asAdmin, withoutNamespace, "pod", podName[0], "-n", namespace, "-o", `jsonpath={.spec.imagePullSecrets[*].name}`)
			o.Expect(imageSecretOutput).Should(o.ContainSubstring(randomSaAcc + "-dockercfg"))
			imageSaOutput := getResourceToBeReady(oc, asAdmin, withoutNamespace, "sa", randomSaAcc, "-n", namespace, "-o", `jsonpath={.metadata.annotations.openshift\.io/internal-registry-pull-secret-ref}`)
			o.Expect(imageSaOutput).Should(o.ContainSubstring(randomSaAcc + "-dockercfg"))

			g.By("Verify no reconciliation loops cause unbounded dockercfg secret creation")
			saName := "my-test-sa"
			saYAML := fmt.Sprintf(`apiVersion: v1
kind: ServiceAccount
metadata:
  name: %s
`, saName)

			for i := 0; i < 10; i++ {
				output, err := oc.WithoutNamespace().AsAdmin().Run("create").Args("-n", namespace, "-f", "-").InputString(saYAML).Output()
				if err != nil {
					if !strings.Contains(output, "AlreadyExists") {
						e2e.Failf("Failed to create ServiceAccount: %v", err.Error())
					}
					err = oc.WithoutNamespace().AsAdmin().Run("replace").Args("-n", namespace, "-f", "-").InputString(saYAML).Execute()
					o.Expect(err).NotTo(o.HaveOccurred())
				}
				time.Sleep(2 * time.Second)
			}

			saList := getResourceToBeReady(oc, asAdmin, withoutNamespace, "-n", namespace, "sa", saName, "-o=jsonpath={.metadata.name}")
			o.Expect(saList).NotTo(o.BeEmpty())

			saNameSecretTypes, err := getResource(oc, asAdmin, withoutNamespace, "-n", namespace, "secrets", `-o`, `jsonpath={range .items[?(@.metadata.ownerReferences[0].name=="`+saName+`")]}{.type}{"\n"}{end}`)
			o.Expect(err).NotTo(o.HaveOccurred())

			dockerCfgCount := 0
			serviceAccountTokenCount := 0
			for _, secretType := range strings.Split(saNameSecretTypes, "\n") {
				switch secretType {
				case "kubernetes.io/dockercfg":
					dockerCfgCount++
				case "kubernetes.io/service-account-token":
					serviceAccountTokenCount++
				}
			}
			if dockerCfgCount != 1 || serviceAccountTokenCount != 0 {
				e2e.Failf("Expected 1 dockercfg secret and 0 token secret, but found %d dockercfg secrets and %d token secrets", dockerCfgCount, serviceAccountTokenCount)
			}
		})

	g.It("[OTP][OCP-68400] should not generate image pull secrets for internal registry when internal registry is disabled [APIServer_Disruptive][Slow][Disruptive][apigroup:imageregistry.operator.openshift.io]", g.Label("Disruptive", "Slow", "apigroup:imageregistry.operator.openshift.io"),
		ote.Informing(), func() {
			namespace := "ocp-68400"

			err := oc.AsAdmin().WithoutNamespace().Run("create").Args("ns", namespace).Execute()
			o.Expect(err).NotTo(o.HaveOccurred())
			defer oc.AsAdmin().WithoutNamespace().Run("delete").Args("ns", namespace, "--ignore-not-found").Execute()

			g.By("1) Check if Image registry is enabled")
			output, err := oc.WithoutNamespace().AsAdmin().Run("get").Args("configs.imageregistry.operator.openshift.io/cluster", "-o", `jsonpath={.spec.managementState}`).Output()
			o.Expect(err).NotTo(o.HaveOccurred())

			currentStep := 2
			if strings.Contains(output, "Managed") {
				g.By(fmt.Sprintf("%d) Create serviceAccount test-a", currentStep))
				err = oc.WithoutNamespace().AsAdmin().Run("create").Args("sa", "test-a", "-n", namespace).Execute()
				o.Expect(err).NotTo(o.HaveOccurred())

				g.By(fmt.Sprintf("%d) Verify Token and Dockercfg Secrets of SA test-a are created", currentStep+1))
				secretOutput := getResourceToBeReady(oc, asAdmin, withoutNamespace, "secrets", "-n", namespace, "-o", "jsonpath={range .items[*]}{.metadata.name}{\" \"}{end}")
				o.Expect(string(secretOutput)).To(o.ContainSubstring("test-a-dockercfg-"), "dockercfg secret should be created for test-a")

				g.By(fmt.Sprintf("%d) Disable the Internal Image Registry", currentStep+2))
				defer func() {
					g.By("Cleanup: Re-enable Internal image registry")
					output, err := oc.WithoutNamespace().AsAdmin().Run("patch").Args("configs.imageregistry/cluster", "-p", `{"spec":{"managementState":"Managed"}}`, "--type=merge").Output()
					if err != nil {
						e2e.Logf("Warning: failed to re-enable internal image registry: %v", err)
						return
					}
					if strings.Contains(output, "patched (no change)") {
						e2e.Logf("Internal image registry was already in Managed state")
						return
					}
					// best effort: cleanup must not fail the test
					g.By("Cleanup: Wait for KAS and Image registry to stabilize after re-enabling")
					expectedStatus := map[string]string{"Available": "True", "Progressing": "False", "Degraded": "False"}
					if err := waitCoBecomes(oc, "kube-apiserver", 1500, expectedStatus); err != nil {
						e2e.Logf("Warning: kube-apiserver did not stabilize after registry re-enable: %v", err)
					}
					if err := waitCoBecomes(oc, "image-registry", 500, expectedStatus); err != nil {
						e2e.Logf("Warning: image-registry did not stabilize after re-enable: %v", err)
					}
				}()

				err = oc.WithoutNamespace().AsAdmin().Run("patch").Args("configs.imageregistry/cluster", "-p", `{"spec":{"managementState":"Removed"}}`, "--type=merge").Execute()
				o.Expect(err).NotTo(o.HaveOccurred())

				g.By(fmt.Sprintf("%d) Wait for KAS and Image registry to complete rollout after disabling", currentStep+3))
				expectedStatus := map[string]string{"Progressing": "True"}
				err = waitCoBecomes(oc, "kube-apiserver", 100, expectedStatus)
				o.Expect(err).NotTo(o.HaveOccurred(), "kube-apiserver should start progressing")

				expectedStatus = map[string]string{"Available": "True", "Progressing": "False", "Degraded": "False"}
				err = waitCoBecomes(oc, "kube-apiserver", 1500, expectedStatus)
				o.Expect(err).NotTo(o.HaveOccurred(), "kube-apiserver should become available")

				err = waitCoBecomes(oc, "image-registry", 100, expectedStatus)
				o.Expect(err).NotTo(o.HaveOccurred(), "image-registry should become available")

				g.By(fmt.Sprintf("%d) Verify Token and Dockercfg Secrets of SA test-a are removed", currentStep+4))
				secretOutput, err = getResource(oc, asAdmin, withoutNamespace, "secrets", "-n", namespace, "-o", `jsonpath={range .items[*]}{.metadata.name}{end}`)
				o.Expect(err).NotTo(o.HaveOccurred())
				o.Expect(secretOutput).Should(o.BeEmpty(), "all secrets should be removed after disabling registry")

				dockerOutput, err := getResource(oc, asAdmin, withoutNamespace, "sa", "test-a", "-n", namespace, "-o", `jsonpath={.secrets[*].name}`)
				o.Expect(err).NotTo(o.HaveOccurred())
				o.Expect(dockerOutput).ShouldNot(o.ContainSubstring("dockercfg"), "SA test-a should not reference dockercfg secrets")

				currentStep = currentStep + 5
			} else {
				e2e.Logf("Image registry managementState is %q, not Managed; skipping the Managed->Removed transition checks and verifying the disabled-registry behavior only", strings.TrimSpace(output))
			}

			g.By(fmt.Sprintf("%d) Create serviceAccount test-b after registry is disabled", currentStep))
			err = oc.WithoutNamespace().AsAdmin().Run("create").Args("sa", "test-b", "-n", namespace).Execute()
			o.Expect(err).NotTo(o.HaveOccurred())

			g.By(fmt.Sprintf("%d) Verify no Token and Dockercfg Secrets are auto-created for SA test-b", currentStep+1))
			secretOutput, err := getResource(oc, asAdmin, withoutNamespace, "secrets", "-n", namespace, "-o", `jsonpath={range .items[*]}{.metadata.name}{end}`)
			o.Expect(err).NotTo(o.HaveOccurred())
			o.Expect(secretOutput).Should(o.BeEmpty(), "no secrets should be auto-created when registry is disabled")

			dockerOutput, err := getResource(oc, asAdmin, withoutNamespace, "sa", "test-b", "-n", namespace, "-o", `jsonpath={.secrets[*].name}`)
			o.Expect(err).NotTo(o.HaveOccurred())
			o.Expect(dockerOutput).ShouldNot(o.ContainSubstring("dockercfg"), "SA test-b should not have dockercfg references")

			g.By(fmt.Sprintf("%d) Create manual dockercfg and token secrets for SA test-b", currentStep+2))
			err = oc.WithoutNamespace().AsAdmin().Run("create").Args("-n", namespace, "secret", "generic", "test-b-dockercfg-ocp68400", "--from-literal=username=myuser", "--from-literal=password=mypassword").Execute()
			o.Expect(err).NotTo(o.HaveOccurred())
			err = oc.WithoutNamespace().AsAdmin().Run("create").Args("-n", namespace, "secret", "generic", "test-b-token-ocp68400", "--from-literal=username=myuser", "--from-literal=password=mypassword").Execute()
			o.Expect(err).NotTo(o.HaveOccurred())

			g.By(fmt.Sprintf("%d) Verify manually created secrets persist", currentStep+3))
			secretOutput = getResourceToBeReady(oc, asAdmin, withoutNamespace, "secrets", "-n", namespace, "-o", "jsonpath={range .items[*]}{.metadata.name}{\" \"}{end}")
			o.Expect(string(secretOutput)).To(o.ContainSubstring("test-b-dockercfg-ocp68400"), "manual dockercfg secret should persist")
			o.Expect(string(secretOutput)).To(o.ContainSubstring("test-b-token-ocp68400"), "manual token secret should persist")

			g.By(fmt.Sprintf("%d) Verify manually created secrets have no serviceAccount references", currentStep+4))
			secretOutput, err = getResource(oc, asAdmin, withoutNamespace, "secret", "test-b-token-ocp68400", "-n", namespace, "-o", `jsonpath={.metadata.annotations.kubernetes\.io/service-account\.name}`)
			o.Expect(err).NotTo(o.HaveOccurred())
			o.Expect(secretOutput).Should(o.BeEmpty(), "manual token secret should not have SA annotation")

			secretOutput, err = getResource(oc, asAdmin, withoutNamespace, "secret", "test-b-dockercfg-ocp68400", "-n", namespace, "-o", `jsonpath={.metadata.annotations.kubernetes\.io/service-account\.name}`)
			o.Expect(err).NotTo(o.HaveOccurred())
			o.Expect(secretOutput).Should(o.BeEmpty(), "manual dockercfg secret should not have SA annotation")

			g.By(fmt.Sprintf("%d) Verify pulling from public registry still works after disabling internal registry", currentStep+5))
			err = oc.AsAdmin().WithoutNamespace().Run("new-app").Args("registry.access.redhat.com/ubi8/httpd-24", "-n", namespace).Execute()
			o.Expect(err).NotTo(o.HaveOccurred())

			podName := getPodsList(oc.AsAdmin(), namespace)
			o.Expect(podName).NotTo(o.BeEmpty(), "pod should be created from public registry")
			compat_otp.AssertPodToBeReady(oc, podName[0], namespace)
			e2e.Logf("Successfully pulled and ran image from public registry with internal registry disabled")
		})
})
