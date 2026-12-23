package backend

import (
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
)

// This file reads the counters behind the admin performance block. Every value
// is optional: outside Linux, or in a sandbox that hides /proc or the cgroup
// files, the field stays nil and the panel shows it as unknown.
//
// CPU figures are cumulative seconds. The panel derives a percentage from two
// samples, so nothing has to run here while nobody is watching.

// linuxUserHZ is the tick unit of /proc stat files. The kernel reports 100 to
// user space on every architecture the project is built for.
const linuxUserHZ = 100

// Scope is "host" for the whole
// machine and "cgroup" when a container or service limit is the real ceiling.
type cpuSample struct {
	Scope       string   `json:"scope"`
	Cores       float64  `json:"cores"`
	UsedSeconds *float64 `json:"usedSeconds"`
}

type memorySample struct {
	Scope string `json:"scope"`
	Limit int64  `json:"limit"`
	Used  *int64 `json:"used"`
}

type hostSample struct {
	// ProcessCores is what this process may use: affinity mask and CPU quota.
	ProcessCores      float64
	ProcessCPUSeconds *float64
	ProcessMemory     *int64
	CPU               cpuSample
	Memory            memorySample
	Limits            hostLimits
}

func readHostSample(read func(string) ([]byte, error), numCPU, pageSize int) hostSample {
	limits := readHostLimits(read)
	file := func(path string) string {
		b, _ := read(path)
		return string(b)
	}
	sample := hostSample{Limits: limits, ProcessCores: float64(numCPU)}
	sample.ProcessCPUSeconds = parseProcessCPU(file("/proc/self/stat"))
	if f := strings.Fields(file("/proc/self/statm")); len(f) > 1 {
		if pages := positiveLimit(f[1]); pages > 0 {
			rss := pages * int64(pageSize)
			sample.ProcessMemory = &rss
		}
	}

	// numCPU is the affinity mask, which can be smaller than the machine. Whether
	// a quota is the real ceiling depends on the machine; what the container can
	// reach is the smaller of quota and mask.
	hostUsed, hostCores := parseHostCPU(file("/proc/stat"))
	if hostCores == 0 {
		hostCores = numCPU
	}
	if limits.quota > 0 {
		sample.ProcessCores = min(sample.ProcessCores, limits.quota)
	}
	if limits.quota > 0 && limits.quota < float64(hostCores) {
		sample.CPU = cpuSample{Scope: "cgroup", Cores: sample.ProcessCores, UsedSeconds: cgroupCPUSeconds(file, limits.cpuDir)}
	} else {
		sample.CPU = cpuSample{Scope: "host", Cores: float64(hostCores), UsedSeconds: hostUsed}
	}

	sample.Memory = memorySample{Scope: "host", Limit: limits.memory}
	if limits.memoryDir != "" {
		sample.Memory.Scope = "cgroup"
		sample.Memory.Used = cgroupMemoryUsed(file, limits.memoryDir)
	} else if available, ok := meminfoBytes(file("/proc/meminfo"), "MemAvailable:"); ok && limits.memory > 0 {
		used := max(0, limits.memory-available)
		sample.Memory.Used = &used
	}
	return sample
}

func currentHostSample() hostSample {
	return readHostSample(os.ReadFile, runtime.NumCPU(), os.Getpagesize())
}

// parseProcessCPU adds utime and stime. The command name may contain spaces and
// parentheses, so fields are counted from the last closing one.
func parseProcessCPU(stat string) *float64 {
	end := strings.LastIndexByte(stat, ')')
	if end < 0 {
		return nil
	}
	f := strings.Fields(stat[end+1:])
	if len(f) < 13 {
		return nil
	}
	user, err1 := strconv.ParseUint(f[11], 10, 64)
	system, err2 := strconv.ParseUint(f[12], 10, 64)
	if err1 != nil || err2 != nil {
		return nil
	}
	seconds := float64(user+system) / linuxUserHZ
	return &seconds
}

// parseHostCPU returns the busy time of all cores together and the core count.
func parseHostCPU(stat string) (*float64, int) {
	var busy *float64
	cores := 0
	for _, line := range strings.Split(stat, "\n") {
		f := strings.Fields(line)
		if len(f) == 0 || !strings.HasPrefix(f[0], "cpu") {
			continue
		}
		if f[0] != "cpu" {
			cores++
			continue
		}
		if len(f) < 5 {
			continue
		}
		var ticks uint64
		valid := true
		// user nice system idle iowait irq softirq steal; guest time is already
		// part of user, and idle and iowait are not work.
		for i, value := range f[1:min(len(f), 9)] {
			n, err := strconv.ParseUint(value, 10, 64)
			if err != nil {
				valid = false
				break
			}
			if i != 3 && i != 4 {
				ticks += n
			}
		}
		if valid {
			seconds := float64(ticks) / linuxUserHZ
			busy = &seconds
		}
	}
	return busy, cores
}

func cgroupCPUSeconds(file func(string) string, dir string) *float64 {
	if usec, ok := keyedValue(file(filepath.Join(dir, "cpu.stat")), "usage_usec"); ok {
		seconds := float64(usec) / 1e6
		return &seconds
	}
	// cgroup v1 mounts cpu and cpuacct together on every common distribution.
	nsec, err := strconv.ParseInt(strings.TrimSpace(file(filepath.Join(dir, "cpuacct.usage"))), 10, 64)
	if err != nil {
		return nil
	}
	seconds := float64(nsec) / 1e9
	return &seconds
}

// cgroupMemoryUsed leaves out inactive page cache, which the kernel gives back
// under pressure. Docker reports container memory the same way.
func cgroupMemoryUsed(file func(string) string, dir string) *int64 {
	name, cacheKey := "memory.current", "inactive_file"
	raw := strings.TrimSpace(file(filepath.Join(dir, name)))
	if raw == "" {
		name, cacheKey = "memory.usage_in_bytes", "total_inactive_file"
		raw = strings.TrimSpace(file(filepath.Join(dir, name)))
	}
	used, err := strconv.ParseInt(raw, 10, 64)
	if err != nil {
		return nil
	}
	if cache, ok := keyedValue(file(filepath.Join(dir, "memory.stat")), cacheKey); ok {
		used = max(0, used-cache)
	}
	return &used
}

func keyedValue(text, key string) (int64, bool) {
	for _, line := range strings.Split(text, "\n") {
		if f := strings.Fields(line); len(f) == 2 && f[0] == key {
			n, err := strconv.ParseInt(f[1], 10, 64)
			return n, err == nil
		}
	}
	return 0, false
}

func meminfoBytes(text, key string) (int64, bool) {
	for _, line := range strings.Split(text, "\n") {
		if f := strings.Fields(line); len(f) == 3 && f[0] == key && f[2] == "kB" {
			n, err := strconv.ParseInt(f[1], 10, 64)
			return n * 1024, err == nil
		}
	}
	return 0, false
}
