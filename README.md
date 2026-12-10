<p align="center">
  <img width="220" alt="Bragibooks logo"
       src="https://raw.githubusercontent.com/djdembeck/bragibooks/assets/logos/logo.png">
</p>

# Bragibooks

[![CI](https://img.shields.io/github/actions/workflow/status/djdembeck/bragibooks/ci.yml?branch=develop&label=CI)](https://github.com/djdembeck/bragibooks/actions/workflows/ci.yml)
[![License: GPL-3.0-only](https://img.shields.io/github/license/djdembeck/bragibooks.svg)](LICENSE)
[![Docker pulls](https://img.shields.io/docker/pulls/djdembeck/bragibooks.svg)](https://hub.docker.com/r/djdembeck/bragibooks)
[![Docker image version](https://img.shields.io/docker/v/djdembeck/bragibooks.svg)](https://hub.docker.com/r/djdembeck/bragibooks)
[![Contributors](https://img.shields.io/github/contributors/djdembeck/bragibooks.svg)](https://github.com/djdembeck/bragibooks/graphs/contributors)

With minimal setup, tag your audiobooks consistently using AudiobookDB metadata.

Bragibooks is a self-hosted web app that helps you match your books with [AudiobookDB](https://audiobookdb.org/). It uses [`m4b-merge`](https://github.com/djdembeck/m4b-merge) to merge `mp3`, `m4a`, and `m4b` chapters, convert audio, clean existing metadata, and write tags. You can follow each job as it runs. The app is local-first, with no account and no telemetry.

## Contents

- [Background](#background)
- [Screens](#screens)
- [Install](#install)
  - [Docker](#docker)
  - [Existing binary](#existing-binary)
- [Usage](#usage)
- [Configuration](#configuration)
- [Security](#security)
- [Upgrading](#upgrading)
- [API](#api)
- [Building and development](#building-and-development)
- [Contributing](#contributing)
- [Maintainers](#maintainers)
- [License](#license)

## Background

Bragibooks takes its name from [Bragi](https://en.wikipedia.org/wiki/Bragi), the Norse god of poetry. It's a fitting name for an app for spoken books and music. The aim is a calm place to work, where you can see what your books are doing as you select and match them, queue them, and follow them to completion.

## Screens

The interface follows your system color scheme by default. You can also use the header control to choose System, Light, or Dark, and your browser remembers your choice. Here's the overview in both light and dark mode:

| Light mode | Dark mode |
| --- | --- |
| <p align="center"><img width="100%" alt="Bragibooks overview in light mode: pipeline status, next action, and recent books" src="https://raw.githubusercontent.com/djdembeck/bragibooks/assets/screens/record-workspace/overview-desktop.png"></p> | <p align="center"><img width="100%" alt="Bragibooks overview in dark mode: pipeline status, next action, and recent books" src="https://raw.githubusercontent.com/djdembeck/bragibooks/assets/screens/record-workspace/overview-desktop-dark.png"></p> |

## Install

You can run Bragibooks in Docker or use an existing binary. Either way, you'll point it at directories for your books.

### Docker

You need Docker and writable host directories for configuration, input books, output books, and completed source files.

**Bragibooks and `m4b-merge` rename and tag source files during processing.** For your first run, put a copy of one audiobook in the input directory. You can use audiobook files or folders. Replace `/path/to/input`, `/path/to/output`, and `/path/to/completed` with the absolute paths you chose.

The image tries to change ownership of `/config`, `/input`, and `/output` recursively when it starts as root. By default it then runs as UID `99` and GID `100`. Use dedicated directories rather than your home directory.

The example publishes a port on the Docker host. **Do not expose it directly to the public internet.** See [Security](docs/security.md) before setting up remote access.

```sh
mkdir -p "$PWD/config"
docker run --rm -d --name bragibooks \
  --publish 8888:8000 \
  --volume "$PWD/config:/config" \
  --volume /path/to/input:/input \
  --volume /path/to/output:/output \
  --volume /path/to/completed:/input/done \
  --env SERVER_PORT=8000 \
  --env DIRECTORIES_INPUT_DIR=/input \
  --env DIRECTORIES_OUTPUT_DIR=/output \
  --env DIRECTORIES_COMPLETED_DIR=/input/done \
  ghcr.io/djdembeck/bragibooks:develop
```

Open <http://localhost:8888> on the Docker host. On another machine on your network, open `http://<server-LAN-IPv4>:8888`, replacing `<server-LAN-IPv4>` with the Docker host's LAN IPv4 address. The Bragibooks overview should appear. You can also check the server:

```sh
curl http://localhost:8888/api/health
```

A running server returns `"status":"ok"` and its version. Then [select and match your first books](#usage). If the container exits, see [Recover startup logs](docs/upgrading.md#recover-startup-logs).

The image includes `ffmpeg` and `m4b-merge`, so you do not need a host toolchain. The `/config` mount keeps the SQLite database and runtime configuration across container recreation. `AUDIOBOOKDB_API_KEY` is optional and enables AudiobookDB requests that require a key.

`develop` is the rolling development image. For a stable deployment, use a versioned release tag instead. The equivalent Docker Hub image is `djdembeck/bragibooks:develop`. See [Upgrading](docs/upgrading.md) for version selection and backups.

### Existing binary

An existing `bragibooks` binary needs [`m4b-merge`](https://github.com/djdembeck/m4b-merge) version `2.3.1` or later on `PATH`. Install `ffmpeg` and `ffprobe` too, to extract covers and metadata from source files. Run the binary with your directories:

```sh
DIRECTORIES_INPUT_DIR=/path/to/input \
DIRECTORIES_OUTPUT_DIR=/path/to/output \
DIRECTORIES_COMPLETED_DIR=/path/to/completed \
./bragibooks
```

The default port is `8000`. By default, `SERVER_HOST` is empty and the server binds all interfaces. Set `SERVER_HOST=127.0.0.1` for loopback only. See [Building and development](#building-and-development) to build from source.

## Usage

Once Bragibooks is running, you can bring in books from your input directory and check their matches before queueing them for processing. Here's how the flow fits together:

1. Open Import and select audiobook folders or files from the input directory. If a source is already in the pipeline, it will be dimmed and marked "Already in queue".
2. Match the books against AudiobookDB, then confirm or correct the book, release, author, and narrator. If the first match isn't right, you can use custom search.
3. When you're happy with the matches, select the matched books and queue them. You can choose a saved output profile from Settings for an output directory, path format, or both. Each job records its output directory, path format, and completed directory, so later settings changes do not redirect queued work.
4. While the jobs run, follow the live output. Once they finish, review the books and any errors. Jobs can take seconds or hours, depending on the files.

If Bragibooks finds an existing output file, compare it with the new source before queueing. For a path conflict, **Replace file** replaces it and **Keep both** lets you choose a folder and name for the new file. When the paths differ, **Process new file** keeps the existing file unless you select it for removal. **Skip processing** leaves that book out of the batch. Reprocessing a finished book runs the same check.

In **Full comparison**, **History** can show whether Bragibooks processed a file and whether that run copied or re-encoded its audio. A copy stamp does not describe how the source was originally encoded. Bragibooks requests these tags from engines that support them. Older engines still process books without adding them, and file modes that reuse the original leave its tags unchanged.

## Configuration

The Docker command above sets the three directories to get you started. You can adjust processing options and other settings in the app as you go. Environment variables override YAML settings, and some also pin settings that would otherwise be editable in the app.

For the documented variables, defaults, YAML examples, and pin behavior, see [Configuration](docs/configuration.md). If you're setting up a proxy, see [Reverse proxy](docs/reverse-proxy.md).

## Security

By default, protected routes accept keyless requests only from loopback and private IPv4 networks. The web interface has no login screen, and an optional external API key permits API access from other addresses. Do not expose the port directly to the public internet. Before setting up remote access, see [Security](docs/security.md) for the access rules and options.

## Upgrading

Before updating, back up your configuration and audio. You'll find Docker steps, rollback guidance, release notes, and a guide to migrating from the Python app in [Upgrading](docs/upgrading.md).

## API

Bragibooks uses an HTTP API for the web app. If you'd like to work with it directly, the [API reference](docs/api.md) covers the endpoints and includes an example of streaming job output.

## Building and development

If you'd like to build Bragibooks from source, you'll need Go `1.26+` and [Bun](https://bun.sh/). The resulting binary also needs the runtime tools described under [Existing binary](#existing-binary).

To build and run the app:

```sh
make build
make run
```

`make build` builds the frontend and embeds it in the Go binary. If `ffprobe` is missing at runtime, imports continue, but source metadata extraction records errors. If `ffmpeg` is missing, source cover art is not extracted.

<details>
<summary>Build without Make</summary>

```sh
cd web
bun install --frozen-lockfile
bun run build
cd ..
rm -rf webfs/build
cp -r web/build webfs/build
go build -tags webui -ldflags="-s -w" -o bragibooks ./cmd/bragibooks
```

</details>

To build and run a local Docker image:

```sh
docker build -f docker/Dockerfile -t bragibooks:local .
docker run --rm -p 8888:8000 \
  -v "$PWD/config:/config" \
  -v /path/to/input:/input \
  -v /path/to/output:/output \
  -v /path/to/completed:/input/done \
  -e DIRECTORIES_INPUT_DIR=/input \
  -e DIRECTORIES_OUTPUT_DIR=/output \
  -e DIRECTORIES_COMPLETED_DIR=/input/done \
  bragibooks:local
```

The [production Compose file](docker/docker-compose.yml) also uses `bragibooks:local`. It reads `BRAGIBOOKS_INPUT_DIR` and `BRAGIBOOKS_OUTPUT_DIR` for host paths. By default, completed files stay under `/input/done` in the input volume. The file shows how to mount them separately.

For backend hot reload, install `air` and run `make watch`. For the two-service development environment:

```sh
docker compose -f docker/docker-compose.dev.yml up --build
```

Open <http://localhost:5175>. The Go backend runs on port `8000`. Vite runs on `5175` and proxies `/api` and `/covers`. The Compose file mounts the repository and separate writable media directories. Set `BRAGIBOOKS_INPUT_DIR` and `BRAGIBOOKS_OUTPUT_DIR` to use other host directories. Do not mount a home directory: Bragibooks and `m4b-merge` rename and tag inputs during processing.

The development backend allows the service name `bragibooks-dev` as a Host. If you set `VITE_PROXY_TARGET` to another DNS hostname, add it to the backend's allowed hosts. The Dockerfile and Compose images are digest-pinned, and Renovate manages their digest updates.

## Contributing

If you'd like to report a bug, make a proposal, or contribute, [CONTRIBUTING.md](CONTRIBUTING.md) covers the workflow. Feature work normally targets `develop`, and CI checks formatting, vetting, module tidiness, frontend type checks, builds, and tests. Maintainers can find the release process in [Releasing](docs/releasing.md).

## Maintainers

- [@djdembeck](https://github.com/djdembeck): idea and initial work

Contributors are recorded using the [all-contributors](https://allcontributors.org/) specification:

- [Koby Huckabee](https://koby.huckabee.dev) (`AceTugboat`): code, ideas/planning/feedback, and documentation
- [Andreas](https://pilabor.com) (`sandreas`): tools

Find version-specific notes in [GitHub Releases](https://github.com/djdembeck/bragibooks/releases) and unreleased changes and older releases in [CHANGELOG.md](CHANGELOG.md).

## License

[GPL-3.0-only](LICENSE), GNU General Public License v3.
