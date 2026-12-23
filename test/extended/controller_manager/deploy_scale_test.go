package controller_manager

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/wait"
)

const testScalePath = "/apis/apps.openshift.io/v1/namespaces/testns/deploymentconfigs/testdc/scale"

// rawScaleObject builds a scale subresource as the API server would return it.
func rawScaleObject(apiVersion, resourceVersion string) *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": apiVersion,
		"kind":       "Scale",
		"metadata": map[string]interface{}{
			"name":            "testdc",
			"namespace":       "testns",
			"resourceVersion": resourceVersion,
		},
		"spec": map[string]interface{}{"replicas": int64(1)},
	}}
}

type getResponse struct {
	obj *unstructured.Unstructured
	err error
}

// errCallBudgetExceeded aborts the round trip when it issues more requests than its
// attempt budget allows, so an unbounded-retry regression fails fast and legibly
// instead of spinning until the test binary times out.
var errCallBudgetExceeded = errors.New("fake client call budget exceeded")

// fakeRawScaleClient replays scripted responses. Both scripts are consumed one entry
// per call, and the final entry repeats so a script of length one covers every attempt.
// Reads and writes are each capped at callBudget, which the test sets to the attempt
// budget handed to roundTripRawScale.
type fakeRawScaleClient struct {
	getResponses []getResponse
	putErrors    []error
	callBudget   int
	// afterPut, when set, runs once the write has been recorded, which lets a test
	// disturb the caller while the round trip is between attempts.
	afterPut func()

	getPaths  []string
	served    []*unstructured.Unstructured
	putPaths  []string
	putBodies [][]byte
	overflow  bool
}

func replayIndex(call, scriptLen int) int {
	if call >= scriptLen {
		return scriptLen - 1
	}
	return call
}

func (c *fakeRawScaleClient) Get(_ context.Context, path string) (*unstructured.Unstructured, error) {
	c.getPaths = append(c.getPaths, path)
	if len(c.getPaths) > c.callBudget {
		c.overflow = true
		return nil, errCallBudgetExceeded
	}
	resp := c.getResponses[replayIndex(len(c.getPaths)-1, len(c.getResponses))]
	if resp.err != nil {
		return nil, resp.err
	}
	served := resp.obj.DeepCopy()
	c.served = append(c.served, served)
	return served.DeepCopy(), nil
}

func (c *fakeRawScaleClient) Put(_ context.Context, path string, body []byte) error {
	c.putPaths = append(c.putPaths, path)
	c.putBodies = append(c.putBodies, body)
	if c.afterPut != nil {
		c.afterPut()
	}
	if len(c.putPaths) > c.callBudget {
		c.overflow = true
		return errCallBudgetExceeded
	}
	return c.putErrors[replayIndex(len(c.putPaths)-1, len(c.putErrors))]
}

// assertBodiesRoundTripped proves the round-trip intent: every submitted body must be
// byte-identical to the object the matching read served, so a regression that mutates,
// truncates or synthesizes the payload is caught and not just a stale resourceVersion.
func (c *fakeRawScaleClient) assertBodiesRoundTripped(t *testing.T) {
	t.Helper()
	if len(c.putBodies) > len(c.served) {
		t.Fatalf("expected every put to follow a successful get, got %d put(s) and %d get(s)", len(c.putBodies), len(c.served))
	}
	for i, body := range c.putBodies {
		want, err := c.served[i].MarshalJSON()
		if err != nil {
			t.Fatalf("marshalling served object %d: %v", i, err)
		}
		if !bytes.Equal(body, want) {
			t.Errorf("put %d did not submit the object the matching get served", i)
		}
	}
}

// putResourceVersions reports the resourceVersion carried by each submitted body, so a
// test can prove the write used the object from the matching re-read.
func (c *fakeRawScaleClient) putResourceVersions(t *testing.T) []string {
	t.Helper()
	versions := make([]string, 0, len(c.putBodies))
	for i, body := range c.putBodies {
		submitted := &unstructured.Unstructured{}
		if err := submitted.UnmarshalJSON(body); err != nil {
			t.Fatalf("put body %d is not valid JSON: %v", i, err)
		}
		versions = append(versions, submitted.GetResourceVersion())
	}
	return versions
}

func conflictError() error {
	return apierrors.NewConflict(schema.GroupResource{Group: "apps.openshift.io", Resource: "deploymentconfigs"}, "testdc", errors.New("object was modified"))
}

func TestRoundTripRawScale(t *testing.T) {
	t.Parallel()

	legacyScale := func(resourceVersion string) *unstructured.Unstructured {
		return rawScaleObject(expectedRawScaleAPIVersion, resourceVersion)
	}

	tests := []struct {
		name         string
		attempts     int
		getResponses []getResponse
		putErrors    []error

		wantGets int
		wantPuts int
		// wantPutVersions is set only where the resourceVersion progression is the
		// point; assertBodiesRoundTripped covers the single-write cases.
		wantPutVersions     []string
		wantErrContains     string
		wantConflictWrapped bool
	}{
		{
			name:         "succeeds on the first attempt without re-reading",
			attempts:     5,
			getResponses: []getResponse{{obj: legacyScale("1")}},
			putErrors:    []error{nil},
			wantGets:     1,
			wantPuts:     1,
		},
		{
			name:     "retries a conflict and submits the freshly read object",
			attempts: 5,
			getResponses: []getResponse{
				{obj: legacyScale("1")},
				{obj: legacyScale("2")},
			},
			putErrors: []error{conflictError(), nil},
			wantGets:  2,
			wantPuts:  2,
			// The second write must carry resourceVersion 2 from the re-read, not the
			// stale resourceVersion 1 that the server already rejected.
			wantPutVersions: []string{"1", "2"},
		},
		{
			name:     "fails once the bounded conflict retries are exhausted",
			attempts: 3,
			getResponses: []getResponse{
				{obj: legacyScale("1")},
				{obj: legacyScale("2")},
				{obj: legacyScale("3")},
			},
			putErrors:           []error{conflictError()},
			wantGets:            3,
			wantPuts:            3,
			wantPutVersions:     []string{"1", "2", "3"},
			wantErrContains:     "conflict persisted after 3 attempts",
			wantConflictWrapped: true,
		},
		{
			name:            "fails immediately on a non-conflict put error",
			attempts:        5,
			getResponses:    []getResponse{{obj: legacyScale("1")}},
			putErrors:       []error{apierrors.NewInternalError(errors.New("boom"))},
			wantGets:        1,
			wantPuts:        1,
			wantErrContains: "boom",
		},
		{
			// Fail-fast must hold inside the retry path too, not only on attempt one.
			name:     "fails immediately on a non-conflict put error after a conflict retry",
			attempts: 5,
			getResponses: []getResponse{
				{obj: legacyScale("1")},
				{obj: legacyScale("2")},
			},
			putErrors:           []error{conflictError(), apierrors.NewInternalError(errors.New("boom"))},
			wantGets:            2,
			wantPuts:            2,
			wantPutVersions:     []string{"1", "2"},
			wantErrContains:     "boom",
			wantConflictWrapped: false,
		},
		{
			name:            "fails immediately on a put timeout",
			attempts:        5,
			getResponses:    []getResponse{{obj: legacyScale("1")}},
			putErrors:       []error{apierrors.NewTimeoutError("request did not complete", 1)},
			wantGets:        1,
			wantPuts:        1,
			wantErrContains: "request did not complete",
		},
		{
			name:         "fails immediately on a put gateway timeout",
			attempts:     5,
			getResponses: []getResponse{{obj: legacyScale("1")}},
			putErrors: []error{&apierrors.StatusError{ErrStatus: metav1.Status{
				Status:  metav1.StatusFailure,
				Code:    http.StatusGatewayTimeout,
				Message: "gateway timeout",
			}}},
			wantGets:        1,
			wantPuts:        1,
			wantErrContains: "gateway timeout",
		},
		{
			name:            "fails immediately on a get error without writing",
			attempts:        5,
			getResponses:    []getResponse{{err: apierrors.NewInternalError(errors.New("get exploded"))}},
			putErrors:       []error{nil},
			wantGets:        1,
			wantPuts:        0,
			wantErrContains: "get exploded",
		},
		{
			name:            "fails immediately on a get timeout without writing",
			attempts:        5,
			getResponses:    []getResponse{{err: fmt.Errorf("reading scale: %w", context.DeadlineExceeded)}},
			putErrors:       []error{nil},
			wantGets:        1,
			wantPuts:        0,
			wantErrContains: context.DeadlineExceeded.Error(),
		},
		{
			// Retries are reserved for conflicts the write reports; a conflict surfaced
			// by the read is propagated after a single attempt.
			name:                "does not retry a conflict reported by the get",
			attempts:            5,
			getResponses:        []getResponse{{err: conflictError()}},
			putErrors:           []error{nil},
			wantGets:            1,
			wantPuts:            0,
			wantErrContains:     "getting scale subresource",
			wantConflictWrapped: true,
		},
		{
			name:            "rejects an unexpected scale api version without writing",
			attempts:        5,
			getResponses:    []getResponse{{obj: rawScaleObject("autoscaling/v1", "1")}},
			putErrors:       []error{nil},
			wantGets:        1,
			wantPuts:        0,
			wantErrContains: fmt.Sprintf("expected %s, got %q", expectedRawScaleAPIVersion, "autoscaling/v1"),
		},
		{
			// The api-version assertion must be re-applied to every re-read, not only
			// to the object fetched on the first attempt.
			name:     "rejects an unexpected scale api version seen on a re-read",
			attempts: 5,
			getResponses: []getResponse{
				{obj: legacyScale("1")},
				{obj: rawScaleObject("autoscaling/v1", "2")},
			},
			putErrors:       []error{conflictError(), nil},
			wantGets:        2,
			wantPuts:        1,
			wantErrContains: fmt.Sprintf("expected %s, got %q", expectedRawScaleAPIVersion, "autoscaling/v1"),
		},
		{
			name:            "rejects a non-positive attempt budget",
			attempts:        0,
			getResponses:    []getResponse{{obj: legacyScale("1")}},
			putErrors:       []error{nil},
			wantGets:        0,
			wantPuts:        0,
			wantErrContains: "needs at least one attempt",
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			client := &fakeRawScaleClient{
				getResponses: test.getResponses,
				putErrors:    test.putErrors,
				callBudget:   test.attempts,
			}
			// Steps bounds the attempts; a zero Duration keeps the unit test instant.
			backoff := wait.Backoff{Steps: test.attempts}

			err := roundTripRawScale(context.Background(), client, testScalePath, backoff)

			switch {
			case test.wantErrContains == "" && err != nil:
				t.Fatalf("expected success, got error: %v", err)
			case test.wantErrContains != "" && err == nil:
				t.Fatalf("expected an error containing %q, got success", test.wantErrContains)
			case test.wantErrContains != "" && !strings.Contains(err.Error(), test.wantErrContains):
				t.Fatalf("expected an error containing %q, got: %v", test.wantErrContains, err)
			}
			if got := apierrors.IsConflict(err); got != test.wantConflictWrapped {
				t.Errorf("expected IsConflict=%t, got %t for error: %v", test.wantConflictWrapped, got, err)
			}

			if got := len(client.getPaths); got != test.wantGets {
				t.Errorf("expected %d get(s), got %d", test.wantGets, got)
			}
			if got := len(client.putPaths); got != test.wantPuts {
				t.Errorf("expected %d put(s), got %d", test.wantPuts, got)
			}
			if client.overflow {
				t.Errorf("made more requests than the attempt budget allows")
			}
			for _, path := range slices.Concat(client.getPaths, client.putPaths) {
				if path != testScalePath {
					t.Errorf("expected every request against %q, got %q", testScalePath, path)
				}
			}
			client.assertBodiesRoundTripped(t)
			if test.wantPutVersions != nil {
				if gotVersions := client.putResourceVersions(t); !slices.Equal(gotVersions, test.wantPutVersions) {
					t.Errorf("expected put resourceVersions %v, got %v", test.wantPutVersions, gotVersions)
				}
			}
		})
	}
}

// TestRoundTripRawScaleStopsOnContextCancellation proves the pause between conflict
// retries honours the caller: once the context is done the round trip returns instead
// of sleeping out the rest of its budget.
func TestRoundTripRawScaleStopsOnContextCancellation(t *testing.T) {
	t.Parallel()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	client := &fakeRawScaleClient{
		getResponses: []getResponse{{obj: rawScaleObject(expectedRawScaleAPIVersion, "1")}},
		putErrors:    []error{conflictError()},
		callBudget:   5,
		// Cancel while the round trip is waiting to retry the conflict.
		afterPut: cancel,
	}
	// A pause this long makes an ignored cancellation hang the test rather than let it
	// pass by luck.
	backoff := wait.Backoff{Steps: 5, Duration: time.Hour}

	err := roundTripRawScale(ctx, client, testScalePath, backoff)

	if !errors.Is(err, context.Canceled) {
		t.Fatalf("expected a context.Canceled error, got: %v", err)
	}
	if got := len(client.getPaths); got != 1 {
		t.Errorf("expected 1 get, got %d", got)
	}
	if got := len(client.putPaths); got != 1 {
		t.Errorf("expected 1 put, got %d", got)
	}
}
