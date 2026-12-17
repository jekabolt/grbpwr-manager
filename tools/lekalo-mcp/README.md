# lekalo-mcp

Local MCP server (stdio) for Claude Code: a lekalo team's task boards and task files.
Own Go module; the backend build does not include it.

```
cd tools/lekalo-mcp && go build -o ~/go/bin/lekalo-mcp .
lekalo-mcp login        # once, in a terminal; password typed by hand, never stored
claude mcp add --scope user lekalo -e LEKALO_API=https://api.beta.lekalo.studio -e LEKALO_TEAM=grbpwr -- ~/go/bin/lekalo-mcp
```

- `LEKALO_API` — default `https://api.beta.lekalo.studio`; `LEKALO_TEAM` — team slug, default `grbpwr`.
- Auth: `login` signs in (root target) and keeps only the root session token (30 days) in the macOS
  Keychain (service `lekalo-mcp`, account = API url). Each hour it is swapped for a team token through
  issue-handoff → exchange-handoff, like the web app. `lekalo-mcp logout` ends the session;
  `lekalo-mcp status` shows who is connected. The account's own RBAC applies.
- Tools: list_boards, list_tasks, get_task, create_task, update_task, move_task, archive_task,
  add_comment, upload_file, attach_file, detach_file, get_file_link. Boards by name or id; tasks by
  number or ticker (LEK-67). A board is named by its name, key (LEK) or id.
- update_task re-reads the task and sends its whole content back with only the given fields changed
  (UpdateTask replaces content: attachments, annotations and links would be lost otherwise).
