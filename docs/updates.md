# Verified alpha updates

## On macOS

Use a trusted checkout of this repository. The installer needs the macOS
Command Line Tools (`/usr/bin/python3`), a recent [GitHub CLI](https://cli.github.com/)
on the standard Homebrew path, and a working `gh auth login` for github.com.
Run as your regular user. This adopts `~/.local/bin/cora`, saves any existing
regular file, and installs the newest verified `v0.1.0-alpha.N` release.

```sh
scripts/install-updater-macos.py
export PATH="$HOME/.local/bin:$PATH"
cora --version
cora-update status
```

A per-user LaunchAgent checks at login and daily at 08:30 local time.
The log is `~/Library/Logs/cora-update.log`. The updater is separate from
the CLI so it keeps working if a release cannot start. It updates only the
CLI. To refresh the updater itself, rerun the installer from a trusted checkout.

| Command | Effect |
| --- | --- |
| `cora-update update` | Check now, respecting a pause |
| `cora-update rollback` | Restore the previous binary offline and pause updates |
| `cora-update rollback --original` | Restore the build from before enrollment and pause |
| `cora-update pause` | Keep the current version |
| `cora-update resume` | Enable updates and check immediately |
| `cora-update status` | Show active and saved hashes and verify the installed file |

The original and previous backups, when available, are private files under
`~/.local/share/cora/updates/`. The updater checks their recorded hashes
before restoring them. Changes take effect at the next invocation. A running
review can finish with its current executable. If you replace the managed
binary yourself, the updater stops to protect your local changes. Use a
separate directory for development builds.

To unregister the schedule while keeping the binary and backups, run

```sh
launchctl bootout "gui/$(id -u)/com.github.herikwebb.cora-update"
mv "$HOME/Library/LaunchAgents/com.github.herikwebb.cora-update.plist" \
   "$HOME/.local/share/cora/updates/disabled.plist"
```

## Verify an archive manually

The updater checks the SHA-256 digest and the signed GitHub Actions build
attestation before reading the executable from the archive. It also requires
the embedded version and source commit to match the release. On macOS or
Linux, use the following example with your tag and platform to check an
archive before extracting it.

```sh
set -eu
repo=herikwebb/cora
tag=v0.1.0-alpha.3
asset="cora_${tag#v}_darwin_arm64.tar.gz"
sha=$(gh api "repos/$repo/git/ref/tags/$tag" --jq .object.sha)
gh release download "$tag" --repo "$repo" --pattern "$asset" --pattern provenance.json
gh attestation verify "$asset" --repo "$repo" --bundle provenance.json \
  --signer-workflow "$repo/.github/workflows/release.yml" \
  --source-ref refs/heads/main --source-digest "$sha" --deny-self-hosted-runners
```

## Publishing

The Release workflow checks for changes to `go.mod`, `go.sum`, or the Go
1.27 patch version. It runs on dependency pushes to `main` and daily at
09:17 UTC. The daily check also covers merges made with the Actions token.
For application-only fixes, run `gh workflow run release.yml --ref main`.
A manual run skips a previously released commit with the same Go version.

The build job retests the source and packages macOS and Linux binaries for
arm64 and amd64. A separate job signs the archives and checksums and
publishes a prerelease from the tested commit. Tags follow
`v0.1.0-alpha.N`. Keep the generated release title with its Go version
so the scheduled check can recognize toolchain-only changes.
