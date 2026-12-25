# deploy-tool

A Go package for deploying Go services from your own machine to a server over SSH. It tests and builds one pushed commit, uploads the binaries and config files, restarts the systemd services and checks them. The server needs no git access and no Go toolchain.

A project keeps a small `cmd/deploy` with its settings and its own checks. What can be the same in every project is fixed or has a default. Messages are in Traditional Chinese.

## Add it to a project

```sh
go get github.com/Genesic/deploy-tool@<version>
```

`cmd/deploy/main.go`:

```go
package main

import (
	"errors"

	deploy "github.com/Genesic/deploy-tool"
)

func main() {
	deploy.Main(deploy.Config{
		Name:     "app-a",
		SSH:      "deploy@example.com",
		Binaries: []string{"cmd/web", "cmd/worker", "cmd/report"},
		Services: []deploy.Service{
			{Bin: "web", Port: 8101},
			{Bin: "worker", Port: 8102},
		},

		ConfigFiles: []string{"app.json"},
		EnvFiles:    []deploy.EnvFile{{Path: ".env", Keys: []string{"db_dsn", "jwt_secret"}}},
		Reminders: []deploy.Reminder{
			{Prefixes: []string{"nginx/"}, Text: "nginx changed: sudo nginx -t && sudo systemctl reload nginx"},
		},

		Check: func(s deploy.Server) error {
			out, err := s.Read("look for .env_local", "if test -e .env_local; then echo yes; fi")
			if err == nil && out != "" {
				err = errors.New(".env_local must not be on the server")
			}
			return err
		},
		Migration: &deploy.Migration{
			Env:    deploy.EnvFile{Path: ".env", Keys: []string{"db_dsn"}},
			Files:  func(src deploy.Source, _ []string) ([]deploy.File, error) { return src.Build("cmd/db-migrate") },
			Script: `./$dir/db-migrate`,
		},
	})
}
```

Every binary must use the `buildinfo` package, or the build is refused. It is how a deploy finds the commit of a file or a running process:

```go
import "github.com/Genesic/deploy-tool/buildinfo"

log.Printf("commit %s", buildinfo.Commit())
```

`Commit()` returns `""` when a deploy did not build the program, for example under `go run` or in a test. It is not an error.

The files a project needs:

```
cmd/deploy/main.go           the settings above
cmd/web/main.go              one directory for each of Binaries, see BinaryNames
systemd/install.sh           required
systemd/app-a-web.service    one for each service: <Name>-<Bin>, or its Unit
nginx/                       or set NoNginx if nginx is not there at all
docs/deploy.md               your own deploy document
```

`systemd/install.sh`, the same for every project. It installs every `.service` and `.timer` file beside it:

```sh
#!/bin/bash
# Runs as root on every deploy. It must not start or restart a service.
set -euo pipefail
cd "$(dirname "$0")"
shopt -s nullglob

changed=
for unit in *.service *.timer; do
  if ! cmp -s "$unit" "/etc/systemd/system/$unit"; then
    install -m 0644 "$unit" "/etc/systemd/system/$unit"
    changed=1
  fi
done
if [ -n "$changed" ]; then
  systemctl daemon-reload
fi
```

It never removes a unit. When one is gone from the repository, a person runs `sudo systemctl disable --now <unit>` on the server, deletes the file in `/etc/systemd/system` and runs `sudo systemctl daemon-reload`.

`systemd/app-a-web.service`:

```ini
[Unit]
Description=app-a web
After=network.target
# Never give up, for example while the database is still starting.
StartLimitIntervalSec=0

[Service]
# The user of SSH, or a deploy cannot see which commit runs.
User=deploy
WorkingDirectory=/srv/app-a
ExecStart=/srv/app-a/bin/web
Restart=always
RestartSec=2

[Install]
WantedBy=multi-user.target
```

The program must answer 200 on `http://127.0.0.1:<Port><Path>`, here `http://127.0.0.1:8101/ping`.

## The same in every project

These cannot be set:

| | |
|---|---|
| `bin/` | the binaries on the server |
| `bin/deployed-files` | the list of what deploys have put there |
| `systemd/install.sh` | script of the repository that installs the units, see below. A commit without it is not deployed |
| `DEPLOY_COMMIT:<commit>` | the stamp in every binary, set in this module's `buildinfo` package |

## Commands

```sh
go run ./cmd/deploy deploy             # the pushed branch → the server
go run ./cmd/deploy --dry-run deploy   # same checks and build; prints the changes instead of making them
go run ./cmd/deploy status             # the commit of every service, running and on disk, and the timers
go run ./cmd/deploy migrate            # Config.Migration; deploy never runs it
```

`status` exits non-zero when a row is marked `!`, when something could not be read, or when a timer is not as it should be. It prints the whole table first. A row is marked when a service does not run the binary that is on disk, or when a timer is not installed, enabled and active, or the last run of what it triggers failed. Before the first deploy this is normal.

`go run` must build for your machine. In a Makefile that exports `GOOS` or `GOARCH`, take them away for this command: `env -u GOOS -u GOARCH go run ./cmd/deploy deploy`.

## What a deploy does

1. HEAD must be `origin/<Branch>` and the working tree clean. Untracked files count, too, like the `.DS_Store` of macOS: put them in `.gitignore`. The commit is exported to a temporary directory; `Test` and the build (linux/amd64, without cgo) run there. The export has no `.git`. If a test fails, the server is not contacted.
2. It locks `Base` on the server with `flock`, then only reads: the settings are there, every unit is `enabled`, every timer is enabled and active, `Check` passes, nobody changed a config file by hand, `NginxTest` passes. If not, it stops and the server is unchanged. One exception: when `NginxTest` fails and this commit changes `NginxDir`, it goes on, since that may be the repair.
3. `BeforeSwap` runs, on your machine. If it returns an error, the deploy stops and the server is unchanged.
4. It uploads to `bin/deploy-new`, keeps the files it is about to change in `bin/deploy-prev`, then replaces the files that differ, each with one rename, and deletes the ones that are gone from the repository.
5. `NginxTest` again, `systemd/install.sh`, and a restart of all services.
6. Every service must answer 200, not restart for 30 seconds, and run this commit.
7. With `NginxReload` set, and a file in `NginxDir` changed since the last good deploy: `NginxTest` once more, then the reload.
8. `AfterRestart` runs, on your machine.

**When a check after the files were replaced fails**, the last good version comes back: everything in steps 5 to 8 counts. The deploy puts the old files and the old list back, runs `NginxTest` and the old `systemd/install.sh`, restarts the services, reloads nginx like in step 7, and checks the services like in step 6. `AfterRestart` does not run for the old version, and the message says so. It says why it failed, shows the commit of every service before and after, and exits non-zero. Fix or `git revert`, push, and deploy again.

- **The database does not go back.** A migration must also work with the version before it.
- **What the deploy did not put there does not go back**, like env files or what `BeforeSwap` did elsewhere. Without `NginxReload`: if nginx was reloaded by hand meanwhile, reload it again.
- **The new version stays** when there is nothing complete to go back to: on the first deploy, when no service had its binary in `bin/`, when there was no `systemd/install.sh`, or when the deploy changed no file.
- **Nothing is replaced** when someone edited one of the files in between. The command names it, and the new version stays.
- **If the old version fails, too**, its files stay in place and the command shows both reasons.

**After a lost connection**, run it again: it finishes the job, with the same commit or another one. If that one fails its checks, the version from before the interrupted deploy comes back. A reload that the interrupted deploy may have missed is made up for, so nginx is sometimes reloaded once more than needed.

## Files on the server

Only these are ever written or deleted: the `Binaries` in `bin/`, `ConfigFiles`, everything under `ConfigDirs`, and `Retired`. Never these, wherever they are: `.env*` (except `.env.example`), `logs`, and what `Keep` reports: `Keep` wins over `ConfigDirs`, and a commit that has such a file under one is refused. Any other file is left alone, too. The tool's own directories `bin/deploy-new`, `bin/deploy-prev` and `bin/migrate-tmp` are emptied: keep nothing there. `bin/deploy-prev` is there only while a deploy is not finished. Do not delete it: it is the way back.

`bin/deployed-files` lists what deploys have put there: one line for each file, the path and the sha256 of its content. Only a deploy writes it.

### Config files changed by hand

A config file on the server is fine when its content is what a deploy put there, or already what this commit has. Any other content stops the deploy, and it lists the files:

- **To keep the content**, copy it into the repository, commit, push, deploy.
- **To drop it**, put the old content back, or delete the file on the server.
- **No sum in the list** (written by an older tool, or a file no deploy has put there): nobody can tell whether it was changed. Compare it with the repository, then do one of the above, or add the sum to its line.
- **In the way of a file**: move it away.
- **A symbolic link** in place of any file of the commit or of `deployed-files`, or of a directory above it: put the real file or directory there. This includes `bin` and the binaries. `Base` itself, and what is above it, may be a link. A deploy could otherwise change a file that is not its own.

The binaries of the commit are always replaced. Any file in `Retired`, a former binary too, is deleted only when nobody changed it. A lost executable bit is repaired.

## Settings

| Field | |
|---|---|
| `Name` | the project, like `app-a`. Required, like `SSH`, `Binaries` and `Services` |
| `SSH` | where to connect |
| `Base` | the absolute path there; default `/srv/<Name>` |
| `Branch` | the branch to deploy; default `main` |
| `Doc` | your own deploy document, named in error messages; default `docs/deploy.md` |
| `Test` | command and arguments; must pass before anything is built; default `go test ./...`. No shell reads it: for several steps, `[]string{"sh", "-c", "make lint && go test ./..."}` |
| `Binaries` | the main packages. A binary is named after its directory |
| `BinaryNames` | other names, by directory: `{"auth/cmd": "auth", "web/cmd": "web"}`. `Service.Bin` is this name. `src.Build` uses them, too, also for directories that are not in `Binaries` |
| `Services` | `Bin`, `Unit` (without `.service`, default `<Name>-<Bin>`), `Port`, `Path` (default `/ping`). Binaries that are not a service are replaced, not restarted |
| `Timers` | systemd timers, without `.timer`, see below |
| `ConfigFiles`, `ConfigDirs` | what the server reads from the repository. Directories end with `/`; default `nginx/` and `systemd/`. Your own list replaces the default |
| `Retired` | files deployed once that are in neither of these any more, and former binaries (`bin/old`): lets a deploy delete them |
| `Keep` | reports files that belong to the server, also when another setting names them |
| `EnvFiles` | settings that only the server has, and the keys that must have a value |
| `NginxDir` | the nginx files; default `nginx/`. Must be in `ConfigFiles` or `ConfigDirs` |
| `NginxTest` | the shell command that tests the nginx files; default `sudo -n nginx -t`. For nginx in Docker: `docker exec app_nginx nginx -t` |
| `NginxReload` | the shell command that reloads nginx, like `sudo -n systemctl reload nginx`; default none: a `Reminder` tells a person to do it |
| `NoNginx` | true to run no nginx command. It is only that: `nginx/` is still in the default `ConfigDirs` and gets deployed. Not together with `NginxDir`, `NginxTest` or `NginxReload` |
| `Reminders` | what to tell the person when certain files change. With `NginxReload`, drop the one for nginx |
| `Check` | your own check. It must only read: it runs in a dry run, too |
| `BeforeSwap`, `AfterRestart` | your own steps around a deploy, see below |
| `Migration` | `Env` (optional), `Args`, `Files`, `Script`, see below |

**Env files**: a key counts when a line starts with `KEY=` or `export KEY=` and the value is not empty (`""` and `''` are, also with a comment after a space). The last such line counts. The text is read as it is: nothing is expanded. Error messages name keys, never values.

**Your own steps** are Go functions that run on your machine, with the lock held. Through `s.Read` they can read the server. To reach another machine, do it yourself. Neither runs in a dry run, which only names them.

```go
BeforeSwap: func(src deploy.Source, s deploy.Server) error {
	return uploadAssets(src.SHA, src.Files) // and check that they can be fetched
},
AfterRestart: func(sha string, s deploy.Server) error {
	return smoke("https://app-a.example.com", sha)
},
```

- `BeforeSwap` runs in every deploy, again after an interruption, and nothing undoes it. It must be safe to repeat, and the version before must still work with what it left.
- `AfterRestart` can also find an nginx that has not read the new files, when `NginxReload` is not set.
- Return an error. `log.Fatal` or a panic is like a lost connection: nothing goes back until the next deploy.

**Timers** are only checked. A deploy is refused, with all of them named, while one is not installed, not `enabled` or not active. `status` shows when each last triggered and how the last run of its service went. A failed run marks the row, but does not stop a deploy: that may be the repair. Do not put the service of a timer in `Services`: it does not keep running.

- **Turn one on**: `sudo systemctl enable --now app-a-sitemap.timer`. `enable` alone starts it only at the next boot.
- **Change its schedule**: the deploy installs the new file. Then run `sudo systemctl restart app-a-sitemap.timer` on the server and look at `systemctl list-timers`.

**Migration**: `Files` returns what the script needs: files of the commit, a tool given as an argument, or a binary from `src.Build`. They are sent to a temporary directory on the server, `$dir`, which is deleted afterwards. `Script` runs in `Base`. Its output is printed, so it must not print a password. `migrate` checks the commit and takes the lock like a deploy, but does not run `Test`. The tool reads no env file for the script: `Env` only checks that the settings are there. `Script` must read the file itself, like `set -a; . ./.env; set +a`, or start a program that does. Leave `Env` out when the server has no env file.

Scripts in `Check` and `Migration`, and the nginx commands, are sent as they are and run in `Base`. Other settings are checked before anything runs.

## What the server needs

- Linux on amd64 with systemd, `bash`, `flock`, `curl`, GNU coreutils, `grep`, `sed`, `tar`, `find`.
- SSH with a key that needs no prompt.
- `sudo` without a password for `bash systemd/install.sh`, `systemctl restart`, and what `NginxTest` and `NginxReload` use it for.
- The user of `SSH` can write to `Base` and run as the user of the services: reading `/proc/<pid>/exe` needs that.

**`systemd/install.sh`** runs as root on every deploy, after the files are replaced. It copies units to `/etc/systemd/system` and runs `systemctl daemon-reload` if one changed. It must not start or restart a service, and should do nothing when nothing changed.

**Services** should restart by themselves (`Restart=`) and answer their health path once they are ready.

## First deploy

1. On the server: create `Base`, owned by the user of `SSH`, and the env files in it. Copy each unit to `/etc/systemd/system`, then `sudo systemctl daemon-reload` and `sudo systemctl enable app-a-web`: without `--now`, since the binary is not there yet. The tool never enables or disables a unit, and refuses to deploy while one is not enabled. Each of `Timers` needs `enable --now`: it must be active. If it triggers before the first deploy, that run fails, which is harmless.
2. Create `bin/deployed-files`:
   - Nothing there yet: an empty file.
   - Files from another tool or a checkout: compare the config files with the repository first. When they are as they should be, write one line for each, in `Base`. Put your own `ConfigFiles` and `ConfigDirs` in place of `app.json`, `nginx` and `systemd`:

     ```sh
     for p in app.json $(find nginx systemd -type f); do
       echo "$p $(sha256sum <"$p" | cut -d' ' -f1)"
     done >bin/deployed-files
     ```

     Leave out files that are not in the repository: a listed file that the commit does not have gets deleted.
   - Services run there already: have the way back ready for the first deploy, too. It needs the old binary of a service in `bin/`, under its new name, and `systemd/install.sh`. If `systemd/` is new, copy it from the repository to `Base` first and list its files like the others. Without both, a first deploy that fails leaves the new version in place.
3. Run `status`, then `--dry-run deploy`, then `deploy`. `status` exits non-zero until the services run. When `Base` is not there, every command says so and names the path.

**`Base` was a git checkout**: keep it, and make the list as above. A deploy leaves `.git`, the sources and everything else it does not manage alone. From then on nobody may run `git pull` or `git checkout` there: it changes files behind the deploy, which then stops. Once a deploy went well, move `.git` away so that this cannot happen; `git status` there means nothing any more.

**Try it out before it is released** with a `go.work` that names your project and a checkout of this one (`go work init . ../deploy-tool`). Do not write a `require` for it in `go.mod`, and do not commit `go.work`. This is good for `status` only: a deploy builds an export of the commit without `go.work`, so `buildinfo` would not be found.

**Several environments on one server**: one `Config` for each, with its own `Name`, `Base`, units and ports. Let your `cmd/deploy` pick one, for example by an environment variable, before it calls `deploy.Main`. The lock is for each `Base`, so they do not block each other. nginx is shared: a broken file of one stops the deploys of all.

**Services that already run under something else**, like pm2, hold the ports until they are stopped. Move them to systemd with the binaries they have, before the first deploy. Then each is down only for its own restart, not for the tests and the build:

1. Do steps 1 and 2 while they run. Put the old binaries in `bin/`, under the names that the units start.
2. One service at a time: stop it in pm2, `sudo systemctl start` its unit, and check that it works.
3. Make sure that pm2 does not bring them back at boot.
4. Run `status`, `--dry-run deploy` and `deploy`.

If that first deploy fails, the old binaries come back. When they do not answer the health path yet, like `/ping`, the command says that the old version has a problem, too, although it may run well: look at the service itself.

Remove the old deploy command in the same commit, or make it call this one: it does not know the lock, and two deploys at once can overwrite each other. From that commit on, the branch can only be deployed with this tool, so prepare the server soon.

**A new service or timer** needs its unit installed and enabled by a person before the deploy that brings it.

**A new name for a binary**, by `BinaryNames` or a moved directory: put the old path (`bin/old`) in `Retired`, and the new one in the `ExecStart` of the unit.

**Going back to a tool that knows a list without sums**: `cut -d' ' -f1 bin/deployed-files >bin/list.tmp && mv bin/list.tmp bin/deployed-files`

## Moving from settings that are gone

`StampVar`, `Marker`, `BinDir`, `DeployedList` and `InstallUnits` no longer exist. For a project that set them:

- Use this module's `buildinfo` package in every binary, `Migration` tools too, and remove your own. Until the next deploy, `status` shows `unknown` for the running version.
- If the install script was elsewhere, move it to `systemd/install.sh`.
- If the list was elsewhere, copy it to `bin/deployed-files` on the server before the deploy.
- If the binaries were elsewhere, put `bin/` in the `ExecStart` of the units. Do not put the old paths in `Retired`, and leave them out of `bin/deployed-files`: the first deploy would delete them, and it cannot go back by itself when no service had its binary in `bin/`. If it fails, a person puts the old `ExecStart` back and restarts. Once a deploy went well, delete the old files by hand.
- If you set no `ConfigDirs`, everything under `nginx/` and `systemd/` is deployed now, not only your `ConfigFiles`. To keep the old behavior, set `ConfigDirs: []string{}`.
- Without nginx, set `NoNginx`: an empty `NginxDir` now means `nginx/`.

## Work on this package

```sh
go test ./... && go vet ./... && gofmt -l .
```

The tests use a temporary directory and a local shell as the server.
