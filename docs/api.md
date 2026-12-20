# HTTP API

`cavu serve` serves this API on the `listen_address` setting (default `127.0.0.1:7117`), over plain HTTP: the REST routes under `/api/`, and the [MCP tools](#mcp) at `/mcp`. Under `/api/`, request and response bodies are JSON, but for the event stream, the change route's file, and an image's upload and file. A request body is read up to 1 MiB, an image's upload up to 10 MiB, and a field the route does not take is refused. Times are RFC 3339 in UTC. No response holds a secret's value.

On the same address `cavu serve` serves the web app, whose files are not routes of this API. A `GET` or `HEAD` of a path outside `/api/` and `/mcp` answers the app's file that the path names, else the app's page; a path under `/assets/` that names no file is 404. These answers need no authentication, and their `Content-Security-Policy` allows content and connections from the app's own origin only. A request with any other method goes to this API, whatever its path. The app signs in with `POST /api/auth/login` and works through the routes below, as any client may. A binary built without the web app answers with a page that says so in place of the app's, and serves this API as usual.

## Authentication

Every route under `/api/` but `GET /api/health` and `POST /api/auth/login` needs one of these:

- **An API token**, sent as `Authorization: Bearer <token>`. `cavu token add NAME` creates one and prints it once: `cavu_` followed by 43 URL-safe characters.
- **The session cookie** `cavu_session`, which `POST /api/auth/login` sets. It is `HttpOnly`, `SameSite=Strict` and `Path=/`, and `Secure` when the login came over TLS or carries `X-Forwarded-Proto: https`. A session lasts 30 days after its last use: when a request moves its expiry, which happens at most once a day, the response sets the cookie again with the new expiry.

A request with the cookie whose method is not `GET` or `HEAD` must also carry the header `X-CAVU-CSRF` with any non-empty value. A page served from another port of the same host can make a browser send the cookie, but cannot add this header. A request with a bearer token needs no such header.

Under `/api/`, a request with a bearer token the server does not know is judged by its cookie. `/mcp` takes only an API token: see [MCP](#mcp).

## Errors

An error under `/api/`, and a 401 at `/mcp`, is a JSON object with one field, a line saying what went wrong:

```json
{"error": "wrong name or password"}
```

| Status | Meaning |
|--------|---------|
| 400 | The body is not the JSON the route takes (not JSON, the wrong shape, a field the route does not take, or more than one value), or what it holds is refused, such as a project field that holds what a project may not, which the line names, or an action the task's or the batch's state makes meaningless, or a project removal refused because the project has open tasks, or a credential removal refused because a project names it; or the query names a project or a status that does not exist; or a query value or header that must be a whole number, a boolean or one of the words its route names is not one, or is absent when the route requires it; or a write to a batch names no `version`; or an image's `name` is not 1 to 255 bytes once cleaned, or is `.` or `..`, or its upload ended before its body did. |
| 401 | The request has neither a known API token nor a live session cookie, or, at `/mcp`, no known API token; or a login named the wrong name or password. |
| 403 | The request has the session cookie, is not `GET` or `HEAD`, and lacks `X-CAVU-CSRF`. |
| 404 | No route matches the method and the path, the id in the path names nothing, or the task the query names does not exist; or the task shows no change, or the change's file is gone; or the task has no image with the id. |
| 409 | The write conflicts with what is stored: another project has the name, or events kept being recorded on the task between an action's or an edit's read and its write every time the server tried. Or a write to a batch names a version that is not the batch's, or events kept being recorded on a task the write checks between its read and its write every time the server tried; read the batch again. Or a task restoration overlaps removal of its project, or the container runtime would not remove the project's volumes. Nothing was written; send it again. Or an image was sent to a task that is cancelled or has been started since creation or restoration, and is not kept. |
| 413 | The body is larger than 1 MiB, or an image's is larger than 10 MiB or would take the task's images past 32 MiB together. |
| 415 | An image's first bytes are not those of a PNG, JPEG, GIF or WebP. |
| 429 | Too many failed logins; `Retry-After` gives the seconds to wait. |
| 500 | The server failed. It logs the cause; the answer holds no detail. |

## Routes

### `GET /api/health`

Needs no authentication. Answers 200:

```json
{"status": "ok", "version": "dev"}
```

### `POST /api/auth/login`

Needs no authentication. The body names the user that `cavu user set` created:

```json
{"name": "ada", "password": "correct horse battery"}
```

Answers 204 with the session cookie, or 401 for a wrong name or password. From the third failed login for a name from one address, logins for that name from that address are refused with 429 for a while: 1 second, doubling with each further failure, up to 5 minutes. A successful login clears the count, and so does a restart of the server. The address is the host of the connection; no forwarded header changes it.

### `POST /api/auth/logout`

Ends the session of the cookie the request carries and answers 204 with the cookie expired. A request with a bearer token and no cookie ends nothing.

### `GET /api/projects`

Answers 200 with every project that is not removed, ordered by name:

```json
{"projects": [{"id": 1, "name": "web", "...": "..."}]}
```

### `POST /api/projects`

Creates a project. The body holds `name`, `repo_url` and any of the other fields a request sets (see [The project](#the-project)); `base_branch` is `main` when left out. Answers 201 with the project, 400 when a field holds what a project may not, or 409 when another project has the name.

### `GET /api/projects/{id}`

Answers 200 with the project.

### `PATCH /api/projects/{id}`

Changes the fields the body names and keeps the others: a field left out or sent as null keeps its value, unlike a setting, which null unsets. `switches`, `caps` and `secrets` merge per key; every other field replaces its whole value, so `""`, `[]` or `{}` empties one that may be empty. The name cannot change, since the project's secrets are stored under it. An edit of anything a baseline rests on clears the baseline: the repository, the base branch, the setup or verify command, the waiver, the tool versions, the environment or the secret variables. Answers 200 with the project.

### `DELETE /api/projects/{id}`

Removes the project, as `cavu project remove` does: its cache and mirror volumes and its secrets. Its tasks, with their events and artifacts, stay, and its finished tasks still show its name. Answers 204 with no body. A removed project answers 404 on every project route, and its name can be used for a new project. Answers 400 while the project has an open task or a pending restoration, with the line naming them, and 409 when the container runtime would not remove the volumes, with the runtime's error in the line; the project and its secrets stay, and removing it again finishes the job. There is no undo.

### `POST /api/projects/{id}/check`

Asks for an environment check, the one `cavu project check` runs, which the server starts as soon as it can. Answers 202 with the project. `check.requested_at` stays set until a check that started after the request ends; a request made while a check runs is kept, and the check runs again. `check.started_at` is set while the server's check of the project runs.

### The project

```json
{"id": 1, "name": "web", "repo_url": "https://github.com/acme/web.git", "base_branch": "main",
 "setup_command": "npm ci", "verify_command": "npm test", "verify_waived": false,
 "tool_overrides": {"node": "22"}, "egress_hosts": ["registry.npmjs.org"], "env": {"CI": "1"},
 "secret_vars": ["NPM_TOKEN"],
 "switches": {"continuations": true, "publish": true, "readiness": true, "review": true,
              "screen": true, "verify_fix": true, "web_tools": false},
 "caps": {"task_timeout_minutes": "60"},
 "no_ci": false, "ignored_checks": ["lint"], "review_bots": ["copilot[bot]"],
 "forge_credential": "",
 "import_issues": true, "import_since": "2030-01-02T03:00:00Z", "issue_images": false, "import_fault": "", "import_fault_at": null,
 "runnable": true,
 "baseline": {"commit": "4b825dc", "passed": true, "at": "2030-01-02T03:04:05Z", "output": ""},
 "check": {"requested_at": null, "started_at": null, "tools": ["node"], "ignored_tools": [], "node_manifests": ["package.json"],
           "failed_step": "", "verify_suggestion": "npm test", "fault": "", "commit": "4b825dc", "output": ""}}
```

A list is `[]` and a map `{}` when empty, never null. These fields are set by a request, `name` only when the project is created:

| Field | Meaning |
|-------|---------|
| `name` | 1 to 40 of `a-z`, `0-9` and `-`. |
| `repo_url` | The repository's `https://` URL. |
| `base_branch` | The branch tasks start from. |
| `setup_command` | The command that prepares the workspace, such as installing dependencies; `""` for none. |
| `verify_command` | The command whose exit code decides whether a change passes. |
| `verify_waived` | `true` when a person checks every change instead. A project may not have both a verify command and a waiver, so a change from one to the other names both fields. |
| `tool_overrides` | Tool name to version, over the versions the repository names. |
| `egress_hosts` | The hosts the setup command, the agent and verify may reach. |
| `env` | Variables for the setup command, the agent's sessions and verify. |
| `switches` | Switch name to `true` or `false`. |
| `caps` | `task_timeout_minutes`, `task_max_turns` or `task_budget_usd` to a value that setting takes, for the project's own tasks over the instance's setting. An empty value removes the cap. |
| `no_ci` | `true` when the repository has no CI. |
| `ignored_checks` | The checks the project ignores, each by its name as GitHub shows it. |
| `review_bots` | The project's review bots, each by its login as GitHub shows it: a GitHub App's bot is written `name[bot]`, and a name without `[bot]` is a user's account. |
| `forge_credential` | The named GitHub credential the project's runs and calls use; `""` for the default (`forge_token`, or `forge_app_id` with `forge_app_key`). A name no credential has is refused. |
| `import_issues` | `true` to take in the issues filed on the repository from now on, each as a draft held for its screen ([Issues](tasks.md#issues)); `false`, the default, to stop. A look whose answer comes after import was turned off or on again, or after `repo_url` changed, takes in nothing. Turned on while off, it starts a new window: only issues GitHub created after that moment come in. Turned on while on, it keeps its window. |
| `issue_images` | `true` to fetch, screen and attach the images an imported issue shows; `false`, the default, to leave them out. |
| `secrets` | Variable to value, for the setup command. Each value is sealed as the secret `project.<name>.<VAR>` and the variable added to `secret_vars`; an empty value removes both. It is never given back. |

The others are the server's:

| Field | Meaning |
|-------|---------|
| `id` | The project's id. |
| `secret_vars` | The variables whose values are sealed. |
| `switches` | Every switch and its state, the defaults included. |
| `import_since` | When `import_issues` was last turned on, as a UTC time: issues GitHub created after it are imported. Null while import is off. |
| `import_fault`, `import_fault_at` | The error the newest look for the project's new issues met, such as GitHub refusing the credential Issues read, and when the looks first met it, as a UTC time; `""` and null once a look answers, and cleared as import is turned off or on or the project is pointed at another repository. |
| `runnable` | Whether the project's tasks may start: the baseline passed, or verify is waived. |
| `baseline` | The verify command's result on the base commit at the newest check that ran it, or null. |
| `check` | The newest check that ended: the tools it found and ignored, the `package.json` files that made it install Node (`node_manifests`, each by its path from the repository's root, at most five, the shallowest first), the step that failed, the verify command the repository suggests, the error it met (`fault`), the base commit and the output. `requested_at` is the time of a check asked for and not yet answered, or null. `started_at` is the time the server started the check of the project that runs now, or null: a check asked for and not yet started waits for a free slot and for any other project's check to end, since one check runs at a time. |

### `GET /api/settings`

Answers 200 with every key `cavu settings set` takes whose value is not empty, whether each instance secret is set, every named GitHub credential, the key a browser subscribes to notifications with, every settable key's default, every switch's default, the most an image of a task may hold, and the most a task's images may hold together:

```json
{"settings": {"endpoint_mode": "subscription", "model_work": "sonnet"},
 "secrets": {"endpoint_credential": true, "forge_token": false, "forge_app_key": false},
 "forge_credentials": [{"name": "acme-org", "kind": "token"}, {"name": "work-app", "kind": "app", "app_id": 482913}],
 "push_key": "BCVxsr7N_eNgVRqvHtD0zTZsEc6-VV-JvLexhqUzORcxaOzi6-AYWXvTBHm4bjyPjs7Vd8pZGH6SRpkNtoIAiw4",
 "defaults": {"concurrency": "3", "verify_timeout_minutes": "10", "model_review": "", "...": "..."},
 "switches": {"continuations": true, "verify_fix": true, "web_tools": false, "readiness": true, "review": true, "publish": true, "screen": true},
 "image_max_bytes": 10485760, "task_images_max_bytes": 33554432}
```

A value stored as a JSON object is given as that object, and any other as a string. A secret's value is never given. `forge_credentials` lists the named credentials by name, each with its `kind` (`token` or `app`) and, for an App, its `app_id` as a number; it is `[]` when there are none, and a credential's secret is never given or shown as set. `push_key` is the public half of the instance's VAPID key (RFC 8292), the uncompressed P-256 point in base64url, for a page to subscribe with as its `applicationServerKey`. CAVU makes the key once, when it opens a data directory that has none, and keeps it, sealed, as the secret `push.vapid_key`. `defaults` has every key `cavu settings set` takes, its default as text; a key with none is `""`, as is one that falls back on another key (`model_review` on `model_work`) or that is off when unset. `switches` has every switch a project has, at its default. `image_max_bytes` is the size in bytes over which `POST /api/tasks/{id}/images` refuses an image, and `task_images_max_bytes` the size in bytes over which it refuses one that would take the task's images past it together.

The model and effort fields in `settings` belong to the selected harness. The optional top-level `other_models` object holds the other harness's nonempty `model_work`, `effort_work`, `model_review`, `effort_review`, `model_strong` and `effort_strong` strings. It is absent when none are set.

When a Claude credential is stored, `endpoint_credential_mode` identifies its mode, or is empty if still unbound. An owner session also receives `chatgpt` with `state` (`disconnected`, `connected`, `declined` or `reconnect`), an optional account `label`, `registered` when a registration exists and an optional `error`. Only the initiating session sees `attempt` with an `id`, `expires_at`, a private `url` while awaiting sign-in or a `candidate` label while awaiting confirmation. Poll this read until the attempt ends or expires. Responses must not be cached. With Codex selected, the optional top-level `claude_endpoint_mode` is the mode to restore when switching back to Claude Code.

### `PATCH /api/settings`

Sets settings, instance secrets and named GitHub credentials; any part may be left out:

```json
{"settings": {"model_work": "opus", "effort_work": null}, "secrets": {"forge_token": "..."},
 "forge_credentials": {"acme-org": {"token": "..."}, "work-app": {"app_id": 482913, "app_key": "..."}, "old": null}}
```

A setting's value is a string, null or a JSON object, which is stored as its text; null or `""` unsets the key. A secret is `endpoint_credential`, `forge_token` or `forge_app_key`, sealed at rest; `""` removes it. A credential's name is 1 to 40 of `a-z`, `0-9` and `-`. An object adds the credential or replaces it whole, and its kind follows from its fields: `token` alone is a token, and `app_id` of 1 or more with `app_key` is an App. `null` removes it, which is refused when no credential has the name or when a project names it, the line naming the projects. Every value is checked before anything is written: a key that cannot be set, a value of another kind or one the server would not read, another secret, or a credential change that is refused (a name outside the rule, an object that is neither a token nor an App id with its key, a removal refused) refuses the whole request with 400. Answers 200 with the settings as `GET` gives them.

The settings, secrets and credential changes commit together. The default `harness` is `claude-code`. A change such as `{"settings":{"harness":"codex"}}` restores that harness's saved models and efforts. Any model or effort fields in the same request override those choices. Include a nonempty `model_work` if the target has none saved. Explicitly selecting `codex` requires a connected account and uses `endpoint_mode` of `subscription`. A refused change leaves all values intact.

When editing a harness's settings, pass the harness that was active when the form loaded in the optional top-level `expected_harness` field. For example, `{"expected_harness":"claude-code","settings":{"effort_work":"high"}}` returns 409 and leaves the settings unchanged if another session switched to Codex.

For connection management, send a separate request such as `{"chatgpt":{"action":"login"}}`. Only the signed-in browser session can use these actions. Bearer requests are refused even with a cookie. The response has the same shape as the settings read.

| Action | Effect |
| --- | --- |
| `login` | Start sign-in or reconnect the registered account. |
| `switch` | Start sign-in for a new registration. Confirm the verified identity before replacing an existing registration. |
| `confirm`, `cancel` | Include `attempt` beside `action`, set to the attempt ID. A stale or conflicting operation returns 409. |
| `models` | Return `chatgpt.models`, an array of `id` and `name` pairs, on success. |
| `logout` | Disconnect locally and attempt revocation. Check `chatgpt.error` for any follow-up. |

### `GET /api/tasks`

Answers 200 with every task but a replay's shadow tasks, oldest first:

```json
{"tasks": [{"id": 7, "project": "web", "title": "Add a footer", "status": "blocked", "needs_you": true, "needs": "answer",
            "needs_you_since": "2030-01-02T04:00:00Z", "stop_reason": "question",
            "waiting": "", "waiting_until": null, "pull_request_ready": false, "created_at": "2030-01-02T03:04:05Z",
            "batch": null, "excerpt": "Below the fold, on every page.", "image_count": 0, "depends_on": [3], "issue": null}]}
```

The query `project=NAME` keeps the tasks of one project, `status=STATUS` the tasks with one status, or with any of several separated by commas (`status=draft,queued`), `needs_you=true` the tasks that need a person, and `batch=none` the tasks that are in no [batch](#the-batch). `order=newest` lists the newest first; `order=oldest` is the default. `limit=N` keeps the first N of the tasks the other queries keep, so `limit=20&needs_you=true` is 20 tasks that need a person; 0 or absent keeps every one. There is no cursor: a longer list is a larger limit. A project that does not exist, a status that is not one of [the task's](#the-task), a `needs_you` that is not a boolean, an `order` that is neither `oldest` nor `newest`, a `batch` other than `none`, or a `limit` that is not a whole number is 400. `stop_reason` is the open stop's reason, else `""`; `pull_request_ready` is the `ready` of the task's `pull_request`, false for a task with none; `needs`, `needs_you_since`, `waiting`, `waiting_until`, `batch` and `issue` are the task's; `excerpt` is the first line of the body that is not blank, trimmed and cut to 160 characters, `""` for none; `image_count` is the number of the task's images; and `depends_on` holds the ids of the tasks it depends on, those of its `dependencies`, in id order, `[]` for none.

### `POST /api/tasks`

Creates a draft task, with the requester `api`:

```json
{"project": "web", "title": "Add a footer", "body": "Below the fold, on every page.", "depends_on": [3], "start": true}
```

`title` is required: at most 200 characters, with no line break or other control character. `depends_on` names the tasks that must be done before this one runs. With `start` set to `true` the task is started as well, which its project must allow (the project's `runnable`); when it does not, nothing is created. Answers 201 with the task, or 400 when the project does not exist, a field holds what a task may not, a dependency does not exist, or the project is not runnable for a start.

### `GET /api/tasks/{id}`

Answers 200 with the task.

### `PATCH /api/tasks/{id}`

Changes the `title`, `body` or `depends_on` the body names and keeps the others: a field left out or sent as null keeps its value, unlike a setting, which null unsets. The value kept is the one stored when the edit is committed, so two edits of different fields made at the same time both stand. `""` empties the body; `depends_on` replaces the whole list, and `[]` removes every dependency. `remove_images` names the ids of the task's images to remove:

```json
{"title": "Fix the save button", "remove_images": [4]}
```

Only a draft can be edited: a new or restored task, until it is started or cancelled. The start is the cutoff, not the first run, so a started task that waits in the queue, for a dependency or a free slot, can no longer be edited. An edit written before the start is recorded is in the task the start begins, whose run waits for every dependency the edit named; an edit that comes after the start is refused and changes nothing. A draft whose imported issue is held for its screen ([the task](#the-task)'s `issue`) refuses a change of its title or body, and of its images here and at `POST /api/tasks/{id}/images`, with 400 until the issue passes or is approved. An edit of a started or cancelled task is 400, and so is a title or dependency that `POST` refuses, a dependency that is the task itself or leads back to it, or any dependency of a task in a [batch](#the-batch), which gives it its order. An id in `remove_images` that names no image of the task is 404. Changes to the title, body, dependencies and requested image removals are committed together. If the edit answers 400, 404 or 409, none of its changes is applied. Answers 200 with the task.

### `POST /api/tasks/{id}/actions`

Records a person's action on the task:

```json
{"action": "answer", "text": "Link the privacy page and the contact page."}
```

| Action | What it does | Refused when |
|--------|--------------|--------------|
| `start` | Starts a draft task, which can no longer be edited until it is cancelled and restored; a task already started is left as it is. | The task is cancelled, it is a draft in a batch, which starts it in its turn, it was imported from an issue that has neither passed its screen nor been approved, its project is not runnable, or its images hold more than 32 MiB together, as only images kept before that limit can; remove images to start it. |
| `answer` | Answers the question that stopped the task with `text`. | The task has no open question, or `text` is blank. |
| `retry` | Clears the open stop, so the task carries on; on a draft imported from an issue whose newest screens gave no verdict, screens the issue again at once and restarts their count, starting nothing. | The task is cancelled, or has no open stop and no such screen. |
| `cancel` | Cancels the task, and takes it out of its batch. | The task is cancelled or done, or it is in a batch that has started. |
| `restore` | Returns the cancelled task to an editable draft. If its run still has resources to release, restoration finishes automatically after cleanup. | The task has any other status, its project has been removed, or it is a replay’s copy of a task. |
| `done` | Records that the task's change was merged. | The task is not `in_review`, has a pull request, or is in a batch, whose pull request's merge makes it done. |
| `approve` | Releases the draft of an issue the screen flagged as an ordinary draft, with the images the screen read. It starts nothing. Only under the session cookie, as the web app sends it: the decision is the owner's, so a request an API token authorizes is 403, and `cavu task approve` on the server's host makes it too. | The task was not imported from an issue, is cancelled, or its issue is not flagged. |
| `dismiss` | Closes the import of an issue the screen flagged: the task is cancelled for good, no restore brings it back, and the issue is never imported again. Under the session cookie alone, as `approve`. | As `approve`. |

Only `answer` reads `text`. No MCP tool approves or dismisses an issue: the decision is a person's. Answers 200 with the task, 400 for an unknown action or one that is refused, 403 for `approve` or `dismiss` that an API token authorized, or 409 if the project is being removed during restoration or events kept being recorded on the task, such as the server's own progress, between the action's read and its write every time the server tried. A 409 records nothing and the request may be sent again.

### The task

```json
{"id": 7, "project": "web", "title": "Add a footer", "body": "Below the fold, on every page.", "requester": "api",
 "created_at": "2030-01-02T03:04:05Z", "status": "blocked", "batch": null, "last_event_id": 52, "needs_you": true, "needs": "answer", "needs_you_since": "2030-01-02T04:00:00Z",
 "waiting": "", "waiting_until": null,
 "dependencies": [{"id": 3, "status": "done"}],
 "stop": {"reason": "question", "explanation": "Which pages should the footer link to?", "action": "answer", "resets_at": null},
 "questions": [{"question": "Which pages should the footer link to?", "suggested_answer": ""},
               {"question": "Should it show the year?", "suggested_answer": ""}],
 "review": {"rounds": 1, "failed": "",
            "open": [{"severity": "important", "where": "footer.html:10", "what": "The footer covers the cookie banner.",
                      "why": "A visitor cannot dismiss the banner."}],
            "minor": []},
 "images": [{"id": 4, "name": "save-button.png", "type": "image/png", "size": 48213}],
 "pull_request": null, "change": null, "turns": 33, "duration_ms": 226000, "cost_estimate_usd": 0.325, "cost_missing_sessions": 0,
 "usage": [{"source": "proxy", "model": "claude-haiku-5-5", "input": 21000, "output": 18000, "cache_read": 160000,
            "cache_write": 9000, "cost_estimate_usd": 0.325}],
 "budget": {"turns": 33, "max_turns": 1000, "minutes": 4, "max_minutes": 300, "usd": 0.29, "max_usd": 5, "day_usd": 1.75, "max_day_usd": 20},
 "issue": null}
```

A list is `[]` when empty, never null.

| Field | Meaning |
|-------|---------|
| `id` | The task's id. |
| `project` | The name of the task's project. |
| `title`, `body` | What the task asks for. |
| `images` | The task's images, in the order they were added, each with its `id`, its `name`, its `type` (`image/png`, `image/jpeg`, `image/gif` or `image/webp`) and its `size` in bytes. `GET /api/tasks/{id}/images/{image}` serves one. |
| `requester` | What created the task: `cli` for a `cavu task add`, `api` for `POST /api/tasks`, `mcp` for the MCP tool `create_task`, `github` for the import of an issue. |
| `created_at` | When the task was created. |
| `status` | Where the task stands: `cancelled` from cancellation until restored, started or not; else `draft` until started; `done` once its change is merged; `blocked` while a stop is open; `in_review` once its change is exported, or while it has a pull request and no run is open; `queued` while no run is open; else `running`. |
| `batch` | The task's place in a [batch](#the-batch), or null for a task in none: the batch's `id` and `name`, the task's `position` in it from 1, and the batch's `size`. |
| `restore` | `available` when this cancelled task can be restored, or `pending` while its run releases resources. Omitted for other tasks, including those of removed projects and replay copies. |
| `last_event_id` | The newest task event included in this view, excluding progress events. Omitted for a task with no such event. |
| `needs_you` | Whether the task waits for a person: it is `blocked` on a stop that only a person clears, which is any stop except a usage limit with a scheduled check or reset, and a `sandbox` stop or a failed model endpoint while CAVU still retries it; its `pull_request` is `ready`, which for a task of a batch counts only on the batch's newest verified task, the one item for the batch's pull request; or it is `in_review` with an exported change and no pull request, as with the switch `publish` off, once no run is open (while the exported run is still open, before its publish or finish, it does not), which waits for a person to take the change and record `done`. |
| `needs` | In what way the task needs a person: `answer` or `retry`, the `action` of its stop; `review`, when its `pull_request` is `ready` and it needs you for it, as `needs_you` says; `take`, when its change was exported with no pull request; `flagged`, a draft whose issue the screen flagged, which `approve` or `dismiss` settles; `screen`, a draft whose issue needs another screen after an access or capability refusal, a persistent usage limit, three failed screens, three consecutive interruptions by a peer pause, or a spent money cap. Use `retry` to screen again with the whole cap; else `""`. It is `""` exactly when `needs_you` is false. |
| `needs_you_since` | When the task came to need a person, as a UTC time, null when `needs` is `""`: the time of the stop for `answer` and `retry`; the end of the newest run for `take`; for `review` the later of the newest look at the pull request and the end of the newest run; the end of the screen that flagged the issue, or of the newest screen that gave no verdict, for `flagged` and `screen`. |
| `waiting` | Why a task that would act does not, such as a draft of a started batch whose turn has not come, a draft whose issue waits for its screen or for another after one that gave no verdict, a dependency that is not done, a usage limit that has not reset, another task's stop on the model endpoint, or every slot taken; for a task whose pull request CAVU watches, what the watch waits for, or the error of the last look at the pull request and when the next look comes; else `""`. |
| `waiting_until` | When the wait in `waiting` ends on a clock: the reset or next check of this task's usage limit or a peer's limit, the next try after a fault, the next screen of an issue after one that gave no verdict, local midnight under a spent daily cap, or the end of the time the pull request's checks are given to start or to finish; else null. |
| `dependencies` | The tasks that must be done before this one runs, each with its `id` and its `status`. `POST` and `PATCH` take their ids as `depends_on`. |
| `stop` | The open stop, or null: its `reason` (`question`, `environment`, `verify_failed`, `budget`, `timeout`, `no_change`, `agent_error`, `usage_limit`, `endpoint`, `sandbox`, `cancelled`, `dependency`, `images`, `push_rejected`, `ci_failed`, `ci_timeout`, `no_checks`, `conflict`, `taken_over` or `changes_requested`), a one-line `explanation`, the one `action` that clears it (`answer`, `retry`, or `none` for a stop that a clock ends or that stays), and `resets_at`, the provider's reset time for a usage limit, else null. When a reset is unknown, an optional `next_check` gives the time CAVU will try again. |
| `questions` | While the open stop is `question`, every question the agent asked, of which the explanation holds the first, each with the `suggested_answer` the agent would assume, `""` where it gave none; else `[]`. |
| `review` | The newest run's review, or null until a review gives a verdict or fails to give one: `rounds`, the fix rounds after its findings since a person last acted; `failed`, why the newest review gave no verdict, else `""`; `open`, the critical and important findings left open; and `minor`, the minor ones, which never start a fix round. A finding has a `severity` (`critical`, `important` or `minor`), `where`, `what` and `why`. A review that a usage limit, a timeout or the like cut short shows as the stop instead. |
| `pull_request` | The task's pull request on GitHub, or null until a run publishes after creation or restoration: its `number`, `url`, `branch` and `head`, the commit CAVU has on the branch; `state`, `open`, `merged` or `closed` as CAVU's newest look at the pull request shows it, `open` before any look; `checks`, `none`, `pending`, `passed` or `failed`, the checks of `head`, where `""` means they were not read yet, as between a publish and the first look at it or when the newest look shows another commit; `failed_checks`, the names of the failed ones, `[]` for none; and `ready`, true only when the newest look shows `head`, the pull request is open and no draft, no request of a reviewer is waiting for a follow-up run, its checks are `passed` (or `none`, on a project with `no_ci`), and the task waits for a person: no run or stop is open, and it is neither done nor cancelled. A task of a batch shows the batch's `pull_request`, as [the batch](#the-batch) has it, with only `head` its own: the commit the task's own publish left on the branch, `""` before it published. |
| `change` | The change the task shows, or null: the export CAVU published last whenever the task has a pull request, in the middle of a fix run too, else the newest exported change. After a retry that gave the branch back to CAVU (a takeover, or a conflict a person resolved) the pull request's `head` is the person's commit and `change` is still CAVU's last export, so the two differ until CAVU publishes again. Its fields: its `head_commit`, the number of `files_changed`, `diff_stat`, git's summary of the diff: a line per file, a long list cut short, then the totals, and `flagged`, the paths a person should know of before a merge, at most 20 in each list and `[]` for none: `workflows`, a path under `.github/workflows/`; `instructions`, a file named `AGENTS.md`, `AGENTS.override.md` or `CLAUDE.md`, or a path under `.claude/`, `.codex/` or `.agents/skills/`, in any directory; and `large`, a file the change adds that is over 1 MiB. The first two name a path the change deletes too, and a rename counts as deleting the old path and adding the new one. |
| `turns` | The turns of all the task's agent sessions. |
| `duration_ms` | The milliseconds from the most recent start to the last event of that attempt, excluding agent progress. A restored draft keeps the previous duration until started again. A task that has never started shows 0. |
| `cost_estimate_usd` | The subtotal of known estimates at list prices. Ignore it when `cost_unavailable` is true. |
| `cost_missing_sessions` | How many sessions, reviews and screens lack a cost estimate. |
| `cost_unavailable` | True when no estimate can be shown. Omitted otherwise. |
| `agent` | Present for a claimed run. Its `harness`, `model`, `model_review`, `model_strong` and optional `effort`, `effort_review`, `effort_strong` use the effective choices for each role. |
| `usage` | The tokens of the whole task, a row per `source` and `model`: `input`, `output`, `cache_read` and `cache_write`, and the row's `cost_estimate_usd`. The source is `proxy` for paid gateway calls, `agent` for Claude Code's own subscription totals, or `subscription` for Codex responses counted by the proxy. Only `proxy` rows count towards money caps. Ignore the cost field of a `subscription` row. Its `input` excludes `cache_read`. |
| `budget` | What the task used since a person last started, answered, retried, cancelled or restored it, of what it may: `turns` of `max_turns`, and `minutes` of `max_minutes`, the time its sessions and reviews ran, in whole minutes. While a money cap on the task is in force, which is only in key mode, `usd` of `max_usd`, its spend at `model_prices`; else both are left out. Likewise while the daily cap is in force, `day_usd` of `max_day_usd`, what every task spent in the server's local day. A task the daily cap holds says so in `waiting`. |
| `issue` | The GitHub issue the task was imported from, or null for a task a person or an agent filed: its `number` and `url`; `screen`, where its screen stands, `screening` until a screen gives a verdict, `passed`, `flagged`, `approved` after a flag, or `dismissed`; `screening`, true while a screen runs; `trigger`, what in the issue set off a flag, else `""`; `failures`, the consecutive attempts without a verdict since import or retry, excluding the first two consecutive interruptions by peer tasks; and `failure`, why the newest of them gave none, else `""`. Only a `passed` or `approved` issue lets its draft start or join a batch. |

### `GET /api/tasks/{id}/events`

Answers 200 with a page of the task's events, oldest first, or newest first with the query `order=newest` (`order=oldest` is the default):

```json
{"events": [{"id": 42, "task_id": 7, "run_id": 3, "...": "..."}]}
```

The query `after=ID` starts the page after the event with that id, or under `order=newest` below it, and `limit=N` sets how many events the page holds at most: 200 when it is left out or 0, and never more than 1000. `agent=false` leaves out the events whose `actor` is `agent`, the agent's progress (`agent_text`, `agent_tool` and `rate_limit`); `agent=true` is the default. A client pages in either order by sending the id of the last event it got as `after`, until a page comes back empty. An `after` or `limit` that is not a whole number, an `order` that is neither `oldest` nor `newest`, or an `agent` that is not a boolean is 400.

### `GET /api/tasks/{id}/change`

Answers 200 with the task's exported change as a file, the one `change` shows (for a task with a pull request, the export CAVU published last). The query `format` is required: `diff` answers the diff (`git diff --binary`) as `text/x-diff` with `Content-Disposition: attachment; filename="task-ID.diff"`, and `bundle` answers the git bundle as `application/octet-stream` with `filename="task-ID.bundle"`. The file is streamed, never read whole, and the route honours `Range` and `HEAD`. A GET needs no CSRF header, so a link carrying the session's cookie downloads it. A `format` that is absent or neither is 400; a task that does not exist, or shows no change, or whose file is gone, is 404.

### `POST /api/tasks/{id}/images`

Adds an image to the task. The body is the file itself, and the query `name` its file name: `POST /api/tasks/7/images?name=save-button.png`. The type is read from the file's first bytes, whatever its name or the request's `Content-Type` says, and must be `image/png`, `image/jpeg`, `image/gif` or `image/webp`; any other is 415. The file is kept as it is sent, never decoded or changed, and is at most `image_max_bytes` (10 MiB): a larger one is 413. A task's images hold at most `task_images_max_bytes` (32 MiB) together: an image that would take them past it is 413 and is not kept, also when it is one of several sent at once. The name is the part after the last `/` or `\`, without control characters, and must then be 1 to 255 bytes and not `.` or `..`, else 400. A draft accepts images until it is started or cancelled, the same cutoff `PATCH` has; after that the upload is 409 and the image is not kept. Answers 201 with the image as the task's `images` shows it:

```json
{"id": 4, "name": "save-button.png", "type": "image/png", "size": 48213}
```

The same file sent twice is two images, which share what is kept on disk. No MCP tool or `cavu` verb takes an image, and `PATCH /api/tasks/{id}` and `edit_task` only remove them.

### `GET /api/tasks/{id}/images/{image}`

Answers 200 with the image's file, as its stored `type`, with `X-Content-Type-Options: nosniff` and `Content-Disposition: inline` with its name; with the query `download=1`, `Content-Disposition: attachment` with its name, so a browser saves it. The route honours `Range` and `HEAD`, and a GET needs no CSRF header, so an `<img>` on a page with the session's cookie shows it. Every answer that serves the file, whole, in part or to a `HEAD`, carries `Cache-Control: no-store`, so no cache hands it to a request the server has not checked. A task that does not exist, or has no image with the id, is 404.

### `GET /api/events`

Answers 200 with a stream of [server-sent events](https://html.spec.whatwg.org/multipage/server-sent-events.html) (`Content-Type: text/event-stream`) that carries the events of every task as they are recorded, or those of one task with the query `task=ID`. Each event is one message: `id:` the event's id, `data:` the event as one line of JSON, then a blank line.

```
id: 42
data: {"id":42,"task_id":7,"run_id":3,"at":"2030-01-02T03:04:05Z","type":"agent_text","actor":"agent","payload":{"text":"Adding the footer."},"text":"Adding the footer."}

```

The stream starts after the event named by the header `Last-Event-ID`, else by the query `after=ID`, else after the newest event when the request arrives. It opens with a message that holds only that id (`id: 41` and a blank line) and carries no event. A client that reconnects with the id it got last, as a browser's `EventSource` does, misses no event and gets none twice, even when it drops before its first event. The server looks for new events once a second and sends them in id order, and sends a comment line, `:`, every 15 seconds. The stream's answer carries `Cache-Control: no-store` and `X-Accel-Buffering: no`, which keeps a proxy such as nginx from holding the events back. The stream ends when the client leaves or the server stops. With the query `device=ID`, the id [`PUT /api/push`](#put-apipush) answered, the device counts as looked at while the stream is open and its page last said it has focus. The server keeps the focus in memory, so after `cavu serve` starts again a device counts as looked at only once its page says again that it has focus. A `task` that does not exist is 404; a `task`, a `device`, or the `Last-Event-ID` or `after` the stream starts after, that is not a whole number is 400.

### The event

An event is one fact in a task's history, recorded once and never changed:

```json
{"id": 42, "task_id": 7, "run_id": 3, "at": "2030-01-02T03:04:05Z", "type": "agent_text", "actor": "agent",
 "payload": {"text": "Adding the footer."}, "text": "Adding the footer."}
```

| Field | Meaning |
|-------|---------|
| `id` | The event's id. Ids rise with every event recorded, over all tasks. |
| `task_id` | The id of the event's task. |
| `run_id` | The id of the run the event belongs to, or null. |
| `at` | When the event was recorded, to the millisecond. |
| `type` | What happened, such as `task_started`, `agent_text` or `stopped`. |
| `actor` | Who recorded it: `user`, `engine`, `runner` or `agent`. |
| `payload` | The event's details, a JSON value whose shape the type sets. |
| `text` | One sentence that tells the event, for a person; the sentence `cavu task run` prints after the clock and the type. |

Of the payloads, a client may rely on these fields and no others:

| Type | Payload fields |
|------|----------------|
| `verify_ended` | `result` (`passed`, `failed`, `timeout` or `waived`), `command`, `exit_code`, `output`, what the command printed, its middle cut out when it is long, and `duration_ms`. |
| `prepared` | `node_manifests`, the `package.json` files that made the setup install Node, each by its path from the repository's root, at most five, the shallowest first; left out when none. |
| `prepare_failed` | `step`, the step that failed (`clone`, `toolchain`, `setup` or `baseline`), and `output`. |
| `session_ended` | `summary`, the agent's summary of the session, `""` when it gave none; `assumptions`, the choices it made without asking, a list that may be null; and `where_to_look`, the parts of the change a reviewer should read first, left out when it named none. |
| `agent_started` | `version`, the binary version reported when the agent session starts. |
| `run_started` | `selection` holds `harness`, `mode`, `model`, `model_review`, `model_strong` and any `effort`, `effort_review`, `effort_strong` and opaque `connection` reference. Earlier events may omit it. `start`, for a task of a batch, the commit its change starts from: the batch's last verified commit when the task's first run began, the same in each later run; left out for a plain task and for a task that began before any task of its batch was verified, which starts from the base commit. |
| `published` | `section`, for a task of a batch, its own part of the text of the batch's pull request, in Markdown, rendered at the publish; left out for a plain task. |
| `described` | `tasks`, how many of the batch's tasks, from the first, the text CAVU wrote on the batch's pull request holds; and `complete`, true when it says the batch is complete, else left out. |
| `task_started` | `batch`, the name of the batch whose turn started the task, left out for a person's start. |
| `human_cancelled` | `batch`, the name of the batch the task was cancelled through, and `why`, a sentence saying why; both left out for a cancel of the task itself. |
| `merged` | `batch`, the name of the batch whose pull request's merge held the task's change, left out for a person's `done`. |
| `batch_joined`, `batch_left`, `batch_finished` | `name`, the batch's. |
| `issue_imported` | `number` and `url`, the issue's. |
| `screen_started` | `selection`, as in `run_started`, when CAVU selects a session for the screen. |
| `screen_ended` | `version` when the agent reported one, `outcome` (`pass`, `flag` or `incomplete`), `trigger`, a flag's, and `detail`, why an incomplete screen gave no verdict, each left out when empty; `spent`, true when an incomplete screen found the task's money cap spent and ran none, else left out; `images`, how many of the issue's images it screened and the task got; `left_out`, how many it left out as larger than a task's image may be or of another type, left out when none. |

A task's pull request leaves these events: `publish_started` and `published` for a push of the branch and the pull request opened or updated by it, `pr_observed` for what GitHub showed of the pull request: CAVU's first look since its push, its ready-marking or a person's action, each later look that differs from the last record, and the look before a push that finds the pull request merged or closed or its branch moved by a person, and `ready_started` and `pr_ready` for CAVU marking it ready for review. After a follow-up run for reviewers' requests, `reply_started` and `replied` record CAVU's one comment on the pull request that answers them. `batch_joined` records that the task joined a batch, as the batch was made or its list edited, and `batch_left` that it left one: taken out by an edit or by the batch's `skip`, `finish` or `cancel`, cancelled or restored, with its batch deleted, or by the engine once the batch's pull request was merged or closed; each names the batch. In a started batch the engine records each task's `task_started` in its turn. `described` records a text CAVU wrote on the batch's pull request: the first in the publish that opens it, and each later one after a `describe_started`, on the batch's newest verified task, once a task is verified or the batch is finished early, until the batch's newest `described` says that the batch is complete. `batch_finished`, a person's, on the newest verified task, records that the batch was finished there. A task cancelled through its batch, by a person's `skip`, `finish` or `cancel`, or by the engine once the batch's pull request was merged or closed, has a `human_cancelled` that names the batch and says why; at the merge the engine records a `merged` that names the batch on each task whose change the merge holds. `home_removed` records that the task's home volume was removed after the task finished, was cancelled, or exported its change with no pull request to follow, as with the switch `publish` off. A task imported from an issue opens with `issue_imported`; each screen of the issue records `screen_started` and `screen_ended`, a person's retry of a screen that gave no verdict records `screen_retried`, and a person's decision on a flagged issue `issue_approved` or `issue_dismissed`. A screen's usage is the task's, and counts toward the day's spend.

### `GET /api/batches`

Answers 200 with every batch, oldest first:

```json
{"batches": [{"id": 3, "project": "web", "name": "Image attachments", "status": "blocked", "version": 7, "size": 3, "verified": 1,
              "marks": ["verified", "blocked", "waiting"], "needs_you": true, "needs": "retry", "needs_you_since": "2030-01-02T05:00:00Z",
              "needs_task": 8, "needs_position": 2, "stop_reason": "verify_failed", "task_ids": [7, 8, 9], "waiting": "",
              "pull_request_ready": false, "created_at": "2030-01-02T03:04:05Z", "started_at": "2030-01-02T03:10:00Z"}]}
```

The query `project=NAME`, `status=STATUS`, `order` and `limit=N` keep and order the batches as they do the tasks on `GET /api/tasks`, by the batch's `status`. A project that does not exist, a status that is not one of the task's, an `order` that is neither `oldest` nor `newest`, or a `limit` that is not a whole number is 400. Each row holds the fields of [the batch](#the-batch) before `tasks`.

### `POST /api/batches`

Makes a draft batch of a project's tasks, in the order they are to run:

```json
{"project": "web", "name": "Image attachments", "tasks": [7, 8, 9], "start": true}
```

`name` is required: at most 200 characters, with no line break or other control character. `tasks` names 1 to 50 tasks, each once, and each a draft of the project that is in no batch and has no dependencies. With `start` set to `true` the batch is made started, in the same write, as the action `start` would start it, so its project's switch `publish` must be on; a refused start makes nothing. Answers 201 with the batch, 400 when the project does not exist, the name, a task or the start is refused, or 409 when a task had events recorded between the check and the write every time the server tried.

### `GET /api/batches/{id}`

Answers 200 with the batch.

### `PATCH /api/batches/{id}`

Changes the `name` or the list of `tasks` the body names, from the `version` the client read, which is required:

```json
{"version": 7, "name": "Image attachments", "tasks": [7, 9, 8]}
```

A field left out or sent as null keeps its value. `tasks` is the whole list in order: a task left out is taken out and is a plain draft again, and a task added joins, as on `POST`. The name can change until the batch is started; from then on it is fixed, since it names the pull request and its branch. A task that has started keeps its place, and the others may move or be taken out. A started batch keeps a task that is not verified, and a complete batch takes no change to its list. Answers 200 with the batch, 400 for a name or a list that is refused, or 409 when `version` is not the batch's or events kept being recorded on a task the edit checks every time the server tried. A refused edit writes nothing.

### `POST /api/batches/{id}/actions`

Records a person's action on the batch, from the `version` the client read, which is required:

```json
{"action": "start", "version": 7}
```

| Action | What it does | Refused when |
|--------|--------------|--------------|
| `start` | Starts a draft batch. CAVU then starts its tasks one at a time, in order, each once the task before it is verified: the first from the base branch, and each later one from the commit the task before it verified, into one pull request. A stop of a task holds the batch at that task, and the task's own actions, `answer` and `retry`, carry it on, or the batch's `skip`, `finish` and `cancel`. | The batch has started or has no task, or its project's switch `publish` is off, since a batch puts its tasks' changes in one pull request. |
| `skip` | Cancels the batch's current task, the first that is not verified, while it waits for a person, and takes it out of the batch. The next task then starts from the same verified commit. | The batch has not started, has ended or is complete, its current task does not wait for a person, or that task is the last to verify, which `finish` or `cancel` ends. |
| `finish` | Completes the batch with the tasks it has verified: its current task is cancelled, a running session of it is stopped, and it is taken out with every task behind it, which are plain drafts again. CAVU then writes the pull request's text once more and watches the pull request as a complete batch's, from this moment. | The batch has not started, has ended or is complete, or none of its tasks is verified; `cancel` ends such a batch. |
| `cancel` | Ends the batch: every task of it that started is cancelled, a running session stopped, and stays in the batch; the others are taken out as plain drafts. Its pull request stays open, and CAVU no longer watches it. | The batch has not started, or has ended, or its pull request was merged or closed. |
| `delete` | Deletes a batch that has not started. Its tasks stay, as plain drafts. | The batch has started. |

A delete answers 204 with no body, and every other action 200 with the batch as it is then. An unknown action, or one that is refused, is 400; a `version` that is not the batch's is 409, and nothing is written.

### The batch

A batch is a project's draft tasks put in an order and started once: CAVU runs them one at a time, each from the commit the one before it verified, into one pull request ([Batches](batches.md)).

```json
{"id": 3, "project": "web", "name": "Image attachments", "status": "blocked", "version": 7, "size": 3, "verified": 1,
 "marks": ["verified", "blocked", "waiting"], "needs_you": true, "needs": "retry", "needs_you_since": "2030-01-02T05:00:00Z",
 "needs_task": 8, "needs_position": 2, "stop_reason": "verify_failed", "task_ids": [7, 8, 9], "waiting": "",
 "pull_request_ready": false, "created_at": "2030-01-02T03:04:05Z", "started_at": "2030-01-02T03:10:00Z",
 "tasks": [{"id": 7, "project": "web", "title": "Store images", "status": "in_review", "...": "...", "mark": "verified", "duration_ms": 412000}],
 "complete": false,
 "pull_request": {"number": 12, "url": "https://github.com/acme/web/pull/12", "branch": "cavu/image-attachments", "head": "9fceb02",
                  "state": "open", "ready": false, "checks": "", "failed_checks": []},
 "branch": "cavu/image-attachments",
 "can": {"edit": true, "rename": false, "start": false, "skip": true, "finish": true, "cancel": true, "delete": false},
 "duration_ms": 905000, "cost_estimate_usd": 1.42, "cost_missing_sessions": 0}
```

A list is `[]` when empty, never null.

| Field | Meaning |
|-------|---------|
| `id` | The batch's id. |
| `project` | The name of the batch's project. |
| `name` | The batch's name, the title of its pull request. |
| `status` | Where the batch stands, on the task's scale: `draft` until it is started; `done` once CAVU found its pull request merged; `cancelled` once a person cancelled it or CAVU found its pull request closed; else `blocked` while its current task, the first that is not verified, has an open stop, or `running`, which covers a current task that waits for a slot; once it is complete, the status of its newest verified task. |
| `version` | The batch's version, raised by every write to the batch. A write sends the version it read. |
| `size` | The number of its tasks. |
| `verified` | How many of its tasks are verified. A task is verified from the end of its first run that published its change, and stays verified through later runs and stops. |
| `marks` | Each task's mark, in order: `verified` for a verified task that is neither done nor cancelled, `waiting` for a draft of a started batch, else the task's status. |
| `needs_you`, `needs`, `needs_you_since` | Those of the task the batch waits on, as [the task](#the-task) has them: its current task, or once it is complete its newest verified task. |
| `needs_task`, `needs_position` | The id of that task and its place in the batch from 1 while it needs a person, else null. |
| `stop_reason` | The reason of that task's open stop while it needs a person, else `""`. |
| `task_ids` | The ids of its tasks, in order. |
| `waiting` | The `waiting` of the task the batch waits on. |
| `pull_request_ready` | The `ready` of its `pull_request`, false while it has none. |
| `created_at`, `started_at` | When the batch was made, and when it was started, null before. |
| `tasks` | Its tasks in order, each as `GET /api/tasks` lists it, with its `mark`, `duration_ms`, `turns`, recorded `tokens` including cached tokens and the same optional `agent` as the task. |
| `complete` | Whether a started batch has no task left to verify. Once true, it stays true. |
| `pull_request` | The batch's pull request, with the fields of the task's, or null until a task of it has published: opened by the first task's publish, named after the batch, and pushed to by each later task's. Its `head` is the newest verified task's, and it is `ready` only once the batch is complete. |
| `branch` | The branch of its pull request; before the first publish, `cavu/` and the slug of the name. |
| `can` | What a person can do with the batch now: `edit` its list of tasks until it is complete; `rename` and `delete` it until it is started; `start` it while it is a draft with a task, of a project that publishes; and `skip`, `finish` and `cancel` it when those actions would not be refused. |
| `duration_ms` | The milliseconds from its start to its tasks' newest event, 0 before it is started. |
| `cost_estimate_usd`, `cost_missing_sessions` | The sums of its tasks'. As for a task, `cost_unavailable` signals that there is no estimate. |

### `PUT /api/push`

Registers a browser's push subscription, or updates the one with the same endpoint, and records whether the browser's CAVU page has focus. The body holds the subscription's `endpoint` and `keys`, the origin of the page, and the focus, and nothing else, since a field the route does not take is refused, as on every route:

```json
{"endpoint": "https://push.example.org/send/...", "keys": {"p256dh": "...", "auth": "..."},
 "origin": "https://cavu.example.org", "focused": true}
```

Answers 200 with the id of the device, the same for every call with that endpoint while the device stays registered; an id is never given to another device:

```json
{"id": 3}
```

A later call with the same endpoint replaces the keys and the origin. An `endpoint` that is not an `https` URL with a host, a `p256dh` that is not a P-256 public key, or an `auth` that is not 16 octets, each in base64url, is 400, and the line does not quote the endpoint.

While `cavu serve` runs, it looks every 2 seconds for the tasks that need a person and sends each new need, a task's `needs` with its `needs_you_since`, once, to every registered device but those being looked at: a device whose page last said it has focus while an event stream opened with its id is open ([`GET /api/events`](#get-apievents)). A push is encrypted for the subscription (RFC 8291) and signed with the instance's VAPID key, whose token names the `origin` of a registered page as its subject; it holds `{"title": "Needs an answer · web", "body": "Add a footer", "url": "/tasks/7", "tag": "task-7"}`, at most 2 KiB with the body cut to fit, the title being `Needs an answer`, `Ready for review`, `Stopped` or `A change to take` for `answer`, `review`, `retry` and `take`, then the project, and the body the task's title. For a task of a [batch](#the-batch) the body begins with the batch's name and the task's place, as in `Image attachments, task 2 of 3: Store images`, and a `review` of a complete batch's newest verified task is the batch's: its body is the batch's name and its `url` `/batches/3`. A device whose push service answers 404 or 410 is removed, and a push that fails otherwise is logged and not sent again. A need found while no device is registered is recorded and never sent. Only `cavu serve` sends notifications: a need that arises while it is not running, such as one of a task `cavu task run` drives then, is sent when it next starts, if the task still needs a person.

### `DELETE /api/push/{id}`

Removes the device and answers 204 with no body; an id that names no device is 404.

## MCP

`POST /mcp` serves twelve tools to an MCP client over the streamable HTTP transport. It takes only an API token, as `Authorization: Bearer <token>`: a request without a token the server knows is 401 with the JSON error above, whatever cookie it carries, and no request there needs `X-CAVU-CSRF`. The server is stateless: it keeps no session between requests and sets no `Mcp-Session-Id`. It advertises the tools and nothing else: no `listChanged`, no logging, no resources or prompts, so a client has no reason to open a stream and the server holds none. It answers each call with one JSON message, and any method but `POST` with 405.

`tools/list` gives each input a single type so clients that cannot read a list of types can load all twelve tools. Omit optional arguments when you have no value to give. In `edit_task`, omitting `depends_on` keeps the dependencies and `[]` removes them all. The server still accepts `null` where it means omission, but a client checking the advertised schema may reject it. `create_batch` always requires a nonempty `tasks` array.

A tool that does what a REST route does calls that route's code, so it refuses what the route refuses, and every tool gives a task as [the task](#the-task) shows it and a batch as [the batch](#the-batch) does:

| Tool | Input | What it does |
|------|-------|--------------|
| `create_task` | `project`, `title`, and optionally `body`, `depends_on` and `start` | Creates a task as `POST /api/tasks` does, with the requester `mcp`, and answers with the task. |
| `get_task` | `id` | Answers with the task. |
| `list_tasks` | optionally `project`, `status` and `needs_you` | Answers with the list `GET /api/tasks` gives for that query. |
| `edit_task` | `id`, and any of `title`, `body`, `depends_on` and `remove_images` | Changes the fields it is given and removes the images it names, together or not at all, as `PATCH /api/tasks/{id}` does, with the same refusals, and answers with the task. No tool adds an image. |
| `run_task` | `id` | Records the action `start` for a task with no open stop, else the action `retry`, as `POST /api/tasks/{id}/actions` does, and answers with the task. A task stopped on a question is refused with a line saying it needs an answer, which the tool `answer_task`, the action `answer` or `cavu task answer ID` gives. A draft in a batch is refused as the action `start` refuses it, with a line naming the batch: `run_batch` starts a draft batch, and a started batch starts the task in its turn. So is a draft imported from an issue that has neither passed its screen nor been approved; no tool approves or dismisses an issue. |
| `cancel_task` | `id` | Records the action `cancel` as `POST /api/tasks/{id}/actions` does, and answers with the task. A task of a batch that has started is refused as that action refuses it, with a line naming the batch; an agent cancels the whole batch instead, with `cancel_batch`. |
| `answer_task` | `id` and `answer` | Records the action `answer` with that text for a task whose open stop is a question, as `POST /api/tasks/{id}/actions` does, and answers with the task. Any other task is refused with a line naming the stop it has, or that it has none. |
| `create_batch` | `project`, `name`, `tasks`, and optionally `start` | Makes a batch as `POST /api/batches` does, and answers with the batch. The tasks are filed with `create_task` first. |
| `get_batch` | `id` | Answers with the batch. |
| `run_batch` | `id` | Records the action `start` for the batch, as `POST /api/batches/{id}/actions` does, from the version the batch has when the call arrives, and answers with the batch. A stopped task of the batch is retried with `run_task` and answered with `answer_task`, as any task. No tool reorders a batch, skips a task of one, finishes one early or deletes one; `cancel_task` on a task of a batch that has not started takes it out as it cancels it. |
| `cancel_batch` | `id` | Records the action `cancel` for the batch, as `POST /api/batches/{id}/actions` does, from the version the batch has when the call arrives, and answers with the batch. |
| `list_projects` | none | Answers with each project's name, `repo_url` and `base_branch` and whether it is [runnable](#the-project): `{"projects": [{"name": "web", "repo_url": "https://example.com/web.git", "base_branch": "main", "runnable": true}]}`. |

A tool's answer is its structured content, and the same JSON as its text. A call the server refuses, for what it holds, for the task's or the batch's state, or for a task, batch or project that does not exist, is a tool result marked `isError` whose text is one line saying why, the line a REST route answers for the same refusal, except the refusal `answer_task` gives, which its row describes; a failure of the server's own is `internal error`. An argument the tool does not take, of the wrong type, or missing, is refused before the tool runs. A request the transport cannot take is refused with an HTTP status and a plain-text line, such as 413 for a body over 1 MiB or 415 for a `Content-Type` other than `application/json`, and a call of a tool that does not exist is a JSON-RPC error. A refused call writes nothing.
