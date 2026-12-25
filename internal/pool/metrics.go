package pool

import (
	"bytes"
	"fmt"
	"math"
	"net/http"
	"sort"
	"strconv"
	"strings"

	"github.com/your-moon/silo/internal/alerts"
	"github.com/your-moon/silo/internal/gitlab"
	"github.com/your-moon/silo/internal/insight"
	"github.com/your-moon/silo/internal/memo"
	"github.com/your-moon/silo/internal/topo"
)

const promContentType = "text/plain; version=0.0.4; charset=utf-8"

type promSample struct {
	labels string
	val    string
}

type promWriter struct {
	buf bytes.Buffer
}

func (p *promWriter) family(name, typ, help string, samples []promSample) {
	if len(samples) == 0 {
		return
	}
	fmt.Fprintf(&p.buf, "# HELP %s %s\n", name, help)
	fmt.Fprintf(&p.buf, "# TYPE %s %s\n", name, typ)
	for _, s := range samples {
		if s.labels != "" {
			fmt.Fprintf(&p.buf, "%s{%s} %s\n", name, s.labels, s.val)
		} else {
			fmt.Fprintf(&p.buf, "%s %s\n", name, s.val)
		}
	}
}

func escapeLabel(v string) string {
	v = strings.ReplaceAll(v, `\`, `\\`)
	v = strings.ReplaceAll(v, "\n", `\n`)
	v = strings.ReplaceAll(v, `"`, `\"`)
	return v
}

func promLabels(kv ...string) string {
	var b strings.Builder
	for i := 0; i+1 < len(kv); i += 2 {
		if i > 0 {
			b.WriteByte(',')
		}
		b.WriteString(kv[i])
		b.WriteString(`="`)
		b.WriteString(escapeLabel(kv[i+1]))
		b.WriteByte('"')
	}
	return b.String()
}

func promFloat(v float64) (string, bool) {
	if math.IsNaN(v) || math.IsInf(v, 0) {
		return "", false
	}
	return strconv.FormatFloat(v, 'g', -1, 64), true
}

func promInt(v int64) string { return strconv.FormatInt(v, 10) }

// metrics renders Silo fleet, disk, owner, build cache, memo and warm DB telemetry in Prometheus text
// exposition format (0.0.4) with zero external dependencies.
func (s *Server) metrics(w http.ResponseWriter, r *http.Request) {
	v := s.current()
	hosts := make([]*insight.Host, len(v.hosts))
	copy(hosts, v.hosts)
	sort.Slice(hosts, func(i, j int) bool { return hosts[i].Name < hosts[j].Name })

	s.mu.Lock()
	psiSnap := make(map[string]topo.Sample, len(s.psi))
	for k, smp := range s.psi {
		psiSnap[k] = smp
	}
	s.mu.Unlock()

	var (
		scanAge     []promSample
		hostAlerts  []promSample
		hostPSI     []promSample
		applyFreed  []promSample
		applyFailed []promSample

		diskSize     []promSample
		diskUsed     []promSample
		diskFree     []promSample
		diskHeadroom []promSample
		diskGrowth7d []promSample
		diskDaysFull []promSample

		ownerBytes  []promSample
		ownerBudget []promSample

		dbTemplates []promSample
		dbLeases    []promSample
		dbUsed      []promSample
		dbCap       []promSample
		dbHits      []promSample
		dbBuilds    []promSample
	)

	now := s.Now()
	for _, h := range hosts {
		hl := promLabels("host", h.Name)
		if f, ok := promFloat(h.Age.Seconds()); ok {
			scanAge = append(scanAge, promSample{hl, f})
		}

		var warnN, critN int64
		for _, a := range h.Alerts {
			if a.Level == alerts.Crit {
				critN++
			} else {
				warnN++
			}
		}
		hostAlerts = append(hostAlerts,
			promSample{promLabels("host", h.Name, "level", alerts.Warn), promInt(warnN)},
			promSample{promLabels("host", h.Name, "level", alerts.Crit), promInt(critN)},
		)

		if smp, ok := psiSnap[h.Name]; ok && !smp.At.IsZero() && now.Sub(smp.At) <= topo.HostPSIMaxAge {
			if f, ok := promFloat(smp.Full); ok {
				hostPSI = append(hostPSI, promSample{hl, f})
			}
		}

		if la := h.Snap.LastApply; la != nil {
			applyFreed = append(applyFreed, promSample{hl, promInt(la.FreedBytes)})
			applyFailed = append(applyFailed, promSample{hl, promInt(int64(la.Failed))})
		}

		headroom := map[string]int64{}
		for _, dp := range h.Plan.Disks {
			if dp.Headroom != nil {
				headroom[dp.Disk.Mount] = dp.Headroom.Keep
			}
		}
		disks := append([]insight.DiskInfo(nil), h.Disks...)
		sort.Slice(disks, func(i, j int) bool { return disks[i].Disk.Mount < disks[j].Disk.Mount })
		for _, d := range disks {
			dl := promLabels("host", h.Name, "mount", d.Disk.Mount)
			diskSize = append(diskSize, promSample{dl, promInt(d.Disk.Size)})
			diskUsed = append(diskUsed, promSample{dl, promInt(d.Disk.Used)})
			diskFree = append(diskFree, promSample{dl, promInt(d.Disk.Free)})
			if keep, ok := headroom[d.Disk.Mount]; ok {
				diskHeadroom = append(diskHeadroom, promSample{dl, promInt(keep)})
			}
			if d.F.Has7d {
				if f, ok := promFloat(d.F.Rate7d); ok {
					diskGrowth7d = append(diskGrowth7d, promSample{dl, f})
				}
			}
			if d.F.HasDaysFull {
				if f, ok := promFloat(d.F.DaysFull); ok {
					diskDaysFull = append(diskDaysFull, promSample{dl, f})
				}
			}
		}

		owners := append([]insight.OwnerInfo(nil), h.Owners...)
		sort.Slice(owners, func(i, j int) bool { return owners[i].Owner < owners[j].Owner })
		for _, o := range owners {
			ol := promLabels("host", h.Name, "owner", o.Owner)
			ownerBytes = append(ownerBytes, promSample{ol, promInt(o.Total)})
			if o.HasMax {
				ownerBudget = append(ownerBudget, promSample{ol, promInt(o.Max)})
			}
		}

		if db := h.Snap.DB; db != nil {
			dbTemplates = append(dbTemplates, promSample{hl, promInt(int64(len(db.Templates)))})
			dbLeases = append(dbLeases, promSample{hl, promInt(int64(len(db.Leases)))})
			dbUsed = append(dbUsed, promSample{hl, promInt(db.Used)})
			dbCap = append(dbCap, promSample{hl, promInt(db.TmpfsCap)})
			dbHits = append(dbHits, promSample{hl, promInt(int64(db.Hits))})
			dbBuilds = append(dbBuilds, promSample{hl, promInt(int64(db.Builds))})
		}
	}

	var (
		bcHits     []promSample
		bcMisses   []promSample
		bcPuts     []promSample
		bcRejected []promSample
		bcEntries  []promSample
		bcBytes    []promSample
	)
	for _, st := range s.buildCacheStats() {
		pl := promLabels("proto", st.Proto)
		bcHits = append(bcHits, promSample{pl, promInt(st.Hits)})
		bcMisses = append(bcMisses, promSample{pl, promInt(st.Misses)})
		bcPuts = append(bcPuts, promSample{pl, promInt(st.Puts)})
		bcRejected = append(bcRejected, promSample{pl, promInt(st.Rejected)})
		bcEntries = append(bcEntries, promSample{pl, promInt(st.Entries)})
		bcBytes = append(bcBytes, promSample{pl, promInt(st.Bytes)})
	}

	var bcProjHits, bcProjMisses, bcProjBytes []promSample
	if s.BuildCache != nil {
		for _, st := range s.BuildCache.Store.ProjectStats() {
			pl := promLabels("namespace", st.Namespace, "proto", st.Proto)
			bcProjHits = append(bcProjHits, promSample{pl, promInt(st.Hits)})
			bcProjMisses = append(bcProjMisses, promSample{pl, promInt(st.Misses)})
			bcProjBytes = append(bcProjBytes, promSample{pl, promInt(st.Bytes)})
		}
	}

	var (
		memoHits   []promSample
		memoMisses []promSample
		memoSaved  []promSample
	)
	if s.Memo != nil {
		mstats := append([]memo.Stats(nil), s.Memo.Store.AllStats()...)
		sort.Slice(mstats, func(i, j int) bool { return mstats[i].Project < mstats[j].Project })
		for _, st := range mstats {
			proj := st.Label
			if proj == "" {
				proj = st.Project
			}
			ml := promLabels("project", proj)
			memoHits = append(memoHits, promSample{ml, promInt(int64(st.Hits))})
			memoMisses = append(memoMisses, promSample{ml, promInt(int64(st.Misses))})
			if f, ok := promFloat(st.SavedS); ok {
				memoSaved = append(memoSaved, promSample{ml, f})
			}
		}
	}

	var pw promWriter
	pw.family("silo_up", "gauge", "1 when the Silo pool server is serving.", []promSample{{val: "1"}})
	pw.family("silo_info", "gauge", "Silo pool server build information.", []promSample{{labels: promLabels("version", s.Version), val: "1"}})
	pw.family("silo_hosts_total", "gauge", "Number of hosts with a readable snapshot.", []promSample{{val: promInt(int64(len(hosts)))}})

	pw.family("silo_host_scan_age_seconds", "gauge", "Seconds since the server received the host's newest snapshot.", scanAge)
	pw.family("silo_host_alerts", "gauge", "Active alerts per host and severity level.", hostAlerts)
	pw.family("silo_host_psi_io_full_avg10", "gauge", "Most recently reported /proc/pressure/io full avg10 percentage.", hostPSI)
	pw.family("silo_host_last_apply_freed_bytes", "gauge", "Bytes freed by the host's last apply run.", applyFreed)
	pw.family("silo_host_last_apply_failed", "gauge", "Failed cleanup actions in the host's last apply run.", applyFailed)

	pw.family("silo_disk_size_bytes", "gauge", "Total size of the filesystem in bytes.", diskSize)
	pw.family("silo_disk_used_bytes", "gauge", "Used bytes on the filesystem.", diskUsed)
	pw.family("silo_disk_free_bytes", "gauge", "Free bytes available on the filesystem.", diskFree)
	pw.family("silo_disk_headroom_bytes", "gauge", "Configured/computed free-space headroom in bytes.", diskHeadroom)
	pw.family("silo_disk_growth_bytes_per_day_7d", "gauge", "7-day disk growth rate in bytes per day.", diskGrowth7d)
	pw.family("silo_disk_days_until_full", "gauge", "Projected days until the disk fills at the 7-day growth rate.", diskDaysFull)

	pw.family("silo_owner_bytes", "gauge", "Disk bytes attributed to each owner on a host.", ownerBytes)
	pw.family("silo_owner_budget_bytes", "gauge", "Configured disk budget in bytes for an owner.", ownerBudget)

	pw.family("silo_buildcache_hits_total", "counter", "Remote build cache hits since server start.", bcHits)
	pw.family("silo_buildcache_misses_total", "counter", "Remote build cache misses since server start.", bcMisses)
	pw.family("silo_buildcache_puts_total", "counter", "Remote build cache entries stored since server start.", bcPuts)
	pw.family("silo_buildcache_rejected_total", "counter", "Remote build cache uploads rejected (over max_entry) since server start.", bcRejected)
	pw.family("silo_buildcache_entries", "gauge", "Number of build cache entries on disk per protocol.", bcEntries)
	pw.family("silo_buildcache_bytes", "gauge", "Size of build cache entries on disk in bytes per protocol.", bcBytes)
	pw.family("silo_buildcache_project_hits_total", "counter", "Remote build cache hits of a namespace's jobs since server start.", bcProjHits)
	pw.family("silo_buildcache_project_misses_total", "counter", "Remote build cache misses of a namespace's jobs since server start.", bcProjMisses)
	pw.family("silo_buildcache_project_bytes", "gauge", "Size of a namespace's build cache entries on disk in bytes per protocol.", bcProjBytes)

	pw.family("silo_memo_hits_total", "counter", "Skipped CI steps (silo memo hits) per project.", memoHits)
	pw.family("silo_memo_misses_total", "counter", "Executed CI steps (silo memo misses) per project.", memoMisses)
	pw.family("silo_memo_saved_seconds_total", "counter", "Cumulative CI step seconds saved by silo memo per project.", memoSaved)

	pw.family("silo_db_templates", "gauge", "Warm migrated database templates on the host.", dbTemplates)
	pw.family("silo_db_leases", "gauge", "Active throwaway database leases on the host.", dbLeases)
	pw.family("silo_db_tmpfs_used_bytes", "gauge", "Bytes used by silo databases on the host.", dbUsed)
	pw.family("silo_db_tmpfs_cap_bytes", "gauge", "Tmpfs capacity in bytes of the host's database engine.", dbCap)
	pw.family("silo_db_hits_7d", "gauge", "Warm database template hits over the last 7 days.", dbHits)
	pw.family("silo_db_builds_7d", "gauge", "Cold database template builds over the last 7 days.", dbBuilds)

	if ac := s.AutoCancelStats(); ac.Mode != "" && ac.Mode != gitlab.ModeOff {
		ml := promLabels("mode", ac.Mode)
		pw.family("silo_autocancel_canceled_total", "counter", "Redundant GitLab pipelines canceled since server start.", []promSample{{ml, promInt(int64(ac.Canceled))}})
		pw.family("silo_autocancel_would_cancel_total", "counter", "Redundant GitLab pipelines observed in observe mode since server start.", []promSample{{ml, promInt(int64(ac.WouldCancel))}})
		if f, ok := promFloat(ac.SavedS); ok {
			pw.family("silo_autocancel_saved_seconds_total", "counter", "Estimated CI runner seconds saved by pipeline auto-cancel since server start.", []promSample{{ml, f}})
		}
	}

	w.Header().Set("Content-Type", promContentType)
	_, _ = pw.buf.WriteTo(w)
}
