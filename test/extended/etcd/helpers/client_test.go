package helpers

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"syscall"
	"testing"
	"time"
)

func TestParsePortForwardEndpoint(t *testing.T) {
	tests := []struct {
		name    string
		output  string
		want    string
		wantErr bool
	}{
		{
			name:   "IPv4 loopback",
			output: "Forwarding from 127.0.0.1:34567 -> 2379",
			want:   "127.0.0.1:34567",
		},
		{
			name:   "IPv6 loopback",
			output: "Forwarding from [::1]:34567 -> 2379",
			want:   "[::1]:34567",
		},
		{
			name:    "empty output",
			wantErr: true,
		},
		{
			name:    "unexpected forwarding prefix",
			output:  "Proxying to 127.0.0.1:34567 -> 2379",
			wantErr: true,
		},
		{
			name:    "wrong destination port",
			output:  "Forwarding from 127.0.0.1:34567 -> 2380",
			wantErr: true,
		},
		{
			name:    "missing local port",
			output:  "Forwarding from internal-host.example -> 2379",
			wantErr: true,
		},
		{
			name:    "missing host",
			output:  "Forwarding from :34567 -> 2379",
			wantErr: true,
		},
		{
			name:    "IPv6 missing brackets",
			output:  "Forwarding from ::1:34567 -> 2379",
			wantErr: true,
		},
		{
			name:    "IPv4 invalid local port",
			output:  "Forwarding from 127.0.0.1:not-a-port -> 2379",
			wantErr: true,
		},
		{
			name:    "IPv6 invalid local port",
			output:  "Forwarding from [::1]:not-a-port -> 2379",
			wantErr: true,
		},
		{
			name:    "empty local port",
			output:  "Forwarding from [::1]: -> 2379",
			wantErr: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := parsePortForwardEndpoint(tt.output)

			if (err != nil) != tt.wantErr {
				t.Fatalf("parsePortForwardEndpoint() error = %v, wantErr %t", err, tt.wantErr)
			}
			if err != nil && err.Error() != "port forward output not in expected format" {
				t.Errorf("port-forward error includes raw output: %v", err)
			}
			if got != tt.want {
				t.Errorf("parsePortForwardEndpoint() = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestEtcdPortForwardHonorsDeadline(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	if err := os.WriteFile(filepath.Join(dir, "oc"), []byte("#!/bin/sh\nexec /bin/sleep 10\n"), 0700); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
	defer cancel()
	start := time.Now()
	_, _, err := NewEtcdClientFactory(nil).NewEtcdClientWithContext(ctx)
	// A context-insensitive subprocess can still report DeadlineExceeded after it exits.
	if elapsed := time.Since(start); elapsed >= 5*time.Second {
		t.Errorf("port-forward took %s; the deadline should stop the process before its 10s sleep ends", elapsed)
	}
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("port-forward returned %v, want context deadline exceeded", err)
	}
}

func TestEtcdPortForwardReapsProcessWhenItClosesStdout(t *testing.T) {
	dir := t.TempDir()
	pidFile := filepath.Join(dir, "pid")
	t.Setenv("PORT_FORWARD_PID_FILE", pidFile)
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	fakeOC := "#!/bin/sh\nprintf '%s' \"$$\" > \"$PORT_FORWARD_PID_FILE\"\nexec 1>&-\nexec /bin/sleep 20\n"
	if err := os.WriteFile(filepath.Join(dir, "oc"), []byte(fakeOC), 0700); err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	if _, _, err := NewEtcdClientFactory(nil).NewEtcdClient(); err == nil {
		t.Fatal("expected the port-forward startup to fail without an endpoint")
	}
	// Check this before the PID probe: the process also disappears after a natural exit.
	if elapsed := time.Since(start); elapsed >= 5*time.Second {
		t.Errorf("port-forward took %s; failed startup should stop the process before its 20s sleep ends", elapsed)
	}
	data, err := os.ReadFile(pidFile)
	if err != nil {
		t.Fatal(err)
	}
	pid, err := strconv.Atoi(string(data))
	if err != nil {
		t.Fatal(err)
	}
	if err := syscall.Kill(pid, 0); err == nil {
		_ = syscall.Kill(pid, syscall.SIGKILL)
		t.Fatalf("port-forward process %d survived failed startup", pid)
	}
}
