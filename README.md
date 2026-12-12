# Lost Saga updater
 It reads patch manifests, mirrors or extracts patch files, and runs multiple clients on independent schedules. Each client can use a local folder, Cloudflare R2, AWS S3, or a compatible S3 endpoint.

## Run

Go 1.26 or later is required.

```sh
go build -o losa-updater .
cp updater.example.json updater.json
./losa-updater check --config updater.json --client KLS
./losa-updater sync --config updater.json --client KLS
./losa-updater daemon --config updater.json
```

KLS uses the legacy Korea preset. The LSO patch URL and R2 endpoint and bucket are examples to replace with your own values. The example daemon selects all configured clients. Use `--client KLS` or `--client LSO` to run just one. Run the daemon under your service manager if you want it to restart after a reboot. It handles SIGTERM and Ctrl+C and saves completed transfers before exit.

## Run KLS on a VPS with Docker

Run these commands from the project directory on the VPS. The included `.env` pulls from the Korean patch CDN over HTTPS every five minutes and writes extracted `.ini`, `.msh`, `.dds`, `.skl`, and `.ani` files. The first sync downloads the matching files already in the manifest.

```sh
docker build -t losa-updater .
docker run -d --name losa-kls --restart unless-stopped --stop-timeout 30 \
  --env-file .env -v losa-kls-data:/data losa-updater
docker logs -f losa-kls
```

The named volume stores files in `/data/patches/KLS` and sync state in `/data/state`. To browse the files directly on the VPS, replace the named volume mount with `-v /path/to/losa-data:/data` and give UID/GID `10001:10001` write access to that directory.

Edit `interval` or `parallel` in the one-line JSON inside `.env` to change the polling interval or worker count. Recreate the container with the same volume to apply changes to `.env`. The CLI reads `LOSA_CONFIG_JSON` when supplied, and an explicit `--config` takes precedence.

From inside the container, run `losa-updater status --client KLS` to see the saved file count and checkpoint time even if the CDN or S3 is unavailable. During an active sync, the daemon saves progress about once a minute as files finish. For the live pending count, run `losa-updater check --client KLS --timeout 30s`. Both commands can run alongside the daemon.

Follow the daemon with `docker logs -f losa-kls` or `docker logs -f losa-kls-s3`. The first sync logs the file count, source size, and worker count. Every ten seconds, an active transfer cycle reports the percentage of scheduled files successfully synced. The `attempted` count includes failed transfers, and `pending` includes every file that still needs a successful sync. Log levels are colored in a terminal. Docker logs use plain text by default. Set `LOSA_LOG_COLOR=always` on the container to force color, or `LOSA_LOG_COLOR=never` to turn it off.

Run one worker per client and state volume. During a deployment, a replacement daemon logs `waiting for state lock` while the old worker shuts down, then takes over its saved checkpoint. For Docker Swarm, use one replica and the `stop-first` update order to avoid overlapping workers. [Docker deployment settings](https://docs.docker.com/reference/compose-file/deploy/#update_config)

### Store KLS files in S3 or Cloudflare R2

Use `.env.s3` in place of `.env`. Set `S3_REGION` and the bucket in the file, then export `S3_ACCESS_KEY_ID` and `S3_SECRET_ACCESS_KEY` in the shell used to start the container. Export `S3_SESSION_TOKEN` too if your credentials are temporary. With the example prefix, files are uploaded under `clients/KLS/` and the volume stores sync state.

```sh
docker run -d --name losa-kls-s3 --restart unless-stopped --stop-timeout 30 \
  --env-file .env.s3 -v losa-kls-s3-state:/data losa-updater
```

For Cloudflare R2, set the storage object in `.env.s3` to the following and use your R2 S3 API credentials. [Cloudflare R2 S3 setup](https://developers.cloudflare.com/r2/get-started/s3/)

```json
{"type":"r2","endpoint":"https://ACCOUNT_ID.r2.cloudflarestorage.com","bucket":"YOUR_BUCKET","region":"auto","prefix":"clients"}
```

## Configuration

Each client needs a unique `name`, a patch source, and a storage destination. Relative folder and state paths are resolved from the configuration file.

| Client field | Behavior |
| --- | --- |
| `region` | Optional legacy patch URL and IOP password preset. Run `regions` for the available presets. |
| `patch_url` | Base URL for patch files. Overrides the preset URL. |
| `autoupgrade_url` | Optional launcher INI URL. Its `[autoupgrade_info]` `patch_url` is read each cycle when present. |
| `manifest_url` | Optional manifest override. Defaults to `server_patch.cfg.iop` under the patch base. Supports plain CFG and packed IOP. |
| `password_env` | Optional environment variable holding a custom IOP password. It is tried before region passwords. Supply it if the manifest is encrypted and no preset matches. |
| `interval` | Pause between cycles for this client. Defaults to `5m`. The first cycle starts immediately. |
| `timeout` | Time limit for discovery and destination listing together, and separately for each file transfer. Defaults to `30m`. |
| `parallel` | Transfer workers for this client. Defaults to 5. |
| `mode` | `mirror` stores the original patch files. `extract` verifies and unpacks each single-entry IOP to its manifest path with `.iop` removed. Legacy map prefixes are stripped when the destination is unique. |
| `layout` | Set `"clean"` with `mode: "extract"` to follow the folder layout listed in `KResource.zip`. Paths are relative to the archive’s `KResource/` wrapper. Map prefixes are removed, and misplaced top-level meshes and textures go under `resource/`. If two sources map to the same key, the updater prefers the direct manifest path. |
| `include`, `exclude`, `only_ext` | Optional arrays for filtering filenames. Globs are case-insensitive and support `*` and `?`. Extensions can use a pattern such as `{dds\|msh}.iop`. |

Local storage uses `{"type":"local","folder":"./patches"}`. A client named KLS writes under `./patches/KLS/`.

R2 storage uses `type: "r2"`, an R2 S3 API `endpoint`, and a `bucket` you have already created. The region defaults to `auto`. Use `S3_ACCESS_KEY_ID` and `S3_SECRET_ACCESS_KEY` from an R2 S3 API token with read and write access to the bucket. The SDK's default credential chain is also available for setups that use a named `profile` or a workload role. With `prefix: "clients"`, LSO writes under `clients/LSO/`. AWS S3 uses `type: "s3"` and a bucket and region. Set `S3_REGION` if you omit the region in your configuration. Set `endpoint` for other S3-compatible services that use path-style addressing. [Cloudflare R2 S3 setup](https://developers.cloudflare.com/r2/get-started/s3/)

The daemon detects manifest changes and repairs files missing from the destination. It tracks local modification times and sizes or S3 ETags and sizes, retries failures on the next cycle, and retains files removed from the upstream manifest. It stages downloads in the system temporary directory, so allow disk space for concurrent downloads and any expanded IOPs. The destination contains the files listed in the upstream manifest.

Keep the state directory between runs. It records each managed destination file and its SHA-256 hash. `check` reports pending changes without transferring patch files. `verify-downloads` reads and hashes managed files, which can incur object reads and transfer on S3-compatible storage.

With `"layout": "clean"`, exclusions and glob filters still match the original manifest paths. Keep the same state directory and destination prefix to reuse existing sync records. The archive listing includes `config/config/` and `xml/xml/`, so those directories are preserved. New keys follow the reference layout, and previously uploaded aliases stay in the bucket until explicitly removed.

```sh
./losa-updater check --client LSO
./losa-updater verify-downloads --client LSO
```

## Legacy commands

```sh
./losa-updater verify server_patch.cfg.iop
./losa-updater parse-patch-cfg server_patch.cfg
./losa-updater parse-ini example-autoupgrade.ini
./losa-updater list server_patch.cfg.iop --json
./losa-updater extract server_patch.cfg.iop ./output
./losa-updater download-all korea ./downloads --only-ext .rs.iop --dry-run
./losa-updater check-updates korea
./losa-updater verify-downloads korea
```

`download-all` defaults to extraction and accepts `--no-extract`, repeated `--filter`, `--exclude`, and `--only-ext`, plus `--parallel`, `--max`, and `--dry-run`. Use `--url` for a custom patch base or `--manifest-url` for just the manifest. Supply the same URL overrides when using `check-updates`. Legacy commands use `.losa-state/<region>.json` by default. Start with a new Go state file if you previously used the JavaScript `resource_db.json`.
