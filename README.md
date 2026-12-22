# field-docket

[![CI](https://github.com/jakewan/field-docket/actions/workflows/ci.yml/badge.svg)](https://github.com/jakewan/field-docket/actions/workflows/ci.yml)

A per-machine store of classed observations, exposed over the [Model Context Protocol](https://modelcontextprotocol.io).

An agent session notices things — a rough edge, a surprising behavior, a place where guidance misfired. Those noticings die with the session. Anything later built on them rests on someone's recollection, which is a poor foundation for a decision.

field-docket gives a session somewhere to put them. An agent records a short observation with a caller-defined class; later, a separate pass reads them back and reasons over the accumulation. Whether something has happened once or five times becomes a fact rather than an impression.

**The server does not know what a class means.** Classes, scopes, and subjects are opaque strings, stored and returned without interpretation. field-docket holds evidence; it does not interpret it.

> **Status:** early. The recording and review surface is stable enough to use; adjudication — recording what was *decided* about a body of observations — is not built yet.

## Recording is separated from adjudication

This is the design's load-bearing constraint, and it is enforced structurally rather than by convention.

Recording is append-only and never gated. No stored state can cause a write to be refused, skipped, or silently dropped — a `record_observation` call fails only if its input is malformed, or if the docket itself cannot be served at all — for example because its files are reachable beyond their owner (see below), because `--require-store` ruled out the only store it could have used (see [Choosing the store](#choosing-the-store)), because the store path holds another program's SQLite database, a file that is no database at all, or a path that is not a regular file, or because opening it would delete a `-wal` that may hold observations (see [Storage](#storage)). The observation table carries no column referring to any judgment about it, and `BEFORE UPDATE` / `BEFORE DELETE` triggers reject row mutation at the SQL layer.

What the invariant forbids is a *judgment about the record* deciding whether a write happens. An *environment precondition* — no disk, an unreadable database, a docket whose files something else has touched, a store the operator said not to fall back to — is a different thing: the docket is unavailable, and saying so is not deciding what is worth recording.

The reason is that a store which can decline to record is a store that quietly decides what matters. Evidence collection and evidence evaluation are different acts, and mixing them produces a record shaped by the conclusions it was later used to support.

When adjudication arrives it will reference observations, never the reverse.

## MCP tools

| Tool | Purpose |
| --- | --- |
| `record_observation` | Append one observation. Returns its id and recorded timestamp. |
| `review_observations` | Read observations back, filtered and paged, with per-class, per-agent, and per-model counts over the whole match. |

### `record_observation`

| Field | Required | Notes |
| --- | --- | --- |
| `observation` | yes | The observation, in one sentence. |
| `class` | yes | Caller-defined category. Trimmed and lowercased; never rejected for its value. |
| `scope_kind` | no | `project` (default) or `user`. |
| `scope_ref` | no | Which project the observation arose in, as `owner/repo`. Required when `scope_kind` is `project`. Trimmed and lowercased. |
| `subject` | no | Optional opaque pointer to what the observation is about — a path, URL, or identifier. |
| `model` | no | The model the calling agent is running as, exactly as its own instructions give the ID. Self-reported and unverified; omitted when the agent does not know it. Trimmed and lowercased. |

Each observation carries two attributions, which differ in who asserts them. The recording client's name is taken automatically from the identity the MCP connection supplies with each request, or, on protocol versions before `2026-07-28`, from the `initialize` handshake; there is no field for it, and the client software asserts it unverified. `model` is asserted by the calling agent itself. The protocol gives a server no way to learn which model is behind a tool call, so the agent is the only source for it, and it is only as reliable as the agent's own instructions. An agent relaying something a subagent observed records its own model, not the subagent's. `review_observations` returns the two as `agent` and `model`.

`scope_kind` defaults to `project` deliberately. The opposite default fails silently: an observation about a project filed as user-level is invisible to a project-scoped review, and the store is append-only, so it cannot be corrected. Defaulting to `project` turns that into a loud error when `scope_ref` is missing — an error you can retry beats a misfile you cannot fix.

### `review_observations`

All filters are optional and combine with AND: `class`, `scope_kind`, `scope_ref`, `agent`, `model`, `since`, `before` + `before_id`, `limit`. `class`, `scope_ref`, and `model` are trimmed and lowercased before matching, as they are on record. `agent` is matched byte for byte against the stored client name.

Results come back newest first. `total` reports the size of the whole match and `truncated` says whether the page cut it short — the store never truncates silently. `class_counts` and `agent_counts` span the entire match rather than the returned page, so they stay meaningful when results are capped. Filtering by `agent` and reading `class_counts` shows which classes one client accounts for. Observations recorded with no client name omit `agent` on each row, are counted under `""` in `agent_counts`, and cannot be selected with the filter, since an empty filter value means no filter.

`model_counts` tallies the whole match by model, with two buckets that are never merged: `""` counts observations whose caller reported no model, and `null` counts observations written while the store had no model field, or by an older binary still running after it gained one; they carry no answer either way. Neither can be selected with the `model` filter, and rows in both omit `model`. Because the value is self-reported, expect one model to appear under more than one spelling where harnesses name it differently; the store records what it was given and does not reconcile them.

The tool declares itself read-only (`readOnlyHint`) and closed-world (`openWorldHint: false`, since it reads only the local store), so a client that gates writes, such as Claude Code's plan mode, can tell it apart from a write. `record_observation` is a write and carries no such annotation.

To page backward, pass the last row's `recorded_at` **and** its `id` as `before` / `before_id`. Both are required together: timestamps are not unique when several sessions record concurrently, so a timestamp-only cursor would skip the rest of that instant.

## Observations are stored in the clear

Observation text is free-form and written by an agent from session context, which makes it the most likely place for something sensitive to end up by accident. Two things follow.

**Write observations in your own words.** Describe what went wrong; do not paste credentials, tokens, or raw error payloads.

**Redaction is deliberate and out-of-band.** The append-only triggers block deletion for every in-band caller, so removing an observation means dropping the triggers from a `sqlite3` session, deleting the row, and recreating them. That friction is intentional — it makes redaction a considered act rather than an available one — but it means a leaked secret has a known remedy.

The store is created mode `0600`, in a directory created `0700` when field-docket has to create it, and it is not encrypted at rest.

**A docket whose files are reachable by anyone else is not served.** At startup field-docket checks the database and, when they exist, its `-wal`, `-shm`, and `-journal` sidecars; if any of them carries a group or other permission bit, both tools refuse and say why. Where the store path is a symbolic link, these are the files beside the database it leads to, which is where SQLite keeps them, and the refusal names them there and says where the path leads. The reason is not only that someone could read the docket. field-docket creates a docket `0600`, so any other mode means something outside it has touched the files — and a mode carries no history of what it was before, so one that is `0644` now may have been `0666` earlier. The append-only triggers bind callers coming through this server, not anything else holding the file, so a docket in that state may no longer be the record it appears to be. Before the modes, field-docket reads the file's header, without opening it through SQLite: a file the header shows is not a store gets the not-a-store refusal (see [Storage](#storage)) at any mode, adding that a loose mode means something outside field-docket put or altered it. A header that carries no application ID cannot tell a docket from another program's database, since a newly made docket, or a copy of one, carries its ID only in its `-wal` until a checkpoint, and one written before field-docket marked its dockets carries none until it is opened, so the refusal for such a file says it may not be a docket at all and that the store path may be what is wrong. A store path whose directory does not exist yet is refused as well where it holds a `..`, since making the directory could lead it to files no check had seen; create the directory first, or name the store without `..`.

The most common benign cause is a docket that arrived some other way: restored from a backup, extracted from an archive under the usual `umask 022`, or made by hand in a `sqlite3` session. Modes are set when the docket is created and never repaired afterward, so such a docket keeps whatever permissions it came with, sidecars included — and that is what this check catches.

What that check does and does not cover:

- It runs **once, at startup**. Permissions changed while a session is already running are not noticed.
- It reads **mode bits only**, not ownership. A `0600` file owned by someone else passes.
- It does **not** inspect files beside a store path that is a symbolic link, only those beside the file it leads to, since that is where SQLite keeps them. A program that named its files after the link instead would leave them where this check does not look.
- It does **not** inspect the store's directory. You may put the store wherever you like, including a directory you did not create for it; a `0600` file in a `0755` directory is not readable by others.
- It does not run on **Windows**, which has no POSIX mode bits — Go reports a synthetic mode there, so the check would refuse every store while telling you nothing. On Windows, file permissions are not a boundary this tool can describe.

`field-docket snapshot` still works on a refused docket, deliberately: it writes a `0600` copy you can examine before deciding whether to trust the original. The exception is a docket whose `-wal`, `-shm` or `-journal` has been replaced by a symbolic link, which SQLite cannot be relied on to open until the link is replaced; the refusal says so. Note that taking a snapshot *opens* the docket — it produces a consistent logical copy, not an untouched image, and a binary newer than the docket upgrades its schema on opening it, which is a write. If you want the latter, copy the database and any `-wal`/`-shm`/`-journal` files beside it before running anything; for a store path that is a symbolic link, that is the file it leads to and the files beside that, which the refusal names.

To go on using a docket as it is, list the path the refusal prints under `allow_unsafe_permissions` (see Configuration). That is the database the store path leads to, not a link on the way, so the exemption stays with the docket you were shown if the link is later pointed elsewhere. Where the config cannot hold the database's name — one that is not valid UTF-8, or one ending in white space, which the config trims — the refusal prints the store path instead, which follows its links wherever they are later pointed; where the store path cannot be written either, it says no entry can be listed rather than printing one. It puts no name that is not valid UTF-8 in a command to paste, since the refusal reaches you as text that cannot carry it intact. As with the snapshot, a docket whose `-wal`, `-shm` or `-journal` is a symbolic link cannot be relied on to be served until the link is replaced. The exemption lasts until you remove it.

## Storage

SQLite in WAL mode, by default at `$XDG_STATE_HOME/field-docket/field-docket.db` (falling back to `~/.local/state`). The database carries SQLite's application ID `0x46444B54` (ASCII `FDKT`), which `file` reports as `application id 1178880852`, telling it apart from other SQLite databases. The server will not serve a file at the store path that is not a store — another program's database, carrying its own application ID or, unmarked, a schema field-docket's migrations do not produce, a file that is not an SQLite database at all, or a directory or other path that is not a regular file — and writes none of its schema or its application ID to it. The refusal names the path and what named it; an empty file is made into a new store unless a `-wal` beside it holds anything, and a store written before the application ID existed is recognized by its schema and marked. Observations not yet checkpointed live in the `-wal` beside the database, and SQLite deletes that `-wal` when it opens a database with no pages, so a store path whose database is missing, empty or a single byte, which SQLite counts as no pages, while a `-wal` beside it holds anything is refused rather than opened, by the server and every subcommand alike, with the files to copy named before anything else is done. For a store path that is a symbolic link, that is the `-wal` beside the file the link leads to, since that is the one SQLite uses. [Choosing the store](#choosing-the-store) covers putting it elsewhere.

WAL is what allows several agent sessions on one machine to read and write the same store concurrently. It relies on shared memory, so the store must live on a local filesystem — placing it on NFS, SMB, or a sync-service folder will corrupt it.

The store grows without bound. There is no pruning yet.

## Configuration

Optional. With no config file at all, field-docket starts and uses its defaults.

To override, create `$XDG_CONFIG_HOME/field-docket/config.yml`:

```yaml
# Where the SQLite store lives. Defaults to
# $XDG_STATE_HOME/field-docket/field-docket.db
store: ~/.local/state/field-docket/field-docket.db

# Dockets to serve even though their files are reachable by more than their
# owner. Each entry is a store path, resolved through symbolic links and ".."
# as the kernel resolves them, and exempts the docket whose database it leads
# to: spelled through symbolic links or "..", it still matches, and no other
# docket does. An entry for a symbolic link exempts whatever the link leads
# to when the server starts, and one that cannot be resolved, such as a link
# that leads nowhere, exempts nothing. An entry is only as trustworthy as the
# directories and links along it, since whoever can change those decides
# where it leads. Omit this key to have every docket checked.
allow_unsafe_permissions:
  - /srv/shared/field-docket.db
```

Resolution order: the `--config` flag, then `$FIELD_DOCKET_CONFIG`, then the XDG path above.

### Choosing the store

The store is the path given by `--store`, else the config's `store`, else the default under `$XDG_STATE_HOME`. A config can be in place and still name no store — for example when a config manager declined to replace a file that sets only other keys — and then the server opens the default store. The store is append-only, so observations written to the wrong one cannot be moved out through the server, only [copied from a terminal](#moving-observations-between-stores) and then redacted by hand. Two flags let a client's server registration rule that out:

- `--store <path>` names the store on the command line, ahead of any config. A leading `~` is expanded, because a client that starts the server directly, without a shell, passes it through as written. An empty value is an error rather than a fallback, and so is one beginning with a dash, which is what a shell leaves when it drops an unset variable and the next flag takes its place; write such a path as `./-name`.
- `--require-store` refuses the default store when neither `--store` nor the config names one. The server still starts, and both tools return the reason, naming the config file it consulted. It suits a registration shared by several machines that each choose their store in their own config.

At startup the server writes one line to stderr naming the store, as an absolute path, and where that path came from. The line reaches the client's server log, not the agent, and it says a store will be created only the first time a path is used: a mistyped path is reported as new once, and as an ordinary store after that. The flags are the guard; the line is for checking.

## Installing

```bash
git clone https://github.com/jakewan/field-docket
cd field-docket
just install
```

That builds to `~/.local/bin/field-docket`. Register it with your MCP client as a stdio server running the `field-docket` command.

## Platforms

Linux and macOS, on `amd64` and `arm64`. Those are what releases are built for.

**Windows is not supported, and no Windows binary is published.** The reason is specific rather than incidental: this tool stores observations unencrypted and treats filesystem permissions as their only confidentiality boundary. Go reports a synthesised file mode on Windows rather than POSIX bits, so the check that refuses a docket reachable beyond its owner cannot run — the property the docket's security rests on is not merely untested there, it is unavailable. Shipping a binary would advertise a platform where that is true.

The code still compiles and runs on Windows, so `go install` works and the permission check is skipped rather than bricking the tool. Treat that as unsupported: nothing here is tested on Windows, and a docket kept on it has no permission boundary this project can describe.

## Moving observations between stores

Observations recorded into the wrong store can be copied to the right one from a terminal:

```sh
field-docket export --store <from> --owner <owner> | field-docket import --store <to>
```

Each keeps its id, timestamp, client name and model, so it arrives as the same observation rather than a new one. Neither command is an MCP tool.

- **`export` selects by owner**, the part of `scope_ref` before the slash, matched whole, without regard to case or to spaces around it. `--owner` is required and may be repeated; without one the command refuses rather than exporting everything, and it refuses an owner with no observations, which is usually a misspelling. An observation whose `scope_ref` is empty or has no slash has no owner and cannot be selected, and one recorded as `example.com/owner/repo` belongs to `example.com`, not `owner`.
- **`--count`** prints how many observations match and nothing else, so you can size a copy without reading it. Zero is an answer here rather than an error.
- **`import` adds nothing unless the input is a whole export from another store.** The first line says how many observations follow and identifies the store they came from, so an export that failed part way is refused, and so is one from the store being imported into. It is not a signature: import does not detect an export whose text was edited along the way.
- **A rerun adds only what is missing.** `import` skips an observation the store already holds and reports how many it added and how many were already there. If the store holds the same id with different content, it keeps its own, imports the rest, lists those ids and exits with an error.
- **A rerun is how to check a copy.** First stop every session that records to the source, or point it at another store, and keep it that way until the originals are gone: an observation recorded there after the check would be removed without having been copied. Then run the same command again. It should import 0, with none differing and as many already present as `export --count` gives for the source. If you export from a snapshot of the source, take a new one for this check once recording has stopped, and count the source itself: an older snapshot shows only that its own contents arrived. That shows everything selected was copied, not that the owners you named cover everything you meant to move.
- **A rerun brings back what was deleted.** An observation redacted from the destination by deleting it is missing there, so importing again from a store that still has it restores it. Redact every copy.

Both need `--store`, never fall back to the config's store or the default, and refuse a store the server would refuse. `import` needs a store that already exists. Opening either store brings its schema up to the binary's version, as [Backups](#backups) describes.

This is a copy: the originals stay where they were until you [redact them](#observations-are-stored-in-the-clear). Pipe the two commands together rather than saving the export, since a saved file holds observation text with whatever permissions your shell gives it.

## Backups

`field-docket snapshot <path>` writes a consistent single-file copy of the store, suitable for backup. It finds the store the way the server does and takes the same `--config`, `--store` and `--require-store` flags. It refuses a path where no store exists, and one that holds no store — an empty file, another program's database, a file that is not a database at all, or a path that is not a regular file — and one whose `-wal` opening would delete, rather than changing it or copying it over the destination. A store is recognized by the application ID field-docket writes into its header or, for a store written before field-docket did, by its schema. That catches a mistyped path only until something opens it: once a server has started on the same typo, a store exists there and is snapshotted like any other.

Use it rather than copying the database file directly: a file copy of a live WAL database can capture a mid-transaction state that will not open.

Opening a store brings its schema up to the opening binary's version, and taking a snapshot opens the store. The upgrade is one-way: once a newer binary has upgraded a store, an older binary refuses to open it and names both versions. So before installing a release that changes the schema, take the snapshot with the binary being replaced, by its full path if a newer one is also on your `PATH`; a snapshot taken by the new binary is a copy of the already-upgraded store.

### Restoring a snapshot

Do not copy a snapshot over the store and start again. SQLite finds a database's `-wal` by its name alone, so a `-wal` left beside the store path is read as the restored file's own: frames written by the store you replaced are laid over the snapshot, which can silently undo the restore or leave the database corrupt, with its indexes disagreeing with its table. field-docket serves such a store without noticing. SQLite's [How To Corrupt An SQLite Database File](https://www.sqlite.org/howtocorrupt.html) (§ 1.4, "Mispairing database files and hot journals") and its [WAL documentation](https://www.sqlite.org/wal.html) (§ 4) describe the same hazard.

Instead, with the store path at, say, `~/.local/state/field-docket/field-docket.db`:

1. **Stop every session using the store, and check that none is left.** Quit the MCP clients that run field-docket, not just their conversations, then run `lsof` on the database and any `-wal` and `-shm` beside it; it must list no process. A session still running when its files are moved keeps writing to the moved files, and what it records goes there, without an error.
2. **Move the database and any `-wal`, `-shm` and `-journal` beside it into a new directory, keeping their names.** For example, from the store's directory: `mkdir aside && mv field-docket.db* aside/`. A `-wal` renamed apart from its database no longer belongs to it, and observations committed to it but not yet written into the database are lost to anything that opens the database.
3. **Copy the snapshot to the store path, and make it `0600`:** `cp <snapshot> field-docket.db && chmod 0600 field-docket.db`. Copying rather than moving keeps the backup as it was. Do not restore with `field-docket snapshot --store <snapshot> <store path>`: that opens the backup, which can upgrade its schema and creates sidecars beside it.

For a store path that is a symbolic link, the files in steps 2 and 3 are the ones beside the file the link leads to, since those are the files SQLite uses: once step 2 has moved that file, the link leads nowhere, and `cp` may refuse to write through it.

The restored docket holds only what the snapshot held. Observations recorded after the snapshot was taken are not in it, and are kept only in the directory you moved aside; [`export` and `import`](#moving-observations-between-stores) can copy back the ones that have an owner. To keep a readable copy of them, snapshot that store to a new path — `field-docket snapshot --store aside/field-docket.db <new path>` — never to the backup you restored from, since `snapshot` replaces its destination.

## Project

- [Contributing](CONTRIBUTING.md) — setup, scope, testing approach, and PR posture.
- [Security policy](SECURITY.md) — how to report a vulnerability, and what this project claims about data handling and the supply chain.
- [Code of conduct](CODE_OF_CONDUCT.md)
- [Changelog](CHANGELOG.md)

## License

[MIT](LICENSE)
