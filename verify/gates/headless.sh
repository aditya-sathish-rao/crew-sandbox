#!/usr/bin/env bash
# The host-readiness gate: what this machine is actually set to.
#
# The machine's own settings - never sleep, start after a power loss, key-only
# SSH, automatic sign-in - belong to `github:kunchenguid/headless` and its
# `darwinModules.headless`, not to this repository. This is the readback half of
# that split: it sets none of them, needs no root and no secret, and reads only
# the paths macOS itself uses, so it reports on this machine rather than on a
# stand-in one and cannot disagree with what the next boot will do.
#
# The two crew-sandbox services are this repository's own: a login session that
# did not load them has no egress proxy and no token broker, whatever the rest of
# the machine is set to.
#
# It needs no guest, so it is not part of `check all`: run it after each
# `darwin-rebuild switch`. It does not cut the power and cannot show that the
# machine survives that; the power-cut test stays a step someone runs by hand.
set -uo pipefail

fail=0

pass() { printf 'PASS  %s\n' "$1"; }
flunk() {
  printf 'FAIL  %s\n' "$1"
  fail=1
}

# The paths macOS reads. They are constants, not settings: a gate that could be
# pointed somewhere else would report on whatever it was pointed at.
loginwindow=/Library/Preferences/com.apple.loginwindow
kcpassword=/etc/kcpassword
sshd_config=/etc/ssh/sshd_config

# nix-darwin's `launchd.labelPrefix`, which this repository's module does not
# override, so these are the labels launchd holds the two agents under. The bare
# attrset name is not the label, and `launchctl print` for it reports nothing.
label_prefix=org.nixos

# Without these there is nothing to read, and every assertion below would fail for
# the same wrong reason. The driver checks this too, so a direct run says the same
# thing rather than reporting eight broken settings.
for tool in pmset defaults fdesetup launchctl; do
  if ! command -v "$tool" >/dev/null 2>&1; then
    echo "headless: $tool is not on PATH; this gate runs on macOS and reads its applied state." >&2
    exit 1
  fi
done

echo "headless: reporting the machine's own settings, which github:kunchenguid/headless owns;"
echo "headless: this gate changes none of them."

# pmset_values <key>: every value the applied power configuration has for <key>,
# as "<source>:<value>". `pmset -g custom` holds the per-source settings and
# `pmset -g` the system-wide view, which is where `autorestart` lives; both are
# read so a key that is only reported by one is still seen.
pmset_values() {
  local key=$1
  {
    pmset -g custom 2>/dev/null
    pmset -g 2>/dev/null
  } | awk -v key="$key" '
    /^[A-Za-z].*:$/ { source = $0; sub(/:$/, "", source); next }
    $1 == key { print source ":" $2 }
  '
}

# all_values_are <pmset output> <value>: true when every occurrence of the key
# has the expected value. A key that was not reported at all is not a match.
all_values_are() {
  local values=$1 want=$2
  [[ -n "$values" ]] || return 1
  [[ -z "$(printf '%s\n' "$values" | awk -F: -v want="$want" '$2 != want')" ]]
}

# file_owner and file_mode: the packaged binary puts GNU coreutils on PATH, where
# `stat -f` means "filesystem" and prints none of this, so try GNU's flags and
# fall back to the BSD ones macOS ships.
file_mode() {
  stat -c '%a' "$1" 2>/dev/null || stat -f '%Lp' "$1" 2>/dev/null || echo unreadable
}

file_owner() {
  stat -c '%U' "$1" 2>/dev/null || stat -f '%Su' "$1" 2>/dev/null || echo unreadable
}

# sshd_lines <file>: the configuration lines sshd would read, in the order it reads
# them. sshd keeps the first value it finds for a keyword and ignores later ones,
# and macOS pulls `/etc/ssh/sshd_config.d/*` in at an `Include` line, so a drop-in
# counts where that line sits rather than at the end. A drop-in can itself
# include another file, so Includes are expanded in place all the way down.
sshd_lines() {
  local file=$1 line pattern included
  while IFS= read -r line || [[ -n "$line" ]]; do
    if [[ "$line" =~ ^[[:space:]]*Include[[:space:]]+(.+)$ ]]; then
      # shellcheck disable=SC2086  # the patterns are sshd's own globs, expanded here
      for pattern in ${BASH_REMATCH[1]//\"/}; do
        # sshd reads a relative path relative to its own configuration directory.
        [[ "$pattern" == /* ]] || pattern=/etc/ssh/$pattern
        # shellcheck disable=SC2086
        for included in $pattern; do
          [[ -f "$included" ]] && sshd_lines "$included"
        done
      done
    else
      printf '%s\n' "$line"
    fi
  done < "$file"
}

# sshd_settings holds the first value of every keyword, so each lookup is a read of
# what the daemon would apply rather than a grep of one file. sshd keeps the first
# value it obtains for a keyword, `ChallengeResponseAuthentication` is its
# deprecated name for `KbdInteractiveAuthentication` (one shared option), and a
# `Match` block is conditional on the client, so a value inside one is not what a
# login from the network meets; `Match all` only ends such a block.
sshd_settings=$(sshd_lines "$sshd_config" | awk '
  {
    line = $0
    sub(/^[[:space:]]+/, "", line)
    if (line ~ /^#/ || line == "") next
    # sshd accepts `Keyword value` and `Keyword=value`, with spaces allowed
    # around the `=` as well.
    gsub(/[[:space:]]*=[[:space:]]*/, " ", line)
    if (match(line, /[[:space:]]/)) {
      key = tolower(substr(line, 1, RSTART - 1))
      rest = substr(line, RSTART + RLENGTH)
    } else {
      key = tolower(line)
      rest = ""
    }
    sub(/^[[:space:]]+/, "", rest)
    value = rest
    sub(/[[:space:]].*$/, "", value)
    if (value ~ /^".*"$/) value = substr(value, 2, length(value) - 2)
    if (key == "match") {
      in_match = (tolower(value) != "all")
      next
    }
    if (in_match || value == "") next
    if (key == "challengeresponseauthentication") key = "kbdinteractiveauthentication"
    if (key == "passwordauthentication" || key == "kbdinteractiveauthentication") value = tolower(value)
    if (key in seen) next
    seen[key] = 1
    print key " " value
  }
')

sshd_value() {
  printf '%s\n' "$sshd_settings" | awk -v key="$1" '$1 == key { print $2; exit }'
}

idle=$(pmset_values sleep)
if [[ -z "$idle" ]]; then
  flunk "the host never sleeps on an idle timer (pmset named no sleep setting to read)"
elif all_values_are "$idle" 0; then
  pass "the host never sleeps on an idle timer"
else
  flunk "the host never sleeps on an idle timer (${idle//$'\n'/ })"
fi

disks=$(pmset_values disksleep)
if [[ -z "$disks" ]]; then
  flunk "the disks never sleep on an idle timer (pmset named no disksleep setting to read)"
elif all_values_are "$disks" 0; then
  pass "the disks never sleep on an idle timer"
else
  flunk "the disks never sleep on an idle timer (${disks//$'\n'/ })"
fi

restart=$(pmset_values autorestart)
if [[ -z "$restart" ]]; then
  flunk "the host restarts after a power failure (pmset reports no autorestart setting on this Mac)"
elif all_values_are "$restart" 1; then
  pass "the host restarts after a power failure"
else
  flunk "the host restarts after a power failure (autorestart is off)"
fi

# OpenSSH's built-in default for both keywords is "yes", so a configuration that
# names neither is a machine that still accepts a password.
password_auth=$(sshd_value passwordauthentication)
password_auth=${password_auth:-yes}
kbd_auth=$(sshd_value kbdinteractiveauthentication)
kbd_auth=${kbd_auth:-yes}
if [[ "$password_auth" == "no" && "$kbd_auth" == "no" ]]; then
  pass "SSH takes public keys only (no password or keyboard-interactive sign-in)"
else
  flunk "SSH takes public keys only (PasswordAuthentication is '${password_auth}', KbdInteractiveAuthentication is '${kbd_auth}')"
fi

# Automatic sign-in, and the two things that decide whether it can actually start
# a session: the file macOS reads for the password, and FileVault, which locks the
# disk before any login so a stored password buys nothing. A read that failed for
# a reason other than the setting being absent is not evidence of anything, so it
# fails with that reason instead of passing over an assertion it cannot make.
auto_login=$(defaults read "$loginwindow" autoLoginUser 2>/dev/null)
auto_login_status=$?
if [[ "$auto_login_status" -ne 0 ]] && ! defaults read "$loginwindow" >/dev/null 2>&1; then
  flunk "could not read the login window's autoLoginUser (defaults could not read ${loginwindow})"
elif [[ -n "$auto_login" ]]; then
  filevault=$(fdesetup isactive 2>/dev/null)
  filevault_status=$?
  case "$filevault" in
    true)
      flunk "the login window signs in '$auto_login' at boot (FileVault is on, so the disk is locked and no session starts until someone unlocks it)"
      ;;
    false)
      pass "the login window signs in '$auto_login' at boot"
      ;;
    *)
      flunk "could not determine whether FileVault is active (fdesetup exited ${filevault_status})"
      ;;
  esac
  # Obfuscated is not encrypted, so a readable copy of this file is a readable
  # password; root-owned mode 0600 is the only mode that is not a credential leak.
  if [[ -f "$kcpassword" ]]; then
    mode=$(file_mode "$kcpassword")
    owner=$(file_owner "$kcpassword")
    if [[ "$mode" == 600 && "$owner" == root ]]; then
      pass "the stored login password is root-owned and mode 0600"
    else
      flunk "the stored login password must be root-owned mode 0600 (it is ${owner}:${mode})"
    fi
  else
    flunk "automatic sign-in is set but no login password is stored, so the session cannot start"
  fi
elif [[ -e "$kcpassword" ]]; then
  flunk "automatic sign-in is off but a stored login password is still on disk"
else
  pass "automatic sign-in is off, so the services start when a person logs in"
fi

uid=$(id -u)
if [[ "$uid" -eq 0 ]]; then
  echo "headless: run this gate as the operator, not as root: the agents live in a user's gui domain." >&2
  exit 1
fi

# The two user agents, in the domain a login session creates. `launchctl print`
# exits non-zero when the label is not loaded, which is the assertion: the module
# can be written and applied and still have nothing running.
for entry in \
  "crew-sandbox-proxy:the egress proxy is loaded in the login session" \
  "crew-sandbox-broker:the token broker is loaded in the login session"; do
  name=${entry%%:*}
  assertion=${entry#*:}
  label=${label_prefix}.${name}
  if launchctl print "gui/${uid}/${label}" >/dev/null 2>&1; then
    pass "$assertion"
  else
    flunk "$assertion (launchctl print gui/${uid}/${label} failed)"
  fi
done

exit "$fail"
