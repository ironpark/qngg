package main

import (
	"bufio"
	"os"
	"os/exec"
	"runtime"
	"runtime/debug"
	"strconv"
	"strings"

	wasmtime "github.com/ironpark/wasmtime-pure-go"
)

const unknown = "unknown"

// machine describes where the report was made.
type machine struct {
	OS, Arch string
	CPU      string
	CPUs     int
	Memory   string
	Go       string
	Wasmtime string
	Commit   string // the qngg checkout's commit, "+dirty" if modified
}

func machineInfo() machine {
	m := machine{
		OS: runtime.GOOS, Arch: runtime.GOARCH, CPUs: runtime.NumCPU(),
		Go: runtime.Version(), Wasmtime: wasmtime.Version, CPU: unknown, Memory: unknown,
	}

	switch runtime.GOOS {
	case osDarwin:
		if s := command("sysctl", "-n", "machdep.cpu.brand_string"); s != "" {
			m.CPU = s
		}

		if n, err := strconv.ParseUint(command("sysctl", "-n", "hw.memsize"), 10, 64); err == nil {
			m.Memory = strconv.FormatUint(n>>30, 10) + " GiB"
		}
	case osLinux:
		m.CPU = procField("/proc/cpuinfo", "model name")

		if kb := strings.TrimSuffix(procField("/proc/meminfo", "MemTotal"), " kB"); kb != "" {
			if n, err := strconv.ParseUint(strings.TrimSpace(kb), 10, 64); err == nil {
				m.Memory = strconv.FormatUint(n>>20, 10) + " GiB"
			}
		}
	}

	m.Commit = command("git", "rev-parse", "--short", "HEAD")
	if m.Commit == "" {
		if bi, ok := debug.ReadBuildInfo(); ok {
			for _, s := range bi.Settings {
				if s.Key == "vcs.revision" {
					m.Commit = s.Value
				}
			}
		}
	} else if command("git", "status", "--porcelain", "--untracked-files=no") != "" {
		m.Commit += "+dirty"
	}

	return m
}

// loadAverage returns the 1, 5 and 15 minute load averages, or "unknown".
func loadAverage() string {
	var s string

	switch runtime.GOOS {
	case osDarwin:
		s = strings.Trim(command("sysctl", "-n", "vm.loadavg"), "{} ")
	case osLinux:
		if data, err := os.ReadFile("/proc/loadavg"); err == nil {
			if f := strings.Fields(string(data)); len(f) >= 3 {
				s = strings.Join(f[:3], " ")
			}
		}
	}

	if s == "" {
		return unknown
	}

	return s
}

// command returns the trimmed output of a command, or "" if it fails.
func command(name string, args ...string) string {
	out, err := exec.Command(name, args...).Output() //nolint:noctx // short local queries
	if err != nil {
		return ""
	}

	return strings.TrimSpace(string(out))
}

// procField returns the value of the first "key: value" line of a /proc file.
func procField(path, key string) string {
	f, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer f.Close()

	sc := bufio.NewScanner(f)
	for sc.Scan() {
		k, v, ok := strings.Cut(sc.Text(), ":")
		if ok && strings.TrimSpace(k) == key {
			return strings.TrimSpace(v)
		}
	}

	return ""
}
