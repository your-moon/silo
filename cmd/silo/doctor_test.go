package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/your-moon/silo/internal/config"
	"github.com/your-moon/silo/internal/pool"
	"github.com/your-moon/silo/internal/scan"
	"github.com/your-moon/silo/internal/state"
)

// What the endpoints send, as text: the field names are the server's wire format, not this package's.
const (
	hostsPath    = "/api/v1/hosts"
	insightsPath = "/api/v1/ui/insights"
	cachesPath   = "/api/v1/ui/caches"
	jobsPath     = "/api/v1/ui/jobs"
)

func doctorAnswers() map[string]string {
	return map[string]string{
		hostsPath: `[
{"host":"team-1","disks":[{"mount":"/","used_pct":88,"used_bytes":141733920768,"free_bytes":19327352832}],"agent":{"version":"1.2.0","mode":"auto"},
 "alerts":[{"key":"team-1/disk-warn:/","level":"warn","message":"/ is 88% used (18.0 GiB free), at or above 85% (reserve is 12.0 GiB, so cleanup starts at 92%; raise disks.min_free to keep it under 85%)"}]},
{"host":"ci-2","disks":[],"agent":{"version":"1.1.0","mode":"observe"},
 "alerts":[{"key":"ci-2/stale","level":"warn","message":"last scan reached the server 3h0m0s ago"},{"key":"ci-2/disk-crit:/data","level":"crit","message":"/data is 97% used (3.0 GiB free), at or above 95%"}]}]`,
		insightsPath: `{"Named":true,
"Ranked":[{"Key":"queue","S":144000,"N":900},{"Key":"copies","S":90000,"N":40},{"Key":"flaky","S":10800,"N":9},{"Key":"unowned","Bytes":53687091200,"N":22}],
"Worst":{"Runner":"shared-1","Host":"ci-2","TotalS":113040,"P90S":720,"Jobs":610},
"Lanes":[{"Project":"acme/api","Job":"lint: [go]","Runner":"shared-1","Host":"ci-2","Runs":80,"P50S":20,"P90S":40,"WaitP90S":600,"WaitS":18000}],
"Flaky":[{"Project":"acme/web","Job":"e2e","Flakes":9,"Runs":60,"FlakeRate":0.15,"WastedS":7200,"ExamplePipelineID":77}],
"Copies":[{"Project":"acme/api","Commits":30,"S":72000,"PushAndMR":true,"ExamplePipelineID":55},{"Project":"acme/web","Commits":1,"S":1800,"PushAndMR":false}],
"Copied":2,"CopyBytes":21474836480,
"Unowned":[{"Host":"ci-2","Kind":"volume","Name":"old-data","Size":32212254720}],"UnownedMore":21,
"OwnersYAML":"# note\nowners:\n  - kind: volume\n    match: '^old-data$'\n    owner: CHANGE-ME\n"}`,
		cachesPath: `{"Hosts":["ci-2","team-1"],
"Warm":[{"Project":"acme/api","Cold":"cold on team-1 (checkout)"},{"Project":"acme/web","Cold":""}],
"Dups":[{"Identity":"go-mod","Kind":"dir","Hosts":["ci-2 9.0 GiB, used 1h ago","team-1 8.0 GiB, used 2h ago"]}],
"Prewarm":null,
"DBs":[{"Host":"ci-2","Bad":true,"Note":"the engine did not answer: refused"},
 {"Host":"team-1","Projects":[{"Project":"acme/api","Hits":"2","Builds":"18"},{"Project":"acme/web","Hits":"3","Builds":"1"}]}],
"BuildCache":[{"Proto":"gradle","Entries":"10","Size":"1.0 GiB","Hits":"10","Misses":"90","Puts":"90","Rejected":"0"},{"Proto":"go","Entries":"5","Size":"1.0 GiB","Hits":"900","Misses":"100","Puts":"5","Rejected":"0"}]}`,
		jobsPath: `{"Slowed":[{"Project":"acme/web","Job":"build","Note":"typically 9m in the last 48 hours, 4m before","By":2.25}],"SlowedMore":0,
"Slow":[{"Project":"acme/api","Note":"slower on ci-2"}]}`,
	}
}

// doctorServer answers with the given bodies; a path without one is a 404, as on an older server.
func doctorServer(t *testing.T, answers map[string]string) string {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, ok := answers[r.URL.Path]
		if !ok || r.Method != http.MethodGet {
			http.NotFound(w, r)
			return
		}
		w.Write([]byte(body))
	}))
	t.Cleanup(srv.Close)
	return srv.URL
}

func doctorFindings(t *testing.T, url string) []Finding {
	t.Helper()
	var out bytes.Buffer
	if err := cmdDoctor([]string{"--server", url, "--json"}, &out); err != nil {
		t.Fatal(err)
	}
	var fs []Finding
	if err := json.Unmarshal(out.Bytes(), &fs); err != nil {
		t.Fatalf("%v in %s", err, out.String())
	}
	return fs
}

func findingWith(fs []Finding, title string) *Finding {
	for i := range fs {
		if strings.Contains(fs[i].Title, title) {
			return &fs[i]
		}
	}
	return nil
}

func TestDoctorText(t *testing.T) {
	url := doctorServer(t, doctorAnswers())
	var out bytes.Buffer
	if err := cmdDoctor([]string{"--server", url + "/", "--top", "0"}, &out); err != nil {
		t.Fatal(err)
	}
	got := out.String()
	at := 0
	for _, want := range []string{ // in this order
		"silo doctor: " + url + ", 2 hosts", "1 critical,",
		"HOST HEALTH", "CRIT  ci-2: /data is 97% used", "The host is in mode observe",
		"team-1: / is 88% used", "min_free is too small", "- {mount: /, min_free: 23GiB}",
		"ci-2: last scan reached", "Hosts run 2 different versions", "1.1.0 on ci-2; 1.2.0 on team-1",
		"ci-2: the warm database engine is not healthy",
		"QUEUE AND FAST LANE", "Jobs waited 31.4 h for runner shared-1 on ci-2", "all runners took 40.0 h together",
		"acme/api :: lint: [go] takes 20 s but waited 5.0 h", "lint:\n          tags: [fast]",
		"DUPLICATE PIPELINES AND FLAKY JOBS", "acme/api: 30 commits ran twice, which took 20.0 h", url + "/?open=55", "all projects took 25.0 h together", "workflow:", "when: never",
		"acme/web :: e2e is flaky, which took 2.0 h", "9 of 60 runs (15%)", "all jobs took 3.0 h together",
		"acme/web: 1 commit ran twice, which took 30 min", "interruptible: true",
		"RECENT SLOWDOWNS", "acme/web :: build takes 2.2x as long", "Typically 9m", "acme/api is slower on one runner",
		"CACHES AND STORAGE", "50.0 GiB of disk has no owner (22 items)", "old-data on ci-2 (30.0 GiB)", "owners:\n", "match: '^old-data$'",
		"2 caches kept on several hosts, 20.0 GiB", "go-mod (ci-2 9.0 GiB",
		"team-1: only 21% of 24 database leases", "acme/api (18 builds)",
		"The gradle build cache answers only 10% of 100 lookups", "silo hook env",
		"acme/api is cold on team-1", "No base images are pre-warmed",
	} {
		i := strings.Index(got[at:], want)
		if i < 0 {
			t.Fatalf("%q is missing, or not after the one before it, in\n%s", want, got)
		}
		at += i
	}
	for _, not := range []string{"The go build cache", "build cache is empty", "acme/web is ", "NOT CHECKED"} {
		if strings.Contains(got, not) {
			t.Errorf("%q must not be there:\n%s", not, got)
		}
	}
}

func TestDoctorTopCutsTheTextOnly(t *testing.T) {
	url := doctorServer(t, doctorAnswers())
	var out bytes.Buffer
	if err := cmdDoctor([]string{"--server", url, "--top", "1"}, &out); err != nil {
		t.Fatal(err)
	}
	if s := out.String(); !strings.Contains(s, "CRIT  ci-2") || strings.Contains(s, "team-1: / is") || !strings.Contains(s, "4 more: --top 0 lists all") {
		t.Errorf("--top 1:\n%s", s)
	}
	n := map[string]int{}
	for _, f := range doctorFindings(t, url) {
		n[f.Category]++
	}
	if n["health"] != 5 || n["queue"] != 2 || n["pipelines"] != 3 || n["slowdowns"] != 2 || n["storage"] != 6 {
		t.Errorf("--json has everything: %v", n)
	}
	if err := cmdDoctor([]string{"--server", url, "--top", "-1"}, &out); err == nil {
		t.Error("--top -1 must be refused")
	}
}

func TestDoctorJSON(t *testing.T) {
	url := doctorServer(t, doctorAnswers())
	var out bytes.Buffer
	if err := cmdDoctor([]string{"--server", url, "--json"}, &out); err != nil {
		t.Fatal(err)
	}
	var raw []map[string]any
	if err := json.Unmarshal(out.Bytes(), &raw); err != nil {
		t.Fatal(err)
	}
	for _, k := range []string{"Severity", "Category", "Title", "Detail", "Action", "ImpactS", "ImpactBytes"} {
		if _, ok := raw[0][k]; !ok {
			t.Errorf("no %s in %v", k, raw[0])
		}
	}
	fs := doctorFindings(t, url)
	if fs[0].Severity != "crit" {
		t.Errorf("the critical one is first: %+v", fs[0])
	}
	if f := findingWith(fs, "acme/api: 30 commits"); f == nil || f.ImpactS != 72000 {
		t.Errorf("copies: %+v", f)
	}
	if f := findingWith(fs, "no owner"); f == nil || f.ImpactBytes != 50<<30 {
		t.Errorf("unowned: %+v", f)
	}
}

func TestDoctorStrict(t *testing.T) {
	a := doctorAnswers()
	url := doctorServer(t, a)
	for _, args := range [][]string{{"--strict"}, {"--strict", "--json"}, {"--strict", "--top", "1"}} {
		var out bytes.Buffer
		if err := cmdDoctor(append(args, "--server", url), &out); !errors.Is(err, errAlertsCrit) || out.Len() == 0 {
			t.Errorf("%v: want the report and exit 1, got %v", args, err)
		}
	}
	if err := cmdDoctor([]string{"--server", url}, &bytes.Buffer{}); err != nil {
		t.Errorf("without --strict: %v", err)
	}
	b := doctorAnswers()
	b[hostsPath] = strings.ReplaceAll(b[hostsPath], `"crit"`, `"warn"`)
	if err := cmdDoctor([]string{"--server", doctorServer(t, b), "--strict"}, &bytes.Buffer{}); err != nil {
		t.Errorf("warnings only: %v", err)
	}
}

// What did not answer is said, and nothing is concluded from it.
func TestDoctorPartialServer(t *testing.T) {
	for path, gone := range map[string]string{hostsPath: "ci-2: /data", insightsPath: "no owner", cachesPath: "gradle build cache", jobsPath: "slower on one runner"} {
		for name, body := range map[string]string{"404": "", "html": "<!doctype html>", "null": "null", "cut": `{"Named":`} {
			a := doctorAnswers()
			if a[path] = body; body == "" {
				delete(a, path)
			}
			fs := doctorFindings(t, doctorServer(t, a))
			if fs[0].Category != "unchecked" || fs[0].Severity != "warn" || !strings.Contains(fs[0].Detail, "GET "+path+": ") || fs[1].Category == "unchecked" {
				t.Errorf("%s %s: %+v", path, name, fs[:2])
			}
			if f := findingWith(fs, gone); f != nil {
				t.Errorf("%s %s: concluded %+v", path, name, f)
			}
			if len(fs) < 5 {
				t.Errorf("%s %s: the rest is still diagnosed, got %d", path, name, len(fs))
			}
		}
	}
	var out bytes.Buffer
	if err := cmdDoctor([]string{"--server", doctorServer(t, map[string]string{jobsPath: `{}`}), "--top", "1"}, &out); err != nil {
		t.Fatal(err)
	}
	if n := strings.Count(out.String(), "No answer about"); n != 3 {
		t.Errorf("--top must not hide what was not checked, %d of 3:\n%s", n, out.String())
	}
}

func TestDoctorUnreachableServer(t *testing.T) {
	t.Setenv("SILO_URL", "")
	srv := httptest.NewServer(http.NotFoundHandler())
	url := srv.URL
	for name, args := range map[string][]string{"no server": nil, "no scheme": {"--server", "silo:4180"}, "nothing answers": {"--server", url, "--json"}, "argument": {"--server", url, "now"}} {
		var out bytes.Buffer
		if err := cmdDoctor(args, &out); err == nil || errors.Is(err, errAlertsCrit) || out.Len() != 0 {
			t.Errorf("%s: err %v, output %q", name, err, out.String())
		}
	}
	srv.Close()
	if err := cmdDoctor([]string{"--server", url}, &bytes.Buffer{}); err == nil || !strings.Contains(err.Error(), "did not answer") {
		t.Errorf("a closed port: %v", err)
	}
}

func TestDoctorHealthyAndEmpty(t *testing.T) {
	t.Setenv("SILO_URL", doctorServer(t, map[string]string{
		hostsPath:    `[{"host":"ci-1","alerts":[],"disks":[],"agent":{"version":"1.2.0"}}]`,
		insightsPath: `{"Named":true}`, jobsPath: `{}`,
		cachesPath: `{"Prewarm":[{"Host":"ci-1","Image":"golang:1.24","State":"present"}],"BuildCache":[{"Proto":"go","Entries":"3","Hits":"1","Misses":"2","Puts":"3"}]}`}))
	var out bytes.Buffer
	if err := cmdDoctor(nil, &out); err != nil || !strings.Contains(out.String(), "Nothing to fix.") { // the server from $SILO_URL
		t.Errorf("%v\n%s", err, out.String())
	}
	out.Reset()
	if err := cmdDoctor([]string{"--json"}, &out); err != nil || strings.TrimSpace(out.String()) != "[]" {
		t.Errorf("no finding is an empty array, not null: %v %q", err, out.String())
	}
	fs := doctorFindings(t, doctorServer(t, map[string]string{hostsPath: `[]`, insightsPath: `{}`, jobsPath: `{}`, cachesPath: `{}`}))
	for _, want := range []string{"No host has sent a scan", "Job names are not known", "The remote build cache is empty"} {
		if findingWith(fs, want) == nil {
			t.Errorf("%q is missing in %+v", want, fs)
		}
	}
}

func TestDoctorNeverPrintsControlCharacters(t *testing.T) {
	a := doctorAnswers()
	a[jobsPath] = `{"Slowed":[{"Project":"p","Job":"x\u001b[2J\ny","Note":"n\u0007","By":2}]}`
	var out bytes.Buffer
	if err := cmdDoctor([]string{"--server", doctorServer(t, a)}, &out); err != nil {
		t.Fatal(err)
	}
	if s := out.String(); strings.ContainsAny(s, "\x1b\x07") || !strings.Contains(s, "p :: x [2J y") {
		t.Errorf("%q", s)
	}
}

func TestDoctorCIJobKey(t *testing.T) {
	for in, want := range map[string]string{"lint": "lint", "unit tests": "unit tests", "test 2/8": "test", "build: [arm64, 1.24]": "build", "deploy:prod": "'deploy:prod'", "it's: x": "'it''s: x'"} {
		if got := yamlScalar(ciJobKey(in)); got != want {
			t.Errorf("%q: %q want %q", in, got, want)
		}
	}
}

// Against the real pool server: a disk that warns for ever because its min_free is too small is found from the
// config up, and the setting doctor proposes ends it.
func TestDoctorFindsMinFreeTrapOnRealServer(t *testing.T) {
	now := time.Now()
	const gib = 1 << 30
	run := func(minFree string) []Finding {
		cfg, err := config.Parse([]byte("disks:\n  - {mount: /, min_free: "+minFree+"}\n"), true)
		if err != nil {
			t.Fatal(err)
		}
		data := t.TempDir()
		snap := &scan.Snapshot{SchemaVersion: 1, Host: "team-1", Time: now, Disks: []scan.Disk{{Mount: "/", Size: 150 * gib, Used: 132 * gib, Free: 18 * gib}}}
		if err := (state.Store{Dir: filepath.Join(data, "team-1")}).Save(snap); err != nil {
			t.Fatal(err)
		}
		srv := httptest.NewServer(pool.New(data, "", cfg).Handler())
		defer srv.Close()
		return doctorFindings(t, srv.URL)
	}
	fs := run("12GiB")
	if fs[0].Category == "unchecked" {
		t.Fatalf("every endpoint must be understood: %+v", fs[0])
	}
	f := findingWith(fs, "team-1: / is 88% used")
	if f == nil || !strings.Contains(f.Title, "reserve is 12.0 GiB, so cleanup starts at 92%") || !strings.Contains(f.Action, "min_free: 23GiB") {
		t.Fatalf("the trap: %+v", f)
	}
	if f = findingWith(run("23GiB"), "team-1: / is 88% used"); f == nil || strings.Contains(f.Title, "reserve is") || strings.Contains(f.Action, "min_free") {
		t.Fatalf("with the proposed min_free cleanup is due: %+v", f)
	}
}
