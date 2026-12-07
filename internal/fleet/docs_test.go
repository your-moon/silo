package fleet

import (
	"os"
	"reflect"
	"sort"
	"strings"
	"testing"

	"github.com/your-moon/silo/internal/alerts"
	"github.com/your-moon/silo/internal/config"
)

// yamlPaths lists the yaml key path of every field under t: a slice adds "[]", a pointer is followed, a
// struct from this module (or an anonymous one) is walked, anything else is a leaf.
func yamlPaths(t reflect.Type, prefix string, out *[]string) {
	for t.Kind() == reflect.Ptr || t.Kind() == reflect.Slice {
		if t.Kind() == reflect.Slice {
			prefix += "[]"
		}
		t = t.Elem()
	}
	if t.Kind() != reflect.Struct {
		return
	}
	for i := 0; i < t.NumField(); i++ {
		f := t.Field(i)
		name := strings.Split(f.Tag.Get("yaml"), ",")[0]
		if name == "" || name == "-" {
			continue
		}
		path := name
		if prefix != "" {
			path = prefix + "." + name
		}
		*out = append(*out, path)
		ft := f.Type
		for ft.Kind() == reflect.Ptr || ft.Kind() == reflect.Slice {
			ft = ft.Elem()
		}
		if ft.Kind() == reflect.Struct && (ft.PkgPath() == "" || strings.HasPrefix(ft.PkgPath(), "github.com/your-moon/silo/")) {
			yamlPaths(f.Type, path, out)
		}
	}
}

// Every key the config structs accept must be named in docs/configuration.md as `path`, so a new key cannot ship
// without a line that says what it does. The test fails with the list of keys the page does not mention.
func TestConfigurationDocNamesEveryKey(t *testing.T) {
	b, err := os.ReadFile("../../docs/configuration.md")
	if err != nil {
		t.Fatal(err)
	}
	doc := string(b)
	var keys []string
	yamlPaths(reflect.TypeOf(config.Config{}), "", &keys) // silo.yaml, and so every key allowed in defaults, groups and hosts of fleet.yaml
	var fleetKeys []string
	yamlPaths(reflect.TypeOf(file{}), "", &fleetKeys) // fleet.yaml's own keys
	yamlPaths(reflect.TypeOf(alerts.Route{}), "alerts.routes[]", &fleetKeys)
	keys = append(keys, fleetKeys...)
	keys = append(keys, "groups.NAME.hosts") // read from the groups node by hand, not through a struct tag
	seen := map[string]bool{}
	var missing []string
	for _, k := range keys {
		if seen[k] {
			continue
		}
		seen[k] = true
		if !strings.Contains(doc, "`"+k+"`") {
			missing = append(missing, k)
		}
	}
	sort.Strings(missing)
	if len(missing) > 0 {
		t.Errorf("docs/configuration.md does not name these keys (write each as `key` in a table row): %s", strings.Join(missing, ", "))
	}
}
