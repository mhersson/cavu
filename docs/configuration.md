# Configuration

The commands below keep their data in one directory: the default is created on first use, and `CAVU_DATA_DIR` puts it elsewhere. Every `cavu` verb but `cavu service uninstall` also takes `--data-dir DIR`; `make image` takes only the variable.

## Building from source

Building from source needs Go and Node (the version in `.nvmrc`, 26); run `make web-install` once to install the web app's npm packages. Installing and running `cavu` need only the binary and a container runtime. `make image` builds the binary and the sandbox image; the build opens the data directory and uses its `runtime` and `ca_bundle_path` settings.

The binary is `bin/cavu`, which is not on your `PATH`: `make install` also builds the web app and writes `cavu` to `GOBIN`, else `$(go env GOPATH)/bin` (put that directory on your `PATH`), without the image, or write `bin/cavu` where the commands below say `cavu`. With a built `cavu`, `cavu image build` builds the image alone; off Linux it takes `../libexec/cavu-linux` beside the directory of the real executable when that file is there, and otherwise needs `--cavu-binary PATH`, a `cavu` built for Linux, which `make image` builds and passes. `make build` builds the web app and the binary, without the image, and `make build-go` builds it with the web app as last built, or with a page that says none is built in. `VERSION=x.y.z` on any build target stamps the version `cavu version` prints, which the image's tag follows, and `make dist VERSION=x.y.z` writes a release's Linux `amd64` and `arm64` archives and their `checksums.txt` into `dist/`. To have CAVU work on its own repository, add it as a project with the setup command `go mod download && make web-install` and the verify command `make check && make web-check`.

## Settings and secrets

The `harness` setting defaults to `claude-code`. Claude Code accepts a subscription token in `subscription` mode or an API key and endpoint in `key` mode. Codex uses a [ChatGPT connection](#chatgpt-connection) in `subscription` mode.

On **Needs you**, the highlighted harness is the default for new tasks across all projects. Select **Claude Code** or **Codex** to switch. If the harness needs a work model or a connection, CAVU opens **Settings** for that harness. Complete the setup and save to switch.

CAVU remembers the work, review and late fix models and efforts separately for each harness. Blank review and late fix fields follow the corresponding work settings. Leave work effort blank for the agent default. Use only effort values the model supports. Claude Code keeps its endpoint mode, credential and gateway settings.

Set one key at a time or pass several key and value pairs in one command. CAVU checks the whole change and saves it in one transaction.

```
cavu settings set endpoint_mode subscription model_work MODEL
cavu settings set commit_name "Your Name"
cavu settings set commit_email you@example.com
cavu settings set endpoint_url https://gateway.example.com     # key mode only
cavu settings set endpoint_auth_header x-api-key               # key mode only
```

`ci_timeout_minutes` is how long a pull request's checks may stay unfinished before the task stops ([The pull request](tasks.md#the-pull-request)): a whole number of minutes, 120 when unset and `0` for no limit.

Store the secrets from standard input, never as arguments. For Claude Code in `subscription` mode the credential is the long-lived token that `claude setup-token` prints when you run it on your own machine.

```
cavu secret set endpoint_credential < credential.txt
```

CAVU remembers which Claude Code mode a credential belongs to. If you change modes, set a credential for the new mode. An older task that needs the other credential stops before it starts an agent. To resume it, select its mode, supply the matching credential and retry. A replacement credential in the same mode works on the next action.

The web app's **Settings** page lets you choose the harness and configure role models and efforts, the instance's secrets and the named GitHub credentials. It never shows a secret's value.

## ChatGPT connection

Build the sandbox image first. In **Set up CAVU** or **Settings**, choose **Codex** and **Continue with ChatGPT**. Open the private address in a separate browser tab on the CAVU machine. Allow CAVU to use your plan, return to the original page, then select or enter a work model and save. Sign-in expires after five minutes. The page checks server status for up to seven minutes to allow for cleanup and network delays. Only the session that started sign-in can confirm an account switch or cancel that attempt. Signing into ChatGPT alone leaves the selected harness unchanged.

Codex shares your ChatGPT plan allowance. Check the [app limits and optional credit controls in ChatGPT](https://learn.chatgpt.com/docs/sign-in-with-chatgpt). CAVU enforces turn and time limits. Its dollar caps apply only to Claude Code in key mode. A connected account and a model listing do not prove that the model will accept a request. The [doctor](#the-doctor) makes a real request.

For command-line setup, stop the service and use its data directory. Substitute a model ID from your account for `MODEL`.

```
cavu codex login
cavu codex status
cavu codex status --models
cavu settings set harness codex model_work MODEL
```

For a first task, choose a test project and turn off publication with `cavu project set PROJECT --switch publish=off`. Run a small task and inspect the verification, [exported diff](tasks.md) and usage before turning publication on. The switch applies to the whole project.

Once both harnesses are configured, switch with `cavu settings set harness claude-code` or `cavu settings set harness codex`. Include `model_work MODEL` if the harness has no saved work model and `endpoint_mode` if you have never selected a Claude mode. Switching defaults leaves [existing runs](tasks.md) on their original harness, account and models. Finish or cancel active Codex work before disconnecting with `cavu codex logout`. A cancelled task that is eligible for restoration can start again as a fresh draft.

Keep the sign-in address private. Open it in a browser on the CAVU machine within five minutes and approve plan use. Signing in without granting plan use leaves the connection disabled. The browser can close once it returns to CAVU. Check the command output for the result.

For a remote host, run `ssh -N -L 127.0.0.1:1455:127.0.0.1:1455 HOST` on the computer with your browser. Leave the tunnel open, run `cavu codex login --port 1455` on the host from another terminal, and open the printed address on the computer running the tunnel. Close the tunnel when finished. Both ends must use the same free port. A phone or another computer has its own loopback address.

Plain `status` reads the saved connection state even while the service runs. If model discovery or inference confirms that the current access token was revoked or invalidated, CAVU clears the grant and asks you to reconnect. If the provider rejects the client registration, CAVU remembers that diagnosis across restarts and stops using the grant. Check the registration before reconnecting. The other operations need the runtime lock. Use `login` again to reconnect the same registration. CAVU can retry renewal after throttling or a connection failure before sending the token. If the outcome of a renewal is unknown, reconnect to avoid reusing a potentially spent token. Use `login --new-account` to replace it and confirm the new identity in the terminal. Replacing a registration changes its binding even if you choose the same email. Sign-out disconnects locally and attempts revocation. If revocation fails, check your connected apps in ChatGPT.

## Projects

Add a project.

```
cavu project add web --repo https://github.com/OWNER/REPO.git --verify "make test"
```

`--repo` takes the repository's `https://` address on github.com or on GitHub Enterprise, and `--base BRANCH` names its base branch, which tasks start from and their pull requests target, when that is not `main`. [GitHub Enterprise](github-access.md#github-enterprise) says how CAVU finds GitHub's API.

`--setup CMD` prepares the workspace and `--no-verify` waives the verify command, so a person checks every change. The setup and verify commands, and the agent, get `CAVU_BASE_COMMIT`, the base branch's commit the task is set up on (in a check, the base branch's tip; for every task of a [batch](batches.md), the batch's base commit, the one its first task was set up on), which the workspace does not otherwise name: it keeps no remote and no branch but the task's. They also get the project's variables; its secrets reach only the setup command. `cavu project set web` changes a project and `cavu project show web` prints everything it stores: the hosts, variables, secret names, tools, switches, caps, pull request policy, GitHub credential (`--forge-credential NAME`, the default when none; [A credential per project](github-access.md#a-credential-per-project)) and baseline, and the tools the newest check found and the verify command it suggested. The pull request policy is whether the repository's pull requests may start no check (`--no-ci on` or `off`, [The pull request](tasks.md#the-pull-request)), the checks the project ignores (`--ignore-check NAME`, the name as GitHub shows it) and its review bots (`--review-bot LOGIN`, the login as GitHub shows it: a GitHub App's bot is written `name[bot]`, and a name without `[bot]` is a user's account). Each of the two lists takes the flag repeated, and one empty value empties it. Whether the project takes in the issues filed on its repository (`--import-issues on` or `off`) and their images (`--issue-images on` or `off`) is in [Issues](tasks.md#issues).

`cavu project remove web` removes the project's cache and mirror volumes and its secrets, and the project leaves every list, including the API's and `list_projects`. Its tasks, with their events and artifacts, stay, and its finished tasks still show its name. It is refused while the project has an open task or a pending restoration, naming those tasks. Let a pending restoration finish, then use `cavu task cancel ID` to cancel an open task, or cancel the batch of a task in a started [batch](batches.md). It is refused with the container runtime's error when the runtime would not remove a volume, and the project and its secrets stay, and removing it again finishes the job. The name can be used again for a new project, which starts with none of the removed one's secrets. There is no undo.

Check the project's environment. This requires no ChatGPT login or model credential. The check builds the workspace, runs the setup and verify commands once and stores the result as the project's baseline. A task runs only against a project with a passed baseline, or with verify waived.

```
cavu project check web
```

## The doctor

The image check compares the labels for CAVU, Claude Code, Codex and the configured CA bundle. The `claude_code` and `codex` checks also run each executable in a scratch container and compare the reported version with its pin. A missing label or a version mismatch calls for `cavu image build`. The binary checks need no account. A missing ChatGPT connection for Codex or a Claude credential saved for a different mode fails the settings check and skips the endpoint check. The binary and forge checks can still run.

The endpoint check uses the selected harness and work model. It consumes real usage. For Codex it checks a streamed tool call and structured answer, then resumes the same thread for another answer. The check allows three requests in total. A missing cache hit is a warning.

Check the setup once a project exists, so that the forge check has a project to read. Each line is a check; `skipped` follows from an earlier failure, or for the forge check from having no project, and `warning` passes. The forge check has a line for each project, in name order, which is skipped when the project has no credential for GitHub: it names none, and neither `forge_token` nor `forge_app_id` is set. It clones each with the credential the project names, or the default, as a run's clone does, and with the project's switch `publish` on it also reads over GitHub's API the repository and the checks of the base branch's head commit, the way CAVU reads the checks of a pull request it watches; when it reads them as GitHub Actions jobs, its line says so and names what is not seen. It pushes nothing and opens no pull request, so it does not show whether the credential may. The exit code is 1 when a check failed.

```
cavu doctor
```

The doctor runs only while `cavu serve` is stopped: a running server refuses it, and [Running the server](running.md) says how to stop the service.

## Skills and instructions for every task

Every agent session of a task, readiness turns and reviews included, can have skills and instructions of your own beside the repository's. Put each skill's directory, with its `SKILL.md`, into one directory and name that directory; name one instruction file, whose text comes before the repository's own instruction files:

```
cavu settings set skills_path ~/cavu/skills
cavu settings set instructions_path ~/cavu/AGENTS.md
```

Both are read on the machine `cavu` runs on, again at each step of a run, so a change reaches the next step. Links in the directory are followed, a `.git` directory in it is left out, and its files hold at most 16 MiB together. A repository's skill of the same name is written over yours. A path that cannot be read stops the task with the setting named; fix it and retry. The turns of the subagents an agent starts do not count toward `task_max_turns`; the task's time bounds them, since a session gets what is left of it and its end ends its subagents.

## Go projects

Download the modules in the setup command (`go mod download`): the setup phase reaches `storage.googleapis.com`, where the module proxy sends large modules, and the agent phase reads the modules from the project's cache. A task that needs a large module the setup did not fetch is refused with the denied-host line; `cavu project set NAME --egress storage.googleapis.com` allows that host for the project; `--egress` sets the whole list, so repeat it for every host the project already allows.

A task's first build starts from the build cache of the project's newest passed check. Go's test results travel with that cache, so a verify command that must rerun every test says `-count=1` (`go test -count=1 ./...`).

A `.golangci.yml`, `.golangci.yaml`, `.golangci.toml` or `.golangci.json` at the repository's root installs golangci-lint, at the newest release of the major version its `version` field names, or of 1 when it has none. A newer release can report what an older one does not, so a repository whose CI pins golangci-lint pins the same version in the project: `cavu project set NAME --tool golangci-lint=VERSION`, or a line under **Versions set here** on the project's page. `--tool` sets the whole list, so repeat it for every version the project already sets.

## Node projects

A `package.json` that git tracks as a file, not a link, installs Node, at the repository's root or in a folder at any depth whatever its name, such as `apps/site/package.json` in a Go repository; the tools the root's files name are installed beside it, and the setup and the agent reach npm's registry. One inside a `node_modules`, `bower_components`, `jspm_packages` or `vendor` directory is a dependency's and installs nothing. Of a `package.json` below the root, detection reads only its path in the base commit, and it runs no package's scripts.

Node's version is the project's (`cavu project set NAME --tool node=VERSION`), else the first that the root's `.tool-versions`, `mise.toml`, `.nvmrc` or `package.json` (`engines.node`) names, else the newest LTS release. A `package.json` below the root sets no version and installs no package manager: a project whose packages use pnpm or yarn and have no `packageManager` in a root `package.json` sets it with `--tool pnpm=VERSION` or `--tool yarn=VERSION`.

A check names the `package.json` files that installed Node, at most five and the shallowest first: on its `node packages:` line in `cavu project check`, and on the project's page.

## Python projects

A `uv.lock` at the repository's root installs uv. Use `uv sync --frozen` as the setup command and `uv run` in the verify command (`uv run pytest -q`): every run then has its own `.venv`, which uv keeps out of git. uv runs on the Python that mise installs and never downloads its own.

Packages a setup command installs with `pip` are shared by the project's tasks and accumulate. A project's open runs share the interpreter's packages, so a bare `pip install` in the setup command changes them under every other open run of the project. A virtual environment in the workspace, in a directory `.gitignore` covers, gives per-run packages.

## Replaying tasks

A replay runs the marked tasks one at a time as private copies. CAVU exports each change for inspection and never publishes a replay. Mark a task after a run has given it a base commit. Batch members depend on their batch's earlier commits and cannot be marked. CAVU skips removed projects. Use `cavu task mark ID --unmark` to remove a mark.

For example, with Claude Code as the default and ChatGPT connected, set `CODEX_MODEL` to a model available to your account and run these commands in order. Each replay makes real model requests.

```sh
cavu task mark ID
cavu replay --name claude-baseline
cavu replay --name codex-candidate --harness codex --model "$CODEX_MODEL"
```

Use `--harness claude-code` or `--harness codex` to select a harness for the comparison. Changing harness requires `--model ID`. Review and late fixes then inherit that model and the new work effort, which defaults to the agent's choice. Codex requires a ChatGPT connection and this build's checked image. A replay from Codex back to Claude Code needs a saved Claude mode and a matching credential. Only Claude Code can use `--image TAG` to compare an unchecked sandbox image. The installation defaults stay unchanged.

The other overrides are `--model ID`, `--effort LEVEL`, `--no-continuations`, `--no-verify-fix`, `--no-readiness`, `--no-review` and `--web-tools`. Each replay keeps the same harness, account reference, models and efforts for all tasks. CAVU takes the project switches for all copies when it gathers the marked tasks. Task limits and credentials remain live. A different ChatGPT account cannot take over a saved replay.

In a terminal CAVU shows the two outcomes for each task side by side. Each has its own setup and diff path. The setup records the harness, mode, reported agent versions, image, model and effort per role, and switches. Redirecting the output gives a table with one row per source task. Measurements unavailable for older replays stay blank.

Compare each task with its entry in the previous completed replay. Check the verification result, questions, review findings, stop reason, active time and tokens, then read both diffs. Compare turns only within a harness. Claude Code reports its own turns and Codex counts admitted model requests. CAVU shows the previous values only for the same title, body, base commit and images. Editing an assignment starts a new comparison for that task.

The project needs a passed baseline or a verification waiver. If the readiness turn asks questions and suggests an answer to each, the replay uses those answers and continues. An interruption cancels the active copy and excludes that replay from future comparisons. Run one replay at a time. Starting another cancels unfinished copies from the previous replay.
