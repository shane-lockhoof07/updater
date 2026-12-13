# updater

Puts a working **Update** button in self-hosted apps. An app asks the updater to
install its newest GitHub release; the updater backs the app up, changes its images,
watches it, and puts the old version back if the new one doesn't stay healthy.

One updater serves all your apps. It has no web page: each app shows its own button.
The program, and what it creates in Kubernetes, is called `app-updater`.

**Status:** Kubernetes (made for single-node k3s) works. Docker Compose is planned.

## Before you install it

The updater can change the apps you enrol, and that is as powerful as it sounds:
**whoever controls it controls those apps and can read their secrets.** So:

- it gets rights only in the namespaces you enrol, through a Role you apply yourself;
- an app has its own token, which can do one thing: install that app's newest official
  release. A caller can't name an image, a repository, a command or a namespace;
- never publish it. The network policy admits enrolled namespaces only;
- you trust whoever can publish releases in the app's GitHub repository. That person
  can run code in your app.

## What an update does

1. **Checks** that the app isn't on hold and that the release needs no manual steps.
2. **Records** the exact images that run now, by digest. Without them it stops.
3. **Backs up** with the app's own backup job. If that fails, it stops.
4. **Changes the images** of the Deployments (init containers too) and CronJobs.
5. **Watches**: up to 5 minutes to start, then 5 minutes without a restart or an
   unready pod, then the health URL if there is one.
6. If anything is wrong, **puts the old images back** and the app **on hold** until you
   release it: `kubectl -n app-updater exec deploy/app-updater -- /app-updater release-hold APP`

**The database is not rolled back**: that would lose what was written since. The
backup from step 3 is there if you need it, and an app's migrations should leave its
previous version working.

Every step is written down first, so an updater that is killed half-way finishes the
job, or undoes it, when it is back.

## Install

1. Make a token for each app: `docker run --rm ghcr.io/shane-lockhoof07/updater new-token`.
   The app gets the token, the config gets the hash.
2. Write `config.json`:

   ```json
   {
     "apps": [{
       "name": "demo",
       "repo": "owner/demo",
       "images": { "demo": "ghcr.io/owner/demo" },
       "token_sha256": "...",
       "kubernetes": {
         "namespace": "demo",
         "deployments": ["demo"],
         "cronjobs": [],
         "backup_cronjob": "db-backup"
       }
     }]
   }
   ```

3. Copy `deploy/k8s/enroll-example.yaml` once per app and put in its names. It holds the
   Role, so it decides what the updater may touch.
4. Put it all in a folder of your own, with this `kustomization.yaml`:

   ```yaml
   apiVersion: kustomize.config.k8s.io/v1beta1
   kind: Kustomization
   resources:
     - https://github.com/shane-lockhoof07/updater//deploy/k8s/base?ref=v0.1.0
     - enroll-demo.yaml
   images:
     - name: ghcr.io/shane-lockhoof07/updater
       newTag: v0.1.0
   configMapGenerator:
     - name: app-updater
       namespace: app-updater
       files: [config.json]
   ```

5. Apply it, and let the app's namespace call the updater:

   ```sh
   kubectl apply -k .
   kubectl label namespace demo app-updater/enrolled=true
   kubectl -n app-updater logs deploy/app-updater
   ```

   After a change to `config.json`, apply again: the updater restarts with it.

To update the updater itself, change both versions above and apply.

The app must run a released version, e.g. `ghcr.io/owner/demo:v1.2.0`. With `:latest`
the updater can't tell what is running, and says so.

More settings per app: `health` (a URL; it needs a network policy of its own),
`rollout_timeout`, `watch`, `rollback_watch`, `backup_timeout`, `no_backup` (if there is
nothing to back up), `automation` (see below). At the top: `check_every` (default `1h`),
`github_api`, `automation_token_sha256`.

## What an app provides

- **Releases** named `v1.2.3` with public images and an `update.json` attached:

  ```json
  { "version": "v1.2.0", "previous": "v1.1.0",
    "images": { "demo": "ghcr.io/owner/demo@sha256:..." },
    "manual_steps": false, "schema_change": true }
  ```

  `manual_steps` means that more than the image changed (manifests, settings): the
  updater then refuses, and the app should link to the release notes. It also refuses if
  `update.json` is missing. [capture](https://github.com/shane-lockhoof07/capture) has a
  release workflow that works this out.
- **A backup CronJob** that honours `BACKUP_TAG` (e.g. `pre-v1.2.0`) in the file name, so
  that a backup before an update doesn't replace the nightly one.

## API

`Authorization: Bearer <token>`. Errors are `{"error": "for people", "code": "for-programs"}`.

| Call | Does |
|---|---|
| `GET /v1/app` | running and newest version, whether the button works and why not, the last job |
| `POST /v1/app/update` `{"to":"v1.2.0"}` | starts the update the person saw; 409 if that isn't the newest |
| `GET /v1/jobs/{id}` | phase, outcome, reasons, what a rollback did |
| `GET /v1/holds` | holds |

For an unattended job with the automation token, for apps with `"automation": true`:

| Call | Does |
|---|---|
| `GET /v1/apps/{name}` | as `/v1/app` |
| `POST /v1/apps/{name}/update` | also takes `pr`, `merge_sha` and `not_after` (don't start later than this) |
| `PUT /v1/apps/{name}/hold/revert-pr` `{"revert_pr":"..."}` | adds a link to an existing hold |

Outcomes: `deployed`, `rolled-back`, `rollback-failed`, `held`, `deferred`, `error` (stopped
before changing anything). GitHub is asked at most every 30 seconds, so right after a
release a 409 `not-latest` is worth a second try.

## Development

```sh
go test ./...       # no dependencies outside the standard library
bash test/e2e.sh    # real updates on a throwaway k3s; needs Docker, about 7 minutes
```

## License

MIT
