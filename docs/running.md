# Running the server

`cavu serve` drives every started task, as `task run` drives one, starts each task of a started [batch](batches.md) in its turn, watches each task's pull request until the task is done or cancelled ([The pull request](tasks.md#the-pull-request)), and serves the web app and the HTTP API of [api.md](api.md) on the `listen_address` setting (default `127.0.0.1:7117`): open `http://127.0.0.1:7117/` in a browser. Set the user first, with the password in a file, then start it:

```
cavu user set NAME < password.txt
cavu serve
```

It prints the address it listens on. On the page, sign in as that user; a CAVU with no project opens at its setup ([Getting started](../README.md#getting-started)). A client of the API logs in with `POST /api/auth/login`, or sends an API token from `cavu token add NAME`. An MCP client gets the tools that create, show, list, edit, run, answer and cancel tasks, create, show, run and cancel batches, and list the projects at `http://HOST:PORT/mcp` over the streamable HTTP transport, with the header `Authorization: Bearer TOKEN` and a token from `cavu token add NAME`. While it runs, `task run`, `batch run`, `project check` and `replay` leave the driving to it, and `doctor` is refused. Ctrl-C stops it. The next `cavu serve` resumes tasks from their recorded state. If Codex cannot confirm a completed turn, inspect the workspace before using **Retry**. A confirmed interruption allows a new turn on the same thread. An uncertain result only allows another check.

At 720 pixels wide or less, the web app shows **Needs you**, **Status**, **New task**, **Projects** and **More** along the bottom. It includes a web manifest and icons for a phone's home screen. By default CAVU listens on `127.0.0.1`, which only the computer it runs on reaches. For a phone on your network, set `listen_address` to a host and a port of that computer, such as `0.0.0.0:7117` for every address it has, start `cavu serve` again, and open `http://ADDRESS:7117/` on the phone with the computer's address on your network:

```
cavu settings set listen_address 0.0.0.0:7117
```

CAVU serves plain HTTP, so what passes between the phone and CAVU, the password at sign-in included, travels unencrypted: do this only on a network you trust, or put a proxy that serves HTTPS in front of CAVU ([Behind a proxy or a tunnel](#behind-a-proxy-or-a-tunnel)).

To keep it running without a terminal, install it as a service of your login with `cavu service install`. It writes `~/.config/systemd/user/cavu.service` on Linux, a systemd user unit, or `~/Library/LaunchAgents/com.github.mhersson.cavu.plist` on macOS, a launchd agent, and starts the service from it at once and again when it fails. The file names the `cavu` binary that installed it by its absolute path and sets your `PATH`, so the service finds the `docker` or `podman` your shell finds; `CAVU_DATA_DIR`, the absolute path of the data directory chosen as for every verb (`--data-dir`, else `CAVU_DATA_DIR`, else `$XDG_DATA_HOME/cavu`, else `~/.local/share/cavu`); `DOCKER_HOST`, only when your Docker context's endpoint is not `unix:///var/run/docker.sock`; and `HTTPS_PROXY`, `HTTP_PROXY`, `NO_PROXY`, their lower-case forms, `SSL_CERT_FILE` and `SSL_CERT_DIR`, each only when your shell sets it. The macOS agent also sets `HOME`. CAVU's secrets stay in the data directory, where `cavu secret set` stored them; the file is readable by you alone, since a proxy address in it may hold a password. As in a terminal, set the user and build the image first. On Linux, `--linger` also runs `loginctl enable-linger`, for a host nobody stays logged in to.

```
cavu service install
cavu service uninstall
```

Read the log with `journalctl --user -u cavu` on Linux, or in `~/Library/Logs/cavu.log` on macOS. Running `cavu service install` again rewrites the file when it changed and restarts the service. `cavu service uninstall` stops the service and removes its file, and keeps the data directory. The browser can [connect ChatGPT](configuration.md#chatgpt-connection) while the service runs. `cavu codex status` can also read its state. For CLI sign-in, sign-out, account model discovery or `cavu doctor`, stop the service first with `systemctl --user stop cavu` on Linux or `launchctl bootout gui/$(id -u)/com.github.mhersson.cavu` on macOS, and start it again afterwards with `systemctl --user start cavu` or `launchctl bootstrap gui/$(id -u) ~/Library/LaunchAgents/com.github.mhersson.cavu.plist`.

## Behind a proxy or a tunnel

A proxy or a tunnel in front of CAVU gives it an https address, and can make it reachable away from home. CAVU needs this of it:

- It reaches CAVU at `listen_address`. The default, `127.0.0.1:7117`, serves a proxy on the same computer; one elsewhere needs an address of that computer it can reach, set as for a phone above.
- It serves HTTPS, redirects plain HTTP there, and sends `X-Forwarded-Proto: https`, on which CAVU marks the session cookie `Secure`.
- It passes the page's live stream, `GET /api/events`, on as it comes and leaves it open, with no buffering and no request timeout. CAVU answers it with `X-Accel-Buffering: no` and sends a comment line on it every 15 seconds.
- It gives CAVU one address at home and away: CAVU's sign-in, its notifications and its app on a home screen each belong to the address they were set up on.

A CAVU the internet reaches belongs behind an access layer that admits only you, such as an identity-aware proxy. CAVU's sign-in limiter counts failed sign-ins by the user name and the connection's address, and behind a proxy every connection comes from the proxy's address: from the third failure in a row, sign-ins with that name wait 1 second, twice as long after each further failure, up to 5 minutes. So anyone who reaches the page and knows your user name can keep you out. A sign-in that succeeds, or a restart of `cavu serve`, clears the count. The page links its web manifest with `crossorigin="use-credentials"`, so that it is asked for with the page's cookies.

API tokens, which an MCP client needs, are made only on CAVU's computer, with `cavu token add NAME`, also while `cavu serve` runs.

## Notifications

CAVU can notify a browser when a task comes to need you. Turn them on in each browser you want them in: in **Settings**, under **This browser**, press **Turn on** and allow them when the browser asks; **Turn off** there stops them. They need CAVU on an https address ([Behind a proxy or a tunnel](#behind-a-proxy-or-a-tunnel)). On an iPhone or iPad, add CAVU to the Home Screen first and turn them on in the app it adds: Apple's documentation gives Web Push to Home Screen web apps on iOS and iPadOS 16.4 or later.

A notification's title is what the task needs, `Needs an answer`, `Ready for review`, `Stopped`, `A change to take`, `Issue flagged` or `Screen failed`, then its project, as in `Ready for review · web`; its text is the task's title, and a tap opens the task's page. For a task of a [batch](batches.md) the text begins with the batch's name and the task's place in it, as in `Image attachments, task 2 of 3: Store images`; a complete batch's `Ready for review` is the batch's, its text the batch's name, and a tap opens `/batches/ID`. The browser in which a CAVU page has the focus gets none; every other browser with them on does.

Only `cavu serve` sends them, each need once, to the browsers that have them on when it finds the need. A need that comes while it is stopped, such as one of a task that `cavu task run` drives, is sent when it next starts, if the task still needs you.

## Upgrading

Each build of `cavu` has its own version and sandbox image, and `cavu serve` starts only on its own. To move to a new release, or to a newer copy of this repository:

1. Replace `cavu`. With a release, download the new archive and its `checksums.txt` into an empty directory, check and unpack it there as in [Getting started](../README.md#getting-started), then move the new `cavu` over the old one with `mv`: on Linux, a copy over a running binary fails with `Text file busy`, while a move replaces it and a running server carries on. From source, run `make install`.
2. Build the new image with `cavu image build`, or `make image` from source. It runs beside a running server, which goes on with the old image.
3. Restart the server: `cavu service install` restarts the service on the new binary; without the service, stop `cavu serve` and start it again.

A service that starts before its image is built stops with a line in its log naming `cavu image build`, and starts again every 10 seconds until the image is there.

## Troubleshooting

### Rootless Podman on Ubuntu 26.04 cannot remove a container

CAVU's sidecar, which holds the credential, and its clone and push containers run on a bridge network. Rootless Podman, with pasta as its network program, the default since Podman 5, serves its bridge networks with one pasta process, and stops it with a SIGTERM when the last container on them is removed. On Ubuntu 26.04, AppArmor's profile for pasta and the abstractions it includes hold no signal rule, so the kernel refuses Podman's SIGTERM and the removal fails: `podman rm` exits 125, and its error holds `rootless netns: kill network process: permission denied`. A task or an environment check then stops, or the forge line of `cavu doctor` fails, with an error that holds `remove containers: exit 125` and that text.

To check whether a host has it, stop `cavu serve` (`systemctl --user stop cavu` for the service) and run these as the user that runs `cavu`, without `sudo`, while `podman ps` lists no other container: while another container stays on a bridge network, Podman leaves pasta running and the removal succeeds whatever the profile allows. `VERSION` is the tag of the sandbox image, which the last line of `cavu image build` printed and `podman images cavu-sandbox` lists. The check makes one container, under a name Podman picks, and removes it by the ID `podman run` printed and nothing else, so it is safe to run again.

```
sleep 1; start=$(date '+%Y-%m-%d %H:%M:%S')
id=$(podman run --detach --pull=never --network=bridge cavu-sandbox:VERSION sleep 60) && echo "probe $id"
ps -eo label,args | grep '[p]asta'
[ -n "$id" ] && { podman rm --force --time 0 "$id"; echo "podman rm exited $?"; }
sudo journalctl -k --since "$start" --no-pager | grep -F 'apparmor="DENIED"' | grep -F 'operation="signal"' | grep -F 'profile="pasta"' |
  grep -F 'requested_mask="receive"' | grep -F 'signal=term' | grep -F 'peer="podman"'
```

When `podman run` prints no ID, it made no container and the rest removes nothing: its error says why, such as a tag the image does not have. The last command reads only the denials logged from `start` on, and the `sleep 1` puts `start` in a later second than anything a run just before did, so a run right after another, such as one right after the fix, never shows the denial of the run before it.

The host has this problem when all of these hold:

- `ps` shows a pasta process whose label is `pasta (enforce)`: pasta is Podman's network process and AppArmor confines it.
- `podman rm` exits 125 with `rootless netns: kill network process: permission denied`.
- The last command prints a line: a denial logged since the check began, in which the `pasta` profile refused to receive `term` from `podman`. With `auditd` installed, the kernel hands its denials to `auditd` and not to the journal: in that command put `sudo env LC_ALL=C ausearch -m AVC -ts $(LC_ALL=C date -d "$start" '+%x %H:%M:%S')` in place of `sudo journalctl -k --since "$start" --no-pager`. It reads from the same `start`: `-ts` takes a date and a time in the form of the locale, which `LC_ALL=C` makes the same for `date` and `ausearch`.

When `podman rm` exits 0, the host does not have this problem. When it fails otherwise, or the last command prints no line, the rule below is not the fix: a refusal of another signal or from another peer is a problem of its own.

The pasta profile's own files can be read too: `grep -nE '^[[:space:]]*signal' /etc/apparmor.d/usr.bin.pasta /etc/apparmor.d/abstractions/pasta /etc/apparmor.d/abstractions/passt` prints the signal rules they hold. It decides nothing: it reads only these three files and not every file they include, and a rule it prints may allow another signal or peer while Podman's SIGTERM is still refused. The denial above decides.

To fix it, add one rule to the abstraction the pasta profile includes and reload that profile. The rule lets pasta receive a SIGTERM from a process with Podman's label and nothing more, so pasta stays confined otherwise; disabling the profile, or setting it to complain mode, would lift all of its confinement. The Podman job of `.github/workflows/integration.yaml` runs the same two commands before its tests.

```
printf '\nsignal (receive) set=(term) peer=podman,\n' | sudo tee -a /etc/apparmor.d/abstractions/pasta
sudo apparmor_parser -r /etc/apparmor.d/usr.bin.pasta
```

Run the first once: `grep -nF 'peer=podman' /etc/apparmor.d/abstractions/pasta` shows whether the rule is there already. The rule stays in the file, so the profile loads with it after a reboot too. The file belongs to a package, which `dpkg -S /etc/apparmor.d/abstractions/pasta` names, and an upgrade of that package can replace your edited copy: run the check again after one.

To verify the fix, run the check again: `podman rm` prints the probe's ID, then `podman rm exited 0`, and the last command prints no line. `cavu doctor`, while the server is still stopped, makes the same removal in its forge line, which clones each project that has a GitHub credential in a container on the bridge network and removes it: the line no longer fails with this error. Start CAVU again, and retry what stopped: **Retry** on a task's page, or **Check again** on a project's.

To undo it, delete the rule's line and reload the profile without it:

```
sudo sed -i '/^signal (receive) set=(term) peer=podman,$/d' /etc/apparmor.d/abstractions/pasta
sudo apparmor_parser -r /etc/apparmor.d/usr.bin.pasta
```

The empty line the `printf` added before the rule stays, and changes nothing. `grep -cF 'peer=podman' /etc/apparmor.d/abstractions/pasta` then prints `0`, and on a host that has this problem the check fails again.
