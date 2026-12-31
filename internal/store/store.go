// Package store keeps jobs and holds as small JSON files, so that a restarted
// updater knows what it was doing and a person can read what happened.
package store

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"sync"
	"time"
)

// Phases of a job. From Changing on, only a healthy app or a rollback ends it.
const (
	Queued      = "queued"
	BackingUp   = "backing-up"
	Changing    = "changing"
	Watching    = "watching"
	RollingBack = "rolling-back"
	Done        = "done"
)

// Outcomes of a finished job.
const (
	Deployed       = "deployed"
	RolledBack     = "rolled-back"
	RollbackFailed = "rollback-failed"
	Held           = "held"
	Deferred       = "deferred"
	Error          = "error" // stopped before anything was changed
)

type Job struct {
	ID        string            `json:"id"`
	App       string            `json:"app"`
	From      string            `json:"from"`
	To        string            `json:"to"`
	Automated bool              `json:"automated,omitempty"`
	PR        string            `json:"pr,omitempty"`
	MergeSHA  string            `json:"merge_sha,omitempty"`
	NotAfter  *time.Time        `json:"not_after,omitempty"`
	Images    map[string]string `json:"images"` // repository -> image to run
	Phase     string            `json:"phase"`
	Outcome   string            `json:"outcome,omitempty"`
	Reasons   []string          `json:"reasons,omitempty"`
	Rollback  []string          `json:"rollback,omitempty"` // what the rollback did
	// Before: container -> the exact image that ran. Written before the first
	// change; the way back.
	Before   map[string]string `json:"images_before,omitempty"`
	Restarts map[string]int    `json:"restarts,omitempty"` // pod -> restarts when the watch began
	Created  time.Time         `json:"created"`
	Started  *time.Time        `json:"started,omitempty"`
	Finished *time.Time        `json:"finished,omitempty"`
}

type Hold struct {
	App    string    `json:"app"`
	Since  time.Time `json:"since"`
	PR     string    `json:"pr,omitempty"`
	Revert string    `json:"revert_pr,omitempty"`
	Reason string    `json:"reason"`
}

type Store struct {
	dir string

	mu   sync.Mutex
	done map[string]kept // finished jobs already read, by file name
}

// kept is a finished job, and what its file looked like when it was read.
type kept struct {
	mod  time.Time
	size int64
	job  *Job
}

const keepJobs = 20 // per app

var idRE = regexp.MustCompile(`^[0-9]{8}t[0-9]{6}-[0-9a-f]{8}$`)

func Open(dir string) (*Store, error) {
	for _, d := range []string{"jobs", "holds"} {
		if err := os.MkdirAll(filepath.Join(dir, d), 0o700); err != nil {
			return nil, err
		}
	}
	return &Store{dir: dir, done: map[string]kept{}}, nil
}

// write replaces the file in one step: a crash leaves the old or the new one.
func (s *Store) write(path string, v any) error {
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	f, err := os.CreateTemp(filepath.Dir(path), ".tmp-")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	_, err = f.Write(append(b, '\n'))
	if err == nil {
		err = f.Sync()
	}
	if e := f.Close(); err == nil {
		err = e
	}
	if err != nil {
		return err
	}
	return os.Rename(f.Name(), path)
}

func read[T any](path string) (*T, error) {
	b, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	v := new(T)
	if err := json.Unmarshal(b, v); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return v, nil
}

func (s *Store) jobPath(id string) string { return filepath.Join(s.dir, "jobs", id+".json") }

func (s *Store) SaveJob(j *Job) error { return s.write(s.jobPath(j.ID), j) }

// Job returns nil if there is none with that id.
func (s *Store) Job(id string) (*Job, error) {
	if !idRE.MatchString(id) {
		return nil, nil
	}
	return read[Job](s.jobPath(id))
}

// Jobs returns every job, oldest first. Finished ones are shared between
// callers and must not be changed. A finished job is read again only if its
// file changed; one that isn't finished is read each time.
func (s *Store) Jobs() ([]*Job, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	dir := filepath.Join(s.dir, "jobs")
	files, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	var out []*Job
	there := map[string]bool{}
	for _, f := range files {
		name := f.Name()
		if filepath.Ext(name) != ".json" {
			continue
		}
		// Before reading: if the file is replaced in between, it won't match
		// next time.
		fi, err := f.Info()
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, err
		}
		there[name] = true
		if k, ok := s.done[name]; ok && k.size == fi.Size() && k.mod.Equal(fi.ModTime()) {
			out = append(out, k.job)
			continue
		}
		delete(s.done, name)
		j, err := read[Job](filepath.Join(dir, name))
		if err != nil {
			return nil, err // a job we can't read may be half done: don't guess
		}
		if j == nil {
			continue
		}
		if j.Phase == Done {
			s.done[name] = kept{fi.ModTime(), fi.Size(), j}
		}
		out = append(out, j)
	}
	for name := range s.done {
		if !there[name] {
			delete(s.done, name)
		}
	}
	sort.SliceStable(out, func(i, k int) bool { return out[i].Created.Before(out[k].Created) })
	return out, nil
}

// Last returns the app's newest job, or nil.
func (s *Store) Last(app string) (*Job, error) {
	jobs, err := s.Jobs()
	if err != nil {
		return nil, err
	}
	for i := len(jobs) - 1; i >= 0; i-- {
		if jobs[i].App == app {
			return jobs[i], nil
		}
	}
	return nil, nil
}

// Prune drops the app's oldest finished jobs.
func (s *Store) Prune(app string) {
	jobs, err := s.Jobs()
	if err != nil {
		return
	}
	n := 0
	for i := len(jobs) - 1; i >= 0; i-- {
		if jobs[i].App != app || jobs[i].Phase != Done {
			continue
		}
		if n++; n > keepJobs {
			os.Remove(s.jobPath(jobs[i].ID))
		}
	}
}

func (s *Store) holdPath(app string) string { return filepath.Join(s.dir, "holds", app+".json") }

// Hold returns nil if the app isn't on hold. Read from disk each time: a
// person changes it with the command line while the service runs.
func (s *Store) Hold(app string) (*Hold, error) { return read[Hold](s.holdPath(app)) }

func (s *Store) SetHold(h *Hold) error { return s.write(s.holdPath(h.App), h) }

// ReleaseHold reports whether there was one.
func (s *Store) ReleaseHold(app string) (bool, error) {
	err := os.Remove(s.holdPath(app))
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	return err == nil, err
}
