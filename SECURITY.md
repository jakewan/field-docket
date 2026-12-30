# Security Policy

## Reporting a vulnerability

Please report security issues privately through GitHub's [private vulnerability reporting](https://docs.github.com/en/code-security/security-advisories/guidance-on-reporting-and-writing-information-about-vulnerabilities/privately-reporting-a-security-vulnerability) on this repository's **Security** tab, rather than opening a public issue.

If that route is unavailable to you for any reason, open a regular issue saying only that you have a security report and how to reach you — no details — and you'll get a private channel back. Never put the details in a public issue.

Include what you did, what happened, and what you expected — a reproduction is the most useful thing you can send. Please allow time for a fix before disclosing publicly.

## Supported versions

field-docket is in early development and cuts no tagged releases yet, so the supported surface is the current `main` branch. Fixes land there; there is no backport channel.

## Data handling

field-docket is the unusual case among small MCP servers: it exists to **keep** data, so the storage properties are the security surface.

- **Observations are stored unencrypted, on the local filesystem.** The store is a SQLite database, by default under `$XDG_STATE_HOME/field-docket/` (falling back to `~/.local/state/`), or wherever the config's `store` or the `--store` flag puts it. A directory field-docket creates for it is created `0700`, while an existing one is left as it is. The database file is created `0600`, and the `-wal`/`-shm` sidecars inherit the database's mode at creation (`TestSidecarsInheritDatabaseMode`). Filesystem permissions are the only confidentiality boundary — there is no encryption at rest and no passphrase.
- **A store whose files are reachable beyond their owner is not served.** At startup the database and any existing `-wal`, `-shm`, or `-journal` sidecars are checked — for a store path that is a symbolic link, the ones beside the database it leads to, where SQLite keeps them; a group or other permission bit on any of them, or a sidecar replaced by a symbolic link, makes both MCP tools refuse with an explanation rather than serve. The store is not opened through SQLite on that path — only the first 100 bytes of its header are read, to tell whether they show it is not a store — so nothing this program does alters a store whose provenance is in question. The check is bounded in ways worth knowing: it runs **once at startup**, so a mode changed mid-session is not noticed; it reads **mode bits only**, not ownership, so a `0600` file owned by another user passes; it does **not** examine the store's directory, since the operator may site the store anywhere and a `0600` file in a `0755` directory is not readable by others; it does **not** inspect files beside a store path that is a symbolic link, only those beside the file it leads to, since that is where SQLite keeps them; and it does **not run on Windows**, where Go reports a synthetic mode rather than POSIX bits. That last one is why Windows is not a supported platform and no Windows binary is published: the boundary this project's confidentiality claims rest on does not exist there. The code still builds and runs, so `go install` works and the check is skipped rather than refusing every store — but a store kept on Windows has no permission boundary this project can describe or verify. An operator can list a docket under `allow_unsafe_permissions` in the config to serve it anyway, until the entry is removed. Each entry is resolved through its symbolic links and `..` as the kernel resolves them, and exempts the docket whose database it leads to when the server starts; one that cannot be resolved exempts nothing. An entry is therefore only as trustworthy as the directories and links along it: whoever can change one of them decides which docket it reaches. The refusal prints the database itself as the entry to add, so a pasted entry does not follow a link that is later pointed elsewhere, except where the config cannot hold the database's name; it then prints the store path, which does. A store path whose directory does not exist yet is refused where it holds a `..`, since creating the directory could lead the path to files no check had judged.
- **The refusal is about integrity, not only confidentiality.** The store is created `0600`, so any other mode is evidence that something outside this program has touched the files — and a mode describes only the present, carrying no record of what it was before, so a file found at `0644` may have been `0666` an hour ago. The append-only triggers bind callers coming through this server rather than anything holding the file (see Redaction below). A store found in that state may therefore no longer be the record it appears to be, and reads are refused alongside writes rather than serving evidence of unknown provenance as though it were sound. `field-docket snapshot` deliberately still works, writing a `0600` copy (except where a `-wal`, `-shm` or `-journal` has been replaced by a symbolic link, which SQLite cannot be relied on to open) — but note that taking one opens the store, so it is a consistent logical copy rather than an untouched image, and a binary newer than the store upgrades its schema on opening it, which is a write; an operator who needs the latter should copy the database and any `-wal`/`-shm`/`-journal` files beside it first — for a store path that is a symbolic link, the file it leads to and the files beside that.
- **The consequence: treat an observation as readable by anything running as your user.** The tool description instructs callers to write an observation in their own words and to keep credentials, tokens, and raw error payloads out of it. That is guidance to a calling model, not an enforced filter — the server cannot inspect the meaning of a free-text string.
- **Recorded observations cannot be deleted in-band.** `BEFORE UPDATE` and `BEFORE DELETE` triggers reject row mutation, and no tool exposes a delete. This is deliberate: a store that can quietly drop a record is not evidence. It also means an observation that captured something sensitive needs an out-of-band remedy — see Redaction below.
- **Nothing leaves the machine.** The server opens no network listener, makes no outbound request, and sends data nowhere except back to the caller that asked for it. It speaks MCP over stdio as a subprocess of the calling agent; stdout carries only the JSON-RPC protocol stream, and diagnostics go to stderr.
- **Backups are the operator's decision, and they move the boundary.** `field-docket snapshot <path>` writes a consistent single-file copy at mode `0600`. The mode is set explicitly rather than inherited: SQLite creates a `VACUUM INTO` destination at its own default file permissions adjusted by the process umask — `0644` under the common `umask 022` — unlike the `-wal`/`-shm` sidecars. Because that mode cannot be set in advance and the copy is only tightened once it is complete, the intermediate is written inside a staging directory created without group or other access, so a full copy of the corpus is never reachable while it is being produced. But permissions travel no further than the machine — wherever that copy is sent carries the full corpus, including the `scope_ref` values, which are project identifiers and so are metadata even when the observation text is generic.

- **`field-docket export` writes observation text to stdout, and `import` trusts what it reads.** Export writes the observations of the owners it is given, in full and unencrypted, and refuses to run without one. Piped into `import` they reach no file; redirected to one, they have whatever permissions the shell gives it. Import stores each observation's id, timestamp, client name and model as the input states them, and nothing marks the row as imported, so those values are only as reliable as the input. Neither is an MCP tool, so an agent limited to the server's tools cannot choose an observation's id or timestamp; anything that can run commands as your user can, as it could already by writing to the database file.

### Redaction

The append-only triggers block every in-band caller, not every process. `DROP TRIGGER` is ordinary SQL, so a local operator can remove them, delete the offending row, and recreate them. That escape is intentional — a leaked credential needs a known remedy — but it means the guarantee is "no accidental mutation", not "no mutation". Do not read the triggers as tamper-proofing.

Redact every copy of the store. A deleted row leaves nothing behind to say it was removed, so `field-docket import` from a store that still holds the observation adds it back.

### Durability

The store runs in WAL mode with `synchronous=NORMAL`. That is crash-safe against process death but **can lose the most recent committed transactions on a power loss or kernel panic**. The trade is deliberate — one `fsync` per observation buys little for this workload — but it is worth knowing in a store whose value is its record.

Committed observations can sit in the `-wal` until a checkpoint copies them into the database, and SQLite deletes the `-wal` beside a database with no pages when it opens one, read-only or not. Neither the server nor any subcommand opens a store in that state: when the database is missing, empty or a single byte, which SQLite counts as no pages, and the `-wal` beside it holds anything, they refuse and name the files to copy. Only sizes and file types are read to decide it. The check runs immediately before the open, so a database replaced by something else in between is not caught, and any other SQLite tool opening the database will still delete the `-wal`.

Restoring a snapshot replaces the database, and SQLite pairs a database with the `-wal` beside it by name alone, so a `-wal` left from the replaced store is read into the restored one, which can undo the restore or corrupt it; nothing in field-docket detects that pairing. When restoring, move the replaced database's `-wal`, `-shm` and `-journal` aside with it, keeping their names, and never leave them beside the restored file. The README's "Restoring a snapshot" section gives the procedure.

WAL also coordinates readers and writers through a shared-memory file, which requires every process using the database to be on the same host — SQLite documents that WAL does not work over a network filesystem. Do not place the store on NFS, SMB, or a sync-service folder, including via a symlink.

## Credential model

field-docket holds no credentials of its own. It authenticates to nothing, reads no token, and has no configuration slot for one. Its access is its own process's filesystem access.

## Build and CI supply chain

- **Dependencies and the standard library are scanned for known vulnerabilities.** [`govulncheck`](https://pkg.go.dev/golang.org/x/vuln/cmd/govulncheck) runs on every pull request, on pushes to `main`, and weekly on a schedule. It reports advisories whose vulnerable symbols are reachable from this code. The scan is **advisory, not blocking** — it is not a required status check, so it informs review rather than gating merges.
- **Build-time dependencies are checksum-verified.** Go modules are verified against the checksum database and `go.sum`, re-hashed in CI by `go mod verify`, and held tidy by `go mod tidy -diff` so entries no longer required cannot linger. `govulncheck` itself is a `go.mod` tool dependency, so the scanner is covered by the same verification as everything else.
- **CI pins its own toolchain; `mise.lock` covers local development.** Tool versions live in `mise.toml` with their resolved download URLs and checksums in the committed `mise.lock`, and `mise install` verifies against it — but no CI job installs through mise, so the lockfile governs a contributor's machine rather than the build. CI pins independently: Go comes from `go.mod` via `actions/setup-go`, golangci-lint and GoReleaser from their actions' explicit `version:` inputs, and cosign from the default version of its installer action at the pinned commit. Read the lockfile as reproducibility for local work, not as a control on the published artifacts.
- **Actions are pinned by commit digest.** Every `uses:` in every workflow names a full commit SHA with the version as a trailing comment — a tag can be repointed, a commit SHA cannot.
- **Update automation covers Go modules and GitHub Actions.** Dependabot watches both weekly, and bumps the action SHAs along with their version comments.
- **The mise toolchain is reviewed manually.** No update bot covers `mise.toml`, so the **Toolchain currency** workflow checks the pins against upstream weekly and **fails when any is behind**. The deliberate failure is what surfaces the report at all, since `mise outdated` exits 0 whether or not a pin has moved. A red run therefore means one of three things, and its annotation says which: a pin is behind and is named, or mise could not report, or its output could not be processed. Read the last two as the reporter having failed rather than as a verdict about the pins — and note that the report is not able to detect a change in mise's own output schema, which would make it fall quiet rather than loud, so a run that stops failing across a mise upgrade is worth distrusting. GitHub notifies you about workflow runs *you* triggered, on every completed run unless you select the "only notify for failed workflows" option, and for a scheduled run the person notified is the workflow's creator — or whoever last changed its cron or re-enabled it. Keeping this report in its own workflow rather than alongside the scan above is what lets a red result name which of the two fired, since the run list identifies a run by its workflow. It blocks nothing (neither workflow is a required check). `just toolchain-outdated` runs the same query locally, against whatever mise is on your `PATH` rather than the pinned one, and it reports without failing. The pinned version of mise itself lives in that workflow rather than in `mise.toml`, so nothing reports it; it moves only when a maintainer moves it.
- **Scheduled scanning stops firing in a quiet repository.** In a public repository GitHub disables scheduled workflows after 60 days without repository activity. That is one repository-level clock rather than one per workflow, so **Vulnerability scan** and **Toolchain currency** stop together — read a gap in either one's weekly runs as a symptom, not as a clean result. Re-enabling one moves its notifications, per the bullet above.

This describes a detector paired with a human response, not a project that is continuously free of known advisories. Go patch releases routinely fix reachable standard-library symbols, so the scan going red is expected periodically and is resolved by a maintainer bumping the pinned toolchain.

## Releases

Release artifacts are built by GoReleaser on a pushed `v*` tag. The checksums file is signed with [cosign](https://docs.sigstore.dev/) keyless signing — no managed keys; the certificate is bound to the release workflow's OIDC identity. The signature and certificate ship together as `checksums.txt.sigstore.json`. SLSA build provenance is attested over the published archives and checksums.

To verify a download, put `checksums.txt` and `checksums.txt.sigstore.json` beside the archive and run this with cosign 3, replacing `<tag>` with the release's tag, such as `v0.1.0`. It checks that this repository's release workflow signed the checksums. These commands are for a Linux or macOS shell.

```sh
cosign verify-blob \
  --bundle checksums.txt.sigstore.json \
  --certificate-identity "https://github.com/jakewan/field-docket/.github/workflows/release.yml@refs/tags/<tag>" \
  --certificate-oidc-issuer https://token.actions.githubusercontent.com \
  checksums.txt
```

Only if that prints `Verified OK`, check the archive before extracting it, replacing `<archive>` with its exact file name. It must print `OK`. On Linux:

```sh
awk '$2 == "<archive>"' checksums.txt | sha256sum --check
```

On macOS:

```sh
awk '$2 == "<archive>"' checksums.txt | shasum -a 256 --check
```

The binary is built with `CGO_ENABLED=0`. The SQLite implementation is [`modernc.org/sqlite`](https://pkg.go.dev/modernc.org/sqlite), a pure-Go translation rather than a cgo binding — so a release carries no C toolchain into the build and links no system SQLite. That choice is what makes the cross-compiled matrix buildable at all, and it also means SQLite advisories reach this project through a Go module version rather than through the host's system libraries.
