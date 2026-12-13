// Package kube updates an app on Kubernetes (made for single-node k3s) through
// the API server, with the pod's own service account. It only uses what the
// example Role allows: read pods, read and patch the named Deployments and
// CronJobs, create and read Jobs.
package kube

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"sort"
	"strings"
	"time"

	"app-updater/internal/config"
	"app-updater/internal/engine"
	"app-updater/internal/release"
)

const saDir = "/var/run/secrets/kubernetes.io/serviceaccount/"

type Client struct {
	Base  string
	HTTP  *http.Client
	Token func() (string, error)
}

// InCluster uses the service account mounted into the pod.
func InCluster() (*Client, error) {
	host, port := os.Getenv("KUBERNETES_SERVICE_HOST"), os.Getenv("KUBERNETES_SERVICE_PORT")
	if host == "" || port == "" {
		return nil, errors.New("not running in a Kubernetes pod")
	}
	ca, err := os.ReadFile(saDir + "ca.crt")
	if err != nil {
		return nil, err
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(ca) {
		return nil, errors.New("no certificates in the service account's ca.crt")
	}
	return &Client{
		Base: "https://" + net.JoinHostPort(host, port),
		HTTP: &http.Client{Timeout: 30 * time.Second, Transport: &http.Transport{
			TLSClientConfig: &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12}, IdleConnTimeout: time.Minute}},
		// Read each time: Kubernetes replaces it while we run.
		Token: func() (string, error) {
			b, err := os.ReadFile(saDir + "token")
			return strings.TrimSpace(string(b)), err
		},
	}, nil
}

type apiError struct {
	code int
	msg  string
}

func (e *apiError) Error() string { return fmt.Sprintf("Kubernetes: %s (%d)", e.msg, e.code) }

func isCode(err error, code int) bool {
	var a *apiError
	return errors.As(err, &a) && a.code == code
}

func (c *Client) do(ctx context.Context, method, path, contentType string, body, out any) error {
	var r io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return err
		}
		r = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.Base+path, r)
	if err != nil {
		return err
	}
	tok, err := c.Token()
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+tok)
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(io.LimitReader(resp.Body, 32<<20))
	if err != nil {
		return err
	}
	if resp.StatusCode/100 != 2 {
		var s struct {
			Message string `json:"message"`
		}
		json.Unmarshal(b, &s)
		if s.Message == "" {
			s.Message = resp.Status
		}
		return &apiError{resp.StatusCode, s.Message}
	}
	if out == nil {
		return nil
	}
	return json.Unmarshal(b, out)
}

// ---- the parts of the objects we read ---------------------------------------

type container struct {
	Name  string `json:"name"`
	Image string `json:"image"`
}

type podSpec struct {
	Init       []container `json:"initContainers"`
	Containers []container `json:"containers"`
}

type podTemplate struct {
	Spec podSpec `json:"spec"`
}

type deployment struct {
	Metadata struct {
		Generation int64 `json:"generation"`
	} `json:"metadata"`
	Spec struct {
		Replicas *int `json:"replicas"`
		Selector struct {
			MatchLabels      map[string]string `json:"matchLabels"`
			MatchExpressions []any             `json:"matchExpressions"`
		} `json:"selector"`
		Template podTemplate `json:"template"`
	} `json:"spec"`
	Status struct {
		ObservedGeneration int64 `json:"observedGeneration"`
		Replicas           int   `json:"replicas"`
		UpdatedReplicas    int   `json:"updatedReplicas"`
		AvailableReplicas  int   `json:"availableReplicas"`
	} `json:"status"`
}

type containerStatus struct {
	Name         string `json:"name"`
	RestartCount int    `json:"restartCount"`
	ImageID      string `json:"imageID"`
	State        struct {
		Waiting *struct {
			Reason string `json:"reason"`
		} `json:"waiting"`
	} `json:"state"`
}

type pod struct {
	Metadata struct {
		Name     string `json:"name"`
		Deletion string `json:"deletionTimestamp"`
		Owners   []struct {
			Kind string `json:"kind"`
		} `json:"ownerReferences"`
	} `json:"metadata"`
	Spec   podSpec `json:"spec"`
	Status struct {
		Phase      string `json:"phase"`
		Conditions []struct {
			Type   string `json:"type"`
			Status string `json:"status"`
		} `json:"conditions"`
		Init       []containerStatus `json:"initContainerStatuses"`
		Containers []containerStatus `json:"containerStatuses"`
	} `json:"status"`
}

func (p *pod) ready() bool {
	for _, c := range p.Status.Conditions {
		if c.Type == "Ready" {
			return c.Status == "True"
		}
	}
	return false
}

func (p *pod) statuses() []containerStatus {
	return append(append([]containerStatus{}, p.Status.Init...), p.Status.Containers...)
}

// ---- one app ----------------------------------------------------------------

type App struct {
	C   *Client
	App *config.App
}

var _ engine.Backend = (*App)(nil)

func (a *App) path(kind, name string) string {
	group := "/apis/batch/v1"
	if kind == "deployments" {
		group = "/apis/apps/v1"
	}
	p := group + "/namespaces/" + a.App.Kubernetes.Namespace + "/" + kind
	if name != "" {
		p += "/" + name
	}
	return p
}

func (a *App) ours(image string) bool {
	repo := release.ParseImage(image).Repo
	for _, r := range a.App.Images {
		if r == repo {
			return true
		}
	}
	return false
}

// place is one of the app's containers, and where it is in its object.
type place struct {
	key   string // deployment/NAME/CONTAINER or cronjob/NAME/CONTAINER
	obj   string // API path of the object
	ptr   string // JSON pointer to the container
	name  string
	image string
	cron  bool
}

func (a *App) places(ctx context.Context) ([]place, error) {
	var out []place
	add := func(kind, name, obj, root string, s podSpec) error {
		n := len(out)
		for list, cs := range map[string][]container{"initContainers": s.Init, "containers": s.Containers} {
			for i, c := range cs {
				if a.ours(c.Image) {
					out = append(out, place{key: kind + "/" + name + "/" + c.Name, obj: obj, cron: kind == "cronjob",
						ptr: fmt.Sprintf("%s/%s/%d", root, list, i), name: c.Name, image: c.Image})
				}
			}
		}
		if len(out) == n {
			return engine.Permanent{Err: fmt.Errorf("%s %s doesn't use any of the app's images", kind, name)}
		}
		return nil
	}
	for _, n := range a.App.Kubernetes.Deployments {
		var d deployment
		obj := a.path("deployments", n)
		if err := a.C.do(ctx, "GET", obj, "", nil, &d); err != nil {
			return nil, err
		}
		if err := add("deployment", n, obj, "/spec/template/spec", d.Spec.Template.Spec); err != nil {
			return nil, err
		}
	}
	for _, n := range a.App.Kubernetes.CronJobs {
		var c struct {
			Spec struct {
				JobTemplate struct {
					Spec struct {
						Template podTemplate `json:"template"`
					} `json:"spec"`
				} `json:"jobTemplate"`
			} `json:"spec"`
		}
		obj := a.path("cronjobs", n)
		if err := a.C.do(ctx, "GET", obj, "", nil, &c); err != nil {
			return nil, err
		}
		if err := add("cronjob", n, obj, "/spec/jobTemplate/spec/template/spec", c.Spec.JobTemplate.Spec.Template.Spec); err != nil {
			return nil, err
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].key < out[j].key })
	return out, nil
}

func (a *App) Containers(ctx context.Context) (map[string]string, error) {
	ps, err := a.places(ctx)
	if err != nil {
		return nil, err
	}
	out := map[string]string{}
	for _, p := range ps {
		out[p.key] = p.image
	}
	return out, nil
}

// pods of one Deployment that aren't on their way out.
func (a *App) pods(ctx context.Context, dep string) ([]pod, error) {
	var d deployment
	if err := a.C.do(ctx, "GET", a.path("deployments", dep), "", nil, &d); err != nil {
		return nil, err
	}
	if len(d.Spec.Selector.MatchLabels) == 0 || len(d.Spec.Selector.MatchExpressions) > 0 {
		return nil, engine.Permanent{Err: fmt.Errorf("deployment %s: only matchLabels selectors are supported", dep)}
	}
	var sel []string
	for k, v := range d.Spec.Selector.MatchLabels {
		sel = append(sel, k+"="+v)
	}
	sort.Strings(sel)
	var l struct {
		Items []pod `json:"items"`
	}
	q := url.Values{"labelSelector": {strings.Join(sel, ",")}}
	if err := a.C.do(ctx, "GET", "/api/v1/namespaces/"+a.App.Kubernetes.Namespace+"/pods?"+q.Encode(), "", nil, &l); err != nil {
		return nil, err
	}
	var out []pod
	for _, p := range l.Items {
		if p.Metadata.Deletion != "" {
			continue
		}
		for _, o := range p.Metadata.Owners {
			if o.Kind == "ReplicaSet" { // not a Job that shares the labels
				out = append(out, p)
				break
			}
		}
	}
	return out, nil
}

func (a *App) Running(ctx context.Context) (map[string]string, error) {
	ps, err := a.places(ctx)
	if err != nil {
		return nil, err
	}
	// What the ready pods run, per container; and per repository, for
	// CronJobs, which have no pod to look at.
	perKey, perRepo := map[string]string{}, map[string]string{}
	for _, dep := range a.App.Kubernetes.Deployments {
		pods, err := a.pods(ctx, dep)
		if err != nil {
			return nil, err
		}
		if len(pods) == 0 {
			return nil, fmt.Errorf("deployment %s has no pods", dep)
		}
		for _, p := range pods {
			if !p.ready() {
				return nil, fmt.Errorf("pod %s isn't healthy", p.Metadata.Name)
			}
			for _, s := range p.statuses() {
				id := s.ImageID
				if i := strings.Index(id, "://"); i >= 0 {
					id = id[i+3:]
				}
				img := release.ParseImage(id)
				if img.Repo == "" || !release.ValidDigest(img.Digest) {
					continue
				}
				key := "deployment/" + dep + "/" + s.Name
				if old := perKey[key]; old != "" && old != img.Digest {
					return nil, fmt.Errorf("the pods of %s run different images", dep)
				}
				perKey[key], perRepo[img.Repo] = img.Digest, img.Digest
			}
		}
	}
	out := map[string]string{}
	for _, p := range ps {
		img := release.ParseImage(p.image)
		if img.Digest == "" && p.cron {
			img.Digest = perRepo[img.Repo]
		} else if img.Digest == "" {
			img.Digest = perKey[p.key]
		}
		if !release.ValidDigest(img.Digest) {
			return nil, fmt.Errorf("can't tell which exact image %s runs", p.key)
		}
		out[p.key] = img.String()
	}
	return out, nil
}

type patchOp struct {
	Op    string `json:"op"`
	Path  string `json:"path"`
	Value string `json:"value"`
}

func (a *App) SetImages(ctx context.Context, want, expect map[string]string) error {
	ps, err := a.places(ctx)
	if err != nil {
		return err
	}
	patches := map[string][]patchOp{}
	var order []string
	found := map[string]bool{}
	for _, p := range ps {
		w := want[p.key]
		found[p.key] = true
		if w == "" {
			return engine.Permanent{Err: fmt.Errorf("%s wasn't there when the update began", p.key)}
		}
		if p.image == w {
			continue
		}
		if expect != nil && p.image != expect[p.key] {
			return engine.Permanent{Err: fmt.Errorf("%s was changed by someone else (%s)", p.key, p.image)}
		}
		if patches[p.obj] == nil {
			order = append(order, p.obj)
		}
		// The tests make the API server refuse the patch if the object changed
		// since we read it.
		patches[p.obj] = append(patches[p.obj],
			patchOp{"test", p.ptr + "/name", p.name},
			patchOp{"test", p.ptr + "/image", p.image},
			patchOp{"replace", p.ptr + "/image", w})
	}
	for k := range want {
		if !found[k] {
			return engine.Permanent{Err: fmt.Errorf("%s is gone", k)}
		}
	}
	for _, obj := range order {
		if err := a.C.do(ctx, "PATCH", obj, "application/json-patch+json", patches[obj], nil); err != nil {
			return err
		}
	}
	return nil
}

// Restarts after which a new pod is given up on before the time is over.
const hopeless = 4

func (a *App) RolledOut(ctx context.Context) (bool, string, error) {
	all := true
	for _, n := range a.App.Kubernetes.Deployments {
		var d deployment
		if err := a.C.do(ctx, "GET", a.path("deployments", n), "", nil, &d); err != nil {
			return false, "", err
		}
		want := 1
		if d.Spec.Replicas != nil {
			want = *d.Spec.Replicas
		}
		if want == 0 {
			return false, "deployment " + n + " is scaled to 0", nil
		}
		s := d.Status
		if s.ObservedGeneration < d.Metadata.Generation {
			all = false // the numbers are still about the old version
			continue
		}
		if s.UpdatedReplicas == want && s.Replicas == want && s.AvailableReplicas == want {
			continue
		}
		all = false
		pods, err := a.pods(ctx, n)
		if err != nil {
			return false, "", err
		}
		for _, p := range pods {
			if !sameImages(p.Spec, d.Spec.Template.Spec) {
				continue // the version being replaced
			}
			if i := instance(p); i.Restarts >= hopeless {
				return false, fmt.Sprintf("%s restarted %d times", i.Name, i.Restarts), nil
			}
		}
	}
	return all, "", nil
}

func sameImages(p, tmpl podSpec) bool {
	m := map[string]string{}
	for _, c := range append(append([]container{}, p.Init...), p.Containers...) {
		m[c.Name] = c.Image
	}
	for _, c := range append(append([]container{}, tmpl.Init...), tmpl.Containers...) {
		if m[c.Name] != c.Image {
			return false
		}
	}
	return true
}

func instance(p pod) engine.Instance {
	i := engine.Instance{Name: "pod " + p.Metadata.Name, Ready: p.ready() && p.Status.Phase == "Running", State: p.Status.Phase}
	for _, c := range p.statuses() {
		i.Restarts += c.RestartCount
		// A failing init container says more than the ones waiting for it.
		if w := c.State.Waiting; w != nil && (i.Waiting == "" || i.Waiting == "PodInitializing") {
			i.Waiting = w.Reason
		}
	}
	return i
}

func (a *App) Instances(ctx context.Context) ([]engine.Instance, error) {
	var out []engine.Instance
	for _, dep := range a.App.Kubernetes.Deployments {
		pods, err := a.pods(ctx, dep)
		if err != nil {
			return nil, err
		}
		if len(pods) == 0 {
			out = append(out, engine.Instance{Name: "deployment " + dep, State: "no pods"})
		}
		for _, p := range pods {
			out = append(out, instance(p))
		}
	}
	return out, nil
}

// Backup copies the backup CronJob's template into a Job and waits for it.
func (a *App) Backup(ctx context.Context, id, tag string) error {
	name := "update-backup-" + id
	job, err := a.backupJob(ctx, name, tag)
	if err != nil {
		return err
	}
	err = a.C.do(ctx, "POST", a.path("jobs", ""), "application/json", job, nil)
	if err != nil && !isCode(err, 409) { // 409: made before the updater restarted
		return err
	}
	for {
		var j struct {
			Status struct {
				Conditions []struct {
					Type    string `json:"type"`
					Status  string `json:"status"`
					Message string `json:"message"`
				} `json:"conditions"`
			} `json:"status"`
		}
		if err := a.C.do(ctx, "GET", a.path("jobs", name), "", nil, &j); isCode(err, 404) {
			return fmt.Errorf("job %s is gone", name)
		} // any other error: look again
		for _, c := range j.Status.Conditions {
			if c.Status != "True" {
				continue
			}
			switch c.Type {
			case "Complete":
				return nil
			case "Failed":
				return fmt.Errorf("job %s: %s", name, c.Message)
			}
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("job %s didn't finish in time", name)
		case <-time.After(2 * time.Second):
		}
	}
}

func (a *App) backupJob(ctx context.Context, name, tag string) (map[string]any, error) {
	// Kept as it is, apart from our changes: a field we don't know must not
	// get lost.
	cron := a.App.Kubernetes.BackupCronJob
	var cj struct {
		Spec struct {
			JobTemplate struct {
				Metadata struct {
					Labels map[string]string `json:"labels"`
				} `json:"metadata"`
				Spec map[string]any `json:"spec"`
			} `json:"jobTemplate"`
		} `json:"spec"`
	}
	if err := a.C.do(ctx, "GET", a.path("cronjobs", cron), "", nil, &cj); err != nil {
		return nil, err
	}
	spec := cj.Spec.JobTemplate.Spec
	tmpl, _ := spec["template"].(map[string]any)
	ps, _ := tmpl["spec"].(map[string]any)
	cs, _ := ps["containers"].([]any)
	if len(cs) == 0 {
		return nil, fmt.Errorf("cronjob %s has no containers", cron)
	}
	for _, c := range cs {
		m, ok := c.(map[string]any)
		if !ok {
			return nil, fmt.Errorf("cronjob %s: unreadable container", cron)
		}
		var env []any
		old, _ := m["env"].([]any)
		for _, e := range old {
			if v, ok := e.(map[string]any); !ok || v["name"] != "BACKUP_TAG" {
				env = append(env, e)
			}
		}
		m["env"] = append(env, map[string]any{"name": "BACKUP_TAG", "value": tag})
	}
	spec["activeDeadlineSeconds"] = int(time.Duration(a.App.BackupTimeout).Seconds())
	spec["ttlSecondsAfterFinished"] = 7 * 24 * 3600
	labels := map[string]string{}
	for k, v := range cj.Spec.JobTemplate.Metadata.Labels {
		labels[k] = v
	}
	labels["app.kubernetes.io/managed-by"] = "app-updater"
	return map[string]any{
		"apiVersion": "batch/v1", "kind": "Job",
		"metadata": map[string]any{"name": name, "namespace": a.App.Kubernetes.Namespace, "labels": labels},
		"spec":     spec,
	}, nil
}
