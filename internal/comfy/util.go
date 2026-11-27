package comfy

import (
	"sort"
	"strconv"
)

// sortNodeIDs sorts node ids numerically where possible ("2" < "10"), others after them by string.
func sortNodeIDs(ids []string) {
	sort.Slice(ids, func(i, j int) bool { return LessNodeID(ids[i], ids[j]) })
}

// LessNodeID orders node ids numerically, falling back to string order (ids like "12:3" from subgraphs).
func LessNodeID(a, b string) bool {
	ai, aerr := strconv.Atoi(a)
	bi, berr := strconv.Atoi(b)
	switch {
	case aerr == nil && berr == nil:
		return ai < bi
	case aerr == nil:
		return true
	case berr == nil:
		return false
	}
	return a < b
}
