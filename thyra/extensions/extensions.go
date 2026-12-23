// Package extensions helps with Talos system extensions: it turns what a person types
// into the names the schematic takes, suggests names for a typo, and knows the Talos
// documents some extensions need before they do anything.
package extensions

import (
	"fmt"
	"slices"
	"strings"
)

// Resolve turns typed names into catalogue names: siderolabs/i915 as it stands, i915 to
// the one catalogue name that ends in /i915. A name it can't place is an error that
// suggests what was meant.
func Resolve(catalogue, typed []string) ([]string, error) {
	out := make([]string, 0, len(typed))

	for _, t := range typed {
		t = strings.ToLower(strings.TrimSpace(t))

		name, err := resolve(catalogue, t)
		if err != nil {
			return nil, err
		}

		if !slices.Contains(out, name) {
			out = append(out, name)
		}
	}

	return out, nil
}

func resolve(catalogue []string, t string) (string, error) {
	if slices.Contains(catalogue, t) {
		return t, nil
	}

	var ends []string

	for _, c := range catalogue {
		if strings.HasSuffix(c, "/"+t) {
			ends = append(ends, c)
		}
	}

	if len(ends) == 1 {
		return ends[0], nil
	}

	if len(ends) > 1 {
		return "", fmt.Errorf("%s could be either %s. Type the full name", t, strings.Join(ends, " or "))
	}

	if s := Suggest(catalogue, t); len(s) > 0 {
		return "", fmt.Errorf("there's no extension %s. Did you mean %s?", t, strings.Join(s, ", "))
	}

	return "", fmt.Errorf("there's no extension %s. You can list them all with thyra talos extensions available", t)
}

// Suggest is up to three catalogue names close to typed: those that contain it, then
// those a couple of letters away.
func Suggest(catalogue []string, typed string) []string {
	typed = typed[strings.LastIndex(typed, "/")+1:]

	type match struct {
		name string
		cost int
	}

	var ms []match

	for _, c := range catalogue {
		base := c[strings.LastIndex(c, "/")+1:]

		switch d := distance(base, typed); {
		case len(typed) >= 3 && strings.Contains(base, typed):
			ms = append(ms, match{c, 0})
		case d <= 2 || d <= len(typed)/4:
			ms = append(ms, match{c, d})
		}
	}

	slices.SortStableFunc(ms, func(a, b match) int { return a.cost - b.cost })

	out := []string{}

	for _, m := range ms[:min(3, len(ms))] {
		out = append(out, m.name)
	}

	return out
}

// distance is the Levenshtein distance between a and b.
func distance(a, b string) int {
	prev := make([]int, len(b)+1)
	cur := make([]int, len(b)+1)

	for j := range prev {
		prev[j] = j
	}

	for i := 1; i <= len(a); i++ {
		cur[0] = i

		for j := 1; j <= len(b); j++ {
			cost := 1
			if a[i-1] == b[j-1] {
				cost = 0
			}

			cur[j] = min(prev[j]+1, cur[j-1]+1, prev[j-1]+cost)
		}

		prev, cur = cur, prev
	}

	return prev[len(b)]
}

// Config is what an extension needs besides itself: Talos documents that start or
// configure it.
type Config struct {
	// Docs are the Talos documents, with comments, ready for a file of their own.
	Docs string
	// Secret: the documents need a secret (an auth key, a password) where they say
	// CHANGE-ME, and the file is in git.
	Secret bool
}

// ConfigFor is the configuration an official extension needs to do anything, as its
// README in siderolabs/extensions has it, for those that need some.
func ConfigFor(name string) (Config, bool) {
	c, ok := configs[name]

	return c, ok
}

var configs = map[string]Config{
	"siderolabs/lldpd": {Docs: `# lldpd tells the switch which port each machine is on (LLDP).
apiVersion: v1alpha1
kind: ExtensionServiceConfig
name: lldpd
configFiles:
  - content: |
      configure lldp portidsubtype ifname
      unconfigure lldp management-addresses-advertisements
      unconfigure lldp capabilities-advertisements
    mountPath: /usr/local/etc/lldpd/lldpd.conf
`},
	"siderolabs/nut-client": {Secret: true, Docs: `# nut-client shuts the machine down when the UPS runs low. Fill in the NUT server
# (host or IP), its user and password: this file is in git, so use a user that may only
# monitor.
apiVersion: v1alpha1
kind: ExtensionServiceConfig
name: nut-client
configFiles:
  - content: |-
      MONITOR ups@CHANGE-ME-HOST 1 CHANGE-ME-USER CHANGE-ME-PASSWORD secondary
      SHUTDOWNCMD "/sbin/poweroff"
    mountPath: /usr/local/etc/nut/upsmon.conf
`},
	"siderolabs/tailscale": {Secret: true, Docs: `# tailscale joins the machine to your tailnet. The auth key goes in git with this
# file: use a one-off, pre-approved key that expires soon.
apiVersion: v1alpha1
kind: ExtensionServiceConfig
name: tailscale
environment:
  - TS_AUTHKEY=CHANGE-ME
`},
	"siderolabs/cloudflared": {Secret: true, Docs: `# cloudflared runs a Cloudflare Tunnel. The tunnel token goes in git with this file.
apiVersion: v1alpha1
kind: ExtensionServiceConfig
name: cloudflared
environment:
  - TUNNEL_TOKEN=CHANGE-ME
  - TUNNEL_METRICS=localhost:2000
`},
	"siderolabs/zfs": {Docs: `# The zfs module isn't loaded until asked for.
apiVersion: v1alpha1
kind: KernelModuleConfig
name: zfs
`},
	"siderolabs/binfmt-misc": {Docs: `# binfmt_misc runs binaries of other architectures (with QEMU in a container).
apiVersion: v1alpha1
kind: KernelModuleConfig
name: binfmt_misc
`},
}

// README is the extension's README in siderolabs/extensions at version, or "" when it
// has none Thyra knows of.
func README(name, version string) string {
	dir, ok := readmes[name[strings.LastIndex(name, "/")+1:]]
	if !ok || !strings.HasPrefix(name, "siderolabs/") {
		return ""
	}

	return "https://github.com/siderolabs/extensions/blob/" + version + "/" + dir + "/README.md"
}

// readmes are the extensions with a README, and the folder it is in, from
// siderolabs/extensions v1.15.0-rc.0.
var readmes = map[string]string{
	"acr-credential-provider":           "container-runtime/acr-credential-provider",
	"amazon-ena":                        "drivers/amazon-ena",
	"amd-npu":                           "drm/amd-npu",
	"binfmt-misc":                       "misc/binfmt-misc",
	"bird2":                             "network/bird2",
	"btrfs":                             "storage/btrfs",
	"cachefilesd":                       "storage/cachefilesd",
	"chelsio-drivers":                   "drivers/chelsio",
	"cloudflared":                       "network/cloudflared",
	"crun":                              "container-runtime/crun",
	"dvb-cx23885":                       "dvb/cx23885",
	"dvb-m88ds3103":                     "dvb/dvb-m88ds3103",
	"dvb-pt3":                           "dvb/pt3",
	"dvb-usb-dvbsky":                    "dvb/dvb-usb-dvbsky",
	"ecr-credential-provider":           "container-runtime/ecr-credential-provider",
	"erofs":                             "storage/erofs",
	"gasket-driver":                     "drivers/gasket",
	"gpio-pinctrl":                      "drivers/gpio-pinctrl",
	"gvisor":                            "container-runtime/gvisor",
	"gvisor-debug":                      "container-runtime/gvisor-debug",
	"hailort":                           "drivers/hailort",
	"hailort-v5":                        "drivers/hailort/v5",
	"harbor-credential-provider":        "container-runtime/harbor-credential-provider",
	"hello-world-service":               "examples/hello-world-service",
	"hyperv-guest-agent":                "guest-agents/hyperv-guest-agent",
	"intel-hd-audio":                    "drivers/intel-hd-audio",
	"iscsi-tools":                       "storage/iscsi-tools",
	"joydev":                            "drivers/joydev",
	"kata-containers":                   "container-runtime/kata-containers",
	"kata-containers-nvidia-gpu-snp":    "container-runtime/kata-containers-nvidia-gpu-snp",
	"kata-containers-snp":               "container-runtime/kata-containers-snp",
	"kubelet-credential-provider-vault": "container-runtime/kubelet-credential-provider-vault",
	"lldpd":                             "network/lldpd",
	"mdadm":                             "storage/mdadm",
	"mei":                               "drivers/mei",
	"mellanox-mstflint":                 "drivers/mellanox-mstflint",
	"metal-agent":                       "guest-agents/metal-agent",
	"multipath-tools":                   "storage/multipath-tools",
	"nebula":                            "network/nebula",
	"netbird":                           "network/netbird",
	"newt":                              "network/newt",
	"nfs-server":                        "storage/nfs-server",
	"nfs-utils":                         "storage/nfs-utils",
	"nfsrahead":                         "storage/nfsrahead",
	"nut-client":                        "power/nut-client",
	"nvidia-gdrdrv-device":              "nvidia-gpu/nvidia-gdrdrv-device",
	"nvidia-tegra-nvgpu":                "drivers/nvidia-tegra-nvgpu",
	"qaic":                              "drm/qaic",
	"qemu":                              "hypervisors/qemu",
	"qemu-guest-agent":                  "guest-agents/qemu-guest-agent",
	"soci-snapshotter":                  "container-runtime/soci-snapshotter",
	"spin":                              "container-runtime/spin",
	"stargz-snapshotter":                "container-runtime/stargz-snapshotter",
	"tailscale":                         "network/tailscale",
	"tenstorrent":                       "drivers/tenstorrent",
	"thunderbolt":                       "drivers/thunderbolt",
	"trident-iscsi-tools":               "storage/trident-iscsi-tools",
	"uhid":                              "drivers/uhid",
	"uinput":                            "drivers/uinput",
	"usb-audio-drivers":                 "drivers/usb-audio-drivers",
	"usb-modem-drivers":                 "drivers/usb-modem",
	"v4l-uvc-drivers":                   "drivers/v4l-uvc",
	"vmtoolsd-guest-agent":              "guest-agents/vmtoolsd-guest-agent",
	"wasmedge":                          "container-runtime/wasmedge",
	"xdma-driver":                       "drivers/xdma-driver",
	"xen-guest-agent":                   "guest-agents/xen-guest-agent",
	"youki":                             "container-runtime/youki",
	"zerotier":                          "network/zerotier",
	"zfs":                               "storage/zfs",
}
