package engine

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"app-updater/internal/config"
	"app-updater/internal/release"
)

// slowReleases answers after a delay, or with an error after the HTTP
// client's 30 seconds, whichever comes first.
type slowReleases struct {
	fakeReleases
	list, plan delay
	lists      atomic.Int32
}

// delay can be changed while a lookup that outlived its page still reads it.
type delay struct{ ns atomic.Int64 }

func (d *delay) set(v time.Duration) { d.ns.Store(int64(v)) }
func (d *delay) get() time.Duration  { return time.Duration(d.ns.Load()) }

func wait(ctx context.Context, d time.Duration) error {
	sleep(ctx, min(d, 30*time.Second))
	if ctx.Err() == nil && d > 30*time.Second {
		return errors.New("timeout")
	}
	return ctx.Err()
}

func (s *slowReleases) List(ctx context.Context, repo string) (*release.List, error) {
	s.lists.Add(1)
	if err := wait(ctx, s.list.get()); err != nil {
		return nil, err
	}
	return s.fakeReleases.List(ctx, repo)
}

func (s *slowReleases) Plan(ctx context.Context, a *config.App, l *release.List, cur release.Version) (*release.Plan, error) {
	if err := wait(ctx, s.plan.get()); err != nil {
		return nil, err
	}
	return s.fakeReleases.Plan(ctx, a, l, cur)
}

func slow(t *testing.T) (*rig, *slowReleases, *Engine) {
	r := newRig(t)
	s := &slowReleases{fakeReleases: *r.r}
	e := r.engine()
	e.Releases = s
	return r, s, e
}

const never = time.Hour

func TestPagesDontWaitForGitHub(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r, s, e := slow(t)
		page := func(ctx context.Context, most time.Duration) *Status {
			t.Helper()
			began := time.Now()
			st, err := e.Status(ctx, r.app)
			if err != nil {
				t.Fatal(err)
			}
			if d := time.Since(began); d > most {
				t.Errorf("took %s, want at most %s", d, most)
			}
			return st
		}
		ctx := context.Background()

		// Nothing known yet, and GitHub hangs.
		s.list.set(never)
		for range 3 {
			if st := page(ctx, pageList); st.Current != "v1.0.0" || st.CheckError == "" || st.CanUpdate {
				t.Errorf("%+v", st)
			}
		}
		// A caller with less time gets its answer in that time.
		short, cancel := context.WithTimeout(ctx, 800*time.Millisecond)
		page(short, 800*time.Millisecond)
		cancel()
		if n := s.lists.Load(); n != 1 {
			t.Errorf("%d lookups at once", n)
		}
		// The lookup fails in the end, and isn't repeated by each page.
		time.Sleep(30 * time.Second)
		if st := page(ctx, 0); st.CheckError != "timeout" || s.lists.Load() != 1 {
			t.Errorf("%+v, %d lookups", st, s.lists.Load())
		}

		// GitHub is slow: the answer comes too late for one page, but isn't lost.
		time.Sleep(errorAge)
		s.list.set(10 * time.Second)
		page(ctx, pageList)
		time.Sleep(10 * time.Second)
		if st := page(ctx, 0); st.Latest != "v1.1.0" || st.CheckError != "" || !st.CanUpdate {
			t.Errorf("%+v", st)
		}

		// What is known is still shown when a later lookup hangs.
		time.Sleep(2*e.Every + time.Second)
		s.list.set(never)
		if st := page(ctx, pageList); st.Latest != "v1.1.0" || st.CheckError == "" {
			t.Errorf("%+v", st)
		}

		// The same for update.json.
		time.Sleep(errorAge + time.Minute)
		s.list.set(0)
		s.plan.set(never)
		if st := page(ctx, pagePlan); st.Latest != "v1.1.0" || st.CheckError == "" || st.CanUpdate {
			t.Errorf("%+v", st)
		}
	})
}

// An update is decided on GitHub's answer, however long that takes.
func TestSubmitWaitsForGitHub(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r, s, e := slow(t)
		s.list.set(10 * time.Second)
		s.plan.set(10 * time.Second)
		r.submit(e, Request{})

		r, s, e = slow(t)
		s.list.set(never)
		began := time.Now()
		if _, err := e.Submit(context.Background(), r.app, Request{To: "v1.1.0"}); code(err) != "check-failed" {
			t.Error(err)
		}
		if d := time.Since(began); d != 30*time.Second {
			t.Errorf("gave up after %s", d)
		}
	})
}
