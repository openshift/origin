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
	"k8s.io/client-go/kubernetes/fake"
	ktesting "k8s.io/client-go/testing"
)

func TestNetworkDisruptionConfirmation(t *testing.T) {
	target := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "fixture-a"}}
	peer := &corev1.Node{Status: corev1.NodeStatus{Addresses: []corev1.NodeAddress{
		{Type: corev1.NodeInternalIP, Address: "192.0.2.2"},
	}}}
	trigger := func(ctx context.Context, client *fake.Clientset) (string, error) {
		return TriggerNetworkDisruptionAndWait(ctx, client, target, peer, 15*time.Second)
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
