# deploy

What is here:

- `install.sh`: the script behind `curl -fsSL https://raw.githubusercontent.com/hatch-work/hatchyard/v0.1.0/deploy/install.sh | sh` (any release tag in place of `v0.1.0`). It checks the machine (Linux, x86_64 or arm64, curl, sha256sum, root or sudo, 2 GB free on `/var/lib`), downloads the release's checksum list and the `hatchyard` binary for the platform, checks the binary against the list, checks the list's signature too when `cosign` is installed, and installs the program as `/usr/local/lib/hatchyard/hatchyard`, with `/usr/local/bin/hatchyard` a link to it. If you pass arguments (`sh -s -- --domain example.com --email you@example.com`) it then runs `hatchyard up` with them; otherwise it prints the command to run next. Settings: `HATCHYARD_VERSION` (install that release, not the latest), `HATCHYARD_DOWNLOAD_URL` (take the files from a mirror, or from a box with no internet; must be https), `HATCHYARD_BIN_DIR` (put the command somewhere other than `/usr/local/bin`), `HATCHYARD_LIB_DIR` (keep the program somewhere other than `/usr/local/lib/hatchyard`).
- `install_test.go`: tests for `install.sh`. They run on Linux only and need `curl` and `sha256sum`.
- `release/checksums.sh`: writes the `SHA256SUMS` file for a release.
- `gateway/`: the gateway image.
- `docker/compose.yaml`: the Docker edition (docs/specs/2026-12-12-docker-edition.md): standalone, the runner and Caddy on one machine. Not wired to code yet; `go test ./deploy/docker` checks its shape (only the runner holds the Docker socket and it has no network, only Caddy publishes, local mode is loopback only, images pinned by digest).

The release workflow is `.github/workflows/release.yml`.
