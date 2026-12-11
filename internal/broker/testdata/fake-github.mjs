// A preload module for the broker's tests, spliced into the node argv as --import by
// startFakeBroker. The broker talks to https://api.github.com directly, so the only
// way to watch what it does without real credentials is to answer its requests here.
// Every request is appended to CREW_TEST_GITHUB_LOG, one per line, so the test can
// read the order of what happened and the body of each request.
//
// It answers like the real API where the real API has an opinion, because a fake that
// is more permissive than GitHub hides the mismatch instead of catching it. The
// access-token request takes bare repository names, and every other spelling is one
// the installation does not have, so this rejects a full "owner/name" with the same
// 422 the live endpoint returns.
//
// It can also deliver the fatal error itself. No request can make the broker reject
// unhandled - that is the point of guarding every route - so with
// CREW_TEST_GITHUB_REJECT_ON_MINT=1 the rejection is injected once a token has been
// minted, exactly as a lost promise would arrive.
import fs from "node:fs";

const log = () => {
  const path = process.env.CREW_TEST_GITHUB_LOG;
  if (!path) throw new Error("CREW_TEST_GITHUB_LOG is required");
  return path;
};

// CREW_TEST_GITHUB_HANG=1 makes the revoke never settle, so the test can prove the
// broker's own cap ends the process rather than waiting on GitHub forever.
const hangRevoke = process.env.CREW_TEST_GITHUB_HANG === "1";

// Off by default: a test that kills the broker with a signal needs the process to
// stay up until the signal, not to be taken out by an injected rejection first.
const rejectOnMint = process.env.CREW_TEST_GITHUB_REJECT_ON_MINT === "1";

// CREW_TEST_GITHUB_EXPIRES is the expiry every mint reports, so a test can hand the
// broker a token GitHub has already expired and watch what it does with the entry.
const expiresAt =
  process.env.CREW_TEST_GITHUB_EXPIRES ?? "2030-01-01T00:00:00Z";

// CREW_TEST_GITHUB_MINT_DELAY_MS holds the mint open, so a second request for the same
// task arrives while the first is still waiting on GitHub: the window a reservation
// exists to close. CREW_TEST_GITHUB_MINT_DELAY_FROM is the first mint the delay applies
// to, so a test can leave the mint it does not want to race instant.
const mintDelayMs = Number(process.env.CREW_TEST_GITHUB_MINT_DELAY_MS ?? 0);
const mintDelayFrom = Number(process.env.CREW_TEST_GITHUB_MINT_DELAY_FROM ?? 1);

// CREW_TEST_GITHUB_FAIL_FIRST_MINT refuses the first mint, so a test can watch the
// broker give up a reservation it never filled.
const failFirstMint = process.env.CREW_TEST_GITHUB_FAIL_FIRST_MINT === "1";

let mints = 0;

const record = (line) => fs.appendFileSync(log(), `${line}\n`);

const json = (payload, status = 200) =>
  new Response(JSON.stringify(payload), {
    status,
    headers: { "content-type": "application/json" },
  });

// The repositories the emulated installation covers, as bare names. Real GitHub
// resolves `repositories` against what the installation was granted, and what the
// operator granted it is the allowlist the broker reads, so that same file is the
// source here: each full "owner/name" line is one repository whose `name` the API
// accepts.
const accessibleNames = () => {
  const path = process.env.CREW_BROKER_REPOS_FILE;
  const names = new Set();
  if (!path) return names;
  for (const line of fs.readFileSync(path, "utf8").split("\n")) {
    const full = line.split("#")[0].trim();
    if (full) names.add(full.slice(full.indexOf("/") + 1));
  }
  return names;
};

// The live endpoint's own answer for a repository the installation was not granted,
// quoted verbatim. A bare name that is not installed and a full "owner/name", which
// is not a name at all, both land here.
const notInstalled = () =>
  json(
    {
      message:
        "There is at least one repository that does not exist or is not accessible to the parent installation.",
      documentation_url:
        "https://docs.github.com/rest/apps/apps#create-an-installation-access-token-for-an-app",
      status: "422",
    },
    422,
  );

globalThis.fetch = async (url, options = {}) => {
  const method = options.method ?? "GET";
  record(`${method} ${url}`);
  if (method === "DELETE" && hangRevoke) {
    record("HANG");
    return new Promise(() => {});
  }
  if (method === "POST" && String(url).endsWith("/access_tokens")) {
    // The body is recorded because it is the part of this request the API reads: a
    // test that only watched the URL would pass while the broker asked for a
    // repository under a name the installation does not have.
    record(`BODY ${options.body}`);
    const requested = JSON.parse(options.body ?? "{}").repositories;
    const installed = accessibleNames();
    if (
      Array.isArray(requested) &&
      !requested.every((name) => installed.has(name))
    ) {
      record("422 REPOSITORY-NOT-INSTALLED");
      return notInstalled();
    }
    // The mint is in hand here, so the broker will have this token in its map by
    // the time the rejection lands. Injecting on this event rather than on a timer
    // keeps the test from racing the broker's startup.
    if (rejectOnMint) {
      setTimeout(() => {
        Promise.reject(new Error("injected unhandled rejection"));
      }, 50);
    }
    mints += 1;
    if (failFirstMint && mints === 1) {
      return json({ message: "injected mint failure" }, 500);
    }
    const minted = { token: `ghs_injected_${mints}`, expires_at: expiresAt };
    if (mintDelayMs > 0 && mints >= mintDelayFrom) {
      await new Promise((resolve) => setTimeout(resolve, mintDelayMs));
    }
    return json(minted, 201);
  }
  if (method === "DELETE") return new Response(null, { status: 204 });
  return json({});
};
