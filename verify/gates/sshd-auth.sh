#!/usr/bin/env bash
# sshd-auth.sh <sshd_config>: the password-authentication settings sshd would apply.
#
# Prints `global <keyword> <value>` for the first value sshd obtains for
# PasswordAuthentication and KbdInteractiveAuthentication outside a Match block, and
# `match <keyword> <value>` for the first value of either keyword inside a Match
# block that is not `no`. A caller that must decide "keys only" needs both: a Match
# block overrides the global section for the connections that satisfy it, and this
# script cannot know which connections those are.
#
# It reads what sshd reads: keywords are case-insensitive, `Include` and `Include=`
# both pull files in at the point of the line, `ChallengeResponseAuthentication` is
# the deprecated spelling of the same option as `KbdInteractiveAuthentication`, and
# the first value obtained for a keyword wins. A file sshd would read but this
# script cannot, or Include nesting deeper than sshd allows, is an error rather
# than a partial answer.
set -uo pipefail

config=${1:?usage: sshd-auth.sh <sshd_config>}

# sshd's own limit: it refuses the seventeenth nested Include with "Too many
# recursive configuration includes".
max_include_depth=16

# sshd_lines <file> <depth> <scope>: the file's lines tagged with the section they
# are in. `Match` runs to the end of the file it appears in, so an included file
# inherits the scope of the line that included it and keeps its own Match blocks to
# itself; the including file's scope resumes afterwards.
sshd_lines() {
  local file=$1 depth=$2 scope=$3 line paths pattern included i
  local -a patterns
  if [[ "$depth" -gt "$max_include_depth" ]]; then
    printf 'sshd-auth: %s nests Include deeper than sshd allows\n' "$file" >&2
    return 1
  fi
  if [[ ! -f "$file" || ! -r "$file" ]]; then
    printf 'sshd-auth: cannot read %s\n' "$file" >&2
    return 1
  fi
  while IFS= read -r line || [[ -n "$line" ]]; do
    if [[ "$line" =~ ^[[:space:]]*[Ii][Nn][Cc][Ll][Uu][Dd][Ee]([[:space:]]*=[[:space:]]*|[[:space:]]+)(.+)$ ]]; then
      paths=${BASH_REMATCH[2]//\"/}
      read -r -a patterns <<< "$paths"
      for ((i = 0; i < ${#patterns[@]}; i++)); do
        pattern=${patterns[$i]}
        # sshd reads a path without a leading slash relative to /etc/ssh.
        [[ "$pattern" == /* ]] || pattern=/etc/ssh/$pattern
        # shellcheck disable=SC2086  # the pattern is sshd's own glob, expanded here
        for included in $pattern; do
          [[ -e "$included" ]] || continue
          sshd_lines "$included" $((depth + 1)) "$scope" || return 1
        done
      done
    elif [[ "$line" =~ ^[[:space:]]*[Mm][Aa][Tt][Cc][Hh]([[:space:]=]|$) ]]; then
      scope=match
    else
      printf '%s %s\n' "$scope" "$line"
    fi
  done < "$file"
}

sshd_lines "$config" 0 global | awk '
  {
    scope = $1
    line = substr($0, length(scope) + 2)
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
    if (value == "") next
    if (key == "challengeresponseauthentication") key = "kbdinteractiveauthentication"
    if (key != "passwordauthentication" && key != "kbdinteractiveauthentication") next
    value = tolower(value)
    if (scope == "global") {
      if (key in global) next
      global[key] = 1
      print "global", key, value
    } else if (value != "no" && !(key in override)) {
      override[key] = 1
      print "match", key, value
    }
  }
'
