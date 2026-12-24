package fleet

import "testing"

func TestUIProjectsMatchByWholeSegments(t *testing.T) {
	fl, err := Parse([]byte("ui_projects: [group-a, Group-B/service]\n"))
	if err != nil {
		t.Fatal(err)
	}
	for path, want := range map[string]bool{"group-a": true, "group-a/x": true, "GROUP-A/x/y": true, "group-ab/x": false, "group-b/service": true,
		"group-b/service/sub": true, "group-b/service-2": false, "group-b": false, "": false} {
		if got := Under(fl.UIProjects(), path); got != want {
			t.Errorf("%q: %v", path, got)
		}
	}
	for _, bad := range []string{`[""]`, `["/group"]`, `["group/"]`, `["group/*"]`, `["a//b"]`, `group`} {
		if _, err := Parse([]byte("ui_projects: " + bad + "\n")); err == nil {
			t.Errorf("%s was accepted", bad)
		}
	}
	if (*Fleet)(nil).UIProjects() != nil {
		t.Error("no file, no list")
	}
}
