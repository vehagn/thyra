package modules

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"testing/fstest"

	flag "github.com/spf13/pflag"

	"github.com/vehagn/thyra/thyra/internal/testkit"
)

// answers are what somebody answers, by question, and which flags they used.
type answers struct {
	UI

	yes, chosen map[string]string
	flags       *flag.FlagSet
}

func (a answers) Given(f string) bool { return a.flags.Changed(f) }

func (a answers) YesNo(question string, _ bool) (bool, error) { return a.yes[question] == "y", nil }

func (a answers) Choose(question string, _ []Option, def string) (string, error) {
	if name := a.chosen[question]; name != "" {
		return name, nil
	}

	return def, nil
}

// gateways are two modules to pick from, where the first has no files, and one that's on or off by itself.
func gateways() List {
	c := &Choice{Flag: "gateway", Usage: "what lets traffic in", Title: "Gateway", Question: "Which gateway?"}
	files := fstest.MapFS{"bootstrap/40-envoy.yaml": {Data: []byte("kind: Deployment\n")}}

	var port string

	return List{
		{Name: "none", Choice: c, Usage: "nothing"},
		{Name: "envoy", Choice: c, Usage: "Envoy", Files: files, Flags: func(fs *flag.FlagSet) { fs.StringVar(&port, "envoy-port", port, "its port") }},
		{Name: "metrics", Flag: "metrics", Usage: "add metrics", Question: func(*Cluster) (string, bool) { return "Add metrics?", false }},
	}
}

func TestListAsk(t *testing.T) {
	t.Parallel()

	for _, c := range []struct {
		name, args string
		answers    answers
		want       []string
		err        string
	}{
		{name: "the defaults", want: []string{"none"}},
		{name: "answers", answers: answers{yes: map[string]string{"Add metrics?": "y"}, chosen: map[string]string{"Which gateway?": "envoy"}}, want: []string{"envoy", "metrics"}},
		{name: "flags go before answers", args: "--gateway none --metrics", answers: answers{chosen: map[string]string{"Which gateway?": "envoy"}}, want: []string{"none", "metrics"}},
		{name: "a flag of a module that wasn't picked", args: "--envoy-port 80", err: "--envoy-port only works with --gateway envoy"},
		{name: "nothing with that name", args: "--gateway nginx", err: "it has to be none or envoy"},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()

			l, fs := gateways(), flag.NewFlagSet("", flag.ContinueOnError)
			l.Flags(fs)

			c.answers.flags = fs

			err := fs.Parse(strings.Fields(c.args))
			if err == nil {
				err = l.Ask(c.answers, &Cluster{}, Network, false)
			}

			if c.err != "" {
				if err == nil || !strings.Contains(err.Error(), c.err) {
					t.Fatalf("the error is %v, want %q", err, c.err)
				}

				return
			}

			if got := l.On().Names(); err != nil || !slices.Equal(got, c.want) {
				t.Errorf("on: %v, %v, want %v", got, err, c.want)
			}
		})
	}
}

func TestListIn(t *testing.T) {
	t.Parallel()

	w := testkit.NewWorkspace(t, t.TempDir(), "main")

	if got := gateways().In(w).On().Names(); !slices.Equal(got, []string{"none"}) {
		t.Errorf("without any files: %v", got)
	}

	file := filepath.Join(w.Root, "bootstrap", "40-envoy.yaml")
	if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(file, []byte("kind: Deployment\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	if got := gateways().In(w).On().Names(); !slices.Equal(got, []string{"envoy"}) {
		t.Errorf("with its file: %v", got)
	}
}
