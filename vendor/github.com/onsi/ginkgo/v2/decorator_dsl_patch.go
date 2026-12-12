package ginkgo

import "github.com/onsi/ginkgo/v2/internal"

// OrderedGroupLabel marks the outermost Ordered container of a group.
const OrderedGroupLabel = internal.OrderedGroupLabel

// OrderedGroup marks an Ordered container whose specs openshift-tests runs as one unit:
// in one process, in definition order, sharing BeforeAll/AfterAll.
// It must decorate the outermost Ordered container. Note the call: g.OrderedGroup(), not g.OrderedGroup.
func OrderedGroup() []any { return []any{Ordered, Label(OrderedGroupLabel)} }
