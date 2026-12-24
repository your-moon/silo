package pool

import (
	"bytes"
	"encoding/json"
	"net/http"
	"strconv"

	"github.com/your-moon/silo/internal/ci"
	"github.com/your-moon/silo/internal/report"
	"github.com/your-moon/silo/internal/webui"
)

// The app's pages are one HTML file; what they show comes from /api/v1/ui/, one resource per page. That JSON is made
// for this app and changes with it. Tools should read /api/v1/hosts or /metrics.
func (s *Server) registerUI(mux *http.ServeMux) {
	page := func(w http.ResponseWriter, r *http.Request) { webui.Page(w, http.StatusOK) }
	for _, p := range []string{"/{$}", "/queue", "/jobs", "/hosts", "/caches"} {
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
	mux.HandleFunc("GET /api/v1/ui/hosts", s.uiHosts)
	mux.HandleFunc("GET /api/v1/ui/hosts/{host}", s.uiHost)
	mux.HandleFunc("GET /api/v1/ui/caches", s.uiCaches)
}

// writeUI sends v once it has encoded whole, so a failure is an error and not half a page.
func writeUI(w http.ResponseWriter, v any) {
	var buf bytes.Buffer
	if err := json.NewEncoder(&buf).Encode(v); err != nil {
		http.Error(w, "encoding failed", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	buf.WriteTo(w)
}

// fleetOpts is what the pages show besides the hosts.
func (s *Server) fleetOpts(v *fleetView) report.FleetOpts {
	var names []string
	for _, h := range v.hosts {
		names = append(names, h.Name)
	}
	fl, ferr := s.Fleet()
	o := report.FleetOpts{GitLab: s.gitlabURL(), ServerVersion: s.Version, Meta: s.meta(names), FleetNotice: ferr, Topo: &v.topo,
		Failures: s.Alerts.Failures(), CI: v.ci, Prewarm: s.prewarmConfig(names), Memo: s.Memo.Store.AllStats(), BuildCache: s.buildCacheStats()}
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
	writeUI(w, struct {
		Hosts   []report.NavHost
		Version string
	}{report.NavHosts(hosts), s.Version})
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
	for _, p := range s.allPipelines(v) {
		if p.ID == id {
			writeUI(w, report.PipelineDetail(p, v.ci, s.lives(v), s.Now(), s.gitlabURL(), s.samples, s.told))
			return
		}
	}
	http.NotFound(w, r)
}

// uiServers is every host now: its jobs, its load and its disks.
func (s *Server) uiServers(w http.ResponseWriter, r *http.Request) {
	v := s.current()
	hours, _ := strconv.Atoi(r.URL.Query().Get("hours"))
	writeUI(w, report.Servers(v.ci, s.lives(v), s.Now(), s.gitlabURL(), r.URL.Query().Get("host"), hours, s.samples, s.told))
}

func (s *Server) uiPipelines(w http.ResponseWriter, r *http.Request) {
	v := s.current()
	q := r.URL.Query()
	open, _ := strconv.ParseInt(q.Get("open"), 10, 64)
	hour, _ := strconv.ParseInt(q.Get("hour"), 10, 64)
	s.allPipelines(v)
	pg := report.PipelinesView(v.changes, v.ci, s.Now(), s.gitlabURL(), report.PipelineQuery{Text: q.Get("q"), Sort: q.Get("sort"), Open: open, Hour: hour})
	pg.Hours = v.activity
	pg.GitLab.On = s.GitLab != nil
	pg.GitLab.Error, pg.GitLab.Left = s.GitLab.State()
	writeUI(w, pg)
}

func (s *Server) uiQueue(w http.ResponseWriter, r *http.Request) {
	writeUI(w, report.QueueView(s.current().ci, s.Now()))
}

// uiWaiting is which jobs no runner has taken yet, as GitLab said a moment ago.
func (s *Server) uiWaiting(w http.ResponseWriter, r *http.Request) {
	v := s.current()
	listed := map[int64]bool{}
	for _, p := range s.allPipelines(v) {
		listed[p.ID] = true
	}
	q, asked := s.GitLab.Waiting()
	writeUI(w, report.Waiting(q, asked, s.GitLab != nil, v.ci, s.lives(v), s.Now(), s.gitlabURL(), s.told, func(id int64) bool { return listed[id] }))
}

func (s *Server) uiJobs(w http.ResponseWriter, r *http.Request) {
	writeUI(w, report.JobTimes(s.Now(), s.fleetOpts(s.current())))
}

func (s *Server) uiHosts(w http.ResponseWriter, r *http.Request) {
	v := s.current()
	writeUI(w, report.Fleet(v.hosts, v.missing, s.Now(), s.fleetOpts(v)))
}

func (s *Server) uiCaches(w http.ResponseWriter, r *http.Request) {
	writeUI(w, report.Caches(s.Now(), s.fleetOpts(s.current())))
}

func (s *Server) uiHost(w http.ResponseWriter, r *http.Request) {
	h, err := s.host(r.PathValue("host"))
	if err != nil {
		http.NotFound(w, r)
		return
	}
	writeUI(w, report.Host(report.View{Snap: h.Snap, Prev: h.Prev, Week: h.Week}, h.Plan, h.Target,
		report.Opts{Insight: h, GitLab: s.gitlabURL(), ServerVersion: s.Version, Meta: s.meta([]string{h.Name}), Topo: s.topoPtr()}))
}
