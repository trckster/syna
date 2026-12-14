# Syna

Syna keeps selected folders in sync between your Linux devices through a server
you control. The server stores only encrypted sync metadata and object blobs; the
workspace key stays on the clients, so the server can relay and retain data
without being able to read file contents.

![Preview](./docs/preview.png)

## Installation

### #1 Server Installation

Deploy one Syna server and give it persistent storage. The server should be
reachable over HTTPS at the same public URL your clients will use, for example
`https://syna.example.com`.

In Coolify:

1. Create a new resource and point Coolify at this repository. Use `Public
   Repository` for a public repo, or the appropriate GitHub App / Deploy Key
   option for a private repo.
2. In Git Source, set Branch to `master`.
3. After Coolify checks the repository, set the build pack to `Dockerfile`.
4. Set the Dockerfile location to `/deploy/docker/Dockerfile.server`.
5. In Network, set `Ports Exposes` to `8080` and leave `Port Mappings` empty.
6. In Domains, set the HTTPS URL clients will use, for example
   `https://syna.example.com`.
7. Leave `SYNA_MAX_WORKSPACES=10` for the default hosted limit, or set a
   different finite value. Use `0` only if this server should allow unlimited
   workspace creation.
8. In Persistent Storage, add a Docker volume:
   - Name: `syna-data`
   - Source Path: leave empty
   - Destination Path: `/var/lib/syna`
9. In Healthcheck, set port to `8080` and path to `/readyz`.

Do not use container-local ephemeral storage for `/var/lib/syna`; it contains
the SQLite database and encrypted object store.

For non-Coolify Docker deployments, see [`deploy/README.md`](./deploy/README.md).

### #2 Client Installation

Install the latest client release (Linux only):

```bash
curl -fsSL https://raw.githubusercontent.com/trckster/syna/master/scripts/install.sh | sh
```

## First Use

Connect the first Linux device to your server:

```bash
syna connect https://syna.example.com
```

Start syncing a folder:

```bash
syna add "$HOME/Documents"
```

Connect another Linux device to the same workspace:

```bash
syna connect https://syna.example.com
```

Enter the recovery key from the first device when prompted.

When joining an existing workspace, `syna connect` shows a progress bar in the
terminal while restoring folders and files and applying remaining changes. The
percentage is an estimate weighted by sync phase and folder, using restored bytes
and entries within each folder; it reaches 100% when the initial sync completes.
File and byte counts refer to the current folder or file. Progress is written to
stderr only when it is a terminal, so redirected output stays free of animation.

## Client Commands

```text
syna connect <server-url>   Connect this device to a Syna server
syna connect --recreate <server-url>
                            Recreate a purged workspace with its retained key
syna disconnect             Disconnect this device and stop local sync
syna key show               Print the stored workspace recovery key
syna add <path>             Start syncing a file or directory
syna rm <path>              Stop syncing a path without deleting local files
syna status                 Show sync and connection state
syna status --watch         Stream local status changes as JSON lines
syna panel install          Add the Omarchy status panel
syna uninstall              Remove Syna from this client
syna version                Show client version
syna service refresh        Refresh and restart the user service
syna help                   Show command help
```

`syna connect` starts or contacts the local background daemon automatically when
`daemon_auto_start` is enabled. Client config is stored under
`$XDG_CONFIG_HOME/syna`, and local state is stored under `$XDG_STATE_HOME/syna`.
After `syna disconnect`, the local stored recovery key is removed; reconnecting
that device requires entering a recovery key again.

On systems with user systemd, the daemon is managed as:

```bash
systemctl --user status syna.service
```

## Omarchy status panel

On an Omarchy desktop with the Quickshell bar, run:

```bash
syna panel install
```

This installs the bundled `syna.status` widget under
`$XDG_CONFIG_HOME/omarchy/plugins` (default `~/.config/omarchy/plugins`) and adds
it to the right of the bar. Click **Syna** for connection details, pending
operations, warnings, and synced paths. English and Russian are included; the
panel follows the shell language and theme.

The indicator distinguishes downloading (`↓`), uploading (`↑`), both (`↕`),
checking files or syncing (`↻`), and up to date (`✓`). It also reports connecting,
catching up, queued changes, warnings, sync errors, nonempty destination blocks,
disconnection, an unavailable daemon, and a workspace removed from the server.
A live connection alone does not mean all transfers have finished. Older daemons
show an update notice until `syna service refresh` restarts them with this binary.

The widget runs `syna status --watch`, reading the local Unix socket twice per
second and emitting JSON only when the status changes. It never starts the daemon
or makes network requests. Very short operations may finish between samples.
Pause or resume monitoring from the panel, or disable it with:

```bash
omarchy bar set syna.status enabled false --json
```

The installed widget records the absolute path of the installing binary. Run
`syna panel install` again after moving the binary or updating the widget.
Remove it from the bar with `omarchy plugin disable syna.status`; its files can
then be removed from `~/.config/omarchy/plugins/syna.status`.

## Upgrading the client

The installer refreshes an existing user service to point to the newly installed
binary and restarts it. For a configured workspace with `daemon_auto_start=true`,
it also restores startup at the next login.

After manually installing or building a new client, run that binary explicitly:

```bash
/path/to/new/syna service refresh
/path/to/new/syna status
```

`status` includes the running daemon's build information and executable fingerprint
and warns if it differs from the CLI, including for development builds. Pulling source or replacing a binary alone does not update an
already-running daemon. `service refresh` restarts the service, so active transfers
may be retried. Clients with `daemon_auto_start=false` are not automatically enabled
for future logins.

## Uninstall

To remove Syna from a Linux client:

```bash
syna uninstall
```

## Server Operations

Production servers should run behind HTTPS with WebSocket upgrade support for
`/v1/ws`. The raw backend listener should not be exposed directly to the public
internet.

Useful server commands:

```text
syna-server serve
syna-server migrate
syna-server gc
syna-server stats
syna-server doctor
syna-server purge-workspace <workspace-id>
syna-server version
```

`purge-workspace` irreversibly deletes one workspace's server-side metadata and
encrypted objects. Stop `syna-server serve` before running it. Get the workspace
ID from `syna status` on a connected client. Other workspaces and shared object
blobs are preserved.

See [`deploy/README.md`](./deploy/README.md) for Docker Compose, Coolify,
reverse-proxy, backup, restore, and upgrade guidance.

## Development

Local development requires Linux, Go `1.27.3`, CGO-enabled SQLite build support,
and a C compiler such as `build-essential` on Debian or Ubuntu. For Linux ARM64
release archives, install `gcc-aarch64-linux-gnu` as well.

Build both binaries into `./bin`:

```bash
mkdir -p ./bin
go build -o ./bin/syna ./cmd/syna
go build -o ./bin/syna-server ./cmd/syna-server
```

Run tests:

```bash
go test ./...
go vet ./...
./scripts/coverage.sh
./scripts/smoke.sh
```

New release:

```bash
VERSION=vX.Y.Z ./scripts/release.sh
gh release create vX.Y.Z dist/syna-vX.Y.Z-linux-*.tar.gz \
    --title vX.Y.Z --notes "Lorem ipsum"
```

## Known Limitations

- Linux only.
- One workspace per client installation.
- Backend horizontal scaling is unsupported for v1.
- Symlinks and special files are skipped and surfaced as warnings.
- Renames sync as delete plus put.
- Local HTTP requires `SYNA_ALLOW_HTTP=true` and is only for development.
