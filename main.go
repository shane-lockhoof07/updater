// app-updater updates self-hosted apps to their newest GitHub release, when an
// app's own Update button (or a scheduled job) asks for it.
package main

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"app-updater/internal/api"
	"app-updater/internal/config"
	"app-updater/internal/engine"
	"app-updater/internal/kube"
	"app-updater/internal/release"
	"app-updater/internal/store"
)

var version = "dev" // set by the release build

const usage = `app-updater serve               run the service
app-updater check-config        read the config and say what is wrong with it
app-updater new-token           make a token for an app, and its hash for the config
app-updater holds               list the apps on hold
app-updater hold APP REASON     stop updates of an app
app-updater release-hold APP    allow updates again
app-updater version

Environment: UPDATER_CONFIG (/config/config.json), UPDATER_DATA (/data),
UPDATER_LISTEN (:8080), GITHUB_TOKEN (optional, raises GitHub's request limit)
`

func env(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, "app-updater:", err)
		os.Exit(1)
	}
}

func run(args []string) error {
	cmd := ""
	if len(args) > 0 {
		cmd = args[0]
	}
	switch {
	case cmd == "version":
		fmt.Println(version)
		return nil
	case cmd == "new-token":
		b := make([]byte, 32)
		rand.Read(b)
		t := hex.EncodeToString(b)
		fmt.Printf("token (for the app, keep it secret): %s\ntoken_sha256 (for the config):       %x\n", t, sha256.Sum256([]byte(t)))
		return nil
	case cmd == "serve", cmd == "check-config", cmd == "holds",
		cmd == "hold" && len(args) >= 3, cmd == "release-hold" && len(args) == 2:
	default:
		fmt.Fprint(os.Stderr, usage)
		return errors.New("unknown command")
	}

	c, err := config.Load(env("UPDATER_CONFIG", "/config/config.json"))
	if err != nil {
		return err
	}
	if cmd == "check-config" {
		fmt.Printf("ok: %d app(s)\n", len(c.Apps))
		return nil
	}
	if strings.HasSuffix(cmd, "hold") && c.App(args[1]) == nil {
		return fmt.Errorf("no app %q in the config", args[1])
	}
	s, err := store.Open(env("UPDATER_DATA", "/data"))
	if err != nil {
		return err
	}
	switch cmd {
	case "holds":
		for _, a := range c.Apps {
			h, err := s.Hold(a.Name)
			if err != nil {
				return err
			}
			if h != nil {
				fmt.Printf("%s since %s: %s\n", h.App, h.Since.Format(time.RFC3339), h.Reason)
			}
		}
		return nil
	case "hold":
		return s.SetHold(&store.Hold{App: args[1], Since: time.Now().UTC(), Reason: strings.Join(args[2:], " ")})
	case "release-hold":
		was, err := s.ReleaseHold(args[1])
		if err == nil && !was {
			fmt.Println(args[1], "wasn't on hold")
		}
		return err
	}
	return serve(c, s)
}

func serve(c *config.Config, s *store.Store) error {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, os.Interrupt)
	defer stop()
	k, err := kube.InCluster()
	if err != nil {
		return err
	}
	b := map[string]engine.Backend{}
	for _, a := range c.Apps {
		b[a.Name] = &kube.App{C: k, App: a}
	}
	e := engine.New(s, release.NewClient(c.GitHubAPI, os.Getenv("GITHUB_TOKEN")), c.Apps, b, time.Duration(c.CheckEvery))
	srv := &http.Server{
		Addr:        env("UPDATER_LISTEN", ":8080"),
		Handler:     (&api.Server{Engine: e, Config: c, Version: version}).Handler(),
		ReadTimeout: 15 * time.Second, WriteTimeout: 2 * time.Minute, IdleTimeout: 2 * time.Minute,
	}
	log.Printf("app-updater %s: %d app(s), listening on %s", version, len(c.Apps), srv.Addr)
	failed := make(chan error, 1)
	go func() { failed <- srv.ListenAndServe() }()
	worker := make(chan struct{})
	go func() { e.Run(ctx); close(worker) }()
	select {
	case err = <-failed:
		stop()
	case <-ctx.Done():
		sctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		srv.Shutdown(sctx)
	}
	<-worker // a running job keeps its phase, to be resumed
	return err
}
