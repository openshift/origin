package cmdverify

import (
	"encoding/json"
	"fmt"
	"os"

	"github.com/spf13/cobra"

	"github.com/openshift-eng/openshift-tests-extension/pkg/extension"
	"github.com/openshift-eng/openshift-tests-extension/pkg/flags"
	"github.com/openshift-eng/openshift-tests-extension/pkg/ginkgo"
)

// NewVerifyCommand checks the extension's Ginkgo specs against the conventions OTE needs to run them as a
// native Ginkgo suite. It exits non-zero when any are violated, so extension repos can run it in presubmits.
func NewVerifyCommand(registry *extension.Registry) *cobra.Command {
	componentFlags := flags.NewComponentFlags()
	var output string

	cmd := &cobra.Command{
		Use:          "verify",
		Short:        "Verify the extension's Ginkgo specs follow OTE's native Ginkgo conventions",
		SilenceUsage: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			ext := registry.Get(componentFlags.Component)
			if ext == nil {
				return fmt.Errorf("couldn't find the component %q", componentFlags.Component)
			}
			violations := ginkgo.ValidateNativeConventions(ext.GetSpecs())

			switch output {
			case "json":
				if violations == nil {
					violations = []ginkgo.Violation{}
				}
				data, err := json.MarshalIndent(violations, "", "  ")
				if err != nil {
					return err
				}
				fmt.Fprintln(os.Stdout, string(data))
			case "", "text":
				for _, v := range violations {
					fmt.Fprintln(os.Stdout, v.String())
				}
			default:
				return fmt.Errorf("unsupported output %q", output)
			}

			if len(violations) > 0 {
				return fmt.Errorf("%d native Ginkgo convention violations in %s", len(violations), ext.Component.Identifier())
			}
			fmt.Fprintf(os.Stderr, "%d specs in %s follow native Ginkgo conventions\n", len(ext.GetSpecs()), ext.Component.Identifier())
			return nil
		},
	}
	componentFlags.BindFlags(cmd.Flags())
	cmd.Flags().StringVarP(&output, "output", "o", "text", "output format: text or json")
	return cmd
}
