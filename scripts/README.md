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

# Mainland China: fetch through a GitHub proxy, fall back to GitHub direct
curl -fsSL .../install.sh | bash -s -- --cn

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
| `--cn` | Try GitHub proxy mirrors before GitHub direct (for mainland China) |
| `--no-cn` | Never use a mirror, even if the timezone suggests China |
| `--from-source` | Never download; require a local `./mcbox`, `./dist/mcbox` or `./build/mcbox` |
| `--release-base-url URL` | Override the release host (same as `MCBOX_RELEASE_BASE_URL`) |
| `--binary PATH` | Install an explicit local file |
| `--no-hook` | Install the binary only, leave `~/.bashrc` untouched |
| `--uninstall-hook` | Remove the hook block, keep the binary |
| `--uninstall` | Remove both |
| `--dry-run` | Print what would happen, write nothing |

### Mainland-China acceleration (`--cn`)

`github.com/releases/download` is unreliable from a Chinese cloud node. With
`--cn` the installer tries `gh-proxy.com`, `mirror.ghproxy.com` and `ghfast.top`
in order, and falls back to GitHub directly when none of them serve the file.

`MCBOX_CN=1` (or `0`) and `TZ=Asia/Shanghai` infer the mode; `--no-cn` overrides
both. The resolved route is printed at the top of the run, so it is visible which
path was taken.

**The checksum gate is not bypassed.** `checksums.txt` is still fetched and the
downloaded bytes are still hashed against it; a mirror that serves different
content is rejected exactly like a corrupted download. The mirrors are a
transport detail, not a trust decision.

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
5. **Never breaks automation** — the hook is guarded by `[[ $- == *i* ]].` `scp`,
   `rsync` and `ssh host 'cmd'` get a non-interactive shell where `$-` has no `i`,
   so they are unaffected. This is the single most important guard in the block.
6. **Fires after `sudo -i`.** sudo's default `env_reset` drops `SSH_CONNECTION`,
   so `ubuntu` → `sudo -i` used to land in a root shell where the hook never
   triggered. `SUDO_USER` survives `env_reset`, and a bounded parent-process walk
   covers `su -` on top of an SSH login (where both variables are gone). Set
   `MCBOX_NO_PS_CHECK=1` to skip the process walk.

### What the hook looks like

```bash
# >>> mcbox ssh takeover >>>
if [[ $- == *i* ]]; then
  _mcbox_is_ssh=0
  if [[ -n "${SSH_CONNECTION:-}" || -n "${SSH_TTY:-}" ]]; then
    _mcbox_is_ssh=1
  elif [[ -n "${SUDO_USER:-}" ]]; then
    _mcbox_is_ssh=1          # sudo -i: SSH_CONNECTION is gone, SUDO_USER is not
  elif [[ "${MCBOX_NO_PS_CHECK:-0}" != "1" ]]; then
    # bounded walk up the parent chain looking for sshd (covers `su -`)
    ...
  fi
  if [[ "${_mcbox_is_ssh:-0}" == "1" ]]; then
    if [[ "${MCBOX_DISABLE:-0}" != "1" && ! -e "${HOME}/.mcbox/disabled" ]]; then
      if [[ "${MCBOX_LAUNCHED:-0}" != "1" ]]; then
        export MCBOX_LAUNCHED=1
        command -v mcbox >/dev/null 2>&1 && mcbox
        unset MCBOX_LAUNCHED
      fi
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

The v0.1.1 hook was additionally exercised with `bash --rcfile … -i` against:
`SUDO_USER` only (the `sudo -i` shape), `SSH_CONNECTION`, `SSH_TTY`, none of them,
and a non-interactive shell with `SSH_CONNECTION` set. It launched exactly once in
the first three and zero times in the last two.

The download path was exercised end-to-end against a local release tree standing
in for GitHub: a correct checksum installs byte-identical content; a mismatched
checksum is rejected with nothing left on disk; a missing `checksums.txt` refuses
to install; `--version 0.1.0` normalises to `v0.1.0`; `--from-source` bypasses the
network; and the piped `curl | bash` form reaches platform detection and prints a
re-runnable `sudo bash install.sh …` command.

The `--cn` route selection was asserted for all seven combinations of
`--cn`/`--no-cn`/`MCBOX_CN`/`TZ`, and a `--cn` install against a base URL the
mirrors cannot serve still completed through the direct path with the checksum
verified.

**Not verified:** an actual root install into `/usr/local/bin` on a live Linux
host, real downloads from `github.com` or a real GitHub proxy (this environment
has no route to either), the live GitHub API/redirect version lookup, and ARM
hardware.

### A note on `running_from_stdin`

Piping a script into bash makes `BASH_SOURCE[0]` empty at the top level, but bash
sets it to the interpreter name (`bash`) **inside a function**. Detecting "am I
being piped?" with `${BASH_SOURCE[0]:-}` from inside a function therefore always
says no, and the failure is not cosmetic: the installer would print
`sudo bash --version …` as the suggested next step, which installs nothing and
drops the operator into an interactive root shell. The reliable signal is `$0`:
when bash reads a script from stdin, `$0` is the interpreter and not a readable
file. That is what `running_from_stdin()` checks.
