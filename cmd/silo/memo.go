package main

import (
	"context"
	"errors"
	"flag"
	"os"

	"github.com/your-moon/silo/internal/memo"
	"github.com/your-moon/silo/internal/units"
)

// sizeFlag is a size like 256MiB, more than zero.
type sizeFlag int64

func (s *sizeFlag) String() string { return units.Human(int64(*s)) }

func (s *sizeFlag) Set(v string) error {
	n, err := units.Parse(v)
	if err == nil && n <= 0 {
		err = errors.New("must be more than 0")
	}
	if err != nil {
		return err
	}
	*s = sizeFlag(n)
	return nil
}

// cmdMemo is `silo memo [flags] -- CMD ARGS...`: run CMD unless the same project already passed it on
// exactly the same inputs. It ends the process with CMD's exit code.
func cmdMemo(args []string) error {
	o, err := memoOptions(flag.NewFlagSet("memo", flag.ExitOnError), args)
	if err != nil {
		return err
	}
	os.Exit(memo.Run(context.Background(), o))
	return nil
}

func memoOptions(fs *flag.FlagSet, args []string) (memo.Options, error) {
	name := fs.String("name", "", "the step's name (default $CI_JOB_NAME)")
	var files, envs, images, outs listFlag
	maxOut := sizeFlag(memo.DefaultMaxOut)
	fs.Var(&files, "key-files", "glob of tracked files that are part of the key, repeatable (default: the whole tree)")
	fs.Var(&envs, "key-env", "env var whose value is part of the key, repeatable")
	fs.Var(&images, "key-image", "image whose local digest is part of the key, repeatable")
	fs.Var(&outs, "out", "file or directory CMD makes, relative to the repository top: stored on a pass, restored on a hit, repeatable")
	fs.Var(&maxOut, "max-out-size", "do not store outputs larger than this, at most 512MiB")
	server := fs.String("server", "", "pool server URL (default $SILO_URL)")
	if err := fs.Parse(args); err != nil {
		return memo.Options{}, err
	}
	return memo.Options{Name: *name, Globs: files, Env: envs, Images: images, Outputs: outs, MaxOutSize: int64(maxOut), Server: *server, Argv: fs.Args()}, nil
}
