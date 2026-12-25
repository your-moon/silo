package pool

import (
	"bytes"
	"encoding/json"
	"net/http"
	"strconv"
	"sync"

	"github.com/your-moon/silo/internal/ci"
	"github.com/your-moon/silo/internal/report"
	"github.com/your-moon/silo/internal/webui"
)

// The app's pages are one HTML file; what they show comes from /api/v1/ui/, one resource per page. That JSON is made
// for this app and changes with it. Tools should read /api/v1/hosts or /metrics.
func (s *Server) registerUI(mux *http.ServeMux) {
	page := func(w http.ResponseWriter, r *http.Request) { webui.Page(w, http.StatusOK) }
	for _, p := range []string{"/{$}", "/queue", "/jobs", "/insights", "/hosts", "/caches"} {
		mux.HandleFunc("GET "+p, page)
	}
	mux.HandleFunc("GET /hosts/{host}", func(w http.ResponseWriter, r *http.Request) {
		status := http.StatusOK
		if _, err := s.loaded(r.PathValue("host")); err != nil {
			status = http.StatusNotFound
		}
		webui.Page(w, status)
	})
	mux.Handle("GET /assets/", webui.Assets())

	mux.HandleFunc("GET /api/v1/ui/nav", s.uiNav)
	mux.HandleFunc("GET /api/v1/ui/pipelines", s.uiPipelines)
	mux.HandleFunc("GET /api/v1/ui/pipelines/{id}", s.uiPipeline)
	mux.HandleFunc("GET /api/v1/ui/servers", s.uiServers)
	mux.HandleFunc("GET /api/v1/ui/queue", s.uiQueue)
	mux.HandleFunc("GET /api/v1/ui/waiting", s.uiWaiting)
	mux.HandleFunc("GET /api/v1/ui/jobs", s.uiJobs)
	mux.HandleFunc("GET /api/v1/ui/insights", s.uiInsights)
	mux.HandleFunc("GET /api/v1/ui/hosts", s.uiHosts)
	mux.HandleFunc("GET /api/v1/ui/hosts/{host}", s.uiHost)
	mux.HandleFunc("GET /api/v1/ui/caches", s.uiCaches)
	mux.Handle("GET /api/v1/ui/events", newEvents(s.stamp))
}

// writeUI sends v once it has encoded whole, so a failure is an error and not half a page.
func writeUI(w http.ResponseWriter, v any) {
	b, err := encodeUI(v)
	sendUI(w, b, err)
}

func encodeUI(v any) ([]byte, error) {
	var buf bytes.Buffer
	err := json.NewEncoder(&buf).Encode(v)
	return buf.Bytes(), err
}

func sendUI(w http.ResponseWriter, body []byte, err error) {
	if err != nil {
		http.Error(w, "encoding failed", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.Write(body)
}

// uiPage is one encoded answer of a fleetView. It is not a sync.Once: a build that failed or panicked is tried again.
type uiPage struct {
	mu   sync.Mutex // held while building, so a crowd of pages waits for one build
	rev  uint64
	body []byte
}

// get returns the answer, built if there is none yet for rev.
func (p *uiPage) get(rev uint64, build func() any) ([]byte, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.body != nil && p.rev == rev {
		return p.body, nil
	}
	b, err := encodeUI(build())
	if err != nil {
		return nil, err
	}
	p.rev, p.body = rev, b
	return b, nil
}

// servePage answers from p. Beside the view, the pages show the numbers of CacheStatsFrom, so those are its rev. What
// has no revision (this server's own cache counters, failed webhooks, a revoked token) is as old as the view at most.
func (s *Server) servePage(w http.ResponseWriter, p *uiPage, build func() any) {
	b, err := p.get(s.upstreamRev.Load(), build)
	sendUI(w, b, err)
}

// fleetOpts is what the pages show besides the hosts.
func (s *Server) fleetOpts(v *fleetView) report.FleetOpts {
	var names []string
	for _, h := range v.hosts {
		names = append(names, h.Name)
	}
	fl, ferr := s.Fleet()
	caches := s.shownCacheStats()
	o := report.FleetOpts{GitLab: s.gitlabURL(), ServerVersion: s.Version, Meta: s.meta(names), FleetNotice: ferr, Topo: &v.topo,
		Failures: s.Alerts.Failures(), CI: v.ci, Prewarm: s.prewarmConfig(names), Memo: caches.Memo, BuildCache: caches.BuildCache,
		BuildCacheProjects: caches.BuildCacheProjects, AutoCancel: s.AutoCancelStats()}
	if fl != nil {
		o.Pools = fl.RunnerPools()
		o.Groups = map[string][]string{}
		for _, g := range fl.GroupNames() {
			o.Groups[g] = fl.Members(g)
		}
	}
	return o
}

func (s *Server) uiNav(w http.ResponseWriter, r *http.Request) {
	hosts, _ := s.all()
	o := s.own(s.current())
	writeUI(w, struct {
		Hosts   []report.NavHost
		Version string
		Limited bool // ui_projects hides other teams' projects
	}{report.NavHosts(ownHosts(o, hosts)), s.Version, o != nil})
}

// ownOpts is fleetOpts with what ui_projects hides taken out.
func (s *Server) ownOpts(v *fleetView, o *report.Own) report.FleetOpts {
	opts := s.fleetOpts(v)
	if o == nil {
		return opts
	}
	opts.CI, opts.Memo, opts.FleetNotice = o.Only(v.ci), o.Memo(opts.Memo), o.Text(opts.FleetNotice)
	opts.BuildCacheProjects = o.BuildCacheProjects(opts.BuildCacheProjects)
	opts.AutoCancel = o.AutoCancel(opts.AutoCancel)
	for i, f := range opts.Failures {
		opts.Failures[i].Key, opts.Failures[i].Error = o.Text(f.Key), o.Text(f.Error)
	}
	for h, images := range opts.Prewarm {
		var mine []string
		for _, image := range images {
			if o.Text(image) == image {
				mine = append(mine, image)
			}
		}
		opts.Prewarm[h] = mine
	}
	return opts
}

// allPipelines are the pipelines of the window, newest first, worked out once per view.
func (s *Server) allPipelines(v *fleetView) []ci.Pipeline {
	v.pipeOnce.Do(func() {
		v.pipelines, v.activity = ci.Pipelines(v.ci, s.Now(), ci.Window), ci.Activity(v.ci, s.Now())
		for i := range v.pipelines {
			if g, ok := s.GitLab.Get(v.pipelines[i].ProjectID, v.pipelines[i].ID); ok {
				v.pipelines[i].Tell(g)
			}
		}
		v.changes = ci.Changes(v.pipelines)
	})
	return v.pipelines
}

// uiPipeline is what the list does not carry: why each job of one pipeline waited, and what its servers did meanwhile.
func (s *Server) uiPipeline(w http.ResponseWriter, r *http.Request) {
	id, _ := strconv.ParseInt(r.PathValue("id"), 10, 64)
	v := s.current()
	o := s.own(v)
	for _, p := range s.shown(v, o) {
		if p.ID == id {
			writeUI(w, report.PipelineDetail(p, o.Anon(v.ci), s.lives(v), s.Now(), s.gitlabURL(), s.samples, s.told))
			return
		}
	}
	http.NotFound(w, r)
}

// uiServers is every host now: its jobs, its load and its disks.
func (s *Server) uiServers(w http.ResponseWriter, r *http.Request) {
	v := s.current()
	hours, _ := strconv.Atoi(r.URL.Query().Get("hours"))
	o := s.own(v)
	pg := report.Servers(o.Anon(v.ci), s.lives(v), s.Now(), s.gitlabURL(), r.URL.Query().Get("host"), hours, s.samples, s.told)
	for i := range pg.Servers {
		for k, n := range pg.Servers[i].Notes {
			pg.Servers[i].Notes[k] = o.Text(n)
		}
	}
	writeUI(w, pg)
}

func (s *Server) uiPipelines(w http.ResponseWriter, r *http.Request) {
	v := s.current()
	q := r.URL.Query()
	open, _ := strconv.ParseInt(q.Get("open"), 10, 64)
	hour, _ := strconv.ParseInt(q.Get("hour"), 10, 64)
	o := s.own(v)
	shown := s.shown(v, o)
	changes, activity := v.changes, v.activity
	if o != nil {
		changes, activity = ci.Changes(shown), ci.Activity(o.Only(v.ci), s.Now())
	}
	pg := report.PipelinesView(changes, v.ci, s.Now(), s.gitlabURL(), report.PipelineQuery{Text: q.Get("q"), Sort: q.Get("sort"), Open: open, Hour: hour})
	pg.Hours = activity
	pg.GitLab.On = s.GitLab != nil
	pg.GitLab.Error, pg.GitLab.Left = s.GitLab.State()
	pg.GitLab.Error = o.Text(pg.GitLab.Error)
	writeUI(w, pg)
}

func (s *Server) uiQueue(w http.ResponseWriter, r *http.Request) {
	v := s.current()
	s.servePage(w, &v.queuePage, func() any { return report.QueueView(s.own(v).Only(v.ci), s.Now()) })
}

// uiWaiting is which jobs no runner has taken yet, as GitLab said a moment ago.
func (s *Server) uiWaiting(w http.ResponseWriter, r *http.Request) {
	v := s.current()
	o := s.own(v)
	listed := map[int64]bool{}
	for _, p := range s.shown(v, o) {
		listed[p.ID] = true
	}
	q, asked := s.GitLab.Waiting()
	writeUI(w, report.Waiting(q, o.Text(asked), s.GitLab != nil, v.ci, s.lives(v), s.Now(), s.gitlabURL(), s.told, func(id int64) bool { return listed[id] }, o))
}

func (s *Server) uiJobs(w http.ResponseWriter, r *http.Request) {
	v := s.current()
	s.servePage(w, &v.jobsPage, func() any {
		opts := s.ownOpts(v, s.own(v))
		pg := report.JobTimes(s.Now(), opts)
		pg.NameJobs(opts.CI, s.told, opts.GitLab, s.Now())
		return pg
	})
}

// uiInsights is what the week's CI wasted.
func (s *Server) uiInsights(w http.ResponseWriter, r *http.Request) {
	v := s.current()
	s.servePage(w, &v.insightsPage, func() any {
		o := s.own(v)
		shown := s.shown(v, o)
		changes := v.changes
		if o != nil {
			changes = ci.Changes(shown)
		}
		return report.Insights(s.Now(), s.ownOpts(v, o), changes, s.told, o)
	})
}

func (s *Server) uiHosts(w http.ResponseWriter, r *http.Request) {
	v := s.current()
	s.servePage(w, &v.hostsPage, func() any {
		o := s.own(v)
		opts := s.ownOpts(v, o)
		opts.CI, opts.Memo = o.Anon(v.ci), s.shownCacheStats().Memo // the pool's totals stay whole
		return report.Fleet(ownHosts(o, v.hosts), v.missing, s.Now(), opts)
	})
}

func (s *Server) uiCaches(w http.ResponseWriter, r *http.Request) {
	v := s.current()
	s.servePage(w, &v.cachesPage, func() any { return report.Caches(s.Now(), s.ownOpts(v, s.own(v))) })
}

func (s *Server) uiHost(w http.ResponseWriter, r *http.Request) {
	h, err := s.host(r.PathValue("host"))
	if err != nil {
		http.NotFound(w, r)
		return
	}
	h = s.own(s.current()).Host(h)
	writeUI(w, report.Host(report.View{Snap: h.Snap, Prev: h.Prev, Week: h.Week}, h.Plan, h.Target,
		report.Opts{Insight: h, GitLab: s.gitlabURL(), ServerVersion: s.Version, Meta: s.meta([]string{h.Name}), Topo: s.topoPtr()}))
}
