// Package engine runs updates, one at a time: record what runs, back up,
// change the images, watch, and put the old images back if the app doesn't
// stay healthy.
//
// Each step is written down before it starts. An updater that is killed
// half-way picks the job up where it was when it starts again.
package engine

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"log"
	"net/http"
	"strings"
	"sync"
	"time"

	"app-updater/internal/config"
	"app-updater/internal/release"
	"app-updater/internal/store"
)

// Backend is the place an app runs in. A container key names one container of
// one workload, e.g. "deployment/capture/migrate".
type Backend interface {
	// Containers that use one of the app's images: key -> image as configured.
	Containers(ctx context.Context) (map[string]string, error)
	// Running returns, for the same keys, the exact image (with digest) that
	// healthy instances run now. It fails if any can't be determined.
	Running(ctx context.Context) (map[string]string, error)
	// Backup runs the app's backup and waits for it. Called again with the
	// same id, it waits for the same backup.
	Backup(ctx context.Context, id, tag string) error
	// SetImages changes containers to want. A container whose image is neither
	// in want nor in expect was changed by someone else: with expect non-nil
	// that is an error, with nil it is overwritten.
	SetImages(ctx context.Context, want, expect map[string]string) error
	// RolledOut reports whether the new instances have replaced the old ones.
	// A non-empty failure means waiting longer won't help.
	RolledOut(ctx context.Context) (done bool, failure string, err error)
	Instances(ctx context.Context) ([]Instance, error)
}

// Instance is one running copy of the app (a pod).
type Instance struct {
	Name     string
	Ready    bool
	State    string // Running, Pending...
	Waiting  string // CrashLoopBackOff, ImagePullBackOff...
	Restarts int
}

type Releases interface {
	List(ctx context.Context, repo string) (*release.List, error)
	Plan(ctx context.Context, app *config.App, l *release.List, current release.Version) (*release.Plan, error)
}

// Refused is a request that can't be done now. Code is for programs.
type Refused struct{ Code, Msg string }

func (r *Refused) Error() string { return r.Msg }

type Engine struct {
	Store    *store.Store
	Releases Releases
	Backends map[string]Backend // app name -> where it runs
	Apps     []*config.App
	Every    time.Duration // how often releases are looked up
	HTTP     *http.Client  // health checks
	Poll     time.Duration // between looks at the app while watching
	Grace    time.Duration // how long the cluster may stop answering

	mu     sync.Mutex // submitting
	checks map[string]*check
	wake   chan struct{}
}

type check struct {
	mu      sync.Mutex // never held while waiting for GitHub
	list    *release.List
	err     error
	tried   time.Time
	running chan struct{} // closed when the lookup under way ends; one per app at a time
}

const (
	refreshGap = 30 * time.Second // least time between lookups asked for by callers
	errorAge   = 5 * time.Minute  // a failed lookup is tried again after this

	// How long a page waits for GitHub: for the releases, then for the
	// update.json of new ones. Apps give the updater about 8 seconds.
	pageList = 2 * time.Second
	pagePlan = 4 * time.Second
)

func New(s *store.Store, r Releases, apps []*config.App, b map[string]Backend, every time.Duration) *Engine {
	e := &Engine{Store: s, Releases: r, Apps: apps, Backends: b, Every: every,
		Poll: 5 * time.Second, Grace: time.Minute,
		checks: map[string]*check{}, wake: make(chan struct{}, 1),
		HTTP: &http.Client{Timeout: 15 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		}}}
	for _, a := range apps {
		e.checks[a.Name] = &check{}
	}
	return e
}

// ---- what is there ----------------------------------------------------------

// releases returns the known releases, looking them up again if they are
// older than maxAge.
func (e *Engine) releases(ctx context.Context, app *config.App, maxAge time.Duration) (*release.List, error) {
	c := e.checks[app.Name]
	c.mu.Lock()
	if c.err != nil {
		maxAge = min(maxAge, errorAge)
	}
	if time.Since(c.tried) < maxAge {
		defer c.mu.Unlock()
		return c.list, c.err
	}
	if c.running == nil {
		c.running = make(chan struct{})
		// Not with the caller's context: the next caller can use the answer
		// if this one gives up. The client's own time limit ends it.
		go e.lookup(context.WithoutCancel(ctx), app, c)
	}
	running := c.running
	c.mu.Unlock()
	var gaveUp error
	select {
	case <-running:
	case <-ctx.Done():
		gaveUp = ctx.Err()
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if gaveUp != nil {
		return c.list, gaveUp
	}
	return c.list, c.err
}

func (e *Engine) lookup(ctx context.Context, app *config.App, c *check) {
	l, err := e.Releases.List(ctx, app.Repo)
	if err != nil {
		log.Printf("%s: looking up releases: %v", app.Name, err)
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.tried, c.err = time.Now(), err
	if err == nil {
		c.list = l
	}
	close(c.running)
	c.running = nil
}

// patient runs f with a time limit, if there is one. Reaching it is reported
// in words for people.
func patient(ctx context.Context, limit time.Duration, f func(context.Context) error) error {
	if limit == 0 {
		return f(ctx)
	}
	lctx, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	err := f(lctx)
	if err != nil && lctx.Err() != nil && ctx.Err() == nil {
		return errors.New("GitHub is slow to answer; try again in a minute")
	}
	return err
}

// Status is what an app's page shows.
type Status struct {
	App          string      `json:"app"`
	Current      string      `json:"current"` // "" if it doesn't run a release
	Latest       string      `json:"latest"`
	Available    bool        `json:"update_available"`
	CanUpdate    bool        `json:"can_update"` // the button works
	ManualSteps  bool        `json:"manual_steps"`
	SchemaChange bool        `json:"schema_change"`
	Why          []string    `json:"why,omitempty"` // why CanUpdate is false
	URL          string      `json:"release_url,omitempty"`
	CheckedAt    *time.Time  `json:"checked_at,omitempty"`
	CheckError   string      `json:"check_error,omitempty"`
	Hold         *store.Hold `json:"hold,omitempty"`
	Job          *store.Job  `json:"job,omitempty"` // running, or the last one

	plan *release.Plan
}

// Current works out the running version from the image tags.
func Current(containers map[string]string) (release.Version, string) {
	tag, first := "", true
	for _, ref := range containers {
		t := release.ParseImage(ref).Tag
		if !first && t != tag {
			return release.Version{}, fmt.Sprintf("its containers run different versions (%q, %q)", min(tag, t), max(tag, t))
		}
		tag, first = t, false
	}
	v, ok := release.ParseVersion(tag)
	if !ok {
		return release.Version{}, fmt.Sprintf("it doesn't run a released version (its image tag is %q)", tag)
	}
	return v, ""
}

func (e *Engine) Status(ctx context.Context, app *config.App) (*Status, error) {
	// The regular lookup keeps this fresh; a page shouldn't wait for GitHub.
	return e.status(ctx, app, 2*e.Every, pageList, pagePlan)
}

// status waits for GitHub no longer than listWait and planWait; 0 is as long
// as it takes.
func (e *Engine) status(ctx context.Context, app *config.App, maxAge, listWait, planWait time.Duration) (*Status, error) {
	st := &Status{App: app.Name}
	var err error
	if st.Hold, err = e.Store.Hold(app.Name); err != nil {
		return nil, err
	}
	if st.Job, err = e.Store.Last(app.Name); err != nil {
		return nil, err
	}
	var l *release.List
	lerr := patient(ctx, listWait, func(ctx context.Context) (err error) {
		l, err = e.releases(ctx, app, maxAge)
		return err
	})
	if lerr != nil {
		st.CheckError = lerr.Error()
	}
	if l != nil {
		st.CheckedAt = &l.At
	}
	if r := l.Latest(); r != nil {
		st.Latest, st.URL = r.Version.String(), r.URL
	}
	cs, err := e.Backends[app.Name].Containers(ctx)
	if err != nil {
		return nil, fmt.Errorf("reading what runs: %w", err)
	}
	cur, why := Current(cs)
	if why != "" {
		st.Why = append(st.Why, why)
		return st, nil
	}
	st.Current = cur.String()
	if l.Latest() == nil {
		return st, nil
	}
	st.Available = cur.Less(l.Latest().Version)
	var p *release.Plan
	err = patient(ctx, planWait, func(ctx context.Context) (err error) {
		p, err = e.Releases.Plan(ctx, app, l, cur)
		return err
	})
	if err != nil {
		st.CheckError = err.Error()
		return st, nil
	}
	if p == nil {
		return st, nil
	}
	st.plan, st.ManualSteps, st.SchemaChange = p, p.ManualSteps, p.SchemaChange
	st.Why = append(st.Why, p.Why...)
	if st.Hold != nil {
		st.Why = append(st.Why, "on hold: "+st.Hold.Reason)
	}
	if st.Job != nil && st.Job.Phase != store.Done {
		st.Why = append(st.Why, "an update is running")
	}
	st.CanUpdate = len(st.Why) == 0
	return st, nil
}

// Request asks for an update. The fields after To come with automation.
type Request struct {
	To        string
	Automated bool
	PR        string
	MergeSHA  string
	NotAfter  *time.Time
}

// Submit queues an update to the newest release.
func (e *Engine) Submit(ctx context.Context, app *config.App, r Request) (*store.Job, error) {
	st, err := e.status(ctx, app, 2*e.Every, 0, 0)
	if err == nil && (st.Latest != r.To || st.CheckError != "") {
		// A release that just came out may not be known yet.
		st, err = e.status(ctx, app, refreshGap, 0, 0)
	}
	if err != nil {
		return nil, err
	}
	switch {
	case st.Hold != nil:
		return nil, &Refused{"held", "on hold: " + st.Hold.Reason}
	case st.Job != nil && st.Job.Phase != store.Done:
		return nil, &Refused{"busy", "an update is already running"}
	case st.Current == "":
		return nil, &Refused{"unknown-version", strings.Join(st.Why, "; ")}
	case st.Latest != r.To && st.CheckError != "":
		return nil, &Refused{"check-failed", st.CheckError}
	case st.Latest != r.To:
		return nil, &Refused{"not-latest", fmt.Sprintf("the newest release is %q, not %q", st.Latest, r.To)}
	case !st.Available:
		return nil, &Refused{"up-to-date", "already running " + st.Current}
	case st.plan == nil:
		return nil, &Refused{"check-failed", st.CheckError}
	case st.ManualSteps:
		return nil, &Refused{"manual-steps", strings.Join(st.plan.Why, "; ")}
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	// Again, now that nobody else can submit.
	last, err := e.Store.Last(app.Name)
	if err != nil {
		return nil, err
	}
	if last != nil && last.Phase != store.Done {
		return nil, &Refused{"busy", "an update is already running"}
	}
	now := time.Now().UTC()
	b := make([]byte, 4)
	rand.Read(b)
	j := &store.Job{
		ID: now.Format("20060102t150405") + "-" + hex.EncodeToString(b), App: app.Name,
		From: st.Current, To: r.To, Automated: r.Automated, PR: r.PR, MergeSHA: r.MergeSHA, NotAfter: r.NotAfter,
		Images: st.plan.Images, Phase: store.Queued, Created: now,
	}
	if err := e.Store.SaveJob(j); err != nil {
		return nil, err
	}
	log.Printf("%s: job %s queued: %s -> %s", j.App, j.ID, j.From, j.To)
	select {
	case e.wake <- struct{}{}:
	default:
	}
	return j, nil
}

// ---- running jobs -----------------------------------------------------------

// Run works through the jobs until ctx ends, starting with one that an earlier
// updater left unfinished. A job cut off by ctx stays as it is, to be resumed.
func (e *Engine) Run(ctx context.Context) {
	go e.lookups(ctx)
	for ctx.Err() == nil {
		j, err := e.next()
		if err != nil {
			log.Printf("reading the jobs: %v", err)
		}
		if j != nil {
			e.job(ctx, j)
			continue
		}
		select {
		case <-ctx.Done():
		case <-e.wake:
		case <-time.After(time.Minute):
		}
	}
}

func (e *Engine) lookups(ctx context.Context) {
	for ctx.Err() == nil {
		for _, a := range e.Apps {
			e.releases(ctx, a, e.Every/2)
		}
		sleep(ctx, e.Every)
	}
}

func (e *Engine) next() (*store.Job, error) {
	jobs, err := e.Store.Jobs()
	if err != nil {
		return nil, err
	}
	var queued *store.Job
	for _, j := range jobs {
		switch {
		case j.Phase == store.Done:
		case j.Phase != store.Queued:
			return j, nil
		case queued == nil:
			queued = j
		}
	}
	return queued, nil
}

func (e *Engine) app(name string) *config.App {
	for _, a := range e.Apps {
		if a.Name == name {
			return a
		}
	}
	return nil
}

func (e *Engine) save(j *store.Job) error {
	err := e.Store.SaveJob(j)
	if err != nil {
		log.Printf("%s: job %s: saving: %v", j.App, j.ID, err)
	}
	return err
}

func (e *Engine) finish(ctx context.Context, j *store.Job, outcome string, reasons ...string) {
	now := time.Now().UTC()
	j.Phase, j.Outcome, j.Finished = store.Done, outcome, &now
	j.Reasons = append(j.Reasons, reasons...)
	log.Printf("%s: job %s: %s %s", j.App, j.ID, outcome, strings.Join(j.Reasons, "; "))
	// Not saved, the job would run again after a restart: keep trying.
	for e.save(j) != nil && ctx.Err() == nil {
		sleep(ctx, e.Poll)
	}
	e.Store.Prune(j.App)
}

func (e *Engine) job(ctx context.Context, j *store.Job) {
	app, b := e.app(j.App), e.Backends[j.App]
	if app == nil || b == nil {
		e.finish(ctx, j, store.Error, "the app is no longer in the updater's config (the job was "+j.Phase+")")
		return
	}
	if j.Phase != store.Queued {
		log.Printf("%s: job %s: resuming, was %s", j.App, j.ID, j.Phase)
	}
	switch j.Phase {
	case store.Queued, store.BackingUp:
		if !e.prepare(ctx, app, b, j) {
			return
		}
		fallthrough
	case store.Changing, store.Watching:
		why := e.deploy(ctx, app, b, j)
		if ctx.Err() != nil {
			return
		}
		if why == "" {
			e.finish(ctx, j, store.Deployed)
			return
		}
		log.Printf("%s: job %s failed, rolling back: %s", j.App, j.ID, why)
		j.Reasons = append(j.Reasons, why)
		j.Phase = store.RollingBack
		e.save(j)
	}
	e.rollback(ctx, app, b, j)
}

// prepare does everything up to the first change. Nothing needs undoing if it
// stops here.
func (e *Engine) prepare(ctx context.Context, app *config.App, b Backend, j *store.Job) bool {
	h, err := e.Store.Hold(app.Name)
	switch {
	case err != nil:
		e.finish(ctx, j, store.Error, "reading the hold: "+err.Error())
		return false
	case h != nil:
		e.finish(ctx, j, store.Held, "on hold: "+h.Reason)
		return false
	case j.NotAfter != nil && time.Now().After(*j.NotAfter):
		e.finish(ctx, j, store.Deferred, "too late to start: the limit was "+j.NotAfter.Format(time.RFC3339))
		return false
	}
	stop := func(why string) bool {
		if ctx.Err() == nil {
			e.finish(ctx, j, store.Error, why)
		}
		return false
	}
	if j.Started == nil {
		now := time.Now().UTC()
		j.Started = &now
	}
	cs, err := b.Containers(ctx)
	if err != nil {
		return stop("reading what runs: " + err.Error())
	}
	if cur, why := Current(cs); why != "" || cur.String() != j.From {
		return stop("the app no longer runs " + j.From + ": someone else changed it")
	}
	if j.Before, err = b.Running(ctx); err != nil {
		return stop("there would be no way back, so it wasn't updated: " + err.Error())
	}
	if _, err := wanted(j); err != nil {
		return stop(err.Error())
	}
	j.Phase = store.BackingUp
	if err := e.save(j); err != nil {
		return stop("can't write to the data folder: " + err.Error())
	}
	if !app.NoBackup {
		bctx, cancel := context.WithTimeout(ctx, time.Duration(app.BackupTimeout))
		err = b.Backup(bctx, j.ID, "pre-"+j.To)
		cancel()
		if err != nil {
			return stop("the backup failed, so it wasn't updated: " + err.Error())
		}
		log.Printf("%s: job %s: backup made", j.App, j.ID)
	}
	j.Phase = store.Changing
	if err := e.save(j); err != nil {
		return stop("can't write to the data folder: " + err.Error())
	}
	return true
}

// deploy changes the images and watches. It returns what went wrong. Doing it
// again after a restart is harmless.
func (e *Engine) deploy(ctx context.Context, app *config.App, b Backend, j *store.Job) string {
	want, err := wanted(j)
	if err != nil {
		return err.Error()
	}
	if j.Phase == store.Changing {
		_, err := retry(ctx, e, func() (int, error) {
			cs, err := b.Containers(ctx)
			if err != nil {
				return 0, err
			}
			// As configured, which may lack the digest that j.Before has.
			expect := map[string]string{}
			for k, ref := range cs {
				if release.ParseImage(ref).Tag == j.From {
					expect[k] = ref
				}
			}
			return 0, b.SetImages(ctx, want, expect)
		})
		if err != nil {
			return "changing the images: " + err.Error()
		}
		log.Printf("%s: job %s: images changed to %s", j.App, j.ID, j.To)
	}
	if why := e.rollout(ctx, app, b); why != "" {
		return why
	}
	if j.Phase == store.Changing {
		in, err := retry(ctx, e, func() ([]Instance, error) { return b.Instances(ctx) })
		if err != nil {
			return "reading the app's state: " + err.Error()
		}
		j.Restarts = map[string]int{}
		for _, i := range in {
			j.Restarts[i.Name] = i.Restarts
		}
		j.Phase = store.Watching
		e.save(j)
	}
	log.Printf("%s: job %s: rolled out, watching for %s", j.App, j.ID, time.Duration(app.Watch))
	if why := e.watch(ctx, b, j.Restarts, time.Duration(app.Watch)); why != "" {
		return why
	}
	if why := e.health(ctx, app); why != "" {
		return why
	}
	// Still the version we put there, not one applied by hand meanwhile.
	cs, err := retry(ctx, e, func() (map[string]string, error) { return b.Containers(ctx) })
	if err != nil {
		return "reading what runs: " + err.Error()
	}
	for k, w := range want {
		if cs[k] != w {
			return k + " was changed by someone else during the update"
		}
	}
	return ""
}

// wanted: the new image for each container that was recorded.
func wanted(j *store.Job) (map[string]string, error) {
	want := map[string]string{}
	for k, ref := range j.Before {
		img := j.Images[release.ParseImage(ref).Repo]
		if img == "" {
			return nil, fmt.Errorf("the release has no image for %s", k)
		}
		want[k] = img
	}
	if len(want) == 0 {
		return nil, errors.New("no containers to update")
	}
	return want, nil
}

// rollout waits until the new instances have replaced the old.
func (e *Engine) rollout(ctx context.Context, app *config.App, b Backend) string {
	limit := time.Duration(app.RolloutTimeout)
	end := time.Now().Add(limit)
	var last error
	for {
		done, failure, err := b.RolledOut(ctx)
		last = err
		switch {
		case ctx.Err() != nil:
			return "stopped"
		case err != nil: // one failed read is not the app's fault
		case failure != "":
			return "it didn't start: " + failure
		case done:
			return ""
		}
		if time.Now().After(end) {
			break
		}
		sleep(ctx, e.Poll)
	}
	why := fmt.Sprintf("it didn't start within %s", limit)
	if last != nil {
		return why + " (" + last.Error() + ")"
	}
	if in, err := b.Instances(ctx); err == nil {
		if u := Unhealthy(in, nil); u != "" {
			why += ": " + u
		}
	}
	return why
}

// watch: every instance stays ready, without a restart, for the whole window.
func (e *Engine) watch(ctx context.Context, b Backend, restarts map[string]int, window time.Duration) string {
	end := time.Now().Add(window)
	seen := time.Now()
	for {
		in, err := b.Instances(ctx)
		switch {
		case ctx.Err() != nil:
			return "stopped"
		case err != nil:
			if time.Since(seen) > e.Grace {
				return "lost sight of the app while watching it: " + err.Error()
			}
		default:
			seen = time.Now()
			if why := Unhealthy(in, restarts); why != "" {
				return why
			}
			if seen.After(end) {
				return "" // the last look was a good one
			}
		}
		sleep(ctx, e.Poll)
	}
}

// Unhealthy says what is wrong with the instances, or nothing. Without
// restart counts to compare with, restarts don't matter.
func Unhealthy(in []Instance, restarts map[string]int) string {
	if len(in) == 0 {
		return "nothing is running"
	}
	for _, i := range in {
		switch {
		case i.Waiting != "" && i.Waiting != "ContainerCreating" && i.Waiting != "PodInitializing":
			return i.Name + ": " + i.Waiting
		case !i.Ready:
			return i.Name + " is not ready (" + i.State + ")"
		case restarts != nil && i.Restarts > restarts[i.Name]:
			return fmt.Sprintf("%s restarted (%d -> %d)", i.Name, restarts[i.Name], i.Restarts)
		}
	}
	return ""
}

func (e *Engine) health(ctx context.Context, app *config.App) string {
	if app.Health == "" {
		return ""
	}
	_, err := retry(ctx, e, func() (int, error) {
		req, err := http.NewRequestWithContext(ctx, "GET", app.Health, nil)
		if err != nil {
			return 0, err
		}
		resp, err := e.HTTP.Do(req)
		if err != nil {
			return 0, err
		}
		resp.Body.Close()
		if resp.StatusCode/100 != 2 {
			return 0, errors.New(resp.Status)
		}
		return 0, nil
	})
	if err != nil {
		return "health URL: " + err.Error()
	}
	return ""
}

// rollback puts the app on hold and the recorded images back. The hold comes
// first: whatever happens next, nothing updates this app until a person looked.
func (e *Engine) rollback(ctx context.Context, app *config.App, b Backend, j *store.Job) {
	ok := true
	j.Rollback = nil // a resumed rollback starts over
	step := func(what string, err error) {
		s := what + ": ok"
		if err != nil {
			ok, s = false, what+": FAILED: "+err.Error()
		}
		j.Rollback = append(j.Rollback, s)
		log.Printf("%s: job %s: rollback: %s", j.App, j.ID, s)
	}
	_, err := retry(ctx, e, func() (int, error) {
		h, err := e.Store.Hold(j.App)
		if err != nil || h != nil {
			return 0, err
		}
		return 0, e.Store.SetHold(&store.Hold{App: j.App, Since: time.Now().UTC(), PR: j.PR,
			Reason: fmt.Sprintf("%s failed: %s", j.To, strings.Join(j.Reasons, "; "))})
	})
	step("put the app on hold", err)
	_, err = retry(ctx, e, func() (int, error) { return 0, b.SetImages(ctx, j.Before, nil) })
	step("images back to "+j.From, err)
	if err == nil {
		why := e.rollout(ctx, app, b)
		if why == "" {
			why = e.watch(ctx, b, nil, time.Duration(app.RollbackWatch))
		}
		if why == "" {
			why = e.health(ctx, app)
		}
		if why != "" {
			err = errors.New(why)
		}
		step(j.From+" is healthy", err)
	}
	if ctx.Err() != nil {
		return // resumed after the restart
	}
	if ok {
		e.finish(ctx, j, store.RolledBack)
	} else {
		e.finish(ctx, j, store.RollbackFailed)
	}
}

// Permanent marks an error that trying again won't fix.
type Permanent struct{ Err error }

func (p Permanent) Error() string { return p.Err.Error() }
func (p Permanent) Unwrap() error { return p.Err }

// retry tries again until e.Grace is over.
func retry[T any](ctx context.Context, e *Engine, f func() (T, error)) (T, error) {
	end := time.Now().Add(e.Grace)
	for {
		v, err := f()
		var p Permanent
		if err == nil || errors.As(err, &p) || ctx.Err() != nil || time.Now().After(end) {
			return v, err
		}
		sleep(ctx, e.Poll)
	}
}

func sleep(ctx context.Context, d time.Duration) {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
	case <-t.C:
	}
}
