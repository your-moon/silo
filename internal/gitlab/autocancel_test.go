package gitlab

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

func rule(mode string) AutoCancelRule {
	return AutoCancelRule{Mode: mode, SameCommitPushMR: true, SupersededMR: true, MinAge: 10 * time.Second,
		ProtectBranches: []string{"main", "develop", "release/*", "prod*"}, ProtectJobs: []string{"deploy", "release", "publish", "migrate"}}
}

// state is a pipeline of project 7 that nothing protects.
func state(id int64, source, ref, sha string) PipelineState {
	return PipelineState{ProjectID: 7, Project: "acme/api", ID: id, Source: source, Ref: ref, SHA: sha, Status: "running", CreatedAt: now.Add(-time.Minute),
		Checked: true, DefaultBranch: "trunk", MRBranch: "login", InOpenMR: true}
}

func push(id int64, sha string) PipelineState { return state(id, "push", "login", sha) }
func ofMR(id, iid int64, sha string) PipelineState {
	return state(id, "merge_request_event", fmt.Sprintf("refs/merge-requests/%d/head", iid), sha)
}

func picked(cfg AutoCancelRule, ps ...PipelineState) []int64 {
	out := []int64{}
	for _, c := range PickRedundant(cfg, ps, now) {
		out = append(out, c.PipelineID)
	}
	slices.Sort(out)
	return out
}

func TestWhichPipelinesAreRedundant(t *testing.T) {
	with := func(p PipelineState, f func(*PipelineState)) PipelineState { f(&p); return p }
	otherProject := with(ofMR(51, 12, "aaa"), func(p *PipelineState) { p.ProjectID = 8 })
	for name, c := range map[string]struct {
		in   []PipelineState
		want []int64
	}{
		"push and merge request of one commit":        {[]PipelineState{push(50, "aaa"), ofMR(51, 12, "aaa")}, []int64{50}},
		"the same, the push started last":             {[]PipelineState{ofMR(50, 12, "aaa"), push(51, "aaa")}, []int64{51}},
		"another commit":                              {[]PipelineState{push(50, "aaa"), ofMR(51, 12, "bbb")}, nil},
		"another project":                             {[]PipelineState{push(50, "aaa"), otherProject}, nil},
		"no commit known":                             {[]PipelineState{push(50, ""), ofMR(51, 12, "")}, nil},
		"two pushes of one commit":                    {[]PipelineState{push(50, "aaa"), push(51, "aaa")}, nil},
		"the merge request pipeline has ended":        {[]PipelineState{push(50, "aaa"), with(ofMR(51, 12, "aaa"), func(p *PipelineState) { p.Status = "failed" })}, nil},
		"the push pipeline has ended":                 {[]PipelineState{with(push(50, "aaa"), func(p *PipelineState) { p.Status = "success" }), ofMR(51, 12, "aaa")}, nil},
		"waiting counts as active":                    {[]PipelineState{with(push(50, "aaa"), func(p *PipelineState) { p.Status = "pending" }), with(ofMR(51, 12, "aaa"), func(p *PipelineState) { p.Status = "created" })}, []int64{50}},
		"older commits of a merge request":            {[]PipelineState{ofMR(52, 12, "ccc"), ofMR(50, 12, "aaa"), ofMR(51, 12, "bbb")}, []int64{50, 51}},
		"the same commit of a merge request again":    {[]PipelineState{ofMR(50, 12, "aaa"), ofMR(51, 12, "aaa")}, []int64{50}},
		"two merge requests":                          {[]PipelineState{ofMR(50, 12, "aaa"), ofMR(51, 13, "bbb")}, nil},
		"the newer one has ended":                     {[]PipelineState{ofMR(50, 12, "aaa"), with(ofMR(51, 12, "bbb"), func(p *PipelineState) { p.Status = "canceled" })}, nil},
		"the merge request is not open":               {[]PipelineState{with(ofMR(50, 12, "aaa"), func(p *PipelineState) { p.InOpenMR = false }), ofMR(51, 12, "bbb")}, nil},
		"the newer one belongs to another of its kin": {[]PipelineState{ofMR(50, 12, "aaa"), with(ofMR(51, 12, "bbb"), func(p *PipelineState) { p.InOpenMR = false })}, nil},
		"a merge train is not superseded":             {[]PipelineState{with(ofMR(50, 12, "aaa"), func(p *PipelineState) { p.Ref = "refs/merge-requests/12/train" }), ofMR(51, 12, "bbb")}, nil},
		"nor does it supersede":                       {[]PipelineState{ofMR(50, 12, "aaa"), with(ofMR(51, 12, "bbb"), func(p *PipelineState) { p.Ref = "refs/merge-requests/12/train" })}, nil},
		"named twice, picked once":                    {[]PipelineState{push(50, "aaa"), push(50, "aaa"), ofMR(51, 12, "aaa")}, []int64{50}},
	} {
		if got := picked(rule(ModeAuto), c.in...); !slices.Equal(got, c.want) {
			t.Errorf("%s: %v, want %v", name, got, c.want)
		}
	}
	both := []PipelineState{push(50, "bbb"), ofMR(51, 12, "aaa"), ofMR(52, 12, "bbb")}
	cfg := rule(ModeObserve)
	if got := picked(cfg, both...); !slices.Equal(got, []int64{50, 51}) {
		t.Errorf("observe: %v", got)
	}
	cfg.SameCommitPushMR = false
	if got := picked(cfg, both...); !slices.Equal(got, []int64{51}) {
		t.Errorf("superseded only: %v", got)
	}
	cfg.SameCommitPushMR, cfg.SupersededMR = true, false
	if got := picked(cfg, both...); !slices.Equal(got, []int64{50}) {
		t.Errorf("same commit only: %v", got)
	}
	for _, mode := range []string{"", ModeOff, "Auto"} {
		if got := picked(rule(mode), both...); len(got) != 0 {
			t.Errorf("mode %q: %v", mode, got)
		}
	}
}

// Each guard alone keeps a pipeline that is redundant otherwise, whichever rule named it.
func TestEveryGuardHoldsAPipeline(t *testing.T) {
	job := func(name, status string) func(*PipelineState) {
		return func(p *PipelineState) {
			p.Jobs = []JobState{{Name: "test", Status: "running"}, {Name: name, Status: status}}
		}
	}
	branch := func(name string) func(*PipelineState) {
		return func(p *PipelineState) {
			if p.MRBranch = name; p.Source == "push" {
				p.Ref = name
			}
		}
	}
	for name, c := range map[string]struct {
		set  func(*PipelineState)
		held bool
	}{
		"nothing":                       {func(*PipelineState) {}, false},
		"not checked":                   {func(p *PipelineState) { p.Checked = false }, true},
		"a tag":                         {func(p *PipelineState) { p.Tag = true }, true},
		"the default branch":            {branch("trunk"), true},
		"the default branch not known":  {func(p *PipelineState) { p.DefaultBranch = "" }, true},
		"the branch not known":          {branch(""), true},
		"a protected branch":            {branch("main"), true},
		"in another case":               {branch("Main"), true},
		"a pattern":                     {branch("release/1.2"), true},
		"below a pattern":               {branch("release/1.2/hotfix"), true},
		"a prefix pattern":              {branch("production"), true},
		"only alike":                    {branch("mainline"), false},
		"only below in name":            {branch("fix/release"), false},
		"a schedule":                    {func(p *PipelineState) { p.Source = "schedule" }, true},
		"the web page":                  {func(p *PipelineState) { p.Source = "web" }, true},
		"a trigger":                     {func(p *PipelineState) { p.Source = "trigger" }, true},
		"the api":                       {func(p *PipelineState) { p.Source = "api" }, true},
		"another pipeline":              {func(p *PipelineState) { p.Source = "parent_pipeline" }, true},
		"too young":                     {func(p *PipelineState) { p.CreatedAt = now.Add(-9 * time.Second) }, true},
		"just old enough":               {func(p *PipelineState) { p.CreatedAt = now.Add(-10 * time.Second) }, false},
		"no age":                        {func(p *PipelineState) { p.CreatedAt = time.Time{} }, true},
		"a deploy runs":                 {job("deploy", "running"), true},
		"a deploy passed":               {job("deploy", "success"), true},
		"a deploy waits for a person":   {job("deploy", "manual"), true},
		"a deploy failed":               {job("deploy", "failed"), true},
		"a deploy is next":              {job("deploy", "pending"), true},
		"part of the name, any case":    {job("Run DB-Migrate: prod", "running"), true},
		"a deploy whose turn may come":  {job("deploy", "created"), false},
		"a skipped deploy":              {job("deploy", "skipped"), false},
		"a job that only runs the test": {job("lint", "success"), false},
		"a deploy cut off half way": {func(p *PipelineState) {
			p.Jobs = []JobState{{Name: "deploy", Status: "canceled", StartedAt: now.Add(-time.Minute)}}
		}, true},
	} {
		for kind, two := range map[string][]PipelineState{
			"push and merge request": {push(50, "aaa"), ofMR(51, 12, "aaa")},
			"superseded":             {ofMR(50, 12, "aaa"), ofMR(51, 12, "bbb")},
		} {
			c.set(&two[0])
			if got := len(picked(rule(ModeAuto), two...)) == 0; got != c.held {
				t.Errorf("%s, %s: held %v, want %v", kind, name, got, c.held)
			}
		}
	}
	bad := rule(ModeAuto)
	bad.ProtectBranches = []string{"["}
	if got := picked(bad, push(50, "aaa"), ofMR(51, 12, "aaa")); len(got) != 0 {
		t.Errorf("a pattern that cannot be read protects: %v", got)
	}
}

// hub is a GitLab that takes cancels.
type hub struct {
	*httptest.Server
	mu       sync.Mutex
	say      map[string]string // by path below /projects/
	asked    []string
	canceled []string
	refuse   int // the status a cancel gets instead
	words    string
	onAsk    func(at string)
}

func (h *hub) set(at, body string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.say[at] = body
}

func (h *hub) questions() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return len(h.asked)
}

func (h *hub) cancels() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return slices.Clone(h.canceled)
}

func item(id int64, source, ref, sha, status string) string {
	return fmt.Sprintf(`{"id":%d,"tag":false,"source":%q,"ref":%q,"sha":%q,"status":%q,"created_at":%q}`, id, source, ref, sha, status, now.Add(-time.Minute).Format(time.RFC3339))
}

// newHub has a push and a merge request pipeline of one commit (50, 51) and an older one of the merge request (49).
func newHub(t *testing.T) (*AutoCanceler, *hub, *bytes.Buffer) {
	t.Helper()
	mrRef := "refs/merge-requests/12/head"
	old, both, mr := item(49, "merge_request_event", mrRef, "aaa", "running"), item(50, "push", "login", "bbb", "running"), item(51, "merge_request_event", mrRef, "bbb", "running")
	h := &hub{words: `{"error":"insufficient_scope","error_description":"The request requires higher privileges"}`, say: map[string]string{
		"7":                             `{"default_branch":"trunk"}`,
		"7/pipelines":                   "[" + mr + "," + both + "," + old + "]",
		"7/pipelines/49":                old,
		"7/pipelines/50":                both,
		"7/pipelines/51":                mr,
		"7/pipelines/49/bridges":        `[]`,
		"7/pipelines/50/bridges":        `[]`,
		"7/pipelines/49/jobs":           `[{"id":1,"name":"test","status":"running","started_at":"2026-12-05T11:59:00Z"},{"id":2,"name":"deploy","status":"created"}]`,
		"7/pipelines/50/jobs":           `[{"id":3,"name":"test","status":"pending"},{"id":4,"name":"lint","status":"success"}]`,
		"7/merge_requests/12":           `{"iid":12,"state":"opened","source_branch":"login"}`,
		"7/merge_requests/12/pipelines": `[{"id":51},{"id":50},{"id":49}]`,
	}}
	h.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		at := strings.TrimPrefix(r.URL.Path, "/api/v4/projects/")
		if h.onAsk != nil {
			h.onAsk(at)
		}
		h.mu.Lock()
		defer h.mu.Unlock()
		h.asked = append(h.asked, at)
		if r.Header.Get("PRIVATE-TOKEN") != "s3cret" {
			w.WriteHeader(401)
			return
		}
		if r.Method == http.MethodPost {
			h.canceled = append(h.canceled, at)
			if h.refuse != 0 {
				w.WriteHeader(h.refuse)
				w.Write([]byte(h.words))
				return
			}
			w.Write([]byte(`{"status":"canceling"}`))
			return
		}
		body, ok := h.say[at]
		if !ok {
			w.WriteHeader(404)
			return
		}
		if body == "500" {
			w.WriteHeader(500)
			return
		}
		w.Write([]byte(body))
	}))
	t.Cleanup(h.Close)
	r := New(filepath.Join(t.TempDir(), "gitlab.json"))
	r.Base = func() string { return h.URL + "/" }
	r.Token = func() (string, error) { return "s3cret", nil }
	r.Now = func() time.Time { return now }
	log := &bytes.Buffer{}
	return &AutoCanceler{Reader: r, Log: slog.New(slog.NewJSONHandler(log, nil)), Typical: func(p int64) map[string]float64 {
		return map[string]float64{"test": 300, "lint": 20}
	}}, h, log
}

var acme = []Project{{7, "acme/api"}}

func round(t *testing.T, a *AutoCanceler, mode string) {
	t.Helper()
	if err := a.Round(context.Background(), rule(mode), acme); err != nil {
		t.Fatal(err)
	}
}

func TestRedundantPipelinesAreCanceledOnce(t *testing.T) {
	a, h, log := newHub(t)
	if s := a.Stats(); s.Mode != ModeOff {
		t.Errorf("before the first round: %+v", s)
	}
	round(t, a, ModeAuto)
	want := []string{"7/pipelines/50/cancel", "7/pipelines/49/cancel"}
	if got := h.cancels(); !slices.Equal(got, want) {
		t.Fatalf("canceled %v", got)
	}
	s := a.Stats()
	// 50: its test never started, 300 s. 49: its test ran for 60 of them, and no one knows how long a deploy takes.
	if s.Mode != ModeAuto || s.Canceled != 2 || s.WouldCancel != 0 || s.SavedS != 540 || s.LastError != "" || len(s.Recent) != 2 {
		t.Fatalf("%+v", s)
	}
	if r := s.Recent[0]; r.PipelineID != 49 || r.Project != "acme/api" || r.DryRun || !r.Time.Equal(now) || r.Reason != "superseded by pipeline 51 of merge request !12" {
		t.Errorf("%+v", r)
	}
	if r := s.Recent[1].Reason; r != "same commit as pipeline 51 of merge request !12" {
		t.Error(r)
	}
	// GitLab still lists them as running for a moment.
	round(t, a, ModeAuto)
	if got := h.cancels(); len(got) != 2 || a.Stats().Canceled != 2 {
		t.Errorf("tried again: %v", got)
	}
	if strings.Contains(log.String(), "s3cret") || strings.Count(log.String(), "redundant_pipeline") != 2 {
		t.Error(log)
	}
}

func TestObserveCancelsNothing(t *testing.T) {
	a, h, _ := newHub(t)
	round(t, a, ModeObserve)
	round(t, a, ModeObserve)
	if s := a.Stats(); len(h.cancels()) != 0 || s.WouldCancel != 2 || s.Canceled != 0 || s.SavedS != 540 || !s.Recent[0].DryRun || s.Mode != ModeObserve {
		t.Fatalf("%v %+v", h.cancels(), s)
	}
	round(t, a, ModeAuto) // the mode was changed while they still run
	if s := a.Stats(); len(h.cancels()) != 2 || s.Canceled != 2 {
		t.Errorf("%v %+v", h.cancels(), s)
	}
}

func TestOffAsksNothing(t *testing.T) {
	a, h, _ := newHub(t)
	round(t, a, ModeOff)
	if h.questions() != 0 || a.Stats().Mode != ModeOff {
		t.Errorf("asked %v", h.asked)
	}
	if s := (*AutoCanceler)(nil).Stats(); s.Mode != ModeOff {
		t.Errorf("%+v", s)
	}
}

// What the list does not say is read before a cancel, and whatever cannot be read keeps the pipeline.
func TestWhatIsReadBeforeACancelHoldsIt(t *testing.T) {
	mrRef := "refs/merge-requests/12/head"
	for name, c := range map[string]struct {
		say  map[string]string
		want []string
	}{
		"a tag": {map[string]string{"7/pipelines/50": strings.Replace(item(50, "push", "login", "bbb", "running"), `"tag":false`, `"tag":true`, 1)}, []string{"49"}},
		"no word about a tag": {map[string]string{"7/pipelines/50": strings.Replace(item(50, "push", "login", "bbb", "running"), `"tag":false,`, "", 1)},
			[]string{"49"}},
		"the default branch":               {map[string]string{"7": `{"default_branch":"login"}`}, nil},
		"no default branch":                {map[string]string{"7": `{}`}, nil},
		"a deploy that started since":      {map[string]string{"7/pipelines/49/jobs": `[{"name":"deploy","status":"running"}]`}, []string{"50"}},
		"it ended since":                   {map[string]string{"7/pipelines/50": item(50, "push", "login", "bbb", "success")}, []string{"49"}},
		"the one to keep ended since":      {map[string]string{"7/pipelines/51": item(51, "merge_request_event", mrRef, "bbb", "canceled")}, nil},
		"the merge request was merged":     {map[string]string{"7/merge_requests/12": `{"state":"merged","source_branch":"login"}`}, []string{"50"}},
		"it merges a protected branch":     {map[string]string{"7/merge_requests/12": `{"state":"opened","source_branch":"develop"}`}, []string{"50"}},
		"a merge request of a fork's kin":  {map[string]string{"7/merge_requests/12/pipelines": `[{"id":49}]`}, []string{"50"}},
		"its jobs cannot be read":          {map[string]string{"7/pipelines/50/jobs": ""}, []string{"49"}},
		"nor the pipelines it started":     {map[string]string{"7/pipelines/50/bridges": ""}, []string{"49"}},
		"those by their name of late":      {map[string]string{"7/pipelines/50/bridges": "", "7/pipelines/50/trigger_jobs": "[]"}, []string{"50", "49"}},
		"a protected job starts pipelines": {map[string]string{"7/pipelines/50/bridges": `[{"name":"Deploy all","status":"success"}]`}, []string{"49"}},
		"a child deploys": {map[string]string{"7/pipelines/50/bridges": `[{"name":"child","status":"running","downstream_pipeline":{"id":60}}]`,
			"7/pipelines/60/bridges": `[]`, "7/pipelines/60/jobs": `[{"name":"deploy","status":"running"}]`}, []string{"49"}},
		"a child only tests": {map[string]string{"7/pipelines/50/bridges": `[{"name":"child","status":"running","downstream_pipeline":{"id":60,"project_id":8}}]`,
			"8/pipelines/60/bridges": `[]`, "8/pipelines/60/jobs": `[{"name":"unit","status":"running"}]`}, []string{"50", "49"}},
		"a child that cannot be read": {map[string]string{"7/pipelines/50/bridges": `[{"name":"child","status":"running","downstream_pipeline":{"id":60}}]`}, []string{"49"}},
		"children without end":        {map[string]string{"7/pipelines/50/bridges": `[{"name":"child","status":"running","downstream_pipeline":{"id":50}}]`}, []string{"49"}},
	} {
		t.Run(name, func(t *testing.T) {
			a, h, _ := newHub(t)
			for at, body := range c.say {
				if h.say[at] = body; body == "" {
					delete(h.say, at)
				}
			}
			round(t, a, ModeAuto)
			var got []string
			for _, at := range h.cancels() {
				got = append(got, strings.TrimSuffix(strings.TrimPrefix(at, "7/pipelines/"), "/cancel"))
			}
			if !slices.Equal(got, c.want) {
				t.Errorf("canceled %v, want %v", got, c.want)
			}
			if n := a.Stats().Canceled; n != len(c.want) {
				t.Errorf("counted %d", n)
			}
		})
	}
}

func TestAHeldPipelineIsNotReadEveryRound(t *testing.T) {
	a, h, _ := newHub(t)
	h.say["7"] = `{"default_branch":"login"}`
	round(t, a, ModeAuto)
	n := h.questions()
	round(t, a, ModeAuto)
	if got := h.questions() - n; got != 1 {
		t.Errorf("%d questions, want the list only", got)
	}
	h.set("7", `{"default_branch":"trunk"}`)
	a.Reader.Now = func() time.Time { return now.Add(refusedFor) }
	round(t, a, ModeAuto)
	if got := h.cancels(); len(got) != 2 {
		t.Errorf("not looked at again: %v", got)
	}
}

func TestATokenThatMayOnlyReadPausesTheCancels(t *testing.T) {
	a, h, log := newHub(t)
	h.refuse = 403
	clock := now
	a.Reader.Now = func() time.Time { return clock }
	round(t, a, ModeAuto)
	s := a.Stats()
	if got := h.cancels(); len(got) != 1 || s.Canceled != 0 || len(s.Recent) != 0 || !strings.HasPrefix(s.LastError, "token lacks api scope to cancel pipelines") {
		t.Fatalf("%v %+v", got, s)
	}
	n := h.questions()
	clock = now.Add(cancelPause - time.Second)
	round(t, a, ModeAuto)
	if h.questions() != n || a.Stats().LastError == "" {
		t.Errorf("GitLab was asked in the pause, or the error is gone: %+v", a.Stats())
	}
	lines := strings.Split(strings.TrimSpace(log.String()), "\n")
	var line struct {
		Level, Msg string
		PipelineID int64 `json:"pipeline_id"`
	}
	if len(lines) != 1 || json.Unmarshal([]byte(lines[0]), &line) != nil || line.Level != "WARN" || line.Msg != "pipeline_cancel_failed" || line.PipelineID != 50 {
		t.Errorf("want one warning: %s", log)
	}
	h.mu.Lock()
	h.refuse = 0
	h.mu.Unlock()
	clock = now.Add(cancelPause)
	round(t, a, ModeAuto)
	if got := h.cancels(); !slices.Equal(got, []string{"7/pipelines/50/cancel", "7/pipelines/49/cancel"}) {
		t.Errorf("the refused one is not tried twice, the other one is: %v", got)
	}
	if s := a.Stats(); s.Canceled != 1 || s.LastError != "" {
		t.Errorf("%+v", s)
	}
}

func TestOtherRefusals(t *testing.T) {
	for status, c := range map[int]struct {
		says   string
		paused bool
	}{401: {"401", true}, 429: {"429", true}, 500: {"500", false}, 302: {"302", false}} {
		a, h, _ := newHub(t)
		h.refuse = status
		round(t, a, ModeAuto)
		if s := a.Stats(); s.Canceled != 0 || !strings.Contains(s.LastError, c.says) || now.Before(a.paused) != c.paused {
			t.Errorf("%d: %+v, paused until %v", status, s, a.paused)
		}
	}
	// Reading fails: the round ends, says so and cancels nothing it is not sure of.
	a, h, _ := newHub(t)
	h.say["7/pipelines/50/jobs"] = "500"
	if err := a.Round(context.Background(), rule(ModeAuto), acme); err == nil || len(h.cancels()) != 0 || a.Stats().LastError == "" {
		t.Errorf("%v %v %+v", err, h.cancels(), a.Stats())
	}
}

func TestACancelGoesToGitLabOnly(t *testing.T) {
	a, h, _ := newHub(t)
	ctx := context.Background()
	for _, base := range []string{"", "http://gitlab.example.com", "gitlab.example.com", "ftp://gitlab.example.com"} {
		if err := a.CancelPipeline(ctx, base, "s3cret", 7, 50); err == nil || strings.Contains(err.Error(), "reached") {
			t.Errorf("%q: %v", base, err)
		}
	}
	if err := a.CancelPipeline(ctx, h.URL, "s3cret", 0, 50); err == nil || h.questions() != 0 {
		t.Errorf("%v", err)
	}
	stolen := false
	other := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { stolen = true }))
	defer other.Close()
	moved := httptest.NewServer(http.RedirectHandler(other.URL, http.StatusTemporaryRedirect))
	defer moved.Close()
	if err := a.CancelPipeline(ctx, moved.URL, "s3cret", 7, 50); err == nil || stolen {
		t.Errorf("followed a redirect: %v", err)
	}
	ended := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.Write([]byte(`{"status":"success"}`)) }))
	defer ended.Close()
	if err := a.CancelPipeline(ctx, ended.URL, "s3cret", 7, 50); !errors.Is(err, errEnded) {
		t.Errorf("nothing was left to cancel: %v", err)
	}
	h.refuse, h.words = 403, `{"message":"no s3cret here"}`
	if err := a.CancelPipeline(ctx, h.URL, "s3cret", 7, 50); !errors.Is(err, errScope) || strings.Contains(err.Error(), "s3cret") {
		t.Errorf("%v", err)
	}
}

func TestOnlyTheLastActionsAreKept(t *testing.T) {
	a, h, _ := newHub(t)
	list := []string{}
	for id := int64(100); id < 115; id++ {
		sha := fmt.Sprint("c", id)
		p, m := item(id, "push", "login", sha, "running"), item(id+100, "merge_request_event", fmt.Sprintf("refs/merge-requests/%d/head", id), sha, "running")
		list = append(list, p, m)
		at := fmt.Sprintf("7/pipelines/%d", id)
		h.say[at], h.say[at+"00"], h.say[at+"/jobs"], h.say[at+"/bridges"] = p, m, "[]", "[]"
		h.say[fmt.Sprintf("7/pipelines/%d", id+100)] = m
	}
	h.say["7/pipelines"] = "[" + strings.Join(list, ",") + "]"
	var wg sync.WaitGroup // the pages read while a round runs
	wg.Add(1)
	go func() {
		defer wg.Done()
		for range 200 {
			a.Stats()
		}
	}()
	round(t, a, ModeAuto)
	wg.Wait()
	s := a.Stats()
	if s.Canceled != 15 || len(s.Recent) != keepRecent || s.Recent[0].PipelineID != 114 || s.Recent[9].PipelineID != 105 {
		t.Errorf("%+v", s)
	}
}

// The jobs are the last question before the cancel, so a deploy has the least time to start unseen.
func TestTheJobsAreReadLast(t *testing.T) {
	a, h, _ := newHub(t)
	round(t, a, ModeAuto)
	for i, at := range h.asked {
		if id, ok := strings.CutSuffix(at, "/cancel"); ok && h.asked[i-1] != id+"/jobs" {
			t.Errorf("%s came right after %s", at, h.asked[i-1])
		}
	}
}
