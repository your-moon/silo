package pool

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/your-moon/silo/internal/jobs"
	"github.com/your-moon/silo/internal/load"
	"github.com/your-moon/silo/internal/pulse"
)

func TestAPIPressure(t *testing.T) {
	s := New(t.TempDir(), "s3cret", nil)
	s.Now = func() time.Time { return now }
	ask := func() (PressureResponse, string) {
		t.Helper()
		rec := httptest.NewRecorder()
		s.apiPressure(rec, httptest.NewRequest("GET", "/api/v1/pressure", nil)) // no token
		var out PressureResponse
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil || rec.Code != http.StatusOK || rec.Header().Get("Content-Type") != "application/json" {
			t.Fatalf("%d %v %v %s", rec.Code, err, rec.Header(), rec.Body)
		}
		return out, rec.Body.String()
	}
	if _, body := ask(); strings.TrimSpace(body) != `{"hosts":{}}` {
		t.Errorf("no hosts: %s", body)
	}

	sample := func(t time.Time) *load.Sample {
		return &load.Sample{T: t.Unix(), S: 60, CPU: 42, PCPU: 12.4, PIO: 3.1, PMem: .5}
	}
	// put writes what a pulse of host leaves here; received is by the server's clock, the times in l by the host's.
	put := func(host string, received time.Time, l pulse.Live) {
		t.Helper()
		dir := filepath.Join(s.Data, host)
		if err := pulse.Save(dir, l); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(filepath.Join(dir, pulse.LiveFile), received, received); err != nil {
			t.Fatal(err)
		}
	}
	ago := func(d time.Duration) time.Time { return now.Add(-d) }
	busy := func(age int64, fresh bool) HostPressure {
		return HostPressure{CPUPSI: 12.4, IOPSI: 3.1, MemPSI: .5, CPUPct: 42, AgeSeconds: age, Fresh: fresh}
	}

	put("ci-1", ago(18*time.Second), pulse.Live{Time: ago(18 * time.Second), Last: sample(ago(18 * time.Second)),
		Procs: []load.Proc{{Name: "secret-tool"}}, Running: []jobs.Taken{{Project: "acme/hidden"}}})
	put("edge", ago(3*time.Minute), pulse.Live{Time: ago(3 * time.Minute), Last: sample(ago(3 * time.Minute))})
	put("stale", ago(181*time.Second), pulse.Live{Time: ago(181 * time.Second), Last: sample(ago(181 * time.Second))})
	// its clock is an hour ahead: only when the pulse arrived counts
	put("skewed", ago(5*time.Second), pulse.Live{Time: now.Add(time.Hour), Last: sample(now.Add(time.Hour))})
	// the first pulse after a boot has no sample; the last one on record is 90 seconds older than it
	put("booted", ago(10*time.Second), pulse.Live{Time: ago(10 * time.Second)})
	if err := (load.Store{Dir: filepath.Join(s.Data, "booted")}).Append([]load.Sample{*sample(ago(100 * time.Second))}, now); err != nil {
		t.Fatal(err)
	}
	put("no-kernel-counters", now, pulse.Live{Time: now, LoadNote: "none here"})
	if err := os.MkdirAll(filepath.Join(s.Data, "never-pulsed"), 0o755); err != nil {
		t.Fatal(err)
	}
	put("memo", now, pulse.Live{Time: now, Last: sample(now)}) // the server's own directory

	got, body := ask()
	want := map[string]HostPressure{"ci-1": busy(18, true), "edge": busy(180, true), "stale": busy(181, false), "skewed": busy(5, true), "booted": busy(100, true)}
	if !reflect.DeepEqual(got.Hosts, want) {
		t.Errorf("got  %+v\nwant %+v", got.Hosts, want)
	}
	if !strings.Contains(body, `"ci-1":{"cpu_psi":12.4,"io_psi":3.1,"mem_psi":0.5,"cpu_pct":42,"age_seconds":18,"fresh":true}`) {
		t.Errorf("the names other programs read: %s", body)
	}
	if strings.Contains(body, "secret-tool") || strings.Contains(body, "acme") {
		t.Errorf("says more than the pressure: %s", body)
	}
}

func BenchmarkAPIPressure(b *testing.B) {
	s := New(b.TempDir(), "", nil)
	for _, h := range []string{"ci-1", "ci-2", "ci-3", "ci-4", "ci-5"} {
		if err := pulse.Save(filepath.Join(s.Data, h), pulse.Live{Time: time.Now(), Last: &load.Sample{T: time.Now().Unix(), S: 60}, Procs: make([]load.Proc, 20)}); err != nil {
			b.Fatal(err)
		}
	}
	for b.Loop() {
		s.apiPressure(httptest.NewRecorder(), nil)
	}
}
