package ginkgo

import (
	"strings"

	"github.com/onsi/ginkgo/v2/types"
)

// orderedGroups returns ExtensionTestSpec.OrderedGroup for each report: the same value for every spec in one
// Ginkgo Ordered container, empty for specs in none.
//
// Ginkgo runs the specs under the outermost Ordered container as one group on one worker, but its reports
// only say whether a spec is in an Ordered container, not which. The group here is the outermost container
// holding nothing but Ordered specs. That is the Ordered container itself or one of its parents, so a group
// is never split, and at worst it also covers sibling Ordered containers whose parent holds nothing else.
// Groups are named by their full container path, so a container built by a helper called from several
// places is a different group in each.
func orderedGroups(reports []types.SpecReport) []string {
	paths := make([][]string, len(reports))
	allOrdered := map[string]bool{}
	for i, report := range reports {
		if !report.LeafNodeType.Is(types.NodeTypeIt) {
			continue
		}
		var path []string
		for _, location := range report.ContainerHierarchyLocations {
			path = append(path, location.String())
			key := strings.Join(path, " > ")
			ordered, seen := allOrdered[key]
			allOrdered[key] = (ordered || !seen) && report.IsInOrderedContainer
		}
		paths[i] = path
	}

	groups := make([]string, len(reports))
	for i, report := range reports {
		if !report.IsInOrderedContainer || !report.LeafNodeType.Is(types.NodeTypeIt) {
			continue
		}
		for depth := range paths[i] {
			if key := strings.Join(paths[i][:depth+1], " > "); allOrdered[key] {
				groups[i] = key
				break
			}
		}
	}
	return groups
}
