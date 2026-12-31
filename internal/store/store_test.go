package store

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func open(t testing.TB) *Store {
	s, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func job(n int, app, phase string) *Job {
	at := time.Date(2026, 1, 1, 0, 0, n, 0, time.UTC)
	return &Job{ID: fmt.Sprintf("%s-%08x", at.Format("20060102t150405"), n), App: app, From: "v1.0.0", To: "v1.1.0", Phase: phase, Created: at,
		Images: map[string]string{"ghcr.io/me/app": "ghcr.io/me/app:v1.1.0"}, Before: map[string]string{"deployment/app/app": "ghcr.io/me/app:v1.0.0"}}
}

func save(t testing.TB, s *Store, j *Job) {
	t.Helper()
	if err := s.SaveJob(j); err != nil {
		t.Fatal(err)
	}
}

func last(t *testing.T, s *Store, app string) *Job {
	t.Helper()
	j, err := s.Last(app)
	if err != nil {
		t.Fatal(err)
	}
	return j
}

func TestLastFollowsTheFiles(t *testing.T) {
	s := open(t)
	if j := last(t, s, "a"); j != nil {
		t.Error("out of nowhere:", j)
	}
	old := job(1, "a", Done)
	save(t, s, old)
	save(t, s, job(3, "b", Done))
	if j := last(t, s, "a"); j == nil || j.ID != old.ID {
		t.Fatal(j)
	}
	// Every step of a running job is seen at once.
	j := job(2, "a", Queued)
	for _, p := range []string{Queued, BackingUp, Changing, Watching, RollingBack, Done} {
		j.Phase = p
		save(t, s, j)
		if got := last(t, s, "a"); got.ID != j.ID || got.Phase != p {
			t.Errorf("%s: got %s %s", p, got.ID, got.Phase)
		}
	}
	// A finished job edited or removed by hand counts too.
	j.Outcome = RollbackFailed
	save(t, s, j)
	if got := last(t, s, "a"); got.Outcome != RollbackFailed {
		t.Error("the edit wasn't seen:", got)
	}
	if err := os.Remove(s.jobPath(j.ID)); err != nil {
		t.Fatal(err)
	}
	if got := last(t, s, "a"); got == nil || got.ID != old.ID {
		t.Error("the removal wasn't seen:", got)
	}
	if len(s.done) != 2 {
		t.Error("kept:", len(s.done))
	}
}

// An unreadable job may be half done. One that was read before is no excuse.
func TestUnreadableJob(t *testing.T) {
	s := open(t)
	j := job(1, "a", Done)
	save(t, s, j)
	last(t, s, "a")
	if err := os.WriteFile(s.jobPath(j.ID), []byte(`{"id": "`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Last("a"); err == nil {
		t.Error("no error")
	}
	if err := os.RemoveAll(filepath.Join(s.dir, "jobs")); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Jobs(); err == nil {
		t.Error("no error without the folder")
	}
}

func TestPrune(t *testing.T) {
	s := open(t)
	for i := range keepJobs + 5 {
		save(t, s, job(i, "a", Done))
	}
	save(t, s, job(100, "b", Done))
	running := job(0, "a", Watching)
	running.ID = "20250101t000000-00000000"
	save(t, s, running)
	s.Prune("a")
	jobs, err := s.Jobs()
	if err != nil || len(jobs) != keepJobs+2 {
		t.Fatal(len(jobs), err)
	}
	if jobs[1].ID != job(5, "a", Done).ID {
		t.Error("the wrong ones were dropped:", jobs[1].ID)
	}
}

func BenchmarkLast(b *testing.B) {
	for _, apps := range []int{9, 50} {
		b.Run(fmt.Sprintf("%dapps", apps), func(b *testing.B) {
			s := open(b)
			for i := range apps * keepJobs {
				save(b, s, job(i, fmt.Sprintf("app%d", i%apps), Done))
			}
			if _, err := s.Jobs(); err != nil { // as after the first page
				b.Fatal(err)
			}
			b.ReportAllocs()
			for b.Loop() {
				if j, err := s.Last("app3"); j == nil || err != nil {
					b.Fatal(j, err)
				}
			}
		})
	}
}
