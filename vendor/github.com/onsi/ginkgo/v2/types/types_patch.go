package types

type TestSpec interface {
	CodeLocations() []CodeLocation
	LeafCodeLocation() CodeLocation
	Text() string
	AppendText(text string)
	Labels() []string
}
