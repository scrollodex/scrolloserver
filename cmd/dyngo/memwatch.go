package main

// Debugging aids for figuring out why the container dies
// ("component hugo-poly exited with code: 128" on DigitalOcean App Platform).
//
// Everything here logs to stderr via diagLog (NOT the standard "log" package,
// because theJob() redirects that to public/buildlog.txt during builds).
// stderr is what shows up in `doctl apps logs ... --type run`.
//
// It records:
//   - the container's cgroup memory limit/usage/peak and OOM-kill counters,
//     periodically (fast while a build runs) and whenever the OOM counters change;
//   - any termination signal dyngo receives (e.g. SIGTERM from the platform);
//   - Go runtime memory stats for dyngo itself.
//
// The DYNGO_DIAG environment variable controls how much is logged:
//   - "on": everything above.
//   - "quiet" (or unset): only the rare lines (START, JOB, MEM EVENTS
//     CHANGED, SIGNAL); no periodic MEM/PROCS samples.
//   - "off": nothing.
//
// Note: on DigitalOcean App Platform the container sees cgroup v1 with no
// memory limit (max=2^63), no peak, and no OOM counters, so the "cgroup:"
// figures there are not meaningful. START logs what is actually exposed.

import (
	"fmt"
	"io"
	"log"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"time"
)

var diagLog = log.New(os.Stderr, "DIAG ", log.LstdFlags|log.Lmicroseconds|log.LUTC)

// diagMode is "on", "quiet" or "off"; see DYNGO_DIAG above.
var diagMode = parseDiagMode(os.Getenv("DYNGO_DIAG"))

func parseDiagMode(s string) string {
	switch m := strings.ToLower(strings.TrimSpace(s)); m {
	case "", "quiet":
		return "quiet"
	case "on", "off":
		return m
	default:
		fmt.Fprintf(os.Stderr, "DIAG unknown DYNGO_DIAG=%q, using \"quiet\"\n", s)
		return "quiet"
	}
}

// buildActive is set while theJob runs so the watcher samples more often.
var buildActive atomic.Bool

// cgroup v2 files, with cgroup v1 fallbacks.
var cgroupFiles = []struct{ name, v2, v1 string }{
	{"max", "/sys/fs/cgroup/memory.max", "/sys/fs/cgroup/memory/memory.limit_in_bytes"},
	{"current", "/sys/fs/cgroup/memory.current", "/sys/fs/cgroup/memory/memory.usage_in_bytes"},
	{"peak", "/sys/fs/cgroup/memory.peak", "/sys/fs/cgroup/memory/memory.max_usage_in_bytes"},
	{"swap.max", "/sys/fs/cgroup/memory.swap.max", ""},
}

func readTrim(path string) string {
	if path == "" {
		return ""
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(b))
}

// mib renders a byte count as MiB; passes through non-numbers like "max".
func mib(s string) string {
	n, err := strconv.ParseUint(s, 10, 64)
	if err != nil {
		return s
	}
	return fmt.Sprintf("%.1fMiB", float64(n)/(1<<20))
}

// oomEvents returns the cgroup's memory event counters as one line,
// e.g. "low=0 high=0 max=12 oom=1 oom_kill=1".
func oomEvents() string {
	if s := readTrim("/sys/fs/cgroup/memory.events"); s != "" {
		return strings.Join(strings.Fields(s), " ")
	}
	// cgroup v1
	s := readTrim("/sys/fs/cgroup/memory/memory.oom_control")
	if f := readTrim("/sys/fs/cgroup/memory/memory.failcnt"); f != "" {
		s += " failcnt " + f
	}
	return strings.Join(strings.Fields(s), " ")
}

// memSnapshot is a one-line summary of container and dyngo memory.
func memSnapshot() string {
	var b strings.Builder
	b.WriteString("cgroup:")
	for _, f := range cgroupFiles {
		v := readTrim(f.v2)
		if v == "" {
			v = readTrim(f.v1)
		}
		if v == "" {
			v = "?"
		}
		fmt.Fprintf(&b, " %s=%s", f.name, mib(v))
	}
	fmt.Fprintf(&b, " | events: %s", oomEvents())

	var ms runtime.MemStats
	runtime.ReadMemStats(&ms)
	fmt.Fprintf(&b, " | dyngo: heap=%.1fMiB sys=%.1fMiB goroutines=%d",
		float64(ms.HeapAlloc)/(1<<20), float64(ms.Sys)/(1<<20), runtime.NumGoroutine())
	fmt.Fprintf(&b, " | build=%v", buildActive.Load())
	return b.String()
}

// processList lists every process in the container with its RSS, so a
// snapshot shows how memory is split between dyngo, hugo, etc.
func processList() string {
	dirs, _ := filepath.Glob("/proc/[0-9]*")
	var parts []string
	for _, d := range dirs {
		status := readTrim(d + "/status")
		if status == "" {
			continue
		}
		var name, rss string
		for _, line := range strings.Split(status, "\n") {
			if v, ok := strings.CutPrefix(line, "Name:"); ok {
				name = strings.TrimSpace(v)
			} else if v, ok := strings.CutPrefix(line, "VmRSS:"); ok {
				rss = strings.Join(strings.Fields(v), "")
			}
		}
		parts = append(parts, fmt.Sprintf("%s(%s)=%s", name, filepath.Base(d), rss))
	}
	return strings.Join(parts, " ")
}

// cgroupListing names the files under /sys/fs/cgroup (and its memory/
// subdirectory, for cgroup v1), to learn what a platform actually exposes.
func cgroupListing() string {
	var parts []string
	for _, dir := range []string{"/sys/fs/cgroup", "/sys/fs/cgroup/memory"} {
		ents, err := os.ReadDir(dir)
		if err != nil {
			parts = append(parts, fmt.Sprintf("%s: %v", dir, err))
			continue
		}
		names := make([]string, len(ents))
		for i, e := range ents {
			names[i] = e.Name()
		}
		parts = append(parts, fmt.Sprintf("%s: %s", dir, strings.Join(names, " ")))
	}
	return strings.Join(parts, " | ")
}

// startDiagnostics logs the environment once, then watches memory and signals.
func startDiagnostics() {
	if diagMode == "off" {
		// Also silences the JOB lines that jobber.go logs via diagLog.
		diagLog.SetOutput(io.Discard)
		return
	}
	diagLog.Printf("START DYNGO_DIAG=%s pid=%d ppid=%d go=%s numcpu=%d GOMAXPROCS=%d",
		diagMode, os.Getpid(), os.Getppid(), runtime.Version(), runtime.NumCPU(), runtime.GOMAXPROCS(0))
	diagLog.Printf("START %s", memSnapshot())
	diagLog.Printf("START procs: %s", processList())
	diagLog.Printf("START /proc/self/cgroup: %s", strings.Join(strings.Fields(readTrim("/proc/self/cgroup")), " "))
	diagLog.Printf("START cgroupfs: %s", cgroupListing())

	go watchMemory()
	go watchSignals()
}

func watchMemory() {
	lastEvents := oomEvents()
	lastLog := time.Time{}
	for {
		// Sample often during a build so we catch the climb before a kill.
		if buildActive.Load() && diagMode == "on" {
			time.Sleep(2 * time.Second)
		} else {
			time.Sleep(15 * time.Second)
		}
		active := buildActive.Load()

		ev := oomEvents()
		changed := ev != lastEvents
		if changed {
			diagLog.Printf("MEM EVENTS CHANGED: was [%s] now [%s]", lastEvents, ev)
			lastEvents = ev
		}
		// While building: every sample. Idle: every 5 minutes. In quiet
		// mode, only when the OOM counters change.
		periodic := diagMode == "on" && (active || time.Since(lastLog) >= 5*time.Minute)
		if changed || periodic {
			diagLog.Printf("MEM %s", memSnapshot())
			if active || changed {
				diagLog.Printf("PROCS %s", processList())
			}
			lastLog = time.Now()
		}
	}
}

// watchSignals logs termination signals (to learn whether the platform asked
// us to stop, e.g. after a failed health check) and then re-delivers them so
// the process dies exactly as it would have without this handler.
func watchSignals() {
	ch := make(chan os.Signal, 1)
	signal.Notify(ch, syscall.SIGTERM, syscall.SIGINT, syscall.SIGHUP, syscall.SIGQUIT)
	sig := <-ch
	diagLog.Printf("SIGNAL received %v (%d). %s", sig, sig, memSnapshot())
	diagLog.Printf("SIGNAL procs: %s", processList())
	signal.Reset()
	if s, ok := sig.(syscall.Signal); ok {
		_ = syscall.Kill(os.Getpid(), s)
	}
	time.Sleep(5 * time.Second)
	os.Exit(128 + int(sig.(syscall.Signal)))
}
