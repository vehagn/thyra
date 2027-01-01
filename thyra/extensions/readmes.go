package extensions

import (
	"path"
	"strings"
)

// README is the extension's README in siderolabs/extensions at version, or "" when it
// has none Thyra knows of.
func README(name, version string) string {
	dir, ok := readmes[path.Base(name)]
	if !ok || !strings.HasPrefix(name, "siderolabs/") {
		return ""
	}

	return "https://github.com/siderolabs/extensions/blob/" + version + "/" + dir + "/README.md"
}

// readmes are the extensions with a README, and the folder it is in, from
// siderolabs/extensions v1.15.0.
var readmes = map[string]string{
	"acr-credential-provider":           "container-runtime/acr-credential-provider",
	"amazon-ena":                        "drivers/amazon-ena",
	"amd-npu":                           "drm/amd-npu",
	"aws-neuron":                        "drivers/aws-neuron",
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
