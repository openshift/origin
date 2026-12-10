package helpers

import (
	"bufio"
	"context"
	"fmt"
	"net"
	"os/exec"
	"strconv"
	"strings"
	"time"

	clientv3 "go.etcd.io/etcd/client/v3"
	"go.uber.org/zap"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	restclient "k8s.io/client-go/rest"
)

type EtcdClientCreator interface {
	NewEtcdClient() (*clientv3.Client, func(), error)
	NewEtcdClientForMember(memberName string) (*clientv3.Client, func(), error)
}

type EtcdClientFactoryImpl struct {
	kubeClient kubernetes.Interface
}

func NewEtcdClientFactory(kubeClient kubernetes.Interface) *EtcdClientFactoryImpl {
	return &EtcdClientFactoryImpl{kubeClient: kubeClient}
}

func (e *EtcdClientFactoryImpl) NewEtcdClient() (*clientv3.Client, func(), error) {
	return e.NewEtcdClientWithContext(context.Background())
}

// NewEtcdClientWithContext ties the port-forward lifetime and setup to ctx.
// Call the returned cleanup function even if ctx was already cancelled.
func (e *EtcdClientFactoryImpl) NewEtcdClientWithContext(ctx context.Context) (*clientv3.Client, func(), error) {
	return e.newEtcdClientForTarget(ctx, "service/etcd")
}

func (e *EtcdClientFactoryImpl) NewEtcdClientForMember(memberName string) (*clientv3.Client, func(), error) {
	return e.newEtcdClientForTarget(context.Background(), fmt.Sprintf("pod/etcd-%v", memberName))
}

// newEtcdClientForTarget opens a local port-forward to an etcd target and
// returns a TLS-configured client plus its cleanup function.
func (e *EtcdClientFactoryImpl) newEtcdClientForTarget(parent context.Context, target string) (*clientv3.Client, func(), error) {
	ctx, cancel := context.WithCancel(parent)
	cmd := exec.CommandContext(ctx, "oc", "port-forward", target, ":2379", "-n", "openshift-etcd")

	cmdDone := func() {
		cancel()
		_ = cmd.Wait() // wait to clean up resources but ignore returned error since cancel kills the process
	}

	stdOut, err := cmd.StdoutPipe()
	if err != nil {
		cancel()
		return nil, nil, err
	}

	if err := cmd.Start(); err != nil {
		cancel()
		return nil, nil, err
	}

	startedClient := false
	defer func() {
		if !startedClient {
			cmdDone()
		}
	}()
	scanner := bufio.NewScanner(stdOut)
	if !scanner.Scan() {
		if ctx.Err() != nil {
			return nil, nil, ctx.Err()
		}
		if err := scanner.Err(); err != nil {
			return nil, nil, err
		}
		return nil, nil, fmt.Errorf("failed to scan port forward std out")
	}
	output := scanner.Text()

	endpoint, err := parsePortForwardEndpoint(output)
	if err != nil {
		return nil, nil, err
	}

	coreV1 := e.kubeClient.CoreV1()
	etcdConfigMap, err := coreV1.ConfigMaps("openshift-config").Get(ctx, "etcd-ca-bundle", metav1.GetOptions{})
	if err != nil {
		return nil, nil, err
	}
	etcdSecret, err := coreV1.Secrets("openshift-config").Get(ctx, "etcd-client", metav1.GetOptions{})
	if err != nil {
		return nil, nil, err
	}

	tlsConfig, err := restclient.TLSConfigFor(&restclient.Config{
		TLSClientConfig: restclient.TLSClientConfig{
			CertData: etcdSecret.Data[corev1.TLSCertKey],
			KeyData:  etcdSecret.Data[corev1.TLSPrivateKeyKey],
			CAData:   []byte(etcdConfigMap.Data["ca-bundle.crt"]),
		},
	})
	if err != nil {
		return nil, nil, err
	}

	etcdClient3, err := clientv3.New(clientv3.Config{
		Endpoints:   []string{"https://" + endpoint},
		DialTimeout: 30 * time.Second,
		TLS:         tlsConfig,
		Context:     ctx,
		// Membership checks report counts without exposing connection details.
		Logger: zap.NewNop(),
	})
	if err != nil {
		return nil, nil, err
	}

	done := func() {
		cmdDone()
		etcdClient3.Close() // ignore the errors
	}

	startedClient = true
	return etcdClient3, done, nil
}

// parsePortForwardEndpoint extracts an IPv4 or IPv6 loopback endpoint from
// kubectl port-forward output.
func parsePortForwardEndpoint(output string) (string, error) {
	const (
		prefix = "Forwarding from "
		suffix = " -> 2379"
	)
	if !strings.HasPrefix(output, prefix) || !strings.HasSuffix(output, suffix) {
		return "", fmt.Errorf("port forward output not in expected format")
	}

	address := strings.TrimSuffix(strings.TrimPrefix(output, prefix), suffix)
	host, port, err := net.SplitHostPort(address)
	if err != nil || host == "" {
		return "", fmt.Errorf("port forward output not in expected format")
	}
	if _, err := strconv.Atoi(port); err != nil {
		return "", fmt.Errorf("port forward output not in expected format")
	}
	return net.JoinHostPort(host, port), nil
}
