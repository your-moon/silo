package main

import (
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"testing"
)

var (
	// fs.String("name", ...), fs.StringVar(&x, "name", ...), fs.Var(&x, "name", ...) and the other flag definitions.
	flagDef = regexp.MustCompile(`\bfs\.(?:String|Bool|Int|Int64|Float64|Duration|Uint|Var|StringVar|BoolVar|IntVar|DurationVar|Float64Var)\((?:&[\w.]+,\s*)?"([a-z][a-z0-9-]*)"`)
	cmdCase = regexp.MustCompile(`(?m)^\tcase "([a-z-]+)"(?:, "[a-z-]+")*:`)
)

// Every flag defined in cmd/silo and every command in main's switch must appear in docs/cli.md, so a new flag
// cannot ship undocumented.
func TestCLIDocNamesEveryFlagAndCommand(t *testing.T) {
	b, err := os.ReadFile("../../docs/cli.md")
	if err != nil {
		t.Fatal(err)
	}
	doc := string(b)
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	flags := map[string]bool{}
	var mainSrc string
	for _, f := range files {
		if strings.HasSuffix(f, "_test.go") {
			continue
		}
		src, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		for _, m := range flagDef.FindAllStringSubmatch(string(src), -1) {
			flags[m[1]] = true
		}
		if f == "main.go" {
			mainSrc = string(src)
		}
	}
	if len(flags) < 30 {
		t.Fatalf("found only %d flag definitions: the pattern no longer matches how flags are defined", len(flags))
	}
	var missing []string
	for f := range flags {
		if !regexp.MustCompile("--" + regexp.QuoteMeta(f) + `\b`).MatchString(doc) {
			missing = append(missing, "--"+f)
		}
	}
	cmds := cmdCase.FindAllStringSubmatch(mainSrc, -1)
	if len(cmds) < 10 {
		t.Fatalf("found only %d commands in main.go", len(cmds))
	}
	for _, m := range cmds {
		switch m[1] {
		case "-h", "--help", "help", "--version":
			continue
		}
		if !strings.Contains(doc, "silo "+m[1]) {
			missing = append(missing, "silo "+m[1])
		}
	}
	sort.Strings(missing)
	if len(missing) > 0 {
		t.Errorf("docs/cli.md does not mention: %s", strings.Join(missing, ", "))
	}
}
