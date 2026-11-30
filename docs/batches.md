# Batches

A batch is a line of a project's draft tasks that you start once. CAVU runs them one at a time, each from the commit the task before it verified, into one pull request, which you read and merge once. Use one for the steps of one piece of work that build on each other: with `--depends-on` a task waits until the task it depends on is done, which for a task with a pull request is its merge, so ten steps stop for you ten times, while a batch stops only when a task needs you. Tasks that do not build on each other are better left as plain tasks, each with a pull request of its own, since a stop of one task holds back every task behind it in a batch.

You make and run a batch in the web app or with [`cavu batch`](#from-the-command-line); an agent does it with the [MCP tools](#over-mcp), and a client of the HTTP API with the routes of [the batch](api.md#the-batch). A task of a batch is a task: it has its own page, events, budget and stops, and goes through a task's whole run: the readiness turn, the work, the verify command and the review ([Tasks](tasks.md)).

## Making a batch

Add each step as a draft task first, in the web app with **Start it now** unticked and **Depends on** empty, or with `cavu task add` without `--start` and `--depends-on`: the batch gives them their order, and a task with dependencies cannot join one. Then make the batch of them, in the order they are to run.

In the web app, press **New batch** on the board, or on a phone in the head of the **New task** tab. Give the batch a **Name**, pick its **Project**, and tick its tasks among the project's drafts that are in no batch, each shown with its number, its title, the first line of its body and, when it has images, how many; the search finds one by `#N` or by words of its title. **Create** makes the batch as a draft, with the ticked drafts in the order they are listed, and opens its page, where you set their order. A project with no such draft offers **New task** instead. On the command line, `batch add` makes a draft batch of the project's drafts in the order `--tasks` gives them, and prints its id:

```
cavu task add web --title "Store images"
cavu batch add web --name "Image attachments" --tasks 7,8,9
```

The name is one line of at most 200 characters. It is the title of the batch's pull request, and its branch is `cavu/` and a slug of it (`cavu/image-attachments`), with `-2` to `-9` added when GitHub has a branch of that name already, as for a task. A batch holds 1 to 50 tasks, each a draft of the project that is in no other batch.

Until it starts, a batch is a draft. On the batch's page, drag a task by its grip to move it; from the keyboard, Space or Enter on the grip picks the task up, the arrow keys move it, Space or Enter puts it down and Escape puts it back. The pencil opens the task's page with **Edit** open, and the cross takes the task out of the batch, a plain draft again. **Add a task** adds more of the project's drafts that are in no batch at the end. A draft also joins from the board or its own page: **Add to batch**, on the board's row and on the page of a draft that is in no batch and depends on no task, lists the project's draft batches, and the one you pick takes the draft at the end, its tasks keeping their order. A draft that can no longer join by the time the list shows, as when it was started meanwhile, is told why and offered no batch, and a project with no draft batch that can take it offers **New batch** instead, with the draft ticked. **Rename** changes the name, and **Delete batch** deletes the batch once you confirm, its tasks staying as plain drafts. On the command line, `cavu batch edit ID --tasks 7,9,8` takes the whole list in order, so a task you leave out is a plain draft again and a task you add joins, and `--name` changes the name; `cavu batch delete ID` deletes a batch that has not started and names its tasks, which stay as plain drafts.

Every change to a batch is made from the version of it that was read, so that two changes made at once cannot undo each other. The batch's page sends the version it read: when the batch changed meanwhile, the page says so, sends nothing more and shows the batch as it is now. **Add to batch** sends it too: while it is open, it reads the draft and the batches again as events come and every 5 seconds while its tab shows, since a rename or a reorder of a batch records no task event, and when its add is refused, it says why, sends nothing more and shows them as they are now. A verb of `cavu batch` that changes a batch reads its version itself and writes from it: when the batch changed in between, it is refused and says to run it again. The routes take the version in the request and answer 409 for one that is no longer the batch's ([HTTP API](api.md#patch-apibatchesid)).

Start it with **Start** on its page, with `cavu batch start ID`, or as you make it, with `--start` on `batch add`. A batch needs its project's switch `publish` on, since its tasks' changes go into one pull request; while it is off, the batch's page offers no **Start** and says why. A task of a batch starts with its batch: its own start is refused, and its page has no **Start**. A batch that a verb started runs once something drives it, `cavu serve` or [`cavu batch run ID`](#batch-run).

## While it runs

- CAVU starts one task of the batch at a time, as a slot is free: the first from the base branch, and each later one only once every task before it is verified, that is, its change passed verify and was pushed. A batch's task shares the slots with other batches and plain tasks.
- Each task starts from the batch's last verified commit, so its workspace already holds the commits of the verified tasks before it. Its agent is told that it is task 2 of 3 in the batch, which tasks came before it, and that their commits are in the workspace.
- The first task's publish opens the batch's pull request as a draft, on the batch's branch and titled with its name, and each later task's publish pushes its commits on top. CAVU writes the pull request's text and keeps it true while the batch runs: it says which tasks the pull request holds so far, such as tasks 1 to 3 of 10, and gives each verified task a section of what a task's pull request says of it ([Security](security.md)).
- Until the batch is complete, CAVU's watch of its pull request looks only for a merge or a close. It marks nothing ready, starts no fix run and stops on no check, conflict or reviewer's request: checks that fail on the draft and reviewers' comments wait for the end.

A batch's status is on the task's scale (`draft`, `running`, `blocked`, `in_review`, `done` or `cancelled`), and each of its tasks has a mark: `verified`, `waiting` for a task whose turn has not come, else the task's status. The board shows a batch as one row in the list of its status, with a mark for each task, how many are verified and what it needs of you. Its tasks are in no other list of the board, and a search for a task's `#N` finds the batch that holds it. Press the row to list its tasks, or its name to open the batch's page, which shows its tasks in order with their marks, its pull request, and its time and cost. A task's page shows its place, such as `Task 2 of 4 in Image attachments`, with links to the tasks before and after it and to the batch's page, and once the batch has a pull request, that pull request and whether it holds the task yet. On the command line, `cavu batch list` prints a line for each batch and `cavu batch show ID` the whole batch, its marks too ([From the command line](#from-the-command-line)).

## When a task stops

A task that stops holds the batch at that task, and the tasks behind it have not started. The batch then needs you on that task alone: the task needs you as any stopped task does, and the batch shows which task it is and its place. Its notification names the batch and the place, as in `Image attachments, task 2 of 3: Store images`. Nothing a task verified runs again. In the web app the batch's page shows the stopped task's box above its list, with the stop's explanation and the buttons named below, and Needs you shows the task's own item, with its place in the batch as a link to the batch's page. You can do one of four things; on the batch's page each of the last three asks you first:

- **Answer** or **Retry** the task, as any task (`cavu task answer ID`, `cavu task retry ID`): answer its question, or clear the cause and retry it. The batch goes on from the same verified commit.
- **Skip this task** (`cavu batch skip ID`), at a stop that needs you: the task is cancelled and taken out of the batch, and the next task starts from the same verified commit. It is refused for the last task left to verify, which only finishing or cancelling the batch ends.
- **Finish here** (`cavu batch finish ID`), once a task is verified, at a stop or while a task runs: the current task is cancelled and taken out, every task behind it is a plain draft again, and the batch is complete with the tasks it verified.
- **Cancel the batch** (`cavu batch cancel ID`): every task that started is cancelled, the tasks that never did are plain drafts again, and the pull request stays open while CAVU no longer watches it.

Each of the three verbs prints a line of what it did: the tasks it cancelled, the tasks that are plain drafts again, and for a cancel the pull request, which stays open. The routes take the three as [actions](api.md#post-apibatchesidactions). When the batch's page shows no stopped task's box, as while a task runs, **Finish here** and **Cancel batch** are in its head, on a phone at its foot. Skip, finish and cancel are each one change, made whole or not at all. A task of a started batch cannot be cancelled on its own: its cancel is refused with what to do instead, which is to take a task whose turn has not come out of the batch first, and to end a task that started with the batch's actions above. Its page has no **Cancel task**, and while it has started and is not verified, says which of those actions its batch's page offers.

## Changing a running batch

The tasks whose turn has not come are still drafts. You can edit each on its own, as any draft, and reorder them, take them out or add more drafts behind the tasks that started. On the batch's page the tasks whose turn has not come keep their grip, pencil and cross, a task that has started shows a lock, and **Add a task** is there while the list can change; a task's own page has **Take out of the batch** while its turn has not come. On the command line, `cavu batch edit ID --tasks` does the same with the list given whole. A task that has started keeps its place. The name is fixed from the start, since it names the pull request and its branch. A started batch keeps a task to verify, so the last one is taken out only by finishing the batch, and a complete batch takes no change to its list. CAVU's start of a task is a change of the batch too, so a change made from the version before it is refused: read the batch again.

## The end

A batch is complete once its last task is verified, or once you finish it. CAVU's next write of its pull request's text says the batch is complete, and after it you may edit the text: CAVU writes it again only to put the complete text back, when a write of its own for an earlier task landed after that one. From then on CAVU watches the pull request as a task's ([The pull request](tasks.md#the-pull-request)), on the batch's newest verified task: it marks the pull request ready for review, starts fix runs for failed checks and follow-up runs for reviewers' requests in that task's session, and stops that task as it would stop a task. A pull request that is ready shows as one item that needs you, for the batch: in Needs you it carries the batch's name, with **Open pull request** and a link to the batch's page.

When CAVU sees the merge, every verified task of the batch is `done`, and so is the batch. A merge before the batch is complete also cancels the task under way, and the tasks that never started are plain drafts again. `cavu task done` is refused for a task of a batch: the merge of its pull request makes it done. A close without a merge cancels the batch, as a cancel does.

A cancelled task of a batch, restored to a draft with **Restore to draft** on its page, comes back out of the batch as a plain draft, and its fresh run starts from the base branch as it is then.

## From the command line

`cavu batch` makes, changes and runs batches as the web app does, with the verbs named above. A refusal is printed in CAVU's words.

```
cavu batch add web --name "Image attachments" --tasks 7,8,9
cavu batch list --project web
cavu batch show ID
cavu batch edit ID --tasks 7,9,8
cavu batch start ID
cavu batch run ID
cavu batch skip ID
cavu batch finish ID
cavu batch cancel ID
cavu batch delete ID
```

- `batch list` prints one line for each batch: its project, its status, how many of its tasks are verified, what it needs of you and on which task, and its name. Without `--project` it lists every project's.
- `batch show` prints the batch: its status and version, each task in its place with its mark and its stop's reason, what it needs of you, why it waits, its pull request with how many of its tasks it holds, its branch, its time from its start to its tasks' newest event, and its tasks' cost summed.

`cavu task run` on a task of a batch is refused, and names the batch's `cavu batch run`.

The verbs change the batch in CAVU's store and reach no server. Whatever drives the batch, `cavu serve` or the `cavu batch run` of that batch, acts on the change at its next pass, within 2 seconds under `cavu serve` and half a second under `cavu batch run`, and there cuts a session the change cancelled. With nothing driving, the change is recorded and its next step waits for a driver. After a skip, the next task starts once you run `cavu batch run ID` again, or `cavu serve`. A finished batch is complete, and its pull request is then `cavu serve`'s, as at the end of `batch run` below.

### `batch run`

`cavu batch run ID` starts the batch when it is a draft, and prints the events of each of its tasks in turn as `task run` prints a task's, with a line when the batch moves to its next task, as in `Task 2 of 3: Store images`. While `cavu serve` runs on the data directory, the server drives the tasks and `batch run` only prints them. Otherwise `batch run` drives them itself, holding the data directory's lock as `task run` does: it starts only the batch's tasks, one at a time, and takes no look at the pull request but the one before each push into it. It ends in one of three places, where it prints the batch as `batch show` does and says which place it is:

- Every task is verified: it names the pull request and exits 0, or 3 once `cavu serve` has stopped the task that watches it ([The end](#the-end)), whose stop `batch show` names. The pull request is `cavu serve`'s from here, as a task's is: marking it ready, the fix runs and recording the merge. So a batch that `batch run` alone ran to its end stays a draft pull request until `cavu serve` runs.
- A task needs you: it exits 3, prints the task's stop as `task run` does, and names what to run: the verb that clears the stop, or `cavu batch skip ID` where the batch can skip the task, then `cavu batch run ID` again; or `cavu batch finish ID` or `cavu batch cancel ID`, where the batch can take them.
- The batch has ended, done or cancelled. A cancelled batch exits 3.

On a batch that is complete or has ended, it prints that end at once. Ctrl-C stops it, and the next `cavu batch run ID` carries on where it stopped; while `cavu serve` drives, the server carries on.

## Over MCP

An agent can make a batch: it adds each task with `create_task`, with no `depends_on`, then calls `create_batch` with the project, the name, the task ids in order and `start` to start it. `get_batch` reads a batch, `run_batch` starts a draft one and `cancel_batch` cancels one. A stopped task is answered with `answer_task` and retried with `run_task`, as any task. Reordering a batch, skipping a task, finishing a batch early and deleting one are yours: no tool does them. `cancel_task` on a task of a batch that has not started takes it out as it cancels it ([MCP](api.md#mcp)).

## Limits you can meet

- The tools, the ecosystems and the hosts the agent may reach are the base commit's for the whole batch. Every task of a batch is set up at the batch's base commit, the base branch's commit its first task was set up on, and only then moved to the tasks' verified work, so a task that adds a new ecosystem, such as a frontend in a Go repository, leaves the tasks after it without its tools and its registry. Merge such a change on its own first.
- A dependency an earlier task added is not installed by the setup command, which ran at the base commit. The agent is told so, and installs it in its own session, as it does within one task.
- A conflict with the base branch is found only at the end, once the batch is complete, as a `conflict` stop. CAVU resolves none.
- A branch a person moves in the middle stops the batch: CAVU looks at the pull request before each push into it, and finding a commit there it did not push, stops the task as `push_rejected`. Move the branch back to the commit the explanation names and retry, or finish the batch there, after which CAVU sees your commit, stops as `taken_over`, and its retry takes your commit as the pull request's head.
- `CAVU_BASE_COMMIT` is the batch's base commit for every task of it ([Projects](configuration.md#projects)).
