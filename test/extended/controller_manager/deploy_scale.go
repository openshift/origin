package controller_manager

import (
	"context"
	"fmt"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/util/wait"
	discocache "k8s.io/client-go/discovery/cached"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/restmapper"
	"k8s.io/client-go/scale"

	g "github.com/onsi/ginkgo/v2"
	"github.com/openshift/api/apps"
	appsv1 "github.com/openshift/api/apps/v1"
	appsv1client "github.com/openshift/client-go/apps/clientset/versioned"
	"github.com/openshift/library-go/pkg/apps/appsutil"
	exutil "github.com/openshift/origin/test/extended/util"
)

// expectedRawScaleAPIVersion is the apiVersion the deploymentconfigs scale
// subresource must report, per the kind overrides in SubresourceGroupVersionKind.
const expectedRawScaleAPIVersion = "extensions/v1beta1"

// rawScaleConflictBackoff bounds the raw scale round trip. Steps caps the number of
// attempts, and the pause between them gives whichever actor caused the conflict (for
// example the deploymentconfig controller writing status) time to settle, so the retry
// budget is not burned inside a single controller sync.
var rawScaleConflictBackoff = wait.Backoff{
	Steps:    5,
	Duration: 10 * time.Millisecond,
	Factor:   2.0,
	Jitter:   0.1,
}

// rawScaleClient reads and writes the raw scale subresource at an absolute path.
type rawScaleClient interface {
	Get(ctx context.Context, path string) (*unstructured.Unstructured, error)
	Put(ctx context.Context, path string, body []byte) error
}

// restRawScaleClient implements rawScaleClient against a live API server.
type restRawScaleClient struct {
	client rest.Interface
}

func (c restRawScaleClient) Get(ctx context.Context, path string) (*unstructured.Unstructured, error) {
	scale := &unstructured.Unstructured{}
	if err := c.client.Get().AbsPath(path).Do(ctx).Into(scale); err != nil {
		return nil, err
	}
	return scale, nil
}

func (c restRawScaleClient) Put(ctx context.Context, path string, body []byte) error {
	return c.client.Put().AbsPath(path).Body(body).Do(ctx).Error()
}

// roundTripRawScale reads the raw scale subresource, verifies the server returns the
// legacy extensions/v1beta1 kind, and submits that exact object back unchanged.
//
// Only an HTTP 409 conflict from the write is retried, and only for backoff.Steps
// attempts. Because a conflict means the stored object moved on, every attempt re-reads
// the scale so the write always carries a fresh resourceVersion. Any other failure, from
// either the read or the write, is returned immediately without a retry, and a conflict
// that survives every attempt is returned as an error too.
//
// This deliberately does not use retry.RetryOnConflict: that helper also retries a
// conflict surfaced by the read, whereas only the write is retried here. The backoff is
// taken by value so stepping it does not disturb the caller's copy.
func roundTripRawScale(ctx context.Context, client rawScaleClient, scalePath string, backoff wait.Backoff) error {
	attempts := backoff.Steps
	if attempts < 1 {
		return fmt.Errorf("raw scale round trip needs at least one attempt, got %d", attempts)
	}

	var lastConflict error
	for attempt := 1; attempt <= attempts; attempt++ {
		scale, err := client.Get(ctx, scalePath)
		if err != nil {
			return fmt.Errorf("getting scale subresource %s: %w", scalePath, err)
		}
		if apiVersion := scale.GetAPIVersion(); apiVersion != expectedRawScaleAPIVersion {
			return fmt.Errorf("scale subresource %s: expected %s, got %q", scalePath, expectedRawScaleAPIVersion, apiVersion)
		}
		scaleBytes, err := scale.MarshalJSON()
		if err != nil {
			return fmt.Errorf("marshalling scale subresource %s: %w", scalePath, err)
		}

		err = client.Put(ctx, scalePath, scaleBytes)
		if err == nil {
			return nil
		}
		if !apierrors.IsConflict(err) {
			return fmt.Errorf("putting scale subresource %s: %w", scalePath, err)
		}
		lastConflict = err

		if attempt == attempts {
			break
		}
		select {
		case <-time.After(backoff.Step()):
		case <-ctx.Done():
			return fmt.Errorf("putting scale subresource %s: %w", scalePath, ctx.Err())
		}
	}

	return fmt.Errorf("putting scale subresource %s: conflict persisted after %d attempts: %w", scalePath, attempts, lastConflict)
}

var _ = g.Describe("[sig-apps][Feature:OpenShiftControllerManager]", func() {
	defer g.GinkgoRecover()
	oc := exutil.NewCLI("deployment-scale")

	g.It("TestDeployScale [apigroup:apps.openshift.io]", func() {
		t := g.GinkgoT()

		namespace := oc.Namespace()
		adminAppsClient := oc.AppsClient()

		config := OkDeploymentConfig(0)
		config.Namespace = namespace
		config.Spec.Triggers = []appsv1.DeploymentTriggerPolicy{}
		config.Spec.Replicas = 1

		dc, err := adminAppsClient.AppsV1().DeploymentConfigs(namespace).Create(context.Background(), config, metav1.CreateOptions{})
		if err != nil {
			t.Fatalf("Couldn't create DeploymentConfig: %v %#v", err, config)
		}
		generation := dc.Generation

		{
			appsClient := appsv1client.NewForConfigOrDie(oc.UserConfig())
			// Get the scale subresource, ensure it has the correct type, and ensure we
			// can submit the same type back.
			scalePath := fmt.Sprintf("/apis/apps.openshift.io/v1/namespaces/%s/deploymentconfigs/%s/scale", dc.Namespace, dc.Name)
			client := restRawScaleClient{client: appsClient.RESTClient()}
			if err := roundTripRawScale(context.Background(), client, scalePath, rawScaleConflictBackoff); err != nil {
				t.Fatal(err)
			}
		}

		condition := func() (bool, error) {
			config, err := adminAppsClient.AppsV1().DeploymentConfigs(namespace).Get(context.Background(), dc.Name, metav1.GetOptions{})
			if err != nil {
				return false, nil
			}
			return appsutil.HasSynced(config, generation), nil
		}
		if err := wait.PollImmediate(500*time.Millisecond, 10*time.Second, condition); err != nil {
			t.Fatalf("Deployment config never synced: %v", err)
		}

		restMapper := restmapper.NewDeferredDiscoveryRESTMapper(discocache.NewMemCacheClient(adminAppsClient.Discovery()))
		restMapper.Reset()
		// we don't use cached discovery because DiscoveryScaleKindResolver does its own caching,
		// so we want to re-fetch every time when we actually ask for it
		scaleKindResolver := scale.NewDiscoveryScaleKindResolver(adminAppsClient.Discovery())
		scaleClient, err := scale.NewForConfig(oc.UserConfig(), restMapper, dynamic.LegacyAPIPathResolverFunc, scaleKindResolver)
		if err != nil {
			t.Fatal(err)
		}

		scale, err := scaleClient.Scales(namespace).Get(context.Background(), apps.Resource("deploymentconfigs"), config.Name, metav1.GetOptions{})
		if err != nil {
			t.Fatalf("Couldn't get DeploymentConfig scale: %v", err)
		}
		if scale.Spec.Replicas != 1 {
			t.Fatalf("Expected scale.spec.replicas=1, got %#v", scale)
		}

		scaleUpdate := scale.DeepCopy()
		scaleUpdate.Spec.Replicas = 3
		updatedScale, err := scaleClient.Scales(namespace).Update(context.Background(), apps.Resource("deploymentconfigs"), scaleUpdate, metav1.UpdateOptions{})
		if err != nil {
			// If this complains about "Scale" not being registered in "v1", check the kind overrides in the API registration in SubresourceGroupVersionKind
			t.Fatalf("Couldn't update DeploymentConfig scale to %#v: %v", scaleUpdate, err)
		}
		if updatedScale.Spec.Replicas != 3 {
			t.Fatalf("Expected scale.spec.replicas=3, got %#v", scale)
		}

		persistedScale, err := scaleClient.Scales(namespace).Get(context.Background(), apps.Resource("deploymentconfigs"), config.Name, metav1.GetOptions{})
		if err != nil {
			t.Fatalf("Couldn't get DeploymentConfig scale: %v", err)
		}
		if persistedScale.Spec.Replicas != 3 {
			t.Fatalf("Expected scale.spec.replicas=3, got %#v", scale)
		}
	})
})
