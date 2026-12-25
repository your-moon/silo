package gitlab

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

var now = time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)

type fake struct {
	*httptest.Server
	asked   []string
	answers map[string]string // by path, "404" and the like answer that status
}

func reader(t *testing.T, answers map[string]string, refs ...Ref) (*Reader, *fake) {
	t.Helper()
	f := &fake{answers: answers}
	f.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		at := strings.TrimPrefix(r.URL.Path, "/api/v4/projects/")
		f.asked = append(f.asked, at)
		if r.Header.Get("PRIVATE-TOKEN") != "s3cret" || r.Method != http.MethodGet {
			w.WriteHeader(401)
			return
		}
		switch a := f.answers[at]; a {
		case "":
			w.WriteHeader(404)
		case "403":
			w.WriteHeader(403)
		case "500":
			w.WriteHeader(500)
		case "elsewhere":
			http.Redirect(w, r, "/api/v4/projects/stolen", http.StatusFound)
		default:
			w.Write([]byte(a))
		}
	}))
	t.Cleanup(f.Close)
	r := New(filepath.Join(t.TempDir(), "gitlab.json"))
	r.Base = func() string { return f.URL }
	r.Token = func() (string, error) { return "s3cret", nil }
	r.Now = func() time.Time { return now }
	r.Want = func() []Ref { return refs }
	return r, f
}

var answers = map[string]string{
	"7/pipelines/50":                          `{"source":"merge_request_event","ref":"refs/merge-requests/12/head","sha":"aaa","status":"canceled","user":{"name":"Ana Example","username":"ana"}}`,
	"7/pipelines/50/jobs":                     `[{"id":1,"name":"test","stage":"check","status":"canceled","commit":{"title":"Fix login"}},{"id":2,"name":"lint","stage":"check","tag_list":["light"],"status":"failed","allow_failure":true,"commit":{"title":"Fix login"}}]`,
	"7/merge_requests/12":                     `{"iid":12,"title":"Login error on top","source_branch":"login-error","merge_commit_sha":"mmm"}`,
	"7/pipelines/51":                          `{"source":"push","ref":"main","sha":"mmm","status":"success"}`,
	"7/pipelines/51/jobs":                     `[{"id":3,"name":"deploy","commit":{"title":"Merge branch"}}]`,
	"7/repository/commits/mmm/merge_requests": `[{"iid":3,"title":"Older"},{"iid":12,"title":"Login error on top","source_branch":"login-error","merge_commit_sha":"mmm"}]`,
}

func TestAPipelineIsToldWithItsMergeRequestAndJobs(t *testing.T) {
	r, _ := reader(t, answers, Ref{7, 51, now}, Ref{7, 50, now})
	if err := r.Round(context.Background()); err != nil {
		t.Fatal(err)
	}
	i, ok := r.Get(7, 50)
	if !ok || i.Status != "canceled" || i.MR == nil || *i.MR != (MR{12, "Login error on top", "login-error"}) || i.Title != "Fix login" || i.By != "Ana Example" {
		t.Fatalf("%v %+v %+v", ok, i, i.MR)
	}
	if i.Jobs[1].Name != "test" || !i.Jobs[2].Allowed || len(i.Jobs[2].Tags) != 1 || i.Jobs[1].Allowed {
		t.Errorf("%+v", i.Jobs)
	}
	// The pipeline after the merge runs for main: only its commit leads back, and not to the first one listed.
	if i, _ := r.Get(7, 51); i.MR == nil || i.MR.IID != 12 {
		t.Errorf("%+v", i.MR)
	}
	// Another start reads the answers back, and the file holds no token.
	if i, ok := New(r.Path).Get(7, 50); !ok || i.MR.IID != 12 {
		t.Errorf("%v %+v", ok, i)
	}
	if b, _ := os.ReadFile(r.Path); strings.Contains(string(b), "s3cret") {
		t.Error("the token was written to disk")
	}
	if _, ok := (*Reader)(nil).Get(7, 50); ok {
		t.Error("no reader knows nothing")
	}
}

func TestASettledPipelineIsAskedAboutOnce(t *testing.T) {
	ref := Ref{7, 50, now.Add(-time.Minute)}
	r, f := reader(t, answers)
	r.Want = func() []Ref { return []Ref{ref} }
	round := func() int {
		t.Helper()
		n := len(f.asked)
		if err := r.Round(context.Background()); err != nil {
			t.Fatal(err)
		}
		return len(f.asked) - n
	}
	if round() == 0 || round() != 0 {
		t.Fatalf("asked %v", f.asked)
	}
	ref.End = now.Add(time.Minute) // a manual step ran since
	now2 := now.Add(2 * time.Minute)
	r.Now = func() time.Time { return now2 }
	if round() == 0 || round() != 0 {
		t.Errorf("a new job in it asks again, once: %v", f.asked)
	}
	r.Want = func() []Ref { return nil }
	round()
	if _, ok := r.Get(7, 50); ok {
		t.Error("a pipeline out of the window is forgotten")
	}
}

func TestAPipelineStillGoingIsAskedAboutAgain(t *testing.T) {
	r := New("")
	going := Info{Status: "running", At: now.Add(-2 * time.Minute)}
	for name, c := range map[string]struct {
		i    Info
		end  time.Time
		want bool
	}{
		"after a minute":           {going, now, true},
		"not within one":           {Info{Status: "pending", At: now.Add(-10 * time.Second)}, now, false},
		"rarely when long quiet":   {going, now.Add(-48 * time.Hour), false},
		"hidden, not every minute": {Info{Hidden: true, At: now.Add(-time.Hour)}, now, false},
		"hidden, next day":         {Info{Hidden: true, At: now.Add(-25 * time.Hour)}, now, true},
	} {
		if got := r.due(c.i, true, Ref{End: c.end}, now); got != c.want {
			t.Errorf("%s: %v", name, got)
		}
	}
}

func TestTheTokenGoesToGitLabOnly(t *testing.T) {
	r, f := reader(t, map[string]string{"7/pipelines/50": "elsewhere"}, Ref{7, 50, now})
	if err := r.Round(context.Background()); err == nil {
		t.Error("a redirect is not an answer")
	}
	if got := strings.Join(f.asked, " "); got != "7/pipelines/50" {
		t.Errorf("followed the redirect with the token: %s", got)
	}
	r.Base = func() string { return "http://gitlab.example.com" }
	r.client.Transport = refuse{t}
	if err := r.Round(context.Background()); err == nil || !strings.Contains(err.Error(), "https") {
		t.Errorf("%v", err)
	}
	if e, left := r.State(); e == "" || left != 1 {
		t.Errorf("%q %d", e, left)
	}
}

type refuse struct{ t *testing.T }

func (r refuse) RoundTrip(q *http.Request) (*http.Response, error) {
	r.t.Errorf("asked %s in clear text", q.URL)
	return nil, errors.New("no")
}

func TestWhatGitLabHidesOrFails(t *testing.T) {
	r, f := reader(t, map[string]string{"7/pipelines/50": "403", "7/pipelines/51": "500"}, Ref{7, 50, now}, Ref{7, 51, now}, Ref{7, 52, now})
	err := r.Round(context.Background())
	if err == nil || !strings.Contains(err.Error(), "500") {
		t.Fatalf("%v", err)
	}
	if len(f.asked) != 2 {
		t.Errorf("a failing GitLab is left alone until the next round: %v", f.asked)
	}
	if _, ok := r.Get(7, 50); ok {
		t.Error("a hidden pipeline has no answer")
	}
	if _, left := r.State(); left != 2 {
		t.Errorf("left %d", left)
	}
	r.Token = func() (string, error) { return "wrong", nil }
	if err := r.Round(context.Background()); err == nil || !strings.Contains(err.Error(), "401") || strings.Contains(err.Error(), "wrong") {
		t.Errorf("%v", err)
	}
}

// An answer from before a question was added stays in use and is asked for again, after the pipelines nobody asked
// about yet.
func TestAnOlderAnswerIsCompletedLast(t *testing.T) {
	r, f := reader(t, answers, Ref{7, 50, now.Add(-time.Hour)}, Ref{7, 51, now.Add(-time.Minute)})
	r.known[key(7, 50)] = Info{Status: "canceled", Title: "Fix login", At: now}
	if i, ok := r.Get(7, 50); !ok || i.Title != "Fix login" {
		t.Fatalf("an older answer is still an answer: %+v", i)
	}
	if err := r.Round(context.Background()); err != nil {
		t.Fatal(err)
	}
	if f.asked[0] != "7/pipelines/51" {
		t.Errorf("the unknown one goes first: %v", f.asked)
	}
	if i, _ := r.Get(7, 50); i.By != "Ana Example" {
		t.Errorf("%+v", i)
	}
	n := len(f.asked)
	if err := r.Round(context.Background()); err != nil || len(f.asked) != n {
		t.Errorf("asked again: %v %v", err, f.asked[n:])
	}
}

// Every page is made again after a new revision, so it must move with news only, and once for a round of it.
func TestTheRevisionMovesWithNewsOnly(t *testing.T) {
	say := map[string]string{}
	for k, v := range answers {
		say[k] = v
	}
	say["7/pipelines/50"] = `{"status":"running","ref":"main","sha":"aaa"}`
	refs := []Ref{{7, 50, now}, {7, 51, now.Add(-time.Hour)}}
	r, f := reader(t, say)
	r.Want = func() []Ref { return refs }
	clock := now
	r.Now = func() time.Time { return clock }
	step := func(what string, want uint64) {
		t.Helper()
		n := len(f.asked)
		clock = clock.Add(2 * time.Minute)
		if err := r.Round(context.Background()); err != nil {
			t.Fatal(err)
		}
		if len(refs) > 0 && len(f.asked) == n {
			t.Fatalf("%s: nothing was asked", what)
		}
		if got := r.Rev(); got != want {
			t.Errorf("%s: revision %d, want %d", what, got, want)
		}
	}
	if r.Rev() != 0 || (*Reader)(nil).Rev() != 0 {
		t.Error("nothing is known yet")
	}
	step("two pipelines in one round", 1)
	step("the running one, unchanged", 1)
	say["7/pipelines/50/jobs"] = `[{"id":1,"name":"test","status":"running"}]`
	step("a job of it went on", 2)
	say["7/pipelines/50"] = `{"status":"success","ref":"main","sha":"aaa"}`
	step("it ended", 3)
	refs = nil
	step("both forgotten", 4)
	step("nothing to forget", 4)
}

func TestARoundCutShortStillCountsWhatItLearned(t *testing.T) {
	r, _ := reader(t, map[string]string{"7/pipelines/50": `{"status":"success"}`, "7/pipelines/51": "500"}, Ref{7, 50, now}, Ref{7, 51, now})
	if err := r.Round(context.Background()); err == nil || r.Rev() != 1 {
		t.Errorf("%v, revision %d", err, r.Rev())
	}
}
