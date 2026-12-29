package router

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"slices"
	"strings"
	"time"

	g "github.com/onsi/ginkgo/v2"
	o "github.com/onsi/gomega"

	"github.com/openshift/api/features"
	operatorv1 "github.com/openshift/api/operator/v1"

	exutil "github.com/openshift/origin/test/extended/util"

	"k8s.io/apiextensions-apiserver/pkg/apihelpers"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/wait"
	e2e "k8s.io/kubernetes/test/e2e/framework"
	"k8s.io/kubernetes/test/e2e/upgrades"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"
)

const gatewayAPIUnmanagedUpgradeEnv = "TEST_GATEWAY_API_UNMANAGED_UPGRADE"

// expectedGatewayAPICRDs are the standard channel CRDs that the ingress operator
// installs in Managed mode on every release that supports GatewayAPIManagementMode.
var expectedGatewayAPICRDs = []string{
	gatewayClassCRDName,
	gatewayCRDName,
	grpcRouteCRDName,
	httpRouteCRDName,
	referenceGrantCRDName,
}

// ingressOperatorGatewayAPICRDs are the Gateway API CRDs that the ingress operator manages
// (managedCRDs in cluster-ingress-operator). Any other CRD in the group belongs to
// someone else, and the ingress operator refuses to take over while one exists.
var ingressOperatorGatewayAPICRDs = []string{
	gatewayClassCRDName,
	gatewayCRDName,
	grpcRouteCRDName,
	httpRouteCRDName,
	referenceGrantCRDName,
	"backendtlspolicies.gateway.networking.k8s.io",
	"listenersets.gateway.networking.k8s.io",
	"tcproutes.gateway.networking.k8s.io",
	"tlsroutes.gateway.networking.k8s.io",
	"udproutes.gateway.networking.k8s.io",
}

var _ upgrades.Test = &GatewayAPIUnmanagedUpgradeTest{}
var _ upgrades.Skippable = &GatewayAPIUnmanagedUpgradeTest{}

// GatewayAPIUnmanagedUpgradeTest verifies that Gateway API Unmanaged management mode,
// and the Gateway API CRDs that the mode leaves to the cluster administrator, are
// preserved across an upgrade.
//
// The management mode is a single cluster-wide setting, and in Unmanaged mode the
// ingress operator stops the OpenShift Gateway API implementation that
// GatewayAPIUpgradeTest uses during the same upgrade. The two tests therefore cannot run
// together: a job opts into this one by setting TEST_GATEWAY_API_UNMANAGED_UPGRADE to
// exactly "true", which also skips GatewayAPIUpgradeTest.
type GatewayAPIUnmanagedUpgradeTest struct {
	oc *exutil.CLI
	// originalMode is spec.gatewayAPI.managementMode before Setup changed it. An empty
	// value means the field was unset.
	originalMode operatorv1.GatewayAPIManagementMode
	// modeChangeAttempted is set before Setup writes the mode, so that Teardown also
	// restores it when the outcome of the write is unknown.
	modeChangeAttempted bool
	crdSnapshots        map[string]*apiextensionsv1.CustomResourceDefinition
}

func (t *GatewayAPIUnmanagedUpgradeTest) Name() string {
	return "gateway-api-unmanaged-upgrade"
}

func (t *GatewayAPIUnmanagedUpgradeTest) DisplayName() string {
	return "[sig-network-edge][Feature:Router][apigroup:operator.openshift.io][apigroup:gateway.networking.k8s.io] Verify Gateway API Unmanaged management mode during upgrade"
}

// Skip skips the test unless the job opted in. Once opted in it never skips, so a
// cluster that cannot run it fails in Setup instead.
func (t *GatewayAPIUnmanagedUpgradeTest) Skip(_ upgrades.UpgradeContext) bool {
	if !gatewayAPIUnmanagedUpgradeSelected() {
		g.By(fmt.Sprintf("skipping test: %s=%q, only \"true\" opts in", gatewayAPIUnmanagedUpgradeEnv, os.Getenv(gatewayAPIUnmanagedUpgradeEnv)))
		return true
	}
	return false
}

func gatewayAPIUnmanagedUpgradeSelected() bool {
	return os.Getenv(gatewayAPIUnmanagedUpgradeEnv) == "true"
}

// Setup fails if anything else uses Gateway API, then switches Gateway API to Unmanaged
// mode, checks that the Gateway API CRD admission policy is absent, and records the
// Gateway API CRDs.
func (t *GatewayAPIUnmanagedUpgradeTest) Setup(ctx context.Context, f *e2e.Framework) {
	g.By("Setting up Gateway API unmanaged upgrade test")
	t.oc = exutil.NewCLIWithFramework(f).AsAdmin()

	g.By("Checking that the GatewayAPIManagementMode feature is available before upgrade")
	enabled, err := exutil.IsFeatureGateEnabled(ctx, t.oc.AdminConfigClient(), features.FeatureGateGatewayAPIManagementMode)
	o.Expect(err).NotTo(o.HaveOccurred(), "Failed to read the cluster FeatureGate")
	o.Expect(enabled).To(o.BeTrue(), "%s=true requires the %s feature gate on the cluster being upgraded", gatewayAPIUnmanagedUpgradeEnv, features.FeatureGateGatewayAPIManagementMode)

	g.By("Checking that nothing else uses Gateway API before changing the management mode")
	problems, err := gatewayAPIUsageProblems(ctx, t.oc)
	o.Expect(err).NotTo(o.HaveOccurred(), "%s=true requires a readable Gateway API inventory", gatewayAPIUnmanagedUpgradeEnv)
	o.Expect(problems).To(o.BeEmpty(), "%s=true requires a cluster without Gateway API objects or unmanaged Gateway API CRDs", gatewayAPIUnmanagedUpgradeEnv)

	g.By("Recording the original Gateway API management mode")
	ingress, err := getIngressCR(ctx, t.oc)
	o.Expect(err).NotTo(o.HaveOccurred(), "%s=true requires ingresses.operator.openshift.io/%s", gatewayAPIUnmanagedUpgradeEnv, ingressCRName)
	t.originalMode = ingress.Spec.GatewayAPI.ManagementMode
	e2e.Logf("Original Gateway API management mode: %s", describeManagementMode(t.originalMode))

	if t.originalMode == operatorv1.GatewayAPIManagementModeUnmanaged {
		e2e.Logf("Gateway API management mode is already Unmanaged, leaving it unchanged")
	} else {
		g.By("Setting Gateway API management mode to Unmanaged")
		t.modeChangeAttempted = true
		patch := []byte(`{"spec":{"gatewayAPI":{"managementMode":"Unmanaged"}}}`)
		_, err = t.oc.AdminOperatorClient().OperatorV1().Ingresses().Patch(ctx, ingressCRName, types.MergePatchType, patch, metav1.PatchOptions{})
		o.Expect(err).NotTo(o.HaveOccurred(), "Failed to set Gateway API management mode to Unmanaged")
	}

	g.By("Waiting for the ingress operator to report Unmanaged mode")
	err = waitForManagementModeTransition(ctx, t.oc, operatorv1.GatewayAPIManagementModeUnmanaged, platformAwareTimeout(t.oc, defaultModeTransitionTimeout))
	o.Expect(err).NotTo(o.HaveOccurred())

	g.By("Verifying the Gateway API CRD admission policy is absent before upgrade")
	err = assertVAPDeleted(ctx, t.oc, gwapiCRDVAPName)
	o.Expect(err).NotTo(o.HaveOccurred(), "VAP %s should not exist in Unmanaged mode before upgrade", gwapiCRDVAPName)

	g.By("Recording Gateway API CRDs before upgrade with every expected CRD Established")
	// The recorded list is the one that passed the check, so a CRD cannot change between
	// the check and the baseline.
	o.Eventually(func() error {
		crds, err := listGatewayAPICRDs(ctx, t.oc)
		if err != nil {
			return err
		}
		for _, name := range expectedGatewayAPICRDs {
			if crd, ok := crds[name]; !ok || !apihelpers.IsCRDConditionTrue(crd, apiextensionsv1.Established) {
				return fmt.Errorf("CRD %s is missing or not Established", name)
			}
		}
		t.crdSnapshots = crds
		return nil
	}).WithTimeout(time.Minute).WithPolling(5 * time.Second).Should(o.Succeed())
}

// Test waits for the upgrade and then checks, without writing anything, that Unmanaged
// mode was preserved, that the Gateway API CRD admission policy is absent, and that the
// Gateway API CRDs were preserved.
func (t *GatewayAPIUnmanagedUpgradeTest) Test(ctx context.Context, _ *e2e.Framework, done <-chan struct{}, _ upgrades.UpgradeType) {
	g.By("Validating Gateway API Unmanaged mode is preserved after upgrade")

	// Block until upgrade completes
	g.By("Waiting for upgrade to complete")
	<-done

	g.By("Verifying the ingress operator still reports Unmanaged mode")
	err := waitForManagementModeTransition(ctx, t.oc, operatorv1.GatewayAPIManagementModeUnmanaged, platformAwareTimeout(t.oc, 2*time.Minute))
	o.Expect(err).NotTo(o.HaveOccurred())

	g.By("Verifying the Gateway API CRD admission policy is absent after upgrade")
	err = assertVAPDeleted(ctx, t.oc, gwapiCRDVAPName)
	o.Expect(err).NotTo(o.HaveOccurred(), "VAP %s should not exist in Unmanaged mode after upgrade", gwapiCRDVAPName)

	g.By("Verifying Gateway API CRDs were preserved")
	after, err := listGatewayAPICRDs(ctx, t.oc)
	o.Expect(err).NotTo(o.HaveOccurred())
	o.Expect(compareGatewayAPICRDs(t.crdSnapshots, after)).To(o.BeEmpty(), "Gateway API CRDs changed during the upgrade")
}

// Teardown returns Gateway API to Managed mode if Setup changed it, and fails if the
// ingress operator does not take over the Gateway API CRDs again.
//
// Unmanaged mode does not update the CRDs, so after a minor upgrade they are older than
// the ingress operator expects and switching back to Managed would end in TakeoverBlocked.
// When Setup recorded the CRDs, Teardown deletes them while still Unmanaged (no admission
// policy) and lets the ingress operator re-create them. This test runs only in dedicated
// upgrade jobs on disposable clusters, and the deletion is skipped if Gateway API objects
// that it would remove now exist. The mode patch only applies while the mode is still
// Unmanaged and changes no other field; an unset original mode is restored as Managed,
// which the API treats the same.
func (t *GatewayAPIUnmanagedUpgradeTest) Teardown(ctx context.Context, _ *e2e.Framework) {
	if !t.modeChangeAttempted {
		return
	}

	ingress, err := getIngressCR(ctx, t.oc)
	o.Expect(err).NotTo(o.HaveOccurred())
	if current := ingress.Spec.GatewayAPI.ManagementMode; current != operatorv1.GatewayAPIManagementModeUnmanaged {
		e2e.Logf("Gateway API management mode is %s, leaving it unchanged", describeManagementMode(current))
		return
	}

	var errs []error
	if t.crdSnapshots != nil {
		g.By("Deleting the Gateway API CRDs so the ingress operator re-creates them")
		if err := t.deleteRecordedGatewayAPICRDs(ctx); err != nil {
			errs = append(errs, fmt.Errorf("failed to reset the Gateway API CRDs: %w", err))
		}
	}

	g.By("Restoring the original Gateway API management mode")
	mode := t.originalMode
	if mode == "" {
		mode = operatorv1.GatewayAPIManagementModeManaged
	}
	patch := fmt.Sprintf(`[{"op":"test","path":"/spec/gatewayAPI/managementMode","value":%q},{"op":"replace","path":"/spec/gatewayAPI/managementMode","value":%q}]`,
		operatorv1.GatewayAPIManagementModeUnmanaged, mode)
	if _, err := t.oc.AdminOperatorClient().OperatorV1().Ingresses().Patch(ctx, ingressCRName, types.JSONPatchType, []byte(patch), metav1.PatchOptions{}); err != nil {
		errs = append(errs, fmt.Errorf("failed to restore Gateway API management mode to %s: %w", mode, err))
	} else {
		g.By("Waiting for the ingress operator to manage the Gateway API CRDs again")
		if err := waitForManagementModeTransition(ctx, t.oc, mode, platformAwareTimeout(t.oc, defaultModeTransitionTimeout)); err != nil {
			errs = append(errs, fmt.Errorf("Gateway API did not return to %s mode: %w", mode, err))
		}
	}
	o.Expect(errors.Join(errs...)).NotTo(o.HaveOccurred())
}

// deleteRecordedGatewayAPICRDs deletes the ingress operator's Gateway API CRDs that Setup
// recorded and waits until they are gone. It deletes nothing if the guard finds other
// Gateway API use or cannot read the inventory, and the UID precondition makes it fail
// rather than delete a CRD that was replaced since Setup.
func (t *GatewayAPIUnmanagedUpgradeTest) deleteRecordedGatewayAPICRDs(ctx context.Context) error {
	problems, err := gatewayAPIUsageProblems(ctx, t.oc)
	if err != nil {
		return err
	}
	if len(problems) > 0 {
		return fmt.Errorf("not deleting them because something else uses Gateway API: %s", strings.Join(problems, "; "))
	}

	crdClient := t.oc.AdminApiextensionsClient().ApiextensionsV1().CustomResourceDefinitions()
	var errs []error
	var deleted []string
	for _, name := range slices.Sorted(maps.Keys(t.crdSnapshots)) {
		if !slices.Contains(ingressOperatorGatewayAPICRDs, name) {
			continue
		}
		uid := t.crdSnapshots[name].UID
		err := crdClient.Delete(ctx, name, metav1.DeleteOptions{Preconditions: &metav1.Preconditions{UID: &uid}})
		switch {
		case apierrors.IsNotFound(err):
			// Already gone.
		case err != nil:
			errs = append(errs, fmt.Errorf("failed to delete CRD %s: %w", name, err))
		default:
			deleted = append(deleted, name)
		}
	}

	// The ingress operator re-creates the CRDs only after they are gone.
	var lastErr error
	err = wait.PollUntilContextTimeout(ctx, 5*time.Second, platformAwareTimeout(t.oc, 2*time.Minute), true, func(ctx context.Context) (bool, error) {
		for _, name := range deleted {
			_, err := crdClient.Get(ctx, name, metav1.GetOptions{})
			if apierrors.IsNotFound(err) {
				continue
			}
			if err != nil {
				lastErr = fmt.Errorf("failed to get CRD %s: %v", name, err)
			} else {
				lastErr = fmt.Errorf("CRD %s still exists", name)
			}
			return false, nil
		}
		return true, nil
	})
	if err != nil {
		if lastErr != nil {
			err = fmt.Errorf("%w: %v", err, lastErr)
		}
		errs = append(errs, err)
	}
	return errors.Join(errs...)
}

func describeManagementMode(mode operatorv1.GatewayAPIManagementMode) string {
	if mode == "" {
		return "unset"
	}
	return string(mode)
}

// listGatewayAPICRDs returns the CRDs in the Gateway API group from a single LIST,
// keyed by name.
func listGatewayAPICRDs(ctx context.Context, oc *exutil.CLI) (map[string]*apiextensionsv1.CustomResourceDefinition, error) {
	list, err := oc.AdminApiextensionsClient().ApiextensionsV1().CustomResourceDefinitions().List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, err
	}
	crds := map[string]*apiextensionsv1.CustomResourceDefinition{}
	for i := range list.Items {
		if list.Items[i].Spec.Group == gatewayv1.GroupName {
			crds[list.Items[i].Name] = &list.Items[i]
		}
	}
	return crds, nil
}

// gatewayAPIUsageProblems reports Gateway API objects of any kind, in any namespace, other
// than the GatewayClass that the ingress operator creates itself, and Gateway API CRDs
// that the ingress operator does not manage. Unmanaged mode stops the OpenShift Gateway API implementation and
// Teardown deletes the CRDs, so the test must not run where anything else uses Gateway
// API. A CRD whose objects cannot be listed returns an error rather than being treated
// as empty.
func gatewayAPIUsageProblems(ctx context.Context, oc *exutil.CLI) ([]string, error) {
	crds, err := listGatewayAPICRDs(ctx, oc)
	if err != nil {
		return nil, fmt.Errorf("failed to list Gateway API CRDs: %w", err)
	}

	var problems []string
	for _, name := range slices.Sorted(maps.Keys(crds)) {
		crd := crds[name]
		if !slices.Contains(ingressOperatorGatewayAPICRDs, name) {
			problems = append(problems, fmt.Sprintf("CRD %s is not managed by the ingress operator", name))
		}

		version := servedCRDVersion(crd)
		if version == "" {
			return nil, fmt.Errorf("CRD %s serves no version, so its objects cannot be listed", name)
		}
		gvr := schema.GroupVersionResource{Group: crd.Spec.Group, Version: version, Resource: crd.Spec.Names.Plural}
		objects, err := oc.AdminDynamicClient().Resource(gvr).List(ctx, metav1.ListOptions{})
		if err != nil {
			return nil, fmt.Errorf("failed to list %s objects (%s): %w", crd.Spec.Names.Kind, gvr, err)
		}
		for _, object := range objects.Items {
			if crd.Spec.Names.Kind == "GatewayClass" && isIngressOperatorGatewayClass(object) {
				continue
			}
			id := object.GetName()
			if namespace := object.GetNamespace(); namespace != "" {
				id = namespace + "/" + id
			}
			problems = append(problems, fmt.Sprintf("%s %s exists", crd.Spec.Names.Kind, id))
		}
	}
	return problems, nil
}

// isIngressOperatorGatewayClass reports whether gatewayClass is the ClusterIP profile that
// the ingress operator creates itself; the operator creates no default GatewayClass. Any
// other GatewayClass, including an admin-created openshift-default, can carry the
// operator's finalizer, which is not processed while Unmanaged, so deleting the CRDs
// would hang.
func isIngressOperatorGatewayClass(gatewayClass unstructured.Unstructured) bool {
	controllerName, _, err := unstructured.NestedString(gatewayClass.Object, "spec", "controllerName")
	return err == nil &&
		gatewayClass.GetName() == "openshift-clusterip" &&
		gatewayClass.GetLabels()["ingress.operator.openshift.io/managed-gatewayclass-profile"] == "true" &&
		controllerName == "openshift.io/gateway-controller/v1"
}

// servedCRDVersion returns the storage version of crd if it is served, otherwise any
// served version, or "" if crd serves none.
func servedCRDVersion(crd *apiextensionsv1.CustomResourceDefinition) string {
	served := ""
	for _, version := range crd.Spec.Versions {
		if version.Served && version.Storage {
			return version.Name
		}
		if version.Served && served == "" {
			served = version.Name
		}
	}
	return served
}

// compareGatewayAPICRDs returns how the CRDs recorded before the upgrade changed. The UID
// catches a CRD that was deleted and recreated, and the generation, which the API server
// increments on every spec change, catches a spec edit. The bundle-version annotation,
// which the ingress operator sets on every CRD it writes, catches an operator rewrite
// that leaves the spec unchanged.
func compareGatewayAPICRDs(before, after map[string]*apiextensionsv1.CustomResourceDefinition) []string {
	var failures []string
	for _, name := range slices.Sorted(maps.Keys(before)) {
		old, current := before[name], after[name]
		switch {
		case current == nil:
			failures = append(failures, fmt.Sprintf("CRD %s was deleted", name))
		case current.UID != old.UID:
			failures = append(failures, fmt.Sprintf("CRD %s was deleted and recreated", name))
		case current.Generation != old.Generation:
			failures = append(failures, fmt.Sprintf("CRD %s spec was changed (generation %d, now %d)", name, old.Generation, current.Generation))
		case current.Annotations[bundleVersionAnnotation] != old.Annotations[bundleVersionAnnotation]:
			failures = append(failures, fmt.Sprintf("CRD %s annotation %s changed from %q to %q",
				name, bundleVersionAnnotation, old.Annotations[bundleVersionAnnotation], current.Annotations[bundleVersionAnnotation]))
		case apihelpers.IsCRDConditionTrue(old, apiextensionsv1.Established) && !apihelpers.IsCRDConditionTrue(current, apiextensionsv1.Established):
			failures = append(failures, fmt.Sprintf("CRD %s is no longer Established", name))
		}
	}
	return failures
}
