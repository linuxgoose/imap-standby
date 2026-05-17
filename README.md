# IMAP Standby

Warm-standby IMAP mirror written in Go.

This tool does three things:

1. Syncs mail from a primary IMAP account into local SQLite.
2. Searches the local archive with SQLite FTS5 full-text indexing.
3. Replays cached messages into a secondary IMAP account for failover.

## Architecture

```text
                                   +-----------------------------+
                                   | Primary IMAP Provider       |
                                   | (TLS 993)                   |
                                   +--------------+--------------+
                                                        |
                                                        | LIST/SELECT/FETCH
                                                        v
                                   +--------------+--------------+
                                   | standby (Go + go-imap)      |
                                   | sync / search / failover    |
                                   +--------------+--------------+
                                                        |
                                                        | INSERT + FTS5 indexing
                                                        v
                                   +--------------+--------------+
                                   | SQLite (standby.db)         |
                                   | folders, messages, message_fts |
                                   +----+-------------------+----+
                                          |                   |
                            search "invoice"      failover APPEND
                                          |                   |
                                          v                   v
                        +-----------+---+       +------+------------------+
                        | Local CLI view |       | Standby IMAP Provider |
                        | fast FTS query |       | restore target        |
                        +---------------+       +------------------------+
```

Flow summary:

1. `sync` pulls mailbox folders and messages into SQLite.
2. SQLite triggers keep `message_fts` synchronized for instant local search.
3. `search` runs fully local queries against FTS5.
4. `failover` replays cached raw messages into the standby provider.

## Current Capabilities

- Primary mailbox sync over IMAP TLS (port 993 by default).
- Folder discovery from the source account.
- Per-message storage of:
  - folder
  - UID
  - flags
  - subject
  - from
  - to
  - extracted body text
  - full raw message
- Fast search using FTS5 virtual table + triggers.
- Failover upload using IMAP APPEND to a standby account.
- Progress output during sync:
  - folder progress
  - message progress per folder (logged every 10% and on completion)

## Project Layout

- `main.go`: Main program.
- `go.mod`, `go.sum`: Go module and dependency lock file.
- `libs/`: Legacy Pascal/Synapse units (kept for reference).
- `standby.pas`: Legacy Pascal implementation (kept for reference).
- `.env`: Runtime configuration (optional but recommended).

## Requirements

- Go 1.24+
- C toolchain for `go-sqlite3` (macOS command line tools or equivalent)
- SQLite FTS5 enabled build tag (`sqlite_fts5`)

## Build

Build with FTS5 enabled:

```bash
go build -tags sqlite_fts5 -o standby .
```

Binary output:

- `./standby`

## Configuration

Configuration is loaded in this order:

1. Process environment variables.
2. `.env` in current working directory.
3. `.env` next to the compiled executable (fallback).

### Supported Variables

Primary (required for sync):

- `IMAP_SERVER`
- `IMAP_PORT` (default: `993`)
- `IMAP_USER`
- `IMAP_PASS`

Standby (required for failover):

- `STANDBY_IMAP_SERVER`
- `STANDBY_IMAP_PORT` (default: `993`)
- `STANDBY_IMAP_USER`
- `STANDBY_IMAP_PASS`

Storage:

- `SQLITE_DB_PATH` (default: `standby.db`)

### Example `.env`

```env
IMAP_SERVER=imap.mailbox.org
IMAP_PORT=993
IMAP_USER=primary@example.com
IMAP_PASS=your-primary-password

STANDBY_IMAP_SERVER=imap.backup-provider.com
STANDBY_IMAP_PORT=993
STANDBY_IMAP_USER=standby@example.com
STANDBY_IMAP_PASS=your-standby-password

SQLITE_DB_PATH=standby.db
```

## Commands

### Help

```bash
./standby
```

### Sync

Syncs all discovered folders from primary IMAP into SQLite.

```bash
./standby sync
```

What happens:

1. Opens/creates SQLite DB and schema.
2. Lists folders from source IMAP.
3. Selects each folder.
4. Fetches messages, deduping by `(folder_id, uid)`.
5. Stores message metadata, body, and raw content.
6. Updates FTS index via DB triggers.

Progress output:

- Folder progress line after each folder.
- Message progress line every 10% and at 100% for each folder.

### Search

Search local archive with FTS5.

```bash
./standby search "invoice"
./standby search "project alpha" 50
```

Arguments:

- `query` (required)
- `limit` (optional, default `20`)

Output includes folder, UID, subject, and snippet.

### Failover

Upload cached messages from SQLite into standby IMAP.

```bash
./standby failover
./standby failover INBOX
./standby failover INBOX 100
```

Also accepted:

```bash
./standby --failover
```

Arguments:

- `folder` (optional filter)
- `limit` (optional max messages)

Behavior:

1. Reads messages from SQLite.
2. Ensures folder exists on standby (create if needed).
3. Appends full raw messages to standby account.

## SQLite Schema (Overview)

Tables:

- `folders`
- `messages`

Virtual table:

- `message_fts` (FTS5)

Triggers keep FTS rows synced on insert/update/delete.

## Notes and Caveats

- Some server folder names may not be selectable and are skipped.
- Current failover appends messages but does not yet fully replay all IMAP flags semantics on target.
- Body extraction is currently simple header/body split from raw message text.

## Troubleshooting

### Error: `undefined: sqlite3` or FTS table creation fails

Build with FTS5 enabled:

```bash
go build -tags sqlite_fts5 -o standby .
```

### Error: `Primary IMAP settings are required`

Check `.env` location and keys:

- `IMAP_SERVER`
- `IMAP_USER`
- `IMAP_PASS`

### Error: `database is locked`

Another process likely holds the same SQLite file.

Options:

1. Stop other running sync/failover process.
2. Retry with a different DB path:

```bash
SQLITE_DB_PATH=standby-alt.db ./standby sync
```

### Sync interrupted with exit code 130

That is usually Ctrl+C interrupt.

## Security Recommendations

- Do not commit `.env` to source control.
- Use app-specific passwords when possible.
- Restrict file permissions on `.env` and SQLite DB.

## Typical Workflow

```bash
go build -tags sqlite_fts5 -o standby .
./standby sync
./standby search "invoice"
./standby failover INBOX 100
```

## Roadmap

1. Incremental sync with checkpoints - Store last synced UID per folder so sync only pulls new messages by default, with a full-rescan option.

2. True IMAP IDLE mode - Keep a long-lived connection and sync near real-time instead of polling.

3. Robust MIME parsing - Parse multipart/HTML/plaintext, decode charsets, and index a clean text body (not just raw body split).

4. Attachment support - Store attachment metadata (name, MIME type, size, hash), optional binary blob storage, and search/filter by attachment attributes.

5. Flag and state replay on failover - Replay Seen/Flagged/Answered/Draft and internal date to make restored mailbox feel native.

6. Failover dedupe protection - Before append, detect duplicates on standby (Message-ID + hash fallback) to avoid double uploads.

7. Selective sync policies - Include/exclude folders, max message size, date windows, and sender/domain filters.

8. Safer failover modes - Dry-run mode, per-folder restore mode, and transactional checkpoints so interrupted failover resumes cleanly.

9. Better progress and observability - ETA, throughput (msgs/sec), structured logs (json), and per-folder summary at the end.

10. SQLite tuning and maintenance - WAL mode, busy timeout, periodic VACUUM/ANALYZE, index health checks, optional compression for raw source.

11. Data integrity and audit - Message hash validation, sync audit table, and consistency checks (source count vs local count).

12. Security hardening - Encrypted secrets handling, optional encrypted DB at rest, and redaction of credentials in logs/errors.

13. CLI quality-of-life - Subcommands like status, doctor, stats, resume, reindex, and config validate.

14. Export/interop - Export to mbox/maildir, JSON metadata export, and optional webhook/event stream for automation.

15. Testing and reliability - Integration tests against a test IMAP server, retry/backoff strategy, and chaos-safe interruption recovery.