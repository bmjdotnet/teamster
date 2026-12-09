package codexconfig

import (
	"os"
	"path/filepath"
	"strings"

	"github.com/bmjdotnet/teamster/internal/toolgrants"
)

// DefaultConfigPath returns the config.toml path Codex reads by default:
// $CODEX_HOME/config.toml when CODEX_HOME is set, else ~/.codex/config.toml
// under home. Mirrors Codex's own resolution (verified live, 2026-07-07,
// codex 0.137.0).
func DefaultConfigPath(home string) string {
	if codexHome := os.Getenv("CODEX_HOME"); codexHome != "" {
		return filepath.Join(codexHome, "config.toml")
	}
	return filepath.Join(home, ".codex", "config.toml")
}

// TeamsterMCPServerSpecs builds the [mcp_servers.*] tables Teamster
// registers with Codex: one per server in toolgrants.CodexServers. All carry
// default_tools_approval_mode="approve", the verified fix for codex exec's
// silent-cancel-without-a-TTY behavior, so no call prompts.
//
// activity, wms, roster and health run as their stdio binaries under
// basedir/bin with an explicit env block. Each of those binaries identifies
// a Codex caller from the x-codex-turn-metadata.session_id Codex sends on
// every tools/call (TEAMSTER_RUNTIME=codex covers the rest). The mailbox
// has no stdio binary; it is registered over HTTP at hookd's /mcp/mailbox,
// derived from hookServerURL. hookd passes Codex's turn metadata through to
// the mailbox package, which resolves the session from it the same way.
// With hookServerURL empty there is no hookd to reach, so the mailbox is
// left out.
//
// storeDSN, hookServerURL, and host are the values the installer already
// computes for the Claude Code registration; any left empty is omitted
// from the rendered env table rather than written as "".
func TeamsterMCPServerSpecs(basedir, storeDSN, hookServerURL, host string) []MCPServerSpec {
	env := map[string]string{"TEAMSTER_RUNTIME": "codex"}
	if storeDSN != "" {
		env["TEAMSTER_STORE_DSN"] = storeDSN
	}
	if hookServerURL != "" {
		env["TEAMSTER_HOOK_SERVER_URL"] = hookServerURL
	}
	if host != "" {
		env["TEAMSTER_HOST"] = host
	}

	var specs []MCPServerSpec
	for _, id := range toolgrants.CodexServers {
		if id == "mailbox" {
			if hookServerURL == "" {
				continue
			}
			base := strings.TrimSuffix(strings.TrimRight(hookServerURL, "/"), "/event")
			specs = append(specs, MCPServerSpec{
				ID:                       id,
				URL:                      base + "/mcp/mailbox",
				DefaultToolsApprovalMode: "approve",
			})
			continue
		}
		specs = append(specs, MCPServerSpec{
			ID:                       id,
			Command:                  filepath.Join(basedir, "bin", id+"-mcp"),
			DefaultToolsApprovalMode: "approve",
			Env:                      copyEnv(env),
		})
	}
	return specs
}

// copyEnv gives each spec its own map — MCPServerSpec.Env is a plain map
// field with no ownership contract, so two specs must never share the same
// backing map even though they start out identical.
func copyEnv(env map[string]string) map[string]string {
	out := make(map[string]string, len(env))
	for k, v := range env {
		out[k] = v
	}
	return out
}
