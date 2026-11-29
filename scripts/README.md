# scripts/

| File | Purpose |
| --- | --- |
| `install.sh` | Downloads the release binary, verifies its checksum, installs it, and optionally adds the SSH-login takeover hook |

## `install.sh`

### The one-liner

```bash
curl -fsSL https://raw.githubusercontent.com/GentleBoyYC/mcbox/main/scripts/install.sh | bash
```

This resolves the latest release, downloads the asset for the host architecture,
and verifies it against the release's `checksums.txt` before installing.

### Pinned and offline forms

```bash
# Pin a version (leading "v" is optional)
curl -fsSL .../install.sh | bash -s -- --version v0.1.0

# From a checkout, using a local build — never downloads
sudo ./scripts/install.sh --from-source

# From a GitHub mirror or fork
sudo ./scripts/install.sh --release-base-url https://mirror.example.com/mcbox/releases/download

# Nothing is written; the URLs and the target are printed
sudo ./scripts/install.sh --dry-run
```

| Flag | Effect |
| --- | --- |
| `--version VER` | Install that release tag instead of the latest |
| `--from-source` | Never download; require a local `./mcbox`, `./dist/mcbox` or `./build/mcbox` |
| `--release-base-url URL` | Override the release host (same as `MCBOX_RELEASE_BASE_URL`) |
| `--binary PATH` | Install an explicit local file |
| `--no-hook` | Install the binary only, leave `~/.bashrc` untouched |
| `--uninstall-hook` | Remove the hook block, keep the binary |
| `--uninstall` | Remove both |
| `--dry-run` | Print what would happen, write nothing |

### Download verification

The installer fetches `checksums.txt` **first** and refuses to continue if it is
missing — there is no fallback to an unverified binary. It then hashes the
download with `sha256sum`, `shasum -a 256` or `openssl dgst -sha256` (whichever
exists; if none do, it dies rather than skipping verification), compares the
digest, and only then `chmod`s and renames the file into place. A mismatch
deletes the download and aborts. The write is atomic (temp file + rename), so a
dropped connection can never leave a truncated `mcbox` on `PATH`.

> **Why this matters:** the headline command pipes a script from the internet
> straight into `bash`. That is only defensible because the thing it installs is
> checksum-verified against a signed-for GitHub release, and because the script
> itself is short enough to read first.

### The SSH hook

It satisfies the guardrails in `CLAUDE.md` §4:

1. **Idempotent** — the hook lives between `# >>> mcbox ssh takeover >>>` and
   `# <<< mcbox ssh takeover <<<` markers, so re-running *replaces* the block
   rather than appending a second one.
2. **Non-destructive** — `~/.bashrc` is backed up to `~/.bashrc.mcbox.bak` before
   the first modification, and an existing backup is never overwritten (it is the
   operator's ticket back to a working shell). The new file is built in a temp
   file next to the real one and moved into place, so an interrupted run can
   never leave a truncated `~/.bashrc`.
3. **Bypassable** — `MCBOX_DISABLE=1`, or a `~/.mcbox/disabled` file, suppresses
   the launch. An operator who breaks the TUI can always still reach a shell.
4. **Cannot loop** — two independent guards: `MCBOX_LAUNCHED=1` is exported
   *before* mcbox starts (so any child shell inherits it and skips the block),
   and mcbox runs in the foreground of the login shell, so `~/.bashrc` is not
   re-sourced when it exits. Pressing `Q` returns to a normal prompt.
5. **Never breaks automation** — the hook is guarded by
   `[[ $- == *i* ]] && [[ -n "$SSH_CONNECTION" ]]`. `scp`, `rsync` and
   `ssh host 'cmd'` get a non-interactive shell where `$-` has no `i`, so they
   are unaffected. This is the single most important guard in the block.

### What the hook looks like

```bash
# >>> mcbox ssh takeover >>>
if [[ $- == *i* ]] && [[ -n "${SSH_CONNECTION:-}" ]]; then
  if [[ "${MCBOX_DISABLE:-0}" != "1" && ! -e "${HOME}/.mcbox/disabled" ]]; then
    if [[ "${MCBOX_LAUNCHED:-0}" != "1" ]]; then
      export MCBOX_LAUNCHED=1
      command -v mcbox >/dev/null 2>&1 && mcbox
      unset MCBOX_LAUNCHED
    fi
  fi
fi
# <<< mcbox ssh takeover <<<
```

### Verification status

`bash -n` passes under GNU bash 5.3.

The hook functions were exercised against a throwaway `HOME` by a harness that
sourced the real installer functions and asserted: install adds exactly one block;
three re-installs are byte-identical; the pre-install file is backed up and the
backup is never clobbered; every guard is present in the emitted code; a
non-interactive shell, `MCBOX_DISABLE=1`, and `~/.mcbox/disabled` each launch zero
times; uninstall removes the block while preserving the operator's own config;
uninstall is itself idempotent.

The download path was exercised end-to-end against a local release tree standing
in for GitHub: a correct checksum installs byte-identical content; a mismatched
checksum is rejected with nothing left on disk; a missing `checksums.txt` refuses
to install; `--version 0.1.0` normalises to `v0.1.0`; `--from-source` bypasses the
network; and the piped `curl | bash` form reaches platform detection and prints a
re-runnable `sudo bash install.sh …` command.

**Not verified:** an actual root install into `/usr/local/bin` on a live Linux
host, real downloads from `github.com` (this environment is offline), the live
GitHub API/redirect version lookup, and ARM hardware.

### A note on `running_from_stdin`

Piping a script into bash makes `BASH_SOURCE[0]` empty at the top level, but bash
sets it to the interpreter name (`bash`) **inside a function**. Detecting "am I
being piped?" with `${BASH_SOURCE[0]:-}` from inside a function therefore always
says no, and the failure is not cosmetic: the installer would print
`sudo bash --version …` as the suggested next step, which installs nothing and
drops the operator into an interactive root shell. The reliable signal is `$0`:
when bash reads a script from stdin, `$0` is the interpreter and not a readable
file. That is what `running_from_stdin()` checks.
