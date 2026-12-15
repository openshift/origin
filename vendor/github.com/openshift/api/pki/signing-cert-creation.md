# Signing certificate and CA bundle creation

The API lives in `pki/v1` and uses `apiVersion: pki.openshift.io/v1`.
All PKI resources are cluster-scoped, so references between them use cluster-wide
names. Secret and ConfigMap references must specify both `name` and `namespace`.

Regenerate the PKI helpers and shared OpenAPI schemas with
`nice -n 10 ionice -c 3 make -C pki/v1 update` from the repository root.
Run package tests with `nice -n 10 ionice -c 3 make -C pki/v1 test`.

pki.openshift.io luis, bryce, ben <- winner
shift all types to cluster scope and then reference namespace


In kube-apiserver-operator:
1. Start a new binary called openshift-payload-certificate-inspection-operator.
2. This binary should use client-go kube clients and openshift clients
3. Make a best practices doc that explains
   1. Where possible, use Apply and ApplyStatus, not create and update.
   2. This binary should have unit tests that are similar to the cluster-authentication-operator as shown in this job run:
      https://prow.ci.openshift.org/view/gs/test-platform-results-public/pr-logs/pull/openshift_cluster-authentication-operator/1064/pull-ci-openshift-cluster-authentication-operator-master-test-operator-integration/2127396140084105216.
      1. You probably have to look at github.com/openshift/release, github.com/openshift/cluster-authentication-operator,
         and github.com/openshift/library-go to see how it works by having inputs for each test and expected
         mutation outputs in separate directories for each test.
   3. As controllers are written, build these test-integration tests as golang unit tests that have
      100% coverage on functional branches.

In library-go:
1. Create changes in library-go to handle PKI changes where the exact content of tls.crt, tls.key, or ca-bundle.crt aren't known,
   but we do need to be sure that
   1. it's a valid cert/key pair
   2. a way to specify which algorithm and key size is used.
   3. a particular cert is contained in a particular CA bundle in any order
   4. a particular cert/key pair is the same as another cert/key pair
   5. this may require additional metadata files

In oc:
1. Create a command that reads SigningCertDefinition and CABundleDefinitions and creates output in a directory like
   https://github.com/openshift/api/tree/master/tls/docs.  Constrain the output to only the information contained in
   the new API, but leave a list of TODOs for all the missing types of information.

In new kube-apiserver-operator binary:
1. Controllers to manage SigningCertDefinition and CABundleDefinition.
2. This single controller binary in cluster-kube-apiserver-operator will inspect certificates for all operators.
3. Prime the list based on. Create separate construction for SigningCertDefinition and CABundleDefinition.
   1. https://github.com/openshift/cluster-kube-apiserver-operator/blob/main/pkg/operator/certrotationcontroller/certrotationcontroller.go
   2. https://github.com/openshift/cluster-kube-controller-manager-operator/blob/main/pkg/operator/certrotationcontroller/certrotationcontroller.go
   3. https://github.com/openshift/cluster-etcd-operator/blob/1c0d660d1b8a92d3ea28e65abee58dd2c34a195a/pkg/tlshelpers/tlshelpers.go#L257
4. Create a SigningCertDefinitionController
   1. Trigger based on
      1. any SigningCertDefinition update
      2. single item list/watch created for each SigningCertDefinition.spec.secretRef that remembers which SigningCertDefinition
         to queue. 
   2. For each SigningCertDefinition that is dequeued
      1. inspect the secret that is referenced
      2. determine the thumbprint
      3. see if the current SigningCert instance matches
      4. if it matches
         1. return
      5. if not
         1. create the new SigningCert
         2. if it fails on already exists
            1. update the SigningCertDefinition.status.nextOrdinal to the next ordinal
         3. if it fails for another reason
            1. return error
         4. update the SigningCertDefinition.status.nextOrdinal to the next ordinal
5. Create a CABundleDefinitionController 
   1. Trigger based on
       1. any CABundleDefinitionController update
       2. single item list/watch created for each CABundleDefinitionController.spec.secretRef that remembers which CABundleDefinitionController
          to queue.
   2. For each CABundleDefinitionController that is dequeued
      1. inspect the actual configmap that is referenced
      2. For each certificate in the configmap, determine where it comes from? (weird, but probably possible?)
      3. Digest is derived from the actual list of all thumbprints
      4. if the content matches
         1. return
      5. if not
         1. create the new CABundle
         2. if it fails on already exists
             1. update the CABundleDefinition.status.nextOrdinal to the next ordinal
         3. if it fails for another reason
             1. return error
         4. update the CABundleDefinition.status.nextOrdinal to the next ordinal


Cases of CABundleConsumers or LeafCertificateConsumers that have high cardinality
1. Kubelet trusting kube-apiserver
2. kubelet trusting client CA bundle
3. kubelet serving cert
4. kubelet client cert
5. per namespace root-ca something configmap

Future problems
1. SA token legacy token revocation decision is a problem
   1. we don't know how to make this decision on behalf of the user.
2. SA token OIDC variant needs to have every pod with a SA token inject, needs to be started
   after the kube-apiserver signing key was updated to be valid.  This is why we do the ripple start of all nodes.
   1. this is necessary, but not sufficient.  User has to taken action.
6. CABundleConsumers are new and will have specific controllers for each type of CABundleConsumer we have.
    1. Create the following instances to start:
        1. kube-apiserver-total-client-ca
            1. openshift.io/kube-apiserver-hot-reload-controller
                2.
                    1. we're likely to have different types and each will have a different controller
                        1. kube-apiserver honors CABundle, some are hot reload and some are not
                        2. kube-controller-manager honors CABundles, same: some hot, some not
                        3. kubelet honors ca bundle, and has many instances
                        4. kube-root-ca has many instances
                        5. kube-public aggregated apiserver config thingy has one instance
                            1. we need to track these down to openshift-apiserver and oauth-apiserver


7. To drop trust, we have to
    1. Identify exactly which signingCert we want to target
    2. Ensure that at all leaf and multi-leaf (node-leaf?) are no longer in use
    3. End up removing from a configmap somewhere (MUTATION)

