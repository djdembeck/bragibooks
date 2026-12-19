# API reference

The web frontend uses this HTTP API. Responses are JSON unless noted otherwise. Job streams use server-sent events (SSE). See [Security](security.md) for access and authentication.

| Method | Endpoint | Purpose |
| --- | --- | --- |
| `GET` | `/api/health` | Health and version check |
| `GET` | `/api/directories?path=/input` | List a directory |
| `GET` | `/api/directories?path=/input&index=1` | List input entries from the index when enabled and available. Otherwise read the filesystem |
| `GET` | `/api/directories/tree?path=/input` | Read a directory tree |
| `GET` | `/api/directories/stream?path=/input` | Stream directory entries as NDJSON |
| `GET` | `/api/index` | Read input index status |
| `POST` | `/api/index/refresh` | Request an input index scan |
| `GET` | `/api/books` | List books. Supports status, page, and limit filters |
| `POST` | `/api/books` | Add source book entries |
| `GET` | `/api/books/{id}` | Read a book |
| `PUT` | `/api/books/{id}` | Update a book |
| `DELETE` | `/api/books/{id}` | Remove a book |
| `GET` | `/api/books/{id}/match-evidence?book_id=...&release_id=...` | Match source-vs-catalog evidence for one selected record |
| `GET` | `/api/books/{id}/metadata` | Read a book's catalog snapshot, manual override layer, and effective merged values |
| `PUT` | `/api/books/{id}/metadata` | Save the manual override layer, including edited values, explicit clears, artwork choice, and millisecond chapters. This records a database row. Tags are written when a processing job runs. |
| `POST` | `/api/books/{id}/metadata/reset` | Discard the manual override layer and return to the captured catalog values |
| `POST` | `/api/books/{id}/metadata/cover` | Upload local artwork as an immutable per-book cover asset (5 MiB max, the pinned engine's limit) |
| `GET` | `/api/engine/capabilities` | Read engine capabilities |
| `POST` | `/api/engine/preview` | Resolve effective values against the engine's output-name resolver without reading or writing files. The request body is capped at 1 MiB. A larger body is refused with 413. |
| `GET` | `/api/search?query=...&types=books&skip=0&take=20` | Search AudiobookDB |
| `GET` | `/api/search/books/{id}` | Fetch an AudiobookDB book |
| `GET` | `/api/search/releases/{id}` | Fetch an AudiobookDB release |
| `POST` | `/api/output-index/refresh` | Request an output index scan |
| `GET` | `/api/output-profiles` | List saved output profiles |
| `POST` | `/api/output-profiles` | Create a saved output profile |
| `PUT` | `/api/output-profiles/{id}` | Update a saved output profile |
| `DELETE` | `/api/output-profiles/{id}` | Delete a saved output profile |
| `POST` | `/api/process` | Queue processing for matched books. An optional `output_profile_id` applies a saved output profile to the batch |
| `GET` | `/api/jobs?book_id=...` | List processing jobs, optionally filtered to one book |
| `GET` | `/api/jobs/{id}` | Read job status |
| `GET` | `/api/jobs/{id}/stream` | Stream live job output over SSE |
| `GET` | `/api/updates` | Read update-check status and the latest observed release |
| `POST` | `/api/updates/check` | Check GitHub Releases now when update checks are enabled. Manual checks honor a 60-second cooldown. |
| `GET` | `/api/settings` | Read runtime settings |
| `POST` | `/api/settings/audiobookdb/quota` | Check the active AudiobookDB key and read its daily quota without using daily cost units. Includes the key's permissions when AudiobookDB reports them. |
| `PUT` | `/api/settings` | Update runtime settings |
| `POST` | `/api/migrate` | Migrate a legacy database |
| `POST` | `/api/migrate/people` | Recover people from a legacy database |

To monitor a queued job without the web UI, replace `<job-id>` with the job ID:

```sh
curl -N http://localhost:8888/api/jobs/<job-id>/stream
```
