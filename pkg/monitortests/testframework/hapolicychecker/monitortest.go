package hapolicychecker

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/openshift/origin/pkg/monitor/monitorapi"
	"github.com/openshift/origin/pkg/monitortestframework"
	"github.com/openshift/origin/pkg/monitortestlibrary/platformidentification"
	"github.com/openshift/origin/pkg/test/ginkgo/junitapi"
	exutil "github.com/openshift/origin/test/extended/util"

	corev1 "k8s.io/api/core/v1"
	policyv1 "k8s.io/api/policy/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	utilerrors "k8s.io/apimachinery/pkg/util/errors"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
)

// HA checks. Exceptions are granted per check.
const (
	livenessProbeCheck  = "liveness probe"
	readinessProbeCheck = "readiness probe"
	startupProbeCheck   = "startup probe"
	pdbCheck            = "PodDisruptionBudget"
	antiAffinityCheck   = "pod anti-affinity"
)

// haTest groups HA checks into one test per namespace. The probe checks share a
// test to keep the number of results down; since exceptions stay per check, an
// exception for one probe still does not hide violations of the others.
type haTest struct {
	name   string
	checks []string
}

var haTests = []haTest{
	{name: "should define health checks", checks: []string{livenessProbeCheck, readinessProbeCheck, startupProbeCheck}},
	{name: "should have a PodDisruptionBudget", checks: []string{pdbCheck}},
	{name: "should have pod anti-affinity", checks: []string{antiAffinityCheck}},
}

type haException struct {
	namespace string
	// checks lists the excepted HA checks; empty means every check.
	checks []string
	reason string
}

// permanentExceptions lists violations that are accepted for good. Every entry
// needs a clear justification or a link to a Jira that explains it.
var permanentExceptions = []haException{}

// excludedNamespaces match the namespace filter but are not part of the product,
// so no tests are reported for them at all.
var excludedNamespaces = sets.New[string](
	"openshift-e2e-loki", // log collection installed by CI
)

func findException(exceptions []haException, namespace, check string) *haException {
	for i, e := range exceptions {
		if e.namespace != namespace {
			continue
		}
		if len(e.checks) == 0 || slices.Contains(e.checks, check) {
			return &exceptions[i]
		}
	}
	return nil
}

// violations maps each HA check to the failure messages it produced.
type violations map[string][]string

func (v violations) merge(other violations) {
	for check, failures := range other {
		v[check] = append(v[check], failures...)
	}
}

type haPolicyChecker struct {
	kubeClient kubernetes.Interface
}

func NewAnalyzer() monitortestframework.MonitorTest {
	return &haPolicyChecker{}
}

func (w *haPolicyChecker) PrepareCollection(ctx context.Context, adminRESTConfig *rest.Config, recorder monitorapi.RecorderWriter) error {
	return nil
}

func (w *haPolicyChecker) StartCollection(ctx context.Context, adminRESTConfig *rest.Config, recorder monitorapi.RecorderWriter) error {
	kubeClient, err := kubernetes.NewForConfig(adminRESTConfig)
	if err != nil {
		return err
	}
	w.kubeClient = kubeClient

	return nil
}

func checkNonMetricsPorts(container corev1.Container) bool {
	for _, port := range container.Ports {
		if port.Name != "metrics" {
			return true
		}
	}
	return false
}

func containerLabel(namespace, workload string, container corev1.Container) string {
	return fmt.Sprintf("container %s in %s within ns/%s", container.Name, workload, namespace)
}

func checkLivenessProbe(namespace string, initOrSidecar bool, workload string, container corev1.Container) error {
	if initOrSidecar {
		return nil
	}

	if container.LivenessProbe == nil {
		return fmt.Errorf("%s should have livenessProbe", containerLabel(namespace, workload, container))
	}

	return nil
}

func checkReadinessProbe(namespace string, initOrSidecar bool, workload string, container corev1.Container) error {
	if initOrSidecar {
		return nil
	}

	// Readiness only gates traffic, so containers that serve nothing but metrics don't need it.
	if !checkNonMetricsPorts(container) {
		return nil
	}

	if container.ReadinessProbe == nil {
		return fmt.Errorf("%s should have readinessProbe", containerLabel(namespace, workload, container))
	}

	return nil
}

// A startup probe holds off the liveness probe until a slow-starting container is
// up, instead of inflating initialDelaySeconds, so it only matters for containers
// that have a liveness probe. Not every such container is slow to start; the check
// is still enforced so that owners who don't need one record why as an exception.
func checkStartupProbe(namespace string, initOrSidecar bool, workload string, container corev1.Container) error {
	if initOrSidecar {
		return nil
	}

	if container.LivenessProbe != nil && container.StartupProbe == nil {
		return fmt.Errorf("%s should have startupProbe", containerLabel(namespace, workload, container))
	}

	return nil
}

// The workload's own selector is not checked: the API server rejects Deployments and
// StatefulSets whose selector does not match their pod template labels.
func checkPodDisruptionBudget(namespace string, name string, podTemplate corev1.PodTemplateSpec, pdbList *policyv1.PodDisruptionBudgetList) error {
	podLabels := labels.Set(podTemplate.Labels)

	var matchedPDB *policyv1.PodDisruptionBudget
	for _, pdb := range pdbList.Items {
		if pdb.Spec.Selector == nil {
			continue
		}

		pdbSelector, err := metav1.LabelSelectorAsSelector(pdb.Spec.Selector)
		if err != nil {
			continue
		}

		if pdbSelector.Matches(podLabels) {
			matchedPDB = &pdb
			break
		}
	}

	if matchedPDB == nil {
		return fmt.Errorf("workload %s in ns/%s should have PodDisruptionBudget", name, namespace)
	}

	return nil
}

func checkPodAntiAffinity(namespace string, name string, podTemplate corev1.PodTemplateSpec) error {
	podSpec := podTemplate.Spec

	if podSpec.Affinity == nil || podSpec.Affinity.PodAntiAffinity == nil {
		return fmt.Errorf("workload %s in ns/%s should have podAntiAffinity", name, namespace)
	}

	antiAffinity := podSpec.Affinity.PodAntiAffinity
	hasRequired := len(antiAffinity.RequiredDuringSchedulingIgnoredDuringExecution) > 0
	hasPreferred := len(antiAffinity.PreferredDuringSchedulingIgnoredDuringExecution) > 0

	if !hasRequired && !hasPreferred {
		return fmt.Errorf("workload %s in ns/%s should have podAntiAffinity", name, namespace)
	}

	return nil
}

func checkPodSpecProbes(namespace, workload string, spec corev1.PodSpec) violations {
	v := violations{}
	for _, container := range spec.Containers {
		if err := checkLivenessProbe(namespace, false, workload, container); err != nil {
			v[livenessProbeCheck] = append(v[livenessProbeCheck], err.Error())
		}
		if err := checkReadinessProbe(namespace, false, workload, container); err != nil {
			v[readinessProbeCheck] = append(v[readinessProbeCheck], err.Error())
		}
		if err := checkStartupProbe(namespace, false, workload, container); err != nil {
			v[startupProbeCheck] = append(v[startupProbeCheck], err.Error())
		}
	}
	// init/sidecar containers are exempt from probe requirements
	return v
}

func checkReplicatedWorkloadHA(namespace, name string, replicas *int32, podTemplate corev1.PodTemplateSpec, pdbList *policyv1.PodDisruptionBudgetList) violations {
	v := violations{}
	// nil follows the API server default of a single replica
	if replicas == nil || *replicas <= 1 {
		return v
	}

	if err := checkPodDisruptionBudget(namespace, name, podTemplate, pdbList); err != nil {
		v[pdbCheck] = append(v[pdbCheck], err.Error())
	}
	if err := checkPodAntiAffinity(namespace, name, podTemplate); err != nil {
		v[antiAffinityCheck] = append(v[antiAffinityCheck], err.Error())
	}
	return v
}

func hasControllerOwner(pod *corev1.Pod) bool {
	if len(pod.OwnerReferences) == 0 {
		return false
	}

	for _, ref := range pod.OwnerReferences {
		if ref.Controller != nil && *ref.Controller {
			return true
		}
	}

	return false
}

// isLongRunningBarePod selects pods that are not managed by a controller and are
// expected to keep running. Run-to-completion pods such as installer and pruner
// pods can simply be rerun on failure, so probes add nothing for them.
func isLongRunningBarePod(pod *corev1.Pod) bool {
	return !hasControllerOwner(pod) && pod.Spec.RestartPolicy == corev1.RestartPolicyAlways
}

func (w *haPolicyChecker) checkNamespace(ctx context.Context, namespace string) (violations, error) {
	v := violations{}

	pdbList, err := w.kubeClient.PolicyV1().PodDisruptionBudgets(namespace).List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, err
	}
	deployments, err := w.kubeClient.AppsV1().Deployments(namespace).List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, err
	}
	for _, dep := range deployments.Items {
		v.merge(checkPodSpecProbes(namespace, fmt.Sprintf("deployment %s", dep.Name), dep.Spec.Template.Spec))
		v.merge(checkReplicatedWorkloadHA(namespace, dep.Name, dep.Spec.Replicas, dep.Spec.Template, pdbList))
	}

	statefulsets, err := w.kubeClient.AppsV1().StatefulSets(namespace).List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, err
	}
	for _, sts := range statefulsets.Items {
		v.merge(checkPodSpecProbes(namespace, fmt.Sprintf("statefulset %s", sts.Name), sts.Spec.Template.Spec))
		v.merge(checkReplicatedWorkloadHA(namespace, sts.Name, sts.Spec.Replicas, sts.Spec.Template, pdbList))
	}

	daemonsets, err := w.kubeClient.AppsV1().DaemonSets(namespace).List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, err
	}
	for _, dms := range daemonsets.Items {
		v.merge(checkPodSpecProbes(namespace, fmt.Sprintf("daemonset %s", dms.Name), dms.Spec.Template.Spec))
	}

	pods, err := w.kubeClient.CoreV1().Pods(namespace).List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, err
	}
	for _, pod := range pods.Items {
		if !isLongRunningBarePod(&pod) {
			continue
		}
		v.merge(checkPodSpecProbes(namespace, fmt.Sprintf("pod %s", pod.Name), pod.Spec))
	}

	return v, nil
}

// junitsForNamespace emits one test per haTest. A violation is reported as a
// failure followed by a pass with the same name, which the framework treats as a
// flake, so violations do not fail jobs until exceptions are in place.
func junitsForNamespace(namespace, component string, v violations, exceptions []haException) []*junitapi.JUnitTestCase {
	var junits []*junitapi.JUnitTestCase
	for _, test := range haTests {
		testName := fmt.Sprintf("[Jira:%q] workloads in ns/%s %s", component, namespace, test.name)
		var failures, sections []string
		for _, check := range test.checks {
			if len(v[check]) == 0 {
				continue
			}
			failures = append(failures, v[check]...)
			header := fmt.Sprintf("%s (%d):", check, len(v[check]))
			if e := findException(exceptions, namespace, check); e != nil {
				header = fmt.Sprintf("%s (%d), accepted by exception (%s):", check, len(v[check]), e.reason)
			}
			sections = append(sections, header+"\n"+strings.Join(v[check], "\n"))
		}
		if len(failures) > 0 {
			junits = append(junits, &junitapi.JUnitTestCase{
				Name:      testName,
				SystemOut: strings.Join(failures, "\n"),
				FailureOutput: &junitapi.FailureOutput{
					Output: fmt.Sprintf("Found %d HA policy violations:\n\n%s", len(failures), strings.Join(sections, "\n\n")),
				},
			})
		}
		junits = append(junits, &junitapi.JUnitTestCase{
			Name: testName,
		})
	}
	return junits
}

func (w *haPolicyChecker) CollectData(ctx context.Context, storageDir string, beginning, end time.Time) (monitorapi.Intervals, []*junitapi.JUnitTestCase, error) {
	if w.kubeClient == nil {
		return nil, nil, nil
	}

	namespaces, err := w.kubeClient.CoreV1().Namespaces().List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, nil, err
	}

	namespaceToComponent := platformidentification.GetNamespacesToBugzillaComponents()

	junits := []*junitapi.JUnitTestCase{}
	var errs []error
	for _, ns := range namespaces.Items {
		// skip managed service and non-product namespaces
		if exutil.ManagedServiceNamespaces.Has(ns.Name) || excludedNamespaces.Has(ns.Name) {
			continue
		}

		// Filter OpenShift namespaces
		isOpenShiftNamespace := ns.Name == "openshift" || strings.HasPrefix(ns.Name, "openshift-")
		if !(strings.HasPrefix(ns.Name, "kube-") || ns.Name == "default" || isOpenShiftNamespace) {
			continue
		}

		// A failed lookup leaves this namespace unreported rather than passing it;
		// the returned error still fails the framework's collection test.
		v, err := w.checkNamespace(ctx, ns.Name)
		if err != nil {
			errs = append(errs, fmt.Errorf("ns/%s: %w", ns.Name, err))
			continue
		}

		component, ok := namespaceToComponent[ns.Name]
		if !ok || component == "Unknown" {
			component = "Test Framework"
		}
		junits = append(junits, junitsForNamespace(ns.Name, component, v, permanentExceptions)...)
	}

	return nil, junits, utilerrors.NewAggregate(errs)
}

func (w *haPolicyChecker) ConstructComputedIntervals(ctx context.Context, startingIntervals monitorapi.Intervals, recordedResources monitorapi.ResourcesMap, beginning, end time.Time) (monitorapi.Intervals, error) {
	return nil, nil
}

func (w *haPolicyChecker) EvaluateTestsFromConstructedIntervals(ctx context.Context, finalIntervals monitorapi.Intervals) ([]*junitapi.JUnitTestCase, error) {
	return nil, nil
}

func (w *haPolicyChecker) WriteContentToStorage(ctx context.Context, storageDir, timeSuffix string, finalIntervals monitorapi.Intervals, finalResourceState monitorapi.ResourcesMap) error {
	return nil
}

func (w *haPolicyChecker) Cleanup(ctx context.Context) error {
	return nil
}
