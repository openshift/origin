package internal

import (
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

func (s Spec) OrderedGroup() (types.OrderedGroupInfo, bool) {
	idx := s.Nodes.IndexOfFirstNodeMarkedOrdered()
	if idx < 0 || !s.Nodes[idx].MarkedOrderedGroup {
		return types.OrderedGroupInfo{}, false
	}
	var texts []string
	for _, n := range s.Nodes[:idx+1] {
		if n.Text != "" {
			texts = append(texts, n.Text)
		}
	}
	return types.OrderedGroupInfo{
		ID:   s.Nodes[idx].CodeLocation.String(),
		Text: strings.Join(texts, " "),
	}, true
}
