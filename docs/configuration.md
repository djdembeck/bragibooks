# Configuration

Bragibooks reads `config/config.yaml` and environment variables. Environment variables take precedence over YAML and defaults. Database settings sit below environment and YAML settings. Settings can also be changed at runtime through `PUT /api/settings` and are persisted by the app. Some environment variables pin a setting, as noted below.

## Environment variables

| Variable | Purpose | Default |
| --- | --- | --- |
| `SERVER_HOST` | Address for the HTTP server | empty (all interfaces, set `127.0.0.1` for loopback only) |
| `SERVER_ALLOWED_HOSTS` | Additional exact Host names or addresses, comma-separated. Restart after changing. | empty (`localhost` and literal loopback/private addresses remain available) |
| `BRAGIBOOKS_TRUSTED_PROXIES` | Comma-separated proxy IPs or CIDRs whose `X-Forwarded-For` is trusted. Only XFF is parsed. Environment only. Restart after changing. | empty (forwarding headers are not trusted) |
| `SERVER_PORT` | HTTP port | `8000` |
| `SERVER_API_ENDPOINT_ENABLED` | A non-empty value pins the External API enabled flag and prevents the saved database flag from loading. `true` enables it. `false` pins it off, including when Settings had enabled it. The loader accepts Go boolean spellings such as `1` and `0`; an invalid value makes configuration loading fall back to built-in defaults, which can affect unrelated settings. Settings shows the flag read-only and refuses enable or disable requests. You can still regenerate the key when the API is enabled. When unset or empty, the saved or YAML value controls the flag. | empty |
| `DATABASE_PATH` | SQLite database path | `config/bragibooks.db` |
| `M4B_MERGE_BINARY` | `m4b-merge` executable name or path | `m4b-merge` |
| `AUDIOBOOKDB_API_KEY` | Optional AudiobookDB API key. A non-empty value overrides keys saved in Settings, YAML, or the database. If empty or unset, Bragibooks checks `API_KEY_API_KEY` before using the saved key. | empty |
| `API_KEY_BASE_URL` | AudiobookDB API base URL | `https://audiobookdb.org/api` |
| `DIRECTORIES_INPUT_DIR` | Source audiobook directory | unset |
| `DIRECTORIES_OUTPUT_DIR` | Destination directory for processed books | unset |
| `DIRECTORIES_COMPLETED_DIR` | Directory for completed source files | unset |
| `DIRECTORIES_INDEXING_ENABLED` | Forces input directory pre-indexing on at boot only for the exact value `"true"`. Any other value, such as `false`, `1`, `yes`, or `TRUE`, is ignored and the saved or YAML preference stays in effect. Use the Settings toggle to disable it. | `false` |
| `DIRECTORIES_OUTPUT_INDEXING_ENABLED` | Forces output directory indexing on only for the exact value `"true"`. Any other value, such as `false`, `1`, `yes`, or `TRUE`, is ignored and the saved or YAML preference stays in effect. | `false` |
| `PROCESSING_NUM_CPUS` | Number of processing workers | `1` |
| `PROCESSING_PATH_FORMAT` | Output path format | `{author}/{title}` |
| `PROCESSING_METADATA_FIELDS` | Comma-separated embedded-metadata fields processing may write: `title`, `subtitle`, `authors`, `narrators`, `series`, `description`, `genres`, `year`, `publisher`, `cover`. While set, this pin controls processing jobs. The Settings UI shows the selection read-only and ignores saves to it, while applying unrelated changes. The pin is not saved in durable stores and stops applying when removed. | empty (all supported fields) |
| `PROCESSING_METADATA_CHAPTERS` | Chapter write policy: `write` or `preserve`. While set, this pin controls processing jobs. The Settings UI shows the policy read-only and ignores saves to it, while applying unrelated changes. The pin is not saved in durable stores and stops applying when removed. | `write` |
| `PROCESSING_METADATA_UPSTREAM_ONLY` | Makes the matched AudiobookDB metadata authoritative: the finished file carries the upstream metadata and any embedded tag the upstream record does not carry is removed. `true` or `false`. The setting defaults to on. While set, this pin controls processing jobs and the per-field write selection has no effect. The Settings UI shows the setting read-only and ignores saves to it, while applying unrelated changes. The pin is not saved in durable stores and stops applying when removed. | on |
| `PROCESSING_METADATA_EXTRA_ATOMS` | Non-core atom policy: `preserve` or `clear`. `preserve` leaves every engine-owned atom untouched. `clear` removes them all, keeping the freeform processing stamps. While set, this pin controls processing jobs. The Settings UI shows the policy read-only and ignores saves to it, while applying unrelated changes. The pin is not saved in durable stores and stops applying when removed. | `preserve` |
| `PROCESSING_REGION` | Accepted for compatibility with older setups, with no effect | `us` |
| `PROCESSING_LOG_LEVEL` | Processing log level | `info` |
| `PROCESSING_FILE_MODE` | How the finished `.m4b` relates to the source: `copy`, `move`, `hardlink`, or `symlink`. Non-copy modes apply only to single native `.m4a` or `.m4b` runs. Other runs fall back to `copy` with a job-log warning. While set, the pin wins at startup over the saved or YAML preference. | `copy` |
| `PROCESSING_COVER_RESOLUTION` | Resolution of the catalog cover embedded in the output: `original`, `detail` (1200px), `large` (768px), `medium` (384px), or `small` (192px). Bragibooks fetches the cover from AudiobookDB when a book is matched. Re-match to apply a new choice. If a matched catalog record has no original cover, Bragibooks uses the 1200px detail derivative and logs the fallback. A cover-only backfill of an unmatched persisted cover can use the detail derivative without that log message. While set, the pin wins over the saved or YAML preference. | `original` |

In the Docker image, `DATABASE_PATH` defaults to `/config/bragibooks.db` instead. For the External API and its legacy token migration, see [Security](security.md). For `SERVER_ALLOWED_HOSTS` and `BRAGIBOOKS_TRUSTED_PROXIES`, see [Reverse proxy](reverse-proxy.md).

On Linux and macOS, symlink mode requires every source path component to be owned by root or the Bragibooks service account. Otherwise Bragibooks keeps the processed copy in the output directory and logs a warning. To use symlink mode, store the source under a tree owned by root or the service account.

## YAML

For a Docker setup, put `config.yaml` in the host directory mounted at `/config`. The app also searches for `config/config.yaml` relative to its working directory:

```yaml
server:
  port: 8000

directories:
  input_dir: /input
  output_dir: /output
  completed_dir: /input/done
  indexing_enabled: false
  # output_indexing_enabled: false            # or: true

processing:
  num_cpus: 1
  path_format: "{author}/{title}"
  region: us
  # metadata_fields: [title, authors, cover]  # omit for all supported fields
  # metadata_chapters: write                  # or: preserve
  # metadata_upstream_only: true              # or: false; defaults to true
  # metadata_extra_atoms: preserve            # or: clear
  # file_mode: copy                           # or: move, hardlink, symlink
  # cover_resolution: original                # or: detail, large, medium, small
```

Most environment variables use the uppercase form of the YAML path. For example, `server.port` becomes `SERVER_PORT` and `directories.input_dir` becomes `DIRECTORIES_INPUT_DIR`. The AudiobookDB key uses `api_key.api_key` in YAML. The remaining supported YAML keys include `database.path`, `m4b_merge.binary`, `api_key.base_url`, `processing.log_level`, `processing.path_format`, and `processing.region`. The region also accepts the legacy `REGION` alias.

The loader normally looks for `config/config.yaml`. It also searches the working directory, `/app/data`, and `/config`. If no YAML file exists, Bragibooks uses environment variables, defaults, and saved database-backed settings.

## Output directories

Saved output profiles and queue output-directory overrides require an absolute path. On Windows, `C:\...` and UNC roots are accepted alongside `/`-prefixed Unix paths.
