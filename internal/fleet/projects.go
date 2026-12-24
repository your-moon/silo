package fleet

import (
	"fmt"
	"regexp"
	"strings"
)

var uiPath = regexp.MustCompile(`^[A-Za-z0-9_.-]+(/[A-Za-z0-9_.-]+)*$`)

func validateUIProjects(list []string) error {
	for _, p := range list {
		if !uiPath.MatchString(p) {
			return fmt.Errorf("ui_projects: %q is not a GitLab path such as group or group/project", p)
		}
	}
	return nil
}

// UIProjects is ui_projects: the groups and projects the web app may name. Empty: all of them.
func (f *Fleet) UIProjects() []string {
	if f == nil {
		return nil
	}
	return append([]string(nil), f.ui...)
}

// Under says path is one of the entries or lies below one, by whole segments, whatever the letters' case.
func Under(entries []string, path string) bool {
	p := strings.ToLower(path)
	for _, e := range entries {
		e = strings.ToLower(e)
		if p == e || strings.HasPrefix(p, e+"/") {
			return true
		}
	}
	return false
}
