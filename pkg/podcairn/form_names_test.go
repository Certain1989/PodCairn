package podcairn

import (
	"io/fs"
	"regexp"
	"testing"
)

// A form shows its fields as properties of the same name: with a field named
// "action", form.action is that field and no longer the address. So no page
// may name a field like something that the page script asks a form for.
func TestFormFieldsLeaveScriptProperties(t *testing.T) {
	script, e := staticFiles.ReadFile("static/management.js")
	catMust(t, e)
	script = regexp.MustCompile(`(?m)^\s*//.*$`).ReplaceAll(script, nil)
	used := map[string]bool{}
	for _, m := range regexp.MustCompile(`\b(?:form|f|corresponding)\??\.([A-Za-z]+)`).FindAllSubmatch(script, -1) {
		used[string(m[1])] = true
	}
	for _, name := range []string{"getAttribute", "elements", "reset"} {
		if !used[name] {
			t.Errorf("the script no longer uses form.%s; does this test still find what it uses?", name)
		}
	}
	fields := regexp.MustCompile(`(?s)<(?:input|select|textarea|button|output|fieldset|object)\b[^>]*?\s(?:name|id)="([^"{]+)"`)
	found, reported := 0, map[string]bool{}
	catMust(t, fs.WalkDir(templateFiles, "templates", func(path string, d fs.DirEntry, e error) error {
		if e != nil || d.IsDir() {
			return e
		}
		page, e := templateFiles.ReadFile(path)
		for _, m := range fields.FindAllSubmatch(page, -1) {
			found++
			if name := path + string(m[1]); used[string(m[1])] && !reported[name] {
				reported[name] = true
				t.Errorf("%s: a field named %q hides form.%[2]s from static/management.js", path, m[1])
			}
		}
		return e
	}))
	if found < 100 {
		t.Errorf("only %d fields found", found)
	}
}
