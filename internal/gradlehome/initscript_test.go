package gradlehome

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestWriteInitIsIdempotentAndRepairsEdits(t *testing.T) {
	home := filepath.Join(t.TempDir(), "gradle")
	p, changed, err := WriteInit(home)
	if err != nil || !changed || filepath.Base(p) != "silo.gradle.kts" || filepath.Base(filepath.Dir(p)) != "init.d" {
		t.Fatalf("first write: %s %v %v", p, changed, err)
	}
	fi1, _ := os.Stat(p)
	if _, changed, err := WriteInit(home); err != nil || changed {
		t.Fatalf("second write must change nothing: %v %v", changed, err)
	}
	fi2, _ := os.Stat(p)
	if !fi1.ModTime().Equal(fi2.ModTime()) {
		t.Fatal("an unchanged init script must not be rewritten")
	}
	os.WriteFile(p, []byte("// edited"), 0o644)
	if _, changed, _ := WriteInit(home); !changed {
		t.Fatal("an edited script is restored")
	}
	b, _ := os.ReadFile(p)
	s := string(b)
	// the script must do nothing outside CI and must send the job token as the password
	for _, want := range []string{`System.getenv("SILO_URL")`, `System.getenv("CI_JOB_TOKEN")`, "!siloUrl.isNullOrBlank() && !siloToken.isNullOrBlank()",
		"HttpBuildCache", `/gradle/cache/`, "isAllowInsecureProtocol = true", "isPush = true", "password = siloToken", "isBuildCacheEnabled = true"} {
		if !strings.Contains(s, want) {
			t.Errorf("init script lacks %q", want)
		}
	}
	if left, _ := filepath.Glob(filepath.Join(home, "init.d", ".silo-init-*")); len(left) != 0 {
		t.Fatalf("temp files left: %v", left)
	}
}
