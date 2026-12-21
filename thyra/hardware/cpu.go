package hardware

import (
	"strings"
)

// x86Levels are the CPU flags each x86-64 microarchitecture level adds, as /proc/cpuinfo
// names them.
var x86Levels = []struct {
	level string
	flags []string
}{
	{"x86-64-v2", []string{"cx16", "lahf_lm", "popcnt", "sse4_1", "sse4_2", "ssse3"}},
	{"x86-64-v3", []string{"avx", "avx2", "bmi1", "bmi2", "f16c", "fma", "abm", "movbe", "xsave"}},
	{"x86-64-v4", []string{"avx512f", "avx512bw", "avx512cd", "avx512dq", "avx512vl"}},
}

// parseCPUInfo reads /proc/cpuinfo: the model, how many sockets, cores and threads, and
// what the flags say.
func parseCPUInfo(text string) CPU {
	var (
		c       CPU
		flags   map[string]bool
		sockets = map[string]bool{}
		cores   = map[string]bool{}
		socket  string
		hasCore bool
	)

	for line := range strings.Lines(text) {
		key, value, ok := strings.Cut(line, ":")
		if !ok {
			continue
		}

		key, value = strings.TrimSpace(key), strings.TrimSpace(value)

		switch key {
		case "processor":
			c.Threads++
			socket = "0"
		case "vendor_id":
			c.Vendor = value
		case "model name":
			c.Model = value
		case "microcode":
			c.Microcode = value
		case "physical id":
			socket = value
			sockets[value] = true
		case "core id":
			hasCore = true
			cores[socket+"/"+value] = true
		case "flags":
			if flags == nil {
				flags = map[string]bool{}
				for f := range strings.FieldsSeq(value) {
					flags[f] = true
				}
			}
		case "CPU implementer":
			if c.Vendor == "" {
				c.Vendor = armImplementers[value]
				if c.Vendor == "" {
					c.Vendor = "arm implementer " + value
				}
			}
		}
	}

	c.Sockets = len(sockets)
	if hasCore {
		c.Cores = len(cores)
	}

	switch {
	case flags["vmx"]:
		c.Virtualisation = "vmx"
	case flags["svm"]:
		c.Virtualisation = "svm"
	}

	if flags != nil && flags["lm"] {
		c.Level = "x86-64-v1"

		for _, l := range x86Levels {
			for _, f := range l.flags {
				if !flags[f] {
					return c
				}
			}

			c.Level = l.level
		}
	}

	return c
}

// armImplementers are the arm64 CPU implementer codes of /proc/cpuinfo.
var armImplementers = map[string]string{
	"0x41": "ARM", "0x42": "Broadcom", "0x43": "Cavium", "0x48": "HiSilicon", "0x4e": "NVIDIA",
	"0x50": "Applied Micro", "0x51": "Qualcomm", "0x61": "Apple", "0xc0": "Ampere",
}
