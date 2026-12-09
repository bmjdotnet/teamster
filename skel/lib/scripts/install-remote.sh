#!/usr/bin/env bash
# install-remote.sh — install Teamster remote client on another host.
# Lives at $BASEDIR/lib/scripts/install-remote.sh; invoked via
# `teamster install-remote` (Go wrapper sets TEAMSTER_BASEDIR).
set -euo pipefail

BASEDIR="${TEAMSTER_BASEDIR:-$(cd "$(dirname "$0")/../.." && pwd)}"

usage() {
    cat <<EOF
Usage: $0 user@host [--server host:port] [--codex-mode install|none] [--dry-run]
       [--target-os auto|posix|windows] [--remote-basedir DIR]
       $0 --emit-bundle FILE.zip [--server host:port] [--codex-mode install|none]

Install the Teamster remote client on a host that will participate in an
agent fabric. The remote needs python3 and the claude CLI already installed.

Arguments:
  user@host              SSH target (standard user@host form). The user
                         determines where ~/teamster/ lands on the remote.

Options:
  --server host:port     Hub address the remote will report events to.
                         Default: resolved from TEAMSTER_HOOK_SERVER_URL in
                         ~/.claude/settings.json on the local hub.
  --codex-mode MODE      Codex CLI wiring on the remote: "install" force-wires
                         and hard-fails if codex isn't on the remote's PATH;
                         "none" skips Codex wiring even if codex is present.
                         Default (unset): auto-detect — wire it if codex is
                         found on PATH, skip silently otherwise. Mirrors the
                         hub installer's --codex-mode flag.
  --dry-run              Print what would be done without executing anything.
                         The SSH pre-flight check is skipped in dry-run mode.
  --target-os OS         Remote operating system: auto (default), posix, or
                         windows. auto assumes POSIX when the SSH pre-flight
                         ('true') succeeds and otherwise asks the host
                         'cmd.exe /c ver' to recognise Windows. A Windows target
                         needs the py launcher with CPython 3.11+; it is staged
                         with tar.exe and configured by remote-setup.py. In
                         --dry-run, auto cannot probe and assumes posix.
  --remote-basedir DIR   Windows only: install under DIR instead of
                         %USERPROFILE%\teamster (needed when the user profile
                         path contains a space).
  --emit-bundle FILE.zip Write a self-contained Windows bundle (payload,
                         setup-config.json, README.txt) for the operator to
                         copy to a Windows host and run by hand. Contacts no
                         host; user@host is not needed.
  -h, --help             Show this help and exit.

What it does (5 steps):
  1. Pre-flight: verifies SSH access with key auth (BatchMode).
  2. Probe:      confirms python3 and claude CLI are on PATH on the remote.
  3. Stage:      builds a tarball of the hook client and plugin, ships it,
                 extracts it to ~/teamster/ on the remote.
  4. Configure:  runs remote-setup.sh on the remote to merge settings.json,
                 register MCPs, install the plugin, update CLAUDE.md, and
                 (auto-detected or forced) wire Codex CLI support.
  5. Verify:     emits an install-verify event to confirm the pipeline works.

Examples:
  $0 alice@build-host
  $0 alice@build-host --server hub.example.com:9125
  $0 alice@build-host --server hub.example.com:9125 --dry-run
  $0 alice@build-host --codex-mode install
  $0 bob@win-box --target-os windows
  $0 --emit-bundle teamster-windows.zip --server hub.example.com:9125

The remote must have key-based SSH access configured. Use ssh-copy-id if the
pre-flight check fails with an auth error.
EOF
    exit 0
}

usage_error() {
    echo "Usage: $0 user@host [--server host:port] [--codex-mode install|none] [--dry-run] [--target-os auto|posix|windows]"
    echo "       $0 --emit-bundle FILE.zip [--server host:port] [--codex-mode install|none]"
    echo "Run '$0 --help' for full usage."
    exit 1
}

die() { echo "ERROR: $*" >&2; exit 1; }

# Every ssh/scp in this script runs non-interactively: Step 0 proves key auth with
# BatchMode, and a later call must fail loudly rather than stop at a hidden
# password or passphrase prompt if the agent or key goes away mid-run.
ssh() { command ssh -o BatchMode=yes "$@"; }
scp() { command scp -o BatchMode=yes "$@"; }

[[ $# -lt 1 ]] && usage_error
[[ "$1" == "-h" || "$1" == "--help" ]] && usage

TARGET=""
if [[ "$1" != --* ]]; then
    TARGET="$1"
    shift
fi

SERVER=""
DRY_RUN=0
CODEX_MODE="auto"
TARGET_OS="auto"
EMIT_BUNDLE=""
REMOTE_BASEDIR=""

while [[ $# -gt 0 ]]; do
    case "$1" in
        --server)      SERVER="$2"; shift 2 ;;
        --codex-mode)  CODEX_MODE="$2"; shift 2 ;;
        --dry-run)     DRY_RUN=1; shift ;;
        --target-os)   TARGET_OS="$2"; shift 2 ;;
        --emit-bundle) EMIT_BUNDLE="$2"; shift 2 ;;
        --remote-basedir) REMOTE_BASEDIR="$2"; shift 2 ;;
        -h|--help)     usage ;;
        *)             echo "Unknown option: $1"; usage_error ;;
    esac
done

case "$CODEX_MODE" in
    auto|install|none) ;;
    *) die "--codex-mode must be one of: install, none (got: $CODEX_MODE)" ;;
esac

while [[ "$REMOTE_BASEDIR" == *\\ || "$REMOTE_BASEDIR" == */ ]]; do
    REMOTE_BASEDIR="${REMOTE_BASEDIR%?}"
done
[[ "$REMOTE_BASEDIR" == *\"* ]] && die "--remote-basedir must not contain a double quote"
case "$TARGET_OS" in
    auto|posix|windows) ;;
    *) die "--target-os must be one of: auto, posix, windows (got: $TARGET_OS)" ;;
esac
if [[ -n "$EMIT_BUNDLE" ]]; then
    [[ "$TARGET_OS" == "posix" ]] && die "--emit-bundle builds a Windows bundle; it cannot be combined with --target-os posix"
    TARGET_OS="windows"
    [[ -n "$REMOTE_BASEDIR" ]] && die "--remote-basedir has no effect with --emit-bundle; pass --basedir to remote-setup.py by hand"
elif [[ -z "$TARGET" ]]; then
    usage_error
fi

# Resolve server address from local settings.json when --server was not given.
if [[ -z "$SERVER" ]]; then
    SETTINGS="$HOME/.claude/settings.json"
    SERVER=$(python3 - "$SETTINGS" <<'PYEOF'
import json, sys
path = sys.argv[1]
try:
    s = json.load(open(path))
    url = s.get('env', {}).get('TEAMSTER_HOOK_SERVER_URL', '')
    if not url:
        sys.exit(1)
    # strip http(s):// prefix then take host:port before any path
    import re
    m = re.match(r'^https?://([^/]+)', url)
    if not m:
        sys.exit(1)
    print(m.group(1))
except Exception:
    sys.exit(1)
PYEOF
    ) || die "cannot resolve hub address: TEAMSTER_HOOK_SERVER_URL not found in $HOME/.claude/settings.json
  Either run 'install.sh' on this hub first, or pass --server host:port explicitly."
fi

# Probe this hub's own teamster.yaml for OTEL-codex wiring (best-effort,
# read-only, LOCAL to the hub — never touches the remote). Codex OTEL from
# remotes is in scope (operator decision). The remote exports to
# <hub host>:otelcol.codex_http_port, so it needs a collector listening there:
#   install   the hub runs its own otelcol with the dedicated otlp/codex
#             receiver, so forward the port.
#   managed   an operator-owned collector (operator ruling 2026-12-05): forward
#             the same port. Teamster does not own that collector's config, so
#             it must expose an otlp/codex receiver on the port; the hub checks
#             that something answers there and warns if not.
#   external  the yaml records no endpoint for a Codex receiver, so there is
#             nothing to point a remote at: not forwarded.
#   none      no collector: not forwarded.
# Same reasoning as the hub-local wireCodex() gate on otelCodexHTTPPort != 0,
# which stays install-only because only install writes the receiver. Mirrors the minimal
# indentation-based YAML reader codex-hook.py already uses for hookd.port —
# no YAML dependency, understands only the flat two-space-indented shape
# gopkg.in/yaml.v3 actually produces for FileConfig.
OTEL_CODEX_PORT=""
OTEL_ENVIRONMENT=""
_TEAMSTER_YAML="$BASEDIR/etc/teamster.yaml"
if [[ -f "$_TEAMSTER_YAML" ]]; then
    _yaml_probe_out=$(python3 - "$_TEAMSTER_YAML" <<'PYEOF'
import sys

def _top_level(lines, key):
    for raw in lines:
        line = raw.rstrip("\n")
        if not line.strip() or line[0] in (" ", "\t"):
            continue
        k = line.strip()
        if k.startswith(key + ":"):
            return k.split(":", 1)[1].strip().strip('"').strip("'") or "-"
    return "-"

def _nested(lines, top, sub):
    in_section = False
    for raw in lines:
        line = raw.rstrip("\n")
        if not line.strip():
            continue
        indented = line[0] in (" ", "\t")
        k = line.strip()
        if not indented:
            in_section = k.split(":", 1)[0].strip() == top
            continue
        if in_section and k.startswith(sub + ":"):
            return k.split(":", 1)[1].strip().strip('"').strip("'") or "-"
    return "-"

try:
    with open(sys.argv[1]) as f:
        lines = f.readlines()
except OSError:
    lines = []

print(_nested(lines, "otelcol", "mode"),
      _nested(lines, "otelcol", "codex_http_port"),
      _top_level(lines, "env"))
PYEOF
)
    read -r _otelcol_mode _otelcol_codex_port _env <<< "$_yaml_probe_out"
    if [[ "$_otelcol_codex_port" =~ ^[0-9]+$ ]] && (( _otelcol_codex_port > 0 )); then
        case "$_otelcol_mode" in
            install|managed) OTEL_CODEX_PORT="$_otelcol_codex_port" ;;
        esac
    fi
    if [[ "$_otelcol_mode" == "managed" && -n "$OTEL_CODEX_PORT" ]]; then
        _otel_host="${SERVER%:*}"
        if ! timeout 3 bash -c 'exec 3<>/dev/tcp/$1/$2' _ "$_otel_host" "$OTEL_CODEX_PORT" 2>/dev/null; then
            echo "WARNING: otelcol.mode is managed but nothing answers at $_otel_host:$OTEL_CODEX_PORT." >&2
            echo "  Codex remotes will export OTEL there. Add an otlp/codex receiver (http, metrics_url_path: /)" >&2
            echo "  on that port to the managed collector, or Codex metrics will be dropped." >&2
        fi
    fi
    [[ -n "$_env" && "$_env" != "-" ]] && OTEL_ENVIRONMENT="$_env"
fi

stage_payload() {
    STAGING=$(mktemp -d)
    trap 'rm -rf "$STAGING"' EXIT

    mkdir -p "$STAGING/teamster/bin" "$STAGING/teamster/lib/hook" "$STAGING/teamster/lib/scripts"
    cp "$BASEDIR/lib/hook/teamster.py" "$STAGING/teamster/bin/teamster" \
        || die "step 2 failed: cannot copy teamster.py from $BASEDIR/lib/hook/teamster.py"
    chmod +x "$STAGING/teamster/bin/teamster"
    # teamster.py in IMPORTABLE form (lib/hook/teamster.py), next to the executable copy
    # above. Two components import it as a module: codex-hook.py, and
    # teamster-statusline.py (_log_error/_basedir, so a statusline failure lands in
    # var/hook-errors.log). It is base staging, not Codex staging: the statusline needs
    # it whether or not Codex is present, and if it were ever missing the statusline's
    # import would fail before it could log anything.
    cp "$BASEDIR/lib/hook/teamster.py" "$STAGING/teamster/lib/hook/teamster.py" \
        || die "step 2 failed: cannot copy teamster.py (module form) from $BASEDIR/lib/hook/teamster.py"
    cp "$BASEDIR/lib/scripts/token-scraper.py" "$STAGING/teamster/bin/token-scraper" \
        || die "step 2 failed: cannot copy token-scraper.py from $BASEDIR/lib/scripts/token-scraper.py"
    chmod +x "$STAGING/teamster/bin/token-scraper"
    cp -r "$BASEDIR/lib/plugin" "$STAGING/teamster/lib/" \
        || die "step 2 failed: cannot copy plugin from $BASEDIR/lib/plugin"
    cp -r "$BASEDIR/lib/.claude-plugin" "$STAGING/teamster/lib/" \
        || die "step 2 failed: cannot copy .claude-plugin from $BASEDIR/lib/.claude-plugin"

    # Codex remote support (WP-R4). Staged unconditionally — remote-codex-setup.py
    # probes for the codex CLI itself and no-ops (CODEX_STATUS=skipped) when it's
    # absent or --codex-mode=none, mirroring the hub's own auto-detect posture.
    # codex-scraper.py -> bin/codex-scraper (same rename-and-chmod pattern as
    # token-scraper above; both are cron/launchd-invoked oneshots).
    cp "$BASEDIR/lib/scripts/codex-scraper.py" "$STAGING/teamster/bin/codex-scraper" \
        || die "step 2 failed: cannot copy codex-scraper.py from $BASEDIR/lib/scripts/codex-scraper.py"
    chmod +x "$STAGING/teamster/bin/codex-scraper"
    cp "$BASEDIR/lib/scripts/codex-context-subscriber.py" "$STAGING/teamster/bin/codex-context-subscriber" \
        || die "step 2 failed: cannot copy codex-context-subscriber.py from $BASEDIR/lib/scripts/codex-context-subscriber.py"
    chmod +x "$STAGING/teamster/bin/codex-context-subscriber"
    # codex-hook.py imports teamster.py as a same-directory module (LESSONS.md §1/
    # CODEX-INSTALL.md's hooks-channel section); the module-form copy of teamster.py
    # is staged above with the base files because the statusline needs it too.
    cp "$BASEDIR/lib/hook/codex-hook.py" "$STAGING/teamster/lib/hook/codex-hook.py" \
        || die "step 2 failed: cannot copy codex-hook.py from $BASEDIR/lib/hook/codex-hook.py"
    # remote-codex-setup.py — the Python codexconfig equivalent, invoked by
    # remote-setup.sh.
    cp "$BASEDIR/lib/scripts/remote-codex-setup.py" "$STAGING/teamster/lib/scripts/remote-codex-setup.py" \
        || die "step 2 failed: cannot copy remote-codex-setup.py from $BASEDIR/lib/scripts/remote-codex-setup.py"
    # The CLAUDE.md protocol block this hub's installer rendered, and the merger
    # remote-setup.sh step 4 applies it with.
    cp "$BASEDIR/lib/claude-md-block.json" "$STAGING/teamster/lib/claude-md-block.json" \
        || die "step 2 failed: cannot copy claude-md-block.json from $BASEDIR/lib/claude-md-block.json"
    cp "$BASEDIR/lib/scripts/claude-md-merge.py" "$STAGING/teamster/lib/scripts/claude-md-merge.py" \
        || die "step 2 failed: cannot copy claude-md-merge.py from $BASEDIR/lib/scripts/claude-md-merge.py"
    # codex-plugin/ — skills (file-copy install, matches hub's InstallSkills) and
    # the AGENTS.md merge text, single-sourced (LESSONS.md §1: the same data file
    # the Go installer reads, never a second copy of this text).
    cp -r "$BASEDIR/lib/codex-plugin" "$STAGING/teamster/lib/" \
        || die "step 2 failed: cannot copy codex-plugin from $BASEDIR/lib/codex-plugin"

    # Claude Code floor for the plugin's hooks/ module: the data file and the script
    # remote-setup.sh step 2b runs against it.
    cp "$BASEDIR/lib/claude-mod-floor" "$STAGING/teamster/lib/claude-mod-floor" \
        || die "step 2 failed: cannot copy claude-mod-floor from $BASEDIR/lib/claude-mod-floor"
    cp "$BASEDIR/lib/scripts/mod-floor.py" "$STAGING/teamster/lib/scripts/mod-floor.py" \
        || die "step 2 failed: cannot copy mod-floor.py from $BASEDIR/lib/scripts/mod-floor.py"

    # StatusLine script — forwards Claude Code's context_window data to hookd's
    # POST /context for deterministic context-window sizing on remotes.
    cp "$BASEDIR/lib/scripts/teamster-statusline.py" "$STAGING/teamster/lib/scripts/teamster-statusline.py" \
        || die "step 2 failed: cannot copy teamster-statusline.py from $BASEDIR/lib/scripts/teamster-statusline.py"
    chmod +x "$STAGING/teamster/lib/scripts/teamster-statusline.py"
}

# Sets DETECT_RC/DETECT_ERR so a caller can tell ssh's own failure (255) from a
# host that answered but is not Windows.
detect_windows_target() {
    local out errf
    errf=$(mktemp)
    DETECT_RC=0
    out=$(ssh -o ConnectTimeout=10 "$TARGET" 'cmd.exe /c ver' 2>"$errf") || DETECT_RC=$?
    DETECT_ERR=$(cat "$errf")
    rm -f "$errf"
    [[ "$DETECT_RC" -eq 0 && "$out" == *"Microsoft Windows"* ]] || return 1
    TARGET_OS="windows"
}

# Windows-only payload, staged on top of stage_payload's common tree. The Python
# scripts keep their .py names under lib/scripts because Task Scheduler launches
# them from there.
stage_windows_extras() {
    local f version
    for f in remote-setup.py remote-claude-setup.py win_tasks.py codex-rollout-context.py \
             token-scraper.py codex-scraper.py; do
        cp "$BASEDIR/lib/scripts/$f" "$STAGING/teamster/lib/scripts/$f" \
            || die "step 2 failed: cannot copy $f from $BASEDIR/lib/scripts/$f"
    done
    version="$(cat "$BASEDIR/VERSION" 2>/dev/null || echo dev)"
    printf '%s\n' "$version" > "$STAGING/teamster/VERSION"
    python3 - "$STAGING/setup-config.json" "$SERVER" "$CODEX_MODE" "$OTEL_CODEX_PORT" \
        "$OTEL_ENVIRONMENT" "$version" <<'PYEOF' \
        || die "step 2 failed: cannot write setup-config.json"
import json, sys
path, server, codex_mode, port, env, version = sys.argv[1:7]
cfg = {"server": server, "codex_mode": codex_mode, "otel_codex_port": port,
       "otel_environment": env, "version": version}
with open(path, "w", encoding="utf-8", newline="\n") as f:
    json.dump(cfg, f, indent=2)
    f.write("\n")
PYEOF
}

emit_bundle() {
    local bundle="$EMIT_BUNDLE"
    case "$bundle" in /*) ;; *) bundle="$PWD/$bundle" ;; esac
    echo "==> Building Windows bundle $EMIT_BUNDLE"
    echo "    Hub: $SERVER"
    if [[ "$DRY_RUN" -eq 1 ]]; then
        echo "[dry-run] stage payload, write setup-config.json and README.txt, zip to $bundle"
        return 0
    fi
    stage_payload
    stage_windows_extras
    cat > "$STAGING/README.txt" <<'READMEEOF'
Teamster remote client - Windows bundle

Prerequisites
  * CPython 3.11 or newer from python.org, installed with the "py launcher".
    Check in PowerShell:   py -3 --version
    Do not use the Microsoft Store python alias.
  * Claude Code 2.1.336 or newer and/or Codex 0.174.0 or newer. A tool that is
    not installed is skipped.

Install (PowerShell 5.1 or later; run the commands one at a time)
  1. Extract this zip to a folder whose path has no spaces, for example:
       Expand-Archive -Path .\teamster-windows.zip -DestinationPath C:\teamster-bundle
  2. Run the setup script:
       py -3 C:\teamster-bundle\teamster\lib\scripts\remote-setup.py --config C:\teamster-bundle\setup-config.json
  3. If your user profile path contains a space, choose another install folder
     by adding --basedir to the command in step 2:
       py -3 C:\teamster-bundle\teamster\lib\scripts\remote-setup.py --config C:\teamster-bundle\setup-config.json --basedir C:\teamster

Re-running step 2 is safe; it upgrades in place.

Uninstall
  py -3 $env:USERPROFILE\teamster\lib\scripts\remote-setup.py --uninstall
  If you installed with --basedir, run the copy under that folder instead:
  py -3 C:\teamster\lib\scripts\remote-setup.py --uninstall --basedir C:\teamster

setup-config.json holds the hub address this client reports to. Edit "server"
if the hub is reachable under a different name from this machine.
READMEEOF
    python3 - "$STAGING" "$bundle" <<'PYEOF' || die "bundle failed: could not write $bundle"
import os, sys, zipfile
root, out = sys.argv[1:3]
with zipfile.ZipFile(out, "w", zipfile.ZIP_DEFLATED) as z:
    for top in ("setup-config.json", "README.txt", "teamster"):
        full = os.path.join(root, top)
        if os.path.isfile(full):
            z.write(full, top)
            continue
        for d, _dirs, files in os.walk(full):
            for name in sorted(files):
                p = os.path.join(d, name)
                z.write(p, os.path.relpath(p, root).replace(os.sep, "/"))
PYEOF
    echo "    Wrote $bundle ($(du -h "$bundle" | cut -f1))"
    echo "==> Done. Copy the zip to the Windows host and follow README.txt inside it."
}

windows_install() {
    local probe="" REMOTE_PY="" REMOTE_HOME="" claude_path="" py_major="" py_minor="" stage_win setup_out
    local probe_py="import os,sys;print(sys.executable);print(sys.version_info[0]);print(sys.version_info[1]);print(os.path.expanduser('~'))"
    local clean_py="import os,shutil;p=os.path.join(os.path.expanduser('~'),'.teamster-stage');shutil.rmtree(p,ignore_errors=True);os.makedirs(p)"
    local rm_stage_py="import os,shutil;h=os.path.expanduser('~');shutil.rmtree(os.path.join(h,'.teamster-stage'),ignore_errors=True);os.path.exists(os.path.join(h,'teamster-remote.tar.gz')) and os.remove(os.path.join(h,'teamster-remote.tar.gz'))"
    local rm_tar_py="import os;os.remove(os.path.join(os.path.expanduser('~'),'teamster-remote.tar.gz'))"
    local basedir_arg=""
    [[ -n "$REMOTE_BASEDIR" ]] && basedir_arg=" --basedir \"$REMOTE_BASEDIR\""

    echo "    Target OS: windows"
    echo ""
    echo "--> Step 1: Probing remote for prerequisites..."
    if [[ "$DRY_RUN" -eq 0 ]]; then
        local probe_err_file probe_err
        probe_err_file=$(mktemp)
        probe=$(ssh "$TARGET" "py -3 -X utf8 -c \"$probe_py\"" 2>"$probe_err_file") \
            || { probe_err=$(cat "$probe_err_file"); rm -f "$probe_err_file"; die "step 1 failed: 'py -3' did not run on $TARGET
$probe
$probe_err
  Install CPython 3.11+ from python.org with the py launcher (not the Microsoft Store alias)."; }
        rm -f "$probe_err_file"
        mapfile -t _probe_lines < <(printf '%s\n' "$probe" | tr -d '\r' | grep -v '^$')
        REMOTE_PY="${_probe_lines[0]:-}"
        py_major="${_probe_lines[1]:-}"
        py_minor="${_probe_lines[2]:-}"
        REMOTE_HOME="${_probe_lines[3]:-}"
        [[ -n "$REMOTE_PY" && -n "$REMOTE_HOME" && "$py_major" =~ ^[0-9]+$ && "$py_minor" =~ ^[0-9]+$ ]] \
            || die "step 1 failed: unexpected probe output from $TARGET:
$probe"
        [[ "$REMOTE_PY" == *WindowsApps* ]] \
            && die "step 1 failed: $TARGET resolves Python to the Microsoft Store stub ($REMOTE_PY)
  Install CPython 3.11+ from python.org with the py launcher."
        if (( py_major < 3 || (py_major == 3 && py_minor < 11) )); then
            die "step 1 failed: $TARGET has Python $py_major.$py_minor; 3.11 or newer is required"
        fi
        claude_path=$(ssh "$TARGET" 'where.exe claude' 2>/dev/null | tr -d '\r' | head -n1) || true
        echo "  python:  $REMOTE_PY ($py_major.$py_minor)"
        echo "  claude:  ${claude_path:-not found on PATH}"
    else
        echo "[dry-run] ssh $TARGET: py -3 -X utf8 -c \"$probe_py\""
        echo "[dry-run] ssh $TARGET: where.exe claude"
        REMOTE_HOME='%USERPROFILE%'
    fi

    echo "--> Step 2: Staging payload..."
    if [[ "$DRY_RUN" -eq 0 ]]; then
        stage_payload
        stage_windows_extras
        tar czf "$STAGING/teamster-remote.tar.gz" -C "$STAGING" teamster setup-config.json \
            || die "step 2 failed: tar could not create payload tarball"
        echo "    Payload: $(du -sh "$STAGING/teamster-remote.tar.gz" | cut -f1) tarball"
    else
        echo "[dry-run] stage payload + setup-config.json into teamster-remote.tar.gz"
    fi

    stage_win="$REMOTE_HOME\\.teamster-stage"
    echo "--> Step 3: Shipping payload to $TARGET..."
    if [[ "$DRY_RUN" -eq 0 ]]; then
        scp "$STAGING/teamster-remote.tar.gz" "$TARGET:teamster-remote.tar.gz" \
            || die "step 3 failed: scp could not upload tarball to $TARGET"
        ssh "$TARGET" "py -3 -c \"$clean_py\"" \
            || die "step 3 failed: could not prepare $stage_win on $TARGET"
        ssh "$TARGET" "tar.exe -xzf \"$REMOTE_HOME\\teamster-remote.tar.gz\" -C \"$stage_win\"" \
            || die "step 3 failed: tar.exe could not extract the tarball on $TARGET"
        ssh "$TARGET" "py -3 -c \"$rm_tar_py\"" || true
    else
        echo "[dry-run] scp teamster-remote.tar.gz $TARGET:teamster-remote.tar.gz"
        echo "[dry-run] ssh $TARGET: py -3 -c \"$clean_py\""
        echo "[dry-run] ssh $TARGET: tar.exe -xzf \"$REMOTE_HOME\\teamster-remote.tar.gz\" -C \"$stage_win\""
    fi

    echo "--> Step 4: Running remote-setup.py..."
    local setup_cmd="py -3 \"$stage_win\\teamster\\lib\\scripts\\remote-setup.py\" --stage \"$stage_win\\teamster\" --config \"$stage_win\\setup-config.json\"$basedir_arg"
    if [[ "$DRY_RUN" -eq 0 ]]; then
        setup_out=$(ssh "$TARGET" "$setup_cmd" 2>&1) || {
            die "step 4 failed: remote-setup.py returned nonzero on $TARGET
$setup_out"
        }
        echo "$setup_out"
        ssh "$TARGET" "py -3 -c \"$rm_stage_py\"" || true
    else
        echo "[dry-run] ssh $TARGET: $setup_cmd"
        echo "[dry-run] ssh $TARGET: py -3 -c \"$rm_stage_py\""
    fi

    echo ""
    echo "==> Done. Verify: run a Claude or Codex turn on $TARGET, then check feed / ctop on the hub."
    exit 0
}

run() {
    if [[ "$DRY_RUN" -eq 1 ]]; then
        echo "[dry-run] $*"
    else
        "$@"
    fi
}

ssh_run() {
    if [[ "$DRY_RUN" -eq 1 ]]; then
        echo "[dry-run] ssh $TARGET: $*"
    else
        ssh "$TARGET" "$@"
    fi
}

if [[ -n "$EMIT_BUNDLE" ]]; then
    emit_bundle
    exit 0
fi

echo "==> Installing Teamster remote client on $TARGET"
echo "    Hub: $SERVER"
[[ "$DRY_RUN" -eq 1 ]] && echo "    (dry-run mode — no changes will be made)"
echo ""

# 0. Pre-flight: verify SSH connectivity with key-based auth
echo "--> Step 0: Pre-flight SSH check to $TARGET..."
if [[ "$DRY_RUN" -eq 0 ]]; then
    pre_rc=0
    pre_err=""
    if [[ "$TARGET_OS" == "windows" ]]; then
        if ! detect_windows_target; then
            if [[ "$DETECT_RC" -eq 255 ]]; then
                die "step 0 failed: cannot SSH to $TARGET
  ssh said: $DETECT_ERR"
            fi
            die "step 0 failed: $TARGET did not answer 'cmd.exe /c ver' as a Windows host
  ${DETECT_ERR:+ssh said: $DETECT_ERR
  }Check that the OpenSSH server is running, or drop --target-os."
        fi
    else
        pre_err=$(ssh -o BatchMode=yes -o ConnectTimeout=10 "$TARGET" 'true' 2>&1 >/dev/null) || pre_rc=$?
        if [[ "$pre_rc" -ne 0 ]]; then
            if [[ "$pre_rc" -ne 255 && "$TARGET_OS" == "auto" ]] && detect_windows_target; then
                :
            else
                die "step 0 failed: cannot SSH to $TARGET
${pre_err:+  ssh said: $pre_err
}  Likely causes:
    - Host unreachable or wrong hostname/IP
    - SSH key not in authorized_keys for that user
    - Wrong username (use user@host form)
  Fix: ssh-copy-id $TARGET, then retry."
            fi
        fi
    fi
    echo "    OK"
elif [[ "$TARGET_OS" == "windows" ]]; then
    echo "[dry-run] ssh $TARGET: cmd.exe /c ver"
else
    echo "[dry-run] ssh -o BatchMode=yes -o ConnectTimeout=10 $TARGET 'true'"
fi
echo ""

[[ "$TARGET_OS" == "windows" ]] && windows_install
[[ -n "$REMOTE_BASEDIR" ]] && die "--remote-basedir only applies to a Windows target (this host was treated as posix)"

# 1. Probe remote: confirm python3 and claude CLI present.
# Augment PATH with well-known install dirs before probing so tools are found
# regardless of how the remote's login-shell PATH is configured.
# Covers: Claude Code native installer (~/.local/bin), Homebrew Apple-Silicon
# (/opt/homebrew/bin), Homebrew Intel (/usr/local/bin), ~/bin, npm-global.
# $HOME and $PATH expand on the REMOTE (single-quoted outer string).
_PROBE_PATH='$HOME/.local/bin:/opt/homebrew/bin:/usr/local/bin:$HOME/bin:$HOME/.npm-global/bin:$PATH'
_PROBE_CMD='export PATH="'"$_PROBE_PATH"'"; python3 --version && claude --version'
_RESOLVE_CMD='export PATH="'"$_PROBE_PATH"'"; command -v python3; command -v claude'
echo "--> Step 1: Probing remote for prerequisites..."
REMOTE_SHELL="bash"
REMOTE_PYTHON3=""
REMOTE_CLAUDE=""
if [[ "$DRY_RUN" -eq 0 ]]; then
    # Use assignment-in-condition so set -e does not abort on probe failure.
    if probe_out=$(ssh "$TARGET" "bash -lc '$_PROBE_CMD'" 2>&1); then
        :
    elif probe_out_zsh=$(ssh "$TARGET" "zsh -lc '$_PROBE_CMD'" 2>&1); then
        probe_out="$probe_out_zsh"
        REMOTE_SHELL="zsh"
    else
        die "step 1 failed: prerequisite check on $TARGET returned nonzero (tried bash and zsh)
bash output: $probe_out
zsh output:  $probe_out_zsh
  Ensure python3 and claude are installed on the remote.
  The installer searches: ~/.local/bin, /opt/homebrew/bin, /usr/local/bin, ~/bin, ~/.npm-global/bin, and \$PATH.
  Test with: ssh $TARGET 'export PATH=\"\$HOME/.local/bin:/opt/homebrew/bin:/usr/local/bin:\$PATH\"; python3 --version && claude --version'"
    fi
    echo "$probe_out"
    [[ "$REMOTE_SHELL" == "zsh" ]] && echo "  (note: tools found via augmented PATH using $REMOTE_SHELL)"
    # Resolve absolute paths — needed for launchd ProgramArguments (item 3 in remote-setup.sh).
    resolve_out=$(ssh "$TARGET" "$REMOTE_SHELL -lc '$_RESOLVE_CMD'" 2>&1) || true
    REMOTE_PYTHON3=$(printf '%s\n' "$resolve_out" | grep -m1 'python3' | tr -d '[:space:]')
    REMOTE_CLAUDE=$(printf '%s\n' "$resolve_out" | grep -m1 'claude' | tr -d '[:space:]')
    echo "  python3: ${REMOTE_PYTHON3:-not resolved}"
    echo "  claude:  ${REMOTE_CLAUDE:-not resolved}"
else
    echo "[dry-run] ssh $TARGET: (bash then zsh fallback) python3 --version && claude --version"
    echo "[dry-run] augmented PATH: $_PROBE_PATH"
    REMOTE_PYTHON3="/usr/local/bin/python3"  # placeholder for dry-run display
fi

# 2. Stage payload locally
echo "--> Step 2: Staging payload..."
stage_payload

tar czf "$STAGING/teamster-remote.tar.gz" -C "$STAGING" teamster \
    || die "step 2 failed: tar could not create payload tarball"

echo "    Payload: $(du -sh "$STAGING/teamster-remote.tar.gz" | cut -f1) tarball"

# 3. Ship and extract
echo "--> Step 3: Shipping payload to $TARGET..."
if [[ "$DRY_RUN" -eq 0 ]]; then
    scp "$STAGING/teamster-remote.tar.gz" "$TARGET:~/" \
        || die "step 3 failed: scp could not upload tarball to $TARGET:~/"
    # Extract aside, then replace the plugin trees wholesale: tar over the old
    # install would keep files the hub no longer ships (stale skill refs).
    ssh "$TARGET" 'set -e
        x=$(mktemp -d ~/.teamster-remote-xfer.XXXXXX)
        tar xzf ~/teamster-remote.tar.gz -C "$x"
        mkdir -p ~/teamster/lib
        for d in plugin .claude-plugin codex-plugin; do rm -rf ~/teamster/lib/"$d"; done
        cp -R "$x"/teamster/. ~/teamster/
        rm -rf "$x" ~/teamster-remote.tar.gz' \
        || die "step 3 failed: could not extract tarball on $TARGET"
    # Stamp VERSION so the Python hook client reports the correct version
    REMOTE_VERSION="$(cat "$BASEDIR/VERSION" 2>/dev/null || echo dev)"
    printf '%s\n' "$REMOTE_VERSION" | ssh "$TARGET" 'cat > ~/teamster/VERSION'
    # Clean stale skill directories from prior installs
    ssh "$TARGET" 'rm -rf ~/teamster/lib/plugin/skills/init ~/teamster/lib/plugin/skills/muster' 2>/dev/null || true
else
    echo "[dry-run] scp teamster-remote.tar.gz $TARGET:~/"
    echo "[dry-run] ssh $TARGET: tar xzf ~/teamster-remote.tar.gz aside, replace ~/teamster/lib/{plugin,.claude-plugin,codex-plugin}, copy into ~/teamster/"
    REMOTE_VERSION="$(cat "$BASEDIR/VERSION" 2>/dev/null || echo dev)"
    echo "[dry-run] ssh $TARGET: printf '%s\\n' '$REMOTE_VERSION' > ~/teamster/VERSION"
    echo "[dry-run] ssh $TARGET: rm -rf ~/teamster/lib/plugin/skills/init ~/teamster/lib/plugin/skills/muster"
fi

# 4. Run remote-setup.sh on the remote
echo "--> Step 4: Uploading and running remote-setup.sh..."
if [[ "$DRY_RUN" -eq 0 ]]; then
    scp "$BASEDIR/lib/scripts/remote-setup.sh" "$TARGET:~/teamster/" \
        || die "step 4 failed: scp could not upload remote-setup.sh to $TARGET:~/teamster/"
    # Values are piped via stdin (read -r), not interpolated directly into the
    # ssh command string — same rationale as the pre-existing --server/
    # --python3 handling: a resolved path/value with shell-special characters
    # can never break command parsing on the remote this way. --otel-codex-port
    # and --otel-environment are OPTIONAL on remote-codex-setup.py's own CLI
    # (0/absent = skip OTEL wiring), so they're only appended via
    # ${var:+...} when this hub actually has something to pass — this
    # expansion happens in the REMOTE's own login shell (not locally), which
    # is why $server/$_python3/etc are backslash-escaped below.
    setup_out=$(printf '%s\n%s\n%s\n%s\n%s\n' "$SERVER" "$REMOTE_PYTHON3" "$CODEX_MODE" "$OTEL_CODEX_PORT" "$OTEL_ENVIRONMENT" \
        | ssh "$TARGET" "IFS= read -r _server; IFS= read -r _python3; IFS= read -r _codex_mode; IFS= read -r _otel_port; IFS= read -r _otel_env; $REMOTE_SHELL -lc \"bash ~/teamster/remote-setup.sh --server \\\"\$_server\\\" --python3 \\\"\$_python3\\\" --codex-mode \\\"\$_codex_mode\\\" \${_otel_port:+--otel-codex-port \\\"\$_otel_port\\\"} \${_otel_env:+--otel-environment \\\"\$_otel_env\\\"}\"" 2>&1) || {
        die "step 4 failed: remote-setup.sh returned nonzero on $TARGET
$setup_out"
    }
    echo "$setup_out"
else
    echo "[dry-run] scp remote-setup.sh $TARGET:~/teamster/"
    echo "[dry-run] ssh $TARGET: bash/zsh -lc 'bash ~/teamster/remote-setup.sh --server <server> --python3 <abs-path> --codex-mode $CODEX_MODE${OTEL_CODEX_PORT:+ --otel-codex-port $OTEL_CODEX_PORT}${OTEL_ENVIRONMENT:+ --otel-environment $OTEL_ENVIRONMENT}'"
fi

# 5. Emit a synthetic event to prove the path works end-to-end
echo ""
echo "--> Step 5: Emitting install-verify event..."
if [[ "$DRY_RUN" -eq 0 ]]; then
    REMOTE_HOST=$(ssh "$TARGET" 'hostname -s' 2>/dev/null || echo "remote")
    printf '%s\n%s\n' "$SERVER" "$REMOTE_HOST" | ssh "$TARGET" '
        IFS= read -r _server
        IFS= read -r _host
        echo "{\"hook_event_name\":\"install-verify\",\"session_id\":\"remote-install\"}" \
          | TEAMSTER_HOOK_SERVER_URL="http://$_server/event" TEAMSTER_HOST="$_host" ~/teamster/bin/teamster
    ' || echo "WARNING: step 5: install-verify event may not have reached hub (hook client exits 0 on POST failure — check ~/teamster/var/hook-errors.log on $TARGET)"
else
    echo "[dry-run] ssh $TARGET: emit install-verify event -> http://$SERVER/event"
fi

echo ""
echo "==> Done. Verify on hub: feed | grep install-verify"
