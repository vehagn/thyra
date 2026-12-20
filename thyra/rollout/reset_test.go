package rollout

import (
	"testing"

	machineapi "github.com/siderolabs/talos/pkg/machinery/api/machine"
)

func TestResetRequest(t *testing.T) {
	req, err := ResetOptions{WipeMode: "all", SystemLabels: []string{"STATE", "EPHEMERAL"}, Graceful: true, Reboot: true}.Request()
	if err != nil {
		t.Fatal(err)
	}

	if req.GetMode() != machineapi.ResetRequest_ALL || !req.GetGraceful() || !req.GetReboot() ||
		len(req.GetSystemPartitionsToWipe()) != 2 || req.GetSystemPartitionsToWipe()[1].GetLabel() != "EPHEMERAL" {
		t.Fatalf("request %v", req)
	}

	if got := WipeModes(); len(got) != 3 || got[0] != "all" || got[2] != "user-disks" {
		t.Fatalf("wipe modes %v", got)
	}

	for name, o := range map[string]ResetOptions{
		"unknown mode":           {WipeMode: "everything"},
		"user disks, none named": {WipeMode: "user-disks"},
		"user disks and labels":  {WipeMode: "user-disks", UserDisks: []string{"/dev/sdb"}, SystemLabels: []string{"STATE"}},
		"system disk and users":  {WipeMode: "system-disk", UserDisks: []string{"/dev/sdb"}},
	} {
		if _, err := o.Request(); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}
