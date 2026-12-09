// Package lineage holds the constants the server-side root resolver
// (internal/roster) and the ctop client-side resolver must share. It is a
// leaf package so the DB-free ctop client can import it without pulling in
// internal/store.
package lineage

// MaxHops caps the parent_ref walk to a lineage root. Real fleets nest
// lead -> teammate -> subagent, so the cap only ever trips on a cycle.
const MaxHops = 16
