package hapolicychecker

import (
	"testing"

	"github.com/stretchr/testify/assert"
	corev1 "k8s.io/api/core/v1"
	policyv1 "k8s.io/api/policy/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
)

func TestCheckNonMetricsPorts(t *testing.T) {
	testCases := []struct {
		name      string
		container corev1.Container
		expected  bool
	}{
		{
			name: "no ports defined",
			container: corev1.Container{
				Name: "app",
			},
			expected: false,
		},
		{
			name: "only metrics port defined",
			container: corev1.Container{
				Name: "exporter",
				Ports: []corev1.ContainerPort{
					{Name: "metrics", ContainerPort: 8080},
				},
			},
			expected: false,
		},
		{
			name: "named non-metrics port defined",
			container: corev1.Container{
				Name: "web",
				Ports: []corev1.ContainerPort{
					{Name: "http", ContainerPort: 8080},
				},
			},
			expected: true,
		},
		{
			name: "unnamed port defined",
			container: corev1.Container{
				Name: "web",
				Ports: []corev1.ContainerPort{
					{ContainerPort: 8080},
				},
			},
			expected: true,
		},
		{
			name: "both metrics and non-metrics ports defined",
			container: corev1.Container{
				Name: "server",
				Ports: []corev1.ContainerPort{
					{Name: "metrics", ContainerPort: 9090},
					{Name: "https", ContainerPort: 8443},
				},
			},
			expected: true,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			result := checkNonMetricsPorts(tc.container)
			assert.Equal(t, tc.expected, result)
		})
	}
}

func TestCheckLivenessProbe(t *testing.T) {
	dummyProbe := &corev1.Probe{}

	testCases := []struct {
		name          string
		initOrSidecar bool
		workload      string
		container     corev1.Container
		expectedErr   string
	}{
		{
			name:          "init or sidecar container is skipped",
			initOrSidecar: true,
			workload:      "deployment app",
			container:     corev1.Container{Name: "init"},
			expectedErr:   "",
		},
		{
			name:     "missing livenessProbe",
			workload: "deployment app",
			container: corev1.Container{
				Name:           "app",
				ReadinessProbe: dummyProbe,
			},
			expectedErr: "container app in deployment app within ns/openshift-test should have livenessProbe",
		},
		{
			name:     "missing livenessProbe on container with only metrics port",
			workload: "daemonset exporter",
			container: corev1.Container{
				Name:  "exporter",
				Ports: []corev1.ContainerPort{{Name: "metrics", ContainerPort: 9100}},
			},
			expectedErr: "container exporter in daemonset exporter within ns/openshift-test should have livenessProbe",
		},
		{
			name:     "livenessProbe defined",
			workload: "deployment app",
			container: corev1.Container{
				Name:          "app",
				LivenessProbe: dummyProbe,
			},
			expectedErr: "",
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			err := checkLivenessProbe("openshift-test", tc.initOrSidecar, tc.workload, tc.container)
			if tc.expectedErr == "" {
				assert.NoError(t, err)
			} else {
				assert.EqualError(t, err, tc.expectedErr)
			}
		})
	}
}

func TestCheckReadinessProbe(t *testing.T) {
	dummyProbe := &corev1.Probe{}

	testCases := []struct {
		name          string
		initOrSidecar bool
		workload      string
		container     corev1.Container
		expectedErr   string
	}{
		{
			name:          "init or sidecar container is skipped",
			initOrSidecar: true,
			workload:      "deployment app",
			container: corev1.Container{
				Name:  "init",
				Ports: []corev1.ContainerPort{{Name: "http", ContainerPort: 8080}},
			},
			expectedErr: "",
		},
		{
			name:        "container with no ports does not require readinessProbe",
			workload:    "deployment app",
			container:   corev1.Container{Name: "worker"},
			expectedErr: "",
		},
		{
			name:     "container with only metrics port does not require readinessProbe",
			workload: "daemonset exporter",
			container: corev1.Container{
				Name:  "exporter",
				Ports: []corev1.ContainerPort{{Name: "metrics", ContainerPort: 9100}},
			},
			expectedErr: "",
		},
		{
			name:     "container with non-metrics port missing readinessProbe",
			workload: "statefulset db",
			container: corev1.Container{
				Name:  "db",
				Ports: []corev1.ContainerPort{{Name: "pg", ContainerPort: 5432}},
			},
			expectedErr: "container db in statefulset db within ns/openshift-test should have readinessProbe",
		},
		{
			name:     "container with non-metrics port and readinessProbe",
			workload: "deployment web",
			container: corev1.Container{
				Name:           "web",
				ReadinessProbe: dummyProbe,
				Ports:          []corev1.ContainerPort{{Name: "http", ContainerPort: 8080}},
			},
			expectedErr: "",
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			err := checkReadinessProbe("openshift-test", tc.initOrSidecar, tc.workload, tc.container)
			if tc.expectedErr == "" {
				assert.NoError(t, err)
			} else {
				assert.EqualError(t, err, tc.expectedErr)
			}
		})
	}
}

func TestCheckStartupProbe(t *testing.T) {
	dummyProbe := &corev1.Probe{}

	testCases := []struct {
		name          string
		initOrSidecar bool
		workload      string
		container     corev1.Container
		expectedErr   string
	}{
		{
			name:          "init or sidecar container is skipped",
			initOrSidecar: true,
			workload:      "deployment app",
			container: corev1.Container{
				Name:  "init",
				Ports: []corev1.ContainerPort{{Name: "http", ContainerPort: 8080}},
			},
			expectedErr: "",
		},
		{
			name:        "container without livenessProbe does not require startupProbe",
			workload:    "deployment app",
			container:   corev1.Container{Name: "worker"},
			expectedErr: "",
		},
		{
			name:     "container with livenessProbe missing startupProbe",
			workload: "statefulset db",
			container: corev1.Container{
				Name:          "db",
				LivenessProbe: dummyProbe,
			},
			expectedErr: "container db in statefulset db within ns/openshift-test should have startupProbe",
		},
		{
			name:     "container with livenessProbe and startupProbe",
			workload: "deployment web",
			container: corev1.Container{
				Name:          "web",
				LivenessProbe: dummyProbe,
				StartupProbe:  dummyProbe,
				Ports:         []corev1.ContainerPort{{Name: "http", ContainerPort: 8080}},
			},
			expectedErr: "",
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			err := checkStartupProbe("openshift-test", tc.initOrSidecar, tc.workload, tc.container)
			if tc.expectedErr == "" {
				assert.NoError(t, err)
			} else {
				assert.EqualError(t, err, tc.expectedErr)
			}
		})
	}
}

func TestCheckPodDisruptionBudget(t *testing.T) {
	podTemplate := corev1.PodTemplateSpec{
		ObjectMeta: metav1.ObjectMeta{
			Labels: map[string]string{"app": "web"},
		},
	}

	testCases := []struct {
		name        string
		namespace   string
		workload    string
		podTemplate corev1.PodTemplateSpec
		pdbList     *policyv1.PodDisruptionBudgetList
		expectedErr string
	}{
		{
			name:        "matching PDB exists",
			namespace:   "openshift-test",
			workload:    "web",
			podTemplate: podTemplate,
			pdbList: &policyv1.PodDisruptionBudgetList{
				Items: []policyv1.PodDisruptionBudget{
					{
						Spec: policyv1.PodDisruptionBudgetSpec{
							Selector: &metav1.LabelSelector{
								MatchLabels: map[string]string{"app": "web"},
							},
						},
					},
				},
			},
			expectedErr: "",
		},
		{
			name:        "no PDBs in namespace",
			namespace:   "openshift-test",
			workload:    "web",
			podTemplate: podTemplate,
			pdbList:     &policyv1.PodDisruptionBudgetList{},
			expectedErr: "workload web in ns/openshift-test should have PodDisruptionBudget",
		},
		{
			name:        "PDB selector does not match pod labels",
			namespace:   "openshift-test",
			workload:    "web",
			podTemplate: podTemplate,
			pdbList: &policyv1.PodDisruptionBudgetList{
				Items: []policyv1.PodDisruptionBudget{
					{
						Spec: policyv1.PodDisruptionBudgetSpec{
							Selector: &metav1.LabelSelector{
								MatchLabels: map[string]string{"app": "other"},
							},
						},
					},
				},
			},
			expectedErr: "workload web in ns/openshift-test should have PodDisruptionBudget",
		},
		{
			name:        "PDB has nil selector",
			namespace:   "openshift-test",
			workload:    "web",
			podTemplate: podTemplate,
			pdbList: &policyv1.PodDisruptionBudgetList{
				Items: []policyv1.PodDisruptionBudget{
					{
						Spec: policyv1.PodDisruptionBudgetSpec{
							Selector: nil,
						},
					},
				},
			},
			expectedErr: "workload web in ns/openshift-test should have PodDisruptionBudget",
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			err := checkPodDisruptionBudget(tc.namespace, tc.workload, tc.podTemplate, tc.pdbList)
			if tc.expectedErr == "" {
				assert.NoError(t, err)
			} else {
				assert.EqualError(t, err, tc.expectedErr)
			}
		})
	}
}

func TestCheckPodAntiAffinity(t *testing.T) {
	testCases := []struct {
		name        string
		namespace   string
		workload    string
		podTemplate corev1.PodTemplateSpec
		expectedErr string
	}{
		{
			name:        "nil affinity",
			namespace:   "openshift-test",
			workload:    "web",
			podTemplate: corev1.PodTemplateSpec{},
			expectedErr: "workload web in ns/openshift-test should have podAntiAffinity",
		},
		{
			name:      "nil podAntiAffinity",
			namespace: "openshift-test",
			workload:  "web",
			podTemplate: corev1.PodTemplateSpec{
				Spec: corev1.PodSpec{
					Affinity: &corev1.Affinity{},
				},
			},
			expectedErr: "workload web in ns/openshift-test should have podAntiAffinity",
		},
		{
			name:      "empty podAntiAffinity",
			namespace: "openshift-test",
			workload:  "web",
			podTemplate: corev1.PodTemplateSpec{
				Spec: corev1.PodSpec{
					Affinity: &corev1.Affinity{
						PodAntiAffinity: &corev1.PodAntiAffinity{},
					},
				},
			},
			expectedErr: "workload web in ns/openshift-test should have podAntiAffinity",
		},
		{
			name:      "preferred anti-affinity configured",
			namespace: "openshift-test",
			workload:  "web",
			podTemplate: corev1.PodTemplateSpec{
				Spec: corev1.PodSpec{
					Affinity: &corev1.Affinity{
						PodAntiAffinity: &corev1.PodAntiAffinity{
							PreferredDuringSchedulingIgnoredDuringExecution: []corev1.WeightedPodAffinityTerm{
								{Weight: 100},
							},
						},
					},
				},
			},
			expectedErr: "",
		},
		{
			name:      "required anti-affinity configured",
			namespace: "openshift-test",
			workload:  "web",
			podTemplate: corev1.PodTemplateSpec{
				Spec: corev1.PodSpec{
					Affinity: &corev1.Affinity{
						PodAntiAffinity: &corev1.PodAntiAffinity{
							RequiredDuringSchedulingIgnoredDuringExecution: []corev1.PodAffinityTerm{
								{TopologyKey: "kubernetes.io/hostname"},
							},
						},
					},
				},
			},
			expectedErr: "",
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			err := checkPodAntiAffinity(tc.namespace, tc.workload, tc.podTemplate)
			if tc.expectedErr == "" {
				assert.NoError(t, err)
			} else {
				assert.EqualError(t, err, tc.expectedErr)
			}
		})
	}
}

func TestCheckPodSpecProbes(t *testing.T) {
	dummyProbe := &corev1.Probe{}

	testCases := []struct {
		name     string
		spec     corev1.PodSpec
		expected violations
	}{
		{
			name: "init containers are exempt even without probes",
			spec: corev1.PodSpec{
				InitContainers: []corev1.Container{
					{Name: "init"},
				},
				Containers: []corev1.Container{
					{Name: "main", LivenessProbe: dummyProbe, StartupProbe: dummyProbe},
				},
			},
			expected: violations{},
		},
		{
			name: "multiple containers with missing probes",
			spec: corev1.PodSpec{
				Containers: []corev1.Container{
					{Name: "c1"},
					{
						Name:          "c2",
						LivenessProbe: dummyProbe,
						Ports:         []corev1.ContainerPort{{Name: "http", ContainerPort: 8080}},
					},
				},
			},
			expected: violations{
				livenessProbeCheck:  {"container c1 in deployment web within ns/openshift-test should have livenessProbe"},
				readinessProbeCheck: {"container c2 in deployment web within ns/openshift-test should have readinessProbe"},
				startupProbeCheck:   {"container c2 in deployment web within ns/openshift-test should have startupProbe"},
			},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			result := checkPodSpecProbes("openshift-test", "deployment web", tc.spec)
			assert.Equal(t, tc.expected, result)
		})
	}
}

func TestCheckReplicatedWorkloadHA(t *testing.T) {
	podTemplate := corev1.PodTemplateSpec{
		ObjectMeta: metav1.ObjectMeta{
			Labels: map[string]string{"app": "web"},
		},
	}
	emptyPDBList := &policyv1.PodDisruptionBudgetList{}

	testCases := []struct {
		name        string
		replicas    *int32
		podTemplate corev1.PodTemplateSpec
		expected    violations
	}{
		{
			name:        "single replica workload is exempt",
			replicas:    ptr.To[int32](1),
			podTemplate: podTemplate,
			expected:    violations{},
		},
		{
			name:        "zero replica workload is exempt",
			replicas:    ptr.To[int32](0),
			podTemplate: podTemplate,
			expected:    violations{},
		},
		{
			name:        "multi-replica workload missing both PDB and anti-affinity",
			replicas:    ptr.To[int32](2),
			podTemplate: podTemplate,
			expected: violations{
				pdbCheck:          {"workload web in ns/openshift-test should have PodDisruptionBudget"},
				antiAffinityCheck: {"workload web in ns/openshift-test should have podAntiAffinity"},
			},
		},
		{
			name:        "nil replicas is treated as the single replica default",
			replicas:    nil,
			podTemplate: podTemplate,
			expected:    violations{},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			result := checkReplicatedWorkloadHA("openshift-test", "web", tc.replicas, tc.podTemplate, emptyPDBList)
			assert.Equal(t, tc.expected, result)
		})
	}
}

func TestHasControllerOwner(t *testing.T) {
	testCases := []struct {
		name     string
		pod      *corev1.Pod
		expected bool
	}{
		{
			name:     "no owner references",
			pod:      &corev1.Pod{},
			expected: false,
		},
		{
			name: "owner reference with nil Controller",
			pod: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					OwnerReferences: []metav1.OwnerReference{
						{Name: "owner1"},
					},
				},
			},
			expected: false,
		},
		{
			name: "owner reference with Controller=false",
			pod: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					OwnerReferences: []metav1.OwnerReference{
						{Name: "owner1", Controller: ptr.To(false)},
					},
				},
			},
			expected: false,
		},
		{
			name: "owner reference with Controller=true",
			pod: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					OwnerReferences: []metav1.OwnerReference{
						{Name: "rs-123", Controller: ptr.To(true)},
					},
				},
			},
			expected: true,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			result := hasControllerOwner(tc.pod)
			assert.Equal(t, tc.expected, result)
		})
	}
}

func TestIsLongRunningBarePod(t *testing.T) {
	testCases := []struct {
		name     string
		pod      *corev1.Pod
		expected bool
	}{
		{
			name:     "bare pod restarted always",
			pod:      &corev1.Pod{Spec: corev1.PodSpec{RestartPolicy: corev1.RestartPolicyAlways}},
			expected: true,
		},
		{
			name:     "bare run-to-completion pod",
			pod:      &corev1.Pod{Spec: corev1.PodSpec{RestartPolicy: corev1.RestartPolicyNever}},
			expected: false,
		},
		{
			name:     "bare pod restarted on failure",
			pod:      &corev1.Pod{Spec: corev1.PodSpec{RestartPolicy: corev1.RestartPolicyOnFailure}},
			expected: false,
		},
		{
			name: "pod owned by a controller",
			pod: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					OwnerReferences: []metav1.OwnerReference{
						{Name: "rs-123", Controller: ptr.To(true)},
					},
				},
				Spec: corev1.PodSpec{RestartPolicy: corev1.RestartPolicyAlways},
			},
			expected: false,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.expected, isLongRunningBarePod(tc.pod))
		})
	}
}

func TestJunitsForNamespace(t *testing.T) {
	const (
		healthChecks = `[Jira:"comp"] workloads in ns/openshift-test should define health checks`
		pdb          = `[Jira:"comp"] workloads in ns/openshift-test should have a PodDisruptionBudget`
		antiAffinity = `[Jira:"comp"] workloads in ns/openshift-test should have pod anti-affinity`
	)

	testCases := []struct {
		name            string
		violations      violations
		exceptions      []haException
		expectedNames   []string
		expectedFailing []string
		expectedOutput  string
	}{
		{
			name:          "no violations emits a pass for every test",
			violations:    violations{},
			expectedNames: []string{healthChecks, pdb, antiAffinity},
		},
		{
			name: "violation emits a failure followed by a pass for that test only",
			violations: violations{
				pdbCheck: {"workload web in ns/openshift-test should have PodDisruptionBudget"},
			},
			expectedNames:   []string{healthChecks, pdb, pdb, antiAffinity},
			expectedFailing: []string{pdb},
			expectedOutput:  "Found 1 HA policy violations:\n\nPodDisruptionBudget (1):\nworkload web in ns/openshift-test should have PodDisruptionBudget",
		},
		{
			name: "probe violations share the health checks test and exceptions apply per check",
			violations: violations{
				livenessProbeCheck: {"container a in deployment web within ns/openshift-test should have livenessProbe"},
				startupProbeCheck:  {"container c in deployment web within ns/openshift-test should have startupProbe"},
			},
			exceptions: []haException{
				{namespace: "openshift-test", checks: []string{startupProbeCheck}, reason: "starts quickly"},
			},
			expectedNames:   []string{healthChecks, healthChecks, pdb, antiAffinity},
			expectedFailing: []string{healthChecks},
			expectedOutput: "Found 2 HA policy violations:\n\n" +
				"liveness probe (1):\ncontainer a in deployment web within ns/openshift-test should have livenessProbe\n\n" +
				"startup probe (1), accepted by exception (starts quickly):\ncontainer c in deployment web within ns/openshift-test should have startupProbe",
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			junits := junitsForNamespace("openshift-test", "comp", tc.violations, tc.exceptions)
			var names, failing []string
			var output string
			for _, j := range junits {
				names = append(names, j.Name)
				if j.FailureOutput != nil {
					failing = append(failing, j.Name)
					output = j.FailureOutput.Output
				}
			}
			assert.Equal(t, tc.expectedNames, names)
			assert.Equal(t, tc.expectedFailing, failing)
			assert.Equal(t, tc.expectedOutput, output)
		})
	}
}

func TestFindException(t *testing.T) {
	exceptions := []haException{
		{namespace: "openshift-all", reason: "every check"},
		{namespace: "openshift-some", checks: []string{startupProbeCheck}, reason: "startup only"},
	}

	testCases := []struct {
		name           string
		namespace      string
		check          string
		expectedReason string
	}{
		{
			name:           "exception without checks covers every check",
			namespace:      "openshift-all",
			check:          pdbCheck,
			expectedReason: "every check",
		},
		{
			name:           "exception covers a listed check",
			namespace:      "openshift-some",
			check:          startupProbeCheck,
			expectedReason: "startup only",
		},
		{
			name:      "exception does not cover an unlisted check",
			namespace: "openshift-some",
			check:     livenessProbeCheck,
		},
		{
			name:      "namespace without exception",
			namespace: "openshift-other",
			check:     startupProbeCheck,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			e := findException(exceptions, tc.namespace, tc.check)
			if tc.expectedReason == "" {
				assert.Nil(t, e)
			} else if assert.NotNil(t, e) {
				assert.Equal(t, tc.expectedReason, e.reason)
			}
		})
	}
}
