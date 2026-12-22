package authproxy

import (
	"context"
	"strings"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/sets"
)

func TestProxyConfigFromDeploymentValidation(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name          string
		container     string
		selector      corev1.ConfigMapKeySelector
		nilDeployment bool
		wantErr       string
	}{
		{name: "nil deployment", container: "container", nilDeployment: true, wantErr: "deployment must not be nil"},
		{name: "empty container", container: "", wantErr: "must be non-empty"},
		{name: "blank container", container: " ", wantErr: "must be non-empty"},
		{name: "selector key only", container: "container", selector: corev1.ConfigMapKeySelector{Key: "ca.crt"}, wantErr: "must provide both name and key"},
		{
			name: "selector name only", container: "container",
			selector: corev1.ConfigMapKeySelector{LocalObjectReference: corev1.LocalObjectReference{Name: "proxy-ca"}}, wantErr: "must provide both name and key",
		},
		{
			name: "blank selector key", container: "container",
			selector: corev1.ConfigMapKeySelector{LocalObjectReference: corev1.LocalObjectReference{Name: "proxy-ca"}, Key: " "}, wantErr: "must provide both name and key",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			deployment := &appsv1.Deployment{
				ObjectMeta: metav1.ObjectMeta{Name: "proxy-client", Namespace: "test-namespace"},
			}
			if tc.nilDeployment {
				deployment = nil
			}
			_, err := ProxyConfigFromDeployment(context.Background(), deployment, tc.container, tc.selector, nil)
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("error = %v, want message containing %q", err, tc.wantErr)
			}
		})
	}
}

func TestDefaultCollectionsAreIndependent(t *testing.T) {
	t.Parallel()
	noProxy := DefaultNoProxy()
	noProxy.Insert("changed.example")
	noProxy.Delete("localhost")
	if got := DefaultNoProxy(); !got.Equal(sets.New(".cluster.local", ".svc", "127.0.0.1", "localhost")) {
		t.Errorf("modifying a returned set changed the defaults: %v", got)
	}
	labels := ComponentProxyTestLabels()
	labels["e2e-test"] = "changed"
	if got := ComponentProxyTestLabels()["e2e-test"]; got != "openshift-authentication-operator" {
		t.Errorf("modifying returned labels changed the defaults: %q", got)
	}
	config := EmptyProxyConfig()
	config.NoProxy.Insert("changed.example")
	if got := EmptyProxyConfig(); got.HasProxy() || len(got.CACertPEM) != 0 || got.NoProxy.Len() != 0 {
		t.Errorf("modifying an empty config changed subsequent configs: %v", got)
	}
}
