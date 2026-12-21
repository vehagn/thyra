package rollout

import (
	"context"
	"strings"
	"testing"
)

// A reinstalled machine must run every extension its schematic holds; the Image
// Factory's "schematic" pseudo-extension doesn't count.
func TestCheckExtensions(t *testing.T) {
	f := &fakeMachines{extensions: map[string][]string{"a": {"i915", "intel-ucode"}}}
	node := &fakeNode{f: f, addr: "a"}

	if err := checkExtensions(context.Background(), node, []string{"siderolabs/i915", "siderolabs/intel-ucode"}); err != nil {
		t.Fatal(err)
	}

	err := checkExtensions(context.Background(), node, []string{"siderolabs/i915", "siderolabs/zfs"})
	if err == nil || !strings.Contains(err.Error(), "without siderolabs/zfs") || !strings.Contains(err.Error(), "runs i915, intel-ucode") {
		t.Fatalf("missing zfs: %v", err)
	}

	if err := checkExtensions(context.Background(), node, nil); err != nil {
		t.Fatalf("none wanted: %v", err)
	}
}
