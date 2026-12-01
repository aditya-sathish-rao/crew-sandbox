#!/usr/bin/env bash
# The host-readiness gate: what this machine is actually set to.
#
# The machine's own settings - never sleep, start after a power loss, key-only
# SSH, automatic sign-in - belong to `github:kunchenguid/headless` and its
# `darwinModules.headless`, not to this repository. This is the readback half of
# that split: it sets none of them, needs no root and no secret, and reads the
# configuration and services macOS itself uses, so it reports on this machine
# rather than on a stand-in one and cannot disagree with what the next boot will do.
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
na() { printf 'N/A   %s\n' "$1"; }
flunk() {
  printf 'FAIL  %s\n' "$1"
  fail=1
}

# The paths macOS reads. They are constants, not settings: a gate that could be
# pointed somewhere else would report on whatever it was pointed at.
loginwindow=/Library/Preferences/com.apple.loginwindow
kcpassword=/etc/kcpassword
sshd_config=/etc/ssh/sshd_config
sshd_auth=$(dirname -- "${BASH_SOURCE[0]}")/sshd-auth.sh

# nix-darwin's default `launchd.labelPrefix`, which this repository's module does
# not override and `checks.darwin` asserts. A consumer that sets a different
# `launchd.labelPrefix` must change this constant too. The bare attrset name is not
# the label, and `launchctl print` for it reports nothing.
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
# `pmset -g` the system-wide view, which is where `autorestart` lives when the
# hardware exposes it; both are read so a key that is only reported by one is
# still seen.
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

# pmset_capabilities: the power settings this Mac's hardware exposes. A key that
# is absent cannot be set on this machine at all, so the gate reports it as not
# applicable rather than failing a value the hardware does not have.
pmset_capabilities=$(pmset -g cap 2>/dev/null)

pmset_exposed() {
  printf '%s\n' "$pmset_capabilities" | awk -v key="$1" '
    !/^[[:space:]]/ { next }
    $1 == key { found = 1 }
    END { exit !found }
  '
}

# pmset_assert <key> <value> <assertion>: report the applied value of <key>, or
# that the hardware does not expose it. When the hardware exposes the key and the
# value is wrong, the assertion fails.
pmset_assert() {
  local key=$1 want=$2 assertion=$3 values
  if [[ -z "$pmset_capabilities" ]]; then
    flunk "$assertion (could not read the power settings this Mac exposes from pmset -g cap)"
  elif ! pmset_exposed "$key"; then
    na "$assertion (this Mac does not expose $key, so the hardware cannot be set to it)"
  else
    values=$(pmset_values "$key")
    if [[ -z "$values" ]]; then
      flunk "$assertion (pmset named no $key setting to read)"
    elif all_values_are "$values" "$want"; then
      pass "$assertion"
    else
      flunk "$assertion ($key is ${values//$'\n'/ })"
    fi
  fi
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

# The sshd configuration is read twice. sshd-auth.sh is the parser: it reads what
# sshd reads and is the only source that can report a Match block turning a
# password back on, which `sshd -T` resolves only for a connection it is told
# about. `sshd -T` is preferred for the effective values because it is the daemon
# itself; it needs a host key, so an ephemeral one is made in a temp directory.
# When `sshd` or `ssh-keygen` is missing, the parser supplies the values too, and
# the verdict says which source it used. When `sshd -T` runs and fails, the gate
# fails with that reason instead of falling back, so a rejected configuration is
# never reported as keys-only.
sshd_settings=""
if sshd_settings=$(bash "$sshd_auth" "$sshd_config"); then
  sshd_read=1
else
  sshd_read=0
  flunk "SSH serves public keys only (could not read the sshd configuration sshd would apply, ${sshd_config} or an Include it names)"
fi

sshd_t=""
sshd_t_failed=0
if [[ "$sshd_read" -eq 1 ]] && command -v ssh-keygen >/dev/null 2>&1 && [[ -x /usr/sbin/sshd ]]; then
  sshd_key=$(mktemp -d 2>/dev/null) || sshd_key=""
  if [[ -n "$sshd_key" ]] && ssh-keygen -q -t ed25519 -N '' -f "$sshd_key/hostkey" >/dev/null 2>&1; then
    sshd_t=$(/usr/sbin/sshd -T -f "$sshd_config" -h "$sshd_key/hostkey" 2>/dev/null)
    if [[ $? -ne 0 || -z "$sshd_t" ]]; then
      sshd_t=""
      sshd_t_failed=1
    fi
  fi
  [[ -n "$sshd_key" ]] && rm -rf "$sshd_key"
fi

sshd_value() {
  printf '%s\n' "$sshd_settings" | awk -v key="$1" '$1 == "global" && $2 == key { print $3; exit }'
}

sshd_t_value() {
  printf '%s\n' "$sshd_t" | awk -v key="$1" 'tolower($1) == key { print tolower($2); exit }'
}

pmset_assert sleep 0 "the host never sleeps on an idle timer"
pmset_assert disksleep 0 "the disks never sleep on an idle timer"
pmset_assert autorestart 1 "the host restarts after a power failure"

# OpenSSH's built-in default for both keywords is "yes", so a configuration that
# names neither is a machine that still accepts a password. A Match block overrides
# the global section for the connections that satisfy it, and which clients those
# are is not something this gate can know, so any Match block that can turn either
# keyword on means the keys-only verdict does not print. The same line carries
# whether sshd is serving: a keys-only configuration on a machine with Remote Login
# off is not a reachable SSH host.
if [[ "$sshd_read" -eq 1 ]]; then
  if [[ "$sshd_t_failed" -eq 1 ]]; then
    flunk "SSH serves public keys only (could not read the sshd configuration through sshd -T, ${sshd_config})"
  else
    if [[ -n "$sshd_t" ]]; then
      password_auth=$(sshd_t_value passwordauthentication)
      kbd_auth=$(sshd_t_value kbdinteractiveauthentication)
      sshd_source="sshd -T"
    fi
    if [[ -z "${password_auth:-}" || -z "${kbd_auth:-}" ]]; then
      password_auth=$(sshd_value passwordauthentication)
      kbd_auth=$(sshd_value kbdinteractiveauthentication)
      sshd_source="sshd_config"
    fi
    password_auth=${password_auth:-yes}
    kbd_auth=${kbd_auth:-yes}
    match_auth=$(printf '%s\n' "$sshd_settings" | awk '$1 == "match" { print $2 "=" $3 }')

    reason=""
    if ! launchctl print system/com.openssh.sshd >/dev/null 2>&1; then
      reason="Remote Login is off or launchctl could not read system/com.openssh.sshd"
    fi
    if [[ "$password_auth" != "no" || "$kbd_auth" != "no" ]]; then
      reason="${reason:+${reason}; }PasswordAuthentication is '${password_auth}', KbdInteractiveAuthentication is '${kbd_auth}'"
    fi
    if [[ -n "$match_auth" ]]; then
      reason="${reason:+${reason}; }a Match block sets ${match_auth//$'\n'/, }"
    fi
    if [[ -z "$reason" ]]; then
      pass "SSH serves public keys only (Remote Login is on; no password or keyboard-interactive sign-in, effective values from ${sshd_source})"
    else
      flunk "SSH serves public keys only ($reason; effective values from ${sshd_source})"
    fi
  fi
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
