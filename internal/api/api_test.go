package api

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"app-updater/internal/config"
	"app-updater/internal/engine"
	"app-updater/internal/release"
	"app-updater/internal/store"
)

type backend struct{ engine.Backend }

func (backend) Containers(context.Context) (map[string]string, error) {
	return map[string]string{"deployment/a/a": "ghcr.io/me/a:v1.0.0"}, nil
}

type noReleases struct{}

func (noReleases) List(context.Context, string) (*release.List, error) {
	return nil, errors.New("offline")
}
func (noReleases) Plan(context.Context, *config.App, *release.List, release.Version) (*release.Plan, error) {
	return nil, nil
}

func TestWhoMaySeeWhat(t *testing.T) {
	hash := func(s string) string { return fmt.Sprintf("%x", sha256.Sum256([]byte(s))) }
	entry := func(name string, auto bool) string {
		return fmt.Sprintf(`{"name":%q,"repo":"me/%s","images":{"x":"ghcr.io/me/%s"},"token_sha256":%q,"automation":%v,"no_backup":true,
			"kubernetes":{"namespace":%q,"deployments":["a"]}}`, name, name, name, hash("tok-"+name), auto, name)
	}
	c, err := config.Parse([]byte(`{"automation_token_sha256":"` + hash("tok-night") + `","apps":[` + entry("a", true) + "," + entry("b", false) + `]}`))
	if err != nil {
		t.Fatal(err)
	}
	s, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	const ja, jb = "20260101t000000-aaaaaaaa", "20260101t000000-bbbbbbbb"
	s.SaveJob(&store.Job{ID: ja, App: "a", Phase: store.Done})
	s.SaveJob(&store.Job{ID: jb, App: "b", Phase: store.Done})
	s.SetHold(&store.Hold{App: "a", Reason: "held-a"})
	s.SetHold(&store.Hold{App: "b", Reason: "held-b"})
	h := (&Server{Config: c, Engine: engine.New(s, noReleases{}, c.Apps, map[string]engine.Backend{"a": backend{}, "b": backend{}}, time.Hour)}).Handler()

	pr := `{"revert_pr":"https://github.com/me/a/pull/7"}`
	for _, x := range []struct {
		tok, method, path, body string
		code                    int
		has, hasNot             string
	}{
		{"", "GET", "/healthz", "", 200, "ok", ""},
		{"", "GET", "/v1/app", "", 401, "", ""},
		{"wrong", "GET", "/v1/app", "", 401, "", ""},
		{hash("tok-a"), "GET", "/v1/app", "", 401, "", ""}, // the hash is not the token
		{"tok-a", "GET", "/v1/app", "", 200, `"app":"a"`, ""},
		{"tok-a", "GET", "/v1/apps/a", "", 200, `"app":"a"`, ""},
		{"tok-a", "GET", "/v1/apps/b", "", 404, "", ""},
		{"tok-a", "GET", "/v1/jobs/" + ja, "", 200, ja, ""},
		{"tok-a", "GET", "/v1/jobs/" + jb, "", 404, "", ""},
		{"tok-a", "GET", "/v1/jobs/..%2F..%2Fholds%2Fb", "", 404, "", ""},
		{"tok-a", "GET", "/v1/holds", "", 200, "held-a", "held-b"},
		{"tok-a", "POST", "/v1/app/update", `{"to":"v1.1.0"}`, 409, `"code":"held"`, ""},
		{"tok-a", "POST", "/v1/app/update", `{"to":"v1.1.0","image":"evil"}`, 400, "", ""},
		{"tok-a", "POST", "/v1/apps/a/update", `{"to":"v1.1.0"}`, 404, "", ""},
		{"tok-a", "PUT", "/v1/apps/a/hold/revert-pr", pr, 404, "", ""},
		{"tok-night", "GET", "/v1/app", "", 404, "", ""},
		{"tok-night", "POST", "/v1/app/update", `{"to":"v1.1.0"}`, 404, "", ""},
		{"tok-night", "GET", "/v1/apps/a", "", 200, `"app":"a"`, ""},
		{"tok-night", "GET", "/v1/apps/b", "", 404, "", ""},
		{"tok-night", "GET", "/v1/jobs/" + jb, "", 404, "", ""},
		{"tok-night", "GET", "/v1/holds", "", 200, "held-a", "held-b"},
		{"tok-night", "POST", "/v1/apps/a/update", `{"to":"v1.1.0"}`, 409, "held", ""},
		{"tok-night", "POST", "/v1/apps/a/update", `{"to":"v1.1.0","pr":"https://evil.example/me/a/pull/7"}`, 400, "", ""},
		{"tok-night", "POST", "/v1/apps/b/update", `{"to":"v1.1.0"}`, 404, "", ""},
		{"tok-night", "PUT", "/v1/apps/a/hold/revert-pr", `{"revert_pr":"https://github.com/me/b/pull/7"}`, 400, "", ""},
		{"tok-night", "PUT", "/v1/apps/a/hold/revert-pr", pr, 200, "pull/7", ""},
		{"tok-night", "PUT", "/v1/apps/b/hold/revert-pr", pr, 404, "", ""},
	} {
		r := httptest.NewRequest(x.method, x.path, strings.NewReader(x.body))
		if x.tok != "" {
			r.Header.Set("Authorization", "Bearer "+x.tok)
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		b := w.Body.String()
		if w.Code != x.code || !strings.Contains(b, x.has) || x.hasNot != "" && strings.Contains(b, x.hasNot) {
			t.Errorf("%s %s %s: %d %s", x.tok, x.method, x.path, w.Code, b)
		}
	}
}
