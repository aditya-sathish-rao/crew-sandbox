// The host-side token broker. A crewmate never holds a long-lived GitHub credential of
// its own: it asks this for one, gets a token scoped to a single repository and task for
// less than an hour, and that token is given up and revoked at teardown.
//
// The App installation covers one repository, so a token for anything else is
// refused by GitHub, not by our validation. The allowlist here is the second lock.
//
// ## How a caller is authenticated
//
// Reaching the broker is the credential, so the transport is the authentication. It
// listens on a Unix domain socket inside a directory only its own uid can enter, with
// the socket itself 0600. Connecting to a Unix socket requires write permission on the
// socket and search permission on every directory in its path, so those modes are a
// caller-uid check the kernel makes at connect, before this script reads a byte: a
// process running as another account is refused with EACCES.
//
// Node core exposes no peer-credential API on macOS - there is no getpeereid(2) or
// SO_PEERCRED binding - so the script cannot ask an accepted connection which uid it
// came from. What it can do is set and verify the preconditions the kernel's check
// rests on, which is what setSocketBoundary below does: the mode is set by the broker
// rather than inherited from the umask, and a directory that is not 0700 and owned by
// this uid stops the process instead of quietly admitting every account on the machine.
//
// A shared secret in a 0600 file was the alternative and is not used: a 0600 file is
// readable by every process of that uid, so it adds nothing against a caller under
// another account (which cannot reach the socket at all) and nothing against a caller
// under the same uid (which can read the file). See SECURITY.md 3.8.
import crypto from "node:crypto";
import fs from "node:fs";
import http from "node:http";
import net from "node:net";
import os from "node:os";
import path from "node:path";

const env = process.env;
const socketPath = env.CREW_BROKER_SOCKET;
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
if (!socketPath) {
  console.error(
    "crew-broker: CREW_BROKER_SOCKET is required; it is the socket that authenticates a caller",
  );
  process.exit(2);
}

let configured;
try {
  configured = fs
    .readFileSync(reposFile, "utf8")
    .split("\n")
    .map((line) => line.split("#")[0].trim())
    .filter(Boolean);
} catch (error) {
  console.error(`crew-broker: cannot read ${reposFile}: ${error.message}`);
  process.exit(2);
}
if (configured.length === 0) {
  console.error(
    `crew-broker: ${reposFile} names no repositories; refusing to run with an empty allowlist`,
  );
  process.exit(2);
}

// GitHub's access-token request takes a bare repository name, not the OWNER/NAME
// this allowlist is written as: `repositories: ["crew-sandbox"]`. A full name there
// is a repository no installation has, and the live endpoint answers 422 for it, so
// one parse of each line is both the entry a caller is checked against and the name
// GitHub is asked for. That keeps the policy the operator reviews and the request the
// broker sends from naming different repositories.
//
// The spelling is OWNER/NAME and the comparison is exact, which is what the CLI that
// asks for a token does too. Refusing any other shape here turns a bare entry into a
// startup error the operator can read, rather than a 403 at the end of a run.
const allowlist = new Map();
for (const entry of configured) {
  const parts = entry.split("/");
  if (parts.length !== 2 || parts[0] === "" || parts[1] === "") {
    console.error(
      `crew-broker: ${reposFile} has ${JSON.stringify(entry)}; entries are one OWNER/NAME per line`,
    );
    process.exit(2);
  }
  allowlist.set(entry, parts[1]);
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

const mint = async (repo, name) => {
  const id = await installationId();
  const { status, payload } = await api(
    `/app/installations/${id}/access_tokens`,
    {
      method: "POST",
      body: JSON.stringify({
        repositories: [name],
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
  if (typeof held !== "string" || held.length === 0) return false;
  const a = Buffer.from(presented, "utf8");
  const b = Buffer.from(held, "utf8");
  if (a.length !== b.length) return false;
  return crypto.timingSafeEqual(a, b);
};

// A held entry whose credential GitHub has already expired guards nothing: a request
// for its task must still be able to mint, or a task id stays dead for as long as the
// broker runs. The expiry GitHub returned is the only fact that says so, and an entry
// with no readable expiry is treated as live.
const lapsed = (held) => {
  const expires = Date.parse(held.expires_at ?? "");
  return Number.isFinite(expires) && expires <= Date.now();
};

// task id -> the one token it was given. An entry with minting set is a task whose token
// is being minted right now: it may carry the token being replaced or none at all, and it
// refuses every other mint for that task. Memory only: a restart strands every token it
// ever handed out, which is the safe direction to fail in.
const issued = new Map();

// Tokens that were given up but whose GitHub revoke did not confirm, keyed by token.
// Nothing else remembers them - a run has already let go of the token it replaced - so
// they stay here until /revoke-all sweeps them.
const superseded = new Map();

// Revoke every token this broker remembers. Revoke in parallel and settle every
// promise: sequentially, a fleet's tokens can take longer to revoke than the
// caller's timeout, which reports failure while still revoking; one slow or failed
// request must not delay the rest.
const revokeAllIssued = async () => {
  const tasks = [...issued.entries()];
  const strays = [...superseded.entries()];
  // Take the snapshot out of both tables first: a concurrent mint must not be swept
  // after this sweep started, and a failed revoke must not be retried here.
  for (const [task] of tasks) issued.delete(task);
  for (const [token] of strays) superseded.delete(token);
  const results = await Promise.allSettled([
    ...tasks.map(async ([task, held]) => ({
      task,
      held,
      revoked: held.token ? await revoke(held.token) : false,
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
      console.error(`REVOKE-ALL task=${task} repo=${held.repo} revoked=${ok}`);
    } else {
      console.error(
        `REVOKE-ALL failed: ${result.reason?.message ?? result.reason}`,
      );
    }
  }
  return { tasks: tasks.length + strays.length, revoked };
};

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
  // `GET // HTTP/1.1` passes the HTTP parser but is not a URL Node can resolve
  // against a base; the throw would otherwise cost a 500 for a request the client
  // got wrong.
  let route;
  try {
    route = new URL(request.url, "http://broker");
  } catch {
    console.error("DENY url=<invalid>");
    reply(response, 400, { error: "bad url" });
    return;
  }

  if (request.method === "GET" && route.pathname === "/health") {
    reply(response, 200, {
      ok: true,
      issued: issued.size,
      repos: [...allowlist.keys()],
    });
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
    // The value is the name GitHub takes, so the entry this request passed and the
    // name it is about to be minted under come from the same line of the allowlist.
    const name = allowlist.get(repo);
    if (name === undefined) {
      console.error(`DENY task=${task} repo=${repo}`);
      reply(response, 403, {
        error: `${repo} is not in the broker allowlist; entries are spelled OWNER/NAME and compared exactly`,
      });
      return;
    }
    let held = issued.get(task);
    let supersededToken = null;
    if (held) {
      if (!held.minting && lapsed(held)) {
        // GitHub has already expired this token, so it guards nothing, whichever
        // repository the request names. Keep it for the sweep that may still revoke it,
        // and let the task be minted for again.
        issued.delete(task);
        superseded.set(held.token, held.repo);
        held = undefined;
      } else if (held.repo !== repo) {
        reply(response, 409, {
          error: `${task} holds a token for ${held.repo}, not ${repo}; a task takes one repository; if no run is using ${task}, \`crew-sandbox down\` clears it`,
        });
        return;
      } else if (!held.minting && sameToken(body.supersedes, held.token)) {
        // A replacement has to present the exact token it is superseding. That is what lets
        // the run that minted a token refresh it for its own push, while a second run of the
        // same task is refused: it was never given that token. A mint already in flight
        // refuses everyone, the same run retrying included: two mints would put one live
        // token in no table at all.
        supersededToken = held.token;
      } else {
        reply(response, 409, {
          error: `${task} already holds a token; a task is one run at a time; if no run is using ${task}, \`crew-sandbox down\` clears it`,
        });
        return;
      }
    }
    // Reserve the task before the network call. Two requests that arrived in the same
    // instant would otherwise both see an empty table, both mint, and the second entry
    // would lose the first one's live token. A replacement keeps the entry it is
    // replacing: it is already a token a second run cannot present.
    const entry = held ?? {
      repo,
      token: null,
      expires_at: null,
      minting: false,
    };
    entry.minting = true;
    if (!held) issued.set(task, entry);
    let minted;
    try {
      minted = await mint(repo, name);
    } catch (error) {
      entry.minting = false;
      // The reservation must not outlive the attempt. An entry that was being replaced
      // is still in the table with its old token, so its run can still revoke it.
      if (!held && issued.get(task) === entry) issued.delete(task);
      console.error(`FAIL task=${task} repo=${repo} ${error.message}`);
      reply(response, 502, { error: error.message });
      return;
    }
    if (issued.get(task) !== entry) {
      // A revoke took this task while the mint was in flight. Nobody else ever learns
      // this token, so revoking it here is the only thing that keeps it from staying
      // live for its hour.
      try {
        const revoked = await revoke(minted.token);
        console.error(`ABANDON task=${task} repo=${repo} revoked=${revoked}`);
        if (!revoked) superseded.set(minted.token, repo);
      } catch (error) {
        superseded.set(minted.token, repo);
        console.error(
          `ABANDON task=${task} repo=${repo} failed: ${error.message}`,
        );
      }
      reply(response, 409, {
        error: `${task} was revoked while a token was minted for it; run it again`,
      });
      return;
    }
    entry.token = minted.token;
    entry.expires_at = minted.expires_at;
    entry.minting = false;
    console.error(
      `MINT task=${task} repo=${repo} expires=${minted.expires_at}`,
    );
    if (supersededToken) {
      try {
        const revoked = await revoke(supersededToken);
        console.error(`REPLACE task=${task} repo=${repo} revoked=${revoked}`);
        if (!revoked) superseded.set(supersededToken, repo);
      } catch (error) {
        superseded.set(supersededToken, repo);
        console.error(
          `REPLACE task=${task} repo=${repo} failed: ${error.message}`,
        );
      }
    }
    reply(response, 200, minted);
    return;
  }

  const revokeRoute = /^\/token\/(.+)$/.exec(route.pathname);
  if (request.method === "DELETE" && revokeRoute) {
    // The path segment is decoded by hand, so a malformed escape such as `%E0%A4%A`
    // throws here. That is the client's mistake, not ours, so answer 400.
    let task;
    try {
      task = decodeURIComponent(revokeRoute[1]);
    } catch {
      console.error("DENY task=<invalid>");
      reply(response, 400, { error: "bad task" });
      return;
    }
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
    // Taking the entry out first is what makes a second DELETE a 404 rather than a
    // second revoke. A mint this task still has in flight is not waited on: it is
    // cancelled by the entry being gone, and it revokes its own token when it lands.
    const token = held.token;
    if (!token) {
      reply(response, 204);
      return;
    }
    // Revoking is a network call, so it can fail. Guarded here rather than left to
    // the fatal backstop, because a rejected revoke is a routine GitHub answer and
    // must not cost the broker: the token is already out of the map, so all that is
    // left is to report it. A token whose revoke did not confirm moves to the
    // superseded table, so /revoke-all below still knows about it.
    try {
      const revoked = await revoke(token);
      console.error(`REVOKE task=${task} repo=${held.repo} revoked=${revoked}`);
      if (!revoked) superseded.set(token, held.repo);
      reply(response, 204);
    } catch (error) {
      superseded.set(token, held.repo);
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
  if (request.method === "POST" && route.pathname === "/revoke-all") {
    reply(response, 200, await revokeAllIssued());
    return;
  }

  reply(response, 404, { error: "not found" });
};

const sleep = (ms) => new Promise((resolve) => setTimeout(resolve, ms));

// A rejection nobody handled has always terminated this process by default; make it
// explicit, and make it cost nothing more than the broker. It matters more here than
// in most services: every GitHub token this broker minted lives only in its memory,
// so a death that the log does not explain is a death that strands credentials.
// Individual routes still contain their own failures - this is the backstop for the
// ones that do not, so it revokes everything it can still remember before it goes.
//
// The cap is deliberate: GitHub being slow or unreachable must not keep a broker
// that is already dying alive with live tokens in its map.
const fatalCapMs = 3000;
let dying = false;

// die is the only way out of this process. trigger names what killed it, so a broker
// that disappears from the log has an explanation, and code is the status the parent
// sees.
const die = async (trigger, reason, code) => {
  try {
    console.error(
      `crew-broker: ${trigger}, revoking and exiting` +
        (reason === undefined ? "" : `: ${reason?.stack ?? reason}`),
    );
    let capped = false;
    const cap = sleep(fatalCapMs).then(() => {
      capped = true;
    });
    await Promise.race([
      revokeAllIssued().catch((error) => {
        console.error(
          `crew-broker: revoke before exit failed: ${error?.stack ?? error}`,
        );
      }),
      cap,
    ]);
    if (capped) {
      console.error(
        `crew-broker: revoke before exit hit the ${fatalCapMs}ms cap`,
      );
    }
  } catch (error) {
    console.error(
      `crew-broker: revoke before exit failed: ${error?.stack ?? error}`,
    );
  } finally {
    process.exit(code);
  }
};

const shutdown = (trigger, reason, code) => {
  // One sweep, one exit. A second failure while the first is revoking must not start
  // a second sweep or, worse, leave the process alive.
  if (dying) return;
  dying = true;
  void die(trigger, reason, code);
};

process.on("unhandledRejection", (reason) =>
  shutdown("unhandled rejection", reason, 1),
);

// The polite signals are the common deaths, not the exotic one: `crew-sandbox run`
// sends SIGTERM to this process when the operator cancels, and launchd sends it when
// the service stops or restarts. Node's default handling for both is to exit
// immediately, which strands every token in the map for up to an hour, so they take
// the same sweep the fatal path takes.
//
// The status is 128+signal, what a shell reports for a process that died from that
// signal, and never zero: a parent that asked the broker to stop still has to see
// that the stop happened. `once` rather than `on` is deliberate - a second signal
// falls through to Node's default and ends the process at once, which is what an
// operator pressing Ctrl-C twice is asking for.
for (const signal of ["SIGTERM", "SIGINT"]) {
  process.once(signal, () =>
    shutdown(
      `${signal} received`,
      undefined,
      128 + os.constants.signals[signal],
    ),
  );
}

// Every route above guards its own network calls and its own parsing, so the handler
// is expected to reject only on the remaining surprise - a write to a socket the
// client already closed, say. An async handler's rejection is unhandled, and an
// unhandled rejection terminates the process - taking every in-memory token with it,
// unreachable and therefore unrevokable. So the whole handler is wrapped anyway: one
// bad request must cost one response, never the broker.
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

// The socket is the authentication, so its mode and owner are asserted rather than
// assumed. `sun_path` is 104 bytes on darwin and 108 on Linux, terminator included;
// a longer path fails inside bind with a message that says nothing about the length.
const maxSocketPath = process.platform === "darwin" ? 103 : 107;

const setSocketBoundary = () => {
  if (!path.isAbsolute(socketPath)) {
    throw new Error(`the socket path must be absolute, got ${socketPath}`);
  }
  if (Buffer.byteLength(socketPath) > maxSocketPath) {
    throw new Error(
      `the socket path is ${Buffer.byteLength(socketPath)} bytes; ` +
        `${process.platform} allows ${maxSocketPath}`,
    );
  }
  // Not inherited from the umask: a broker started under `umask 022` would create a
  // socket the whole machine can connect to, which is the exposure this file exists
  // to close.
  process.umask(0o077);
  const dir = path.dirname(socketPath);
  fs.mkdirSync(dir, { recursive: true, mode: 0o700 });
  fs.chmodSync(dir, 0o700);
  const stat = fs.statSync(dir);
  const uid = process.getuid();
  if (stat.uid !== uid || (stat.mode & 0o077) !== 0) {
    throw new Error(
      `${dir} is uid=${stat.uid} mode=0${(stat.mode & 0o777).toString(8)}; ` +
        `the broker needs uid=${uid} mode=0700, because that is what refuses another account`,
    );
  }
  return stat;
};

// A listening socket that is not ours is either a broker already running or the file
// a killed broker left behind. The first is a reason to refuse; the second, left in
// place, would make launchd's restart-on-failure loop over EADDRINUSE forever.
const staleSocket = async () => {
  const answered = await new Promise((resolve) => {
    const probe = net.createConnection(socketPath);
    probe.once("connect", () => {
      probe.destroy();
      resolve(true);
    });
    probe.once("error", () => resolve(false));
  });
  if (answered) {
    throw new Error(`another broker is already listening on ${socketPath}`);
  }
  fs.unlinkSync(socketPath);
};

const listen = () =>
  new Promise((resolve, reject) => {
    const failed = (error) => {
      server.off("listening", ready);
      reject(error);
    };
    const ready = () => {
      server.off("error", failed);
      resolve();
    };
    server.once("error", failed);
    server.once("listening", ready);
    server.listen(socketPath);
  });

const start = async () => {
  const dir = setSocketBoundary();
  try {
    await listen();
  } catch (error) {
    if (error.code !== "EADDRINUSE") throw error;
    await staleSocket();
    await listen();
  }
  // `sun_path` carries no mode and connect() checks the socket's own write bit, so
  // this is the second lock behind the directory. It is set here rather than left to
  // the umask that created the file.
  fs.chmodSync(socketPath, 0o600);
  const socket = fs.statSync(socketPath);
  if (socket.uid !== process.getuid() || (socket.mode & 0o077) !== 0) {
    throw new Error(
      `${socketPath} is uid=${socket.uid} mode=0${(socket.mode & 0o777).toString(8)}; ` +
        `the broker needs uid=${process.getuid()} mode=0600`,
    );
  }
  console.error(
    `crew-broker: listening on ${socketPath} (dir 0${(dir.mode & 0o777).toString(8)}, ` +
      `socket 0600) for ${[...allowlist.keys()].join(", ")} key=${keyFingerprint()}`,
  );
};

void start().catch((error) => {
  console.error(`crew-broker: cannot start: ${error.message}`);
  process.exit(2);
});
