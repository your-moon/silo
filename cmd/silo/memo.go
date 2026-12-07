package main

import (
	"context"
	"flag"
	"os"

	"github.com/your-moon/silo/internal/memo"
)

// cmdMemo is `silo memo [flags] -- CMD ARGS...`: run CMD unless the same project already passed it on
// exactly the same inputs. It ends the process with CMD's exit code.
func cmdMemo(args []string) error {
	fs := flag.NewFlagSet("memo", flag.ExitOnError)
	name := fs.String("name", "", "the step's name (default $CI_JOB_NAME)")
	var files, envs, images listFlag
	fs.Var(&files, "key-files", "glob of tracked files that are part of the key, repeatable (default: the whole tree)")
	fs.Var(&envs, "key-env", "env var whose value is part of the key, repeatable")
	fs.Var(&images, "key-image", "image whose local digest is part of the key, repeatable")
	server := fs.String("server", "", "pool server URL (default $SILO_URL)")
	fs.Parse(args)
	code := memo.Run(context.Background(), memo.Options{Name: *name, Globs: files, Env: envs, Images: images, Server: *server, Argv: fs.Args()})
	os.Exit(code)
	return nil
}
