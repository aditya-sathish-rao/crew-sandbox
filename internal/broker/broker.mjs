// The host-side token broker. A crewmate never holds a long-lived GitHub credential of
// its own: it asks this for one, gets a token scoped to a single repository and task for
// less than an hour, and that token is given up and revoked at teardown.
//
// The App installation covers one repository, so a token for anything else is
// refused by GitHub, not by our validation. The allowlist here is the second lock.
import crypto from "node:crypto";
import fs from "node:fs";
import http from "node:http";

// A rejection nobody handled has always terminated this process by default; make it
// explicit so the log says why. It matters more here than in most services: every
// GitHub token this broker minted lives only in its memory, so a death that the log
// does not explain is a death that strands credentials. Individual routes still
// contain their own failures - this is the backstop for the ones that do not.
process.on("unhandledRejection", (reason) => {
  console.error(
    `crew-broker: unhandled rejection, exiting: ${reason?.stack ?? reason}`,
  );
  process.exit(1);
});

const env = process.env;
const port = Number(env.CREW_BROKER_PORT ?? 3129);
const appId = env.CREW_APP_ID;
const privateKey = env.GITHUB_APP_PRIVATE_KEY;
const pinnedInstallation = env.CREW_INSTALLATION_ID;
const reposFile = env.CREW_BROKER_REPOS_FILE;

if (!appId) {
  console.error("crew-broker: CREW_APP_ID is required");
  process.exit(2);
}
if (!privateKey) {
  console.error(
    "crew-broker: GITHUB_APP_PRIVATE_KEY is required (it belongs in the vault)",
  );
  process.exit(2);
}
if (!reposFile) {
  console.error(
    "crew-broker: CREW_BROKER_REPOS_FILE is required; refusing to run without an allowlist",
  );
  process.exit(2);
}

let repos;
try {
  repos = fs
    .readFileSync(reposFile, "utf8")
    .split("\n")
    .map((line) => line.split("#")[0].trim())
    .filter(Boolean);
} catch (error) {
  console.error(`crew-broker: cannot read ${reposFile}: ${error.message}`);
  process.exit(2);
}
if (repos.length === 0) {
  console.error(
    `crew-broker: ${reposFile} names no repositories; refusing to run with an empty allowlist`,
  );
  process.exit(2);
}

// The fingerprint GitHub shows beside a generated key, computed from the public
// half. Printing it lets an operator confirm the vault holds the key they think it
// does without the key itself ever reaching a terminal.
//
// The vault key may be PKCS#1 ("BEGIN RSA PRIVATE KEY") or PKCS#8 ("BEGIN PRIVATE
// KEY"). Creating the key object once accepts both and validates the key before the
// listener starts. The fingerprint is only a log line, so a format Node cannot
// export must not take the broker down.
const privateKeyObject = (() => {
  try {
    return crypto.createPrivateKey(privateKey);
  } catch (error) {
    console.error(
      `crew-broker: cannot parse GITHUB_APP_PRIVATE_KEY: ${error.message}`,
    );
    process.exit(2);
  }
})();

const keyFingerprint = () => {
  try {
    return `SHA256:${crypto
      .createHash("sha256")
      .update(
        crypto
          .createPublicKey(privateKeyObject)
          .export({ type: "spki", format: "der" }),
      )
      .digest("base64")}`;
  } catch {
    return "unavailable";
  }
};

const base64url = (input) =>
  Buffer.from(input)
    .toString("base64")
    .replace(/=+$/, "")
    .replace(/\+/g, "-")
    .replace(/\//g, "_");

// GitHub rejects an App JWT whose iat is in the future and refuses one older than
// ten minutes, so the clock is deliberately skewed back a minute.
const appJwt = () => {
  const now = Math.floor(Date.now() / 1000);
  const header = base64url(JSON.stringify({ alg: "RS256", typ: "JWT" }));
  const payload = base64url(
    JSON.stringify({ iat: now - 60, exp: now + 540, iss: appId }),
  );
  const signature = crypto
    .createSign("RSA-SHA256")
    .update(`${header}.${payload}`)
    .sign(privateKeyObject);
  return `${header}.${payload}.${base64url(signature)}`;
};

const api = async (path, { method = "GET", body, authorization } = {}) => {
  const response = await fetch(`https://api.github.com${path}`, {
    method,
    body,
    headers: {
      accept: "application/vnd.github+json",
      "x-github-api-version": "2022-11-28",
      authorization: authorization ?? `Bearer ${appJwt()}`,
    },
  });
  const payload =
    response.status === 204
      ? undefined
      : await response.json().catch(() => undefined);
  return { status: response.status, payload };
};

let discovered;

const installationId = async () => {
  if (pinnedInstallation) return pinnedInstallation;
  if (discovered) return discovered;
  const { status, payload } = await api("/app/installations");
  if (status !== 200 || !Array.isArray(payload)) {
    throw new Error(`installation lookup failed with ${status}`);
  }
  if (payload.length !== 1) {
    throw new Error(
      `found ${payload.length} installations; set CREW_INSTALLATION_ID to pick one`,
    );
  }
  discovered = payload[0].id;
  console.error(
    `crew-broker: installation ${discovered} on ${payload[0].account?.login ?? "?"}`,
  );
  return discovered;
};

const mint = async (repo) => {
  const id = await installationId();
  const { status, payload } = await api(
    `/app/installations/${id}/access_tokens`,
    {
      method: "POST",
      body: JSON.stringify({
        repositories: [repo],
        permissions: { contents: "write", pull_requests: "write" },
      }),
    },
  );
  if (status !== 201) {
    throw new Error(
      `mint for ${repo} failed with ${status}: ${payload?.message ?? ""}`,
    );
  }
  return { token: payload.token, expires_at: payload.expires_at };
};

const revoke = async (token) => {
  const { status } = await api("/installation/token", {
    method: "DELETE",
    authorization: `token ${token}`,
  });
  return status === 204;
};

// sameToken compares a presented credential with the one the broker holds for a task
// without leaking where they differ. Anything that is not a non-empty string of the same
// length is refused before a comparison runs.
const sameToken = (presented, held) => {
  if (typeof presented !== "string" || presented.length === 0) return false;
  const a = Buffer.from(presented, "utf8");
  const b = Buffer.from(held, "utf8");
  if (a.length !== b.length) return false;
  return crypto.timingSafeEqual(a, b);
};

// task id -> the one token it was given. Memory only: a restart strands every
// token it ever handed out, which is the safe direction to fail in.
const issued = new Map();

// Tokens that were given up but whose GitHub revoke did not confirm, keyed by token.
// Nothing else remembers them - a run has already let go of the token it replaced - so
// they stay here until /revoke-all sweeps them.
const superseded = new Map();

const readJson = (request) =>
  new Promise((resolve, reject) => {
    let body = "";
    request.on("data", (chunk) => {
      body += chunk;
      if (body.length > 8192) reject(new Error("body too large"));
    });
    request.on("end", () => {
      try {
        resolve(body ? JSON.parse(body) : {});
      } catch {
        reject(new Error("body is not json"));
      }
    });
  });

// A task id is a label, not free text. It is used as the map key and interpolated
// into every log line this broker writes, so a newline in it would forge a log record
// and an unbounded one is a memory bound an agent controls. The allowlist is the
// narrow set that appears in a task id and never needs escaping.
const taskIdPattern = /^[A-Za-z0-9._-]{1,128}$/;
const validTask = (task) =>
  typeof task === "string" && taskIdPattern.test(task);

const reply = (response, status, payload) => {
  response.writeHead(status, { "content-type": "application/json" });
  response.end(payload === undefined ? "" : JSON.stringify(payload));
};

const handle = async (request, response) => {
  const route = new URL(request.url, "http://broker");

  if (request.method === "GET" && route.pathname === "/health") {
    reply(response, 200, { ok: true, issued: issued.size, repos });
    return;
  }

  if (request.method === "POST" && route.pathname === "/token") {
    let body;
    try {
      body = await readJson(request);
    } catch (error) {
      reply(response, 400, { error: error.message });
      return;
    }
    const { task, repo } = body;
    if (!task || !repo) {
      reply(response, 400, { error: "task and repo are required" });
      return;
    }
    if (!validTask(task)) {
      console.error("DENY task=<invalid>");
      reply(response, 400, {
        error: "task must match [A-Za-z0-9._-]{1,128}",
      });
      return;
    }
    if (!repos.includes(repo)) {
      console.error(`DENY task=${task} repo=${repo}`);
      reply(response, 403, { error: `${repo} is not in the broker allowlist` });
      return;
    }
    const held = issued.get(task);
    if (held) {
      if (held.repo !== repo) {
        reply(response, 409, {
          error: `${task} holds a token for ${held.repo}, not ${repo}; a task takes one repository`,
        });
        return;
      }
      // A replacement has to present the exact token it is superseding. That is what lets
      // the run that minted a token refresh it for its own push, while a second run of the
      // same task is refused: it was never given that token.
      if (!sameToken(body.supersedes, held.token)) {
        reply(response, 409, {
          error: `${task} already holds a token; a task is one run at a time`,
        });
        return;
      }
    }
    try {
      // The held entry stays in the table while the replacement is minted: a second run
      // that asks in the meantime still sees a token it cannot present, and a mint that
      // fails leaves the run that owns the token still holding it, so its teardown can
      // revoke it.
      const minted = await mint(repo);
      issued.set(task, {
        token: minted.token,
        repo,
        expires_at: minted.expires_at,
      });
      console.error(
        `MINT task=${task} repo=${repo} expires=${minted.expires_at}`,
      );
      if (held) {
        try {
          const revoked = await revoke(held.token);
          console.error(
            `REPLACE task=${task} repo=${held.repo} revoked=${revoked}`,
          );
          if (!revoked) superseded.set(held.token, held.repo);
        } catch (error) {
          superseded.set(held.token, held.repo);
          console.error(
            `REPLACE task=${task} repo=${held.repo} failed: ${error.message}`,
          );
        }
      }
      reply(response, 200, minted);
    } catch (error) {
      console.error(`FAIL task=${task} repo=${repo} ${error.message}`);
      reply(response, 502, { error: error.message });
    }
    return;
  }

  const revokeRoute = /^\/token\/(.+)$/.exec(route.pathname);
  if (request.method === "DELETE" && revokeRoute) {
    const task = decodeURIComponent(revokeRoute[1]);
    if (!validTask(task)) {
      console.error("DENY task=<invalid>");
      reply(response, 400, { error: "task must match [A-Za-z0-9._-]{1,128}" });
      return;
    }
    const held = issued.get(task);
    if (!held) {
      reply(response, 404, { error: `no token for ${task}` });
      return;
    }
    issued.delete(task);
    // Revoking is a network call, so it can fail. Un-guarded, the rejection escaped
    // the handler and an unhandled rejection terminates the process - taking every
    // other in-memory token with it, unreachable and therefore unrevokable. A token
    // whose revoke did not confirm moves to the superseded table, so /revoke-all below
    // still knows about it.
    try {
      const revoked = await revoke(held.token);
      console.error(`REVOKE task=${task} repo=${held.repo} revoked=${revoked}`);
      if (!revoked) superseded.set(held.token, held.repo);
      reply(response, 204);
    } catch (error) {
      superseded.set(held.token, held.repo);
      console.error(
        `REVOKE task=${task} repo=${held.repo} failed: ${error.message}`,
      );
      reply(response, 502, { error: error.message });
    }
    return;
  }

  // The kill switch: revoke every token this broker remembers, not just the one
  // task that asked. Tokens are memory-only, so a broker restart already strands
  // them; this makes the same thing deliberate and immediate.
  //
  // Revoke in parallel and settle every promise. Sequentially, a fleet's tokens
  // can take longer to revoke than the caller's timeout, which reports failure
  // while still revoking; one slow or failed request must not delay the rest.
  if (request.method === "POST" && route.pathname === "/revoke-all") {
    const tasks = [...issued.entries()];
    const strays = [...superseded.entries()];
    // Take the snapshot out of both tables first: a concurrent mint must not be swept
    // after this response, and a failed revoke must not be retried here.
    for (const [task] of tasks) issued.delete(task);
    for (const [token] of strays) superseded.delete(token);
    const results = await Promise.allSettled([
      ...tasks.map(async ([task, held]) => ({
        task,
        held,
        revoked: await revoke(held.token),
      })),
      ...strays.map(async ([token, repo]) => ({
        task: "superseded",
        held: { repo },
        revoked: await revoke(token),
      })),
    ]);
    let revoked = 0;
    for (const result of results) {
      if (result.status === "fulfilled") {
        const { task, held, revoked: ok } = result.value;
        if (ok) revoked += 1;
        console.error(
          `REVOKE-ALL task=${task} repo=${held.repo} revoked=${ok}`,
        );
      } else {
        console.error(
          `REVOKE-ALL failed: ${result.reason?.message ?? result.reason}`,
        );
      }
    }
    reply(response, 200, { tasks: tasks.length + strays.length, revoked });
    return;
  }

  reply(response, 404, { error: "not found" });
};

// Every route above guards its own network calls, but the handler itself can still
// throw: a malformed request URL, a malformed percent-escape in a revoke path, or a
// write to a socket the client already closed. An async handler's rejection is
// unhandled, and an unhandled rejection terminates the process - taking every
// in-memory token with it, unreachable and therefore unrevokable. So the whole
// handler is wrapped: one bad request must cost one response, never the broker.
const server = http.createServer(async (request, response) => {
  try {
    await handle(request, response);
  } catch (error) {
    console.error(`crew-broker: request failed: ${error?.stack ?? error}`);
    // The response may already be half-written, in which case writeHead throws
    // again; the client sees a dropped connection either way.
    try {
      if (!response.headersSent) {
        reply(response, 500, { error: "internal error" });
      } else {
        response.destroy();
      }
    } catch {
      response.destroy();
    }
  }
});

if (process.argv.includes("--selftest")) {
  // Prove the signing path without the network: sign, then verify with the public
  // half of the same key. A wrong key or a mangled base64url fails here.
  const [header, payload, signature] = appJwt().split(".");
  const publicKey = crypto.createPublicKey(privateKeyObject);
  const verified = crypto
    .createVerify("RSA-SHA256")
    .update(`${header}.${payload}`)
    .verify(publicKey, Buffer.from(signature, "base64url"));
  const claims = JSON.parse(Buffer.from(payload, "base64url").toString());
  console.error(
    `selftest: verified=${verified} iss=${claims.iss} ttl=${claims.exp - claims.iat}s key=${keyFingerprint()}`,
  );
  process.exit(verified && claims.iss === appId ? 0 : 1);
}

server.listen(port, "127.0.0.1", () => {
  console.error(
    `crew-broker: listening on 127.0.0.1:${port} for ${repos.join(", ")} key=${keyFingerprint()}`,
  );
});
