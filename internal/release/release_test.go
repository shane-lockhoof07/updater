package release

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"app-updater/internal/config"
)

const digest = "sha256:2222222222222222222222222222222222222222222222222222222222222222"

func TestVersions(t *testing.T) {
	order := []string{"v0.9.9", "v1.0.0-rc.2", "v1.0.0-rc.10", "v1.0.0", "v1.0.1", "v1.2.0", "v1.10.0"}
	for i := range order {
		for k := range order {
			a, _ := ParseVersion(order[i])
			b, _ := ParseVersion(order[k])
			if a.Less(b) != (i < k) {
				t.Errorf("%s < %s = %v", a, b, a.Less(b))
			}
		}
	}
	for _, s := range []string{"", "latest", "1.0.0", "v1.0", "v01.0.0", "v1.0.0+x", "v1.0.0 "} {
		if _, ok := ParseVersion(s); ok {
			t.Errorf("%q accepted", s)
		}
	}
}

func TestParseImage(t *testing.T) {
	for _, s := range []string{"localhost:32000/a:latest", "localhost:32000/a", "ghcr.io/x/a:v1.0.0@" + digest, "ghcr.io/x/a@" + digest} {
		if got := ParseImage(s).String(); got != s {
			t.Errorf("%s -> %s", s, got)
		}
	}
	if i := ParseImage("localhost:32000/a"); i.Repo != "localhost:32000/a" || i.Tag != "" {
		t.Error(i)
	}
}

func TestPlan(t *testing.T) {
	info := func(v, image string, manual, schema bool) string {
		return fmt.Sprintf(`{"version":%q,"images":{"app":%q},"manual_steps":%v,"schema_change":%v}`, v, image, manual, schema)
	}
	good := "ghcr.io/me/app@" + digest
	assets := map[string]string{
		"1": info("v1.1.0", good, false, true),
		"2": info("v1.2.0", good, true, false),
		"3": info("v1.3.0", good, false, false),
		"4": info("v1.4.0", "ghcr.io/evil/app@"+digest, false, false),
		"5": info("v9.0.0", good, false, false),
		"6": `{"version":"v1.4.0","images":{"app":"` + good + `"}}`,
	}
	rel := func(tag, asset, extra string) string {
		a := ""
		if asset != "" {
			a = `{"id":` + asset + `,"name":"update.json"}`
		}
		return fmt.Sprintf(`{"tag_name":%q,"html_url":"https://github.com/me/app/releases/tag/%s","assets":[%s]%s}`, tag, tag, a, extra)
	}
	base := []string{rel("v1.3.0", "3", ""), rel("v1.1.0", "1", ""), rel("v1.2.0", "2", ""), rel("v1.0.0", "", ""),
		rel("v3.0.0", "", `,"draft":true`), rel("v2.0.0", "", `,"prerelease":true`), rel("v2.0.0-rc.1", "", ""), rel("nightly", "", "")}
	for name, c := range map[string]struct {
		more           []string
		from           string
		to             string
		manual, schema bool
		err            string
	}{
		"next":               {nil, "v1.2.0", "v1.3.0", false, false, ""},
		"skips manual":       {nil, "v1.1.0", "v1.3.0", true, false, ""},
		"skips both":         {nil, "v1.0.0", "v1.3.0", true, true, ""},
		"newest":             {nil, "v1.3.0", "", false, false, ""},
		"newer":              {nil, "v1.5.0", "", false, false, ""},
		"someone else's":     {[]string{rel("v1.4.0", "4", "")}, "v1.3.0", "", false, false, "is not ghcr.io/me/app@"},
		"wrong version":      {[]string{rel("v1.4.0", "5", "")}, "v1.3.0", "", false, false, "says it is"},
		"no update.json":     {[]string{rel("v1.4.0", "", "")}, "v1.3.0", "v1.4.0", true, false, ""},
		"flags not included": {[]string{rel("v1.4.0", "6", "")}, "v1.3.0", "v1.4.0", true, false, ""},
	} {
		t.Run(name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if id, ok := strings.CutPrefix(r.URL.Path, "/repos/me/app/releases/assets/"); ok && r.Header.Get("Accept") == "application/octet-stream" {
					fmt.Fprint(w, assets[id])
				} else if r.URL.Path == "/repos/me/app/releases" {
					fmt.Fprint(w, "["+strings.Join(append(c.more, base...), ",")+"]")
				} else {
					http.NotFound(w, r)
				}
			}))
			defer srv.Close()
			cl := NewClient(srv.URL, "")
			l, err := cl.List(context.Background(), "me/app")
			if err != nil {
				t.Fatal(err)
			}
			from, _ := ParseVersion(c.from)
			p, err := cl.Plan(context.Background(), &config.App{Repo: "me/app", Images: map[string]string{"app": "ghcr.io/me/app"}}, l, from)
			if c.err != "" {
				if err == nil || !strings.Contains(err.Error(), c.err) {
					t.Fatalf("error %v", err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if p == nil {
				if c.to != "" {
					t.Fatal("no plan")
				}
				return
			}
			if p.To != c.to || p.ManualSteps != c.manual || p.SchemaChange != c.schema {
				t.Errorf("%+v", p)
			}
			if !p.ManualSteps && p.Images["ghcr.io/me/app"] != "ghcr.io/me/app:"+c.to+"@"+digest {
				t.Error(p.Images)
			}
		})
	}
}

func TestRateLimitMessage(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-RateLimit-Remaining", "0")
		w.WriteHeader(403)
	}))
	defer srv.Close()
	if _, err := NewClient(srv.URL, "").List(context.Background(), "me/app"); err == nil || !strings.Contains(err.Error(), "limit") {
		t.Error(err)
	}
}
