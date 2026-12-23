# JellySynnc

Sync media from remote Jellyfin servers to a local Jellyfin instance using `.strm` files. When a remote has media your local server doesn't, JellySynnc writes a `.strm` pointer file so Jellyfin can stream it directly from the remote: no copying, no duplication.

## How it works

1. Read the target and remote libraries in pages. Check that each scan returns the expected number of distinct Jellyfin items.
2. Group remote copies by media type, resolution and shared provider IDs. Apply the configured tie breakers once per group.
3. Check existing stream files and SQLite tracking records before writing missing streams.
4. Remove verified streams whose source disappeared only after a successful scan and write pass. An empty remote inventory alone never triggers deletion.

Movie matching can also use a normalized title and production year when servers use different providers. Conflicting IDs from the same provider prevent a title match. An unidentified target with no year can still match by exact title. Episodes can match by series provider ID, season and episode number, including season zero. When numbering is unavailable, the episode title must match within the same series. Distinct known resolutions remain separate.

### Recovering stream files

After losing the database, restore the same configuration and run `JellySynnc --config config.yaml sync`. Each sync searches the configured `local_path` directories for regular `.strm` files, including files Jellyfin has already indexed. A single matching URL from the current remote inventory lets JellySynnc rebuild tracking at the original local path. This also repairs a partially populated database. A tracked file missing from disk can be recreated on the next successful sync.

Use dedicated output directories. An existing file with the same stream URL can become managed and eligible for future updates and deletion. Matching uses the complete URL after trimming surrounding whitespace. If the streaming host, base path, or remote filename changed since the database was lost, the old pointer may need manual review. Multiple existing files for the same variant are left in place and logged.

SQLite migrations run automatically. Existing rows gain a content hash when their URL is verified. JellySynnc refuses to overwrite unrelated files or delete unverified legacy pointers. If a remote scan fails, new items from healthy libraries can still sync, but existing streams stay in place and the run reports an error. A failed target scan stops the run before writes.

### Reviewing duplicate streams

After a successful sync JellySynnc consolidates exact duplicate tracking rows, keeping the oldest record. The path, remote, item ID, provider metadata, media type, resolution, encoding and content hash must all agree. This cleanup affects SQLite only.

To save a JSON report while running a normal sync, run this command.

```bash
JellySynnc --config config.yaml sync --report > reconciliation.json
```

The report lists the number of redundant rows removed during final cleanup, groups of local files containing identical stream URLs, and media variants matched to different URLs. It uses local paths and omits the URLs themselves. Review the listed files before removing any copies. The summary also appears in the sync log.

## Features

- **No file copying**: `.strm` files are tiny text files; Jellyfin streams the actual content from the remote
- **Multi-remote**: sync from any number of remote Jellyfin servers
- **Deduplication**: provider ID matching prevents writing the same item twice
- **Multi-resolution support**: 1080p and 4K versions of the same title coexist with automatic filename suffixes
- **Tie-breaking**: configurable priority rules when the same item is available from multiple remotes (prefer `h265`, prefer `4K`, etc.)
- **Incremental sync**: tracks synced items in SQLite; only writes what's missing, only removes what's gone
- **Safe deletion**: refuses to delete any file that isn't a `.strm`
- **Two run modes**: one-shot (`sync`) or daemon with polling (`listen`)
- **Structured logging**: `log/slog` JSON-friendly output throughout
- **No CGO**: pure-Go SQLite via `modernc.org/sqlite`

## Installation

See [Docker Compose](#docker-compose) for container deployment.

### From source

Requires Go 1.25+.

```bash
go install github.com/andrew-avinante/JellySynnc@latest
```

### Build manually

```bash
git clone https://github.com/andrew-avinante/JellySynnc
cd JellySynnc
go build -o JellySynnc .
```

## Usage

```
JellySynnc --config config.yaml sync     # one-shot sync
JellySynnc --config config.yaml listen   # sync on start, then poll on interval
```

### Flags

| Flag | Description |
|---|---|
| `--config` | Path to config YAML (required) |

### Scheduled sync

`listen` validates the schedule, syncs immediately, then starts the scheduler. It skips ticks while a sync is running and logs failures so the next run can proceed. SIGINT or SIGTERM cancels active work and waits for it to finish before closing SQLite.

```bash
JellySynnc --config config.yaml listen --schedule '30m'
JellySynnc --config config.yaml listen --schedule '*/15 * * * *'
JellySynnc --config config.yaml listen --schedule 'CRON_TZ=Europe/London 0 3 * * *'
```

The first setting provided wins, in this order: `--schedule`, `JELLYSYNNC_POLL_INTERVAL`, YAML `poll_interval`, then the default `15m`. Use a positive duration in whole seconds, a descriptor such as `@every 30m` or `@hourly`, or a five-field cron expression (minute, hour, day of month, month, day of week). Quote cron expressions in YAML. Calendar schedules use the process timezone unless you specify `CRON_TZ`.

## Configuration

JellySynnc is configured via a YAML file. Use `JELLYSYNNC_DB_PATH` or `JELLYSYNNC_POLL_INTERVAL` to override the database path or schedule.

### Example `config.yaml`

```yaml
# Local Jellyfin server that will receive .strm files
target:
  name: "Home"
  url: "http://localhost:8096"
  api_key: "your-local-api-key"

# SQLite database path (default: JellySynnc.db)
db_path: /var/lib/JellySynnc/JellySynnc.db

# How often to poll when running in listen mode (default: 15m)
poll_interval: 30m

# Remote Jellyfin servers to sync from
remotes:
  - id: "remote-a"
    name: "Friend's Server"
    api_url: "https://jellyfin.friend.example.com"
    api_key: "remote-api-key"

    # Base URL written inside .strm files. Must be reachable from the
    # machine running Jellyfin (can differ from api_url).
    strm_url: "https://jellyfin.friend.example.com"

    # Filesystem path prefix on the remote where media files live.
    # JellySynnc strips this when building relative paths.
    root_start: "/media"

    # Map each remote library to a local directory where .strm files will be written
    library_mappings:
      - remote_name: "Movies"
        local_path: "/media/strm/Movies"
      - remote_name: "TV Shows"
        local_path: "/media/strm/TV Shows"
        # Sync items that have no IMDB/TVDB/TMDB IDs (default: false)
        sync_unknown_provider_ids: true

  - id: "remote-b"
    name: "Second Server"
    api_url: "http://192.168.1.50:8096"
    api_key: "another-api-key"
    strm_url: "http://192.168.1.50:8096"
    root_start: "/srv/media"
    library_mappings:
      - remote_name: "Movies"
        local_path: "/media/strm/Movies"

# When the same item is available from multiple remotes, these rules pick the winner.
# Rules are evaluated in order; first match wins. Falls back to config order.
tie_breaker_fields:
  - field: "encoding"
    value: "h265"
  - field: "resolution"
    value: "4K"
```

### Config reference

| Key | Type | Default | Description |
|---|---|---|---|
| `target.url` | string | required | Local Jellyfin base URL |
| `target.api_key` | string | required | Local Jellyfin API key |
| `db_path` | string | `JellySynnc.db` | SQLite database file path |
| `poll_interval` | string | `15m` | Duration or cron schedule for `listen` mode |
| `remotes[].id` | string | required | Unique identifier for this remote |
| `remotes[].api_url` | string | required | Jellyfin API endpoint for the remote |
| `remotes[].strm_url` | string | required | Base URL written inside `.strm` files |
| `remotes[].api_key` | string | required | API key for the remote |
| `remotes[].root_start` | string | required | Filesystem prefix to strip from remote paths |
| `remotes[].library_mappings` | list | required | Maps remote library names to local `.strm` directories |
| `remotes[].library_mappings[].sync_unknown_provider_ids` | bool | `false` | Sync items with no provider IDs (IMDB/TVDB/TMDB); uses a synthetic `jellyfin:<remote_id>:<item_id>` key for deduplication |
| `tie_breaker_fields` | list | none | Ordered preference rules for multi-remote deduplication |

### Getting a Jellyfin API key

Dashboard > Administration > API Keys > + (add key)

## Docker Compose

Use `compose.yaml` and `config.example.yaml` from this repository. For a new installation, prepare the files as the user who will own the database and stream files.

```bash
cp -n config.example.yaml config.yaml
chmod 600 config.yaml
mkdir -p data strm
```

Edit `config.yaml` before starting. Set API keys and replace `localhost` with a Jellyfin address reachable from the container, such as a LAN address or a service name on a shared Docker network. Each `strm_url` must be reachable from Jellyfin itself.

- Compose mounts `config.yaml` read-only. Keep `db_path` under `/var/lib/JellySynnc` (host `./data`).
- Set each `local_path` under `/media/strm` (host `./strm`). Give Jellyfin read access to those files. They contain API keys.
- Set `PUID` and `PGID` in `.env` to the numeric user and group IDs with read access to the config and write access to both directories. Both default to `1000`.
- Set `TZ=Europe/London` in `.env` to change the default UTC timezone. Optionally set `JELLYSYNNC_POLL_INTERVAL="0 3 * * *"` there to override YAML.

**Migrating an existing installation?** Stop and disable the old service first (`sudo systemctl disable --now JellySynnc` for the previous unit). Back up the database directory and config. Adjust the bind mounts to reuse your existing data and stream directories, preserving the paths recorded in SQLite. Run only one scheduler per database.

### Start and update

Once an image has been published, run these commands for the first start and for upgrades.

```bash
docker compose pull
docker compose up -d
docker compose logs -f jellysynnc
```

Use `docker compose down` to stop. To pin a release or roll back, set `JELLYSYNNC_VERSION` in `.env` to a published image tag including its leading `v`, then repeat the pull and start commands. Back up SQLite before upgrades and check migration compatibility before downgrading.

To build from a checkout before the first image release, run the following after configuring the mounts.

```bash
docker build -t ghcr.io/andrew-avinante/jellysynnc:local .
JELLYSYNNC_VERSION=local docker compose up -d --pull never
```

### Publishing images

Publishing a GitHub release runs the [release workflow](.github/workflows/release.yml). It uploads the standalone binaries and publishes a Linux AMD64/ARM64 image to `ghcr.io/andrew-avinante/jellysynnc` with the release tag. Stable releases also update `latest`. Prereleases get only the version tag. Earlier releases are not backfilled.

The workflow uses the repository token with package write permission. After the first publication, check the package settings on GitHub and make the package public for anonymous pulls.

## How `.strm` files work

A `.strm` file is a plain text file containing a single URL. Jellyfin treats it like any other media file; it reads the URL and streams the content directly. No transcoding happens on the JellySynnc side.

Example `.strm` content:
```
https://jellyfin.friend.example.com/Videos/abc123/stream?api_key=...
```

The file is placed in the local path you configure under `library_mappings`, preserving the original directory structure from the remote (minus the library root).

## Planned features

- **Webhook mode**: receive Jellyfin webhook events (`ItemAdded`, `ItemDeleted`) to sync in real time rather than on a polling interval — eliminates the lag between a remote adding content and the `.strm` file appearing locally
- **Post-sync library scan**: after writing or deleting `.strm` files, trigger a Jellyfin library scan on the affected local libraries via the API so new content appears immediately without waiting for Jellyfin's scheduled scan
- **Dry-run mode**: preview what would be added or removed — paths, URLs, affected remotes — without writing any files or touching the database; useful for validating config before a first run
- **Push notifications**: emit a summary on sync completion or error to ntfy, Discord, or Slack
- **Selective sync filters**: per-remote or global rules to include or exclude media by type, year range, genre, or title pattern

## Database

JellySynnc keeps a SQLite database (`JellySynnc.db` by default) with two tables:

- **`synced_items`**: one row per `.strm` file written, tracking remote ID, Jellyfin item ID, provider IDs, resolution, encoding, and file path
- **`sync_runs`**: one row per sync execution with start time, status, items added/removed, and any error message

The database is the source of truth for the removal pass; JellySynnc never scans the filesystem for orphans.
