# Network and sandbox behavior

How an embedder's `runtime.Config` applies to scripts. See the sandboxing example in the
[README](../README.md#sandboxing).

Workers and `module.register` loader realms created by an instance inherit that
instance's configuration, and are stopped when it is disposed. Instances do not share
configuration, so one process can host parents with different sandboxes.

## Defaults

A nil network field is closed, as a host is to a process that may not use the network:

- A nil `SocketFactory` is `NewNoOpSocketFactory()`. Connecting, listening and binding fail
  with `EPERM`, with Node's messages, such as `connect EPERM 127.0.0.1:80 - Local (0.0.0.0:0)`.
- A nil `DNSResolver` is `NewNoOpResolver()`. `localhost` resolves, other names fail with
  `ENOTFOUND`, and `dns.resolve*` fails with `ECONNREFUSED`, as when no DNS server can be
  reached.
- A nil `HTTPClient` makes `fetch` fail the same way: `ENOTFOUND` for a name the resolver
  doesn't resolve, then `EPERM` for the connection. `http.request` and `https.request` connect
  through `SocketFactory`, as with the real client.

Set the fields to grant access. The `orbital` CLI sets the real implementations.

## Network modules

`node:net`, `node:tls`, `node:http`, `node:https`, `node:http2` and `node:dgram` connect through the same injected controls:

- `Config.DNSResolver` resolves the name. `Config.SocketFactory` then connects to the
  resolved IP, so a check on that IP applies to the real destination and DNS cannot
  change it afterwards.
- `FilteredSocketFactory` evaluates the requested name and the resolved IP together. A
  custom `NetworkPolicy` can do the same by implementing `ResolvedAddressPolicy`;
  otherwise both must be allowed. A custom socket that decides by hostname can implement
  `ResolvedTCPSocket` or `ResolvedUDPSocket`; otherwise it receives only the IP.
- An address from a script's `lookup` option is checked as an address. The name it answered
  for is not trusted, so it cannot borrow an allowed name.

## HTTP clients

`http.request` and `https.request` open their own connections when `Config.HTTPClient` is
unset, or is a `FilteredHTTPClient` over the real client using the same built-in policy
object as a `FilteredSocketFactory`. Any other `HTTPClient` is your own and sees every
request as a whole: bodies are buffered, and `CONNECT`, upgrades, other protocol switches and
the `createConnection` option fail with `ERR_HTTP_TRANSPORT_UNAVAILABLE` rather than opening a
connection around it. `fetch` always uses `Config.HTTPClient`.

An `HTTPClient` governs HTTP only. `node:net` and `node:tls` use `SocketFactory`, so a script
can still reach anything the socket factory allows and speak HTTP itself. To restrict a
script's network access, restrict both.

`http2.connect` cannot use an `HTTPClient`. If you inject one but leave `SocketFactory` as
real sockets, it fails with `ERR_HTTP2_TRANSPORT_UNAVAILABLE` rather than connecting around
your restrictions.

## TLS

Certificates are verified as Node does: the chain, then the hostname. A failure closes the
connection with Node's error code, such as `DEPTH_ZERO_SELF_SIGNED_CERT` or
`ERR_TLS_CERT_ALTNAME_INVALID`.

- As in Node, scripts may change or skip this with `rejectUnauthorized`, `ca`,
  `checkServerIdentity` or `NODE_TLS_REJECT_UNAUTHORIZED`. Set `Config.ClientTLSConfig`
  (`&tls.Config{}` for the system roots) to make your TLS configuration authoritative for
  `node:tls`, `node:https` and `node:http2`.
- Without `Config.ClientTLSConfig`, hostnames are checked with Node's
  `tls.checkServerIdentity` rules. With it, they are checked as `crypto/tls` does, against
  its `ServerName` if set.
- `VerifyPeerCertificate` and `VerifyConnection` in `Config.ClientTLSConfig` behave as they do
  in `crypto/tls`: they run after verification and receive its verified chains, and there are
  no chains if you set `InsecureSkipVerify`. `VerifyPeerCertificate` is not called on
  resumed connections.
- TLS runs on top of a socket from `SocketFactory`. `SocketFactory.CreateTLSSocket` is no
  longer called by these modules.
- `tls.createServer` and `https.createServer` are real TLS servers. Scripts supply their own
  keys, and listening is subject to the socket policy as usual.

## DNS

`dns.lookup` and `dns.resolve*` use `Config.DNSResolver`. Querying a server directly, which
`dns.resolveSoa`, `resolveCaa`, `resolveNaptr`, `resolvePtr`, `resolveAny` and TTLs need, is
available with the real resolver or one implementing `RecordResolver`, and otherwise fails
with `ENOTIMP`.

A script's `dns.setServers` choice is only honored with the real resolver and real sockets.
Under any other configuration it is recorded but not used, because a query to a server of
the script's choosing would be traffic your controls never saw.

## Unix domain sockets

Unix sockets reach local services through the filesystem, and a network policy knows nothing
about them. They work only with `RealSocketFactory` itself and an unrestricted filesystem,
and otherwise fail with `EACCES`. A type that embeds `RealSocketFactory` does not inherit
them. A custom factory can offer them by implementing `UnixSocketFactory`.

## File descriptors

Scripts can use descriptors the process already has, as Node allows: `server.listen({ fd })`
on a listening socket, as with systemd socket activation, and `new net.Socket({ fd })` on a
connected socket or a pipe. An embedder decides which: with nothing set, every descriptor is
refused. Call `AllowInheritedDescriptors(fds...)` on a `RealSocketFactory` for specific ones,
or `AllowAllInheritedDescriptors()` for all of them, as the `orbital` CLI does outside
`--sandbox`. A custom factory can implement `InheritedListenerFactory` and
`InheritedSocketFactory`.

`FilteredSocketFactory` passes them through and holds them to its policy: a listening
socket's address and the connections it accepts are checked as for any server, and a
connected socket's peer as for a connection to it. Anything it can't check that way, such
as a pipe or a Unix socket, is refused.

## Open sockets

`Config.MaxOpenSockets` caps how many sockets scripts have open at once, across the runtime and
the workers and loader realms it starts. It counts TCP connections and listeners, including the
connections under TLS, HTTP and HTTP/2, UDP sockets once they bind, and requests in flight through
`HTTPClient`, including `fetch`. A socket or listener a script makes from an inherited descriptor
counts too, since Orbital duplicates the descriptor for each one. 0, the default, allows none; a negative value means no limit beyond the OS's.

Going over the cap gives the error Node gives at the OS's descriptor limit: `net.connect`,
`http.request` and `fetch` fail with `open EMFILE`, `listen` with
`listen EMFILE: too many open files`, a UDP bind with `bind EMFILE`, and `http2.connect` with
`connect EMFILE`. A connection a server accepts over the cap is closed without reaching the
script, as libuv drops one it accepts at the limit.

A `fetch` response whose body is never read or cancelled keeps its place until the runtime is
disposed. If you reuse a runtime, call `Runtime.CancelOpenFetches()` between runs: it cancels
every fetch still open, in the runtime's workers too, and returns how many there were. Sockets,
timers and files stay open, and new fetches work. Reading a cancelled body later rejects with a
`TypeError`.
