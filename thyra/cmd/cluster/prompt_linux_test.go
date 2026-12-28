package cluster

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"testing"

	"golang.org/x/sys/unix"

	"github.com/vehagn/thyra/thyra/internal/testkit"
	"github.com/vehagn/thyra/thyra/plan"
	"github.com/vehagn/thyra/thyra/render"
	"github.com/vehagn/thyra/thyra/ui"
)

// onTerminal makes standard input a terminal, and returns what types on its keyboard.
func onTerminal(t *testing.T) (typeKeys func(string)) {
	t.Helper()

	keyboard, err := os.OpenFile("/dev/ptmx", os.O_RDWR, 0)
	if err != nil {
		t.Skip("no terminals here:", err)
	}
	t.Cleanup(func() { keyboard.Close() })

	n, err := unix.IoctlGetInt(int(keyboard.Fd()), unix.TIOCGPTN)
	if err != nil {
		t.Fatal(err)
	}

	if err := unix.IoctlSetPointerInt(int(keyboard.Fd()), unix.TIOCSPTLCK, 0); err != nil {
		t.Fatal(err)
	}

	terminal, err := os.OpenFile(fmt.Sprintf("/dev/pts/%d", n), os.O_RDWR|unix.O_NOCTTY, 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { terminal.Close() })

	stdin := os.Stdin
	os.Stdin = terminal

	t.Cleanup(func() { os.Stdin = stdin })

	// It waits for the echo: then the terminal has them. Ctrl-D has none.
	return func(keys string) {
		if _, err := keyboard.WriteString(keys); err != nil {
			t.Fatal(err)
		}

		if _, err := io.ReadFull(keyboard, make([]byte, len(strings.NewReplacer("\n", "\r\n", ctrlD, "").Replace(keys)))); err != nil {
			t.Fatal(err)
		}
	}
}

const ctrlD = "\x04"

// What was typed before a question that wipes something, while a machine booted say, isn't the
// answer to it: not a whole line, nor a y that Enter would turn into a yes.
func TestForgetTyped(t *testing.T) {
	typeKeys := onTerminal(t)
	p := ui.NewPrompter(false)
	p.Out = io.Discard

	for _, early := range []string{"y\n", "y", "y\ny"} {
		typeKeys(early)
		p.ForgetTyped()
		typeKeys("\n")

		if answer, err := p.Letter("Wipe it?", "y/N/p"); err != nil || answer != "n" {
			t.Errorf("%q before the question answers it with %q (%v)", early, answer, err)
		}
	}
}

// writerFunc is a function that gets what is written.
type writerFunc func(string)

func (f writerFunc) Write(data []byte) (int, error) {
	f(string(data))

	return len(data), nil
}

// Neither Enter from before the question nor Ctrl-D is a yes to a sync.
func TestSyncNeedsAnAnswer(t *testing.T) {
	testkit.CaptureUI(t)

	typeKeys := onTerminal(t)
	q := &SyncQuestion{Prompter: ui.NewPrompter(false), Checkout: &Checkout{Workspace: testkit.NewWorkspace(t, t.TempDir(), "main")}, Wait: ui.Begin("Asking")}

	look := &Look{Result: &plan.Result{Inventory: &render.Inventory{Cluster: render.Cluster{Name: "home"}}}}
	asked := 0
	q.Prompter.Out = writerFunc(func(s string) {
		if strings.Contains(s, "Apply these changes?") {
			asked++

			typeKeys(ctrlD)
		}
	})

	typeKeys("\n")

	if err := q.Approve(context.Background(), look, &plan.Plan{Machines: []plan.Machine{{Name: "node-1", Action: plan.ActionApply}}}); !errors.Is(err, ui.ErrNoAnswer) || asked != 1 {
		t.Errorf("asked %d times: %v", asked, err)
	}
}
