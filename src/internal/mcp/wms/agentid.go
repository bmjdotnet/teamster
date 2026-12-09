package wms

import "strings"

// canonicalAgentID is the form workunits.agent_id holds for a teammate: the
// spawn name hookd injects as _meta.agent_name, case preserved, with no "@"
// (the roster's display form) and no surrounding space. A lead passing the
// display form "@PizzaDude" to createWorkUnit or assignWorkUnit must store the
// same key the teammate's own claim and deliver present.
func canonicalAgentID(s string) string {
	return strings.TrimPrefix(strings.TrimSpace(s), "@")
}

// sameAgent compares two agent ids the way the mailbox and MySQL's default
// collation already do: ignoring the "@" display prefix and case. It also
// accepts rows stored in the display form before canonicalAgentID existed.
func sameAgent(a, b string) bool {
	return strings.EqualFold(canonicalAgentID(a), canonicalAgentID(b))
}
