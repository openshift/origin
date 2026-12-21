package oauth

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"io/ioutil"
	"os"
	"os/exec"
	"path"
	"strings"
	"time"

	g "github.com/onsi/ginkgo/v2"
	o "github.com/onsi/gomega"
	ote "github.com/openshift-eng/openshift-tests-extension/pkg/ginkgo"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apiserver/pkg/authentication/user"
	restclient "k8s.io/client-go/rest"
	e2e "k8s.io/kubernetes/test/e2e/framework"
	e2eskipper "k8s.io/kubernetes/test/e2e/framework/skipper"

	configv1 "github.com/openshift/api/config/v1"
	userv1client "github.com/openshift/client-go/user/clientset/versioned"
	"github.com/openshift/library-go/pkg/crypto"
	"github.com/openshift/origin/test/extended/apiserverauth"
	exutil "github.com/openshift/origin/test/extended/util"
)

const (
	invalidToken      = "invalid"
	noToken           = ""
	certUser          = "system:admin"
	tokenUser         = "foouser"
	unauthorizedError = "Unauthorized"
	anonymousError    = `users.user.openshift.io "~" is forbidden: User "system:anonymous" cannot get resource "users" in API group "user.openshift.io" at the cluster scope`
)

var _ = g.Describe("[sig-auth][Feature:OAuthServer] OAuth server", g.Label("Feature:OAuthServer", "sig-auth"), func() {
	defer g.GinkgoRecover()
	oc := exutil.NewCLI("oauth")

	g.It("has the correct token and certificate fallback semantics [apigroup:user.openshift.io]", g.Label("apigroup:user.openshift.io"), func() {
		controlPlaneTopology, err := exutil.GetControlPlaneTopology(oc)
		o.Expect(err).NotTo(o.HaveOccurred())

		if *controlPlaneTopology == configv1.ExternalTopologyMode {
			e2eskipper.Skipf("External clusters do not contain a kube-control-plane-signer secret inside the cluster. The secret lives outside the cluster with the rest of the control plane.")
		}

		var (
			// We have to generate this dynamically in order to have an invalid cert signed by a signer with the same name as the valid CA
			invalidCert = restclient.TLSClientConfig{}
			noCert      = restclient.TLSClientConfig{}
		)

		// make a client cert signed by a fake CA with the same name as the real CA.
		// this is needed to get the go client to actually send the cert to the server,
		// since the server advertises the signer name it requires
		fakecadir, err := ioutil.TempDir("", "fakeca")
		o.Expect(err).NotTo(o.HaveOccurred())
		defer os.RemoveAll(fakecadir)

		// openssl s_client shows the kube-control-plane-signer CA name sent as one of the acceptable client CAs, so use that.
		realCASecret, err := oc.AsAdmin().KubeClient().CoreV1().Secrets("openshift-kube-apiserver-operator").Get(context.Background(), "kube-control-plane-signer", metav1.GetOptions{})
		o.Expect(err).NotTo(o.HaveOccurred())
		realCAPEM, ok := realCASecret.Data["tls.crt"]
		o.Expect(ok).To(o.BeTrue())

		realCA, err := crypto.CertsFromPEM(realCAPEM)
		o.Expect(err).NotTo(o.HaveOccurred())
		o.Expect(len(realCA)).To(o.Equal(1))

		fakeCA, err := crypto.MakeSelfSignedCA(
			path.Join(fakecadir, "fakeca.crt"),
			path.Join(fakecadir, "fakeca.key"),
			path.Join(fakecadir, "fakeca.serial"),
			realCA[0].Subject.String(),
			100*24*time.Hour,
		)
		o.Expect(err).NotTo(o.HaveOccurred())

		clientCertConfig, err := fakeCA.MakeClientCertificate(
			path.Join(fakecadir, "fakeclient.crt"),
			path.Join(fakecadir, "fakeclient.key"),
			&user.DefaultInfo{Name: "fakeuser"},
			365*2*24*time.Hour, /* 2 years */
		)
		o.Expect(err).NotTo(o.HaveOccurred())

		invalidCert.CertData, invalidCert.KeyData, err = clientCertConfig.GetPEMBytes()
		o.Expect(err).NotTo(o.HaveOccurred())

		fooUserConfig := oc.GetClientConfigForUser(tokenUser)
		o.Expect(fooUserConfig).NotTo(o.BeNil())
		validToken := fooUserConfig.BearerToken
		o.Expect(validToken).ToNot(o.BeEmpty())

		adminConfig := oc.AdminConfig()
		validCert := adminConfig.TLSClientConfig

		// Cache certs in a map
		certs := map[string]restclient.TLSClientConfig{
			"validCert":   validCert,
			"invalidCert": invalidCert,
			"noCert":      noCert,
		}

		for name, test := range map[string]struct {
			token         string
			certKey       string // use "validCert", "invalidCert", or "noCert"
			expectedUser  string
			errorExpected bool
			errorString   string
		}{
			"valid token, valid cert": {
				token:        validToken,
				certKey:      "validCert",
				expectedUser: certUser, // If cert is valid, it takes precedence over token (because client certs are stronger auth).
			},

			"valid token, invalid cert": {
				token:        validToken,
				certKey:      "invalidCert",
				expectedUser: tokenUser,
			},

			"valid token, no cert": {
				token:        validToken,
				certKey:      "noCert",
				expectedUser: tokenUser,
			},

			"invalid token, valid cert": {
				token:        invalidToken,
				certKey:      "validCert",
				expectedUser: certUser,
			},

			"invalid token, invalid cert": {
				token:         invalidToken,
				certKey:       "invalidCert",
				errorExpected: true,
				errorString:   unauthorizedError,
			},

			"invalid token, no cert": {
				token:         invalidToken,
				certKey:       "noCert",
				errorExpected: true,
				errorString:   unauthorizedError,
			},

			"no token, valid cert": {
				token:        noToken,
				certKey:      "validCert",
				expectedUser: certUser,
			},

			"no token, invalid cert": {
				token:         noToken,
				certKey:       "invalidCert",
				errorExpected: true,
				errorString:   unauthorizedError,
			},

			"no token, no cert": {
				token:         noToken,
				certKey:       "noCert",
				errorExpected: true,
				errorString:   anonymousError,
			},
		} {
			g.By(name)

			// Skip if test requires validCert but kubeconfig doesn't have one
			if test.certKey == "validCert" && len(validCert.CertData) == 0 && validCert.CertFile == "" {
				e2e.Logf("Skipping test '%s': no available client certificate in kubeconfig", name)
				continue
			}

			adminConfig := restclient.AnonymousClientConfig(oc.AdminConfig())
			adminConfig.TLSClientConfig = certs[test.certKey]
			adminConfig.BearerToken = test.token
			adminConfig.CAData = oc.AdminConfig().CAData

			tokenPrefix := test.token
			if strings.HasPrefix(test.token, "sha256~") && len(test.token) > len("sha256~")+6 {
				tokenPrefix = test.token[:len("sha256~")+6] + "..."
			}
			e2e.Logf("Test case '%s': token='%s', using cert='%s'\n", name, tokenPrefix, test.certKey)
			if len(adminConfig.TLSClientConfig.CertData) > 0 {
				certs, err := crypto.CertsFromPEM(adminConfig.TLSClientConfig.CertData)
				if err != nil {
					e2e.Logf("Failed to parse cert: %v\n", err)
				} else {
					for i, cert := range certs {
						fingerprint := sha256.Sum256(cert.Raw)
						e2e.Logf("Cert[%d]: Subject=%s, Issuer=%s, SHA256=%x%s\n",
							i, cert.Subject.String(), cert.Issuer.String(), fingerprint[:3], "xxxxxx")
					}
				}
			} else {
				e2e.Logf("no available client certificate in kubeconfig\n")
			}

			userClient := userv1client.NewForConfigOrDie(adminConfig)
			user, err := userClient.UserV1().Users().Get(context.Background(), "~", metav1.GetOptions{})

			if test.errorExpected {
				o.Expect(err).ToNot(o.BeNil())
				o.Expect(err.Error()).To(o.Equal(test.errorString))
			} else {
				o.Expect(err).To(o.BeNil())
				o.Expect(user).ToNot(o.BeNil())
				o.Expect(user.Name).To(o.Equal(test.expectedUser))
			}
		}
	})

	g.It("[OTP][OCP-70396] should support multiple users with different client certificates accessing API Server [APIServer_Disruptive][Serial][Disruptive][apigroup:user.openshift.io][apigroup:config.openshift.io]", g.Label("Disruptive", "Serial", "apigroup:config.openshift.io", "apigroup:user.openshift.io"), g.Serial, ote.Informing(), func() {
		controlPlaneTopology, err := exutil.GetControlPlaneTopology(oc)
		o.Expect(err).NotTo(o.HaveOccurred())
		if *controlPlaneTopology == configv1.ExternalTopologyMode {
			g.Skip("External clusters use external CA infrastructure")
		}

		dirname := "/tmp/-OCP-70396-ca/"
		defer os.RemoveAll(dirname)
		err = os.MkdirAll(dirname, 0755)
		o.Expect(err).NotTo(o.HaveOccurred())

		g.By("1) Create custom self-signed CAs for two test users")
		tw_ca_key := dirname + "tw-ca.key"
		tw_ca_crt := dirname + "tw-ca.crt"
		_, err = exec.Command("bash", "-c", "openssl genrsa -out "+tw_ca_key+" 4096").Output()
		o.Expect(err).NotTo(o.HaveOccurred())
		_, err = exec.Command("bash", "-c", "openssl req -x509 -new -nodes -key "+tw_ca_key+" -sha256 -days 3650 -out "+tw_ca_crt+" -subj \"/OU=openshift/CN=customer-signer-custom\"").Output()
		o.Expect(err).NotTo(o.HaveOccurred())

		qe_ca_key := dirname + "qe-ca.key"
		qe_ca_crt := dirname + "qe-ca.crt"
		_, err = exec.Command("bash", "-c", "openssl genrsa -out "+qe_ca_key+" 4096").Output()
		o.Expect(err).NotTo(o.HaveOccurred())
		_, err = exec.Command("bash", "-c", "openssl req -x509 -new -nodes -key "+qe_ca_key+" -sha256 -days 3650 -out "+qe_ca_crt+" -subj \"/OU=openshift/CN=customer-signer-custom-2\"").Output()
		o.Expect(err).NotTo(o.HaveOccurred())

		g.By("2) Create client certificates for test users")
		tw_key := dirname + "tw.key"
		tw_csr := dirname + "tw.csr"
		tw_crt := dirname + "tw.crt"
		_, err = exec.Command("bash", "-c", "openssl req -nodes -newkey rsa:4096 -keyout "+tw_key+" -subj \"/O=system:admin/CN=ocptw\" -out "+tw_csr).Output()
		o.Expect(err).NotTo(o.HaveOccurred())
		_, err = exec.Command("bash", "-c", "openssl x509 -req -in "+tw_csr+" -CA "+tw_ca_crt+" -CAkey "+tw_ca_key+" -CAcreateserial -out "+tw_crt+" -days 3650 -sha256 -extfile <(printf \"extendedKeyUsage = clientAuth\")").Output()
		o.Expect(err).NotTo(o.HaveOccurred())

		qe_key := dirname + "qe.key"
		qe_csr := dirname + "qe.csr"
		qe_crt := dirname + "qe.crt"
		_, err = exec.Command("bash", "-c", "openssl req -nodes -newkey rsa:4096 -keyout "+qe_key+" -subj \"/O=system:admin/CN=ocpqe\" -out "+qe_csr).Output()
		o.Expect(err).NotTo(o.HaveOccurred())
		_, err = exec.Command("bash", "-c", "openssl x509 -req -in "+qe_csr+" -CA "+qe_ca_crt+" -CAkey "+qe_ca_key+" -CAcreateserial -out "+qe_crt+" -days 3650 -sha256 -extfile <(printf \"extendedKeyUsage = clientAuth\")").Output()
		o.Expect(err).NotTo(o.HaveOccurred())

		g.By("3) Create clientCA ConfigMap with both custom CAs")
		customerCAs := dirname + "customer-cas.crt"
		_, err = exec.Command("bash", "-c", "cat "+tw_ca_crt+" "+qe_ca_crt+" > "+customerCAs).Output()
		o.Expect(err).NotTo(o.HaveOccurred())

		defer oc.AsAdmin().WithoutNamespace().Run("delete").Args("configmap", "customer-cas-custom-70396", "-n", "openshift-config", "--ignore-not-found").Execute()
		err = oc.AsAdmin().WithoutNamespace().Run("create").Args("configmap", "customer-cas-custom-70396", "-n", "openshift-config", "--from-file=ca-bundle.crt="+customerCAs).Execute()
		o.Expect(err).NotTo(o.HaveOccurred())

		g.By("4) Patch apiserver to use custom clientCA")
		patch := `[{"op": "add", "path": "/spec/clientCA", "value":{"name":"customer-cas-custom-70396"}}]`
		patchToRecover := `[{"op": "replace", "path": "/spec/clientCA", "value":null}]`

		defer func() {
			err := oc.AsAdmin().WithoutNamespace().Run("patch").Args("apiserver/cluster", "--type=json", "-p", patchToRecover).Execute()
			if err != nil {
				e2e.Logf("Warning: failed to restore apiserver clientCA: %v", err)
				return
			}
			e2e.Logf("Waiting for kube-apiserver to rollout after restoring clientCA")
			err = apiserverauth.WaitCoBecomes(oc, "kube-apiserver", 1500, map[string]string{"Available": "True", "Progressing": "False", "Degraded": "False"})
			if err != nil {
				e2e.Logf("Warning: kube-apiserver rollout after cleanup did not complete: %v", err)
			}
		}()
		err = oc.AsAdmin().WithoutNamespace().Run("patch").Args("apiserver/cluster", "--type=json", "-p", patch).Execute()
		o.Expect(err).NotTo(o.HaveOccurred())

		g.By("4.1) Wait for kube-apiserver rollout to complete")
		err = apiserverauth.WaitCoBecomes(oc, "kube-apiserver", 1500, map[string]string{"Available": "True", "Progressing": "False", "Degraded": "False"})
		o.Expect(err).NotTo(o.HaveOccurred())

		g.By("5) Add cluster-admin role to system:admin group")
		defer oc.AsAdmin().WithoutNamespace().Run("adm").Args("policy", "remove-cluster-role-from-group", "cluster-admin", "system:admin", "--ignore-not-found").Execute()
		err = oc.AsAdmin().WithoutNamespace().Run("adm").Args("policy", "add-cluster-role-to-group", "cluster-admin", "system:admin").Execute()
		o.Expect(err).NotTo(o.HaveOccurred())

		g.By("6) Verify users can authenticate with custom client certificates")
		clusterName, err := oc.AsAdmin().WithoutNamespace().Run("config").Args("view", "-o", `jsonpath={.clusters[0].name}`).Output()
		o.Expect(err).NotTo(o.HaveOccurred())
		serverName, err := oc.AsAdmin().WithoutNamespace().Run("config").Args("view", "-o", `jsonpath={.clusters[0].cluster.server}`).Output()
		o.Expect(err).NotTo(o.HaveOccurred())
		caData, err := oc.AsAdmin().WithoutNamespace().Run("config").Args("view", "--raw", "-o", `jsonpath={.clusters[0].cluster.certificate-authority-data}`).Output()
		o.Expect(err).NotTo(o.HaveOccurred())
		clusterCA := dirname + "cluster-ca.crt"
		caBytes, err := base64.StdEncoding.DecodeString(strings.TrimSpace(caData))
		o.Expect(err).NotTo(o.HaveOccurred())
		err = os.WriteFile(clusterCA, caBytes, 0644)
		o.Expect(err).NotTo(o.HaveOccurred())

		newClientKubeconfig := func(name, cert, key string) string {
			kubeconfig := dirname + "kubeconfig." + name
			err := oc.AsAdmin().WithoutNamespace().Run("config").Args("set-credentials", name, "--client-certificate="+cert, "--client-key="+key, "--embed-certs", "--kubeconfig="+kubeconfig).Execute()
			o.Expect(err).NotTo(o.HaveOccurred())
			err = oc.AsAdmin().WithoutNamespace().Run("config").Args("set-cluster", clusterName, "--server="+serverName, "--certificate-authority="+clusterCA, "--kubeconfig="+kubeconfig, "--embed-certs").Execute()
			o.Expect(err).NotTo(o.HaveOccurred())
			err = oc.AsAdmin().WithoutNamespace().Run("config").Args("set-context", name, "--cluster="+clusterName, "--namespace=default", "--user="+name, "--kubeconfig="+kubeconfig).Execute()
			o.Expect(err).NotTo(o.HaveOccurred())
			err = oc.AsAdmin().WithoutNamespace().Run("config").Args("use-context", name, "--kubeconfig="+kubeconfig).Execute()
			o.Expect(err).NotTo(o.HaveOccurred())
			return kubeconfig
		}

		for _, certUser := range []struct{ name, cert, key string }{
			{"ocptw", tw_crt, tw_key},
			{"ocpqe", qe_crt, qe_key},
		} {
			kubeconfig := newClientKubeconfig(certUser.name, certUser.cert, certUser.key)
			whoami, err := oc.AsAdmin().WithoutNamespace().Run("whoami").Args("--kubeconfig", kubeconfig).Output()
			o.Expect(err).NotTo(o.HaveOccurred(), "user %s must authenticate with its client certificate", certUser.name)
			o.Expect(strings.TrimSpace(whoami)).To(o.Equal(certUser.name), "unexpected identity for client certificate %s", certUser.cert)

			// the certificates carry O=system:admin, granted cluster-admin in step 5
			err = oc.AsAdmin().WithoutNamespace().Run("get").Args("--kubeconfig", kubeconfig, "clusteroperators").Execute()
			o.Expect(err).NotTo(o.HaveOccurred(), "user %s must be authorized through the system:admin group", certUser.name)
		}

		g.By("7) Verify a certificate from a CA outside the clientCA bundle is rejected")
		bad_ca_key := dirname + "bad-ca.key"
		bad_ca_crt := dirname + "bad-ca.crt"
		bad_key := dirname + "bad.key"
		bad_csr := dirname + "bad.csr"
		bad_crt := dirname + "bad.crt"
		for _, cmd := range []string{
			"openssl genrsa -out " + bad_ca_key + " 4096",
			`openssl req -x509 -new -nodes -key ` + bad_ca_key + ` -sha256 -days 3650 -out ` + bad_ca_crt + ` -subj "/OU=openshift/CN=customer-signer-unknown"`,
			"openssl req -nodes -newkey rsa:4096 -keyout " + bad_key + ` -subj "/O=system:admin/CN=ocpbad" -out ` + bad_csr,
			`openssl x509 -req -in ` + bad_csr + ` -CA ` + bad_ca_crt + ` -CAkey ` + bad_ca_key + ` -CAcreateserial -out ` + bad_crt + ` -days 3650 -sha256 -extfile <(printf "extendedKeyUsage = clientAuth")`,
		} {
			_, err = exec.Command("bash", "-c", cmd).Output()
			o.Expect(err).NotTo(o.HaveOccurred())
		}
		badKubeconfig := newClientKubeconfig("ocpbad", bad_crt, bad_key)
		_, err = oc.AsAdmin().WithoutNamespace().Run("whoami").Args("--kubeconfig", badKubeconfig).Output()
		o.Expect(err).To(o.HaveOccurred(), "a client certificate signed by a CA outside the clientCA bundle must be rejected")
	})
})
