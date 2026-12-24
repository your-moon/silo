// Package jobs reads finished CI jobs from the gitlab-runner journal. The runner logs one line per finished
// job with its duration, project and runner token, so no GitLab API token is needed. Pure parsing and storage;
// no import of scan (the snapshot imports this package).
package jobs

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// Job is one finished job as the runner logged it.
type Job struct {
	ID         int64     `json:"id"`
	Time       time.Time `json:"time"` // when the runner logged it (journal time): the job's finish
	ProjectID  int64     `json:"project_id,omitempty"`
	Project    string    `json:"project,omitempty"` // project_full_path
	Status     string    `json:"status"`            // job-status: success | failed | ...
	DurationS  float64   `json:"duration_s"`
	Runner     string    `json:"runner,omitempty"` // runner token prefix (runner=...)
	RunnerName string    `json:"runner_name,omitempty"`
	PipelineID int64     `json:"pipeline_id,omitempty"`

	QueueKnown    bool    `json:"queue_known,omitempty"` // the runner logged how long the job waited (0 s is an answer too)
	QueueS        float64 `json:"queue_s,omitempty"`     // seconds between GitLab queueing the job and the runner taking it
	QueueSize     int64   `json:"queue_size,omitempty"`  // jobs waiting for this runner when it took this one
	Slots         int     `json:"slots,omitempty"`       // jobs the gitlab-runner on that host runs at once (its "concurrent")
	FailureReason string  `json:"failure_reason,omitempty"`
}

// Start is when the runner began the job.
func (j Job) Start() time.Time { return j.Time.Add(-time.Duration(j.DurationS * float64(time.Second))) }

// Queued is when GitLab put the job in the queue, or its start when the wait is not known.
func (j Job) Queued() time.Time {
	return j.Start().Add(-time.Duration(j.QueueS * float64(time.Second)))
}

// Taken is a job the runner took from GitLab's queue: the runner logs the wait then, and the result only when the
// job ends, which may be a later read of the journal.
type Taken struct {
	ID        int64     `json:"id"`
	Time      time.Time `json:"time"`
	QueueS    float64   `json:"queue_s"`
	QueueSize int64     `json:"queue_size,omitempty"`

	// What a job still running is known by.
	ProjectID  int64  `json:"project_id,omitempty"`
	Project    string `json:"project,omitempty"`
	PipelineID int64  `json:"pipeline_id,omitempty"`
	Runner     string `json:"runner,omitempty"`
	RunnerName string `json:"runner_name,omitempty"`
	Slots      int    `json:"slots,omitempty"`
}

// maxQueueS drops a wait that cannot be right. GitLab itself drops a job nobody took after a day.
const maxQueueS = 7 * 24 * 3600

// ParseTaken parses the runner's "Added job to processing list" line.
func ParseTaken(msg string) (Taken, bool) {
	msg = strings.TrimSpace(StripANSI(msg))
	if !strings.HasPrefix(msg, "Added job to processing list") {
		return Taken{}, false
	}
	kv := fields(msg)
	id, err := strconv.ParseInt(kv["job"], 10, 64)
	if err != nil || id <= 0 {
		return Taken{}, false
	}
	q, err := strconv.ParseFloat(kv["time_in_queue_seconds"], 64)
	if err != nil || !(q >= 0 && q <= maxQueueS) {
		return Taken{}, false
	}
	t := Taken{ID: id, QueueS: q, Project: kv["project_full_path"], Runner: kv["runner"], RunnerName: kv["runner_name"]}
	t.QueueSize, _ = strconv.ParseInt(kv["queue_size"], 10, 64)
	t.ProjectID, _ = strconv.ParseInt(kv["project"], 10, 64)
	t.PipelineID, _ = strconv.ParseInt(kv["pipeline_id"], 10, 64)
	if n, err := strconv.Atoi(kv["max_builds"]); err == nil && n > 0 && n < 10000 {
		t.Slots = n
	}
	return t, true
}

// left reads the lines after which a job no longer runs although it logged no result: the runner dropped it, or the
// runner itself started again (all is true) and nothing it ran before is left.
func left(msg string) (id int64, all bool) {
	msg = strings.TrimSpace(StripANSI(msg))
	if strings.HasPrefix(msg, "Starting multi-runner") {
		return 0, true
	}
	if strings.HasPrefix(msg, "Removed job from processing list") {
		id, _ = strconv.ParseInt(fields(msg)["job"], 10, 64)
	}
	return id, false
}

func (j *Job) take(t Taken) {
	j.QueueKnown, j.QueueS, j.QueueSize, j.Slots = true, t.QueueS, max(0, t.QueueSize), t.Slots
}

// OK is true for a job that passed.
func (j Job) OK() bool { return j.Status == "success" }

// Canceled is true for a job somebody, or a newer pipeline, stopped. The runner logs it as failed.
func (j Job) Canceled() bool { return j.Status == "canceled" || j.FailureReason == "job_canceled" }

// Failed is true for a job that ended badly by itself.
func (j Job) Failed() bool { return !j.OK() && !j.Canceled() }

var reANSI = regexp.MustCompile("\x1b\\[[0-9;?]*[A-Za-z]")

// StripANSI removes colour codes: the runner's logger colours keys, so `duration_s=7.57` reaches the journal as
// `duration_s<ESC>[0m=7.57`.
func StripANSI(s string) string { return reANSI.ReplaceAllString(s, "") }

// ParseLine parses one journal MESSAGE. ok is false for anything that is not a finished-job line.
func ParseLine(msg string) (Job, bool) {
	msg = strings.TrimSpace(StripANSI(msg))
	// The runner logs a failed job as a warning, or as an error when the runner itself failed, and says so in front.
	for _, level := range []string{"WARNING: ", "ERROR: "} {
		msg = strings.TrimPrefix(msg, level)
	}
	var finished string
	switch {
	case strings.HasPrefix(msg, "Job succeeded"):
		finished = "success"
	case strings.HasPrefix(msg, "Job failed"):
		finished = "failed"
	default:
		return Job{}, false
	}
	kv := fields(msg)
	id, err := strconv.ParseInt(kv["job"], 10, 64)
	if err != nil || id <= 0 {
		return Job{}, false
	}
	dur, err := strconv.ParseFloat(kv["duration_s"], 64)
	if err != nil || dur < 0 {
		return Job{}, false
	}
	j := Job{ID: id, DurationS: dur, Status: kv["job-status"], Project: kv["project_full_path"], Runner: kv["runner"], RunnerName: kv["runner_name"]}
	if j.Status == "" {
		j.Status = finished
	}
	if !j.OK() {
		j.FailureReason = kv["failure_reason"]
	}
	j.ProjectID, _ = strconv.ParseInt(kv["project"], 10, 64)
	j.PipelineID, _ = strconv.ParseInt(kv["pipeline_id"], 10, 64)
	return j, true
}

// fields reads key=value pairs (values may be double quoted) from the part of the line after the message.
func fields(s string) map[string]string {
	out := map[string]string{}
	for i := 0; i < len(s); {
		for i < len(s) && s[i] == ' ' {
			i++
		}
		j := i
		for j < len(s) && s[j] != '=' && s[j] != ' ' {
			j++
		}
		if j >= len(s) || s[j] != '=' {
			i = j
			continue
		}
		key := s[i:j]
		j++
		var val string
		if j < len(s) && s[j] == '"' {
			end := j + 1
			for end < len(s) && s[end] != '"' {
				if s[end] == '\\' {
					end++
				}
				end++
			}
			if end > len(s) {
				end = len(s)
			}
			val, _ = strconv.Unquote(s[j:min(end+1, len(s))])
			if val == "" {
				val = strings.Trim(s[j:min(end+1, len(s))], `"`)
			}
			j = min(end+1, len(s))
		} else {
			end := j
			for end < len(s) && s[end] != ' ' {
				end++
			}
			val, j = s[j:end], end
		}
		out[key] = val
		i = j
	}
	return out
}

// entry is the part of `journalctl -o json` this package reads. MESSAGE is a string, or an array of byte
// values when it holds control characters (the colour codes make it one).
type entry struct {
	Message  json.RawMessage `json:"MESSAGE"`
	Realtime string          `json:"__REALTIME_TIMESTAMP"`
	Cursor   string          `json:"__CURSOR"`
}

func (e entry) text() string {
	var s string
	if json.Unmarshal(e.Message, &s) == nil {
		return s
	}
	var bs []int
	if json.Unmarshal(e.Message, &bs) == nil {
		b := make([]byte, len(bs))
		for i, v := range bs {
			b[i] = byte(v)
		}
		return string(b)
	}
	return ""
}

// ParseJournal reads journalctl JSON lines (one object per line). It returns the finished jobs and the cursor
// of the last entry read, job line or not, so the next read starts after it. open holds the jobs taken in earlier
// reads and not finished yet, by id: the finished ones leave it, the newly taken ones enter it.
func ParseJournal(r io.Reader, open map[int64]Taken) (found []Job, cursor string, err error) {
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 0, 1<<20), 8<<20)
	for sc.Scan() {
		line := bytes.TrimSpace(sc.Bytes())
		if len(line) == 0 || line[0] != '{' {
			continue
		}
		var e entry
		if json.Unmarshal(line, &e) != nil {
			continue
		}
		if e.Cursor != "" {
			cursor = e.Cursor
		}
		msg := e.text()
		j, ok := ParseLine(msg)
		tk, isTaken := Taken{}, false
		if !ok {
			if tk, isTaken = ParseTaken(msg); !isTaken {
				if id, all := left(msg); all {
					clear(open)
				} else {
					delete(open, id)
				}
				continue
			}
		}
		us, perr := strconv.ParseInt(e.Realtime, 10, 64)
		if perr != nil {
			continue
		}
		at := time.UnixMicro(us).UTC()
		if isTaken {
			tk.Time = at
			open[tk.ID] = tk
			continue
		}
		j.Time = at
		if t, ok := open[j.ID]; ok {
			j.take(t)
			delete(open, j.ID)
		}
		found = append(found, j)
	}
	return found, cursor, sc.Err()
}

// ErrUnreadable means the journal exists but this user may not read the gitlab-runner unit's entries.
var ErrUnreadable = errors.New("journal not readable by this user (needs group systemd-journal)")

// CheckStderr turns journalctl's permission hints into ErrUnreadable. journalctl exits 0 and prints only a
// hint when it may see nothing but the caller's own entries.
func CheckStderr(stderr string) error {
	l := strings.ToLower(stderr)
	if strings.Contains(l, "insufficient permissions") || strings.Contains(l, "not seeing messages from other users") {
		return ErrUnreadable
	}
	return nil
}

// Args are the journalctl arguments for one read: after the saved cursor, or the last `first` when there is none.
func Args(cursor string, first time.Duration) []string {
	a := []string{"-u", "gitlab-runner", "-o", "json", "--no-pager", "--output-fields=MESSAGE"}
	if cursor != "" {
		return append(a, "--after-cursor="+cursor)
	}
	return append(a, fmt.Sprintf("--since=@%d", time.Now().Add(-first).Unix()))
}
