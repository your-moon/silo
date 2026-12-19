package db

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/your-moon/silo/internal/config"
	"github.com/your-moon/silo/internal/scan"
)

// ContainerName is the engine container of a host.
const ContainerName = "silo-db-postgres"

// DockerEngine is a Postgres container on a tmpfs data directory, driven through the Docker Engine API
// (the same socket the scan uses) and a small pure-Go Postgres client; no psql and no new dependency.
//
// The container publishes its port on 127.0.0.1 (jobs of the shell runner) and on the docker bridge
// gateway (jobs in docker-executor containers), and nowhere else: never the LAN. Postgres runs with
// fsync, synchronous_commit and full_page_writes off: the data is a cache that is rebuilt on loss, so
// durability is a cost with no benefit.
type DockerEngine struct {
	API      *scan.APIClient // short timeout: inspect, create, start
	PullAPI  *scan.APIClient // long timeout: image pull
	Set      config.PGSettings
	PassFile string // where the superuser password is kept (0600), made on first use
	Name     string // container name; default ContainerName
	// NoBridge publishes on loopback only (Docker Desktop has no bridge gateway to bind).
	NoBridge bool

	mu   sync.Mutex
	info EngineInfo
	addr string
	okAt time.Time // when Ensure last saw the engine answer
	idle []idleConn
}

// ensureFresh is how long a successful Ensure is trusted: a lease asks for the engine on every call, and
// inspecting the container and logging in takes longer than the lease itself. A dead engine is noticed by
// the next statement (conn resets this and ensures again), not by this clock.
const ensureFresh = 30 * time.Second

// NewDockerEngine builds the engine over the Docker socket.
func NewDockerEngine(sock string, set config.PGSettings, passFile string) *DockerEngine {
	return &DockerEngine{API: scan.NewAPIClient(sock, 30*time.Second), PullAPI: scan.NewAPIClient(sock, 15*time.Minute), Set: set, PassFile: passFile}
}

func (e *DockerEngine) name() string {
	if e.Name != "" {
		return e.Name
	}
	return ContainerName
}

func (e *DockerEngine) password() (string, error) {
	if b, err := os.ReadFile(e.PassFile); err == nil && len(strings.TrimSpace(string(b))) >= 16 {
		return strings.TrimSpace(string(b)), nil
	}
	b := make([]byte, 24)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	pw := hex.EncodeToString(b)
	if err := os.MkdirAll(filepath.Dir(e.PassFile), 0o755); err != nil {
		return "", err
	}
	if err := os.WriteFile(e.PassFile, []byte(pw+"\n"), 0o600); err != nil {
		return "", err
	}
	return pw, nil
}

type inspected struct {
	ID     string `json:"Id"`
	Config struct {
		Image  string
		Env    []string
		Labels map[string]string
	}
	State struct{ Running bool }
}

func (e *DockerEngine) inspect(ctx context.Context) (*inspected, error) {
	b, err := e.API.Get(ctx, "/containers/"+e.name()+"/json")
	if err != nil {
		if strings.Contains(err.Error(), "404") {
			return nil, nil
		}
		return nil, err
	}
	var in inspected
	if err := json.Unmarshal(b, &in); err != nil {
		return nil, err
	}
	return &in, nil
}

func (e *DockerEngine) bridgeGateway(ctx context.Context) string {
	if e.NoBridge {
		return ""
	}
	b, err := e.API.Get(ctx, "/networks/bridge")
	if err != nil {
		return ""
	}
	var n struct {
		IPAM struct{ Config []struct{ Gateway string } }
	}
	if json.Unmarshal(b, &n) != nil {
		return ""
	}
	for _, c := range n.IPAM.Config {
		if ip := net.ParseIP(c.Gateway); ip != nil && ip.To4() != nil {
			return c.Gateway
		}
	}
	return ""
}

// spec is what the running container must match; a different spec (image, size, port, bridge, password) means
// the container is replaced. Its data is disposable.
func (e *DockerEngine) spec(pw, bridge string) string {
	h := sha256.Sum256([]byte(fmt.Sprintf("v1|%s|%d|%d|%s|%s", e.Set.Image, e.Set.TmpfsBytes, e.Set.Port, bridge, pw)))
	return hex.EncodeToString(h[:8])
}

func (e *DockerEngine) imageID(ctx context.Context) (string, error) {
	b, err := e.API.Get(ctx, "/images/"+url.PathEscape(e.Set.Image)+"/json")
	if err != nil {
		return "", err
	}
	var img struct{ ID string }
	if err := json.Unmarshal(b, &img); err != nil || img.ID == "" {
		return "", errors.New("no image id in the answer")
	}
	return img.ID, nil
}

func (e *DockerEngine) pull(ctx context.Context) error {
	ref := e.Set.Image
	name, tag := ref, "latest"
	if i := strings.LastIndexByte(ref, ':'); i > strings.LastIndexByte(ref, '/') {
		name, tag = ref[:i], ref[i+1:]
	}
	_, err := e.PullAPI.Do(ctx, "POST", "/images/create?fromImage="+url.QueryEscape(name)+"&tag="+url.QueryEscape(tag))
	return err
}

// Ensure starts the engine when it is not running (creating the container, pulling the image when it is not
// local) and waits until Postgres answers.
func (e *DockerEngine) Ensure(ctx context.Context) (EngineInfo, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.addr != "" && time.Since(e.okAt) < ensureFresh {
		return e.info, nil
	}
	pw, err := e.password()
	if err != nil {
		return EngineInfo{}, err
	}
	bridge := e.bridgeGateway(ctx)
	want := e.spec(pw, bridge)
	cur, err := e.inspect(ctx)
	if err != nil {
		return EngineInfo{}, fmt.Errorf("docker: %w", err)
	}
	if cur != nil && cur.Config.Labels["silo.db.spec"] != want {
		if _, err := e.API.Do(ctx, "DELETE", "/containers/"+e.name()+"?force=true&v=true"); err != nil {
			return EngineInfo{}, err
		}
		cur = nil
	}
	if cur == nil {
		if err := e.create(ctx, pw, bridge, want); err != nil {
			return EngineInfo{}, err
		}
	} else if !cur.State.Running {
		if _, err := e.API.Do(ctx, "POST", "/containers/"+e.name()+"/start"); err != nil {
			return EngineInfo{}, err
		}
	}
	id, err := e.imageID(ctx)
	if err != nil {
		return EngineInfo{}, err
	}
	bind := []string{"127.0.0.1"}
	if bridge != "" {
		bind = append(bind, bridge)
	}
	e.addr = net.JoinHostPort("127.0.0.1", strconv.Itoa(e.Set.Port))
	e.info = EngineInfo{Image: e.Set.Image, ImageID: id, Port: e.Set.Port, Password: pw, Bind: bind}
	if err := e.waitReady(ctx, pw); err != nil {
		return EngineInfo{}, err
	}
	e.okAt = time.Now()
	return e.info, nil
}

func (e *DockerEngine) create(ctx context.Context, pw, bridge, spec string) error {
	if _, err := e.imageID(ctx); err != nil {
		if err := e.pull(ctx); err != nil {
			return fmt.Errorf("pulling %s: %w", e.Set.Image, err)
		}
	}
	port := strconv.Itoa(e.Set.Port)
	binds := []map[string]string{{"HostIp": "127.0.0.1", "HostPort": port}}
	if bridge != "" {
		binds = append(binds, map[string]string{"HostIp": bridge, "HostPort": port})
	}
	body := map[string]any{
		"Image":  e.Set.Image,
		"Env":    []string{"POSTGRES_PASSWORD=" + pw, "POSTGRES_HOST_AUTH_METHOD=scram-sha-256", "POSTGRES_INITDB_ARGS=--auth-host=scram-sha-256"},
		"Labels": map[string]string{"silo.db": "postgres", "silo.db.spec": spec},
		"Cmd": []string{"postgres", "-c", "fsync=off", "-c", "synchronous_commit=off", "-c", "full_page_writes=off",
			"-c", "max_connections=200", "-c", "listen_addresses=*", "-c", "shared_buffers=128MB", "-c", "autovacuum=off"},
		"ExposedPorts": map[string]any{"5432/tcp": struct{}{}},
		"HostConfig": map[string]any{
			"PortBindings":  map[string]any{"5432/tcp": binds},
			"Tmpfs":         map[string]string{"/var/lib/postgresql": fmt.Sprintf("rw,size=%d", e.Set.TmpfsBytes)},
			"ShmSize":       int64(512 << 20),
			"RestartPolicy": map[string]string{"Name": "unless-stopped"},
		},
	}
	if _, err := e.API.DoJSON(ctx, "POST", "/containers/create?name="+e.name(), body); err != nil {
		return err
	}
	if _, err := e.API.Do(ctx, "POST", "/containers/"+e.name()+"/start"); err != nil {
		e.API.Do(ctx, "DELETE", "/containers/"+e.name()+"?force=true&v=true")
		return err
	}
	return nil
}

func (e *DockerEngine) waitReady(ctx context.Context, pw string) error {
	deadline := time.Now().Add(90 * time.Second)
	var last error
	for time.Now().Before(deadline) {
		cctx, cancel := context.WithTimeout(ctx, 5*time.Second)
		c, err := pgConnect(cctx, e.addr, "postgres", pw, "postgres")
		cancel()
		if err == nil {
			c.Close()
			return nil
		}
		last = err
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(300 * time.Millisecond):
		}
	}
	return fmt.Errorf("postgres did not answer on %s within 90s: %w", e.addr, last)
}

// conn opens a session; when the engine is not there it starts it once and tries again.
func (e *DockerEngine) conn(ctx context.Context) (*pgConn, error) {
	e.mu.Lock()
	addr, pw := e.addr, e.info.Password
	e.mu.Unlock()
	if addr != "" {
		c, err := pgConnect(ctx, addr, "postgres", pw, "postgres")
		if err == nil {
			return c, nil
		}
		var pe *pgError
		if errors.As(err, &pe) {
			return nil, err
		}
	}
	e.mu.Lock()
	e.okAt = time.Time{} // it did not answer: look at the container again
	e.mu.Unlock()
	if _, err := e.Ensure(ctx); err != nil {
		return nil, err
	}
	return pgConnect(ctx, e.addr, "postgres", e.info.Password, "postgres")
}

// Sessions are kept for a while: logging in (SCRAM) costs about as much as a lease, so a lease would
// otherwise spend most of its time on handshakes.
const (
	maxIdleConns = 4
	idleConnTTL  = 30 * time.Second
)

type idleConn struct {
	c  *pgConn
	at time.Time
}

func (e *DockerEngine) take() *pgConn {
	e.mu.Lock()
	defer e.mu.Unlock()
	for len(e.idle) > 0 {
		ic := e.idle[len(e.idle)-1]
		e.idle = e.idle[:len(e.idle)-1]
		if time.Since(ic.at) < idleConnTTL {
			return ic.c
		}
		ic.c.Close()
	}
	return nil
}

func (e *DockerEngine) put(c *pgConn) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if len(e.idle) < maxIdleConns {
		e.idle = append(e.idle, idleConn{c, time.Now()})
		return
	}
	c.Close()
}

func (e *DockerEngine) run(ctx context.Context, fn func(*pgConn) error) error {
	c := e.take()
	if c == nil {
		var err error
		if c, err = e.conn(ctx); err != nil {
			return err
		}
	}
	if dl, ok := ctx.Deadline(); ok {
		c.c.SetDeadline(dl)
	} else {
		c.c.SetDeadline(time.Now().Add(2 * time.Minute))
	}
	err := fn(c)
	var pe *pgError
	if err == nil || errors.As(err, &pe) { // a SQL error leaves the session usable; a broken socket does not
		e.put(c)
	} else {
		c.Close()
	}
	return err
}

func needOurs(name string) error {
	if !Ours(name) {
		return fmt.Errorf("%q is not a silo db database name", name)
	}
	return nil
}

func (e *DockerEngine) Rows(ctx context.Context) ([]Row, error) { return e.rows(ctx, true) }

// Names is Rows without pg_database_size, which walks every file of every database.
func (e *DockerEngine) Names(ctx context.Context) ([]Row, error) { return e.rows(ctx, false) }

func (e *DockerEngine) rows(ctx context.Context, sizes bool) ([]Row, error) {
	size := "0"
	if sizes {
		size = "pg_database_size(d.datname)"
	}
	var out []Row
	err := e.run(ctx, func(c *pgConn) error {
		rows, err := c.Query(`SELECT d.datname, ` + size + `, d.datistemplate, coalesce(shobj_description(d.oid, 'pg_database'), '')
			FROM pg_database d WHERE d.datname ~ '^(tpl|lease|spare|bld)_' ORDER BY d.datname`)
		if err != nil {
			return err
		}
		for _, r := range rows {
			out = append(out, Row{Name: r[0], Size: atoi64(r[1]), IsTemplate: r[2] == "t", Meta: parseMeta(r[3])})
		}
		return nil
	})
	return out, err
}

// Rename is ALTER DATABASE ... RENAME and COMMENT in one statement string, one round trip.
func (e *DockerEngine) Rename(ctx context.Context, from, to, comment string) error {
	if err := needOurs(from); err != nil {
		return err
	}
	if err := needOurs(to); err != nil {
		return err
	}
	return e.run(ctx, func(c *pgConn) error {
		return c.Exec(`ALTER DATABASE "` + from + `" RENAME TO "` + to + `"; COMMENT ON DATABASE "` + to + `" IS ` + quoteLit(comment))
	})
}

func (e *DockerEngine) Exists(ctx context.Context, name string) (bool, error) {
	if err := needOurs(name); err != nil {
		return false, err
	}
	var ok bool
	err := e.run(ctx, func(c *pgConn) error {
		rows, err := c.Query(`SELECT 1 FROM pg_database WHERE datname = ` + quoteLit(name) + ` AND datistemplate`)
		ok = len(rows) > 0
		return err
	})
	return ok, err
}

func (e *DockerEngine) comment(c *pgConn, name, comment string) error {
	return c.Exec(`COMMENT ON DATABASE "` + name + `" IS ` + quoteLit(comment))
}

func (e *DockerEngine) CreateEmpty(ctx context.Context, name, comment string) error {
	if err := needOurs(name); err != nil {
		return err
	}
	return e.run(ctx, func(c *pgConn) error {
		if err := c.Exec(`CREATE DATABASE "` + name + `"`); err != nil {
			return err
		}
		if err := e.comment(c, name, comment); err != nil {
			c.Exec(`DROP DATABASE IF EXISTS "` + name + `" WITH (FORCE)`)
			return err
		}
		return nil
	})
}

func (e *DockerEngine) CreateFromTemplate(ctx context.Context, name, template, comment string) error {
	if err := needOurs(name); err != nil {
		return err
	}
	if err := needOurs(template); err != nil {
		return err
	}
	return e.run(ctx, func(c *pgConn) error {
		if err := c.Exec(`CREATE DATABASE "` + name + `" TEMPLATE "` + template + `" STRATEGY FILE_COPY`); err != nil {
			return err
		}
		if err := e.comment(c, name, comment); err != nil {
			c.Exec(`DROP DATABASE IF EXISTS "` + name + `" WITH (FORCE)`)
			return err
		}
		return nil
	})
}

func (e *DockerEngine) Publish(ctx context.Context, from, to, comment string) error {
	if err := needOurs(from); err != nil {
		return err
	}
	if err := needOurs(to); err != nil {
		return err
	}
	return e.run(ctx, func(c *pgConn) error {
		// the builder's own sessions must be gone before a rename or a copy: a leaked connection would otherwise
		// make every later CREATE DATABASE ... TEMPLATE fail with "being accessed by other users"
		if err := c.Exec(`SELECT pg_terminate_backend(pid) FROM pg_stat_activity WHERE datname = ` + quoteLit(from) + ` AND pid <> pg_backend_pid()`); err != nil {
			return err
		}
		if err := c.Exec(`ALTER DATABASE "` + from + `" RENAME TO "` + to + `"`); err != nil {
			return err
		}
		if err := e.comment(c, to, comment); err != nil {
			return err
		}
		return c.Exec(`ALTER DATABASE "` + to + `" WITH IS_TEMPLATE true ALLOW_CONNECTIONS false`)
	})
}

func (e *DockerEngine) SetComment(ctx context.Context, name, comment string) error {
	if err := needOurs(name); err != nil {
		return err
	}
	return e.run(ctx, func(c *pgConn) error { return e.comment(c, name, comment) })
}

func (e *DockerEngine) Drop(ctx context.Context, name string) error {
	if err := needOurs(name); err != nil {
		return err
	}
	return e.run(ctx, func(c *pgConn) error {
		// Drop directly first: an interrupted DROP leaves an "invalid" database in Postgres 15+ where
		// ALTER DATABASE terminates the backend with FATAL ("cannot alter invalid database"), while
		// DROP DATABASE succeeds directly. Only clear IS_TEMPLATE when Postgres says it is a template.
		err := c.Exec(`DROP DATABASE IF EXISTS "` + name + `" WITH (FORCE)`)
		var pe *pgError
		if errors.As(err, &pe) && strings.Contains(pe.Message, "template database") {
			if aerr := c.Exec(`ALTER DATABASE "` + name + `" WITH IS_TEMPLATE false`); aerr != nil {
				return aerr
			}
			return c.Exec(`DROP DATABASE IF EXISTS "` + name + `" WITH (FORCE)`)
		}
		return err
	})
}
