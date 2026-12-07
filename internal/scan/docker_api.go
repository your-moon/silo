package scan

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"sort"
	"strings"
	"time"
)

// APIVersion is pinned to the oldest version both CI hosts accept
// (ci-1 reports API 1.53 with minimum 1.44). The /system/df shape
// differs in newer versions, so the URL, not the daemon, picks the shape.
const APIVersion = "v1.44"

func SocketPath() string {
	if h := os.Getenv("DOCKER_HOST"); strings.HasPrefix(h, "unix://") {
		return strings.TrimPrefix(h, "unix://")
	}
	return "/var/run/docker.sock"
}

type APIClient struct {
	hc *http.Client
}

func NewAPIClient(sock string, timeout time.Duration) *APIClient {
	tr := &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{Timeout: 5 * time.Second}).DialContext(ctx, "unix", sock)
	}}
	return &APIClient{&http.Client{Transport: tr, Timeout: timeout}}
}

func (c *APIClient) Get(ctx context.Context, path string) ([]byte, error) {
	return c.Do(ctx, http.MethodGet, path)
}

// Do sends a request with the given method; any 2xx is success.
func (c *APIClient) Do(ctx context.Context, method, path string) ([]byte, error) {
	return c.DoBody(ctx, method, path, nil)
}

// DoJSON is Do with body encoded as JSON.
func (c *APIClient) DoJSON(ctx context.Context, method, path string, body any) ([]byte, error) {
	b, err := json.Marshal(body)
	if err != nil {
		return nil, err
	}
	return c.DoBody(ctx, method, path, b)
}

// DoBody is Do with a raw JSON body (nil for none).
func (c *APIClient) DoBody(ctx context.Context, method, path string, body []byte) ([]byte, error) {
	var rd io.Reader
	if body != nil {
		rd = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, "http://docker/"+APIVersion+path, rd)
	if err != nil {
		return nil, err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.hc.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode/100 != 2 {
		return nil, fmt.Errorf("%s %s: %s: %s", method, path, resp.Status, strings.TrimSpace(string(b[:min(len(b), 120)])))
	}
	return b, nil
}

type apiDF struct {
	Images []struct {
		ID         string `json:"Id"`
		ParentID   string
		RepoTags   []string
		Created    int64
		Size       int64
		SharedSize int64
		Containers int64
	}
	Volumes []struct {
		Name       string
		Mountpoint string
		Labels     map[string]string
		UsageData  *struct{ Size, RefCount int64 }
	}
	BuildCache []struct {
		ID          string
		Type        string
		Description string
		InUse       bool
		Shared      bool
		Size        int64
		LastUsedAt  *time.Time
		UsageCount  int
	}
}

type apiContainer struct {
	ID      string `json:"Id"`
	ImageID string
	State   string
	Created int64
	Mounts  []struct{ Type, Name, Source string }
}

// ParseAPI turns GET /system/df and GET /containers/json?all=1 into items,
// with exact byte sizes. last-used comes from containers (running = now) and
// BuildKit's own LastUsedAt, never from creation dates.
func ParseAPI(dfJSON, psJSON []byte, now time.Time) ([]Item, error) {
	var df apiDF
	if err := json.Unmarshal(dfJSON, &df); err != nil {
		return nil, fmt.Errorf("docker api system/df: %w", err)
	}
	var cs []apiContainer
	if err := json.Unmarshal(psJSON, &cs); err != nil {
		return nil, fmt.Errorf("docker api containers/json: %w", err)
	}
	type use struct {
		running bool
		last    time.Time
		n       int
	}
	img, vol := map[string]*use{}, map[string]*use{}
	touch := func(m map[string]*use, k string, c apiContainer) {
		u := m[k]
		if u == nil {
			u = &use{}
			m[k] = u
		}
		u.n++
		if c.State == "running" || c.State == "restarting" || c.State == "paused" {
			u.running = true
		}
		if t := time.Unix(c.Created, 0); t.After(u.last) {
			u.last = t
		}
	}
	for _, c := range cs {
		touch(img, c.ImageID, c)
		for _, m := range c.Mounts {
			if m.Type == "volume" && m.Name != "" {
				touch(vol, m.Name, c)
			}
		}
	}
	apply := func(it *Item, u *use) {
		if u == nil {
			return
		}
		it.InUse = true
		it.Stopped = !u.running
		if u.running {
			it.LastUsed, it.LastUsedSrc = now, "running"
		} else {
			it.LastUsed, it.LastUsedSrc = u.last, "container"
		}
	}

	var items []Item
	for _, im := range df.Images {
		unique := im.Size
		if im.SharedSize > 0 && im.SharedSize <= im.Size {
			unique = im.Size - im.SharedSize
		}
		it := Item{
			ID: "image:" + shortID(im.ID), Kind: KindImage, Size: unique, ImageID: im.ID, ParentID: im.ParentID,
			Dangling: len(im.RepoTags) == 0, Tags: im.RepoTags,
		}
		switch len(im.RepoTags) {
		case 0:
			it.Name, it.Ref = "<untagged> "+shortID(im.ID), im.ID
		case 1:
			it.Name, it.Ref = im.RepoTags[0], im.RepoTags[0]
		default:
			it.Name, it.Ref = fmt.Sprintf("%s (+%d tags)", im.RepoTags[0], len(im.RepoTags)-1), im.RepoTags[0]
		}
		if im.Containers > 0 {
			it.InUse = true
		}
		apply(&it, img[im.ID])
		items = append(items, it)
	}
	for _, v := range df.Volumes {
		it := Item{ID: "volume:" + v.Name, Name: v.Name, Kind: KindVolume, Ref: v.Name, Path: v.Mountpoint}
		if v.UsageData != nil {
			if v.UsageData.Size >= 0 {
				it.Size = v.UsageData.Size
			}
			it.InUse = v.UsageData.RefCount > 0
		}
		it.Dangling = !it.InUse
		if id := v.Labels["com.gitlab.gitlab-runner.project.id"]; id != "" {
			it.Labels = "project.id=" + id
		}
		apply(&it, vol[v.Name])
		items = append(items, it)
	}
	for _, b := range df.BuildCache {
		it := Item{
			ID: "buildcache:" + b.ID, Name: buildName(b.ID, b.Description, b.Type), Kind: KindBuildCache, Size: b.Size,
			UsageCount: b.UsageCount, Shared: b.Shared, InUse: b.InUse, Dangling: b.UsageCount == 0, Ref: b.ID,
		}
		if b.LastUsedAt != nil && b.LastUsedAt.Year() > 1 {
			it.LastUsed, it.LastUsedSrc = *b.LastUsedAt, "buildkit"
		}
		items = append(items, it)
	}
	return items, nil
}

// RunningBinds lists the host paths that running containers have bind-mounted (GET /containers/json), sorted
// and without duplicates. A directory a running container has mounted is in use whatever its mtime says.
func RunningBinds(psJSON []byte) ([]string, error) {
	var cs []apiContainer
	if err := json.Unmarshal(psJSON, &cs); err != nil {
		return nil, fmt.Errorf("docker api containers/json: %w", err)
	}
	seen := map[string]bool{}
	var out []string
	for _, c := range cs {
		if c.State != "running" && c.State != "restarting" && c.State != "paused" {
			continue
		}
		for _, m := range c.Mounts {
			if m.Type == "bind" && m.Source != "" && !seen[m.Source] {
				seen[m.Source] = true
				out = append(out, m.Source)
			}
		}
	}
	sort.Strings(out)
	return out, nil
}

func collectDockerAPI(ctx context.Context, sock string, now time.Time) (items []Item, root string, binds []string, err error) {
	c := NewAPIClient(sock, 5*time.Minute)
	info, err := c.Get(ctx, "/info")
	if err != nil {
		return nil, "", nil, err
	}
	var in struct{ DockerRootDir string }
	if err := json.Unmarshal(info, &in); err != nil || in.DockerRootDir == "" {
		return nil, "", nil, fmt.Errorf("docker api info: no DockerRootDir")
	}
	df, err := c.Get(ctx, "/system/df")
	if err != nil {
		return nil, "", nil, err
	}
	ps, err := c.Get(ctx, "/containers/json?all=1")
	if err != nil {
		return nil, "", nil, err
	}
	items, err = ParseAPI(df, ps, now)
	if err != nil {
		return nil, "", nil, err
	}
	binds, err = RunningBinds(ps)
	return items, in.DockerRootDir, binds, err
}
