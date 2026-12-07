package db

import "time"

// The wire between `silo db lease|release` (in a CI job) and `silo db serve` (the daemon of the host) is
// JSON over HTTP on a unix socket. Access to the socket is the access to the engine.

// EngineWire is how a client reaches the engine; it travels with every answer.
type EngineWire struct {
	Image    string   `json:"image"`
	ImageID  string   `json:"image_id"`
	Port     int      `json:"port"`
	Password string   `json:"password"`
	Bind     []string `json:"bind"`
}

// LeaseWire is the body of POST /v1/lease. Key is the client's key (migrations and migrate command); the
// daemon binds it to its engine image (FullKey), so a lease is one request.
type LeaseWire struct {
	Key        string  `json:"key"`
	Project    string  `json:"project"`
	Holder     string  `json:"holder"`
	TTLSeconds float64 `json:"ttl_s"`
	N          int     `json:"n"`
}

// FinishWire is the body of POST /v1/build/{id}/finish.
type FinishWire struct {
	OK      bool  `json:"ok"`
	BuildMS int64 `json:"build_ms"`
}

// ReleaseWire is the body of POST /v1/release.
type ReleaseWire struct {
	Names  []string `json:"names"`
	Holder string   `json:"holder"`
}

// ResultWire is the answer of lease and finish.
type ResultWire struct {
	LeaseResult
	Engine EngineWire `json:"engine"`
}

// ErrorWire is the body of every non-2xx answer.
type ErrorWire struct {
	Error string `json:"error"`
	Code  string `json:"code,omitempty"` // lease_limit | unknown_build
}

func (r LeaseWire) request() LeaseRequest {
	return LeaseRequest{Key: r.Key, Project: r.Project, Holder: r.Holder, N: r.N, TTL: time.Duration(r.TTLSeconds * float64(time.Second))}
}
