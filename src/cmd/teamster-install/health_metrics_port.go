package main

import (
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// defaultHealthMetricsPort is where a fresh install first tries to put the
// health-collector's Prometheus /metrics listener. It is kept at 9126 rather
// than moved because every existing install's prometheus.yaml already scrapes
// it there; a host where something else holds 9126 (e.g. another exporter)
// gets the next free port instead, recorded in teamster.yaml so it stays put.
const defaultHealthMetricsPort = 9126

// portProbe is what resolveHealthMetricsPort needs from the host, injectable so
// the decision is testable without binding real ports.
type portProbe struct {
	bound func(port int) bool     // something is listening on the port
	owner func(port int) listener // best-effort listener identity, zero if unknown
	free  func(start int) int     // first free port at or after start
	ours  func(l listener) bool   // the listener is this install's health-collector
}

// listener identifies the process holding a port. ss only reports the kernel
// comm, truncated to 15 characters ("health-collecto"), so Exe (read from
// /proc/<pid>/exe) is what actually identifies our own collector.
type listener struct {
	Name string // comm as ss prints it
	PID  int
	Exe  string // /proc/<pid>/exe target, "" if unreadable
}

func (l listener) known() bool { return l.Name != "" || l.Exe != "" || l.PID != 0 }

func (l listener) label() string {
	switch {
	case l.Exe != "":
		return fmt.Sprintf("%s (pid %d)", l.Exe, l.PID)
	case l.Name != "":
		return l.Name
	}
	return "another process"
}

func hostPortProbe(basedir string) portProbe {
	return portProbe{bound: portBound, owner: portOwner, free: findFreePort,
		ours: func(l listener) bool { return isOurCollector(l, basedir) }}
}

const collectorBinary = "health-collector"

// isOurCollector reports whether l is the health-collector installed under
// basedir. The executable path decides (a binary replaced by the upgrade reads
// "... (deleted)" in /proc, which still names the same path); only when it is
// unreadable (another user's process) does the truncated comm
// count, and then only as a long prefix of the real name, so "health-collecto"
// matches and an unrelated "health-check" does not.
func isOurCollector(l listener, basedir string) bool {
	want := filepath.Join(basedir, "bin", collectorBinary)
	if l.Exe != "" {
		return samePath(strings.TrimSuffix(l.Exe, " (deleted)"), want)
	}
	return len(l.Name) >= 14 && strings.HasPrefix(collectorBinary, l.Name)
}

func samePath(a, b string) bool {
	if filepath.Clean(a) == filepath.Clean(b) {
		return true
	}
	ra, errA := filepath.EvalSymlinks(a)
	rb, errB := filepath.EvalSymlinks(b)
	return errA == nil && errB == nil && ra == rb
}

// resolveHealthMetricsPort decides the health-collector metrics port and any
// warning to show the operator. prior is the teamster.yaml
// health-collector.metrics_port value (0 = not chosen yet). An operator-chosen
// value is never changed, only warned about when something else holds it. With
// no value, 9126 is used unless a listener that is not our own health-collector
// holds it, in which case the next free port is chosen. An unknown listener
// (owner lookup unavailable) is not assumed foreign: the default is kept with a
// warning, since it may be this collector from the previous install.
func resolveHealthMetricsPort(prior int, p portProbe) (port int, warning string) {
	candidate := prior
	if candidate == 0 {
		candidate = defaultHealthMetricsPort
	}
	if !p.bound(candidate) {
		return candidate, ""
	}
	owner := p.owner(candidate)
	if owner.known() && p.ours != nil && p.ours(owner) {
		return candidate, "" // our own collector from the previous install
	}
	suggest := p.free(candidate + 1)
	switch {
	case prior != 0:
		return prior, fmt.Sprintf("health-collector metrics port %d (teamster.yaml health-collector.metrics_port) is already in use by %s; "+
			"the collector will log a warning and serve no /metrics. Set health-collector.metrics_port to a free port such as %d and re-install",
			prior, owner.label(), suggest)
	case !owner.known():
		return candidate, fmt.Sprintf("health-collector metrics port %d is in use by a process that could not be identified; it may be the previous "+
			"health-collector. If the collector logs 'metrics listener disabled', set health-collector.metrics_port in teamster.yaml (free port: %d) and re-install",
			candidate, suggest)
	default:
		return suggest, fmt.Sprintf("port %d is in use by %s; health-collector /metrics will use port %d instead (recorded as health-collector.metrics_port in teamster.yaml; "+
			"edit it to choose another)", candidate, owner.label(), suggest)
	}
}

// resolveAndAnnounceHealthMetricsPort resolves against the real host and prints
// any warning loudly to stderr and the debug log.
func resolveAndAnnounceHealthMetricsPort(prior int, basedir string) int {
	port, warning := resolveHealthMetricsPort(prior, hostPortProbe(basedir))
	if port != prior || prior == 0 {
		allocatedPorts[port] = true
	}
	if warning != "" {
		fmt.Fprintf(os.Stderr, "\n*** WARNING: %s\n\n", warning)
		dlog("WARN", "teamster-install.health-metrics-port", warning)
	}
	return port
}

// portBound reports whether a TCP listener already holds the port.
func portBound(port int) bool {
	ln, err := net.Listen("tcp", fmt.Sprintf(":%d", port))
	if err != nil {
		return true
	}
	ln.Close()
	return false
}

var ssUsersRe = regexp.MustCompile(`users:\(\("([^"]+)",pid=(\d+)`)

// parseSSOwner extracts the first process name and pid from `ss -ltnp` output.
func parseSSOwner(out string) (name string, pid int) {
	m := ssUsersRe.FindStringSubmatch(out)
	if m == nil {
		return "", 0
	}
	pid, _ = strconv.Atoi(m[2])
	return m[1], pid
}

// portOwner identifies the process listening on the port (best effort: ss may
// be missing, or the listener may belong to another user, in which case the
// executable is unreadable and only the truncated comm is known).
func portOwner(port int) listener {
	res := make(chan listener, 1)
	go func() {
		out, err := exec.Command("ss", "-H", "-ltnp", fmt.Sprintf("sport = :%d", port)).Output()
		if err != nil {
			res <- listener{}
			return
		}
		name, pid := parseSSOwner(string(out))
		l := listener{Name: name, PID: pid}
		if pid > 0 {
			if exe, err := os.Readlink(fmt.Sprintf("/proc/%d/exe", pid)); err == nil {
				l.Exe = exe
			}
		}
		res <- l
	}()
	select {
	case l := <-res:
		return l
	case <-time.After(3 * time.Second):
		return listener{}
	}
}

// withMetricsAddr adds --metrics-addr=:<port> to the health-collector ExecStart
// of a unit file (a no-op when the port is 0, i.e. never resolved).
func withMetricsAddr(unit string, port int) string {
	if port <= 0 {
		return unit
	}
	return strings.Replace(unit, "/bin/health-collector\n", fmt.Sprintf("/bin/health-collector --metrics-addr=:%d\n", port), 1)
}
