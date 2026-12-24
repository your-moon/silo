package scan

import (
	"encoding/json"
	"strings"
	"testing"
)

const runnerTOML = `# written by gitlab-runner register
concurrent = 8 # over all runners
check_interval = 0

[session_server]
  session_timeout = 1800
  name = "not a runner"

[[runners]]
  name = "ci-1-shared"
  url = "https://gitlab.example.com"
  limit = 3
  id = 41
  token = "glrt-SECRET1"
  executor = "docker"
  environment = ["name = x", "PASSWORD=SECRET2"]
  [runners.docker]
    image = "alpine"
    name = "inner"
    limit = 99
  [runners.custom_build_dir]

[[runners]]
  name = 'ci-1-light'
  token = "glrt-SECRET3"
  executor = "shell"
`

func TestRunnerConfigTakesTheLimitsAndNoSecret(t *testing.T) {
	c := parseRunnerConfig(runnerTOML)
	if c == nil || c.Concurrent != 8 || len(c.Runners) != 2 {
		t.Fatalf("%+v", c)
	}
	if c.Runners[0] != (RunnerLimit{"ci-1-shared", 3, "docker"}) || c.Runners[1] != (RunnerLimit{"ci-1-light", 0, "shell"}) {
		t.Errorf("a runner's own keys only: %+v", c.Runners)
	}
	if c.LimitOf("ci-1-shared") != 3 || c.LimitOf("nope") != 0 || (*RunnerConfig)(nil).LimitOf("x") != 0 {
		t.Error("LimitOf")
	}
	if b, _ := json.Marshal(c); strings.Contains(string(b), "SECRET") || strings.Contains(string(b), "gitlab.example.com") {
		t.Errorf("leaked: %s", b)
	}
	if parseRunnerConfig("check_interval = 0\n[[runners]]\n concurrent = 4\n") != nil {
		t.Error("a file without the global limit says nothing")
	}
}
