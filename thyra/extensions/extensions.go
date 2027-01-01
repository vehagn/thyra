// Package extensions helps with Talos system extensions: it turns what a person types
// into the names the schematic takes, suggests names for a typo, and knows the Talos
// documents some extensions need before they do anything.
package extensions

import (
	"embed"
	"fmt"
	"path"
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

	return "", fmt.Errorf("there's no extension %s. You can list them all with thyra os extensions available", t)
}

// Suggest is up to three catalogue names close to typed: those that contain it, then
// those a couple of letters away.
func Suggest(catalogue []string, typed string) []string {
	typed = path.Base(typed)

	type match struct {
		name string
		cost int
	}

	var ms []match

	for _, c := range catalogue {
		base := path.Base(c)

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

// files are the Talos documents that extensions need before they do anything, as their READMEs in
// siderolabs/extensions have them. One for another extension only has to be in there, by its name.
//
//go:embed files
var files embed.FS

// toFillIn is where the documents need something of yours.
const toFillIn = "CHANGE-ME"

// Config is what an extension needs besides itself: Talos documents that start or
// configure it.
type Config struct {
	// Docs are the Talos documents, with comments, ready for a file of their own.
	Docs string
	// Secret: the documents need a secret (an auth key, a password) where they say
	// CHANGE-ME, and the file is in git.
	Secret bool
}

// ConfigFor is the configuration an extension needs to do anything, for those that need some.
func ConfigFor(name string) (Config, bool) {
	docs, err := files.ReadFile("files/" + name + ".yaml")

	return Config{Docs: string(docs), Secret: strings.Contains(string(docs), toFillIn)}, err == nil
}
