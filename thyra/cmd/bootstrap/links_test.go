package bootstrap

import (
	"bufio"
	"context"
	"errors"
	"io"
	"maps"
	"strings"
	"testing"

	"github.com/siderolabs/talos/pkg/machinery/config/generate/secrets"

	"github.com/vehagn/thyra/thyra/enrol"
	"github.com/vehagn/thyra/thyra/hardware"
	"github.com/vehagn/thyra/thyra/internal/testkit"
	"github.com/vehagn/thyra/thyra/render"
)

// You tell the links of a machine apart by their cables, while bootstrap looks at it again
// and again: enp1s0 and enp2s0 have one, enp3s0 has none, and Thyra talks over enp2s0.
func TestNameLinksByCable(t *testing.T) {
	type look struct {
		cables map[string]bool // the links that have one now, or no longer
		silent bool            // no answer
		typed  string          // what you type once it is over
	}

	for name, c := range map[string]struct {
		looks     []look
		want      map[string]string
		says, not string
	}{
		"one out and in again, another one in": {
			looks: []look{{}, {}, {cables: map[string]bool{"enp1s0": false}, typed: "ceph\n"},
				{cables: map[string]bool{"enp1s0": true}}, {cables: map[string]bool{"enp3s0": true}, typed: "backup\n\n"}},
			want: map[string]string{"enp1s0": "ceph", "enp2s0": "lan", "enp3s0": "backup"},
			says: "enp3s0 has a cable now", not: "enp1s0 has a cable now",
		},
		"one moved to another port between two looks": {
			looks: []look{{}, {cables: map[string]bool{"enp1s0": false, "enp3s0": true}, typed: "ceph\n"}, {typed: "backup\n\n"}},
			want:  map[string]string{"enp1s0": "ceph", "enp2s0": "lan", "enp3s0": "backup"},
		},
		"the one that Thyra talks over, then the list": {
			looks: []look{{}, {}, {silent: true}, {silent: true}, {typed: "\n"}, {typed: "\n"}, {typed: "n\nceph\n\n"}},
			want:  map[string]string{"enp1s0": "ceph", "enp2s0": "lan"},
			says:  "hilbert answers again. It reaches Thyra through enp2s0",
		},
		"a look that fails, and a link that took its time": {
			looks: []look{{cables: map[string]bool{"enp3s0": true}}, {silent: true}, {typed: "n\n\n\n\n"}},
			want:  map[string]string{"enp2s0": "lan"},
			not:   "enp3s0 has a cable now",
		},
		"Enter scans again, and so does it after a typo": {
			looks: []look{{}, {typed: "\n"}, {typed: "lan\n"}, {typed: "\n"},
				{cables: map[string]bool{"enp3s0": true}, typed: "backup\n"}, {typed: "n\n\nceph\n"}},
			want: map[string]string{"enp1s0": "ceph", "enp2s0": "lan", "enp3s0": "backup"},
			says: "The ports as they are now\n     enp2s0  ",
		},
		"Enter while the machine doesn't answer": {
			looks: []look{{}, {silent: true}, {silent: true, typed: "\n"}, {silent: true}, {typed: "\n"}, {typed: "n\n\n\n"}},
			want:  map[string]string{"enp2s0": "lan"},
			says:  "plug it back in\n   ! hilbert doesn't answer",
		},
	} {
		t.Run(name, func(t *testing.T) {
			b := testHome(t, "")
			out := testkit.CaptureUI(t)

			keyboard, typed := io.Pipe()
			lines := make(chan string, len(c.looks))
			defer close(lines)

			go func() {
				for l := range lines {
					_, _ = io.WriteString(typed, l)
				}
			}()

			b.p.In = bufio.NewReader(keyboard)
			b.store = enrol.NewStore(1) // no machine asks for a config

			w := b.waitingH5(t, "hilbert", render.RoleControlPlane)
			w.hw.report.Links = append(w.hw.report.Links, hardware.Link{Name: "enp3s0", BusPath: "0000:03:00.0"})
			links := append([]hardware.Link{}, w.hw.report.Links...)
			looks := c.looks

			b.look = func(context.Context, *secrets.Bundle, string, string) (*machineHardware, error) {
				if len(looks) == 0 {
					t.Fatal("it looks once more")
				}

				l := looks[0]
				looks = looks[1:]

				if l.typed != "" {
					lines <- l.typed
				}

				if l.silent {
					return nil, errors.New("connection timed out")
				}

				for i := range links {
					if now, ok := l.cables[links[i].Name]; ok {
						links[i].LinkState = now
					}
				}

				hw := h5Hardware(t)
				hw.report.Links = append([]hardware.Link{}, links...)

				return hw, nil
			}

			if err := b.nameLinks(context.Background(), w); err != nil {
				t.Fatal(err)
			}

			if !maps.Equal(w.hw.aliases, c.want) || len(looks) > 0 {
				t.Errorf("names %v, want %v; %d looks left", w.hw.aliases, c.want, len(looks))
			}

			if got, err := b.linkNames(w); err != nil || len(got) != len(c.want) {
				t.Errorf("%s has %v, %v", linksFile, got, err)
			}

			s := out.String()
			if !strings.Contains(s, c.says) || c.not != "" && strings.Contains(s, c.not) {
				t.Errorf("want %q in it and not %q:\n%s", c.says, c.not, s)
			}

			if first, next := strings.Index(s, "     enp2s0  "), strings.Index(s, "     enp1s0  "); first < 0 || next < first {
				t.Errorf("it doesn't list its ports, first the one that reached Thyra:\n%s", s)
			}
		})
	}
}
