package extensions

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestVerifyNativeConventions(t *testing.T) {
	tests := []struct {
		name           string
		script         string
		wantViolations int
		wantErr        error
		wantAnyErr     bool
	}{
		{
			name:   "conforming binary",
			script: "echo 'openshift-tests unknown'; echo '[]'; echo '2 specs follow' >&2",
		},
		{
			name: "violations exit non-zero but are reported",
			script: `echo '[{"spec":"[Serial] a","location":"a.go:1","problem":"no Serial decorator"},{"problem":"BeforeSuite node"}]'
echo 'Error: 2 native Ginkgo convention violations' >&2; exit 1`,
			wantViolations: 2,
		},
		{
			name:    "binary predates verify",
			script:  `echo 'Error: unknown command "verify" for "tests-ext"' >&2; exit 1`,
			wantErr: ErrVerifyUnsupported,
		},
		{
			name:       "binary crashes",
			script:     "echo 'panic: boom' >&2; exit 2",
			wantAnyErr: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "tests-ext")
			if err := os.WriteFile(path, []byte("#!/bin/sh\n"+tt.script+"\n"), 0o755); err != nil {
				t.Fatal(err)
			}
			violations, err := (&TestBinary{binaryPath: path}).VerifyNativeConventions(context.Background())
			switch {
			case tt.wantErr != nil:
				if !errors.Is(err, tt.wantErr) {
					t.Fatalf("expected %v, got %v", tt.wantErr, err)
				}
			case tt.wantAnyErr:
				if err == nil {
					t.Fatal("expected an error")
				}
			case err != nil:
				t.Fatalf("unexpected error: %v", err)
			}
			if len(violations) != tt.wantViolations {
				t.Fatalf("expected %d violations, got %d: %v", tt.wantViolations, len(violations), violations)
			}
		})
	}
}
