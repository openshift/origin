package cmdrun

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/onsi/ginkgo/v2/ginkgo/command"
	"github.com/onsi/ginkgo/v2/ginkgo/run"
	ginkgotypes "github.com/onsi/ginkgo/v2/types"
	"github.com/spf13/cobra"

	"github.com/openshift-eng/openshift-tests-extension/pkg/extension"
	"github.com/openshift-eng/openshift-tests-extension/pkg/extension/extensiontests"
	"github.com/openshift-eng/openshift-tests-extension/pkg/flags"
	otegingko "github.com/openshift-eng/openshift-tests-extension/pkg/ginkgo"
)

// NewNativeCommands returns run-native and the two hidden commands it runs: the embedded ginkgo CLI and
// the test binary entrypoint the CLI runs.
func NewNativeCommands(registry *extension.Registry) []*cobra.Command {
	return []*cobra.Command{
		NewRunNativeCommand(registry),
		newGinkgoCommand(),
		newGinkgoSuiteCommand(registry),
	}
}

// NewRunNativeCommand runs many tests in one ordinary Ginkgo run (the ginkgo CLI with this binary as a
// precompiled suite) rather than one process per test, giving tests native Ginkgo semantics such as
// Ordered containers with BeforeAll/AfterAll.
func NewRunNativeCommand(registry *extension.Registry) *cobra.Command {
	opts := struct {
		componentFlags *flags.ComponentFlags
		nameFlags      *flags.NamesFlags
		outputFlags    *flags.OutputFlags
		namesFile      string
		native         otegingko.NativeOptions
	}{
		componentFlags: flags.NewComponentFlags(),
		nameFlags:      flags.NewNamesFlags(),
		outputFlags:    flags.NewOutputFlags(),
		native: otegingko.NativeOptions{
			Procs:              10,
			DefaultSpecTimeout: 15 * time.Minute,
		},
	}

	cmd := &cobra.Command{
		Use:          "run-native [-n NAME...] [--label-filter EXPR]",
		Short:        "Runs tests in a single native Ginkgo run (supports Ordered/BeforeAll)",
		SilenceUsage: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			ext := registry.Get(opts.componentFlags.Component)
			if ext == nil {
				return fmt.Errorf("component not found: %s", opts.componentFlags.Component)
			}
			opts.native.Component = opts.componentFlags.Component

			names := append(opts.nameFlags.Names, args...)
			var input *os.File
			if opts.namesFile != "" {
				f, err := os.Open(opts.namesFile)
				if err != nil {
					return err
				}
				defer f.Close()
				input = f
			} else if info, err := os.Stdin.Stat(); err == nil && info.Mode()&os.ModeCharDevice == 0 {
				input = os.Stdin
			}
			if input != nil {
				fileNames, timeouts, err := otegingko.ReadTestNames(input)
				if err != nil {
					return fmt.Errorf("reading test names: %w", err)
				}
				names = append(names, fileNames...)
				opts.native.SpecTimeouts = timeouts
			}

			specs := ext.GetSpecs()
			if len(names) > 0 {
				var err error
				if specs, err = ext.FindSpecsByName(names...); err != nil {
					return err
				}
			} else if opts.native.LabelFilter == "" {
				return fmt.Errorf("must specify tests by name or with --label-filter")
			}
			specs, err := otegingko.FilterByGinkgoLabels(specs, opts.native.LabelFilter)
			if err != nil {
				return err
			}

			ctx, cancel := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
			defer cancel()

			w, err := extensiontests.NewJSONResultWriter(os.Stdout, extensiontests.ResultFormat(opts.outputFlags.Output))
			if err != nil {
				return err
			}
			defer w.Flush()
			runErr := otegingko.RunNative(ctx, specs, opts.native, w, os.Stderr)
			if ctx.Err() != nil {
				return errors.Join(runErr, errors.New("interrupted"))
			}
			return runErr
		},
	}
	opts.componentFlags.BindFlags(cmd.Flags())
	opts.nameFlags.BindFlags(cmd.Flags())
	opts.outputFlags.BindFlags(cmd.Flags())
	cmd.Flags().StringVar(&opts.namesFile, "names-file", "", "file containing test names, one per line, each optionally followed by a tab and a timeout overriding the test's own")
	cmd.Flags().StringVar(&opts.native.LabelFilter, "label-filter", "", "Ginkgo label filter selecting the tests to run")
	cmd.Flags().IntVar(&opts.native.Procs, "procs", opts.native.Procs, "number of parallel ginkgo worker processes")
	cmd.Flags().Int64Var(&opts.native.Seed, "seed", 0, "randomization seed (0 picks one)")
	cmd.Flags().DurationVar(&opts.native.DefaultSpecTimeout, "spec-timeout", opts.native.DefaultSpecTimeout, "default per-spec timeout")
	cmd.Flags().IntVar(&opts.native.FlakeAttempts, "flake-attempts", 0, "ginkgo flake attempts for each spec")
	return cmd
}

// newGinkgoCommand embeds the stock ginkgo CLI's run command.
func newGinkgoCommand() *cobra.Command {
	return &cobra.Command{
		Use:                "ginkgo",
		Short:              "The ginkgo CLI (run command only), used by run-native",
		Hidden:             true,
		DisableFlagParsing: true,
		Run: func(cmd *cobra.Command, args []string) {
			runCommand := run.BuildRunCommand()
			command.Program{
				Name:           "ginkgo",
				Heading:        fmt.Sprintf("Ginkgo Version %s", ginkgotypes.VERSION),
				Commands:       []command.Command{runCommand},
				DefaultCommand: runCommand,
			}.RunAndExit(append([]string{"ginkgo"}, args...))
		},
	}
}

// newGinkgoSuiteCommand is the entrypoint the ginkgo CLI runs, as it would a compiled Ginkgo test binary.
func newGinkgoSuiteCommand(registry *extension.Registry) *cobra.Command {
	return &cobra.Command{
		Use:                "ginkgo-suite",
		Short:              "Runs as a compiled Ginkgo test suite under the ginkgo CLI, used by run-native",
		Hidden:             true,
		DisableFlagParsing: true,
		SilenceUsage:       true,
		RunE: func(cmd *cobra.Command, args []string) error {
			component := ""
			var rest []string
			for _, arg := range args {
				if v, ok := strings.CutPrefix(arg, "--component="); ok {
					component = v
					continue
				}
				rest = append(rest, arg)
			}
			ext := registry.Get(component)
			if ext == nil {
				return fmt.Errorf("component not found: %s", component)
			}
			return otegingko.RunNativeSuite(ext.GetSpecs(), rest)
		},
	}
}
