package backend

import (
	"os"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"strconv"
	"strings"
)

// Runtime settings are process-wide. Apply once at startup, before loading mappings.
func applyLowRuntime(logger *Logger) {
	limits := readHostLimits(os.ReadFile)
	memSource, cpuSource := "runtime", "runtime"
	if os.Getenv("GOMEMLIMIT") != "" {
		memSource = "environment"
	} else if limits.memory > 0 {
		debug.SetMemoryLimit(lowMemoryLimit(limits.memory))
		memSource = limits.source
	}
	if os.Getenv("GOMAXPROCS") != "" {
		cpuSource = "environment"
	} else if limits.cpus > 0 {
		// NumCPU reflects the process affinity mask at startup on Linux.
		runtime.GOMAXPROCS(min(runtime.GOMAXPROCS(0), runtime.NumCPU(), limits.cpus))
		cpuSource = "cgroup/affinity"
	}
	if logger != nil {
		logger.Infof("resourceProfile=low GOMEMLIMIT=%d bytes (%s, M=%d) GOMAXPROCS=%d (%s)", debug.SetMemoryLimit(-1), memSource, limits.memory, runtime.GOMAXPROCS(0), cpuSource)
	}
}

func lowMemoryLimit(m int64) int64 {
	return max(m/2, min(m/10*7+m%10*7/10, m-(256<<20)))
}

type hostLimits struct {
	memory int64
	source string
	cpus   int
	// quota is the unrounded CPU limit behind cpus. The directories are the
	// cgroups that impose the two limits; empty when nothing below the physical
	// machine does.
	quota             float64
	cpuDir, memoryDir string
}

func readHostLimits(read func(string) ([]byte, error)) hostLimits {
	var limits hostLimits
	file := func(path string) string {
		b, _ := read(path)
		return strings.TrimSpace(string(b))
	}
	for _, line := range strings.Split(file("/proc/meminfo"), "\n") {
		f := strings.Fields(line)
		if len(f) == 3 && f[0] == "MemTotal:" && f[2] == "kB" {
			limits.memory = positiveLimit(f[1]) * 1024
			limits.source = "physical memory"
			break
		}
	}
	groups := map[string]string{}
	for _, line := range strings.Split(file("/proc/self/cgroup"), "\n") {
		parts := strings.SplitN(line, ":", 3)
		if len(parts) == 3 && filepath.IsAbs(parts[2]) {
			for _, controller := range strings.Split(parts[1], ",") {
				groups[controller] = parts[2]
			}
		}
	}
	for _, line := range strings.Split(file("/proc/self/mountinfo"), "\n") {
		left, right, _ := strings.Cut(line, " - ")
		mount, fs := strings.Fields(left), strings.Fields(right)
		if len(mount) < 5 || len(fs) < 3 || (fs[0] != "cgroup" && fs[0] != "cgroup2") {
			continue
		}
		root, base := mount[3], mount[4]
		for _, controller := range []string{"memory", "cpu"} {
			v2 := fs[0] == "cgroup2"
			group := groups[""]
			if !v2 {
				if !strings.Contains(","+fs[2]+",", ","+controller+",") {
					continue
				}
				group = groups[controller]
			}
			if group == "" {
				continue
			}
			// Mount roots can be a subtree. A private cgroup namespace may
			// already report paths relative to that subtree.
			if group == root || strings.HasPrefix(group, root+"/") {
				group = strings.TrimPrefix(group, root)
			} else if root != "/" && group != "/" {
				// Otherwise the mount may show an unrelated subtree, whose limits
				// do not apply here. Every cgroup directory has cgroup.procs.
				if _, err := read(filepath.Join(base, filepath.Clean(group), "cgroup.procs")); err != nil {
					continue
				}
			}
			for dir := filepath.Join(base, filepath.Clean("/"+group)); ; dir = filepath.Dir(dir) {
				if controller == "memory" {
					name := "memory.limit_in_bytes"
					if v2 {
						name = "memory.max"
					}
					if m := positiveLimit(file(filepath.Join(dir, name))); m > 0 && (limits.memory == 0 || m < limits.memory) {
						limits.memory, limits.source, limits.memoryDir = m, name, dir
					}
				} else {
					var quota, period int64
					if v2 {
						f := strings.Fields(file(filepath.Join(dir, "cpu.max")))
						if len(f) == 2 {
							quota, period = positiveLimit(f[0]), positiveLimit(f[1])
						}
					} else {
						quota = positiveLimit(file(filepath.Join(dir, "cpu.cfs_quota_us")))
						period = positiveLimit(file(filepath.Join(dir, "cpu.cfs_period_us")))
					}
					if quota > 0 && period > 0 {
						cpus := max(1, int(quota/period))
						if limits.cpus == 0 || cpus < limits.cpus {
							limits.cpus = cpus
						}
						if exact := float64(quota) / float64(period); limits.quota == 0 || exact < limits.quota {
							limits.quota, limits.cpuDir = exact, dir
						}
					}
				}
				if dir == base || dir == filepath.Dir(dir) {
					break
				}
			}
		}
	}
	return limits
}

func positiveLimit(s string) int64 {
	n, err := strconv.ParseInt(s, 10, 64)
	if err != nil || n <= 0 || n >= 1<<60 {
		return 0
	}
	return n
}
