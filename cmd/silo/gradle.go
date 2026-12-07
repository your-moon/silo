package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/your-moon/silo/internal/config"
	"github.com/your-moon/silo/internal/gradlehome"
	"github.com/your-moon/silo/internal/scan"
)

const gradleUsage = `usage:
  silo gradle init [GRADLE_USER_HOME]    write init.d/silo.gradle.kts: remote build cache on the pool server, in CI only
  silo gradle seed-ro --from GLOB... --to DIR [--force]   build DIR/<timestamp>/modules-2 from Gradle homes, flip DIR/current
`

// cmdGradle is `silo gradle <init|seed-ro>`.
func cmdGradle(args []string) error {
	if len(args) == 0 {
		return errors.New(gradleUsage)
	}
	switch args[0] {
	case "init":
		return cmdGradleInit(args[1:])
	case "seed-ro":
		return cmdGradleSeedRO(args[1:])
	}
	return errors.New(gradleUsage)
}

func cmdGradleInit(args []string) error {
	home := gradlehome.DefaultHome()
	if len(args) > 1 {
		return errors.New(gradleUsage)
	}
	if len(args) == 1 {
		home = args[0]
	}
	if home == "" {
		return errors.New("no GRADLE_USER_HOME and no home directory: pass the directory")
	}
	path, changed, err := gradlehome.WriteInit(home)
	if err != nil {
		return err
	}
	if changed {
		fmt.Println("wrote", path)
	} else {
		fmt.Println(path, "is up to date")
	}
	return nil
}

func cmdGradleSeedRO(args []string) error {
	fs := flag.NewFlagSet("gradle seed-ro", flag.ExitOnError)
	var from listFlag
	fs.Var(&from, "from", "glob of Gradle user homes to read dependencies from (repeatable)")
	to := fs.String("to", "", "directory that gets <timestamp>/modules-2 generations and a current symlink")
	force := fs.Bool("force", false, "build even when no source home changed")
	fs.Parse(args)
	res, err := gradlehome.Seed(gradlehome.SeedOptions{From: from, To: *to, Now: time.Now(), Force: *force, InUse: dockerBindCheck()})
	if err != nil {
		return err
	}
	printSeed(res, *to)
	return nil
}

func printSeed(res gradlehome.SeedResult, to string) {
	if res.Skipped != "" {
		fmt.Println("gradle seed-ro: nothing built:", res.Skipped)
		return
	}
	fmt.Printf("gradle seed-ro: built %s/%s from %d home(s), %d files; current -> %s\n", to, res.Built, len(res.Sources), res.Files, res.Built)
	if len(res.Removed) > 0 {
		fmt.Println("gradle seed-ro: removed old generation(s):", strings.Join(res.Removed, ", "))
	}
	if len(res.Kept) > 0 {
		fmt.Println("gradle seed-ro: kept old generation(s) (mounted, or in use unknown):", strings.Join(res.Kept, ", "))
	}
}

// dockerBindCheck tells whether a running container has a path (or something under it) bind-mounted. When
// Docker cannot be asked it answers with the error, which keeps every old generation.
func dockerBindCheck() func(string) (bool, error) {
	return func(path string) (bool, error) {
		b, err := scan.NewAPIClient(scan.SocketPath(), 15*time.Second).Do(context.Background(), http.MethodGet, "/containers/json")
		if err != nil {
			return false, err
		}
		binds, err := scan.RunningBinds(b)
		if err != nil {
			return false, err
		}
		for _, s := range binds {
			if s == path || strings.HasPrefix(s, path+"/") {
				return true, nil
			}
		}
		return false, nil
	}
}

// seedGradleRO is the apply timer's call: rebuild the read-only dependency cache when gradle_ro_cache is set,
// a source home changed and a day has passed. A failure is reported and never fails the cycle.
func seedGradleRO(cfg *config.Config) {
	g := cfg.GradleRO
	if g == nil {
		return
	}
	res, err := gradlehome.Seed(gradlehome.SeedOptions{From: g.From, To: g.To, Now: time.Now(), MinInterval: gradlehome.DefaultSeedEvery, InUse: dockerBindCheck()})
	if err != nil {
		fmt.Fprintln(os.Stderr, "silo: gradle seed-ro:", err)
		return
	}
	if res.Skipped == "" {
		printSeed(res, g.To)
	}
}
