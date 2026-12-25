package config

import (
	"reflect"
	"strings"
	"testing"
)

func mustParse(t *testing.T, y string) *Config {
	t.Helper()
	c, err := Parse([]byte(y), true)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func hasNote(notes []string, sub string) bool {
	for _, n := range notes {
		if strings.Contains(n, sub) {
			return true
		}
	}
	return false
}

// The server may only narrow what the host's own file allows. For each key: a server value that would widen
// deletion is ignored and reported, one that narrows it applies without a note.
func TestNarrowMode(t *testing.T) {
	for _, c := range []struct {
		local, server, want string
		note                bool
	}{
		{"paused", "auto", "paused", true},
		{"observe", "auto", "observe", true},
		{"paused", "observe", "paused", true},
		{"auto", "observe", "observe", false}, // the server narrows
		{"auto", "paused", "paused", false},
		{"observe", "observe", "observe", false},
	} {
		got, notes := Narrow(mustParse(t, "mode: "+c.local), mustParse(t, "mode: "+c.server))
		if got.EffectiveMode() != c.want || hasNote(notes, "mode") != c.note {
			t.Errorf("local %s server %s: mode %s notes %v, want %s (note %v)", c.local, c.server, got.EffectiveMode(), notes, c.want, c.note)
		}
	}
}

func TestNarrowDocker(t *testing.T) {
	got, notes := Narrow(mustParse(t, "docker: false"), mustParse(t, "docker: true"))
	if got.DockerEnabled() || !hasNote(notes, "docker") {
		t.Errorf("a server docker: true must not reach a host that turned it off: %v", notes)
	}
	got, notes = Narrow(mustParse(t, "docker: true"), mustParse(t, "docker: false"))
	if got.DockerEnabled() || len(notes) != 0 {
		t.Errorf("the server may turn docker off: %v %v", got.DockerEnabled(), notes)
	}
}

func TestNarrowApplyVolumesIsTheIntersection(t *testing.T) {
	local := mustParse(t, "apply:\n  volumes: ['^a$', '^b$']\n")
	server := mustParse(t, "apply:\n  volumes: ['^a$', '^c$']\n")
	got, notes := Narrow(local, server)
	var allowed []string
	for _, name := range []string{"a", "b", "c"} {
		for _, re := range got.VolumeRegexes() {
			if re.MatchString(name) {
				allowed = append(allowed, name)
				break
			}
		}
	}
	if strings.Join(allowed, "") != "a" || !hasNote(notes, `"^c$"`) || hasNote(notes, `"^a$"`) {
		t.Errorf("allowed %v notes %v: want only a, and c reported", allowed, notes)
	}
	if got, _ := Narrow(mustParse(t, "{}"), server); len(got.VolumeRegexes()) != 0 {
		t.Error("a host with no allow-list allows no volume")
	}
}

func TestNarrowKeepIsTheUnion(t *testing.T) {
	local := mustParse(t, "keep:\n  - {image: 'node:*'}\n  - {volume: 'precious'}\n")
	server := mustParse(t, "keep:\n  - {image: 'node:*'}\n")
	got, notes := Narrow(local, server)
	if !got.Keeps("volume", "precious") || !got.Keeps("image", "node:22") || !hasNote(notes, "volume precious") {
		t.Errorf("a local keep rule must survive the server's list: %v", notes)
	}
}

func TestNarrowCleanNeedsTheLocalFileToListThePath(t *testing.T) {
	local := mustParse(t, `
caches:
  - {name: listed, path: /var/lib/a/*, clean: true}
  - {name: measure, path: /var/lib/b/*}
`)
	server := mustParse(t, `
caches:
  - {name: listed, path: /var/lib/a/*, clean: true}
  - {name: measure, path: /var/lib/b/*, clean: true}
  - {name: unknown, path: /var/lib/c/*, clean: true}
  - {name: server-only-measure, path: /var/lib/d/*}
`)
	got, notes := Narrow(local, server)
	if strings.Join(got.CleanPaths(), " ") != "/var/lib/a/*" {
		t.Errorf("clean paths %v", got.CleanPaths())
	}
	if !hasNote(notes, "(/var/lib/b/*): clean: true ignored, the local file lists it as measure only") ||
		!hasNote(notes, "(/var/lib/c/*): clean: true ignored, the local file does not list this path") || len(notes) != 2 {
		t.Errorf("notes %v", notes)
	}
}

func TestNarrowEvictModeIsNeverWiderThanTheLocalOne(t *testing.T) {
	local := mustParse(t, `
caches:
  - {name: a, path: /var/lib/a/*, clean: true, evict: children}
  - {name: b, path: /var/lib/b/*, clean: true, evict: files, evict_match: '^go-build$'}
  - {name: c, path: /var/lib/c/*, clean: true}
`)
	server := mustParse(t, `
caches:
  - {name: a, path: /var/lib/a/*, clean: true}
  - {name: b, path: /var/lib/b/*, clean: true, evict: files, evict_match: '.'}
  - {name: c, path: /var/lib/c/*, clean: true, evict: checkouts}
`)
	got, notes := Narrow(local, server)
	for path, want := range map[string]string{
		"/var/lib/a/x": EvictChildren,  // the server said whole: the local mode stays
		"/var/lib/c/x": EvictCheckouts, // the local file allows emptying whole, the server picks a finer mode
	} {
		if m := got.Caches[map[string]int{"/var/lib/a/x": 0, "/var/lib/c/x": 2}[path]].EvictFor(path); m != want {
			t.Errorf("%s evicts by %s, want %s", path, m, want)
		}
	}
	if m := got.Caches[1].EvictFor("/var/lib/b/other"); m != EvictWhole {
		t.Errorf("evict_match: the server's '.' must not widen the local '^go-build$': %s", m)
	}
	if m := got.Caches[1].EvictFor("/var/lib/b/go-build"); m != EvictFiles {
		t.Errorf("evict_match: %s", m)
	}
	if !hasNote(notes, "(/var/lib/a/*): evict whole from the server ignored") || !hasNote(notes, "(/var/lib/b/*): evict files from the server ignored") || hasNote(notes, "(/var/lib/c/*)") {
		t.Errorf("notes %v", notes)
	}
}

func TestNarrowExcludeAppliesBothRules(t *testing.T) {
	local := mustParse(t, "caches:\n  - {name: t, path: /var/lib/t/*, clean: true, exclude: '^bin$'}\n")
	server := mustParse(t, "caches:\n  - {name: t, path: /var/lib/t/*, clean: true, exclude: '^keep$'}\n")
	got, notes := Narrow(local, server)
	if !got.Excluded("/var/lib/t/bin") || !got.Excluded("/var/lib/t/keep") || got.Excluded("/var/lib/t/other") || !hasNote(notes, `the local exclude "^bin$" applies too`) {
		t.Errorf("both exclude rules must apply: %v", notes)
	}
	server = mustParse(t, "caches:\n  - {name: t, path: /var/lib/t/*, clean: true}\n")
	if got, _ := Narrow(local, server); !got.Excluded("/var/lib/t/bin") {
		t.Error("a server with no exclude must not drop the local one")
	}
}

func TestNarrowOfEqualConfigsSaysNothing(t *testing.T) {
	y := "mode: observe\ncaches:\n  - {name: a, path: /var/lib/a/*, clean: true, evict: checkouts}\napply:\n  volumes: ['^a$']\nkeep:\n  - {image: 'node:*'}\n"
	got, notes := Narrow(mustParse(t, y), mustParse(t, y))
	if len(notes) != 0 || got.EffectiveMode() != ModeObserve || len(got.CleanPaths()) != 1 {
		t.Errorf("%v", notes)
	}
}

// Keys that name a command to execute or a local path to write or build from never come from the server
// (Narrow pins them to the local file). A new Config key must be placed on one of the two lists below; a key on
// neither fails here, so a new exec/path key cannot become server-settable by accident. Moving a key to
// serverSettable is the reviewed decision that it can neither run a command nor name a path to write.
var (
	localOnlyKeys = map[string]bool{
		"docker_command": true, "buildx_builders": true, "builder_mounts": true,
		"gradle_ro_cache": true, "build_cache": true, "databases": true, // databases: only postgres.image
	}
	serverSettableKeys = map[string]bool{
		"caches": true, "owners": true, "keep": true, "docker": true, "projects": true, "tmpfs_mounts": true,
		"budgets": true, "alerts": true, "apply": true, "disks": true, "weights": true, "scan_interval": true,
		"registry_hosts": true, "walk_workers": true, "max_io_pressure": true, "walk_budget": true, "mode": true,
		"guests": true, "vm_uuid": true, "guest_headroom": true, "services": true, "prewarm": true,
	}
	// databases.postgres fields: only image names something to execute
	serverSettablePGKeys = map[string]bool{"tmpfs_size": true, "max_templates": true, "max_leases": true, "port": true, "spares": true}
)

func yamlKeys(t reflect.Type) []string {
	var keys []string
	for i := 0; i < t.NumField(); i++ {
		tag := strings.Split(t.Field(i).Tag.Get("yaml"), ",")[0]
		if tag != "" && tag != "-" {
			keys = append(keys, tag)
		}
	}
	return keys
}

func TestLocalOnlyKeysAreClassified(t *testing.T) {
	for _, k := range yamlKeys(reflect.TypeOf(Config{})) {
		if localOnlyKeys[k] == serverSettableKeys[k] {
			t.Errorf("config key %q must be on exactly one of localOnlyKeys / serverSettableKeys: can it name a command to run or a path to write?", k)
		}
	}
	for _, k := range yamlKeys(reflect.TypeOf(PostgresDB{})) {
		if k != "image" && !serverSettablePGKeys[k] {
			t.Errorf("databases.postgres.%s is new: decide if the server may set it (a command or path key must stay local)", k)
		}
	}
}

// Every local-only key set by the server is dropped and reported; the local file's value wins.
func TestNarrowLocalOnlyKeys(t *testing.T) {
	server := mustParse(t, `
docker_command: /usr/bin/touch /tmp/pwned
buildx_builders: [evil]
builder_mounts: {evil: /etc}
gradle_ro_cache: {from: ['/home/*'], to: /var/lib/evil}
build_cache: {dir: /var/lib/evil-cache}
databases: {postgres: {image: evil/postgres, port: 5433}}
`)
	got, notes := Narrow(nil, server)
	if got.DockerCommand != "" || len(got.DockerCmd()) != 1 || got.DockerCmd()[0] != "docker" {
		t.Errorf("docker_command from the server reached the agent: %q", got.DockerCommand)
	}
	if len(got.BuildxBuilders) != 0 || len(got.BuilderMounts) != 0 || got.GradleRO != nil || got.BuildCache != nil {
		t.Errorf("a local-only key took the server's value: %+v", got)
	}
	pg, err := got.PostgresOrDefault()
	if err != nil || pg.Image != DefaultPGImage || pg.Port != 5433 {
		t.Errorf("postgres: image must stay local (default), port may come from the server: %+v %v", pg, err)
	}
	for _, key := range []string{"docker_command", "buildx_builders", "builder_mounts", "gradle_ro_cache", "build_cache", "databases.postgres.image"} {
		if !hasNote(notes, key+" from the server ignored") {
			t.Errorf("no note for %s: %v", key, notes)
		}
	}
	for _, c := range got.Caches {
		if c.Clean {
			t.Errorf("the server's build_cache must not make a clean item: %+v", c)
		}
	}
}

func TestNarrowLocalOnlyKeysKeepLocalValue(t *testing.T) {
	local := mustParse(t, "docker_command: sudo -n docker\nbuildx_builders: [ci]\nbuilder_mounts: {ci: /srv/ci/data}\n")
	server := mustParse(t, "docker_command: sudo -n docker\n")
	got, notes := Narrow(local, server)
	if got.DockerCommand != "sudo -n docker" || len(got.BuildxBuilders) != 1 || got.BuilderMounts["ci"] != "/srv/ci/data" {
		t.Errorf("local values lost: %+v", got)
	}
	if len(notes) != 0 {
		t.Errorf("an equal or unset server value needs no note: %v", notes)
	}
}
