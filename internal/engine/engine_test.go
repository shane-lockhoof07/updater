package engine

import (
	"context"
	"errors"
	"maps"
	"strings"
	"sync"
	"testing"
	"time"

	"app-updater/internal/config"
	"app-updater/internal/release"
	"app-updater/internal/store"
)

const (
	repo = "ghcr.io/me/app"
	oldD = "sha256:1111111111111111111111111111111111111111111111111111111111111111"
	newD = "sha256:2222222222222222222222222222222222222222222222222222222222222222"
	oldI = repo + ":v1.0.0@" + oldD
	newI = repo + ":v1.1.0@" + newD
)

// fake is an app with two containers. It is healthy unless its image is bad.
type fake struct {
	mu        sync.Mutex
	images    map[string]string
	backups   []string
	backupErr error
	runErr    error
	bad       string // image that never becomes ready
	crashes   string // image that starts, then restarts
	looks     int
	at        func(step string) // called when a step begins
	sets      int
}

func newFake() *fake {
	return &fake{images: map[string]string{"deployment/app/app": repo + ":v1.0.0", "deployment/app/migrate": repo + ":v1.0.0"}}
}

func (f *fake) step(s string) {
	if f.at != nil {
		f.at(s)
	}
}

func (f *fake) image() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.images["deployment/app/app"]
}

func (f *fake) Containers(context.Context) (map[string]string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return maps.Clone(f.images), nil
}

func (f *fake) Running(context.Context) (map[string]string, error) {
	if f.runErr != nil {
		return nil, f.runErr
	}
	return map[string]string{"deployment/app/app": oldI, "deployment/app/migrate": oldI}, nil
}

func (f *fake) Backup(ctx context.Context, id, tag string) error {
	f.step("backup")
	if ctx.Err() != nil {
		return ctx.Err()
	}
	f.backups = append(f.backups, id+" "+tag)
	return f.backupErr
}

func (f *fake) SetImages(ctx context.Context, want, expect map[string]string) error {
	f.step("set")
	if ctx.Err() != nil {
		return ctx.Err()
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.sets++
	for k, w := range want {
		if f.images[k] != w && expect != nil && f.images[k] != expect[k] {
			return Permanent{errors.New("changed by someone else")}
		}
	}
	maps.Copy(f.images, want)
	f.looks = 0
	return nil
}

func (f *fake) RolledOut(ctx context.Context) (bool, string, error) {
	f.step("rollout")
	return f.image() != f.bad, "", ctx.Err()
}

func (f *fake) Instances(ctx context.Context) ([]Instance, error) {
	f.step("look")
	i := Instance{Name: "pod a", Ready: true, State: "Running"}
	f.looks++
	if img := f.image(); img == f.bad {
		i.Ready, i.Waiting = false, "CrashLoopBackOff"
	} else if img == f.crashes && f.looks > 2 {
		i.Restarts = 1
	}
	return []Instance{i}, ctx.Err()
}

type fakeReleases struct {
	plan   release.Plan
	latest string
	err    error
}

func (f *fakeReleases) List(context.Context, string) (*release.List, error) {
	if f.err != nil {
		return nil, f.err
	}
	v, _ := release.ParseVersion(f.latest)
	return &release.List{Releases: []release.Release{{Version: v}}, At: time.Now()}, nil
}

func (f *fakeReleases) Plan(_ context.Context, _ *config.App, _ *release.List, cur release.Version) (*release.Plan, error) {
	v, _ := release.ParseVersion(f.latest)
	if !cur.Less(v) {
		return nil, nil
	}
	p := f.plan
	return &p, nil
}

type rig struct {
	t   *testing.T
	dir string
	f   *fake
	r   *fakeReleases
	app *config.App
}

func newRig(t *testing.T) *rig {
	ms := config.Duration(30 * time.Millisecond)
	return &rig{t: t, dir: t.TempDir(), f: newFake(),
		r:   &fakeReleases{latest: "v1.1.0", plan: release.Plan{To: "v1.1.0", Images: map[string]string{repo: newI}}},
		app: &config.App{Name: "app", RolloutTimeout: ms, Watch: ms, RollbackWatch: ms, BackupTimeout: config.Duration(time.Second)}}
}

// engine is a fresh updater on the same data folder, as after a restart.
func (r *rig) engine() *Engine {
	s, err := store.Open(r.dir)
	if err != nil {
		r.t.Fatal(err)
	}
	e := New(s, r.r, []*config.App{r.app}, map[string]Backend{"app": r.f}, time.Hour)
	e.Poll, e.Grace = 2*time.Millisecond, 50*time.Millisecond
	return e
}

func (r *rig) submit(e *Engine, q Request) *store.Job {
	r.t.Helper()
	if q.To == "" {
		q.To = "v1.1.0"
	}
	j, err := e.Submit(context.Background(), r.app, q)
	if err != nil {
		r.t.Fatal(err)
	}
	return j
}

func (r *rig) finish(e *Engine, id string) *store.Job {
	r.t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	done := make(chan struct{})
	go func() { e.Run(ctx); close(done) }()
	for ctx.Err() == nil {
		j, err := e.Store.Job(id)
		if err != nil {
			r.t.Fatal(err)
		}
		if j.Phase == store.Done {
			cancel()
			<-done
			return j
		}
		time.Sleep(time.Millisecond)
	}
	r.t.Fatal("the job didn't finish")
	return nil
}

func (r *rig) expect(j *store.Job, outcome, image string, held bool) {
	r.t.Helper()
	if j.Outcome != outcome {
		r.t.Errorf("outcome %s, want %s: %v %v", j.Outcome, outcome, j.Reasons, j.Rollback)
	}
	for k, i := range r.f.images {
		if i != image {
			r.t.Errorf("%s runs %s, want %s", k, i, image)
		}
	}
	h, err := r.engine().Store.Hold("app")
	if err != nil || (h != nil) != held {
		r.t.Errorf("hold %v %v, want %v", h, err, held)
	}
}

func TestGoodRelease(t *testing.T) {
	r := newRig(t)
	e := r.engine()
	j := r.finish(e, r.submit(e, Request{}).ID)
	r.expect(j, store.Deployed, newI, false)
	if len(r.f.backups) != 1 || r.f.backups[0] != j.ID+" pre-v1.1.0" {
		t.Error("backups", r.f.backups)
	}
	if _, err := e.Submit(context.Background(), r.app, Request{To: "v1.1.0"}); code(err) != "up-to-date" {
		t.Error("again:", err)
	}
}

func TestBadReleaseRollsBack(t *testing.T) {
	for name, plant := range map[string]func(*fake){
		"never ready":    func(f *fake) { f.bad = newI },
		"restarts later": func(f *fake) { f.crashes = newI },
	} {
		t.Run(name, func(t *testing.T) {
			r := newRig(t)
			plant(r.f)
			e := r.engine()
			j := r.finish(e, r.submit(e, Request{}).ID)
			// By digest: the tag alone could have moved.
			r.expect(j, store.RolledBack, oldI, true)
			if _, err := e.Submit(context.Background(), r.app, Request{To: "v1.1.0"}); code(err) != "held" {
				t.Error("while on hold:", err)
			}
			if was, err := e.Store.ReleaseHold("app"); !was || err != nil {
				t.Error(was, err)
			}
			r.submit(e, Request{})
		})
	}
}

func TestRollbackThatFails(t *testing.T) {
	r := newRig(t)
	r.f.bad = newI
	r.f.at = func(s string) { // the old version no longer starts either
		if s == "rollout" && r.f.image() == oldI {
			r.f.bad = oldI
		}
	}
	e := r.engine()
	r.expect(r.finish(e, r.submit(e, Request{}).ID), store.RollbackFailed, oldI, true)
}

func TestStopsBeforeChanging(t *testing.T) {
	past := time.Now().Add(-time.Minute)
	for name, c := range map[string]struct {
		plant   func(*rig)
		req     Request
		outcome string
	}{
		"backup fails":      {func(r *rig) { r.f.backupErr = errors.New("disk full") }, Request{}, store.Error},
		"no way back":       {func(r *rig) { r.f.runErr = errors.New("no digest") }, Request{}, store.Error},
		"unknown container": {func(r *rig) { r.r.plan.Images = map[string]string{"other": newI} }, Request{}, store.Error},
		"too late":          {func(*rig) {}, Request{NotAfter: &past}, store.Deferred},
	} {
		t.Run(name, func(t *testing.T) {
			r := newRig(t)
			c.plant(r)
			e := r.engine()
			r.expect(r.finish(e, r.submit(e, c.req).ID), c.outcome, repo+":v1.0.0", false)
			if r.f.sets != 0 {
				t.Error("images were touched")
			}
		})
	}
}

func TestHoldSetWhileQueued(t *testing.T) {
	r := newRig(t)
	e := r.engine()
	j := r.submit(e, Request{})
	e.Store.SetHold(&store.Hold{App: "app", Reason: "by hand"})
	r.expect(r.finish(e, j.ID), store.Held, repo+":v1.0.0", true)
}

func TestChangedByHandMeanwhile(t *testing.T) {
	r := newRig(t)
	r.f.at = func(s string) {
		if s == "backup" {
			r.f.images["deployment/app/app"] = repo + ":v0.9.0"
		}
	}
	e := r.engine()
	j := r.finish(e, r.submit(e, Request{}).ID)
	r.expect(j, store.RolledBack, oldI, true)
	if !strings.Contains(strings.Join(j.Reasons, " "), "someone else") {
		t.Error(j.Reasons)
	}
}

// The updater is killed when a step begins for the nth time; a new one
// finishes the job, with the result it would have had.
func TestKilledAnywhere(t *testing.T) {
	for _, bad := range []string{"", newI} {
		for _, step := range []string{"backup", "set", "rollout", "look"} {
			for n := 1; n <= 3; n++ {
				r := newRig(t)
				r.f.bad = bad
				ctx, kill := context.WithCancel(context.Background())
				count := 0
				r.f.at = func(s string) {
					if s == step {
						if count++; count == n {
							kill()
						}
					}
				}
				e := r.engine()
				j := r.submit(e, Request{})
				stopped := make(chan struct{})
				go func() { e.Run(ctx); close(stopped) }()
				select {
				case <-stopped:
				case <-time.After(time.Second): // the step came fewer than n times
					kill()
					<-stopped
				}
				r.f.at = nil
				got := r.finish(r.engine(), j.ID)
				if bad == "" {
					r.expect(got, store.Deployed, newI, false)
				} else {
					r.expect(got, store.RolledBack, oldI, true)
				}
				if t.Failed() {
					t.Fatalf("bad=%q killed at %s #%d", bad, step, n)
				}
			}
		}
	}
}

func TestRefusals(t *testing.T) {
	for want, c := range map[string]struct {
		plant func(*rig)
		to    string
	}{
		"not-latest":      {func(*rig) {}, "v1.0.5"},
		"manual-steps":    {func(r *rig) { r.r.plan.ManualSteps = true }, "v1.1.0"},
		"check-failed":    {func(r *rig) { r.r.err = errors.New("no network") }, "v1.1.0"},
		"unknown-version": {func(r *rig) { r.f.images["deployment/app/app"] = repo + ":latest" }, "v1.1.0"},
		"up-to-date":      {func(r *rig) { r.r.latest = "v0.9.0" }, "v0.9.0"}, // never a downgrade
	} {
		r := newRig(t)
		c.plant(r)
		if _, err := r.engine().Submit(context.Background(), r.app, Request{To: c.to}); code(err) != want {
			t.Errorf("%s: got %v", want, err)
		}
	}
}

func TestOneJobPerApp(t *testing.T) {
	r := newRig(t)
	e := r.engine()
	var wg sync.WaitGroup
	var mu sync.Mutex
	ok, busy := 0, 0
	for range 20 {
		wg.Go(func() {
			_, err := e.Submit(context.Background(), r.app, Request{To: "v1.1.0"})
			mu.Lock()
			defer mu.Unlock()
			if err == nil {
				ok++
			} else if code(err) == "busy" {
				busy++
			}
		})
	}
	wg.Wait()
	if ok != 1 || busy != 19 {
		t.Errorf("%d accepted, %d busy", ok, busy)
	}
}

func code(err error) string {
	var r *Refused
	if errors.As(err, &r) {
		return r.Code
	}
	return ""
}
