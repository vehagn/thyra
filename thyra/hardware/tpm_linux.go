//go:build linux

package hardware

import (
	"encoding/binary"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/google/go-tpm/tpm2"
	"github.com/google/go-tpm/tpm2/transport/linuxtpm"
)

// collectTPM finds the TPM and, as root, asks it what it is and which key types it takes:
// Talos seals disk keys to its sha256 PCRs, and the Secure Boot PCR signing key must be
// one the TPM accepts (RSA-2048 is the safe one).
func collectTPM(r *Report) {
	sys := "/sys/class/tpm/tpm0"
	if _, err := os.Stat(sys); err != nil {
		return
	}

	t := &TPM{Version: readTrim(filepath.Join(sys, "tpm_version_major"))}
	if t.Version == "2" {
		t.Version = "2.0"
	} else if t.Version == "1" {
		t.Version = "1.2"
	}

	r.TPM = t

	if t.Version != "2.0" {
		return
	}

	dev := "/dev/tpmrm0"
	if _, err := os.Stat(dev); err != nil {
		dev = "/dev/tpm0"
	}

	t.Device = dev

	if !r.Collected.Root {
		return
	}

	tpm, err := linuxtpm.Open(dev)
	if err != nil {
		r.note("tpm: %v", err)

		return
	}
	defer tpm.Close() //nolint:errcheck

	props := map[tpm2.TPMPT]uint32{}

	cap, err := tpm2.GetCapability{Capability: tpm2.TPMCapTPMProperties, Property: uint32(tpm2.TPMPTFamilyIndicator), PropertyCount: 64}.Execute(tpm)
	if err == nil {
		if list, err := cap.CapabilityData.Data.TPMProperties(); err == nil {
			for _, p := range list.TPMProperty {
				props[p.Property] = p.Value
			}
		}
	} else {
		r.note("tpm: %v", err)
	}

	t.Manufacturer = fourCC(props[tpm2.TPMPTManufacturer])
	t.Vendor = strings.TrimSpace(fourCC(props[tpm2.TPMPTVendorString1]) + fourCC(props[tpm2.TPMPTVendorString2]) +
		fourCC(props[tpm2.TPMPTVendorString3]) + fourCC(props[tpm2.TPMPTVendorString4]))

	if fw := props[tpm2.TPMPTFirmwareVersion1]; fw != 0 {
		t.FirmwareVersion = fmt.Sprintf("%d.%d", fw>>16, fw&0xffff)
	}

	if pcrs, err := (tpm2.GetCapability{Capability: tpm2.TPMCapPCRs, PropertyCount: 1}).Execute(tpm); err == nil {
		if sel, err := pcrs.CapabilityData.Data.AssignedPCR(); err == nil {
			for _, s := range sel.PCRSelections {
				if anySet(s.PCRSelect) {
					t.PCRBanks = append(t.PCRBanks, hashName(s.Hash))
				}
			}
		}
	}

	for _, a := range tpmAlgorithms {
		if _, err := (tpm2.TestParms{Parameters: a.parms()}).Execute(tpm); err == nil {
			t.Algorithms = append(t.Algorithms, a.name)
		} else {
			t.Refuses = append(t.Refuses, a.name)
		}
	}
}

var tpmAlgorithms = []struct {
	name  string
	parms func() tpm2.TPMTPublicParms
}{
	{"rsa2048", rsaParms(2048)},
	{"rsa3072", rsaParms(3072)},
	{"rsa4096", rsaParms(4096)},
	{"ecc-p256", eccParms(tpm2.TPMECCNistP256)},
	{"ecc-p384", eccParms(tpm2.TPMECCNistP384)},
}

func rsaParms(bits uint16) func() tpm2.TPMTPublicParms {
	return func() tpm2.TPMTPublicParms {
		return tpm2.TPMTPublicParms{
			Type: tpm2.TPMAlgRSA,
			Parameters: tpm2.NewTPMUPublicParms(tpm2.TPMAlgRSA, &tpm2.TPMSRSAParms{
				Symmetric: tpm2.TPMTSymDefObject{Algorithm: tpm2.TPMAlgNull},
				Scheme:    tpm2.TPMTRSAScheme{Scheme: tpm2.TPMAlgNull},
				KeyBits:   tpm2.TPMKeyBits(bits),
			}),
		}
	}
}

func eccParms(curve tpm2.TPMECCCurve) func() tpm2.TPMTPublicParms {
	return func() tpm2.TPMTPublicParms {
		return tpm2.TPMTPublicParms{
			Type: tpm2.TPMAlgECC,
			Parameters: tpm2.NewTPMUPublicParms(tpm2.TPMAlgECC, &tpm2.TPMSECCParms{
				Symmetric: tpm2.TPMTSymDefObject{Algorithm: tpm2.TPMAlgNull},
				Scheme:    tpm2.TPMTECCScheme{Scheme: tpm2.TPMAlgNull},
				CurveID:   curve,
				KDF:       tpm2.TPMTKDFScheme{Scheme: tpm2.TPMAlgNull},
			}),
		}
	}
}

// fourCC is a TPM property that holds four ASCII characters.
func fourCC(v uint32) string {
	var b [4]byte

	binary.BigEndian.PutUint32(b[:], v)

	return strings.TrimRight(strings.TrimSpace(string(b[:])), "\x00")
}

func anySet(b []byte) bool {
	for _, x := range b {
		if x != 0 {
			return true
		}
	}

	return false
}

func hashName(h tpm2.TPMIAlgHash) string {
	switch tpm2.TPMAlgID(h) {
	case tpm2.TPMAlgSHA1:
		return "sha1"
	case tpm2.TPMAlgSHA256:
		return "sha256"
	case tpm2.TPMAlgSHA384:
		return "sha384"
	case tpm2.TPMAlgSHA512:
		return "sha512"
	case tpm2.TPMAlgSM3256:
		return "sm3-256"
	}

	return fmt.Sprintf("0x%04x", uint16(h))
}
