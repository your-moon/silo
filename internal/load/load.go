// Package load records what a host's CPU, memory and disks were doing, one sample a minute, so a page can say
// whether a slow job ran on a busy machine. The kernel keeps running totals; a sample is the difference of two
// readings, so it is the true average of its interval and not a glimpse.
package load

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// Sample is one interval. Percentages of CPU are of all cores together. The pressure figures are the share of the
// interval in which at least one task could not go on for want of that resource (the kernel's PSI "some").
type Sample struct {
	T      int64   `json:"t"` // unix time of its end
	S      int64   `json:"s"` // its length in seconds
	CPU    float64 `json:"cpu"`
	IOWait float64 `json:"iow,omitempty"`
	Steal  float64 `json:"st,omitempty"` // CPU this guest asked for and its host gave to others
	Load1  float64 `json:"l1"`
	Mem    int64   `json:"mem"` // bytes not available to new work
	Swap   int64   `json:"swp,omitempty"`
	PCPU   float64 `json:"pc,omitempty"`
	PMem   float64 `json:"pm,omitempty"`
	PIO    float64 `json:"pi,omitempty"`
	Jobs   int     `json:"j"` // CI jobs running at its end
}

// Facts is what the machine is.
type Facts struct {
	Cores  int       `json:"cores"`
	CPU    string    `json:"cpu,omitempty"`
	Mem    int64     `json:"mem"`
	Swap   int64     `json:"swap,omitempty"`
	OS     string    `json:"os,omitempty"`
	Kernel string    `json:"kernel,omitempty"`
	Boot   time.Time `json:"boot"`
}

// Counters is one reading of the kernel's running totals.
type Counters struct {
	Time   time.Time `json:"time"`
	Boot   int64     `json:"boot"`
	Cores  int       `json:"cores"`
	Total  uint64    `json:"total"` // CPU ticks
	Idle   uint64    `json:"idle"`
	IOWait uint64    `json:"iowait"`
	Steal  uint64    `json:"steal"`
	PCPU   uint64    `json:"pcpu"` // microseconds stalled
	PMem   uint64    `json:"pmem"`
	PIO    uint64    `json:"pio"`

	load1     float64
	mem, swap int64
}

// Read takes a reading. root is "/" outside tests.
func Read(root string, now time.Time) (Counters, Facts, error) {
	c, f := Counters{Time: now.UTC()}, Facts{}
	stat, err := os.ReadFile(filepath.Join(root, "proc/stat"))
	if err != nil {
		return c, f, fmt.Errorf("no kernel counters here: %w", err)
	}
	for _, line := range strings.Split(string(stat), "\n") {
		w := strings.Fields(line)
		switch {
		case len(w) >= 9 && w[0] == "cpu": // user nice system idle iowait irq softirq steal (guest time is in user)
			for i := 1; i <= 8; i++ {
				c.Total += num(w[i])
			}
			c.Idle, c.IOWait, c.Steal = num(w[4]), num(w[5]), num(w[8])
		case len(w) > 1 && strings.HasPrefix(w[0], "cpu"):
			f.Cores++
			c.Cores++
		case len(w) == 2 && w[0] == "btime":
			c.Boot = int64(num(w[1]))
			f.Boot = time.Unix(c.Boot, 0).UTC()
		}
	}
	if c.Total == 0 {
		return c, f, errors.New("no cpu line in /proc/stat")
	}
	mem := map[string]int64{}
	for _, line := range strings.Split(text(root, "proc/meminfo"), "\n") {
		if k, v, ok := strings.Cut(line, ":"); ok {
			mem[k] = int64(num(strings.TrimSuffix(strings.TrimSpace(v), " kB"))) << 10
		}
	}
	f.Mem, f.Swap = mem["MemTotal"], mem["SwapTotal"]
	c.mem, c.swap = mem["MemTotal"]-mem["MemAvailable"], mem["SwapTotal"]-mem["SwapFree"]
	if w := strings.Fields(text(root, "proc/loadavg")); len(w) > 0 {
		c.load1, _ = strconv.ParseFloat(w[0], 64)
	}
	c.PCPU, c.PMem, c.PIO = stalled(text(root, "proc/pressure/cpu")), stalled(text(root, "proc/pressure/memory")), stalled(text(root, "proc/pressure/io"))
	for _, line := range strings.Split(text(root, "proc/cpuinfo"), "\n") {
		if k, v, ok := strings.Cut(line, ":"); ok && strings.TrimSpace(k) == "model name" {
			f.CPU = strings.Join(strings.Fields(v), " ")
			break
		}
	}
	f.Kernel = strings.TrimSpace(text(root, "proc/sys/kernel/osrelease"))
	for _, line := range strings.Split(text(root, "etc/os-release"), "\n") {
		if v, ok := strings.CutPrefix(line, "PRETTY_NAME="); ok {
			f.OS = strings.Trim(v, `"`)
		}
	}
	return c, f, nil
}

func text(root, name string) string {
	b, _ := os.ReadFile(filepath.Join(root, name))
	return string(b)
}

func num(s string) uint64 {
	n, _ := strconv.ParseUint(s, 10, 64)
	return n
}

// stalled is the total of the "some" line of a /proc/pressure file, in microseconds.
func stalled(s string) uint64 {
	for _, line := range strings.Split(s, "\n") {
		if strings.HasPrefix(line, "some ") {
			if _, v, ok := strings.Cut(line, "total="); ok {
				return num(strings.TrimSpace(v))
			}
		}
	}
	return 0
}

// maxGap is the longest interval worth a sample: an average over more hides what a job met.
const maxGap = 10 * time.Minute

// Between is the sample of the time from a to b, jobs being the CI jobs running at b. ok is false when the two
// readings cannot be compared: the machine started in between, or too much or no time passed.
func Between(a, b Counters, jobs int) (s Sample, ok bool) {
	d := b.Time.Sub(a.Time)
	if a.Boot != b.Boot || d < time.Second || d > maxGap || b.Total <= a.Total || b.Idle < a.Idle {
		return s, false
	}
	ticks := float64(b.Total - a.Total)
	part := func(x, y uint64) float64 {
		if y <= x { // the kernel lets iowait go back a little
			return 0
		}
		return pct(float64(y-x) / ticks)
	}
	stall := func(x, y uint64) float64 {
		if y <= x {
			return 0
		}
		return pct(float64(y-x) / float64(d.Microseconds()))
	}
	s = Sample{T: b.Time.Unix(), S: int64(d.Seconds() + .5), IOWait: part(a.IOWait, b.IOWait), Steal: part(a.Steal, b.Steal), Load1: b.load1, Mem: b.mem, Swap: b.swap,
		PCPU: stall(a.PCPU, b.PCPU), PMem: stall(a.PMem, b.PMem), PIO: stall(a.PIO, b.PIO), Jobs: jobs}
	s.CPU = pct(1 - (float64(b.Idle-a.Idle)+float64(b.IOWait)-float64(a.IOWait)+float64(b.Steal-a.Steal))/ticks)
	return s, true
}

// pct is a share as a percentage with one decimal, inside 0 to 100.
func pct(f float64) float64 { return float64(int(max(0, min(1, f))*1000+.5)) / 10 }

// Keep is how long samples are kept: the pages look back 7 days.
const Keep = 8 * 24 * time.Hour

// Dir is where a host's samples are, inside its state or pool directory: one file of JSON lines per UTC day.
const Dir = "load"

// Store is the samples of one host.
type Store struct{ Dir string }

func (s Store) file(t time.Time) string {
	return filepath.Join(s.Dir, Dir, t.UTC().Format("2006-01-02")+".jsonl")
}

// Append adds the samples that are newer than the last one on record, and drops files past Keep. Samples sent twice
// are therefore stored once.
func (s Store) Append(in []Sample, now time.Time) error {
	last := s.Last(now)
	buf := map[string]*bytes.Buffer{}
	for _, x := range in {
		if last != nil && x.T <= last.T {
			continue
		}
		t := time.Unix(x.T, 0)
		if now.Sub(t) > Keep || t.Sub(now) > time.Minute {
			continue
		}
		b, err := json.Marshal(x)
		if err != nil {
			return err
		}
		f := s.file(t)
		if buf[f] == nil {
			buf[f] = &bytes.Buffer{}
		}
		buf[f].Write(append(b, '\n'))
		y := x
		last = &y
	}
	if len(buf) == 0 {
		return nil
	}
	if err := os.MkdirAll(filepath.Join(s.Dir, Dir), 0o755); err != nil {
		return err
	}
	for f, b := range buf {
		w, err := os.OpenFile(f, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
		if err != nil {
			return err
		}
		_, err = w.Write(b.Bytes())
		if cerr := w.Close(); err == nil {
			err = cerr
		}
		if err != nil {
			return err
		}
	}
	s.prune(now)
	return nil
}

func (s Store) prune(now time.Time) {
	oldest := now.Add(-Keep).UTC().Format("2006-01-02")
	es, _ := os.ReadDir(filepath.Join(s.Dir, Dir))
	for _, e := range es {
		if day, ok := strings.CutSuffix(e.Name(), ".jsonl"); ok && len(day) == len(oldest) && day < oldest {
			os.Remove(filepath.Join(s.Dir, Dir, e.Name()))
		}
	}
}

// Range is the samples that end in (from, to], oldest first.
func (s Store) Range(from, to time.Time) ([]Sample, error) {
	var out []Sample
	for day := from.UTC().Truncate(24 * time.Hour); !day.After(to); day = day.Add(24 * time.Hour) {
		b, err := os.ReadFile(s.file(day))
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return out, err
		}
		sc := bufio.NewScanner(bytes.NewReader(b))
		for sc.Scan() {
			var x Sample
			if json.Unmarshal(sc.Bytes(), &x) == nil && x.T > from.Unix() && x.T <= to.Unix() { // a line cut by a crash is skipped
				out = append(out, x)
			}
		}
	}
	return out, nil
}

// Last is the newest sample of today or yesterday, nil without one.
func (s Store) Last(now time.Time) *Sample {
	for _, day := range []time.Time{now, now.Add(-24 * time.Hour)} {
		if xs, _ := s.Range(day.UTC().Truncate(24*time.Hour), day.UTC().Truncate(24*time.Hour).Add(24*time.Hour)); len(xs) > 0 {
			return &xs[len(xs)-1]
		}
	}
	return nil
}

// First is the time of the oldest sample, zero without one.
func (s Store) First() time.Time {
	es, _ := os.ReadDir(filepath.Join(s.Dir, Dir)) // sorted by name, so by day
	for _, e := range es {
		day, err := time.Parse("2006-01-02.jsonl", e.Name())
		if err != nil {
			continue
		}
		if xs, _ := s.Range(day.Add(-time.Second), day.Add(24*time.Hour)); len(xs) > 0 {
			return time.Unix(xs[0].T, 0).UTC()
		}
	}
	return time.Time{}
}

// Thin averages the samples into steps, so a day fits in a chart. Memory and jobs keep their highest value: a page
// about trouble must not average a full memory away.
func Thin(in []Sample, step time.Duration) []Sample {
	sec := int64(step / time.Second)
	if sec <= 0 {
		return in
	}
	var out []Sample
	for i := 0; i < len(in); {
		k := i
		for k < len(in) && (in[k].T-1)/sec == (in[i].T-1)/sec {
			k++
		}
		out = append(out, Mean(in[i:k]))
		i = k
	}
	return out
}

// Mean is several samples as one, each weighing its length.
func Mean(in []Sample) Sample {
	var m Sample
	var w float64
	for _, x := range in {
		s := float64(max(1, x.S))
		w += s
		m.S += x.S
		m.T = max(m.T, x.T)
		m.CPU, m.IOWait, m.Steal, m.Load1 = m.CPU+s*x.CPU, m.IOWait+s*x.IOWait, m.Steal+s*x.Steal, m.Load1+s*x.Load1
		m.PCPU, m.PMem, m.PIO = m.PCPU+s*x.PCPU, m.PMem+s*x.PMem, m.PIO+s*x.PIO
		m.Mem, m.Swap, m.Jobs = max(m.Mem, x.Mem), max(m.Swap, x.Swap), max(m.Jobs, x.Jobs)
	}
	if w == 0 {
		return m
	}
	for _, f := range []*float64{&m.CPU, &m.IOWait, &m.Steal, &m.Load1, &m.PCPU, &m.PMem, &m.PIO} {
		*f = math.Round(*f/w*10) / 10
	}
	return m
}
