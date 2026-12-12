package internal

import (
	"slices"
	"strings"

	"github.com/onsi/ginkgo/v2/types"
)

// OrderedGroupLabel marks the outermost Ordered container of a group. It is re-exported as ginkgo.OrderedGroupLabel.
const OrderedGroupLabel = "OrderedGroup"

func (s Spec) CodeLocations() []types.CodeLocation {
	return s.Nodes.CodeLocations()
}

func (s Spec) LeafNodeLocation() types.CodeLocation {
	return s.FirstNodeWithType(types.NodeTypeIt).CodeLocation
}

func (s Spec) AppendText(text string) {
	for i := range s.Nodes {
		if s.Nodes[i].NodeType == types.NodeTypeIt {
			s.Nodes[i].Text += text
			return
		}
	}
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
		ID:                 s.Nodes[idx].ID,
		Text:               strings.Join(texts, " "),
		MarkedOrderedGroup: slices.Contains(s.Nodes[idx].Labels, OrderedGroupLabel),
	}, true
}
