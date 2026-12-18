package ginkgo

import (
	"testing"
	"time"

	"github.com/openshift-eng/openshift-tests-extension/pkg/extension/extensiontests"

	"github.com/openshift/origin/pkg/test/extensions"
)

func TestExtensionTestSpecsToOriginTestCasesTimeouts(t *testing.T) {
	tests := []struct {
		name    string
		want    time.Duration
		wantErr bool
	}{
		{name: "[sig-x] no override", want: 0},
		{name: "[sig-x] override [Timeout:30m]", want: 30 * time.Minute},
		{name: "[sig-x] override [Timeout:90m] [Serial]", want: 90 * time.Minute},
		{name: "[sig-x] two overrides [Timeout:30m] [Timeout:1h]", wantErr: true},
		{name: "[sig-x] malformed [Timeout:30mins]", wantErr: true},
		{name: "[sig-x] zero [Timeout:0s]", wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			specs := extensions.ExtensionTestSpecs{{ExtensionTestSpec: &extensiontests.ExtensionTestSpec{Name: tt.name}}}
			got, err := extensionTestSpecsToOriginTestCases(specs)
			if (err != nil) != tt.wantErr {
				t.Fatalf("error = %v, want error: %v", err, tt.wantErr)
			}
			if err != nil {
				return
			}
			if got[0].testTimeout != tt.want {
				t.Errorf("testTimeout = %s, want %s", got[0].testTimeout, tt.want)
			}
			// run-native resolves the same timeout from the name when origin does not pass one
			if tt.want > 0 && specs[0].EffectiveTimeout(time.Minute) != tt.want {
				t.Errorf("OTE EffectiveTimeout = %s, want %s", specs[0].EffectiveTimeout(time.Minute), tt.want)
			}
		})
	}
}
