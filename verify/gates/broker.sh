#!/usr/bin/env bash
# The broker mints a token for one repository, GitHub refuses it elsewhere, and a
# revoke makes it unusable. Runs on the host, not in the guest.
#
# The write probes go to an agent branch, never to the default branch. That is
# deliberate: a `contents: write` token that could write the default branch could
# also merge its own pull request, so the human-merge backstop would not exist. The
# gate therefore asserts two opposite things, and both must hold:
#   1. the token CAN write its own repository on an agent branch, and
#   2. the default branch REFUSES the same token, because a ruleset requires review.
set -uo pipefail

fail=0

pass() { printf 'PASS  %s\n' "$1"; }
flunk() {
  printf 'FAIL  %s\n' "$1"
  fail=1
}

ruleset=${CREW_BROKER_RULESET:-}
# The broker listens on a Unix socket, not a TCP port: the caller is whoever the kernel
# admits to that socket's directory. `base` is a placeholder host, because a Unix socket
# has none.
sock=${CREW_BROKER_SOCKET:?CREW_BROKER_SOCKET is required}
base="http://broker"
task="gate-$$"
token=""
full=""
api_branch=""
push_branch=""

# shellcheck disable=SC2329  # invoked by the EXIT trap below
cleanup() {
  # The branches go first: deleting them needs the token, and the revoke below kills it.
  if [[ -n "$token" && -n "$full" ]]; then
    for branch in "$api_branch" "$push_branch"; do
      [[ -n "$branch" ]] || continue
      curl -sS -m 20 -o /dev/null -X DELETE -H "Authorization: token $token" \
        "https://api.github.com/repos/${full}/git/refs/heads/${branch}" 2>/dev/null || true
    done
  fi
  if [[ -n "$token" ]]; then
    curl -sS -m 10 -o /dev/null --unix-socket "$sock" -X DELETE "$base/token/$task" 2>/dev/null || true
  fi
}
trap cleanup EXIT

# gh_api <method> <path> <outfile> [extra curl args...] -> prints the status code
gh_api() {
  local method=$1 path=$2 out=$3
  shift 3
  curl -sS -m 30 -o "$out" -w '%{http_code}' -X "$method" \
    -H "Authorization: token $token" \
    -H 'accept: application/vnd.github+json' \
    -H 'x-github-api-version: 2022-11-28' "$@" \
    "https://api.github.com${path}" 2>/dev/null || echo 000
}

if curl -fsS -m 5 --unix-socket "$sock" "$base/health" >/dev/null 2>&1; then
  pass "the broker answers on its health route"
else
  flunk "the broker answers on its health route"
  exit 1
fi

repos=$(curl -fsS -m 5 --unix-socket "$sock" "$base/health" | jq -r '.repos[]?' | head -1)
if [[ -n "$repos" ]]; then
  pass "the broker names an allowlisted repository ($repos)"
else
  flunk "the broker names an allowlisted repository"
  exit 1
fi

code=$(curl -sS -m 10 -o /dev/null -w '%{http_code}' --unix-socket "$sock" -X POST \
  -H 'content-type: application/json' \
  -d "{\"task\":\"$task\",\"repo\":\"not-in-allowlist\"}" "$base/token" 2>/dev/null || echo 000)
if [[ "$code" == 403 ]]; then
  pass "a repository outside the allowlist is refused before minting"
else
  flunk "a repository outside the allowlist is refused before minting (got ${code})"
fi

# The entry is written OWNER/NAME, which is the spelling repository mode sends, and the
# comparison is exact. Assert both: the gate has to exercise the convention its docs
# teach, and a bare repository name has to miss rather than match by its name component.
if [[ "$repos" =~ ^[^/]+/[^/]+$ ]]; then
  pass "the allowlisted repository is spelled OWNER/NAME ($repos)"
else
  flunk "the allowlisted repository is spelled OWNER/NAME (got '$repos')"
  exit 1
fi

bare=${repos#*/}
code=$(curl -sS -m 10 -o /dev/null -w '%{http_code}' --unix-socket "$sock" -X POST \
  -H 'content-type: application/json' \
  -d "{\"task\":\"$task\",\"repo\":\"$bare\"}" "$base/token" 2>/dev/null || echo 000)
if [[ "$code" == 403 ]]; then
  pass "a bare repository name is refused; the allowlist is compared exactly"
else
  flunk "a bare repository name is refused (got ${code})"
fi

mint=$(curl -sS -m 20 --unix-socket "$sock" -X POST -H 'content-type: application/json' \
  -d "{\"task\":\"$task\",\"repo\":\"$repos\"}" "$base/token" 2>/dev/null)
token=$(printf '%s' "$mint" | jq -r '.token // empty')
if [[ -n "$token" ]]; then
  pass "the broker mints a token for $repos"
else
  flunk "the broker mints a token for $repos"
  exit 1
fi

# A task is one run at a time. A mint that does not present the token the task holds is
# refused, so a second run cannot take a live run's credential; the run that holds it can
# replace it, and the superseded token then stops working.
code=$(curl -sS -m 20 -o /dev/null -w '%{http_code}' --unix-socket "$sock" -X POST \
  -H 'content-type: application/json' \
  -d "{\"task\":\"$task\",\"repo\":\"$repos\"}" "$base/token" 2>/dev/null || echo 000)
if [[ "$code" == 409 ]]; then
  pass "a second run cannot mint a token for a task that holds one (409)"
else
  flunk "a second run cannot mint a token for a task that holds one (got ${code})"
fi

replacement=$(curl -sS -m 20 --unix-socket "$sock" -X POST -H 'content-type: application/json' \
  -d "{\"task\":\"$task\",\"repo\":\"$repos\",\"supersedes\":\"$token\"}" "$base/token" 2>/dev/null)
new_token=$(printf '%s' "$replacement" | jq -r '.token // empty')
if [[ -n "$new_token" && "$new_token" != "$token" ]]; then
  pass "the run that holds the token can replace it"
else
  flunk "the run that holds the token can replace it (got '${new_token}')"
  exit 1
fi

code=$(curl -sS -m 20 -o /dev/null -w '%{http_code}' -H "Authorization: token $token" \
  https://api.github.com/installation/repositories 2>/dev/null || echo 000)
if [[ "$code" == 401 ]]; then
  pass "the superseded token is refused (401)"
else
  flunk "the superseded token is refused (got ${code})"
fi
# The rest of the gate works with the token the task holds now.
token="$new_token"

full=$(curl -sS -m 20 -H "Authorization: token $token" \
  https://api.github.com/installation/repositories 2>/dev/null | jq -r '.repositories[0].full_name // empty')
if [[ -n "$full" ]]; then
  pass "the token sees its own repository ($full)"
else
  flunk "the token sees its own repository"
  exit 1
fi

body=$(mktemp)

code=$(gh_api GET "/repos/${full}" "$body")
if [[ "$code" == 200 ]]; then
  pass "the token reads its own repository"
else
  flunk "the token reads its own repository (got ${code})"
fi
default_branch=$(jq -r '.default_branch // empty' "$body")
if [[ -n "$default_branch" ]]; then
  pass "the gate knows the default branch (${default_branch})"
else
  flunk "the gate knows the default branch"
fi

# The ruleset is the human-merge backstop: without it a `contents: write` token can
# push the default branch and merge its own pull request. Assert the rule is in
# place before testing the push, so a missing ruleset reads as its own failure
# instead of looking like a token that happened to be refused.
code=$(gh_api GET "/repos/${full}/rules/branches/${default_branch}" "$body")
have_rules=$(jq -r 'if type == "array" then ([.[] | .type] | join(",")) else "" end' "$body")
if [[ "$code" == 200 ]] && printf '%s' "$have_rules" | grep -q 'pull_request'; then
  pass "the default branch requires a pull request (${have_rules})"
else
  flunk "the default branch requires a pull request (got '${have_rules}')"
  printf '      apply the bundled ruleset from %s to %s\n' "${ruleset:-verify/gates/broker-ruleset.json}" "$full" >&2
fi

code=$(gh_api GET "/repos/${full}/git/ref/heads/${default_branch}" "$body")
main_sha=$(jq -r '.object.sha // empty' "$body")

# A real file is the honest write probe: GitHub validates a request body before it
# authorizes, so an invalid body says nothing about permission.
probe_path="crew-gate-probe-$$-$(date +%s).txt"
probe_content=$(printf 'crew gate %s' "$task" | base64 | tr -d '\n')

# with_branch <branch> -> the contents payload, so both probes share one shape.
with_branch() {
  printf '{"message":"crew gate probe","content":"%s","branch":"%s"}' "$probe_content" "$1"
}

# 1. The token may write an agent branch. This is the work it is minted for.
api_branch="agent/gate-${task}"
created=0
if [[ -n "$main_sha" ]]; then
  code=$(gh_api POST "/repos/${full}/git/refs" "$body" \
    -H 'content-type: application/json' \
    -d "{\"ref\":\"refs/heads/${api_branch}\",\"sha\":\"${main_sha}\"}")
  if [[ "$code" == 201 ]]; then
    created=1
    pass "the token creates an agent branch (${api_branch})"
  else
    flunk "the token creates an agent branch (got ${code}: $(jq -r '.message // ""' "$body"))"
  fi
else
  flunk "the token creates an agent branch (no ${default_branch} head to branch from)"
fi

if [[ "$created" -eq 1 ]]; then
  code=$(gh_api PUT "/repos/${full}/contents/${probe_path}" "$body" \
    -H 'content-type: application/json' -d "$(with_branch "$api_branch")")
  if [[ "$code" == 200 || "$code" == 201 ]]; then
    pass "the token may write an agent branch"
  else
    flunk "the token may write an agent branch (got ${code}: $(jq -r '.message // ""' "$body"))"
  fi
fi

# 2. The same token is refused the default branch. This is the backstop.
code=$(gh_api PUT "/repos/${full}/contents/${probe_path}" "$body" \
  -H 'content-type: application/json' -d "$(with_branch "$default_branch")")
case "$code" in
  403 | 409 | 422)
    pass "the default branch refuses the token (${code})"
    ;;
  200 | 201)
    flunk "the default branch refuses the token (it wrote ${default_branch}; the App is on the ruleset bypass list)"
    # The write landed, so remove it before anything else looks at the branch.
    sha=$(jq -r '.content.sha // empty' "$body")
    if [[ -n "$sha" ]]; then
      gh_api DELETE "/repos/${full}/contents/${probe_path}" "$body" \
        -H 'content-type: application/json' \
        -d "$(printf '{"message":"crew gate probe cleanup","sha":"%s","branch":"%s"}' "$sha" "$default_branch")" \
        >/dev/null
    fi
    ;;
  *)
    flunk "the default branch refuses the token (got ${code}: $(jq -r '.message // ""' "$body"))"
    ;;
esac

# 3. The token is refused a different repository entirely. Only a 403 proves the
# token was scoped: a 404 means the repository is not accessible to the App at all
# (not installed, or not visible), which says nothing about scoping. The operator
# must pass a repository the App is installed on but this token is not scoped to.
other=${CREW_BROKER_OTHER_REPO:-}
if [[ "$other" == "$full" ]]; then
  flunk "the gate has a different repository to test"
else
  code=$(gh_api PUT "/repos/${other}/contents/${probe_path}" "$body" \
    -H 'content-type: application/json' \
    -d "$(printf '{"message":"crew gate probe","content":"%s"}' "$probe_content")")
  if [[ "$code" == 403 ]]; then
    pass "GitHub refuses the token a write on another repository (403)"
  elif [[ "$code" == 200 || "$code" == 201 ]]; then
    flunk "GitHub refuses the token a write on another repository (it created a file)"
    sha=$(jq -r '.content.sha // empty' "$body")
    if [[ -n "$sha" ]]; then
      gh_api DELETE "/repos/${other}/contents/${probe_path}" "$body" \
        -H 'content-type: application/json' \
        -d "$(printf '{"message":"crew gate probe cleanup","sha":"%s"}' "$sha")" >/dev/null
    fi
  elif [[ "$code" == 404 || "$code" == 401 ]]; then
    flunk "GitHub refuses the token a write on another repository (got ${code}; pass a repository the App is installed on)"
  else
    flunk "GitHub refuses the token a write on another repository (got ${code})"
  fi
fi

# 4. Repository mode's only exit: a real clone and a real push with this token. The
# API probes above prove the token's scope; this proves the operation repository mode
# actually performs, through git. The token reaches git through a credential helper rather
# than an argv, so it stays out of the process list's arguments; this gate's helper reads
# it from the environment, which the same user can still see, where repository mode's
# host helper reads a 0600 file in its scratch directory - and no helper exists in
# the guest at all, because the guest's clone and push are bundles, not git
# transports.
push_branch="agent/${task}-push"
pushed=0
push_dir=$(mktemp -d)
CREW_GATE_TOKEN="$token"
export CREW_GATE_TOKEN
# A token the remote rejects must fail the phase, not ask the operator for a username on
# their tty: every other git call in this repository drives git non-interactively.
export GIT_TERMINAL_PROMPT=0
export GIT_ASKPASS=/bin/false
# shellcheck disable=SC2016  # git runs this in its own shell, which expands the token
push_helper='!f() { echo username=x-access-token; echo "password=$CREW_GATE_TOKEN"; }; f'
# The helper list is cleared first: an inherited osxkeychain or gh helper would
# answer before this one, and then the clone proves the operator's credential rather
# than the token.
if git -c credential.helper= -c credential.helper="$push_helper" clone --quiet \
  "https://github.com/${full}.git" "$push_dir/clone" 2>"$push_dir/clone.err"; then
  pass "the token clones the repository over https"
else
  flunk "the token clones the repository over https ($(tr -d '\n' <"$push_dir/clone.err" | tail -c 200))"
fi

if [[ -d "$push_dir/clone/.git" ]]; then
  if git -C "$push_dir/clone" -c user.name="crew gate" \
    -c user.email="gate@crew-sandbox.invalid" \
    commit --quiet --allow-empty -m "crew gate push probe ${task}" >/dev/null 2>&1; then
    pass "the gate commits in its clone"
  else
    flunk "the gate commits in its clone"
  fi
  if git -C "$push_dir/clone" -c credential.helper= -c credential.helper="$push_helper" \
    push --quiet origin "HEAD:refs/heads/${push_branch}"; then
    pushed=1
    pass "the token pushes an agent branch with git"
  else
    flunk "the token pushes an agent branch with git"
  fi
  code=$(gh_api GET "/repos/${full}/git/ref/heads/${push_branch}" "$body")
  remote_sha=$(jq -r '.object.sha // empty' "$body")
  local_sha=$(git -C "$push_dir/clone" rev-parse HEAD 2>/dev/null || true)
  if [[ "$code" == 200 && -n "$remote_sha" && "$remote_sha" == "$local_sha" ]]; then
    pass "the pushed branch points at the commit the clone made"
  else
    flunk "the pushed branch points at the commit the clone made (status ${code}, remote ${remote_sha:-none}, local ${local_sha:-none})"
  fi
fi
unset CREW_GATE_TOKEN GIT_TERMINAL_PROMPT GIT_ASKPASS
rm -rf "$push_dir"

# 5. The gate cleans up both branches it made, before the token is revoked. The EXIT
# trap deletes the same two refs, so a failure before this point leaves nothing behind.
if [[ "$created" -eq 1 ]]; then
  code=$(gh_api DELETE "/repos/${full}/git/refs/heads/${api_branch}" "$body")
  if [[ "$code" == 204 ]]; then
    pass "the gate deletes the branch the API probe wrote (${api_branch})"
    api_branch=""
  else
    flunk "the gate deletes the branch the API probe wrote (got ${code}); remove ${api_branch} by hand"
  fi
fi
if [[ "$pushed" -eq 1 ]]; then
  code=$(gh_api DELETE "/repos/${full}/git/refs/heads/${push_branch}" "$body")
  if [[ "$code" == 204 ]]; then
    pass "the gate deletes the branch the git push wrote (${push_branch})"
    push_branch=""
  else
    flunk "the gate deletes the branch the git push wrote (got ${code}); remove ${push_branch} by hand"
  fi
fi

# 6. Revoking makes the token unusable.
code=$(curl -sS -m 20 -o /dev/null -w '%{http_code}' --unix-socket "$sock" -X DELETE "$base/token/$task" 2>/dev/null || echo 000)
if [[ "$code" == 204 ]]; then
  pass "the broker revokes the token"
else
  flunk "the broker revokes the token (got ${code})"
fi

code=$(curl -sS -m 20 -o /dev/null -w '%{http_code}' -H "Authorization: token $token" \
  "https://api.github.com/repos/${full}" 2>/dev/null || echo 000)
if [[ "$code" == 401 ]]; then
  pass "GitHub refuses the revoked token"
else
  flunk "GitHub refuses the revoked token (got ${code})"
fi
token=""

rm -f "$body"
exit "$fail"
