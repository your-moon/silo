package report

import (
	"fmt"
	"strings"
	"time"

	"github.com/your-moon/silo/internal/plan"
	"github.com/your-moon/silo/internal/scan"
	"github.com/your-moon/silo/internal/units"
)

// lastCheckShort is the fleet table form: "last check 14:05 ok".
func lastCheckShort(lc *scan.LastCheck) string {
	return "last check " + lc.Time.Local().Format("15:04") + " " + lc.Result
}

// CheckText is the host page line for the host's most recent apply run, including the runs that found
// nothing to do: "last check 14:05 (3m ago): all disks above reserve". ago is how long before the page was
// built the check happened.
func CheckText(lc *scan.LastCheck, ago time.Duration) string {
	head := fmt.Sprintf("last check %s (%s ago): ", lc.Time.Local().Format("15:04"), plan.Age(ago))
	switch lc.Result {
	case scan.CheckOK:
		return head + "all disks above reserve" + checkDisks(lc)
	case scan.CheckEvicted:
		return head + "a disk was below its reserve and cleanup ran" + checkDisks(lc) + detail(lc)
	case scan.CheckBelow:
		return head + "a disk is below its reserve and nothing could be evicted" + checkDisks(lc) + detail(lc)
	case scan.CheckObserve:
		return head + "observe mode, nothing deleted" + checkDisks(lc) + detail(lc)
	case scan.CheckPaused:
		return head + "paused by config, nothing done"
	case scan.CheckError:
		return head + "FAILED" + detail(lc)
	}
	return head + lc.Result + detail(lc)
}

// CheckBad is true for a check the page should show in the warning colour.
func CheckBad(lc *scan.LastCheck) bool {
	return lc.Result == scan.CheckError || lc.Result == scan.CheckBelow
}

func detail(lc *scan.LastCheck) string {
	if lc.Detail == "" {
		return ""
	}
	return ": " + lc.Detail
}

func checkDisks(lc *scan.LastCheck) string {
	if len(lc.Disks) == 0 {
		return ""
	}
	var parts []string
	for _, d := range lc.Disks {
		parts = append(parts, fmt.Sprintf("%s %s free, keeps %s", d.Mount, units.Human(d.Free), units.Human(d.Keep)))
	}
	return " (" + strings.Join(parts, "; ") + ")"
}
