package main

import (
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
)

// Every message in the source must have a Bulgarian translation with the same verbs.
func TestTranslations(t *testing.T) {
	str := `("(?:[^"\\]|\\.)*")`
	res := []*regexp.Regexp{regexp.MustCompile(`\bT\(` + str + `\)`), regexp.MustCompile(`\ba\.add\(Lvl\w+, ` + str)}
	verbs := regexp.MustCompile(`%[a-z]`)
	files, _ := filepath.Glob("*.go")
	n := 0
	for _, f := range files {
		if strings.HasSuffix(f, "_test.go") {
			continue
		}
		src, _ := os.ReadFile(f)
		for _, re := range res {
			for _, m := range re.FindAllStringSubmatch(string(src), -1) {
				key, err := strconv.Unquote(m[1])
				if err != nil {
					t.Fatal(err)
				}
				n++
				if bg[key] == "" {
					t.Errorf("%s: no translation for %q", f, key)
				}
			}
		}
	}
	if n < 100 {
		t.Errorf("only %d messages found", n)
	}
	for en, tr := range bg {
		if a, b := verbs.FindAllString(en, -1), verbs.FindAllString(tr, -1); strings.Join(a, "") != strings.Join(b, "") {
			t.Errorf("verbs differ: %q / %q", en, tr)
		}
	}
}
