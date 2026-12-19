# Releases

The release workflow builds static Linux x86_64/amd64 binaries for every
command under `cmd/`, packages them, and publishes the archive and checksums
as a GitHub release. It also builds three `linux/amd64` container images and
pushes them to GitHub Container Registry and to the configured custom Docker
registry.

## Create a release

1. Start from an up-to-date `main` with a clean working tree.
2. Run the checks locally:

   ```sh
   make test
   make lint
   ```

3. Create and push an annotated tag:

   ```sh
   git tag -a v0.1.0 -m "Release v0.1.0"
   git push origin v0.1.0
   ```

   Alternatively, run **Actions → Release → Run workflow** with the desired
   tag. If the tag does not exist, the workflow builds the selected ref and
   creates the tag at that commit when it publishes the release.

4. The `Release` workflow builds the archive, uploads it to the tag's GitHub
   release, and generates release notes. Edit the release notes if additional
   operational guidance is needed.

The tag must start with `v` (`v*`). The provider release asset omits the `v`
prefix, for example `terraform-provider-kouja_0.1.0_linux_amd64`.

## Release archive

```text
kouja-v0.1.0-linux-amd64.tar.gz
kouja-v0.1.0-linux-amd64.tar.gz.sha256
kouja-v0.1.0-linux-amd64/
  kouja-agent
  kouja-backup
  kouja-csi-controller
  kouja-csi-node
  kouja-restore
  terraform-provider-kouja_0.1.0_linux_amd64
  terraform-provider-kouja_0.1.0_linux_amd64.sha256
  SHA256SUMS
  config.example.yaml
  kouja-init.sh
  deploy/install/install.sh
  deploy/debian-install.sh
  deploy/systemd/
  docs/
  README.md
  LICENSE
```

All Go binaries are built with `CGO_ENABLED=0`, `GOOS=linux`,
`GOARCH=amd64`, `-trimpath`, and stripped with `-s -w`. The workflow verifies
that each binary is statically linked and checks all SHA-256 checksums before
publishing.

## Container images

After the archive is published, the `Release` workflow calls the reusable
`Docker images` workflow to build the repository `Dockerfile` targets and push
them to GitHub Container Registry and to the custom Docker registry configured
with the repository secrets `DOCKER_REGISTRY_BASE_URL`,
`DOCKER_REGISTRY_USERNAME`, and `DOCKER_REGISTRY_PASSWORD`. The custom image
names use `<DOCKER_REGISTRY_BASE_URL>/<image>` (for example, if the base URL is
`registry.example.com/team`, the images are
`registry.example.com/team/kouja-agent`, `registry.example.com/team/csi-controller`,
and `registry.example.com/team/csi-driver`). Any `http://` or `https://` scheme
and trailing slash on the base URL are ignored for image naming; the registry
host is used for login. The images on GitHub Container Registry are:

| Image | Contents |
| --- | --- |
| `ghcr.io/<owner>/kouja-agent` | `kouja-agent`, `kouja-backup`, `kouja-restore` |
| `ghcr.io/<owner>/csi-controller` | `kouja-csi-controller` only; unprivileged, control plane |
| `ghcr.io/<owner>/csi-driver` | `kouja-csi-controller`, `kouja-csi-node` |

The `kouja-agent` image defaults to `kouja-agent` and can run any of the
host-side commands:

```sh
docker run --rm ghcr.io/<owner>/kouja-agent:v0.2.0 kouja-backup -config /etc/kouja/config.yaml
```

The `csi-controller` image contains only `kouja-csi-controller` on an Alpine
base with `ca-certificates`, and runs as UID/GID 65532. It has no LVM, iSCSI,
or NVMe tooling and needs no host mounts, so it is the right image for the
controller Deployment. The Pod must set `fsGroup: 65532` so the container can
create `/csi/csi.sock` in the shared `emptyDir`; the sample manifest does this.

The `csi-driver` image defaults to `kouja-csi-controller`. Pass `node` as the
first argument to run the node plugin, or pass controller flags directly:

```sh
docker run --rm ghcr.io/<owner>/csi-driver:v0.2.0 node --help
```

For Kubernetes, use `csi-controller` for the controller Deployment and
`csi-driver` (with `node` as the first node container argument) or a dedicated
node image for the DaemonSet.

For a `v0.2.0` release all images are published under each registry base as:

```text
<registry-base>/<image>:v0.2.0   # exact release tag
<registry-base>/<image>:0.2.0    # normalized semver
<registry-base>/<image>:0.2      # major.minor
<registry-base>/<image>:latest   # newest stable release
```

Prerelease tags such as `v0.3.0-rc.1` only receive the exact and normalized
version tags, not `major.minor` or `latest`. Images are built for
`linux/amd64`, matching the release archive.

Every pushed image digest on both registries is signed with cosign using
GitHub Actions keyless OIDC signing (`id-token: write`). No signing key secret
is required; the signature is stored alongside the image in each registry.

GHCR packages are private by default. Make each package public from its
settings if anonymous pulls are required; otherwise authenticate with a token
that has `read:packages`.

To rebuild the images for an existing tag without rerunning the release checks,
run **Actions → Docker images → Run workflow** and enter the tag. To build
locally, use the target names:

```sh
docker build --target kouja-agent -t kouja-agent .
docker build --target csi-controller -t csi-controller .
docker build --target csi-driver -t csi-driver .
```

The Terraform provider remains a release archive asset and is not included in
any image.

## Manual release build

Build the same archive locally without publishing:

```sh
make release VERSION=v0.1.0
```

The output is under `dist/`. If a release already exists but lacks assets, run
**Actions → Release → Run workflow** with the existing tag, or upload the
generated files manually with `gh release upload`.

Install from an unpacked archive by running the installer from the archive
root so its relative `deploy/systemd` paths resolve:

```sh
cd kouja-v0.1.0-linux-amd64
sudo ./deploy/install/install.sh ./kouja-agent
```
