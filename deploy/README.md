# deploy

`install.sh` will live here: the script behind `curl -fsSL https://hatchyard.dev/install.sh | sh`. It checks the machine (Linux, curl, enough disk), downloads the `hatchyard` binary for the platform from the release, verifies its checksum, and runs `hatchyard up`, which installs k3s unless given a kubeconfig, then the gateway, then the bundles the user picks. Anything else needed to ship a release (packaging, checksums, the release workflow) belongs here too. Nothing is here yet.
