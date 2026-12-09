package lineage

// Root returns the id of the lineage root reached by following parent links
// from start. parent(id) reports id's parent id and whether that parent is
// resolvable; (_, false) means id has no parent or its parent_ref points at a
// row that is not there. This is the single walk behind both the hub's
// session_root stamp and ctop's client-side grouping, so the two cannot
// diverge:
//
//   - no parent: start itself
//   - broken chain: the last resolvable row
//   - cycle: start itself (the row stays in its own session)
//   - longer than MaxHops: the row reached after MaxHops hops
func Root(start string, parent func(id string) (string, bool)) string {
	cur := start
	visited := map[string]bool{start: true}
	for hop := 0; hop < MaxHops; hop++ {
		p, ok := parent(cur)
		if !ok {
			break
		}
		if visited[p] {
			return start
		}
		visited[p] = true
		cur = p
	}
	return cur
}
