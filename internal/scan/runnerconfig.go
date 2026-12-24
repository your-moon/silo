package scan

import (
	"os"
	"strconv"
	"strings"
)

// RunnerConfigFile is where gitlab-runner keeps its config when it runs as root.
const RunnerConfigFile = "/etc/gitlab-runner/config.toml"

// RunnerConfig is how many jobs a host's gitlab-runner takes at once: what a job in the queue waits for.
type RunnerConfig struct {
	Concurrent int           `json:"concurrent"` // over all runners of the host
	Runners    []RunnerLimit `json:"runners,omitempty"`
}

// RunnerLimit is one runner's own limit; 0 means only Concurrent holds it back.
type RunnerLimit struct {
	Name     string `json:"name"`
	Limit    int    `json:"limit,omitempty"`
	Executor string `json:"executor,omitempty"`
}

// LimitOf is the limit of the named runner (0 without one, or on a nil config).
func (c *RunnerConfig) LimitOf(name string) int {
	if c != nil {
		for _, r := range c.Runners {
			if r.Name == name {
				return r.Limit
			}
		}
	}
	return 0
}

// ReadRunnerConfig returns nil when the file is missing, unreadable or names no limit: the pages then say less.
func ReadRunnerConfig(path string) *RunnerConfig {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	return parseRunnerConfig(string(b))
}

// parseRunnerConfig takes four keys and nothing else. The file also holds the runners' tokens: no other line is kept,
// logged or sent, which is also why this is no general TOML reader.
func parseRunnerConfig(text string) *RunnerConfig {
	c := &RunnerConfig{}
	var cur *RunnerLimit // the [[runners]] entry whose own keys are being read; nil in its sub-tables
	top := true
	for _, line := range strings.Split(text, "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "[") {
			top, cur = false, nil
			if strings.HasPrefix(line, "[[runners]]") {
				c.Runners = append(c.Runners, RunnerLimit{})
				cur = &c.Runners[len(c.Runners)-1]
			}
			continue
		}
		key, val, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		key = strings.TrimSpace(key)
		switch {
		case top && key == "concurrent":
			c.Concurrent = tomlInt(val)
		case cur != nil && key == "name":
			cur.Name = tomlString(val)
		case cur != nil && key == "limit":
			cur.Limit = tomlInt(val)
		case cur != nil && key == "executor":
			cur.Executor = tomlString(val)
		}
	}
	if c.Concurrent <= 0 {
		return nil
	}
	return c
}

func tomlInt(v string) int {
	v, _, _ = strings.Cut(v, "#")
	n, err := strconv.Atoi(strings.TrimSpace(v))
	if err != nil || n < 0 {
		return 0
	}
	return n
}

// tomlString reads a quoted string without escapes, which is what a runner's name and executor are.
func tomlString(v string) string {
	v = strings.TrimSpace(v)
	if v == "" || v[0] != '"' && v[0] != '\'' {
		return ""
	}
	s, _, ok := strings.Cut(v[1:], v[:1])
	if !ok {
		return ""
	}
	return s
}
