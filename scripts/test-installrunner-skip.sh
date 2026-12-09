#!/usr/bin/env bash
# Exercises lib/installrunner.sh's skip-when-present logic for the two GitHub
# release downloads (prometheus, otelcol-contrib): a binary already installed
# under $BASEDIR/bin that EXECUTES and reports a version >= the pinned floor is
# kept and the download is skipped; anything else downloads exactly as before.
# Nothing is installed or downloaded: the functions are extracted from
# installrunner.sh via sed (so nothing here can drift from what ships), `curl`
# is a recording stub that always fails, and the "installed binaries" are tiny
# shell scripts in a temp dir. installrunner.sh itself is never executed.
#
# INSTALLRUNNER_UNDER_TEST overrides the file under test; scripts/ callers use
# it to prove this test goes red against a deliberately broken copy.
# shellcheck disable=SC2034 # FORCE_DOWNLOAD / OTELCOL_BUILD_FROM_SRC / BASEDIR / BUILDDIR are read by the eval'd functions
set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
INSTALLRUNNER="${INSTALLRUNNER_UNDER_TEST:-$SCRIPT_DIR/../lib/installrunner.sh}"

# --- extraction guard -------------------------------------------------------
# The functions under test are cut out of installrunner.sh and eval'd. installrunner.sh
# is an installer whose top level runs sudo/apt/npm/rm -rf, so an extraction that
# runs past the end of its function (opening line matched, no closing `}` at column 0)
# and is then eval'd would EXECUTE the rest of the installer. A harness on this host
# has done exactly that nine times. So nothing is eval'd until it passes every check
# below, and any failed check stops the whole run, non-zero, naming function, file and
# check. The checks do not depend on the file being well-formed; that is the point.
#
#  1. The cut is bounded at the source: awk stops reading after MAX_FN_LINES+1 lines
#     (or at the first column-0 `}`), so a runaway cannot even be buffered.
#  2. MAX_FN_LINES=150. Measured lengths today: version_lt 12, installed_version 8,
#     skip_download_if_present 27, download_prometheus 51, install_otelcol 98 (the
#     longest, because it carries the build-from-source branch). 150 leaves ~50%
#     headroom over the longest; a function that outgrows it should be a deliberate
#     edit of this number, not a silent pass.
#  3. First line is exactly `<name>() {`, exactly one such header exists in the file
#     (a second definition would silently shadow the one reviewed), and the LAST
#     line is exactly `}` at column 0.
#  4. Every line between them is blank, a comment, or indented. A column-0 statement
#     inside the cut is, by construction, top-level code that is not part of the
#     function: this is the check that catches a swallowed remainder of the file.
#  5. Content denylist on non-comment lines, scoped to what cannot legitimately
#     appear in these five functions: sudo, systemctl, apt/apt-get, dpkg, npm, pip,
#     mysql, teamster-install, install_go, and eval/exec/source/`.` in command position
#     (so the word 'source' inside an echo string is fine). `rm -rf` is
#     allowed ONLY as `rm -rf "$tmp"` (the mktemp cleanup trap in the two download
#     functions); any other rm -rf is refused. The three pure helpers
#     (version_lt, installed_version, skip_download_if_present) additionally may not
#     cp, curl, tar, mktemp, make or git clone: those belong only to
#     download_prometheus / install_otelcol, where `cp` is further required to write
#     under "$builddir/". If a legitimate body ever trips a pattern, loosen it for
#     that function in the case statement below, do not delete the check.
MAX_FN_LINES=150
DOWNLOADER_FNS=" download_prometheus install_otelcol "

refuse() {
    echo "REFUSED: function '$1' from $INSTALLRUNNER: $2" >&2
    echo "         nothing was eval'd; fix installrunner.sh or this harness's expectations" >&2
    exit 1
}

# extract_fn <name> <outvar>: guarded cut; on success the verified text is in <outvar>.
extract_fn() {
    local name="$1" outvar="$2" text n headers line rest
    headers=$(grep -c "^${name}() {\$" "$INSTALLRUNNER" || true)
    [[ "$headers" -eq 1 ]] || refuse "$name" "guard 'one header': expected exactly 1 definition line '${name}() {', found $headers"
    text=$(awk -v name="$name" -v max="$MAX_FN_LINES" '
        !grab && $0 == name "() {" { grab=1 }
        grab { n++; print; if ($0 == "}" || n > max) exit }
    ' "$INSTALLRUNNER")
    n=$(printf '%s\n' "$text" | wc -l)
    [[ -n "$text" ]] || refuse "$name" "guard 'non-empty': nothing extracted"
    [[ "$n" -le "$MAX_FN_LINES" ]] || refuse "$name" "guard 'line ceiling': more than $MAX_FN_LINES lines before a closing brace (runaway extraction)"
    [[ "$(printf '%s\n' "$text" | tail -n 1)" == "}" ]] || refuse "$name" "guard 'terminator': last extracted line is not '}' at column 0 (function unterminated)"
    rest=$(printf '%s\n' "$text" | sed '1d;$d')
    line=$(printf '%s\n' "$rest" | grep -n -m1 '^[^[:space:]#]' || true)
    [[ -z "$line" ]] || refuse "$name" "guard 'no column-0 code': top-level statement inside the extraction (body line ${line%%:*}: ${line#*:})"
    local code
    code=$(printf '%s\n' "$rest" | grep -vE '^[[:space:]]*#' || true)
    local bad
    bad=$(printf '%s\n' "$code" | grep -nE '(^|[^[:alnum:]_-])(sudo|systemctl|apt|apt-get|dpkg|npm|pip|pip3|mysql|install_go)([^[:alnum:]_-]|$)|teamster-install|(^|[;&|(])[[:space:]]*(eval|exec|source|\.)[[:space:]]' | head -1 || true)
    [[ -z "$bad" ]] || refuse "$name" "guard 'denylist': privileged or out-of-scope content (body line ${bad%%:*}: ${bad#*:})"
    bad=$(printf '%s\n' "$code" | sed 's/rm -rf "\$tmp"//g' | grep -nE 'rm[[:space:]]+-[a-zA-Z]*r[a-zA-Z]*f|rm[[:space:]]+-[a-zA-Z]*f[a-zA-Z]*r' | head -1 || true)
    [[ -z "$bad" ]] || refuse "$name" "guard 'rm -rf': only rm -rf \"\$tmp\" is allowed (body line ${bad%%:*}: ${bad#*:})"
    if [[ "$DOWNLOADER_FNS" == *" $name "* ]]; then
        bad=$(printf '%s\n' "$code" | grep -E '(^|[^[:alnum:]_-])cp[[:space:]]' | grep -vE 'cp[[:space:]]+"[^"]*"[[:space:]]+"\$builddir/' | head -1 || true)
        [[ -z "$bad" ]] || refuse "$name" "guard 'cp destination': cp must write under \"\$builddir/\" (offending line: $bad)"
    else
        bad=$(printf '%s\n' "$code" | grep -nE '(^|[^[:alnum:]_-])(cp|curl|tar|mktemp|make)([^[:alnum:]_-]|$)|git[[:space:]]+clone' | head -1 || true)
        [[ -z "$bad" ]] || refuse "$name" "guard 'helper scope': download/copy command in a function that must not have one (body line ${bad%%:*}: ${bad#*:})"
    fi
    printf -v "$outvar" '%s' "$text"
}

FN_SRCS=()
for fn in version_lt installed_version skip_download_if_present die_download_failed keep_existing_after_failed_download download_prometheus install_otelcol; do
    extract_fn "$fn" fn_src
    FN_SRCS+=("$fn_src")
done
for fn_src in "${FN_SRCS[@]}"; do
    eval "$fn_src"
done
unset fn_src
extract_fn download_prometheus DOWNLOAD_PROMETHEUS_SRC
extract_fn install_otelcol INSTALL_OTELCOL_SRC

# shellcheck disable=SC2034 # consumed by the eval'd bodies, invisible to static analysis
C_RESET='' C_GREEN='' C_CYAN='' C_YELLOW='' C_BOLD_RED='' C_BOLD_GREEN='' C_BOLD_CYAN='' C_BOLD_WHITE=''
dlog() { :; }

TMPDIR="$(mktemp -d)"
trap 'rm -rf "$TMPDIR"' EXIT
CURL_LOG="$TMPDIR/curl-calls"
# shellcheck disable=SC2317 # called by the extracted functions
# CURL_MODE=fail: a network/HTTP failure (curl exit 22, as for a 504 under -f).
# CURL_MODE=serve: write $SERVE_FILE to the -o target, as a successful download.
CURL_MODE=fail
SERVE_FILE=""
curl() {
    echo "curl $*" >> "$CURL_LOG"
    if [[ "$CURL_MODE" == "serve" ]]; then
        local out="" a
        while [[ $# -gt 0 ]]; do
            a="$1"; shift
            [[ "$a" == "-o" ]] && { out="$1"; shift; }
        done
        cp "$SERVE_FILE" "$out"
        return 0
    fi
    return 22
}

pass=0
fail=0
examined=0
check() {
    local desc="$1" expect="$2" actual="$3"
    examined=$((examined + 1))
    if [[ "$expect" == "$actual" ]]; then
        echo "  ok: $desc"
        pass=$((pass + 1))
    else
        echo "  FAIL: $desc (expected [$expect], got [$actual])" >&2
        fail=$((fail + 1))
    fi
}

# shellcheck disable=SC2034 # read by the extracted skip_download_if_present
FORCE_DOWNLOAD=0
OTELCOL_BUILD_FROM_SRC=0
BASEDIR="$TMPDIR/base"
BUILDDIR="$TMPDIR/build"

# mkbin <name> <first --version line...>: an executable stand-in installed binary.
mkbin() {
    local name="$1"; shift
    mkdir -p "$BASEDIR/bin"
    { echo '#!/usr/bin/env bash'; echo "cat <<'OUT'"; printf '%s\n' "$@"; echo "OUT"; } > "$BASEDIR/bin/$name"
    chmod 0755 "$BASEDIR/bin/$name"
}
reset() { rm -rf "$BASEDIR" "$BUILDDIR" "$CURL_LOG"; mkdir -p "$BUILDDIR"; FORCE_DOWNLOAD=0; OTELCOL_BUILD_FROM_SRC=0; CURL_MODE=fail; SERVE_FILE=""; }
# run_prom / run_otel: run the extracted function in a subshell with errexit ON
# inside it (as in the real script; `|| rc=$?` would disable it) and
# print "<rc>/<curl-called yes|no>/<staged-file kept|gone|never>".
outcome() {
    local rc="$1" staged="$2" calls=no st=never
    [[ "$rc" -ne 0 ]] && rc=1
    [[ -s "$CURL_LOG" ]] && calls=yes
    [[ -e "$staged" ]] && st=kept
    echo "$rc/$calls/$st"
}
run_prom() {
    local rc=0
    set +e
    ( set -e; download_prometheus "$BUILDDIR" ) > "$TMPDIR/out.txt" 2>&1
    rc=$?
    set -e
    outcome "$rc" "$BUILDDIR/prometheus"
}
run_otel() {
    local rc=0
    set +e
    ( set -e; install_otelcol "$BUILDDIR" ) > "$TMPDIR/out.txt" 2>&1
    rc=$?
    set -e
    outcome "$rc" "$BUILDDIR/otelcol-contrib"
}

# --- fixtures for the download paths: tarballs the curl stub can serve ---
case "$(uname -m)" in x86_64) FX_ARCH=amd64 ;; aarch64) FX_ARCH=arm64 ;; *) FX_ARCH=amd64 ;; esac
FX="$TMPDIR/fixtures"; mkdir -p "$FX/pg/prometheus-2.51.2.linux-$FX_ARCH" "$FX/oj" "$FX/gar"
printf '#!/usr/bin/env bash\necho downloaded-prometheus\n' > "$FX/pg/prometheus-2.51.2.linux-$FX_ARCH/prometheus"
chmod 0755 "$FX/pg/prometheus-2.51.2.linux-$FX_ARCH/prometheus"
tar -czf "$FX/prom-good.tgz" -C "$FX/pg" "prometheus-2.51.2.linux-$FX_ARCH"
PROM_GOOD_TGZ="$FX/prom-good.tgz"
printf 'not the real otelcol\n' > "$FX/oj/otelcol-contrib"
tar -czf "$FX/otel-junk.tgz" -C "$FX/oj" otelcol-contrib      # valid tar, wrong bytes: fails the pinned SHA256
OTEL_JUNK_TGZ="$FX/otel-junk.tgz"
printf 'this is an egress proxy error page, not a gzip\n' > "$FX/garbage.tgz"
GARBAGE_TGZ="$FX/garbage.tgz"

# KNOWN EQUIVALENT MUTANT, do not "fix" it with a new assertion: deleting the
# `[[ -f "$bin" && -x "$bin" ]]` precondition from installed_version changes no
# observable outcome, so no case here can kill it and none should be added. Every input
# it rejects also fails the exec that follows and lands on the same `|| return 1`
# (missing path: timeout 127; directory, FIFO, symlink to a directory, or a file with no
# execute bit: execve fails with 126). That holds as root too, and on a noexec mount the
# exec fails and still returns 1. The precondition is kept for intent and to avoid a
# pointless fork; it is not a behavioural guard. The mutant that DOES carry information
# is dropping `head -1` from the version parse: it dies on the line-2 "go version
# go1.22.2" case below.
echo "--- 1. installed_version: what counts as a parseable, executing binary ---"
reset
mkbin prometheus "prometheus, version 2.51.2 (branch: HEAD, revision: abc)" "  build user: x" "  go version: go1.22.2"
check "plain prometheus --version" "2.51.2" "$(installed_version "$BASEDIR/bin/prometheus")"
mkbin prometheus "prometheus, version 2.45.3+ds (branch: debian/sid, revision: 2.45.3+ds-2)"
check "+ds suffix is tolerated" "2.45.3" "$(installed_version "$BASEDIR/bin/prometheus")"
mkbin otelcol-contrib "otelcol-contrib version v0.156.0-rc1"
check "leading v and -rc1 are tolerated" "0.156.0" "$(installed_version "$BASEDIR/bin/otelcol-contrib")"
mkbin prometheus "prometheus, no version here" "go version go1.22.2"
check "go-version line 2 is NOT mistaken for the version" "UNPARSED" "$(installed_version "$BASEDIR/bin/prometheus" || echo UNPARSED)"
mkbin prometheus "version 2.51"
check "two-part version is unparseable" "UNPARSED" "$(installed_version "$BASEDIR/bin/prometheus" || echo UNPARSED)"
printf '\x7fELF-not-really\x00\x01garbage' > "$BASEDIR/bin/prometheus"; chmod 0755 "$BASEDIR/bin/prometheus"
check "executable garbage (arch/exec-format failure) is absent" "UNPARSED" "$(installed_version "$BASEDIR/bin/prometheus" || echo UNPARSED)"
{ echo '#!/usr/bin/env bash'; echo 'echo "prometheus, version 9.9.9"'; echo 'exit 3'; } > "$BASEDIR/bin/prometheus"; chmod 0755 "$BASEDIR/bin/prometheus"
check "binary that reports a version but exits non-zero is absent" "UNPARSED" "$(installed_version "$BASEDIR/bin/prometheus" || echo UNPARSED)"
echo "prometheus, version 9.9.9" > "$BASEDIR/bin/prometheus"; chmod 0644 "$BASEDIR/bin/prometheus"
check "non-executable file is absent even if its text looks like a version" "UNPARSED" "$(installed_version "$BASEDIR/bin/prometheus" || echo UNPARSED)"
check "missing file is absent" "UNPARSED" "$(installed_version "$BASEDIR/bin/nope" || echo UNPARSED)"

echo ""
echo "--- 2. download_prometheus (floor 2.51.2): outcome = rc/curl-called/staged-file ---"
reset; mkbin prometheus "prometheus, version 2.51.2 (branch: HEAD)"
check "installed == floor: skipped, no curl" "0/no/never" "$(run_prom)"
reset; mkbin prometheus "prometheus, version 2.99.0 (branch: HEAD)"
check "installed NEWER than floor: skipped, no curl (no downgrade)" "0/no/never" "$(run_prom)"
check "newer binary is byte-for-byte untouched" "prometheus, version 2.99.0 (branch: HEAD)" "$("$BASEDIR/bin/prometheus")"
reset; mkbin prometheus "prometheus, version 2.99.0 (branch: HEAD)"; echo stale > "$BUILDDIR/prometheus"
check "skip removes a stale staged copy (else teamster-install would overwrite the newer binary)" "0/no/never" "$(run_prom)"
reset; mkbin prometheus "prometheus, version 2.45.3+ds (branch: debian/sid)"
check "installed BELOW floor: download attempted; fetch fails so the fallback keeps it (see section 3b)" "0/yes/never" "$(run_prom)"
reset
check "nothing installed: downloads" "1/yes/never" "$(run_prom)"
reset; mkdir -p "$BASEDIR/bin"; printf '\x7fELF\x00garbage' > "$BASEDIR/bin/prometheus"; chmod 0755 "$BASEDIR/bin/prometheus"
check "unrunnable installed binary: downloads (self-heal preserved)" "1/yes/never" "$(run_prom)"
reset; mkbin prometheus "prometheus, version 2.99.0 (branch: HEAD)"; FORCE_DOWNLOAD=1
check "--force-download: downloads despite a sufficient binary" "1/yes/never" "$(run_prom)"
reset; mkbin prometheus "prometheus, version 2.99.0 (branch: HEAD)"; echo stale > "$BUILDDIR/prometheus"
run_prom > /dev/null
check "skip announces itself (not a silent skip)" "yes" "$(grep -q 'skipping download, keeping the existing binary' "$TMPDIR/out.txt" && echo yes || echo no)"
check "skip names the escape hatch" "yes" "$(grep -q -- '--force-download' "$TMPDIR/out.txt" && echo yes || echo no)"
reset; mkbin prometheus "prometheus, version 2.45.3+ds (branch: debian/sid)"; echo stale > "$BUILDDIR/prometheus"
CURL_MODE=serve; SERVE_FILE="$PROM_GOOD_TGZ"
check "a SUCCESSFUL download replaces the staged file with the downloaded binary" "0/yes/kept" "$(run_prom)"
check "staged file is the downloaded binary, not the stale one" "downloaded-prometheus" "$("$BUILDDIR/prometheus")"

reset; mkbin prometheus "prometheus, version 2.09.9 (branch: HEAD)"
check "zero-padded segment (2.09.9) is below the 2.51.2 floor: download attempted, not mis-parsed as octal" "0/yes/never" "$(run_prom)"
check "zero-padded segment prints no arithmetic error" "no" "$(grep -q 'value too great' "$TMPDIR/out.txt" && echo yes || echo no)"
check "version_lt: 2.09.9 < 2.51.2" "lt" "$(version_lt 2.09.9 2.51.2 && echo lt || echo ge)"
check "version_lt: 2.10.0 is not < 2.9.0 (numeric, not lexical)" "ge" "$(version_lt 2.10.0 2.9.0 && echo lt || echo ge)"
reset; mkbin prometheus "prometheus, version 2.99.0 (branch: HEAD)"
run_prom > /dev/null
check "a kept binary NEWER than the pin warns that a pin downgrade needs --force-download" "yes" "$(grep -q 'newer than the v2.51.2 pin' "$TMPDIR/out.txt" && grep -q 'use --force-download' "$TMPDIR/out.txt" && echo yes || echo no)"
reset; mkbin prometheus "prometheus, version 2.51.2 (branch: HEAD)"
run_prom > /dev/null
check "a kept binary EQUAL to the pin does not print the newer-than-pin note" "no" "$(grep -q 'newer than' "$TMPDIR/out.txt" && echo yes || echo no)"

echo ""
echo "--- 3. install_otelcol (floor 0.156.0) ---"
reset; mkbin otelcol-contrib "otelcol-contrib version 0.156.0"
check "installed == floor: skipped, no curl" "0/no/never" "$(run_otel)"
reset; mkbin otelcol-contrib "otelcol-contrib version 0.200.1"
check "installed NEWER than floor: skipped, no curl" "0/no/never" "$(run_otel)"
check "skip states that otelcol integrity is not re-verified" "yes" "$(grep -q 'integrity is not checked' "$TMPDIR/out.txt" && echo yes || echo no)"
reset; mkbin otelcol-contrib "otelcol-contrib version 0.95.0"
check "installed BELOW floor (0.95.0): download attempted; fetch fails so the fallback keeps it" "0/yes/never" "$(run_otel)"
reset
check "nothing installed: downloads" "1/yes/never" "$(run_otel)"
reset; mkbin otelcol-contrib "otelcol-contrib version 0.200.1"; FORCE_DOWNLOAD=1
check "--force-download: downloads despite a sufficient binary" "1/yes/never" "$(run_otel)"
reset; mkbin otelcol-contrib "otelcol-contrib version 0.200.1"; OTELCOL_BUILD_FROM_SRC=1
check "--otelcol-build-from-src never skips (does not hit the release URL, but does not skip)" "no" "$(run_otel > /dev/null; grep -q 'skipping download' "$TMPDIR/out.txt" && echo yes || echo no)"

echo ""
echo "--- 3b. fetch failure falls back to a serviceable installed binary; integrity failure never does ---"
has() { grep -q -- "$1" "$TMPDIR/out.txt" && echo yes || echo no; }
# (An installed binary at or above the floor never reaches a download: the skip handles it. The
# helper's at/above wording is therefore checked by calling it directly.)
reset; mkbin prometheus "prometheus, version 2.99.0 (branch: HEAD)"; echo stale > "$BUILDDIR/prometheus"
rc=0; keep_existing_after_failed_download prometheus "$BASEDIR/bin/prometheus" 2.51.2 "$BUILDDIR/prometheus" "why" "note" > /dev/null 2> "$TMPDIR/out.txt" || rc=$?
check "helper, binary at/above floor: keeps it (rc 0) and removes the stale staged copy" "0/never" "$rc/$([[ -e "$BUILDDIR/prometheus" ]] && echo kept || echo never)"
check "  its wording does not claim below-floor" "no" "$(has 'BELOW the required floor')"
check "  its wording says at or above the floor" "yes" "$(has 'at or above the floor v2.51.2')"
reset; mkbin prometheus "prometheus, version 2.45.3+ds (branch: debian/sid)"; echo stale > "$BUILDDIR/prometheus"
check "fetch fails, installed BELOW floor: kept anyway, stale staged copy removed" "0/yes/never" "$(run_prom)"
check "  warning says BELOW the required floor v2.51.2" "yes" "$(has 'BELOW the required floor v2.51.2')"
check "  warning is loud and distinct from a routine skip" "yes" "$(has 'DOWNLOAD FAILED, KEEPING THE EXISTING prometheus v2.45.3')"
check "  warning says integrity was not verified" "yes" "$(has 'NOT verified')"
check "  warning names the remedy" "yes" "$(has -- '--force-download')"
check "  and says a forced run aborts rather than falling back again" "yes" "$(has 'aborts if the fetch still fails')"
check "  and is not the skip path's message" "no" "$(has 'skipping download, keeping the existing binary')"
check "  warning gives the version kept" "yes" "$(has 'Kept:.*(v2.45.3)')"
check "  warning says why (curl exit code and URL)" "yes" "$(has 'curl exited 22 fetching https://github.com')"
check "  kept binary is untouched" "prometheus, version 2.45.3+ds (branch: debian/sid)" "$("$BASEDIR/bin/prometheus")"
reset; mkbin otelcol-contrib "otelcol-contrib version 0.95.0"; echo stale > "$BUILDDIR/otelcol-contrib"
check "otelcol: fetch fails, installed below floor: kept, stale staged copy removed" "0/yes/never" "$(run_otel)"
check "  otelcol warning says SHA256 pin was not checked" "yes" "$(has 'SHA256 pin was not checked')"
reset
check "fetch fails, nothing installed: FATAL" "1/yes/never" "$(run_prom)"
check "  fatal message names the failure and the missing fallback" "yes" "$(has 'there is no usable installed prometheus')"
check "  no fallback message printed" "no" "$(has 'DOWNLOAD FAILED, KEEPING')"
reset; mkdir -p "$BASEDIR/bin"; printf '\x7fELF\x00garbage' > "$BASEDIR/bin/prometheus"; chmod 0755 "$BASEDIR/bin/prometheus"
check "fetch fails, installed binary unrunnable: FATAL" "1/yes/never" "$(run_prom)"
check "  no fallback message printed" "no" "$(has 'DOWNLOAD FAILED, KEEPING')"
reset; mkbin prometheus "prometheus, no version here"
check "fetch fails, installed binary reports no version: FATAL" "1/yes/never" "$(run_prom)"
reset; mkbin prometheus "prometheus, version 2.99.0 (branch: HEAD)"; FORCE_DOWNLOAD=1
check "fetch fails under --force-download: FATAL (the flag distrusts the installed binary)" "1/yes/never" "$(run_prom)"
check "  no fallback message printed" "no" "$(has 'DOWNLOAD FAILED, KEEPING')"
check "  message tells the truth: a usable binary exists but --force-download forbids using it" "yes" "$(has 'forbids falling back to it')"
check "  and does NOT claim there is nothing to fall back to" "no" "$(has 'no usable installed')"
reset
rc=0; set +e; ( set -e; download_prometheus "$BUILDDIR" ) > /dev/null 2>&1; rc=$?; set -e
check "fatal fetch failure exits with curl's own exit code (22), as before" "22" "$rc"
# SHA256 mismatch: the bytes are wrong, not the network. Never a fallback.
reset; mkbin otelcol-contrib "otelcol-contrib version 0.95.0"; CURL_MODE=serve; SERVE_FILE="$OTEL_JUNK_TGZ"
check "otelcol SHA256 mismatch with a serviceable binary present: FATAL, nothing staged" "1/yes/never" "$(run_otel)"
check "  says SHA256 mismatch" "yes" "$(has 'SHA256 mismatch')"
check "  fallback did NOT engage" "no" "$(has 'DOWNLOAD FAILED, KEEPING')"
check "  installed binary untouched" "otelcol-contrib version 0.95.0" "$("$BASEDIR/bin/otelcol-contrib")"
# prometheus's pins are still placeholders, so a mismatch cannot fire in production
# today. Fill them with a wrong hash in a copy of the function to prove the path
# behaves correctly the day real pins land.
PINNED_PROM_SRC=$(sed -E 's/^(    local sha256_linux_(amd64|arm64)=)"PLACEHOLDER_UPDATE_AT_PIN_TIME"/\1"0000000000000000000000000000000000000000000000000000000000000000"/' <<<"$DOWNLOAD_PROMETHEUS_SRC")
eval "$PINNED_PROM_SRC"
reset; mkbin prometheus "prometheus, version 2.45.3+ds (branch: debian/sid)"; CURL_MODE=serve; SERVE_FILE="$PROM_GOOD_TGZ"
check "  (the pinned copy really has a pin: guards the test itself)" "2" "$(grep -c '^    local sha256_linux_.*="0000000000' <<<"$PINNED_PROM_SRC")"
check "prometheus (pin filled in) SHA256 mismatch with a serviceable binary present: FATAL" "1/yes/never" "$(run_prom)"
check "  says SHA256 mismatch" "yes" "$(has 'SHA256 mismatch')"
check "  fallback did NOT engage" "no" "$(has 'DOWNLOAD FAILED, KEEPING')"
eval "$DOWNLOAD_PROMETHEUS_SRC"
# A download that completes but will not extract. What happens depends on whether a SHA256
# pin was actually checked, never on which component it is:
#   no pin  -> bad bytes are indistinguishable from a bad fetch (a login/block page served with
#              HTTP 200): fall back, loudly;  pin + matched -> the bytes were verified, so an
#              extraction failure is a real defect: fatal.
GARBAGE_SHA=$(sha256sum "$GARBAGE_TGZ" | cut -d' ' -f1)
# pin_prom / pin_otel: a copy of the extracted function whose SHA256 pins are all <hash>
# (for prometheus this fills in the placeholders; for otelcol it replaces the real pins).
pin_prom() { sed -E "s/^(    local sha256_linux_(amd64|arm64)=)\"[^\"]*\"/\1\"$1\"/" <<<"$DOWNLOAD_PROMETHEUS_SRC"; }
pin_otel() { sed -E "s/^(    local sha256_(amd64|arm64)=)\"[^\"]*\"/\1\"$1\"/" <<<"$INSTALL_OTELCOL_SRC"; }
unpin_otel() { pin_otel PLACEHOLDER_UPDATE_AT_PIN_TIME; }
reset; mkbin prometheus "prometheus, version 2.45.3+ds (branch: debian/sid)"; CURL_MODE=serve; SERVE_FILE="$GARBAGE_TGZ"; echo stale > "$BUILDDIR/prometheus"
check "prometheus, NO pin, download is not an archive, binary installed: kept, rc 0, stale staged copy removed" "0/yes/never" "$(run_prom)"
check "  warning says the download arrived but was not a usable archive" "yes" "$(has 'not a usable archive')"
check "  warning says it could not be integrity-checked" "yes" "$(has 'no SHA256 pin exists')"
check "  warning is the loud fallback one, and says BELOW the floor" "yes" "$(has 'BELOW the required floor v2.51.2')"
check "  it is not worded as a plain network failure" "no" "$(has 'curl exited')"
reset; CURL_MODE=serve; SERVE_FILE="$GARBAGE_TGZ"
check "prometheus, NO pin, not an archive, nothing installed: FATAL" "1/yes/never" "$(run_prom)"
check "  fatal message names the extraction failure" "yes" "$(has 'could not extract prometheus')"
reset; CURL_MODE=serve; SERVE_FILE="$GARBAGE_TGZ"
want_rc=0; tar -xzf "$GARBAGE_TGZ" -C "$TMPDIR" "x" > /dev/null 2>&1 || want_rc=$?
rc=0; set +e; ( set -e; download_prometheus "$BUILDDIR" ) > /dev/null 2>&1; rc=$?; set -e
check "fatal extraction failure exits with tar's own exit code ($want_rc), as before" "$want_rc" "$rc"
reset; mkdir -p "$BASEDIR/bin"; printf '\x7fELF\x00garbage' > "$BASEDIR/bin/prometheus"; chmod 0755 "$BASEDIR/bin/prometheus"; CURL_MODE=serve; SERVE_FILE="$GARBAGE_TGZ"
check "prometheus, NO pin, not an archive, installed binary unrunnable: FATAL" "1/yes/never" "$(run_prom)"
reset; mkbin prometheus "prometheus, version 2.99.0 (branch: HEAD)"; CURL_MODE=serve; SERVE_FILE="$GARBAGE_TGZ"; FORCE_DOWNLOAD=1
check "prometheus, NO pin, not an archive, under --force-download: FATAL" "1/yes/never" "$(run_prom)"
# the same prometheus code once its pin is real and the bytes match the pin: strict
eval "$(pin_prom "$GARBAGE_SHA")"
reset; mkbin prometheus "prometheus, version 2.45.3+ds (branch: debian/sid)"; CURL_MODE=serve; SERVE_FILE="$GARBAGE_TGZ"
check "prometheus WITH a matching pin, not an archive, binary installed: FATAL (pin filled in tightens it, no second edit)" "1/yes/never" "$(run_prom)"
check "  fallback did NOT engage" "no" "$(has 'DOWNLOAD FAILED, KEEPING')"
check "  says could not extract" "yes" "$(has 'could not extract prometheus')"
check "  says the pin matched and the fallback was deliberately not taken" "yes" "$(has 'deliberately NOT falling back')"
rc=0; set +e; ( set -e; download_prometheus "$BUILDDIR" ) > /dev/null 2>&1; rc=$?; set -e
check "  the strict (pin matched) extraction failure also exits with tar's own exit code ($want_rc)" "$want_rc" "$rc"
eval "$DOWNLOAD_PROMETHEUS_SRC"
# Per-arch granularity: pin presence is decided for THIS arch, not for the component. Same
# function, one arch pinned and the other not, in both directions.
OTHER_ARCH=$([[ "$FX_ARCH" == amd64 ]] && echo arm64 || echo amd64)
pin_arch() { # <function-source> <var-prefix> <arch> <hash>
    # A substitution that matches NOTHING would leave the function unmutated and the per-arch
    # cases below would silently test the real source: refuse that, by requiring the target
    # assignment line to exist before substituting (not merely a non-empty result).
    grep -qE "^    local $2_$3=\"" <<<"$1" \
        || { echo "FAIL: pin_arch: no 'local $2_$3=' line to substitute in the function source" >&2; exit 1; }
    sed -E "s/^(    local $2_$3=)\"[^\"]*\"/\1\"$4\"/" <<<"$1"
}
both=$(pin_arch "$(pin_arch "$DOWNLOAD_PROMETHEUS_SRC" sha256_linux "$FX_ARCH" "")" sha256_linux "$OTHER_ARCH" "$GARBAGE_SHA")
eval "$both"
reset; mkbin prometheus "prometheus, version 2.45.3+ds (branch: debian/sid)"; CURL_MODE=serve; SERVE_FILE="$GARBAGE_TGZ"
check "per-arch: component has a pin for the OTHER arch but none for this one: loose, falls back" "0/yes/never" "$(run_prom)"
check "  fallback engaged" "yes" "$(has 'DOWNLOAD FAILED, KEEPING')"
both=$(pin_arch "$(pin_arch "$DOWNLOAD_PROMETHEUS_SRC" sha256_linux "$FX_ARCH" "$GARBAGE_SHA")" sha256_linux "$OTHER_ARCH" "")
eval "$both"
reset; mkbin prometheus "prometheus, version 2.45.3+ds (branch: debian/sid)"; CURL_MODE=serve; SERVE_FILE="$GARBAGE_TGZ"
check "per-arch: this arch IS pinned (and matches) while the other arch is not: strict, fatal" "1/yes/never" "$(run_prom)"
check "  fallback did NOT engage" "no" "$(has 'DOWNLOAD FAILED, KEEPING')"
eval "$DOWNLOAD_PROMETHEUS_SRC"
both=$(pin_arch "$(pin_arch "$INSTALL_OTELCOL_SRC" sha256 "$FX_ARCH" "")" sha256 "$OTHER_ARCH" "$GARBAGE_SHA")
eval "$both"
reset; mkbin otelcol-contrib "otelcol-contrib version 0.95.0"; CURL_MODE=serve; SERVE_FILE="$GARBAGE_TGZ"
check "per-arch (otelcol): pin present for the other arch only: loose, falls back" "0/yes/never" "$(run_otel)"
eval "$INSTALL_OTELCOL_SRC"
# otelcol, real pin replaced by the garbage's own hash: matched, then extraction fails: fatal
eval "$(pin_otel "$GARBAGE_SHA")"
reset; mkbin otelcol-contrib "otelcol-contrib version 0.95.0"; CURL_MODE=serve; SERVE_FILE="$GARBAGE_TGZ"
check "otelcol WITH a matching pin, not an archive, binary installed: FATAL, no fallback" "1/yes/never" "$(run_otel)"
check "  fallback did NOT engage" "no" "$(has 'DOWNLOAD FAILED, KEEPING')"
check "  says could not extract" "yes" "$(has 'could not extract otelcol-contrib')"
# otelcol with its pin removed behaves like prometheus does today: keyed on the pin, not the component
eval "$(unpin_otel)"
reset; mkbin otelcol-contrib "otelcol-contrib version 0.95.0"; CURL_MODE=serve; SERVE_FILE="$GARBAGE_TGZ"
check "otelcol with NO pin, not an archive, binary installed: falls back (the rule follows the pin, not the name)" "0/yes/never" "$(run_otel)"
check "  fallback engaged" "yes" "$(has 'DOWNLOAD FAILED, KEEPING')"
eval "$INSTALL_OTELCOL_SRC"
reset

# die_download_failed is the shared helper whose whole job is to end the run. It must never exit 0
# whatever its caller passes, and must keep a real failing status (curl's / tar's) when given one.
dd_rc() { local r=0; ( die_download_failed prometheus /x/prometheus "what failed" "$1" "$2" ) > /dev/null 2>&1 || r=$?; echo "$r"; }
check "die_download_failed with rc=0 still exits non-zero (a future caller cannot turn a fatal path into success)" "1" "$(dd_rc 0 1)"
check "  also for the --force-download wording (keep_rc=2)" "1" "$(dd_rc 0 2)"
check "  an empty rc is non-zero too" "1" "$(dd_rc '' 1)"
check "  a real failing status passes through unchanged (22)" "22" "$(dd_rc 22 1)"
# pin_arch must refuse a substitution that would match nothing, not silently return the source unchanged.
pa_rc=0; ( pin_arch "$DOWNLOAD_PROMETHEUS_SRC" sha256_linux no_such_arch abc ) > /dev/null 2>&1 || pa_rc=$?
check "pin_arch refuses a substitution that matches nothing" "1" "$pa_rc"

echo ""
echo "--- 4. structure: the skip is consulted first, against the INSTALLED path ---"
check "download_prometheus consults \$BASEDIR/bin/prometheus" "yes" "$(grep -q 'skip_download_if_present prometheus "\$BASEDIR/bin/prometheus"' <<<"$DOWNLOAD_PROMETHEUS_SRC" && echo yes || echo no)"
check "install_otelcol consults \$BASEDIR/bin/otelcol-contrib" "yes" "$(grep -q 'skip_download_if_present otelcol-contrib "\$BASEDIR/bin/otelcol-contrib"' <<<"$INSTALL_OTELCOL_SRC" && echo yes || echo no)"
prom_skip_line=$(grep -n 'skip_download_if_present' <<<"$DOWNLOAD_PROMETHEUS_SRC" | head -1 | cut -d: -f1 || true)
prom_curl_line=$(grep -n 'curl ' <<<"$DOWNLOAD_PROMETHEUS_SRC" | grep -v '^\s*#' | head -1 | cut -d: -f1 || true)
check "prometheus: skip check precedes the first curl" "yes" "$([[ -n "$prom_skip_line" && -n "$prom_curl_line" && "$prom_skip_line" -lt "$prom_curl_line" ]] && echo yes || echo no)"
otel_skip_line=$(grep -n 'skip_download_if_present' <<<"$INSTALL_OTELCOL_SRC" | head -1 | cut -d: -f1 || true)
otel_curl_line=$(grep -n 'curl \|git clone' <<<"$INSTALL_OTELCOL_SRC" | grep -v '^\s*#' | head -1 | cut -d: -f1 || true)
check "otelcol: skip check precedes the first curl/git clone" "yes" "$([[ -n "$otel_skip_line" && -n "$otel_curl_line" && "$otel_skip_line" -lt "$otel_curl_line" ]] && echo yes || echo no)"
check "install.sh forwards --force-download to installrunner" "yes" "$(grep -qE 'FORCE_DOWNLOAD -eq 1 \]\] && INSTALL_ARGS\+=\("--force-download"\)' "$SCRIPT_DIR/../install.sh" && echo yes || echo no)"
check "--force-download is parsed" "yes" "$(grep -q -- '--force-download).*FORCE_DOWNLOAD=1' "$INSTALLRUNNER" && echo yes || echo no)"

echo ""
echo "--- 5. the extraction guard refuses what it did not expect (children run against synthetic files) ---"
# Each case writes a small synthetic installrunner.sh with one defect, runs THIS script
# against it as a child, and requires: non-zero exit, a REFUSED line naming the guard,
# and that the canary, a top-level `touch` placed where an unguarded eval would run it,
# never fired. Synthetic files, never copies of the real installer, so a guard failure
# here can run nothing worse than `touch`.
if [[ -z "${SKIP_GUARD_SELFTEST:-}" ]]; then
    CANARY="$TMPDIR/canary"
    good_fns() {
        cat <<'GOOD'
version_lt() {
    [[ "$1" == "$2" ]] && return 1
    return 1
}
installed_version() {
    printf '%s' "1.2.3"
}
skip_download_if_present() {
    return 1
}
die_download_failed() {
    exit 1
}
keep_existing_after_failed_download() {
    return 1
}
download_prometheus() {
    local tmp builddir="$1"
    tmp="$(mktemp -d)"
    trap 'rm -rf "$tmp"' RETURN
    cp "$tmp/prometheus" "$builddir/prometheus"
}
install_otelcol() {
    return 0
}
GOOD
    }
    guard_case() {
        local desc="$1" want="$2" file="$3" out rc=0
        rm -f "$CANARY"
        out=$(INSTALLRUNNER_UNDER_TEST="$file" SKIP_GUARD_SELFTEST=1 bash "${BASH_SOURCE[0]}" 2>&1) || rc=$?
        check "$desc: exits non-zero" "nonzero" "$([[ "$rc" -ne 0 ]] && echo nonzero || echo "rc=$rc")"
        check "$desc: REFUSED naming guard (${want//\\|/ or })" "yes" "$(grep -q "^REFUSED: .*guard '\\($want\\)'" <<<"$out" && echo yes || echo no)"
        check "$desc: canary did not fire (nothing eval'd)" "no" "$([[ -e "$CANARY" ]] && echo FIRED || echo no)"
    }
    mut() { # mut <file> <sed-script-on-good>
        good_fns | sed "$2" > "$1"
    }
    F="$TMPDIR/m-unterminated.sh"
    { good_fns | sed '/^skip_download_if_present() {/,/^}/ s/^}$/    }/'; echo "touch \"$CANARY\""; } > "$F"
    guard_case "unterminated function followed by top-level code" "terminator\\|no column-0 code" "$F"
    F="$TMPDIR/m-truncated.sh"
    { good_fns | sed '/^install_otelcol() {/,$d'; echo 'install_otelcol() {'; echo '    local x'; } > "$F"
    guard_case "file truncated mid-function" terminator "$F"
    F="$TMPDIR/m-runaway.sh"
    { good_fns | sed '/^version_lt() {/q'; for _ in $(seq 1 400); do echo '    :'; done; echo '}'; good_fns | sed '1,/^}/d'; } > "$F"
    guard_case "terminated but absurdly long" "line ceiling" "$F"
    F="$TMPDIR/m-col0.sh"
    { good_fns | sed '/^installed_version() {/q'; echo "touch \"$CANARY\""; echo '    printf x'; echo '}'; good_fns | sed '1,/^installed_version() {/d' | sed '1,/^}/d'; } > "$F"
    guard_case "column-0 statement inside a function body" "no column-0 code" "$F"
    F="$TMPDIR/m-sudo.sh"
    mut "$F" 's/^    printf .%s. "1.2.3"$/    sudo true/'
    guard_case "sudo inside a helper" denylist "$F"
    F="$TMPDIR/m-rmrf.sh"
    mut "$F" 's|^    cp "\$tmp/prometheus" "\$builddir/prometheus"$|    rm -rf /usr/local/go|'
    guard_case "rm -rf of anything but \$tmp" "rm -rf" "$F"
    F="$TMPDIR/m-dup.sh"
    { good_fns; echo 'version_lt() {'; echo '    return 0'; echo '}'; } > "$F"
    guard_case "duplicate definition" "one header" "$F"
    F="$TMPDIR/m-missing.sh"
    good_fns | sed '/^install_otelcol() {/,/^}/d' > "$F"
    guard_case "function absent" "one header" "$F"
    F="$TMPDIR/m-helper-curl.sh"
    mut "$F" 's/^    printf .%s. "1.2.3"$/    curl -fsSL http:\/\/example.invalid/'
    guard_case "download command in a pure helper" "helper scope" "$F"
    F="$TMPDIR/m-cp-dest.sh"
    mut "$F" 's|^    cp "\$tmp/prometheus" "\$builddir/prometheus"$|    cp "$tmp/prometheus" /usr/local/bin/prometheus|'
    guard_case "cp in a downloader writing outside builddir" "cp destination" "$F"
fi

echo ""
echo "examined=$examined pass=$pass fail=$fail"
if [[ "$fail" -ne 0 || "$examined" -eq 0 ]]; then
    exit 1
fi
