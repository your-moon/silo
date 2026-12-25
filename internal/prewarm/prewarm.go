// Package prewarm decides when the apply cycle may pull a missing CI base image, and how the Docker API is
// asked to. The decision is a pure function; the pull itself goes through the Docker Engine API.
package prewarm

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"

	"github.com/your-moon/silo/internal/config"
	"github.com/your-moon/silo/internal/plan"
	"github.com/your-moon/silo/internal/scan"
	"github.com/your-moon/silo/internal/units"
)

// Input is what the gate looks at.
type Input struct {
	Cfg       *config.Config
	Disks     []scan.Disk // free space as of now
	Headrooms map[string]plan.Headroom
	// ServiceOnly are the mounts that hold only shared services (plan.ServiceOnlyMounts): no image goes there and
	// nothing here can free them, so they do not hold up a pull.
	ServiceOnly []string
	Pressure    func() (float64, bool) // "full avg10" of the disk's I/O pressure
	Present     func(ref string) (bool, error)
	Observe     bool // mode observe: the answer is "would pull"
}

// Decision is Next's answer: Image is "" when nothing is pulled this cycle, and Why says why.
type Decision struct {
	Image string
	Why   string
}

// Next picks the first configured image that is not on the host, provided the host is idle: every disk
// but the service-only ones above its headroom plus Hysteresis, and the I/O pressure under max_io_pressure. At
// most one image per call.
func Next(in Input) Decision {
	imgs := in.Cfg.Prewarm.Images
	if len(imgs) == 0 {
		return Decision{Why: "prewarm: no images configured"}
	}
	for _, d := range in.Disks {
		if slices.Contains(in.ServiceOnly, d.Mount) {
			continue
		}
		h := in.Headrooms[d.Mount]
		keep := h.Keep
		if need := keep + h.Hysteresis; d.Free < need { // plan's own margin: max(5 GiB, headroom/4)
			return Decision{Why: fmt.Sprintf("prewarm: %s has %s free, a pull waits for %s (headroom %s + margin)", d.Mount, units.Human(d.Free), units.Human(need), units.Human(keep))}
		}
	}
	if in.Pressure != nil {
		if p, ok := in.Pressure(); ok && p >= in.Cfg.IOPressureLimit() {
			return Decision{Why: fmt.Sprintf("prewarm: io pressure %.0f%% is at or above %.0f%%", p, in.Cfg.IOPressureLimit())}
		}
	}
	for _, img := range imgs {
		have, err := in.Present(img)
		if err != nil {
			return Decision{Why: fmt.Sprintf("prewarm: cannot ask Docker about %s: %v", img, err)}
		}
		if !have {
			return Decision{Image: img}
		}
	}
	return Decision{Why: "prewarm: every configured image is present"}
}

// query builds the /images/create query: fromImage and tag, or a digest kept inside fromImage.
func query(ref string) string {
	if strings.Contains(ref, "@") {
		return "fromImage=" + url.QueryEscape(ref)
	}
	name, tag := ref, "latest"
	if i := strings.LastIndexByte(ref, ':'); i > strings.LastIndexByte(ref, '/') {
		name, tag = ref[:i], ref[i+1:]
	}
	return "fromImage=" + url.QueryEscape(name) + "&tag=" + url.QueryEscape(tag)
}

// Docker is the part of the Engine API prewarm uses.
type Docker struct{ API *scan.APIClient }

// Present reports whether the image is already on the host.
func (d Docker) Present(ctx context.Context, ref string) (bool, error) {
	_, err := d.API.Get(ctx, "/images/"+url.PathEscape(ref)+"/json")
	if err == nil {
		return true, nil
	}
	if strings.Contains(err.Error(), "404") {
		return false, nil
	}
	return false, err
}

// Pull fetches the image through the daemon (and so through its registry mirror, if one is set). The
// daemon answers 200 and reports a failed pull as an "error" message inside the progress stream.
func (d Docker) Pull(ctx context.Context, ref string) error {
	b, err := d.API.Do(ctx, http.MethodPost, "/images/create?"+query(ref))
	if err != nil {
		return err
	}
	return StreamError(b)
}

// StreamError returns the first error message of a pull's JSON progress stream, nil when there is none.
func StreamError(b []byte) error {
	dec := json.NewDecoder(strings.NewReader(string(b)))
	for dec.More() {
		var m struct {
			Error string `json:"error"`
		}
		if dec.Decode(&m) != nil {
			return nil // an unreadable tail is not a failed pull: Present is checked next cycle
		}
		if m.Error != "" {
			return fmt.Errorf("%s", m.Error)
		}
	}
	return nil
}
