package config

import (
	"fmt"
	"reflect"
	"strings"
)

// Narrow is the trust rule between a host and its central config. The host's own /etc/silo/silo.yaml is the
// allow-list of what apply may ever delete; the server's fleet.yaml can only NARROW it: every key that widens
// what may be deleted is limited to what the local file already allows, and each such key is returned as a
// note (shown on the page as an alert) instead of taking effect:
//
//   - caches[].clean: a path is clean only if the local file lists the same path as clean: true;
//   - caches[].evict / evict_match: the local mode wins when it is more cautious than the server's;
//   - caches[].exclude: both rules apply (the union), never only the server's;
//   - apply.volumes: only the patterns the local file lists too (the intersection);
//   - keep: the union, a local keep rule is never dropped;
//   - docker: false in the local file stays false;
//   - mode: the more cautious of the two (paused over observe over auto).
//
// A second class of keys never comes from the server at all: the ones that name a command to execute or a
// local path the agent writes or builds from (docker_command, buildx_builders, builder_mounts, gradle_ro_cache,
// build_cache, databases.postgres.image). A fleet config that sets one would run on every agent, so the value
// comes from the local file only; a server value that differs is ignored and reported as a note.
//
// Everything else (budgets, weights, owners, services, scan settings) cannot delete or execute anything and is
// the server's. The result is a new compiled Config; server and local are not modified.
func Narrow(local, server *Config) (*Config, []string) {
	if local == nil {
		local = Default()
	}
	var notes []string
	c := *server
	c.Caches = append([]Cache(nil), server.Caches...)
	c.Keep = append([]Keep(nil), server.Keep...)
	c.Apply.Volumes = nil
	notes = append(notes, pinLocalOnly(local, &c, server)...)

	// mode
	if cautious(local.EffectiveMode()) > cautious(server.EffectiveMode()) {
		notes = append(notes, fmt.Sprintf("mode: server says %s, the local file says %s: %s stays", server.EffectiveMode(), local.EffectiveMode(), local.EffectiveMode()))
		c.Mode = local.Mode
	}

	// docker
	if local.Docker != nil && !*local.Docker && server.DockerEnabled() {
		notes = append(notes, "docker: true from the server ignored: the local file has docker: false")
		c.Docker = local.Docker
	}

	// apply.volumes: the intersection
	localVols := map[string]bool{}
	for _, v := range local.Apply.Volumes {
		localVols[v] = true
	}
	for _, v := range server.Apply.Volumes {
		if localVols[v] {
			c.Apply.Volumes = append(c.Apply.Volumes, v)
		} else {
			notes = append(notes, fmt.Sprintf("apply.volumes %q ignored: not in the local file's allow-list", v))
		}
	}

	// keep: the union
	have := map[Keep]bool{}
	for _, k := range c.Keep {
		have[k] = true
	}
	for _, k := range local.Keep {
		if !have[k] {
			c.Keep = append(c.Keep, k)
			notes = append(notes, fmt.Sprintf("keep rule %s is in the local file but not on the server: kept", keepText(k)))
		}
	}

	// caches
	byPath := map[string]Cache{}
	for _, lc := range local.Caches {
		byPath[lc.Path] = lc
	}
	for i := range c.Caches {
		ch := &c.Caches[i]
		lc, known := byPath[ch.Path]
		if ch.Clean && (!known || !lc.Clean) {
			why := "the local file does not list this path"
			if known {
				why = "the local file lists it as measure only"
			}
			notes = append(notes, fmt.Sprintf("caches %s (%s): clean: true ignored, %s", ch.label(), ch.Path, why))
			ch.Clean, ch.Evict, ch.EvictMatch = false, "", ""
			continue
		}
		if !ch.Clean {
			continue
		}
		if lc.Evict != "" && lc.Evict != EvictWhole && (ch.Evict != lc.Evict || ch.EvictMatch != lc.EvictMatch) {
			notes = append(notes, fmt.Sprintf("caches %s (%s): evict %s from the server ignored, the local file says %s", ch.label(), ch.Path, evictText(ch.Evict), lc.Evict))
			ch.Evict, ch.EvictMatch = lc.Evict, lc.EvictMatch
		}
		if lc.Exclude != "" && ch.Exclude != lc.Exclude {
			notes = append(notes, fmt.Sprintf("caches %s (%s): the local exclude %q applies too", ch.label(), ch.Path, lc.Exclude))
			if ch.Exclude == "" {
				ch.Exclude = lc.Exclude
			} else {
				ch.Exclude = "(?:" + ch.Exclude + ")|(?:" + lc.Exclude + ")"
			}
		}
	}
	if err := c.compile(); err != nil { // cannot happen for two configs that each compiled; fail closed
		d := Default()
		return d, append(notes, "narrowed config did not compile ("+err.Error()+"): nothing is allowed")
	}
	return &c, notes
}

// pinLocalOnly replaces every exec/path key of c by the local file's value and returns a note for each one the
// server set to something else. Keep the key list in step with TestLocalOnlyKeys.
func pinLocalOnly(local, c, server *Config) []string {
	var notes []string
	ignore := func(key string, set bool, same bool) {
		if set && !same {
			notes = append(notes, key+" from the server ignored: it names a command or a local path, so only the local file may set it")
		}
	}
	ignore("docker_command", strings.TrimSpace(server.DockerCommand) != "", server.DockerCommand == local.DockerCommand)
	c.DockerCommand = local.DockerCommand
	ignore("buildx_builders", len(server.BuildxBuilders) > 0, reflect.DeepEqual(server.BuildxBuilders, local.BuildxBuilders))
	c.BuildxBuilders = append([]string(nil), local.BuildxBuilders...)
	ignore("builder_mounts", len(server.BuilderMounts) > 0, reflect.DeepEqual(server.BuilderMounts, local.BuilderMounts))
	c.BuilderMounts = nil
	if local.BuilderMounts != nil {
		c.BuilderMounts = make(map[string]string, len(local.BuilderMounts))
		for k, v := range local.BuilderMounts {
			c.BuilderMounts[k] = v
		}
	}
	ignore("gradle_ro_cache", server.GradleRO != nil, reflect.DeepEqual(server.GradleRO, local.GradleRO))
	c.GradleRO = local.GradleRO
	ignore("build_cache", server.BuildCache != nil, reflect.DeepEqual(server.BuildCache, local.BuildCache))
	c.BuildCache = local.BuildCache
	if server.Databases.Postgres != nil {
		pg := *server.Databases.Postgres
		localImage := ""
		if local.Databases.Postgres != nil {
			localImage = local.Databases.Postgres.Image
		}
		ignore("databases.postgres.image", pg.Image != "", pg.Image == localImage)
		pg.Image = localImage
		c.Databases.Postgres = &pg
	}
	return notes
}

func (c Cache) label() string {
	if c.Name != "" {
		return c.Name
	}
	return c.Path
}

func evictText(m string) string {
	if m == "" {
		return EvictWhole
	}
	return m
}

func keepText(k Keep) string {
	var parts []string
	for _, p := range [][2]string{{"image", k.Image}, {"volume", k.Volume}, {"path", k.Path}} {
		if p[1] != "" {
			parts = append(parts, p[0]+" "+p[1])
		}
	}
	return strings.Join(parts, ", ")
}

// cautious ranks the modes: higher deletes less.
func cautious(mode string) int {
	switch mode {
	case ModePaused:
		return 2
	case ModeObserve:
		return 1
	}
	return 0
}
