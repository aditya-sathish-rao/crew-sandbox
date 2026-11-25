#!/usr/bin/env bash
# The headless host: the readback half of Phase 0. It asserts what the machine
# applied, not what the configuration meant to apply it, so a hand edit or a
# consumer's override is caught here rather than at the next unattended reboot.
#
# It runs on the host, needs no guest and no secret, and does not cut anything
# over. The power cut itself stays a manual step: `docs/darwin-module.md` has it.
#
# `pmset` and `defaults` are the applied state. A `nix-darwin` rebuild prints what
# it is about to do; this reads what the machine is currently doing.
set -uo pipefail

fail=0

pass() { printf 'PASS  %s\n' "$1"; }
flunk() {
  printf 'FAIL  %s\n' "$1"
  fail=1
}

# The tools are the applied state; without them every assertion below would fail
# for the same wrong reason. The driver checks this too, so a direct run says the
# same thing rather than reporting six broken settings.
for tool in pmset defaults launchctl; do
  if ! command -v "$tool" >/dev/null 2>&1; then
    echo "headless: $tool is not on PATH; this gate runs on macOS and reads its applied state." >&2
    exit 1
  fi
done

# The account `services.crew-sandbox.headless.autoLogin` starts in the login
# window. Empty means the option is off, which is its default.
login_user=${CREW_LOGIN_USER:-}
# Overridable so the gate's own branches can be exercised without root; the real
# path is the one macOS reads.
kcpassword=${CREW_KCPASSWORD:-/etc/kcpassword}
loginwindow=/Library/Preferences/com.apple.loginwindow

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
  flunk "the host restarts after a power failure (no autorestart setting is applied)"
elif all_values_are "$restart" 1; then
  pass "the host restarts after a power failure"
else
  flunk "the host restarts after a power failure (autorestart is off)"
fi

auto_login=$(defaults read "$loginwindow" autoLoginUser 2>/dev/null || true)
if [[ -n "$login_user" ]]; then
  if [[ "$auto_login" == "$login_user" ]]; then
    pass "the login window starts $login_user at boot"
  else
    flunk "the login window starts $login_user at boot (autoLoginUser is '${auto_login:-unset}')"
  fi
  # macOS will not start the session without this file, and the module never
  # writes it: doing so would put a password, however obfuscated, in the store.
  # Root-owned 0600 is also the only safe mode for it - the obfuscation is
  # trivially reversible, so a readable copy is a readable password.
  if [[ -f "$kcpassword" ]]; then
    mode=$(file_mode "$kcpassword")
    owner=$(file_owner "$kcpassword")
    if [[ "$mode" == 600 && "$owner" == root ]]; then
      pass "the login password file $kcpassword is root-owned and mode 0600"
    else
      flunk "the login password file $kcpassword must be root-owned mode 0600 (it is ${owner}:${mode})"
    fi
  else
    flunk "the login password file $kcpassword is missing, so the login session cannot start"
  fi
elif [[ -z "$auto_login" ]]; then
  pass "auto-login is off, so the services start when a person logs in"
else
  flunk "the login window auto-logs in '$auto_login' but headless.autoLogin is off (pass --login-user '$auto_login' if it should be on)"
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
  label=${entry%%:*}
  assertion=${entry#*:}
  if launchctl print "gui/${uid}/${label}" >/dev/null 2>&1; then
    pass "$assertion"
  else
    flunk "$assertion (launchctl print gui/${uid}/${label} failed)"
  fi
done

exit "$fail"
