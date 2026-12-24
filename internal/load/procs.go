package load

import (
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"
)

// Proc is what all processes of one name used together. Only the kernel's short name of a command is read, never its
// arguments: those of a CI job may hold a secret.
type Proc struct {
	Name  string  `json:"name"`
	N     int     `json:"n"`
	Cores float64 `json:"cores"` // CPU, in cores kept busy
	Mem   int64   `json:"mem"`   // bytes not shared with another process
}

// Procs is one reading of the processes: CPU ticks since each began, by pid and start time.
type Procs map[string]uint64

type proc struct {
	key, name string
	ticks     uint64
	mem       int64
}

func readProcs(root string) []proc {
	stats, _ := filepath.Glob(filepath.Join(root, "proc/[0-9]*/stat"))
	page := int64(os.Getpagesize())
	var out []proc
	for _, f := range stats {
		b, err := os.ReadFile(f)
		if err != nil {
			continue // it ended
		}
		// pid (name) state ppid ...: the name may hold spaces and parentheses.
		s := string(b)
		open, end := strings.IndexByte(s, '('), strings.LastIndexByte(s, ')')
		if open < 0 || end < open {
			continue
		}
		w := strings.Fields(s[end+1:]) // w[0] is field 3 of proc(5)
		if len(w) < 20 {
			continue
		}
		pid := strings.TrimSpace(s[:open])
		p := proc{key: pid + "." + w[19], name: s[open+1 : end], ticks: num(w[11]) + num(w[12])}
		if w[1] == "2" || pid == "2" {
			p.name = "kernel"
		}
		if m, err := os.ReadFile(filepath.Join(filepath.Dir(f), "statm")); err == nil {
			if v := strings.Fields(string(m)); len(v) > 2 {
				res, _ := strconv.ParseInt(v[1], 10, 64)
				shared, _ := strconv.ParseInt(v[2], 10, 64)
				p.mem = max(0, res-shared) * page
			}
		}
		out = append(out, p)
	}
	return out
}

// A process belongs to the list when it kept this much of a core busy or holds this much memory.
const (
	minCores = 0.05
	minMem   = 200 << 20
	maxProcs = 8
)

// Top reads the processes and returns the ones that used most since the reading before, CPU first. b holds the
// machine's counters at both ends. A process that began and ended in between is not seen.
func Top(root string, prev Procs, a, b Counters) (top []Proc, now Procs) {
	now = Procs{}
	by := map[string]*Proc{}
	ticks := float64(b.Total - a.Total)
	compare := prev != nil && a.Boot == b.Boot && b.Total > a.Total && b.Time.Sub(a.Time) >= time.Second && b.Time.Sub(a.Time) <= maxGap && b.Cores > 0
	for _, p := range readProcs(root) {
		now[p.key] = p.ticks
		e := by[p.name]
		if e == nil {
			e = &Proc{Name: p.name}
			by[p.name] = e
		}
		e.N++
		e.Mem += p.mem
		if was := prev[p.key]; compare && p.ticks > was { // one that was not there before began since: all its ticks count
			e.Cores += float64(p.ticks-was) / ticks * float64(b.Cores)
		}
	}
	for _, e := range by {
		e.Cores = float64(int(e.Cores*100+.5)) / 100
		if e.Cores >= minCores || e.Mem >= minMem {
			top = append(top, *e)
		}
	}
	sort.Slice(top, func(i, j int) bool {
		x, y := top[i], top[j]
		if x.Cores != y.Cores {
			return x.Cores > y.Cores
		}
		if x.Mem != y.Mem {
			return x.Mem > y.Mem
		}
		return x.Name < y.Name
	})
	if len(top) > maxProcs {
		top = top[:maxProcs]
	}
	return top, now
}
