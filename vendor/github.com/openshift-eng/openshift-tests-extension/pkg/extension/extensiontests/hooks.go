package extensiontests

// These expose the registered hooks to runners that don't go through ExtensionTestSpecs.Run,
// e.g. the native Ginkgo runner which executes many specs inside a single Ginkgo invocation.

// RunBeforeAllHooks runs every registered BeforeAll hook once in this process.
func (specs ExtensionTestSpecs) RunBeforeAllHooks() {
	for _, spec := range specs {
		for _, task := range spec.beforeAll {
			task.Run()
		}
	}
}

// RunAfterAllHooks runs every registered AfterAll hook once in this process.
func (specs ExtensionTestSpecs) RunAfterAllHooks() {
	for _, spec := range specs {
		for _, task := range spec.afterAll {
			task.Run()
		}
	}
}

// RunBeforeEachHooks runs the spec's BeforeEach hooks.
func (spec *ExtensionTestSpec) RunBeforeEachHooks() {
	for _, task := range spec.beforeEach {
		task.Run(*spec)
	}
}

// RunAfterEachHooks runs the spec's AfterEach hooks against its result.
func (spec *ExtensionTestSpec) RunAfterEachHooks(res *ExtensionTestResult) {
	for _, task := range spec.afterEach {
		task.Run(res)
	}
}
