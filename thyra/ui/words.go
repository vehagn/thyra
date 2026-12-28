package ui

import (
	"fmt"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

// Duration is a duration without its zeros: 1h, not 1h0m0s.
func Duration(d time.Duration) string {
	s := d.String()
	for _, z := range []string{"m0s", "h0m"} {
		if strings.HasSuffix(s, z) {
			s = s[:len(s)-2]
		}
	}

	return s
}

// List is names in a commit message: "a, b and c", or how many of what where that gets long.
func List(names []string, what string) string {
	switch last := len(names) - 1; {
	case last == 0:
		return names[0]
	case last > 4:
		return fmt.Sprintf("%d %s", len(names), what)
	default:
		return strings.Join(names[:last], ", ") + " and " + names[last]
	}
}

// Dash is s, or a dash where there's nothing.
func Dash(s string) string {
	if s == "" {
		return "-"
	}

	return s
}

// Ago is how long before now t was, or the date after two days.
func Ago(now, t time.Time) string {
	if t.IsZero() {
		return "-"
	}

	d := now.Sub(t)

	switch {
	case d < time.Minute:
		return fmt.Sprintf("%ds ago", int(d.Seconds()))
	case d < time.Hour:
		return fmt.Sprintf("%dm ago", int(d.Minutes()))
	case d < 48*time.Hour:
		return fmt.Sprintf("%dh ago", int(d.Hours()))
	default:
		return t.Format("2006-01-02")
	}
}

// Capitalise starts a message with a capital letter when its first word is a plain
// lower-case word. fang title-cases the whole first word, which mangles a path
// (/Home/Runner/...) or a name such as RSA (Rsa). It also drops the full stop fang
// adds after a message that already ends in one, or in a question mark.
func Capitalise(s string) string {
	for _, end := range []string{"?.", "!.", ".."} {
		if strings.HasSuffix(s, end) {
			s = s[:len(s)-1]

			break
		}
	}

	trimmed := strings.TrimLeftFunc(s, unicode.IsSpace)
	lead := s[:len(s)-len(trimmed)]
	end := strings.IndexFunc(trimmed, unicode.IsSpace)
	if end < 0 {
		end = len(trimmed)
	}
	word := trimmed[:end]
	if word == "" {
		return s
	}
	for _, r := range strings.TrimSuffix(word, ".") {
		if !unicode.IsLower(r) && !strings.ContainsRune("-:,'", r) {
			return s
		}
	}
	r, size := utf8.DecodeRuneInString(word)

	return lead + string(unicode.ToUpper(r)) + trimmed[size:]
}

// YesOrNo is yes in words.
func YesOrNo(yes bool) string {
	if yes {
		return "yes"
	}

	return "no"
}

// Truncate shortens s to at most n runes, marking the cut with "...".
func Truncate(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}

	return string(r[:n]) + "..."
}

// Plural is one when n is 1, else many.
func Plural(n int, one, many string) string {
	if n == 1 {
		return one
	}

	return many
}

// Prefixed is s after a prefix, or nothing where there's nothing.
func Prefixed(prefix, s string) string {
	if s == "" {
		return ""
	}

	return prefix + s
}

// SplitList are the values in a comma-separated list that someone typed, without the space
// around them.
func SplitList(s string) []string {
	var out []string

	for f := range strings.SplitSeq(s, ",") {
		if f = strings.TrimSpace(f); f != "" {
			out = append(out, f)
		}
	}

	return out
}

// DiskSize is a size as the label of a disk has it: 63 GB, 1.5 GB, 243 MB.
func DiskSize(n int64) string {
	const (
		mb = 1000 * 1000
		gb = 1000 * mb
	)

	switch {
	case n >= 10*gb:
		return fmt.Sprintf("%d GB", (n+gb/2)/gb)
	case n >= gb:
		return fmt.Sprintf("%.1f GB", float64(n)/gb)
	default:
		return fmt.Sprintf("%d MB", (n+mb/2)/mb)
	}
}
