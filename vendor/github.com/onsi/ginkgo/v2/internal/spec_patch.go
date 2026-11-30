package internal

import (
	"slices"
	"strings"

	"github.com/onsi/ginkgo/v2/types"
)

func (s Spec) CodeLocations() []types.CodeLocation {
	return s.Nodes.CodeLocations()
}

func (s Spec) AppendText(text string) {
	s.Nodes[len(s.Nodes)-1].Text += text
}

func (s Spec) Labels() []string {
	var labels []string
	for _, n := range s.Nodes {
		labels = append(labels, n.Labels...)
	}

	return labels
}

func (s Spec) OrderedContainer() (types.OrderedContainerInfo, bool) {
	idx := s.Nodes.IndexOfFirstNodeMarkedOrdered()
	if idx < 0 {
		return types.OrderedContainerInfo{}, false
	}
	var texts []string
	for _, n := range s.Nodes[:idx+1] {
		if n.Text != "" {
			texts = append(texts, n.Text)
		}
	}
	return types.OrderedContainerInfo{
		ID:      s.Nodes[idx].ID,
		Text:    strings.Join(texts, " "),
		OptedIn: slices.Contains(s.Nodes[idx].Labels, orderedGroupLabel),
	}, true
}

// orderedGroupLabel must match ginkgo.OrderedGroupLabel (the root package imports internal, so it can't be shared).
const orderedGroupLabel = "OrderedGroup"
