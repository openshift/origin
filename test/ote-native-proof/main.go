// Command ote-native-proof is a cluster-free OTE extension used to prove that Ginkgo specs can run
// natively (many specs per process, Ginkgo's parallel protocol) with Ordered/BeforeAll support.
// Every interesting event is appended to $PROOF_LOG with the pid that ran it.
package main

import (
	"errors"
	"fmt"
	"os"
	"time"

	g "github.com/onsi/ginkgo/v2"
	o "github.com/onsi/gomega"
	"github.com/spf13/cobra"

	"github.com/openshift-eng/openshift-tests-extension/pkg/cmd/cmdinfo"
	"github.com/openshift-eng/openshift-tests-extension/pkg/cmd/cmdlist"
	"github.com/openshift-eng/openshift-tests-extension/pkg/cmd/cmdrun"
	"github.com/openshift-eng/openshift-tests-extension/pkg/cmd/cmdverify"
	"github.com/openshift-eng/openshift-tests-extension/pkg/extension"
	otegingko "github.com/openshift-eng/openshift-tests-extension/pkg/ginkgo"
)

func event(format string, args ...any) {
	path := os.Getenv("PROOF_LOG")
	if path == "" {
		return
	}
	f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0644)
	if err != nil {
		panic(err)
	}
	_, writeErr := fmt.Fprintf(f, "%s pid=%d %s\n", time.Now().Format("15:04:05.000"), os.Getpid(), fmt.Sprintf(format, args...))
	// a missing event would make the proof misleading, so fail loudly
	if err := errors.Join(writeErr, f.Close()); err != nil {
		panic(fmt.Sprintf("recording proof event: %v", err))
	}
}

var _ = g.Describe("[sig-proof] expensive shared setup", g.Label("sig-proof"), g.Ordered, func() {
	var cluster string

	g.BeforeAll(func() {
		event("BeforeAll: creating expensive fixture")
		time.Sleep(2 * time.Second)
		cluster = "ready"
	})

	g.AfterAll(func() {
		event("AfterAll: tearing down expensive fixture")
	})

	for i := 1; i <= 3; i++ {
		g.It(fmt.Sprintf("step %d uses the fixture", i), func() {
			event("ordered step %d", i)
			if os.Getenv("PROOF_FAIL_STEP") == fmt.Sprint(i) {
				g.Fail("step failed")
			}
			o.Expect(cluster).To(o.Equal("ready"))
		})
	}
})

// Ordered containers in the shapes orchestrators must group correctly: nested beside other specs, built by a
// helper used in two places, and wrapped by a container holding nothing else.
var _ = g.Describe("[sig-proof] grouping", g.Label("sig-proof"), func() {
	g.Context("first", g.Ordered, func() {
		g.It("a", func() {})
		g.It("b", func() {})
	})
	g.Context("second", g.Ordered, func() {
		g.It("a", func() {})
	})
	g.It("unordered", func() {})
	g.Context("helper one", func() { orderedHelper() })
	g.Context("helper two", func() { orderedHelper() })
	g.Context("wrapper", func() {
		g.Context("inner one", g.Ordered, func() { g.It("a", func() {}) })
		g.Context("inner two", g.Ordered, func() { g.It("a", func() {}) })
	})
})

func orderedHelper() {
	g.Context("built by a helper", g.Ordered, func() {
		g.It("a", func() {})
		g.It("b", func() {})
	})
}

var _ = g.Describe("[sig-proof] parallel work", g.Label("sig-proof"), func() {
	for i := 1; i <= 8; i++ {
		g.It(fmt.Sprintf("independent test %d", i), func() {
			event("parallel %d start", i)
			time.Sleep(time.Second)
			event("parallel %d end", i)
		})
	}
})

var _ = g.Describe("[sig-proof] exclusive [Serial]", g.Label("Serial", "sig-proof"), g.Serial, func() {
	g.It("runs alone", func() {
		event("serial start")
		time.Sleep(500 * time.Millisecond)
		event("serial end")
	})
})

var _ = g.Describe("[sig-proof] outcomes", g.Label("sig-proof"), func() {
	g.It("fails", func() {
		o.Expect(1).To(o.Equal(2))
	})
	g.It("skips", func() {
		g.Skip("not applicable here")
	})
	g.It("prints output", func() {
		fmt.Println("stdout from inside a spec")
		g.GinkgoWriter.Println("ginkgo writer from inside a spec")
	})
	g.It("hangs forever [Timeout:3s]", func() {
		event("hang start")
		time.Sleep(time.Hour)
	})
	g.It("runs after a hang on the same worker", func() {
		event("post-hang spec")
	})
	g.It("crashes its worker when PROOF_CRASH is set", func() {
		if os.Getenv("PROOF_CRASH") != "" {
			event("crashing worker")
			os.Exit(3)
		}
	})
})

// Timeouts are per attempt of a spec, cover its setup as well as its body, and fail the spec even if it
// returns once its context ends; cleanup still runs afterwards.
var _ = g.Describe("[sig-proof] timeouts", g.Label("sig-proof"), func() {
	g.It("ignores its context past its deadline [Timeout:300ms]", func() {
		time.Sleep(time.Second)
	})
	g.It("returns as soon as its context ends [Timeout:300ms]", func(ctx g.SpecContext) {
		<-ctx.Done()
	})
	g.It("finishes within its deadline [Timeout:5s]", func() {
		time.Sleep(100 * time.Millisecond)
	})
	g.Context("with slow setup", func() {
		g.BeforeEach(func() {
			time.Sleep(600 * time.Millisecond)
		})
		g.It("exceeds its deadline only with setup included [Timeout:1s]", func() {
			time.Sleep(600 * time.Millisecond)
		})
	})
	g.Context("with cleanup", func() {
		g.AfterEach(func() {
			event("cleanup after timeout")
		})
		g.It("still cleans up after its deadline [Timeout:300ms]", func() {
			time.Sleep(time.Second)
		})
	})
})

func main() {
	registry := extension.NewRegistry()
	ext := extension.NewExtension("openshift", "payload", "native-proof")

	specs, err := otegingko.BuildExtensionTestSpecsFromOpenShiftGinkgoSuite()
	if err != nil {
		panic(err)
	}
	specs.AddBeforeAll(func() { event("OTE BeforeAll hook (per-process framework init)") })
	specs.AddAfterAll(func() {
		switch {
		case os.Getenv("PROOF_TEARDOWN_PANIC") != "":
			panic("cleanup failed")
		case os.Getenv("PROOF_TEARDOWN_EXIT") != "":
			// e.g. a library calling os.Exit, after this worker's specs already reported
			os.Exit(0)
		}
	})
	ext.AddSpecs(specs)
	registry.Register(ext)

	root := &cobra.Command{Use: "ote-native-proof"}
	root.AddCommand(
		cmdinfo.NewInfoCommand(registry),
		cmdlist.NewListCommand(registry),
		cmdrun.NewRunTestCommand(registry),
	)
	root.AddCommand(cmdrun.NewNativeCommands(registry)...)
	root.AddCommand(cmdverify.NewVerifyCommand(registry))
	if err := root.Execute(); err != nil {
		os.Exit(1)
	}
}
