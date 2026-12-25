package main

import (
	"flag"
	"io"
	"reflect"
	"testing"

	"github.com/your-moon/silo/internal/memo"
)

func parseMemo(args ...string) (memo.Options, error) {
	fs := flag.NewFlagSet("memo", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	return memoOptions(fs, args)
}

func TestMemoOutFlags(t *testing.T) {
	o, err := parseMemo("--name", "web", "--out", "web/dist", "--out", "gen/api.go", "--max-out-size", "10MiB", "--", "npm", "--out", "x")
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual([]string(o.Outputs), []string{"web/dist", "gen/api.go"}) || o.MaxOutSize != 10<<20 || o.Name != "web" {
		t.Errorf("options = %+v", o)
	}
	if !reflect.DeepEqual(o.Argv, []string{"npm", "--out", "x"}) {
		t.Errorf("the command's own --out was taken: %q", o.Argv)
	}
	if o, err = parseMemo("--", "true"); err != nil || o.MaxOutSize != 256<<20 || len(o.Outputs) != 0 {
		t.Errorf("defaults = %+v, %v", o, err)
	}
	for _, bad := range []string{"", "12", "0B", "-1MiB", "lots"} {
		if _, err := parseMemo("--max-out-size", bad, "--", "true"); err == nil {
			t.Errorf("--max-out-size %q was accepted", bad)
		}
	}
}
