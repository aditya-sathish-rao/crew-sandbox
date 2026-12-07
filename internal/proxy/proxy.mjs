// The guest's only way out. A CONNECT proxy that refuses every destination the
// allowlist does not name, and logs every decision it makes.
//
// It holds no credentials for the allowlist route and terminates no TLS there: it
// forwards bytes, so a compromised guest gains nothing beyond the hosts named in
// the allowlist. The one exception is the model gateway below, which exists so the
// real model key can stay on the host.
import crypto from "node:crypto";
import dns from "node:dns/promises";
import fs from "node:fs";
import http from "node:http";
import https from "node:https";
import net from "node:net";

const argv = process.argv.slice(2);
const flag = (name, fallback) => {
  const at = argv.indexOf(name);
  return at >= 0 ? argv[at + 1] : fallback;
};

const port = Number(flag("--listen", "3128"));
// The model gateway gets its own listener. Sharing the CONNECT proxy's port made
// two unrelated trust decisions one socket; this way a bug in either route cannot
// reach the other, and the firewall names each host service explicitly.
const modelPort = Number(flag("--model-listen", "3130"));
const allowFile = flag("--allow");
// The upstream is a setting, not a constant. An empty value disables the model
// gateway rather than defaulting to a vendor, so a proxy started without a
// provider still enforces egress and cannot silently reach a hardcoded host.
const modelUpstream = flag("--model-upstream", "");
const modelName = flag("--model-name", "model");
const keyHashOut = flag("--key-hash-out");
const selftest = argv.includes("--selftest");
// The selftest exercises the parser alone, so it needs no allowlist and can run
// anywhere node is.
if (!allowFile && !selftest) {
  console.error("crew-proxy: --allow <file> is required");
  process.exit(2);
}

// The model key and the client's token are independent: the key comes from the
// vault when the proxy starts, the token is what a client presents to the gateway.
// Without both, the gateway is disabled rather than open. The key variable is
// provider-neutral: the Go layer resolves whatever secret the operator configured
// and passes it here, so this script never names a vendor.
//
// There can be more than one token. A machine that runs the fleet in a guest and
// also as a dedicated macOS account has two clients, each with its own token, and
// one gateway serves both: the guest's token is created inside the VM, the host
// account's comes from a file the operator owns. CREW_MODEL_TOKEN holds the first
// and CREW_MODEL_TOKENS the rest, newline-separated, so a single-token start is
// unchanged.
const modelKey = process.env.CREW_MODEL_KEY;
// A variable that is not set is the same as one that is set to nothing: no token,
// so the gateway stays disabled. Reading .trim() off undefined instead crashed the
// whole script before it could decide anything, including in the self-test, which
// needs no token at all.
const modelTokens = [
  ...(process.env.CREW_MODEL_TOKEN ? [process.env.CREW_MODEL_TOKEN] : []),
  ...(process.env.CREW_MODEL_TOKENS ?? "").split("\n"),
]
  .map((token) => token.trim())
  .filter(Boolean);
const modelReady = Boolean(modelKey && modelTokens.length > 0 && modelUpstream);
if (keyHashOut) {
  const hash = modelKey
    ? crypto.createHash("sha256").update(modelKey).digest("hex")
    : "";
  fs.writeFileSync(keyHashOut, `${hash}\n`);
}

const rules = allowFile
  ? fs
      .readFileSync(allowFile, "utf8")
      .split("\n")
      .map((line) => line.split("#")[0].trim())
      .filter(Boolean)
  : [];

const isAllowedHost = (hostname) => {
  const host = hostname.toLowerCase().replace(/\.$/, "");
  return rules.some((rule) =>
    rule.startsWith(".")
      ? host === rule.slice(1) || host.endsWith(rule)
      : host === rule,
  );
};

// Two ports, because that is all a package manager or a git remote ever needs.
// Anything else is a service the guest has no business reaching.
const isAllowedPort = (portNumber) => portNumber === 443 || portNumber === 80;

// The guest is untrusted, so the proxy has to bound what one guest can hold, and a
// stalled or malicious client is the cheap way to hold host resources. Three limits,
// all on the egress listener, because that is the one a guest's tunnels arrive on:
//
//   handshake: the 200 is written before the ClientHello is read, so a client that
//     opens a CONNECT and then says nothing holds a host socket and a descriptor for
//     as long as it likes. A client on the host's own loopback sends its ClientHello
//     within milliseconds, so ten seconds is orders of magnitude of headroom and
//     still bounds a stalled one. The same deadline applies to a connection that
//     never sends a request line at all, which is the same abuse one step earlier.
//   idle: a tunnel that moves no byte in either direction for five minutes is not
//     doing work, and killing it frees the slot. A client that was merely idle
//     reconnects and pays one handshake, which is cheaper than an unbounded socket.
//   connections: a guest running a fleet is a few dozen sockets, not thousands. 256
//     is far above a healthy guest and still bounded, so a guest cannot exhaust the
//     host's descriptors or the kernel's socket table.
//
// Each refusal is logged like every other decision, so a guest that trips a limit is
// visible rather than silent. The values are flags because a limit that cannot be
// shortened is a limit no test can exercise.
const handshakeDeadline = Number(flag("--handshake-timeout-ms", "10000"));
const idleTimeout = Number(flag("--idle-timeout-ms", "300000"));
const maxConnections = Number(flag("--max-connections", "256"));

// armDeadline sets what this socket's next timeout does, and for how long. One
// 'timeout' listener is attached per socket at accept and reads the action from the
// socket, because a second setTimeout() call re-arms the timer but does not replace
// the listener: one stalled connection would then be logged and acted on twice.
// Zero disables the deadline.
const armDeadline = (socket, ms, action) => {
  socket.deadline = ms > 0 ? action : null;
  socket.setTimeout(ms);
};

// SSRF guard. An allowlisted *name* is not an allowlisted *address*: the name can
// resolve to the host's own loopback, to a private range, or to a link-local
// metadata endpoint, and a name that resolved safely when it was checked can be
// re-pointed before the connection is made. So the address is resolved once here,
// checked, and then connected to directly - the connect never resolves the name
// again, which is what closes the rebinding window rather than narrowing it.
//
// net.BlockList rather than a hand-rolled parse of the string. One address has many
// spellings, and a prefix test only recognized the spellings it was written for:
// `::ffff:127.0.0.1` was refused while `::ffff:7f00:1` was the same address and got
// through. BlockList compares parsed bytes, and it matches an IPv4-mapped IPv6
// address against the IPv4 rules, so every rule below holds for the mapped form
// without being written twice.
const blockedAddresses = new net.BlockList();
// This host, private ranges, loopback, and the metadata endpoint.
blockedAddresses.addSubnet("0.0.0.0", 8, "ipv4");
blockedAddresses.addSubnet("10.0.0.0", 8, "ipv4");
blockedAddresses.addSubnet("100.64.0.0", 10, "ipv4"); // carrier-grade NAT
blockedAddresses.addSubnet("127.0.0.0", 8, "ipv4");
blockedAddresses.addSubnet("169.254.0.0", 16, "ipv4"); // link-local, cloud metadata
blockedAddresses.addSubnet("172.16.0.0", 12, "ipv4");
blockedAddresses.addSubnet("192.168.0.0", 16, "ipv4");
// RFC 2544 benchmarking space. It is not a public destination and no allowlisted
// host resolves into it in a correct setup, so refusing it costs nothing legitimate
// while removing a range that policy routing or a VPN's fake-IP DNS plane can point
// somewhere real.
blockedAddresses.addSubnet("198.18.0.0", 15, "ipv4");
// Multicast, reserved, and broadcast.
blockedAddresses.addSubnet("224.0.0.0", 4, "ipv4");
// Unspecified, loopback, and the deprecated IPv4-compatible form, which embeds an
// IPv4 destination that the IPv4 rules cannot see inside an IPv6 spelling.
blockedAddresses.addSubnet("::", 96, "ipv6");
blockedAddresses.addSubnet("fe80::", 10, "ipv6"); // link-local
blockedAddresses.addSubnet("fc00::", 7, "ipv6"); // unique local
// Transition and translation prefixes that carry an IPv4 address inside them: NAT64
// (well-known and local-use), 6to4 and Teredo. A peer that speaks one of these
// reaches the IPv4 address it embeds, so the prefix is refused rather than trusted
// to mean something else than the address this check cannot see.
blockedAddresses.addSubnet("64:ff9b::", 96, "ipv6");
blockedAddresses.addSubnet("64:ff9b:1::", 48, "ipv6");
blockedAddresses.addSubnet("2002::", 16, "ipv6"); // 6to4, deprecated by RFC 7526
blockedAddresses.addSubnet("2001::", 32, "ipv6"); // Teredo

// A string the address library cannot parse is not an address this proxy can allow,
// so it is refused rather than falling through as unblocked.
const isBlockedAddress = (address) =>
  net.isIP(address) === 0 ||
  blockedAddresses.check(address, net.isIPv6(address) ? "ipv6" : "ipv4");

// resolveAllowed returns { addresses } or { reason }. Every address a name resolves
// to has to be permitted, not just the one that would be connected to: a name with
// one public and one private answer is a trick, not a coincidence. All permitted
// answers come back, in resolver order, because the caller tries them in order and
// an IPv6-first answer on a host with no IPv6 route is a normal pair of answers
// rather than a trick.
const resolveAllowed = async (hostname) => {
  let addresses;
  if (net.isIP(hostname)) {
    addresses = [hostname];
  } else {
    try {
      addresses = (
        await dns.lookup(hostname, { all: true, verbatim: true })
      ).map((entry) => entry.address);
    } catch (error) {
      return { reason: `unresolved ${error.code ?? error.message}` };
    }
  }
  if (addresses.length === 0) return { reason: "no-address" };
  const blocked = addresses.find(isBlockedAddress);
  if (blocked) return { reason: `blocked-address ${blocked}` };
  return { addresses };
};

// connectOne attempts a single address. A connection attempt gets the handshake
// deadline as its own bound: an address that is filtered somewhere in the path can
// sit in SYN retries for over a minute instead of refusing, and that wait is what a
// fallback must not inherit.
const connectOne = (address, port, connect) =>
  new Promise((resolve, reject) => {
    const socket = connect(port, address);
    socket.setTimeout(handshakeDeadline, () => {
      socket.destroy();
      reject(new Error("connect-timeout"));
    });
    socket.once("error", (error) => {
      socket.destroy();
      reject(error);
    });
    socket.once("connect", () => {
      socket.setTimeout(0);
      resolve(socket);
    });
  });

// connectAllowed tries the checked addresses in the order the resolver returned them
// until one accepts. Every address already passed isBlockedAddress, so falling
// through to the next one cannot reach a destination the block list refuses; it only
// stops one unreachable answer from failing a connection a later answer would carry.
// The connector is a parameter so the self-test can drive the fallback without a
// network or a routing table.
const connectAllowed = async (addresses, port, connect = net.connect) => {
  let lastError;
  for (const address of addresses) {
    try {
      return await connectOne(address, port, connect);
    } catch (error) {
      lastError = error;
    }
  }
  throw lastError ?? new Error("no-address");
};

const log = (decision, target, from) =>
  console.error(
    `${new Date().toISOString()} ${decision} ${target} from ${from}`,
  );

const splitTarget = (authority) => {
  const match = /^([a-z0-9.-]+)(?::(\d+))?$/i.exec(authority);
  if (!match) return undefined;
  return { hostname: match[1], port: Number(match[2] ?? 443) };
};

const deny = (socket, decision, target, from) => {
  log(decision, target, from);
  socket.end("HTTP/1.1 403 Forbidden\r\nContent-Length: 0\r\n\r\n");
};

// A CONNECT tunnel only names its destination. Everything that decides which
// virtual host answers is inside the TLS handshake, so an allowlisted address is
// not enough on its own: a guest could tunnel to an allowlisted CDN address and
// ask it for any other site it hosts. The first flight is the ClientHello, and
// its server_name extension is the one name the peer's certificate will be
// checked against, so requiring SNI to equal the CONNECT name is what makes the
// allowlist describe a host rather than an IP. With that equality, a wildcard
// rule no longer widens the tunnel: the name inside must still be the name the
// guest asked for.
//
// Returns { status: "need" } until enough bytes exist, { status: "no", reason }
// when the flight is not a readable ClientHello, or { status: "ok", sni } with
// the server_name (null when the client offered none).
const parseClientHelloSni = (buffer) => {
  const need = (at, length) => buffer.length >= at + length;
  const no = (reason) => ({ status: "no", reason });
  if (!need(0, 5)) return { status: "need" };
  if (buffer[0] !== 0x16) return no("not-tls");
  const recordLength = buffer.readUInt16BE(3);
  if (recordLength > 16384) return no("record-too-large");
  if (!need(5, recordLength)) return { status: "need" };
  if (buffer[5] !== 0x01) return no("not-client-hello");
  const helloLength = buffer.readUIntBE(6, 3);
  // A ClientHello split across records is legal but vanishingly rare, and
  // reassembling it is not worth the attack surface. Refuse rather than guess.
  if (helloLength > recordLength - 4) return no("hello-split");
  const end = 9 + helloLength;
  if (!need(0, end)) return { status: "need" };

  let at = 9 + 2 + 32; // legacy_version + random
  if (!need(at, 1)) return no("truncated");
  at += 1 + buffer[at]; // session_id
  if (at > end) return no("truncated");
  if (!need(at, 2)) return no("truncated");
  at += 2 + buffer.readUInt16BE(at); // cipher_suites
  if (at > end) return no("truncated");
  if (!need(at, 1)) return no("truncated");
  at += 1 + buffer[at]; // compression_methods
  if (at > end) return no("truncated");
  if (!need(at, 2)) return no("truncated");
  // The declared extension block must fit inside the ClientHello. Without this
  // clamp a body that lies about its own length reaches past the available
  // bytes and throws out of a socket handler, which takes the whole proxy down.
  const extensionsEnd = at + 2 + buffer.readUInt16BE(at);
  if (extensionsEnd > end) return no("extensions-overrun");
  at += 2;

  // Every extension is scanned, not just up to server_name. Returning as soon as
  // the SNI is found would miss an encrypted_client_hello extension that follows
  // it, and ECH is the one extension that can hide the real destination from this
  // check.
  let sni = null;
  while (at + 4 <= extensionsEnd) {
    const type = buffer.readUInt16BE(at);
    const length = buffer.readUInt16BE(at + 2);
    const body = at + 4;
    if (body + length > extensionsEnd) return no("extension-overrun");
    if (type === 0x0000) {
      if (length < 5) return no("sni-malformed");
      const nameType = buffer[body + 2];
      const nameLength = buffer.readUInt16BE(body + 3);
      if (
        nameType !== 0 ||
        nameLength === 0 ||
        body + 5 + nameLength > body + length
      ) {
        return no("sni-malformed");
      }
      if (sni === null) {
        sni = buffer.toString("latin1", body + 5, body + 5 + nameLength);
      }
    } else if (type === 0xfe0d) {
      // Encrypted ClientHello. The outer server_name becomes a front for a name
      // inside the encrypted payload, which this proxy cannot read, so the SNI it
      // just checked would say nothing about where the client is actually going.
      // Refuse rather than admit a destination it cannot name.
      return no("ech");
    }
    at = body + length;
  }
  return { status: "ok", sni };
};

// The model gateway. The guest's model client points its provider at
// http://host.lima.internal:3130/model, a listener of its own rather than a path
// on the CONNECT proxy. The real key is added here, in the one host process that
// has it. The listener is not opened unless the vault key, the guest's token and
// an upstream are all present. The upstream is whatever provider the operator
// configured; nothing here assumes a vendor or a URL.
const modelPrefix = "/model";
const modelRoutes = new Map([
  ["GET /models", "/models"],
  ["POST /chat/completions", "/chat/completions"],
]);

// Joining a route path onto the upstream has to keep the upstream's own path
// prefix. `new URL("/chat/completions", base)` treats an absolute path as
// replacing the base path, so `--model-upstream https://api.example.com/v1` - the
// documented form for a provider that is not served from the bare host - silently
// dropped the /v1 and asked the provider's root for /chat/completions. A provider
// whose API sits under a prefix answered 404 while a bare-host provider worked,
// which made the failure look provider-specific.
const joinUpstream = (base, routePath) => {
  const upstream = new URL(base);
  const target = new URL(upstream.origin);
  target.pathname = `${upstream.pathname.replace(/\/$/, "")}${routePath}`;
  return target;
};
// RFC 7230 hop-by-hop headers, meaningful to one connection only, so never
// forwarded. `host` is deliberately not here: every route sets it from the
// target, so a guest cannot choose which virtual host an allowlisted address
// serves. Forwarding the guest's Host let a request to an allowlisted host be
// answered by any other site sharing its CDN address.
const hopByHop = new Set([
  "connection",
  "keep-alive",
  "proxy-authenticate",
  "proxy-authorization",
  "proxy-connection",
  "te",
  "trailer",
  "transfer-encoding",
  "upgrade",
]);

const stripHopByHop = (headers) => {
  const out = { ...headers };
  if (typeof out.connection === "string") {
    for (const name of out.connection.split(","))
      delete out[name.trim().toLowerCase()];
  }
  for (const name of hopByHop) delete out[name];
  return out;
};

const isModelRequest = (url) =>
  url === modelPrefix ||
  url.startsWith(`${modelPrefix}/`) ||
  url.startsWith(`${modelPrefix}?`);

// tokenMatches reports which token the request presented, or null. The caller
// needs the token itself, not just a yes: the rate limit is per token, so two
// clients on one gateway must not share a budget.
const matchedToken = (header) => {
  if (typeof header !== "string" || !header.startsWith("Bearer ")) return null;
  const given = Buffer.from(header.slice("Bearer ".length));
  for (const token of modelTokens) {
    const expected = Buffer.from(token);
    if (
      given.length === expected.length &&
      crypto.timingSafeEqual(given, expected)
    )
      return token;
  }
  return null;
};

const replyJson = (response, status, payload) => {
  response.writeHead(status, { "content-type": "application/json" });
  response.end(JSON.stringify(payload));
};

// The gateway's bounds. The guest's model token is world-readable inside the VM by
// design, so it cannot be what limits abuse: a runaway agent that loops on the model
// would spend the operator's quota until something stops it. These are deliberately
// crude and set well above a normal coding session.
const modelLimits = {
  // A single request body. Prompts with images are the large case.
  maxBodyBytes: 32 * 1024 * 1024,
  // Requests per rolling minute for the one guest token.
  requestsPerMinute: 120,
};
const modelUsage = new Map(); // token -> { windowStart, count }

// overRateLimit counts this request against the token's minute and reports whether the
// budget is spent. A request that is refused still counts: otherwise a client that
// keeps hammering would never advance the window it is waiting on.
const overRateLimit = (token) => {
  const now = Date.now();
  const usage = modelUsage.get(token);
  if (!usage || now - usage.windowStart >= 60_000) {
    modelUsage.set(token, { windowStart: now, count: 1 });
    return false;
  }
  usage.count += 1;
  return usage.count > modelLimits.requestsPerMinute;
};

const handleModel = (request, response) => {
  const from = request.socket.remoteAddress;
  const route = new URL(request.url, "http://crew-model");
  const path = route.pathname.slice(modelPrefix.length);
  const label = `${request.method} ${path}`;

  if (!modelReady) {
    log("DENY", `model-disabled ${label}`, from);
    replyJson(response, 503, { error: "model gateway is disabled" });
    return;
  }
  const token = matchedToken(request.headers.authorization);
  if (!token) {
    log("DENY", `model-auth ${label}`, from);
    replyJson(response, 401, { error: "unauthorized" });
    return;
  }
  if (overRateLimit(token)) {
    log("DENY", `model-rate ${label}`, from);
    response.writeHead(429, {
      "content-type": "application/json",
      "retry-after": "60",
    });
    response.end(JSON.stringify({ error: "rate limited" }));
    return;
  }
  const declared = Number(request.headers["content-length"] ?? 0);
  if (Number.isFinite(declared) && declared > modelLimits.maxBodyBytes) {
    log("DENY", `model-size ${label} ${declared}`, from);
    replyJson(response, 413, { error: "request too large" });
    return;
  }
  const upstreamPath = modelRoutes.get(label);
  if (!upstreamPath) {
    log("DENY", `model-path ${label}`, from);
    replyJson(response, 404, { error: "not found" });
    return;
  }

  const target = joinUpstream(modelUpstream, upstreamPath);
  const headers = stripHopByHop(request.headers);
  headers.host = target.host;
  headers.authorization = `Bearer ${modelKey}`;

  const upstream = https.request(
    target,
    { method: request.method, headers },
    (upstreamResponse) => {
      const responseHeaders = { ...upstreamResponse.headers };
      const responseHopByHop = [
        "connection",
        "keep-alive",
        "proxy-authenticate",
        "te",
        "trailer",
        "transfer-encoding",
        "upgrade",
      ];
      for (const name of responseHopByHop) delete responseHeaders[name];
      response.writeHead(upstreamResponse.statusCode, responseHeaders);
      upstreamResponse.pipe(response);
    },
  );
  upstream.setTimeout(15 * 60 * 1000, () =>
    upstream.destroy(new Error("upstream timeout")),
  );
  upstream.on("error", () => {
    if (response.headersSent) response.destroy();
    else replyJson(response, 502, { error: "model upstream failed" });
  });
  // Content-Length can lie or be absent (chunked), so the body is counted as it
  // streams and the request is cut off at the same bound. Left unchecked, one upload
  // of any size would be buffered and forwarded on the operator's quota.
  let received = 0;
  request.on("data", (chunk) => {
    received += chunk.length;
    if (received > modelLimits.maxBodyBytes) {
      log("DENY", `model-size ${label} streaming`, from);
      request.destroy();
      if (!response.headersSent) {
        replyJson(response, 413, { error: "request too large" });
      } else {
        response.destroy();
      }
    }
  });
  request.pipe(upstream);
  response.on("close", () => {
    if (!upstream.destroyed) upstream.destroy();
  });
  log("ALLOW", `model ${label}`, from);
};

// A request whose destination is already connected goes through an agent of its own
// with createConnection handing back that socket, so the HTTP client never resolves
// the name. The agent is per request and keep-alive is off, so nothing is pooled: a
// pooled socket keyed on host and port would let one destination's connection answer
// a request meant for another.
const agentFor = (socket) => {
  const agent = new http.Agent({ keepAlive: false, maxSockets: 1 });
  agent.createConnection = () => socket;
  return agent;
};

// handleEgress is the plain-HTTP route. Async because the destination has to be
// resolved and checked before anything connects.
const handleEgress = async (req, res) => {
  const from = req.socket.remoteAddress;
  let target;
  try {
    target = new URL(req.url);
  } catch {
    res.writeHead(400).end();
    return;
  }

  const targetPort = Number(target.port || 80);
  if (
    target.protocol !== "http:" ||
    !isAllowedHost(target.hostname) ||
    !isAllowedPort(targetPort)
  ) {
    log("DENY", `${target.hostname}:${targetPort}`, from);
    res.writeHead(403).end();
    return;
  }

  const resolved = await resolveAllowed(target.hostname);
  if (!resolved.addresses) {
    log("DENY", `${target.hostname}:${targetPort} ${resolved.reason}`, from);
    res.writeHead(403).end();
    return;
  }

  // Host comes from the target, never from the guest. This route is the only
  // place a plain-HTTP request can be retargeted at a different virtual host on
  // the same CDN address, so the guest's value must not survive. The connection
  // goes to the address that was checked, while the Host header keeps the name.
  const headers = stripHopByHop(req.headers);
  headers.host = target.host;

  // The same connect rule as the tunnel: every address was checked, and the first
  // one that answers is the one the request goes to. The request is then handed a
  // socket that is already connected to a checked address, so it never asks the
  // resolver for the name a second time either.
  let connected;
  try {
    connected = await connectAllowed(resolved.addresses, targetPort);
  } catch (error) {
    log(
      "DENY",
      `${target.hostname}:${targetPort} connect-failed ${error.code ?? error.message}`,
      from,
    );
    res.writeHead(502).end();
    return;
  }
  log(
    "ALLOW",
    `${target.hostname}:${targetPort} -> ${connected.remoteAddress}`,
    from,
  );
  const upstream = http.request(
    {
      port: targetPort,
      method: req.method,
      path: `${target.pathname}${target.search}`,
      headers,
      agent: agentFor(connected),
    },
    (upstreamResponse) => {
      res.writeHead(upstreamResponse.statusCode, upstreamResponse.headers);
      upstreamResponse.pipe(res);
    },
  );
  upstream.on("error", () => {
    if (res.headersSent) res.destroy();
    else res.writeHead(502).end();
  });
  req.pipe(upstream);
};

const server = http.createServer((req, res) => {
  // The request has arrived, so the connection has said something coherent: the
  // header deadline no longer applies to it, and the request itself is bounded by
  // the upstream and by Node's own request timeout.
  armDeadline(req.socket, 0);
  // A rejection inside an async handler would otherwise be unhandled and take the
  // proxy down, which is a denial of service for every other tunnel.
  handleEgress(req, res).catch(() => {
    if (res.headersSent) res.destroy();
    else res.writeHead(502).end();
  });
});

// The connection cap and the header deadline sit at accept, before anything is
// forwarded, so a client that never names a destination is refused or dropped
// without touching a host socket.
let openConnections = 0;
server.on("connection", (socket) => {
  const from = socket.remoteAddress;
  if (openConnections >= maxConnections) {
    log("DENY", `connections ${maxConnections} reached`, from);
    socket.destroy();
    return;
  }
  openConnections += 1;
  socket.on("close", () => {
    openConnections -= 1;
  });
  socket.on("timeout", () => {
    const action = socket.deadline;
    socket.deadline = null;
    if (action) action();
  });
  // A connection that sends no request line at all is the CONNECT-with-no-
  // ClientHello abuse one step earlier. Whichever handler takes the socket over
  // replaces this with the deadline that fits: the CONNECT route re-arms it for the
  // ClientHello, and the plain-HTTP route clears it.
  armDeadline(socket, handshakeDeadline, () => {
    log("DENY", "header-timeout no-request", from);
    socket.destroy();
  });
});

// The gateway listens on its own port, so a request here can only be the model
// route. Anything else is refused rather than treated as a proxied request: this
// listener sits on the model key and must not become a second egress door.
const modelServer = http.createServer((req, res) => {
  if (isModelRequest(req.url)) {
    handleModel(req, res);
    return;
  }
  log("DENY", `model-path ${req.method} ${req.url}`, req.socket.remoteAddress);
  replyJson(res, 404, { error: "not found" });
});

// tunnel: hand an already-validated first flight to the upstream and splice.
const tunnel = async (target, socket, firstFlight, sni, from, addresses) => {
  let upstream;
  try {
    upstream = await connectAllowed(addresses, target.port);
  } catch (error) {
    log(
      "DENY",
      `tls ${target.hostname}:${target.port} connect-failed ${error.code ?? error.message}`,
      from,
    );
    socket.destroy();
    return;
  }
  // The client can give up while the upstream was being connected, and a socket that
  // is already gone never emits the close that would tear the upstream down.
  if (socket.destroyed) {
    upstream.destroy();
    return;
  }
  log(
    "ALLOW",
    `${target.hostname}:${target.port} -> ${upstream.remoteAddress} sni=${sni}`,
    from,
  );
  upstream.write(firstFlight);
  upstream.pipe(socket);
  // pipe() resumes the socket, releasing anything that arrived while the
  // handshake was being read and the tunnel was still being opened.
  socket.pipe(upstream);
  upstream.on("error", () => socket.destroy());
  upstream.on("close", () => socket.destroy());
  socket.on("close", () => upstream.destroy());
  // Activity in either direction resets a socket timeout, so this fires only on a
  // tunnel that has been silent both ways for the whole idle window.
  armDeadline(socket, idleTimeout, () => {
    log("DENY", `tls ${target.hostname}:${target.port} idle-timeout`, from);
    socket.destroy();
    upstream.destroy();
  });
};

server.on("connect", async (req, socket, head) => {
  const from = req.socket.remoteAddress;
  socket.on("error", () => socket.destroy());
  const target = splitTarget(req.url);
  // CONNECT is TLS only. A tunnel to port 80 would carry plain HTTP, whose Host
  // header is the very thing this route cannot see, so it would reopen the
  // retargeting hole the SNI check below closes. Plain HTTP has its own route,
  // which rewrites Host from the target.
  if (!target || target.port !== 443 || !isAllowedHost(target.hostname)) {
    deny(socket, "DENY", req.url, from);
    return;
  }
  const label = `${target.hostname}:${target.port}`;
  const expected = target.hostname.toLowerCase().replace(/\.$/, "");

  // Resolve and check before the tunnel is announced, so a name pointing at the
  // host's own loopback is refused without a byte reaching it. The address checked
  // here is the address the tunnel later connects to: the SNI check and this one
  // cannot disagree about which host they describe.
  let resolved;
  try {
    resolved = await resolveAllowed(target.hostname);
  } catch {
    resolved = { reason: "resolve-failed" };
  }
  if (!resolved.addresses) {
    deny(socket, "DENY", `${label} ${resolved.reason}`, from);
    return;
  }

  // The client will not send its ClientHello until the tunnel is established, so
  // the 200 has to come first. Nothing is forwarded upstream until the name in
  // that handshake is known to match the name that was allowed, so a mismatched
  // tunnel is refused before a single byte of it reaches the peer.
  socket.write("HTTP/1.1 200 Connection Established\r\n\r\n");

  let buffered = Buffer.from(head);
  let decided = false;

  const refuse = (reason) => {
    if (decided) return;
    decided = true;
    socket.removeListener("data", onData);
    log("DENY", `tls ${label} ${reason}`, from);
    socket.destroy();
  };

  // The client will not send its ClientHello until the tunnel is established, and a
  // tunnel that is established and then silent is the cheapest way to hold a host
  // socket, so the wait for the handshake gets its own deadline.
  armDeadline(socket, handshakeDeadline, () => refuse("handshake-timeout"));

  const onData = (chunk) => {
    if (decided) return;
    if (chunk.length > 0) buffered = Buffer.concat([buffered, chunk]);
    if (buffered.length > 65536) return refuse("hello-too-large");
    let hello;
    try {
      hello = parseClientHelloSni(buffered);
    } catch {
      // A malformed flight must cost one tunnel, never the process.
      return refuse("malformed");
    }
    if (hello.status === "need") return;
    if (hello.status === "no") return refuse(hello.reason);
    if (!hello.sni) return refuse("no-sni");
    const named = hello.sni.toLowerCase().replace(/\.$/, "");
    if (named !== expected) return refuse(`sni-mismatch ${named}`);
    decided = true;
    // The handshake is in hand, so the wait is now the connect itself, which
    // connectAllowed bounds per address. The tunnel arms the idle deadline once it
    // is spliced.
    armDeadline(socket, 0);
    // Pause before detaching the listener: a flowing stream with no `data`
    // handler discards what arrives, so anything the client sent after the
    // ClientHello would be lost. Paused, those bytes stay buffered and pipe()
    // resumes the stream into the upstream.
    socket.pause();
    socket.removeListener("data", onData);
    tunnel(target, socket, buffered, named, from, resolved.addresses);
  };

  socket.on("data", onData);
  onData(Buffer.alloc(0));
});

// --selftest: prove the ClientHello parser without a network or a VM. The
// handshake is built here byte by byte, so a wrong offset or a missed bounds
// check fails the build rather than a live tunnel.
if (selftest) {
  const clientHello = (sni, { split = false, ech = false } = {}) => {
    const name = sni ? Buffer.from(sni, "latin1") : Buffer.alloc(0);
    const sniBody = sni
      ? Buffer.concat([
          Buffer.from([0x00, 0x00]), // server_name list length, patched below
          Buffer.from([0x00]), // host_name
          Buffer.from([(name.length >> 8) & 0xff, name.length & 0xff]),
          name,
        ])
      : Buffer.alloc(0);
    if (sni) sniBody.writeUInt16BE(sniBody.length - 2, 0);
    // An encrypted_client_hello extension, appended after server_name so the case
    // also proves the parser scans past the SNI rather than returning at it.
    const echExtension = ech
      ? Buffer.concat([
          Buffer.from([0xfe, 0x0d, 0x00, 0x04]),
          Buffer.from([0x01, 0x02, 0x03, 0x04]),
        ])
      : Buffer.alloc(0);
    const extensions = Buffer.concat([
      sni
        ? Buffer.concat([
            Buffer.from([
              0x00,
              0x00,
              (sniBody.length >> 8) & 0xff,
              sniBody.length & 0xff,
            ]),
            sniBody,
          ])
        : Buffer.alloc(0),
      echExtension,
    ]);
    const body = Buffer.concat([
      Buffer.from([0x03, 0x03]), // legacy_version
      Buffer.alloc(32, 0x11), // random
      Buffer.from([0x00]), // session_id length
      Buffer.from([0x00, 0x02, 0x13, 0x01]), // cipher_suites
      Buffer.from([0x01, 0x00]), // compression_methods
      Buffer.from([(extensions.length >> 8) & 0xff, extensions.length & 0xff]),
      extensions,
    ]);
    const hello = Buffer.concat([
      Buffer.from([
        0x01,
        (body.length >> 16) & 0xff,
        (body.length >> 8) & 0xff,
        body.length & 0xff,
      ]),
      body,
    ]);
    const record = Buffer.concat([
      Buffer.from([
        0x16,
        0x03,
        0x01,
        (hello.length >> 8) & 0xff,
        hello.length & 0xff,
      ]),
      hello,
    ]);
    return split ? record.subarray(0, 20) : record;
  };

  const lyingExtensions = Buffer.from(clientHello(null));
  lyingExtensions.writeUInt16BE(0xffff, lyingExtensions.length - 2);

  const cases = [
    [
      "a named host",
      clientHello("registry.npmjs.org"),
      { status: "ok", sni: "registry.npmjs.org" },
    ],
    ["no server_name", clientHello(null), { status: "ok", sni: null }],
    [
      "a partial record",
      clientHello("a.example").subarray(0, 30),
      { status: "need" },
    ],
    [
      "a split record",
      clientHello("a.example", { split: true }),
      { status: "need" },
    ],
    [
      "plain http",
      Buffer.from("GET / HTTP/1.1\r\n"),
      { status: "no", reason: "not-tls" },
    ],
    [
      "a truncated hello",
      clientHello("a.example").subarray(0, 12),
      { status: "need" },
    ],
    [
      "an extension block past the end",
      lyingExtensions,
      { status: "no", reason: "extensions-overrun" },
    ],
    [
      "an encrypted ClientHello",
      clientHello("registry.npmjs.org", { ech: true }),
      { status: "no", reason: "ech" },
    ],
  ];
  let ok = true;
  for (const [label, input, want] of cases) {
    const got = parseClientHelloSni(input);
    const match =
      got.status === want.status &&
      (want.sni === undefined || got.sni === want.sni) &&
      (want.reason === undefined || got.reason === want.reason);
    if (!match) ok = false;
    console.error(
      `selftest: ${match ? "ok  " : "FAIL"} ${label} -> ${JSON.stringify(got)}`,
    );
  }
  // The block list, on every spelling of a blocked address and on the addresses
  // that must stay allowed. Each case is an address this check has to answer, not a
  // spelling it happens to recognize: the mapped and hex forms below are the same
  // destination as the loopback above them.
  const addressCases = [
    ["loopback v4", "127.0.0.1", true],
    ["loopback v6", "::1", true],
    ["loopback v4 as a mapped address", "::ffff:127.0.0.1", true],
    ["loopback v4 as a mapped hex address", "::ffff:7f00:1", true],
    ["loopback v6 written out in full", "0:0:0:0:0:0:0:1", true],
    ["loopback through NAT64", "64:ff9b::7f00:1", true],
    ["loopback through 6to4", "2002:7f00:1::", true],
    ["unspecified v4", "0.0.0.0", true],
    ["unspecified v6", "::", true],
    ["link-local and cloud metadata", "169.254.169.254", true],
    [
      "the metadata address as a mapped address",
      "::ffff:169.254.169.254",
      true,
    ],
    ["a private v4 range", "10.0.0.1", true],
    ["a private v4 range", "172.20.0.1", true],
    ["a private v4 range", "192.168.1.1", true],
    ["carrier-grade NAT", "100.64.0.1", true],
    ["a private v6 range", "fd00::1", true],
    ["link-local v6", "fe80::1", true],
    ["benchmarking space", "198.18.0.1", true],
    ["multicast", "224.0.0.1", true],
    ["a string that is not an address", "not-an-address", true],
    ["a public address", "93.184.216.34", false],
    ["a public address", "1.1.1.1", false],
    ["a public v6 address", "2606:4700:4700::1111", false],
    ["a public address as a mapped address", "::ffff:93.184.216.34", false],
  ];
  for (const [label, address, blocked] of addressCases) {
    const got = isBlockedAddress(address);
    const match = got === blocked;
    if (!match) ok = false;
    console.error(
      `selftest: ${match ? "ok  " : "FAIL"} ${label} -> blocked=${got}`,
    );
  }
  const localhost = await resolveAllowed("localhost");
  const localhostRefused =
    !localhost.addresses && /^blocked-address /.test(localhost.reason ?? "");
  if (!localhostRefused) ok = false;
  console.error(
    `selftest: ${localhostRefused ? "ok  " : "FAIL"} a name that resolves to loopback -> ${JSON.stringify(localhost)}`,
  );
  const literalLoopback = await resolveAllowed("127.0.0.1");
  const literalRefused = !literalLoopback.addresses;
  if (!literalRefused) ok = false;
  console.error(
    `selftest: ${literalRefused ? "ok  " : "FAIL"} a literal loopback address -> ${JSON.stringify(literalLoopback)}`,
  );

  // The connect falls back across the checked answers in resolver order. The
  // connector here is faked, so this needs no network and no routing table: what it
  // asserts is that an unreachable first answer does not end the attempt, that the
  // next answer is tried, and that the socket handed back is the one that answered.
  const attempted = [];
  const fakeConnect = (port, address) => {
    attempted.push(address);
    const socket = new net.Socket();
    socket.selftestAddress = address;
    // The first answer is a public address that does not answer, the second is a
    // public address that does: both pass the block list, so only reachability
    // separates them.
    setImmediate(() => {
      if (address === "93.184.216.34") {
        socket.emit(
          "error",
          Object.assign(new Error("unreachable"), {
            code: "EHOSTUNREACH",
          }),
        );
      } else {
        socket.emit("connect");
      }
    });
    return socket;
  };
  let fellBack = false;
  let fellBackTo = null;
  try {
    const reached = await connectAllowed(
      ["93.184.216.34", "1.1.1.1"],
      443,
      fakeConnect,
    );
    fellBackTo = reached.selftestAddress;
    fellBack = fellBackTo === "1.1.1.1";
    reached.destroy();
  } catch {
    fellBack = false;
  }
  const triedInOrder =
    attempted.join(",") === "93.184.216.34,1.1.1.1"
      ? " in order"
      : " out of order";
  if (!fellBack) ok = false;
  console.error(
    `selftest: ${fellBack ? "ok  " : "FAIL"} an unreachable first answer falls through to the next -> ${fellBackTo}${triedInOrder}`,
  );
  const noneAnswer = await connectAllowed(["93.184.216.34"], 443, fakeConnect)
    .then(() => false)
    .catch(() => true);
  if (!noneAnswer) ok = false;
  console.error(
    `selftest: ${noneAnswer ? "ok  " : "FAIL"} no answer at all fails the connect`,
  );

  process.exit(ok ? 0 : 1);
}

server.listen(port, "127.0.0.1", () => {
  console.error(
    `crew-proxy: egress listening on 127.0.0.1:${port} with ${rules.length} allowed hosts`,
  );
});

if (modelReady) {
  modelServer.on("error", (error) => {
    console.error(
      `crew-proxy: model gateway could not listen on 127.0.0.1:${modelPort}: ${error.message}`,
    );
    process.exit(1);
  });
  modelServer.listen(modelPort, "127.0.0.1", () => {
    console.error(
      `crew-proxy: model gateway ${modelName} listening on 127.0.0.1:${modelPort} -> ${modelUpstream}`,
    );
  });
}

for (const signal of ["SIGTERM", "SIGINT"]) {
  process.on(signal, () => {
    server.close();
    if (modelServer.listening) modelServer.close();
    process.exit(0);
  });
}
