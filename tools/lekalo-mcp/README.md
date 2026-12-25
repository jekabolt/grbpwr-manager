# lekalo-mcp

Local MCP server (stdio) for Claude Code and Codex: a lekalo team's task boards and task files.
Own Go module; the backend build does not include it.

```
cd tools/lekalo-mcp && go build -o ~/go/bin/lekalo-mcp .
lekalo-mcp login        # once, in a terminal; password typed by hand, never stored
claude mcp add --scope user lekalo -e LEKALO_API=https://api.beta.lekalo.studio -e LEKALO_TEAM=grbpwr -- ~/go/bin/lekalo-mcp
```

- `LEKALO_API` — default `https://api.beta.lekalo.studio`; `LEKALO_TEAM` — team slug, default `grbpwr`.
- Auth: `login` signs in (root target) and keeps only the root session token (30 days) in the macOS
  Keychain (service `lekalo-mcp`, account = API url). Each hour it is swapped for a team token through
  workspace/enter, like the web app. `lekalo-mcp logout` ends the session;
  `lekalo-mcp status` shows who is connected. The account's own RBAC applies.
- Tools: list_boards, list_tasks, get_task, create_task, update_task, move_task, archive_task,
  add_comment, upload_file, attach_file, detach_file, get_file_link. Boards by name or id; tasks by
  number or ticker (LEK-67). A board is named by its name, key (LEK) or id.
- update_task re-reads the task and sends its whole content back with only the given fields changed
  (UpdateTask replaces content: attachments, annotations and links would be lost otherwise).

## Task reviews (beta pilot)

Use the existing member login and the same workspace as the card. The server verifies the
assigned developer, the distinct reviewer, and active membership. Never use a shared account.

- Ask for `project_summary` on demand to see active work, blockers and the latest review outcome.
  A past pass is not approval for production. The result uses the current member's task access.
- Read `task_review` with the ticker before work and when resuming an interrupted job.
- For each affected component use a branch like `feat/ABC-123-filter` and title like
  `[ABC-123] Reset the filter`. One final PR per component is supported in the pilot.
  Wait for CI, merge to beta, and wait for every actual deployment (including a manual API rollout).
- Send `submit_task_review` only after a smoke check. Include ticker, reviewer, summary, steps,
  expected, pullRequests (full merged URLs), and previousAttempt (0 initially).
  If interrupted, read the current review before retrying. Keep the same previousAttempt on retries.
  The live revision must match the merged PR exactly. A later unrelated build also requires a fresh
  verification. This integration does not itself enforce repository branch protection.
- Use noCode only for tasks without software changes. The server prevents changing modes on retry.
- The reviewer replies in the task with `/qa return 1 reproduction details` or `/qa pass 1`.
  Use the actual attempt number. A return goes to the assigned developer. A pass stays in review.
  A decision does not merge or deploy anything.

Local read-only check before merging a PR

Run `lekalo-mcp check-ticket TCY-7` with the same beta API and team selected as the PR.
A successful lookup prints only `verified`. An inaccessible board, a changed identity,
archived or finished work, and missing data all exit with an error. This command checks
the ticket only. Also check the PR source, base, title, head and required CI before merge.
Keep personal sessions local. Do not copy them into CI.
