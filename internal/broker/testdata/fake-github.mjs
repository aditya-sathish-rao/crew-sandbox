// A preload module for the broker's death tests, spliced into the node argv as
// --import by startFakeBroker. The broker talks to https://api.github.com directly,
// so the only way to watch what it does on the way out without real credentials is
// to answer its requests here. Every request is appended to CREW_TEST_GITHUB_LOG,
// one per line, so the test can read the order of what happened.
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

const record = (line) => fs.appendFileSync(log(), `${line}\n`);

const json = (payload, status = 200) =>
  new Response(JSON.stringify(payload), {
    status,
    headers: { "content-type": "application/json" },
  });

globalThis.fetch = async (url, options = {}) => {
  const method = options.method ?? "GET";
  record(`${method} ${url}`);
  if (method === "DELETE" && hangRevoke) {
    record("HANG");
    return new Promise(() => {});
  }
  if (method === "POST" && String(url).endsWith("/access_tokens")) {
    // The mint is in hand here, so the broker will have this token in its map by
    // the time the rejection lands. Injecting on this event rather than on a timer
    // keeps the test from racing the broker's startup.
    if (rejectOnMint) {
      setTimeout(() => {
        Promise.reject(new Error("injected unhandled rejection"));
      }, 50);
    }
    return json(
      { token: "ghs_injected", expires_at: "2030-01-01T00:00:00Z" },
      201,
    );
  }
  if (method === "DELETE") return new Response(null, { status: 204 });
  return json({});
};
