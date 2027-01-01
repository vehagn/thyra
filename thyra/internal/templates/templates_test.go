package templates

import (
	"strings"
	"testing"
	"testing/fstest"
)

func TestFill(t *testing.T) {
	t.Parallel()

	files := fstest.MapFS{
		"plain.yaml": {Data: []byte("a: [[ .Name ]]\n")},
		"one.yaml.tmpl": {Data: []byte(`name: [[ yaml .Name ]] # ${VARIABLE} {{ .Values.x }}
list: [[ json .List ]]
flow: [[ list .List ]], [[ join .List "-" ]]
way: [[ rel "clusters/home" "infrastructure" ]]
text: |
[[ include "two.yaml.tmpl" | indent 2 ]]
`)},
		"two.yaml.tmpl": {Data: []byte("first: [[ .Name ]]\nsecond: 2\n")},
		"typo.tmpl":     {Data: []byte("[[ .Nmae ]]")},
		"broken.tmpl":   {Data: []byte("[[ if ]]")},
	}

	data := map[string]any{"Name": "yes: no", "List": []string{"a", "b"}}

	for file, want := range map[string]string{
		"plain.yaml":    "a: [[ .Name ]]\n",
		"one.yaml.tmpl": "name: 'yes: no' # ${VARIABLE} {{ .Values.x }}\nlist: [\"a\",\"b\"]\nflow: [a, b], a-b\nway: ../../infrastructure\ntext: |\n  first: yes: no\n  second: 2\n",
	} {
		if got, err := Fill(files, file, data); err != nil || string(got) != want {
			t.Errorf("%s is %q, %v, want %q", file, got, err, want)
		}
	}

	for _, file := range []string{"typo.tmpl", "broken.tmpl", "nowhere.tmpl"} {
		if _, err := Fill(files, file, data); err == nil || !strings.Contains(err.Error(), file) {
			t.Errorf("%s: %v", file, err)
		}
	}
}
