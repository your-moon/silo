package db

import (
	"context"
	"fmt"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/your-moon/silo/internal/config"
	"github.com/your-moon/silo/internal/scan"
)

// TestDockerEngineEndToEnd runs the Manager against a real Postgres container (SILO_DOCKER_TESTS=1, needs
// the Docker socket and the postgres image or network to pull it). The container has its own name and port
// and is removed at the end.
func TestDockerEngineEndToEnd(t *testing.T) {
	if os.Getenv("SILO_DOCKER_TESTS") != "1" {
		t.Skip("set SILO_DOCKER_TESTS=1 to run against Docker")
	}
	dir := t.TempDir()
	eng := NewDockerEngine(scan.SocketPath(), config.PGSettings{Image: "postgres:18", TmpfsBytes: 512 << 20, Port: 54398, MaxTemplates: 4, MaxLeases: 16}, dir+"/pw")
	eng.Name = "silo-db-test"
	eng.NoBridge = true
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	t.Cleanup(func() { eng.API.Do(context.Background(), "DELETE", "/containers/silo-db-test?force=true&v=true") })
	info, err := eng.Ensure(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if info.ImageID == "" || info.Port != 54398 {
		t.Fatalf("%+v", info)
	}
	m := NewManager(eng, Settings{Image: "postgres:18", TmpfsBytes: 512 << 20, MaxTemplates: 4, MaxLeases: 16}, nil)
	key := Key(KeyInputs{Engine: "postgres", ImageID: info.ImageID, Migrate: "t"})

	res, err := m.Lease(ctx, LeaseRequest{Key: key, Project: "p", Holder: "h"})
	if err != nil || res.Ticket == nil {
		t.Fatal(res, err)
	}
	// the "migration": a table with rows, in the scratch database, over a real session that is then left open
	// (a leaked connection must not break the publish)
	c, err := pgConnect(ctx, eng.addr, "postgres", info.Password, res.Ticket.DB)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if err := c.Exec("CREATE TABLE t AS SELECT g AS id FROM generate_series(1, 5000) g"); err != nil {
		t.Fatal(err)
	}
	fin, err := m.FinishBuild(ctx, res.Ticket.ID, true, 1)
	if err != nil {
		t.Fatal(err)
	}
	count := func(db string) string {
		cc, err := pgConnect(ctx, eng.addr, "postgres", info.Password, db)
		if err != nil {
			t.Fatal(err)
		}
		defer cc.Close()
		rows, err := cc.Query("SELECT count(*) FROM t")
		if err != nil {
			t.Fatal(err)
		}
		return rows[0][0]
	}
	if got := count(fin.Leases[0].DB); got != "5000" {
		t.Fatalf("lease holds %s rows", got)
	}
	// parallel copies of one template
	var wg sync.WaitGroup
	names := make(chan string, 6)
	for i := 0; i < 6; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			r, err := m.Lease(ctx, LeaseRequest{Key: key, Project: "p", Holder: fmt.Sprint("h", i)})
			if err != nil || len(r.Leases) != 1 || !r.Hit {
				t.Errorf("%+v %v", r, err)
				return
			}
			names <- r.Leases[0].DB
		}()
	}
	wg.Wait()
	close(names)
	seen := map[string]bool{}
	for n := range names {
		if seen[n] {
			t.Fatalf("%s leased twice", n)
		}
		seen[n] = true
	}
	// a write in one lease is not in another or in the template
	cc, _ := pgConnect(ctx, eng.addr, "postgres", info.Password, fin.Leases[0].DB)
	cc.Exec("DELETE FROM t")
	cc.Close()
	for n := range seen {
		if got := count(n); got != "5000" {
			t.Fatalf("a write in one lease leaked into %s: %s rows", n, got)
		}
	}
	if st := m.Status(ctx, nil); len(st.Templates) != 1 || len(st.Leases) != 7 || st.Used <= 0 {
		t.Fatalf("%+v", st)
	}
	if n, err := m.Release(ctx, nil, "h"); err != nil || n != 1 {
		t.Fatal(n, err)
	}
	// the template survives its leases; a ttl in the past drops what is left
	m.Now = func() time.Time { return time.Now().Add(3 * time.Hour) }
	rep, err := m.Sweep(ctx)
	if err != nil || len(rep.ExpiredLeases) != 6 {
		t.Fatalf("%+v %v", rep, err)
	}
	if ok, _ := eng.Exists(ctx, TemplateName(key)); !ok {
		t.Fatal("the template is gone")
	}
}
