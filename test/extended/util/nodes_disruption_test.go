package util

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes/fake"
	ktesting "k8s.io/client-go/testing"
)

func TestNetworkDisruptionConfirmation(t *testing.T) {
	target := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "fixture-a"}}
	peer := &corev1.Node{Status: corev1.NodeStatus{Addresses: []corev1.NodeAddress{
		{Type: corev1.NodeInternalIP, Address: "192.0.2.2"},
	}}}
	trigger := func(ctx context.Context, client *fake.Clientset) (string, error) {
		return TriggerNetworkDisruptionAndWait(ctx, client, target, peer, 15*time.Second, nil)
	}

	t.Run("does not accept pod creation without a start marker", func(t *testing.T) {
		client := fake.NewSimpleClientset()
		client.PrependReactor("get", "pods", func(action ktesting.Action) (bool, runtime.Object, error) {
			if action.GetSubresource() != "log" {
				return false, nil, nil
			}
			return true, &runtime.Unknown{Raw: []byte("container started\n")}, nil
		})
		ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
		defer cancel()
		_, err := trigger(ctx, client)
		if !errors.Is(err, context.DeadlineExceeded) || !strings.Contains(err.Error(), "kube-system/disrupt-fixture-a-0") {
			t.Fatalf("expected the unconfirmed disruption pod to be named in a timeout error, got %v", err)
		}
	})

	t.Run("waits through unavailable logs until the marker is visible", func(t *testing.T) {
		client := fake.NewSimpleClientset()
		logReads := 0
		client.PrependReactor("get", "pods", func(action ktesting.Action) (bool, runtime.Object, error) {
			if action.GetSubresource() != "log" {
				return false, nil, nil
			}
			logReads++
			if logReads == 1 {
				return true, nil, apierrors.NewBadRequest("container is waiting to start")
			}
			return true, &runtime.Unknown{Raw: []byte("container started\nnetwork disruption started\n")}, nil
		})
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if _, err := trigger(ctx, client); err != nil {
			t.Fatalf("expected confirmation after marker appeared: %v", err)
		}
		if logReads < 2 {
			t.Fatal("returned success before the start marker was available")
		}
	})

	t.Run("checks fencing only after the new container starts", func(t *testing.T) {
		started := metav1.NewTime(time.Now())
		for _, tc := range []struct {
			name    string
			running *corev1.ContainerStateRunning
		}{
			{name: "started container with unreachable logs", running: &corev1.ContainerStateRunning{StartedAt: started}},
			{name: "pending container with unreachable logs"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				client := fake.NewSimpleClientset()
				client.PrependReactor("get", "pods", func(action ktesting.Action) (bool, runtime.Object, error) {
					if action.GetSubresource() == "log" {
						return true, nil, apierrors.NewServiceUnavailable("kubelet unreachable")
					}
					return true, &corev1.Pod{Status: corev1.PodStatus{ContainerStatuses: []corev1.ContainerStatus{
						{Name: "disruption", State: corev1.ContainerState{Running: tc.running}},
					}}}, nil
				})
				ctx, cancel := context.WithTimeout(context.Background(), time.Second)
				defer cancel()
				var sawStart time.Time
				_, err := TriggerNetworkDisruptionAndWait(ctx, client, target, peer, 15*time.Second, func(_ context.Context, since time.Time) (bool, error) {
					sawStart = since
					return true, nil
				})
				if tc.running != nil {
					if err != nil || !sawStart.Equal(started.Time) {
						t.Fatalf("expected fencing confirmation with start %v; got %v, %v", started, sawStart, err)
					}
				} else if !sawStart.IsZero() || !errors.Is(err, context.DeadlineExceeded) {
					t.Fatalf("expected no fencing check and confirmation timeout; got %v, %v", sawStart, err)
				}
			})
		}
	})

	t.Run("uses only the exact container start event after the pod disappears", func(t *testing.T) {
		started := metav1.NewTime(time.Now())
		for _, tc := range []struct {
			name, uid, fieldPath string
			want                 bool
		}{
			{name: "matching pod and container", uid: "created-pod", fieldPath: "spec.containers{disruption}", want: true},
			{name: "different pod UID", uid: "previous-pod", fieldPath: "spec.containers{disruption}"},
			{name: "different container", uid: "created-pod", fieldPath: "spec.containers{sidecar}"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				client := fake.NewSimpleClientset()
				client.PrependReactor("create", "pods", func(action ktesting.Action) (bool, runtime.Object, error) {
					pod := action.(ktesting.CreateAction).GetObject().(*corev1.Pod).DeepCopy()
					pod.UID = "created-pod"
					return true, pod, nil
				})
				client.PrependReactor("get", "pods", func(action ktesting.Action) (bool, runtime.Object, error) {
					if action.GetSubresource() == "log" {
						return true, nil, apierrors.NewServiceUnavailable("kubelet unreachable")
					}
					return false, nil, nil // the created pod is not in the fake client's store
				})
				client.PrependReactor("list", "events", func(ktesting.Action) (bool, runtime.Object, error) {
					return true, &corev1.EventList{Items: []corev1.Event{{
						InvolvedObject: corev1.ObjectReference{UID: types.UID(tc.uid), FieldPath: tc.fieldPath},
						Reason:         "Started", Source: corev1.EventSource{Component: "kubelet"}, FirstTimestamp: started,
					}}}, nil
				})
				ctx, cancel := context.WithTimeout(context.Background(), time.Second)
				defer cancel()
				var sawStart time.Time
				_, err := TriggerNetworkDisruptionAndWait(ctx, client, target, peer, 15*time.Second, func(_ context.Context, since time.Time) (bool, error) {
					sawStart = since
					return true, nil
				})
				if tc.want {
					if err != nil || !sawStart.Equal(started.Time) {
						t.Fatalf("expected fencing confirmation with start %v; got %v, %v", started, sawStart, err)
					}
				} else if !sawStart.IsZero() || !errors.Is(err, context.DeadlineExceeded) {
					t.Fatalf("expected no fencing check and confirmation timeout; got %v, %v", sawStart, err)
				}
			})
		}
	})

	t.Run("returns pod creation errors", func(t *testing.T) {
		client := fake.NewSimpleClientset()
		rejected := apierrors.NewBadRequest("pod creation rejected")
		client.PrependReactor("create", "pods", func(ktesting.Action) (bool, runtime.Object, error) {
			return true, nil, rejected
		})
		if _, err := trigger(context.Background(), client); !errors.Is(err, rejected) {
			t.Fatalf("expected the pod creation error, got %v", err)
		}
	})
}
