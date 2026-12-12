package types

// OrderedContainerInfo describes the outermost Ordered container a spec belongs to.
type OrderedContainerInfo struct {
	// ID is the container's node ID. It is unique within one suite, even for containers declared
	// from the same helper function, but meaningful only within one listing of one binary.
	ID uint
	// Text is the concatenated container texts down to the container.
	Text string
	// MarkedOrderedGroup is true when the container itself is decorated with OrderedGroup.
	// Labels inherited from enclosing containers do not count.
	MarkedOrderedGroup bool
}

type TestSpec interface {
	// OrderedContainer returns info about the outermost Ordered container of the spec,
	// and false when the spec is not in an Ordered container.
	OrderedContainer() (OrderedContainerInfo, bool)
	// LeafNodeLocation returns the source location Ginkgo records for the spec's It node.
	LeafNodeLocation() CodeLocation
	CodeLocations() []CodeLocation
	Text() string
	AppendText(text string)
	Labels() []string
}
