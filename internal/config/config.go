// Package config reads the list of enrolled apps. Everything an update may
// touch is named here; callers of the API can't name any of it.
package config

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"regexp"
	"strings"
	"time"
)

// Duration is written "5m" in the file.
type Duration time.Duration

func (d *Duration) UnmarshalJSON(b []byte) error {
	var s string
	if err := json.Unmarshal(b, &s); err != nil {
		return errors.New(`a duration is written like "5m"`)
	}
	v, err := time.ParseDuration(s)
	if err != nil {
		return err
	}
	if v <= 0 {
		return fmt.Errorf("duration %q must be more than 0", s)
	}
	*d = Duration(v)
	return nil
}

type Config struct {
	// GitHubAPI is https://api.github.com unless you run GitHub Enterprise.
	GitHubAPI string `json:"github_api"`
	// CheckEvery is how often releases are looked up. GitHub allows 60
	// requests an hour without a token.
	CheckEvery Duration `json:"check_every"`
	// AutomationTokenSHA256 is for a job that deploys unattended. It works for
	// the apps with "automation": true only.
	AutomationTokenSHA256 string `json:"automation_token_sha256"`
	Apps                  []*App `json:"apps"`
}

type App struct {
	Name string `json:"name"`
	Repo string `json:"repo"` // owner/name on GitHub
	// Images: the name in update.json -> the only repository it may come from.
	Images      map[string]string `json:"images"`
	TokenSHA256 string            `json:"token_sha256"`
	Automation  bool              `json:"automation"`
	Health      string            `json:"health"` // optional URL, 2xx when well

	RolloutTimeout Duration `json:"rollout_timeout"` // 5m
	Watch          Duration `json:"watch"`           // 5m
	RollbackWatch  Duration `json:"rollback_watch"`  // 90s
	BackupTimeout  Duration `json:"backup_timeout"`  // 15m
	// NoBackup says out loud that there is nothing to back up.
	NoBackup bool `json:"no_backup"`

	Kubernetes *Kubernetes `json:"kubernetes"`
}

type Kubernetes struct {
	Namespace   string   `json:"namespace"`
	Deployments []string `json:"deployments"`
	CronJobs    []string `json:"cronjobs"` // those that run the app's image
	// BackupCronJob is copied into a Job before each update, with
	// BACKUP_TAG=pre-<version> in its environment.
	BackupCronJob string `json:"backup_cronjob"`
}

var (
	nameRE  = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,50}[a-z0-9])?$`)
	repoRE  = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9-]*/[A-Za-z0-9_][A-Za-z0-9._-]*$`)
	imageRE = regexp.MustCompile(`^[a-z0-9.-]+(:[0-9]+)?(/[a-z0-9._-]+)+$`)
	hashRE  = regexp.MustCompile(`^[0-9a-f]{64}$`)
)

func Load(path string) (*Config, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	return Parse(b)
}

func Parse(b []byte) (*Config, error) {
	c := &Config{}
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.DisallowUnknownFields() // a misspelt setting must not be ignored
	if err := dec.Decode(c); err != nil {
		return nil, fmt.Errorf("config: %w", err)
	}
	if c.GitHubAPI == "" {
		c.GitHubAPI = "https://api.github.com"
	}
	c.GitHubAPI = strings.TrimSuffix(c.GitHubAPI, "/")
	if !isURL(c.GitHubAPI) {
		return nil, errors.New("config: github_api is not a URL")
	}
	def(&c.CheckEvery, time.Hour)
	if c.AutomationTokenSHA256 != "" && !hashRE.MatchString(c.AutomationTokenSHA256) {
		return nil, errors.New("config: automation_token_sha256 is not a SHA-256 in hex: use `app-updater new-token`")
	}
	if len(c.Apps) == 0 {
		return nil, errors.New("config: no apps")
	}
	names, tokens := map[string]bool{}, map[string]bool{}
	if c.AutomationTokenSHA256 != "" {
		tokens[c.AutomationTokenSHA256] = true
	}
	for _, a := range c.Apps {
		if a == nil {
			return nil, errors.New("config: empty app")
		}
		if err := a.check(); err != nil {
			return nil, fmt.Errorf("config: app %q: %w", a.Name, err)
		}
		if names[a.Name] {
			return nil, fmt.Errorf("config: app %q is listed twice", a.Name)
		}
		if tokens[a.TokenSHA256] {
			return nil, fmt.Errorf("config: app %q shares its token with another caller", a.Name)
		}
		if a.Automation && c.AutomationTokenSHA256 == "" {
			return nil, fmt.Errorf("config: app %q allows automation, but there is no automation_token_sha256", a.Name)
		}
		names[a.Name], tokens[a.TokenSHA256] = true, true
	}
	return c, nil
}

func (a *App) check() error {
	if !nameRE.MatchString(a.Name) {
		return errors.New("name: lower case letters, digits and dashes")
	}
	if !repoRE.MatchString(a.Repo) {
		return errors.New("repo must be owner/name")
	}
	if !hashRE.MatchString(a.TokenSHA256) {
		return errors.New("token_sha256 is not a SHA-256 in hex: use `app-updater new-token`")
	}
	if len(a.Images) == 0 {
		return errors.New("no images")
	}
	repos := map[string]bool{}
	for n, r := range a.Images {
		if !imageRE.MatchString(r) {
			return fmt.Errorf("image %s: %q must be a repository without tag, like ghcr.io/owner/name", n, r)
		}
		if repos[r] {
			return fmt.Errorf("image %s is listed twice", r)
		}
		repos[r] = true
	}
	if a.Health != "" && !isURL(a.Health) {
		return errors.New("health is not a URL")
	}
	def(&a.RolloutTimeout, 5*time.Minute)
	def(&a.Watch, 5*time.Minute)
	def(&a.RollbackWatch, 90*time.Second)
	def(&a.BackupTimeout, 15*time.Minute)
	k := a.Kubernetes
	if k == nil {
		return errors.New("no kubernetes section")
	}
	if !nameRE.MatchString(k.Namespace) {
		return errors.New("kubernetes.namespace is missing or invalid")
	}
	if len(k.Deployments) == 0 {
		return errors.New("kubernetes.deployments is empty")
	}
	for _, n := range append(append([]string{}, k.Deployments...), k.CronJobs...) {
		if !nameRE.MatchString(n) {
			return fmt.Errorf("kubernetes: invalid name %q", n)
		}
	}
	switch {
	case k.BackupCronJob == "" && !a.NoBackup:
		return errors.New(`set kubernetes.backup_cronjob, or "no_backup": true if there is nothing to back up`)
	case k.BackupCronJob != "" && a.NoBackup:
		return errors.New("both backup_cronjob and no_backup are set")
	case k.BackupCronJob != "" && !nameRE.MatchString(k.BackupCronJob):
		return errors.New("kubernetes.backup_cronjob is invalid")
	}
	return nil
}

func isURL(s string) bool {
	u, err := url.Parse(s)
	return err == nil && u.Host != "" && (u.Scheme == "http" || u.Scheme == "https")
}

func def(d *Duration, v time.Duration) {
	if *d == 0 {
		*d = Duration(v)
	}
}

func (c *Config) App(name string) *App {
	for _, a := range c.Apps {
		if a.Name == name {
			return a
		}
	}
	return nil
}
