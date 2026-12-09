package roster

import "github.com/bmjdotnet/teamster/internal/store"

// IsAutoTeamName reports whether name is the harness's implicit
// "session-<prefix8>" team. It is store.IsAutoTeamName, kept here for the
// server's read-side filters; the write-side guard lives in the store.
func IsAutoTeamName(name string) bool { return store.IsAutoTeamName(name) }
