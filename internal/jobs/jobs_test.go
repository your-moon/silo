package jobs

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

// The line a runner logs for a finished job.
const realLine = `Job succeeded  duration_s=7.57 gitlab_user_id=7 job=4101 job-status=success namespace_id=301 pipeline_id=3001 project=201 project_full_path=acme/lint-bot runner=r-ci-1 runner_name=ci-1-shell`

func colour(s string) string { // what the runner's logger writes: key, ESC[0m, =value
	out := strings.ReplaceAll(s, "=", "\x1b[0m=")
	return "\x1b[0;32m" + out + "\x1b[0;m"
}

func TestParseRealLine(t *testing.T) {
	j, ok := ParseLine(realLine)
	if !ok {
		t.Fatal("not parsed")
	}
	want := Job{ID: 4101, ProjectID: 201, Project: "acme/lint-bot", Status: "success", DurationS: 7.57, Runner: "r-ci-1", RunnerName: "ci-1-shell", PipelineID: 3001}
	if j != want {
		t.Fatalf("got %+v\nwant %+v", j, want)
	}
	if !j.OK() {
		t.Error("success is OK")
	}
}

func TestParseColouredAndFailedLines(t *testing.T) {
	j, ok := ParseLine(colour(realLine))
	if !ok || j.ID != 4101 || j.DurationS != 7.57 || j.Project != "acme/lint-bot" || j.Runner != "r-ci-1" {
		t.Fatalf("coloured line: %+v %v", j, ok)
	}
	failed := strings.Replace(strings.Replace(realLine, "Job succeeded", "Job failed", 1), "job-status=success", "job-status=failed", 1)
	j, ok = ParseLine(colour(failed))
	if !ok || j.OK() || j.Status != "failed" {
		t.Fatalf("failed line: %+v %v", j, ok)
	}
	// job-status is what the runner says, not just which of the two messages it was.
	j, ok = ParseLine(strings.Replace(failed, "job-status=failed", "job-status=canceled", 1))
	if !ok || j.Status != "canceled" || j.OK() {
		t.Fatalf("canceled: %+v %v", j, ok)
	}
	// A failed line without job-status still says failed.
	j, ok = ParseLine(strings.Replace(failed, " job-status=failed", "", 1))
	if !ok || j.Status != "failed" {
		t.Fatalf("no job-status: %+v %v", j, ok)
	}
	// A quoted value with a space.
	j, _ = ParseLine(strings.Replace(realLine, "runner_name=ci-1-shell", `runner_name="ci one"`, 1))
	if j.RunnerName != "ci one" || j.ID != 4101 {
		t.Fatalf("quoted: %+v", j)
	}
}

func TestParseLineRejectsOtherMessages(t *testing.T) {
	for _, m := range []string{
		"", "Checking for jobs... received  job=4101 repo_url=x runner=r-ci-1",
		"Job succeeded duration_s=x job=1", "Job succeeded duration_s=3 job=0", "Job succeeded duration_s=3",
		"Submitting job to coordinator...ok  job=1 duration_s=3",
	} {
		if j, ok := ParseLine(m); ok {
			t.Errorf("%q parsed as %+v", m, j)
		}
	}
}

func jline(t *testing.T, msg any, cursor string, usec int64) string {
	b, _ := json.Marshal(map[string]any{"MESSAGE": msg, "__CURSOR": cursor, "__REALTIME_TIMESTAMP": itoa(usec)})
	return string(b) + "\n"
}

func itoa(n int64) string { b, _ := json.Marshal(n); return string(b) }

func TestParseJournalStringAndByteArrayMessages(t *testing.T) {
	var bytesMsg []int // journalctl encodes a MESSAGE with control characters as an array of byte values
	for _, c := range []byte(colour(strings.Replace(realLine, "job=4101", "job=4102", 1))) {
		bytesMsg = append(bytesMsg, int(c))
	}
	in := jline(t, "Checking for jobs... nothing", "s=1", 1_765_000_000_000_000) +
		jline(t, realLine, "s=2", 1_765_000_100_000_000) +
		jline(t, bytesMsg, "s=3", 1_765_000_200_000_000) +
		"not json\n" +
		jline(t, "Checking for jobs... nothing", "s=4", 1_765_000_300_000_000)
	got, cur, err := ParseJournal(strings.NewReader(in), map[int64]Taken{})
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[0].ID != 4101 || got[1].ID != 4102 {
		t.Fatalf("%+v", got)
	}
	if cur != "s=4" {
		t.Errorf("cursor %q: must be the last entry read, not the last job", cur)
	}
	if !got[0].Time.Equal(time.UnixMicro(1_765_000_100_000_000).UTC()) {
		t.Errorf("time %v", got[0].Time)
	}
}

func TestCheckStderr(t *testing.T) {
	if CheckStderr("Hint: You are currently not seeing messages from other users and the system.") != ErrUnreadable {
		t.Error("permission hint must be ErrUnreadable")
	}
	if CheckStderr("-- No entries --") != nil {
		t.Error("no entries is fine")
	}
}

func TestArgs(t *testing.T) {
	a := strings.Join(Args("s=4;i=1", 0), " ")
	if !strings.Contains(a, "--after-cursor=s=4;i=1") || strings.Contains(a, "--since") {
		t.Errorf("%s", a)
	}
	if b := strings.Join(Args("", 7*24*time.Hour), " "); !strings.Contains(b, "--since=@") || strings.Contains(b, "--after-cursor") {
		t.Errorf("%s", b)
	}
}

// A fake journal: entries after the cursor's number, like journalctl --after-cursor.
type fakeJournal struct {
	lines []string // one JSON object each, cursor "s=<index+1>"
	calls [][]string
}

func (f *fakeJournal) src(_ context.Context, args []string) ([]byte, string, error) {
	f.calls = append(f.calls, args)
	after := 0
	for _, a := range args {
		if c, ok := strings.CutPrefix(a, "--after-cursor=s="); ok {
			after, _ = strconv.Atoi(c)
		}
	}
	var b strings.Builder
	for i, l := range f.lines {
		if i+1 > after {
			b.WriteString(l)
		}
	}
	return []byte(b.String()), "", nil
}

func (f *fakeJournal) add(t *testing.T, msg string, usec int64) {
	f.lines = append(f.lines, jline(t, msg, "s="+strconv.Itoa(len(f.lines)+1), usec))
}

func jobLine(id int) string {
	return strings.Replace(realLine, "job=4101", "job="+strconv.Itoa(id), 1)
}

func TestCollectResumesFromTheCursorAndCountsNoJobTwice(t *testing.T) {
	now := time.Unix(1_765_000_000, 0).UTC()
	us := now.UnixMicro()
	st := Store{Dir: t.TempDir()}
	f := &fakeJournal{}
	f.add(t, jobLine(1), us)
	f.add(t, "Checking for jobs... nothing", us+1)
	f.add(t, jobLine(2), us+2)
	r, err := st.Collect(context.Background(), f.src, now)
	if err != nil || r.Note != "" || len(r.New) != 2 {
		t.Fatalf("first read: %+v %v", r, err)
	}
	if !strings.Contains(strings.Join(f.calls[0], " "), "--since=@") {
		t.Errorf("first read has no cursor: %v", f.calls[0])
	}
	if st.Cursor() != "s=3" {
		t.Fatalf("cursor %q", st.Cursor())
	}
	// Nothing new: the same call returns no jobs.
	if r, _ = st.Collect(context.Background(), f.src, now); len(r.New) != 0 {
		t.Fatalf("second read counted %+v again", r.New)
	}
	// One new job; and a journal that replays job 2 (cursor lost): still counted once.
	f.add(t, jobLine(3), us+3)
	r, _ = st.Collect(context.Background(), f.src, now)
	if len(r.New) != 1 || r.New[0].ID != 3 {
		t.Fatalf("third read: %+v", r.New)
	}
	os.Remove(filepath.Join(st.Dir, CursorFile))
	if r, _ = st.Collect(context.Background(), f.src, now); len(r.New) != 0 {
		t.Fatalf("replayed journal counted %+v again", r.New)
	}
	all, _ := st.Load()
	if len(all) != 3 {
		t.Fatalf("record has %d jobs, want 3", len(all))
	}
}

func TestCollectUnreadableJournalSaysSoAndKeepsTheCursor(t *testing.T) {
	st := Store{Dir: t.TempDir()}
	st.SetCursor("s=9")
	src := func(context.Context, []string) ([]byte, string, error) {
		return nil, "Hint: You are currently not seeing messages from other users and the system.", nil
	}
	r, err := st.Collect(context.Background(), src, time.Now())
	if err != nil || !strings.Contains(r.Note, "systemd-journal") || len(r.New) != 0 {
		t.Fatalf("%+v %v", r, err)
	}
	if st.Cursor() != "s=9" {
		t.Errorf("cursor moved to %q", st.Cursor())
	}
}

func TestMergeRetention(t *testing.T) {
	now := time.Unix(1_765_000_000, 0).UTC()
	old := []Job{{ID: 1, Time: now.Add(-31 * 24 * time.Hour)}, {ID: 2, Time: now.Add(-29 * 24 * time.Hour)}}
	got, added := Merge(old, []Job{{ID: 3, Time: now}, {ID: 2, Time: now.Add(-29 * 24 * time.Hour)}}, now)
	if len(got) != 2 || got[0].ID != 2 || got[1].ID != 3 || added != 1 {
		t.Fatalf("%+v added %d: want jobs 2,3 (31 d old job dropped, id 2 not new)", got, added)
	}
}

const takenLine = `Added job to processing list  gitlab_user_id=7 job=4101 namespace_id=301 pipeline_id=3001 project=201 project_full_path=acme/lint-bot queue_depth=3 queue_size=12 repo_url=https://gitlab.example.com/acme/lint-bot.git runner=r-ci-1 runner_name=ci-1-shell time_in_queue_seconds=94.25`

func TestParseTaken(t *testing.T) {
	got, ok := ParseTaken(colour(takenLine))
	if !ok || got.ID != 4101 || got.QueueS != 94.25 || got.QueueSize != 12 {
		t.Fatalf("%v %+v", ok, got)
	}
	for _, m := range []string{
		strings.Replace(takenLine, "Added job to", "Removed job from", 1),
		strings.Replace(takenLine, "94.25", "-1", 1), strings.Replace(takenLine, "94.25", "NaN", 1), strings.Replace(takenLine, "94.25", "9e12", 1),
		strings.Replace(takenLine, " time_in_queue_seconds=94.25", "", 1), // a runner too old to log it
		realLine,
	} {
		if got, ok := ParseTaken(m); ok {
			t.Errorf("%q parsed as %+v", m, got)
		}
	}
}

// A job is taken in one read of the journal and ends in a later one: its wait must not be lost in between.
func TestCollectJoinsTheWaitAcrossReads(t *testing.T) {
	dir := t.TempDir()
	s := Store{Dir: dir}
	at := time.UnixMicro(1_765_000_000_000_000).UTC()
	f := &fakeJournal{lines: []string{jline(t, takenLine, "s=1", at.UnixMicro())}}
	res, err := s.Collect(context.Background(), f.src, at.Add(time.Minute))
	if err != nil || len(res.New) != 0 {
		t.Fatalf("%v %+v", err, res)
	}
	f.lines = append(f.lines, jline(t, realLine, "s=2", at.Add(10*time.Second).UnixMicro()),
		jline(t, strings.Replace(realLine, "job=4101", "job=4102", 1), "s=3", at.Add(20*time.Second).UnixMicro()))
	if res, err = s.Collect(context.Background(), f.src, at.Add(16*time.Minute)); err != nil || len(res.New) != 2 {
		t.Fatalf("%v %+v", err, res)
	}
	if j := res.New[0]; !j.QueueKnown || j.QueueS != 94.25 || j.QueueSize != 12 {
		t.Errorf("the wait was lost between two reads: %+v", j)
	}
	if j := res.New[1]; j.QueueKnown {
		t.Errorf("no line said how long 4102 waited: %+v", j)
	}
	if _, err := os.Stat(filepath.Join(dir, OpenFile)); !os.IsNotExist(err) {
		t.Errorf("nothing is running, but %s is still there (%v)", OpenFile, err)
	}
}

// A record from before the wait was read: reading the journal again fills it in, and never takes a wait away.
func TestReadingTheJournalAgainFillsInTheWait(t *testing.T) {
	s := Store{Dir: t.TempDir()}
	at := time.UnixMicro(1_765_000_000_000_000).UTC()
	old, _ := ParseLine(realLine)
	old.Time = at.Add(10 * time.Second)
	if _, err := s.Add([]Job{old}, at); err != nil {
		t.Fatal(err)
	}
	taken, done := jline(t, takenLine, "s=1", at.UnixMicro()), jline(t, realLine, "s=2", old.Time.UnixMicro())
	read := func(lines ...string) []Job {
		t.Helper()
		if err := os.Remove(filepath.Join(s.Dir, CursorFile)); err != nil && !os.IsNotExist(err) {
			t.Fatal(err)
		}
		res, err := s.Collect(context.Background(), (&fakeJournal{lines: lines}).src, at.Add(time.Minute))
		if err != nil {
			t.Fatal(err)
		}
		return res.New
	}
	if n := read(taken, done); len(n) != 1 || n[0].QueueS != 94.25 {
		t.Errorf("the server must learn the wait too: %+v", n)
	}
	withSlots := jline(t, strings.Replace(takenLine, "job=4101", "job=4101 max_builds=2", 1), "s=1", at.UnixMicro())
	if n := read(withSlots, done); len(n) != 1 || n[0].Slots != 2 {
		t.Errorf("a job recorded without its host's slots gets them: %+v", n)
	}
	if n := read(taken, done); len(n) != 0 {
		t.Errorf("and does not lose them again: %+v", n)
	}
	if n := read(done); len(n) != 0 {
		t.Errorf("a read without the wait says nothing new: %+v", n)
	}
	if js, err := s.Load(); err != nil || len(js) != 1 || !js[0].QueueKnown || js[0].QueueS != 94.25 {
		t.Errorf("%v %+v", err, js)
	}
}

// The runner's logger puts the level in front of everything above info, which is how every failed job is logged.
func TestParseFailedJobsAsTheRunnerLogsThem(t *testing.T) {
	const rest = `  duration_s=70.07 error=exit status 3 exit_code=3 failure_reason=script_failure gitlab_user_id=7 job=4103 job-status=failed namespace_id=301 pipeline_id=3001 project=201 project_full_path=acme/lint-bot runner=r-ci-1 runner_name=ci-1-shell`
	for _, head := range []string{"WARNING: Job failed: exit status 3", "ERROR: Job failed (system failure): prepare environment: exit status 1."} {
		for _, line := range []string{head + rest, "\x1b[0;33m" + strings.ReplaceAll(head+rest, "=", "\x1b[0;m=")} {
			j, ok := ParseLine(line)
			want := Job{ID: 4103, ProjectID: 201, Project: "acme/lint-bot", Status: "failed", FailureReason: "script_failure", DurationS: 70.07, Runner: "r-ci-1", RunnerName: "ci-1-shell", PipelineID: 3001}
			if !ok || j != want {
				t.Errorf("%q: %v %+v", line, ok, j)
			}
		}
	}
	if j, ok := ParseLine("WARNING: Checking for jobs... failed" + rest); ok {
		t.Errorf("not a finished job: %+v", j)
	}
}

func TestParseLineKeepsTheFailureReason(t *testing.T) {
	j, ok := ParseLine(`Job failed: exit status 1  duration_s=3 exit_code=1 failure_reason=script_failure job=9 job-status=failed project=2`)
	if !ok || j.FailureReason != "script_failure" {
		t.Fatalf("%v %+v", ok, j)
	}
}

const tookLine = `Added job to processing list                        builds=1 job=4102 max_builds=2 pipeline_id=3002 project=201 project_full_path=acme/shop queue_depth=1 queue_size=3 runner=r-ci-1 runner_name="ci-1 shell" time_in_queue_seconds=31`

func TestATakenJobCarriesWhatNamesItAndTheSlots(t *testing.T) {
	tk, ok := ParseTaken(colour(tookLine))
	want := Taken{ID: 4102, QueueS: 31, QueueSize: 3, ProjectID: 201, Project: "acme/shop", PipelineID: 3002, Runner: "r-ci-1", RunnerName: "ci-1 shell", Slots: 2}
	if !ok || tk != want {
		t.Fatalf("got %+v\nwant %+v", tk, want)
	}
}

func journal(at time.Time, msgs ...string) []byte {
	var b strings.Builder
	for i, m := range msgs {
		raw, _ := json.Marshal(map[string]string{"MESSAGE": m, "__REALTIME_TIMESTAMP": strconv.FormatInt(at.Add(time.Duration(i)*time.Second).UnixMicro(), 10), "__CURSOR": "c" + strconv.FormatInt(at.Unix()+int64(i), 10)})
		b.Write(raw)
		b.WriteByte('\n')
	}
	return []byte(b.String())
}

func reads(js ...[]byte) Source {
	return func(ctx context.Context, args []string) ([]byte, string, error) {
		if len(js) == 0 {
			return nil, "", nil
		}
		j := js[0]
		js = js[1:]
		return j, "", nil
	}
}

func TestCollectKnowsWhatStillRuns(t *testing.T) {
	now := time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)
	other := strings.Replace(tookLine, "job=4102", "job=4103", 1)
	done := strings.Replace(realLine, "job=4101", "job=4102", 1)
	running := func(js ...[]byte) string {
		s := Store{Dir: t.TempDir()}
		var res Result
		var err error
		src := reads(js...)
		for range js {
			if res, err = s.Collect(context.Background(), src, now); err != nil {
				t.Fatal(err)
			}
		}
		var ids []string
		for _, r := range res.Running {
			ids = append(ids, strconv.FormatInt(r.ID, 10))
		}
		return strings.Join(ids, " ")
	}
	at := now.Add(-time.Hour)
	if got := running(journal(at, tookLine, other)); got != "4102 4103" {
		t.Errorf("two taken: %q", got)
	}
	if got := running(journal(at, tookLine, other), journal(at.Add(time.Minute), done)); got != "4103" {
		t.Errorf("one ended in a later read: %q", got)
	}
	if got := running(journal(at, tookLine, other, "Removed job from processing list  builds=1 job=4103 max_builds=2")); got != "4102" {
		t.Errorf("one was dropped without a result: %q", got)
	}
	if got := running(journal(at, tookLine, "Starting multi-runner from /etc/gitlab-runner/config.toml...  builds=0 max_builds=0", other)); got != "4103" {
		t.Errorf("a runner that starts again runs nothing it ran before: %q", got)
	}
}

// The pulse reads the journal fifteen times between two scans. What it finds must still reach the server with a scan.
func TestJobsStayPendingUntilASnapshotCarriedThem(t *testing.T) {
	now := time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)
	s := Store{Dir: t.TempDir()}
	src := reads(journal(now.Add(-time.Hour), realLine), nil, nil, nil, nil)
	collect := func() Result {
		t.Helper()
		r, err := s.Collect(context.Background(), src, now)
		if err != nil {
			t.Fatal(err)
		}
		return r
	}
	if r := collect(); len(r.New) != 1 || len(r.Pending) != 1 {
		t.Fatalf("%+v", r)
	}
	r := collect()
	if len(r.New) != 0 || len(r.Pending) != 1 || r.Pending[0].ID != 4101 {
		t.Fatalf("read by the pulse, not delivered yet: %+v", r)
	}
	if err := s.Delivered(r.Pending); err != nil {
		t.Fatal(err)
	}
	if r := collect(); len(r.Pending) != 0 {
		t.Fatalf("delivered twice: %+v", r.Pending)
	}
}

// With -o json journalctl prints no hint when it may not show the unit's entries.
func TestAnUnreadableJournalIsNotAnIdleRunner(t *testing.T) {
	src := func(ctx context.Context, args []string) ([]byte, string, error) {
		if strings.Contains(strings.Join(args, " "), "json") {
			return nil, "", nil
		}
		return []byte("-- No entries --\n"), "Hint: You are currently not seeing messages from other users and the system.\n", nil
	}
	r, err := Store{Dir: t.TempDir()}.Collect(context.Background(), src, time.Now())
	if err != nil || r.Note != ErrUnreadable.Error() {
		t.Fatalf("%+v %v", r, err)
	}
}
