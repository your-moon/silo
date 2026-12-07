package gradlehome

import (
	"bytes"
	"os"
	"path/filepath"
)

// InitScriptName is the file `silo gradle init` writes under <home>/init.d/.
const InitScriptName = "silo.gradle.kts"

// InitScript turns Gradle's remote build cache on, pointed at the pool server, only inside a CI job: when
// SILO_URL and CI_JOB_TOKEN are both set. Anywhere else (a laptop) it does nothing. The user name is
// anything, the password is the job token, which the server checks with GitLab. It works the same inside a
// container: the job passes -e SILO_URL -e CI_JOB_TOKEN.
const InitScript = `// Written by "silo gradle init". Enables Gradle's build cache against the Silo pool server in CI only
// (SILO_URL and CI_JOB_TOKEN set); does nothing otherwise. Edits are overwritten by the next init.
val siloUrl: String? = System.getenv("SILO_URL")
val siloToken: String? = System.getenv("CI_JOB_TOKEN")

if (!siloUrl.isNullOrBlank() && !siloToken.isNullOrBlank()) {
    gradle.startParameter.isBuildCacheEnabled = true
    gradle.settingsEvaluated {
        buildCache {
            remote<HttpBuildCache> {
                url = uri(siloUrl.trimEnd('/') + "/gradle/cache/")
                isAllowInsecureProtocol = true
                isPush = true
                credentials {
                    username = "gitlab-ci-token"
                    password = siloToken
                }
            }
        }
    }
}
`

// WriteInit writes the init script into home/init.d, creating the directories, and says whether the file
// changed. A second call with nothing to change touches nothing.
func WriteInit(home string) (path string, changed bool, err error) {
	dir := filepath.Join(home, "init.d")
	path = filepath.Join(dir, InitScriptName)
	if cur, rerr := os.ReadFile(path); rerr == nil && bytes.Equal(cur, []byte(InitScript)) {
		return path, false, nil
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return path, false, err
	}
	tmp, err := os.CreateTemp(dir, ".silo-init-*")
	if err != nil {
		return path, false, err
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.WriteString(InitScript); err != nil {
		tmp.Close()
		return path, false, err
	}
	if err := tmp.Close(); err != nil {
		return path, false, err
	}
	if err := os.Chmod(tmp.Name(), 0o644); err != nil {
		return path, false, err
	}
	return path, true, os.Rename(tmp.Name(), path)
}

// DefaultHome is GRADLE_USER_HOME, else ~/.gradle.
func DefaultHome() string {
	if h := os.Getenv("GRADLE_USER_HOME"); h != "" {
		return h
	}
	u, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	return filepath.Join(u, ".gradle")
}
