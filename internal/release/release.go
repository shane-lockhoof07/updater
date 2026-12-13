// Package release finds an app's releases on GitHub and works out what going
// from the running version to the newest one means.
package release

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"

	"app-updater/internal/config"
)

const perPage = 100

// Info is update.json, attached to a release by the app's release workflow.
type Info struct {
	Version      string            `json:"version"`
	Previous     string            `json:"previous"`
	Images       map[string]string `json:"images"`
	ManualSteps  *bool             `json:"manual_steps"`
	SchemaChange *bool             `json:"schema_change"`
}

type Release struct {
	Version Version
	URL     string
	assetID int64 // update.json; 0 if it has none
}

// List is what GitHub said at one moment, newest version first. Only full
// releases: drafts and pre-releases are never offered.
type List struct {
	Releases []Release
	At       time.Time
	Full     bool // there may be older ones that weren't read
}

func (l *List) Latest() *Release {
	if l == nil || len(l.Releases) == 0 {
		return nil
	}
	return &l.Releases[0]
}

// Plan is the step from the running version to the newest release.
type Plan struct {
	To           string
	Images       map[string]string // repository -> image to run (tag and digest)
	ManualSteps  bool
	SchemaChange bool
	Why          []string // why it can't be done with the button
}

type Client struct {
	API   string
	Token string // optional, raises GitHub's limit
	HTTP  *http.Client

	mu    sync.Mutex
	infos map[string]*Info // "repo/asset id" -> contents, which never change for an id
}

func NewClient(api, token string) *Client {
	https := strings.HasPrefix(api, "https://")
	return &Client{API: api, Token: token, infos: map[string]*Info{}, HTTP: &http.Client{
		Timeout: 30 * time.Second,
		// An asset is served from another host. The Go client drops the
		// Authorization header when the host changes.
		CheckRedirect: func(r *http.Request, via []*http.Request) error {
			if len(via) > 3 {
				return errors.New("too many redirects")
			}
			if https && r.URL.Scheme != "https" {
				return errors.New("redirect away from https")
			}
			return nil
		},
	}}
}

func (c *Client) get(ctx context.Context, path, accept string, max int64) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, "GET", c.API+path, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", accept)
	req.Header.Set("User-Agent", "app-updater")
	if c.Token != "" {
		req.Header.Set("Authorization", "Bearer "+c.Token)
	}
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		if resp.Header.Get("X-RateLimit-Remaining") == "0" {
			return nil, errors.New("GitHub's request limit is used up; it resets within the hour")
		}
		return nil, fmt.Errorf("GitHub answered %s", resp.Status)
	}
	b, err := io.ReadAll(io.LimitReader(resp.Body, max+1))
	if err == nil && int64(len(b)) > max {
		err = errors.New("GitHub's answer is too large")
	}
	return b, err
}

func (c *Client) List(ctx context.Context, repo string) (*List, error) {
	b, err := c.get(ctx, fmt.Sprintf("/repos/%s/releases?per_page=%d", repo, perPage), "application/vnd.github+json", 8<<20)
	if err != nil {
		return nil, err
	}
	var raw []struct {
		Tag        string `json:"tag_name"`
		URL        string `json:"html_url"`
		Draft      bool   `json:"draft"`
		Prerelease bool   `json:"prerelease"`
		Assets     []struct {
			ID   int64  `json:"id"`
			Name string `json:"name"`
		} `json:"assets"`
	}
	if err := json.Unmarshal(b, &raw); err != nil {
		return nil, fmt.Errorf("reading GitHub's releases: %w", err)
	}
	l := &List{At: time.Now().UTC(), Full: len(raw) >= perPage}
	for _, r := range raw {
		v, ok := ParseVersion(r.Tag)
		if !ok || v.Pre() || r.Draft || r.Prerelease {
			continue
		}
		rel := Release{Version: v}
		if strings.HasPrefix(r.URL, "https://") {
			rel.URL = r.URL
		}
		for _, a := range r.Assets {
			if a.Name == "update.json" {
				rel.assetID = a.ID
			}
		}
		i := 0
		for i < len(l.Releases) && v.Less(l.Releases[i].Version) {
			i++
		}
		l.Releases = append(l.Releases[:i], append([]Release{rel}, l.Releases[i:]...)...)
	}
	return l, nil
}

// info returns nil without an error when the release has no update.json.
func (c *Client) info(ctx context.Context, repo string, r Release) (*Info, error) {
	if r.assetID == 0 {
		return nil, nil
	}
	key := fmt.Sprintf("%s/%d", repo, r.assetID)
	c.mu.Lock()
	in := c.infos[key]
	c.mu.Unlock()
	if in != nil {
		return in, nil
	}
	b, err := c.get(ctx, fmt.Sprintf("/repos/%s/releases/assets/%d", repo, r.assetID), "application/octet-stream", 64<<10)
	if err != nil {
		return nil, fmt.Errorf("update.json of %s: %w", r.Version, err)
	}
	in = &Info{}
	if err := json.Unmarshal(b, in); err != nil {
		return nil, fmt.Errorf("update.json of %s: %w", r.Version, err)
	}
	if in.Version != r.Version.String() {
		return nil, fmt.Errorf("update.json of %s says it is %q", r.Version, in.Version)
	}
	c.mu.Lock()
	c.infos[key] = in
	c.mu.Unlock()
	return in, nil
}

// Plan returns nil when current is the newest release or newer. Skipped
// releases count: if one of them needs manual steps, so does the update.
func (c *Client) Plan(ctx context.Context, app *config.App, l *List, current Version) (*Plan, error) {
	latest := l.Latest()
	if latest == nil || !current.Less(latest.Version) {
		return nil, nil
	}
	p := &Plan{To: latest.Version.String(), Images: map[string]string{}}
	manual := func(why string) {
		p.ManualSteps = true
		p.Why = append(p.Why, why)
	}
	for i, r := range l.Releases {
		if !current.Less(r.Version) {
			break
		}
		in, err := c.info(ctx, app.Repo, r)
		if err != nil {
			return nil, err
		}
		if in == nil || in.ManualSteps == nil || in.SchemaChange == nil {
			manual(r.Version.String() + " doesn't say whether it needs manual steps")
		} else {
			if *in.ManualSteps {
				manual(r.Version.String() + " changes more than the app's image")
			}
			p.SchemaChange = p.SchemaChange || *in.SchemaChange
		}
		if i > 0 || in == nil {
			continue
		}
		for name, want := range app.Images {
			img := ParseImage(in.Images[name])
			if img.Repo != want || !ValidDigest(img.Digest) {
				return nil, fmt.Errorf("update.json of %s: image %q is not %s@sha256:...", r.Version, name, want)
			}
			p.Images[want] = Image{Repo: want, Tag: p.To, Digest: img.Digest}.String()
		}
	}
	if l.Full && current.Less(l.Releases[len(l.Releases)-1].Version) {
		manual(fmt.Sprintf("more than %d releases behind", len(l.Releases)))
	}
	return p, nil
}
