#!/usr/bin/env bash
# Runs the mod's unit tests (waker + context reporter; claude plugin test) against skel/lib/plugin/hooks/register.ts
# in a scratch copy, so the test file never ships inside the plugin.
# WAKER_MOD_UNDER_TEST overrides the register.ts under test (used to prove the tests go red on a mutant).
# Needs a Claude Code with the mod API (2.1.319+); no network, no model calls, no login.
set -euo pipefail
HERE="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
PLUGIN="$HERE/../skel/lib/plugin"
REG="${WAKER_MOD_UNDER_TEST:-$PLUGIN/hooks/register.ts}"
CLAUDE_BIN="${CLAUDE_BIN:-claude}"
[[ -f "$REG" ]] || { echo "FAIL: register.ts not found: $REG" >&2; exit 2; }
TMP="$(mktemp -d "${TMPDIR:-/tmp}/waker-mod-test.XXXXXX")"
trap 'rm -rf "$TMP"' EXIT
mkdir -p "$TMP/p/hooks" "$TMP/p/.claude-plugin" "$TMP/home"
cp "$PLUGIN/.claude-plugin/plugin.json" "$TMP/p/.claude-plugin/plugin.json"
cp "$PLUGIN/hooks/hooks.json" "$TMP/p/hooks/hooks.json"
cp "$REG" "$TMP/p/hooks/register.ts"
cp "$HERE"/waker-mod/*.test.ts "$TMP/p/hooks/"
HOME="$TMP/home" "$CLAUDE_BIN" plugin test "$TMP/p"
