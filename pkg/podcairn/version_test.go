package podcairn

import (
	"bytes"
	"regexp"
	"strings"
	"testing"
)

func TestVersionIdentity(t *testing.T) {
	if !regexp.MustCompile(`^(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)(-(alpha|beta|rc)\.[1-9][0-9]{0,3})?$`).MatchString(Version()) || versionFile != Version()+"\n" {
		t.Fatal("invalid release version")
	}
	var out bytes.Buffer
	if err := loadTemplates()["add.html"].ExecuteTemplate(&out, "layout.html", documentView{Theme: "system", Data: map[string]any{"CSRF": "synthetic"}}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "<small>PodCairn "+Version()+"</small>") {
		t.Fatal("version footer missing")
	}
}
