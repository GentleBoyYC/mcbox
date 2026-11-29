# GitHub Actions workflows

Two workflows, one job each of purpose.

## `ci.yml` — every push and pull request

| Step | Why it exists |
| --- | --- |
| `go mod tidy -diff` | A non-tidy module means someone hand-edited `go.mod`, which makes every build non-reproducible. `-diff` fails without writing, so CI never silently fixes the tree. |
| `gofmt` | `gofmt -l` exits 0 even when it lists files, so the **list itself** is the assertion. |
| `go vet` | Catches the class of bug the compiler allows. |
| `go test` | The full suite. It is hermetic: no Docker daemon, no network, no TTY. |
| cross-compile | Builds `linux/amd64` and `linux/arm64` so a platform-specific break is caught before a release. |

The test matrix runs **Go 1.23.0** (the exact floor declared in `go.mod`) and
**stable**. `fail-fast` is off: if a future toolchain breaks the build, the 1.23
leg still proves the declared floor is intact.

## `release.yml` — pushing a `v*` tag

```
git tag v0.1.0 && git push origin v0.1.0
```

1. **`test`** runs `go test -race ./...`. Nothing is published unless this passes.
2. **`build`** cross-compiles per architecture with

   ```
   go build -trimpath -ldflags="-s -w -X main.version=$VERSION"
   ```

   `-trimpath` strips absolute build paths (reproducible output, no leaked
   usernames), `-s -w` strips symbols and DWARF, and `-X main.version` stamps
   the tag into `mcbox version`. The amd64 artifact is then **executed** to prove
   the version stamp landed and that the file is a Linux ELF — a binary that
   cannot report its own version is a broken build, and it is better to discover
   that here than on a user's VPS.
3. **`release`** merges the artifacts, writes `checksums.txt`, and publishes the
   GitHub Release.

### Asset names are a contract

```
mcbox-linux-amd64
mcbox-linux-arm64
checksums.txt
```

`scripts/install.sh` downloads exactly these names and verifies the SHA-256 from
`checksums.txt` **before** install, refusing to continue if the checksum file is
missing or the digest does not match. Renaming an asset in this workflow is
therefore a breaking change to every install command.

`checksums.txt` must stay in `sha256sum` format — lowercase hex, two spaces, bare
filename — because that is what the installer parses.

## Notes

- `workflow_dispatch` allows a dry run from the Actions tab. With no tag given it
  builds a `v0.0.0-dev.<timestamp>` version and still publishes, so use it on a
  branch you do not mind tagging.
- The ARM64 artifact is cross-compiled but never executed: the runner is x86-64
  and cannot run it. Correctness there rests on the compile succeeding.
- Release permissions are `contents: write` on the `release` job only; the build
  and test jobs are read-only.
