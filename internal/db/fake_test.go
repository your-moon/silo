package db

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"
)

// fakeEngine is an in-memory Engine: databases with a size, a comment and the template flag.
type fakeEngine struct {
	mu        sync.Mutex
	rows      map[string]*Row
	creates   int // CreateEmpty calls
	copies    int // CreateFromTemplate calls
	copyDelay time.Duration
	failCopy  error
	size      int64 // size given to every new database

	renames    int // Rename calls
	namesCalls int
	failRename error
}

func newFake() *fakeEngine { return &fakeEngine{rows: map[string]*Row{}, size: 10 << 20} }

func (f *fakeEngine) Ensure(context.Context) (EngineInfo, error) {
	return EngineInfo{Image: "postgres:18", ImageID: "sha256:fake", Port: 5432}, nil
}

func (f *fakeEngine) Rows(context.Context) ([]Row, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []Row
	for _, r := range f.rows {
		c := *r
		out = append(out, c)
	}
	return out, nil
}

func (f *fakeEngine) Names(ctx context.Context) ([]Row, error) {
	rows, _ := f.Rows(ctx)
	f.mu.Lock()
	f.namesCalls++
	f.mu.Unlock()
	for i := range rows {
		rows[i].Size = 0
	}
	return rows, nil
}

func (f *fakeEngine) Rename(_ context.Context, from, to, comment string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.renames++
	if f.failRename != nil {
		return f.failRename
	}
	r, ok := f.rows[from]
	if !ok {
		return errors.New("no such database " + from)
	}
	if _, ok := f.rows[to]; ok {
		return fmt.Errorf("database %s exists", to)
	}
	delete(f.rows, from)
	r.Name, r.Meta = to, parseMeta(comment)
	f.rows[to] = r
	return nil
}

func (f *fakeEngine) Exists(_ context.Context, name string) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	r, ok := f.rows[name]
	return ok && r.IsTemplate, nil
}

func (f *fakeEngine) CreateEmpty(_ context.Context, name, comment string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if _, ok := f.rows[name]; ok {
		return fmt.Errorf("database %s exists", name)
	}
	f.creates++
	f.rows[name] = &Row{Name: name, Size: f.size, Meta: parseMeta(comment)}
	return nil
}

func (f *fakeEngine) CreateFromTemplate(_ context.Context, name, template, comment string) error {
	if f.copyDelay > 0 {
		time.Sleep(f.copyDelay)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.failCopy != nil {
		return f.failCopy
	}
	t, ok := f.rows[template]
	if !ok || !t.IsTemplate {
		return errors.New("no such template " + template)
	}
	if _, ok := f.rows[name]; ok {
		return fmt.Errorf("database %s exists", name)
	}
	f.copies++
	f.rows[name] = &Row{Name: name, Size: t.Size, Meta: parseMeta(comment)}
	return nil
}

func (f *fakeEngine) Publish(_ context.Context, from, to, comment string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	r, ok := f.rows[from]
	if !ok {
		return errors.New("no such database " + from)
	}
	delete(f.rows, from)
	r.Name, r.IsTemplate, r.Meta = to, true, parseMeta(comment)
	f.rows[to] = r
	return nil
}

func (f *fakeEngine) SetComment(_ context.Context, name, comment string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if r, ok := f.rows[name]; ok {
		r.Meta = parseMeta(comment)
	}
	return nil
}

func (f *fakeEngine) Drop(_ context.Context, name string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.rows, name)
	return nil
}

func (f *fakeEngine) names() map[string]bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := map[string]bool{}
	for n := range f.rows {
		out[n] = true
	}
	return out
}

// clock is a settable time source.
type clock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *clock) Now() time.Time { c.mu.Lock(); defer c.mu.Unlock(); return c.t }
func (c *clock) Add(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
}

func newClock() *clock { return &clock{t: time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)} }

var testKey = func() string { return Key(KeyInputs{Engine: "postgres", ImageID: "sha256:fake", Migrate: "up"}) }()

func newMgr(f *fakeEngine, c *clock, mut func(*Settings)) *Manager {
	s := Settings{Image: "postgres:18", TmpfsBytes: 1 << 30, MaxTemplates: 8, MaxLeases: 32, NoSpare: true} // spares are tested on their own
	if mut != nil {
		mut(&s)
	}
	m := NewManager(f, s, nil)
	m.Now = c.Now
	n := 0
	m.Rand = func() string { n++; return fmt.Sprintf("%06x", n) }
	return m
}

func (f *fakeEngine) nCopies() int  { f.mu.Lock(); defer f.mu.Unlock(); return f.copies }
func (f *fakeEngine) nRenames() int { f.mu.Lock(); defer f.mu.Unlock(); return f.renames }
