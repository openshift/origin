package cmdrun

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/spf13/cobra"

	"github.com/openshift-eng/openshift-tests-extension/pkg/extension"
	"github.com/openshift-eng/openshift-tests-extension/pkg/extension/extensiontests"
	"github.com/openshift-eng/openshift-tests-extension/pkg/flags"
	otegingko "github.com/openshift-eng/openshift-tests-extension/pkg/ginkgo"
)

// NewRunNativeCommand runs many tests through one invocation of Ginkgo, using Ginkgo's own parallel
// protocol, rather than one process per test. This gives tests native Ginkgo semantics such as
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
		Use:          "run-native [-n NAME...]",
		Short:        "Runs tests by name in a single native Ginkgo invocation (supports Ordered/BeforeAll)",
		SilenceUsage: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			ext := registry.Get(opts.componentFlags.Component)
			if ext == nil {
				return fmt.Errorf("component not found: %s", opts.componentFlags.Component)
			}
			opts.native.Component = opts.componentFlags.Component

			names := append(opts.nameFlags.Names, args...)
			if opts.namesFile != "" {
				f, err := os.Open(opts.namesFile)
				if err != nil {
					return err
				}
				names = append(names, readLines(f)...)
				f.Close()
			} else if info, err := os.Stdin.Stat(); err == nil && info.Mode()&os.ModeCharDevice == 0 {
				names = append(names, readLines(os.Stdin)...)
			}
			if len(names) == 0 {
				return fmt.Errorf("must specify at least one test")
			}
			specs, err := ext.FindSpecsByName(names...)
			if err != nil {
				return err
			}

			if opts.native.WorkerTotal > 0 {
				// Ginkgo's interrupt handler owns signals in worker processes.
				return otegingko.RunNativeWorker(specs, opts.native)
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
	cmd.Flags().StringVar(&opts.namesFile, "names-file", "", "file containing test names, one per line")
	cmd.Flags().IntVar(&opts.native.Procs, "procs", opts.native.Procs, "number of parallel ginkgo worker processes")
	cmd.Flags().Int64Var(&opts.native.Seed, "seed", 0, "randomization seed (0 picks one)")
	cmd.Flags().DurationVar(&opts.native.DefaultSpecTimeout, "spec-timeout", opts.native.DefaultSpecTimeout, "default per-spec timeout")
	cmd.Flags().IntVar(&opts.native.FlakeAttempts, "flake-attempts", 0, "ginkgo flake attempts for each spec")
	cmd.Flags().IntVar(&opts.native.WorkerProcess, "worker-process", 0, "internal: ginkgo parallel process number")
	cmd.Flags().IntVar(&opts.native.WorkerTotal, "worker-total", 0, "internal: ginkgo parallel total")
	cmd.Flags().StringVar(&opts.native.WorkerHost, "worker-host", "", "internal: ginkgo parallel server address")
	for _, f := range []string{"worker-process", "worker-total", "worker-host"} {
		_ = cmd.Flags().MarkHidden(f)
	}
	return cmd
}

func readLines(f *os.File) []string {
	var lines []string
	scanner := bufio.NewScanner(f)
	scanner.Buffer(make([]byte, 1024*1024), 1024*1024)
	for scanner.Scan() {
		if line := scanner.Text(); line != "" {
			lines = append(lines, line)
		}
	}
	return lines
}
