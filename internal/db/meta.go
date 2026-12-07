package db

import (
	"encoding/json"
	"strings"
	"time"
)

// Meta is what silo db remembers about a database. It is stored in the database's own comment (COMMENT ON
// DATABASE), so the engine is the only state: a restarted daemon reads it back and a lost tmpfs loses
// databases and their metadata together.
type Meta struct {
	Kind      string    `json:"kind"` // template | lease | build
	Key       string    `json:"key,omitempty"`
	Project   string    `json:"project,omitempty"`
	Holder    string    `json:"holder,omitempty"` // CI job id of a lease
	Created   time.Time `json:"created"`
	Expires   time.Time `json:"expires,omitempty"` // lease
	BuildMS   int64     `json:"build_ms,omitempty"`
	LastLease time.Time `json:"last_lease,omitempty"` // template
	Leases    int       `json:"leases,omitempty"`     // template
}

const commentPrefix = "silo-db "

func (m Meta) comment() string {
	b, _ := json.Marshal(m)
	return commentPrefix + string(b)
}

func parseMeta(comment string) *Meta {
	rest, ok := strings.CutPrefix(comment, commentPrefix)
	if !ok {
		return nil
	}
	var m Meta
	if json.Unmarshal([]byte(rest), &m) != nil || m.Kind == "" {
		return nil
	}
	return &m
}

// Row is one database of the engine as the manager sees it.
type Row struct {
	Name       string
	Size       int64
	IsTemplate bool
	Meta       *Meta
}
