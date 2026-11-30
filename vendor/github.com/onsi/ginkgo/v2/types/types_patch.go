package types

// OrderedGroupInfo identifies the OrderedGroup container a spec belongs to.
type OrderedGroupInfo struct {
	// ID is the code location (file:line) of the container, unique and stable across processes of the same binary.
	ID string
	// Text is the concatenated container texts down to the OrderedGroup container.
	Text string
}

type TestSpec interface {
	// OrderedGroup returns the group info and true when the spec lives in a container marked with OrderedGroup.
	OrderedGroup() (OrderedGroupInfo, bool)
	CodeLocations() []CodeLocation
	Text() string
	AppendText(text string)
	Labels() []string
}
