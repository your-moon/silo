package load

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

var t0 = time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)

// host writes a /proc of a machine with 2 cores that has done this much since it started.
func host(t *testing.T, root string, user, idle, iowait, steal int, pcpu int64) {
	t.Helper()
	put := func(name, text string) {
		p := filepath.Join(root, name)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	put("proc/stat", fmt.Sprintf("cpu  %d 0 0 %d %d 0 0 %d 7 0\ncpu0 1 0 0 1 0 0 0 0 0 0\ncpu1 1 0 0 1 0 0 0 0 0 0\nintr 5\nbtime 1764000000\n", user, idle, iowait, steal))
	put("proc/meminfo", "MemTotal:       1000 kB\nMemFree:         100 kB\nMemAvailable:    400 kB\nSwapTotal:       200 kB\nSwapFree:        150 kB\n")
	put("proc/loadavg", "3.25 1.00 0.50 2/300 4242\n")
	put("proc/pressure/cpu", fmt.Sprintf("some avg10=1.00 avg60=1.00 avg300=1.00 total=%d\nfull avg10=0.00 avg60=0.00 avg300=0.00 total=9\n", pcpu))
	put("proc/cpuinfo", "processor : 0\nmodel name\t: Test  CPU\n")
	put("etc/os-release", "NAME=x\nPRETTY_NAME=\"Test OS 1\"\n")
}

func read(t *testing.T, root string, at time.Time) (Counters, Facts) {
	t.Helper()
	c, f, err := Read(root, at)
	if err != nil {
		t.Fatal(err)
	}
	return c, f
}

func TestASampleIsTheAverageOfItsMinute(t *testing.T) {
	root := t.TempDir()
	host(t, root, 1000, 5000, 100, 0, 1_000_000)
	a, f := read(t, root, t0)
	if f.Cores != 2 || f.CPU != "Test CPU" || f.Mem != 1000<<10 || f.OS != "Test OS 1" || f.Boot.Unix() != 1764000000 {
		t.Fatalf("%+v", f)
	}
	host(t, root, 1000+6000, 5000+3600, 100+1200, 1200, 1_000_000+45_000_000)
	b, _ := read(t, root, t0.Add(time.Minute))
	s, ok := Between(a, b, 2)
	want := Sample{T: t0.Unix() + 60, S: 60, CPU: 50, IOWait: 10, Steal: 10, Load1: 3.25, Mem: 600 << 10, Swap: 50 << 10, PCPU: 75, Jobs: 2}
	if !ok || s != want {
		t.Fatalf("got  %+v\nwant %+v", s, want)
	}
	for name, c := range map[string]Counters{"started again": func() Counters { x := b; x.Boot++; return x }(), "too long ago": func() Counters { x := b; x.Time = t0.Add(time.Hour); return x }(), "the same moment": a} {
		if _, ok := Between(a, c, 0); ok {
			t.Errorf("%s: no sample can be told from this", name)
		}
	}
}

func TestSamplesAreKeptOnceAndForEightDays(t *testing.T) {
	st := Store{Dir: t.TempDir()}
	at := func(d time.Duration) Sample { return Sample{T: t0.Add(d).Unix(), S: 60} }
	if err := st.Append([]Sample{at(-9 * 24 * time.Hour)}, t0.Add(-9*24*time.Hour)); err != nil {
		t.Fatal(err)
	}
	first := []Sample{at(-13 * time.Hour), at(-time.Minute)}
	for _, in := range [][]Sample{first, first, {at(-time.Minute), at(0), at(time.Hour)}} { // the last is from a clock that is ahead
		if err := st.Append(in, t0); err != nil {
			t.Fatal(err)
		}
	}
	got, err := st.Range(t0.Add(-30*24*time.Hour), t0.Add(24*time.Hour))
	if err != nil || len(got) != 3 || got[0] != at(-13*time.Hour) || got[2] != at(0) {
		t.Fatalf("%+v %v", got, err)
	}
	if !st.First().Equal(t0.Add(-13*time.Hour)) || st.Last(t0).T != t0.Unix() {
		t.Errorf("first %v last %+v", st.First(), st.Last(t0))
	}
}

func TestThinKeepsTheFullestMemory(t *testing.T) {
	in := []Sample{{T: 660, S: 60, CPU: 10, Mem: 9, Jobs: 2}, {T: 720, S: 60, CPU: 30, Mem: 5}, {T: 1260, S: 60, CPU: 80, Mem: 1}}
	out := Thin(in, 10*time.Minute)
	if len(out) != 2 || out[0].CPU != 20 || out[0].Mem != 9 || out[0].Jobs != 2 || out[0].T != 720 || out[1].CPU != 80 {
		t.Fatalf("%+v", out)
	}
}

func TestTopNamesProgramsAndNeverTheirArguments(t *testing.T) {
	root := t.TempDir()
	proc := func(pid int, name string, ppid, ticks, start, resident int) {
		dir := filepath.Join(root, "proc", fmt.Sprint(pid))
		os.MkdirAll(dir, 0o755)
		os.WriteFile(filepath.Join(dir, "stat"), []byte(fmt.Sprintf("%d (%s) S %d 1 1 0 -1 0 0 0 0 0 %d 0 0 0 20 0 1 0 %d 0 0", pid, name, ppid, ticks, start)), 0o644)
		os.WriteFile(filepath.Join(dir, "statm"), []byte(fmt.Sprintf("9999 %d 0 0 0 0 0", resident)), 0o644)
		os.WriteFile(filepath.Join(dir, "cmdline"), []byte("node\x00--token=SECRET"), 0o644)
	}
	proc(10, "node", 1, 1000, 5, 10)
	proc(11, "a) (b", 1, 1000, 6, 10)
	proc(12, "kworker/0:1", 2, 500, 7, 0)
	a := Counters{Time: t0, Boot: 1, Total: 0, Cores: 2}
	b := Counters{Time: t0.Add(time.Minute), Boot: 1, Total: 12000, Cores: 2}
	_, prev := Top(root, nil, Counters{}, a)
	proc(10, "node", 1, 4000, 5, 10)   // half a core
	proc(13, "node", 1, 3000, 90, 10)  // began since: another half
	proc(11, "a) (b", 1, 1200, 99, 10) // the pid was given to a new process: all of its 1200 ticks count
	proc(12, "kworker/0:1", 2, 1100, 7, 0)
	top, _ := Top(root, prev, a, b)
	got, _ := json.Marshal(top)
	page := os.Getpagesize()
	want := fmt.Sprintf(`[{"name":"node","n":2,"cores":1,"mem":%d},{"name":"a) (b","n":1,"cores":0.2,"mem":%d},{"name":"kernel","n":1,"cores":0.1,"mem":0}]`, 20*page, 10*page)
	if string(got) != want || strings.Contains(string(got), "SECRET") {
		t.Fatalf("got  %s\nwant %s", got, want)
	}
	c := b
	c.Boot = 2
	if top, _ := Top(root, prev, a, c); len(top) != 0 {
		t.Errorf("ticks from before a restart compare with nothing: %+v", top)
	}
}
