// Package topo knows which hosts share hardware: libvirt guests whose disk files live on another host's disk,
// and the shared cache services many hosts use. Everything here is pure: the pool server feeds it snapshots.
package topo

import (
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/your-moon/silo/internal/config"
	"github.com/your-moon/silo/internal/scan"
	"github.com/your-moon/silo/internal/units"
)

const (
	// HostPSIMaxAge is how fresh a backing host's I/O pressure must be to count for its guests.
	HostPSIMaxAge = 5 * time.Minute
	// StaleScans is how many scan intervals old a guest's snapshot may be before its free space is not believed.
	StaleScans = 3
)

// HostIn is what the topology needs to know about one host.
type HostIn struct {
	Name string
	Snap *scan.Snapshot // newest
	Week *scan.Snapshot // about a week older, or nil
	Cfg  *config.Config
}

// Link is one guest disk file on a backing host, joined to the guest that owns it.
type Link struct {
	Backing   string // host whose disk holds the file
	Mount     string // that disk's mount point
	Guest     string // guest host name; "" when no guest could be matched
	Disk      string // the file
	Format    string
	Virtual   int64
	Allocated int64
	Via       string // config | uuid | ""
}

// Room is what the file can still grow: virtual size minus what it holds.
func (l Link) Room() int64 {
	if l.Virtual > l.Allocated {
		return l.Virtual - l.Allocated
	}
	return 0
}

// Join maps every guest disk file of every backing host to its guest. The backing host's config
// (guests: disk -> host) wins; otherwise the file's domain UUID is matched to a host's own VM UUID.
func Join(hosts []HostIn) []Link {
	byUUID := map[string]string{}
	for _, h := range hosts {
		if h.Snap != nil && h.Snap.Hardware != nil && h.Snap.Hardware.VMUUID != "" {
			byUUID[scan.NormUUID(h.Snap.Hardware.VMUUID)] = h.Name
		}
	}
	var out []Link
	for _, h := range hosts {
		if h.Snap == nil || h.Snap.Hardware == nil {
			continue
		}
		cfgGuest := map[string]string{}
		if h.Cfg != nil {
			for _, g := range h.Cfg.Guests {
				cfgGuest[g.Disk] = g.Host
			}
		}
		for _, d := range h.Snap.Hardware.GuestDisks {
			l := Link{Backing: h.Name, Mount: d.Mount, Disk: d.Path, Format: d.Format, Virtual: d.Virtual, Allocated: d.Allocated}
			if g, ok := cfgGuest[d.Path]; ok {
				l.Guest, l.Via = g, "config"
			} else if g, ok := byUUID[scan.NormUUID(d.UUID)]; ok && d.UUID != "" && g != h.Name {
				l.Guest, l.Via = g, "uuid"
			}
			out = append(out, l)
		}
	}
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].Backing != out[j].Backing {
			return out[i].Backing < out[j].Backing
		}
		return out[i].Disk < out[j].Disk
	})
	return out
}

// GuestState is what a guest's latest snapshot says about its own free space.
type GuestState struct {
	Free int64 // free bytes summed over the guest's filesystems
	// Usable is what the guest can still write before its own cleanup stops it: per disk, the free space
	// above its reserve plus one burst (the guest's apply runs every few minutes, so a burst can dip below
	// the reserve first). Set only when the guest's cleanup is in auto mode (Guarded); otherwise all Free counts.
	Usable   int64
	Guarded  bool
	Age      time.Duration
	Interval time.Duration // the guest's scan interval
	Known    bool          // a snapshot exists
}

// Fresh reports whether the snapshot is recent enough to believe (at most StaleScans intervals old).
func (g GuestState) Fresh() bool {
	return g.Known && g.Interval > 0 && g.Age <= StaleScans*g.Interval
}

// Part is one guest's share of a disk's possible growth.
type Part struct {
	Guest string
	Bytes int64
	Basis string // free (guest's own free space, capped by the file room) | virtual-allocated (stale or unknown guest)
}

// GuestGrowth is the headroom rule, per backing disk: what its guests may still take from it.
// Per guest the answer is the room of its files on this disk (virtual size - allocated bytes), and when the
// guest's snapshot is fresh, at most the free space the guest reports, because a guest cannot write more than it
// has free. A stale snapshot or an unmatched file falls back to the room alone. The backing disk then keeps its
// own headroom plus the sum (see plan.NewHeadroomWithGuests).
func GuestGrowth(links []Link, guests map[string]GuestState) (total int64, parts []Part) {
	room := map[string]int64{}
	var names []string
	for _, l := range links {
		if _, ok := room[l.Guest]; !ok {
			names = append(names, l.Guest)
		}
		room[l.Guest] += l.Room()
	}
	sort.Strings(names)
	for _, n := range names {
		p := Part{Guest: n, Bytes: room[n], Basis: "virtual-allocated"}
		if g, ok := guests[n]; ok && n != "" && g.Fresh() {
			p.Basis = "free"
			can := g.Free
			if g.Guarded {
				p.Basis, can = "free above its reserve", g.Usable
			}
			if can < p.Bytes {
				p.Bytes = can
			}
			if p.Bytes < 0 {
				p.Bytes = 0
			}
		}
		if p.Bytes > 0 {
			total += p.Bytes
			parts = append(parts, p)
		}
	}
	return total, parts
}

// GrowthInfo is what travels to a backing host and into its headroom: bytes and the words for the page.
type GrowthInfo struct {
	Bytes int64  `json:"bytes"`
	Note  string `json:"note"` // "guest ci-2 may still grow 34.0 GiB"
}

// Note words the parts of a growth for the page and the apply log.
func Note(parts []Part, total int64) string {
	name := func(p Part) string {
		if p.Guest == "" {
			return "unmatched guest disk"
		}
		return p.Guest
	}
	switch len(parts) {
	case 0:
		return ""
	case 1:
		w := "guest " + name(parts[0])
		if parts[0].Guest == "" {
			w = name(parts[0])
		}
		return fmt.Sprintf("%s may still grow %s", w, units.Human(total))
	}
	var xs []string
	for _, p := range parts {
		xs = append(xs, fmt.Sprintf("%s %s", name(p), units.Human(p.Bytes)))
	}
	return fmt.Sprintf("guests may still grow %s (%s)", units.Human(total), strings.Join(xs, ", "))
}

// Growths computes, for one backing host, the growth per mount.
func Growths(backing string, links []Link, guests map[string]GuestState) map[string]GrowthInfo {
	byMount := map[string][]Link{}
	for _, l := range links {
		if l.Backing == backing && l.Mount != "" {
			byMount[l.Mount] = append(byMount[l.Mount], l)
		}
	}
	out := map[string]GrowthInfo{}
	for m, ls := range byMount {
		total, parts := GuestGrowth(ls, guests)
		if total > 0 {
			out[m] = GrowthInfo{Bytes: total, Note: Note(parts, total)}
		}
	}
	return out
}

// GuestStates reads each host's free space and age from its newest snapshot.
func GuestStates(hosts []HostIn, now time.Time) map[string]GuestState {
	out := map[string]GuestState{}
	for _, h := range hosts {
		if h.Snap == nil {
			continue
		}
		var free, usable int64
		for _, d := range h.Snap.Disks {
			free += d.Free
			if h.Cfg != nil {
				usable += GuestUsable(d.Free, GuestKeep(h.Cfg.MinFree(d.Mount, d.Size), d.Burst, d.Size), d.Burst)
			}
		}
		iv := 15 * time.Minute
		if h.Cfg != nil {
			iv = h.Cfg.Interval()
		}
		guarded := h.Cfg != nil && h.Snap.Agent != nil && h.Snap.Agent.Mode == config.ModeAuto
		out[h.Name] = GuestState{Free: free, Usable: usable, Guarded: guarded, Age: now.Sub(h.Snap.Time), Interval: iv, Known: true}
	}
	return out
}

// GuestKeep is the reserve the guest's own cleanup holds on one disk: the same rule as plan.NewHeadroom
// (max(min_free, 1.5 x burst), at most half the disk). plan imports topo, so it is repeated here;
// plan's TestGuestKeepMatchesHeadroom keeps the two equal.
func GuestKeep(minFree, burst, size int64) int64 {
	keep := minFree
	if b := burst * 3 / 2; b > keep {
		keep = b
	}
	if size > 0 && keep > size/2 {
		keep = size / 2
	}
	return keep
}

// GuestUsable is what a guest in auto mode can still write on one disk: the free space above its
// reserve plus one burst, never more than its free space.
func GuestUsable(free, keep, burst int64) int64 {
	u := free - keep
	if u < 0 {
		u = 0
	}
	u += burst
	if u > free {
		u = free
	}
	if u < 0 {
		u = 0
	}
	return u
}

// ---- shared I/O pressure ----

// HostPSI is the backing host's I/O pressure as the server last heard it.
type HostPSI struct {
	Host       string  `json:"host"`
	Full       float64 `json:"full_avg10"`
	AgeSeconds int64   `json:"age_seconds"`
}

// Sample is one pressure reading with the time it was taken.
type Sample struct {
	Full float64
	At   time.Time
}

// Newest returns the later of two samples (a zero At never wins over a real one).
func Newest(a, b Sample) Sample {
	if b.At.After(a.At) {
		return b
	}
	return a
}

// EffectivePSI is the pressure a guest's walk back-off reacts to: max(own, the backing host's) when the host's
// reading is at most HostPSIMaxAge old. elapsed is time since the reading was fetched (it ages while a scan runs).
func EffectivePSI(own float64, ownOK bool, host *HostPSI, elapsed time.Duration) (float64, bool) {
	if host != nil && time.Duration(host.AgeSeconds)*time.Second+elapsed <= HostPSIMaxAge {
		if !ownOK || host.Full > own {
			return host.Full, true
		}
	}
	return own, ownOK
}

// Peers is what the server tells a host along with its config (header X-Silo-Peers, JSON).
type Peers struct {
	Guests  map[string]GrowthInfo `json:"guest_growth,omitempty"` // by mount of this host
	HostPSI *HostPSI              `json:"host_psi,omitempty"`     // the host this one is a guest of
}

// ---- what the page shows ----

// HardwareLine is the "Hardware" line of one host.
type HardwareLine struct {
	Guest     bool   // is a guest of Backing
	Backing   string // host
	Disk      string // file
	Format    string
	Virtual   int64
	Allocated int64
	Via       string
	Backs     []Link // for a backing host: the guests it holds
}

// Text is the one line the page prints.
func (h HardwareLine) Text() string {
	var parts []string
	if h.Guest {
		s := fmt.Sprintf("guest of %s (disk file %s, virtual %s, allocated %s", h.Backing, h.Disk, units.Human(h.Virtual), units.Human(h.Allocated))
		if h.Via != "" {
			s += ", matched by " + h.Via
		}
		parts = append(parts, s+")")
	}
	if len(h.Backs) > 0 {
		var xs []string
		for _, l := range h.Backs {
			g := l.Guest
			if g == "" {
				g = "unmatched guest"
			}
			xs = append(xs, fmt.Sprintf("%s (%s on %s, virtual %s, allocated %s)", g, l.Disk, l.Mount, units.Human(l.Virtual), units.Human(l.Allocated)))
		}
		parts = append(parts, "backs "+strings.Join(xs, "; "))
	}
	if len(parts) == 0 {
		return "physical"
	}
	return strings.Join(parts, "; ")
}

// ServiceRow is one line of the "Shared services" table.
type ServiceRow struct {
	Name, Kind, Host, Where string
	Size                    int64
	HasSize                 bool
	PerDay                  float64
	HasRate                 bool
	UsedBy                  string
}

// View is what the pool page prints about topology.
type View struct {
	Hardware map[string]HardwareLine
	Services []ServiceRow
}

// Describe builds the page view. members resolves a group name to its hosts (nil: names are shown as given).
func Describe(hosts []HostIn, services []config.Service, members func(group string) []string) View {
	links := Join(hosts)
	v := View{Hardware: map[string]HardwareLine{}}
	for _, h := range hosts {
		v.Hardware[h.Name] = HardwareLine{}
	}
	for _, l := range links {
		b := v.Hardware[l.Backing]
		b.Backs = append(b.Backs, l)
		v.Hardware[l.Backing] = b
		if l.Guest != "" {
			if g, ok := v.Hardware[l.Guest]; ok {
				v.Hardware[l.Guest] = HardwareLine{Guest: true, Backing: l.Backing, Disk: l.Disk, Format: l.Format, Virtual: l.Virtual, Allocated: l.Allocated, Via: l.Via, Backs: g.Backs}
			}
		}
	}
	snaps := map[string]HostIn{}
	for _, h := range hosts {
		snaps[h.Name] = h
	}
	for _, s := range services {
		r := ServiceRow{Name: s.Name, Kind: s.Kind, Host: s.Host, Where: s.Path}
		if r.Where == "" {
			r.Where = "container " + s.Container
		}
		var used []string
		for _, w := range s.Serves {
			if members != nil {
				if ms := members(w); len(ms) > 0 {
					used = append(used, fmt.Sprintf("%s (%s)", w, strings.Join(ms, ", ")))
					continue
				}
			}
			used = append(used, w)
		}
		r.UsedBy = strings.Join(used, ", ")
		if h, ok := snaps[s.Host]; ok && h.Snap != nil {
			cur, ok := serviceSize(h.Snap, s)
			r.Size, r.HasSize = cur, ok
			if ok && h.Week != nil {
				if old, ok2 := serviceSize(h.Week, s); ok2 {
					if days := h.Snap.Time.Sub(h.Week.Time).Hours() / 24; days >= 1 {
						r.PerDay, r.HasRate = float64(cur-old)/days, true
					}
				}
			}
		}
		v.Services = append(v.Services, r)
	}
	return v
}

func serviceSize(snap *scan.Snapshot, s config.Service) (int64, bool) {
	for _, it := range snap.Items {
		if it.Unmeasured {
			continue
		}
		if (it.Service == s.Name && it.Service != "") || (s.Container != "" && (it.Name == s.Container || it.Ref == s.Container)) {
			return it.Size, true
		}
	}
	return 0, false
}
