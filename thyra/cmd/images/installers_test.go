package images

import (
	"errors"
	"net"
	"net/url"
	"os"
	"strings"
	"syscall"
	"testing"

	"github.com/vehagn/thyra/thyra/api/v1alpha1"
	"github.com/vehagn/thyra/thyra/internal/testkit"
)

// A registry that doesn't answer is mentioned once, and is a warning only to machines that are about
// to install from it.
func TestSayUnchecked(t *testing.T) {
	const zot = "192.0.2.5:5443"

	away := &url.Error{Op: "Get", URL: "https://" + zot + "/v2/", Err: &net.OpError{
		Op: "dial", Net: "tcp", Err: os.NewSyscallError("connect", syscall.ENETUNREACH),
	}}
	slow := &url.Error{Op: "Get", URL: "https://" + zot + "/v2/", Err: os.ErrDeadlineExceeded}

	for name, c := range map[string]struct {
		zot    string // the workspace's, or none
		checks []InstallerCheck
		want   []string
	}{
		"in sync": {zot, []InstallerCheck{
			{Ref: zot + "/installer/a:v1", Machines: []string{"node-1"}, Err: away},
			{Ref: zot + "/installer/b:v1", Machines: []string{"node-2"}, Err: away},
		}, []string{
			"· We can't reach 192.0.2.5:5443 (network is unreachable), where the installer is. The machines only need it to install or upgrade the OS",
			"192.0.2.5 was the address of this computer",
		}},
		"about to install": {"", []InstallerCheck{
			{Ref: zot + "/installer/a:v1", Machines: []string{"node-1"}, Err: slow},
			{Ref: zot + "/installer/b:v1", Machines: []string{"node-2"}, Reinstall: true, Err: slow},
		}, []string{
			"! We can't reach 192.0.2.5:5443 (it took too long), which node-2 would install from. Make sure that the machines can reach it",
		}},
		"an answer we don't like": {"", []InstallerCheck{
			{Ref: "ghcr.io/you/installer:v1", Err: errors.New("DENIED")},
		}, []string{"! We couldn't check if the installer ghcr.io/you/installer:v1 exists: DENIED"}},
		"all there": {zot, []InstallerCheck{{Ref: zot + "/installer/a:v1", OK: true}}, nil},
	} {
		t.Run(name, func(t *testing.T) {
			w := testkit.NewWorkspace(t, t.TempDir(), "main")
			w.Context.Spec.Thyra.URL = "https://192.0.2.5:8443"

			if c.zot != "" {
				w.Context.Spec.Zot = &v1alpha1.ZotSpec{Address: c.zot}
			}

			out := testkit.CaptureUI(t)
			SayUnchecked(w, c.checks)

			var lines []string
			if s := strings.TrimSpace(out.String()); s != "" {
				lines = strings.Split(s, "\n")
			}

			if len(lines) != len(c.want) {
				t.Fatalf("we said\n%s", out)
			}

			for i, want := range c.want {
				if !strings.Contains(lines[i], want) {
					t.Errorf("we said %q, want %q", lines[i], want)
				}
			}
		})
	}
}
