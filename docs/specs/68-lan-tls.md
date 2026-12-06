# LAN TLS: Encrypt the Local Network Mode

## The claim

The `local` tunnel provider gives out `http://<lan-ip>:7655`. Every byte goes
over the LAN in clear text: the pairing token, the bearer JWTs, transcripts,
terminal output and file contents. Any device on the same Wi-Fi can read them.
A device that can change packets can also take over a session.

This spec makes the `local` provider serve HTTPS. The daemon makes its own
certificate. The pairing QR carries a pin of the certificate's public key. The
clients trust that pin and nothing else.

Go 1.24 and later offer the hybrid `X25519MLKEM768` key exchange by default.
We keep the Go defaults. So the LAN key exchange is also post-quantum.

**Scope:** `internal/lantls` (new), `internal/tunnel` (`LocalTunnel` only),
`internal/server`, `internal/daemon`, `internal/tui`, `desktop/src/main`,
`mobile/lib`. One new desktop dependency: `undici`. No new Go or Flutter
dependency. The `webview_flutter` floor moves to 4.13, the first version with
`onSslAuthError`.

## Where we are

| Area | Today | Result |
|---|---|---|
| URL | `LocalTunnel.Start` returns `http://<ip>:<port>` (`cloudflare.go`). | No encryption on the LAN. |
| Listener | `PublicServer.ListenAndServe` is plain HTTP. | Nothing to encrypt with. |
| Pairing link | `helios://pair?url=…&token=…` | No way to send a trust anchor to the client. |
| TUI | "Local Network (no HTTPS)" | The user knows, but cannot fix it. |

## Threat model

- **In scope:** a passive listener on the LAN, and an active attacker on the
  LAN (ARP spoofing, a rogue access point). The attacker can read, drop and
  change packets.
- **Trust anchor:** the pairing QR. The user scans it from the machine's own
  screen. An attacker on the LAN cannot change it. The QR already carries the
  pairing token, so it is already the secret that pairing trusts.
- **Out of scope:** an attacker who can read `~/.helios` on the machine. That
  attacker has the device database and the session data already.
- **Harvest now, decrypt later:** the hybrid ML-KEM key exchange protects
  recorded traffic against a future quantum computer. The certificate
  signature is ECDSA P-256. A quantum attacker would need to forge it during
  the handshake, not later. That is an accepted risk.

## Phase 1: The daemon

### 1.1 The certificate

Package `internal/lantls` owns the key and the certificate. They live in
`~/.helios/tls/`:

| File | Content | Mode |
|---|---|---|
| `key.pem` | ECDSA P-256 private key, PKCS#8 | `0600` |
| `cert.pem` | Self-signed X.509 certificate | `0600` |

The directory is `0700`. The daemon makes the key once. It never replaces a
valid key.

The certificate has these properties:

- Subject CN `helios`. `IsCA` false.
- SANs: `localhost`, the hostname, `<hostname>.local`, `127.0.0.1`, `::1`,
  and each non-loopback interface address.
- Valid from one hour ago for ten years.
- Key usage: digital signature. Extended key usage: server auth.

The daemon makes a new certificate in these cases:

- `cert.pem` is missing, or it does not parse.
- The certificate does not match `key.pem`.
- The certificate expires in less than 30 days.
- The SANs do not include the current LAN IP.

A new certificate always uses the **same key**. The clients pin the key, not
the certificate. So a new IP address does not break a paired client.

A key that is missing or does not parse makes a new key. Then the pin changes,
and each client must pair again. This is correct: the old pin is no longer
true.

### 1.2 The pin

The pin is the SHA-256 of the certificate's DER `SubjectPublicKeyInfo`. Its
text form is `sha256/<standard base64>`, the same form as HPKP and OkHttp.
Example: `sha256/n4bQgYhMfWWaL+qgxVrQFaO/TxsrC4Is0V1sFbDwCgg=`.

### 1.3 The listener

The public listener looks at the first byte of each connection:

| First byte | Peer | Action |
|---|---|---|
| `0x16` (TLS handshake) | any | Serve HTTPS. |
| other | loopback | Serve plain HTTP, as today. |
| other | not loopback | Send `426 Upgrade Required` with a JSON body that says "pair again", then close. |

Plain HTTP from loopback stays for two reasons:

1. The desktop app pairs with the daemon on its own machine through
   `http://127.0.0.1:7655`. Loopback traffic does not cross the network.
2. A user can switch from `local` to another provider at run time. Those
   providers connect to `127.0.0.1:7655` with plain HTTP.

The `426` answer tells an old client why it fails. It does not send any data.

The TLS settings:

- `MinVersion: tls.VersionTLS13`. ML-KEM exists only in TLS 1.3. All current
  clients support TLS 1.3.
- `CurvePreferences` is not set. Go offers `X25519MLKEM768` first.
- `NextProtos: ["http/1.1"]`. The terminal and desktop WebSockets hijack the
  connection. HTTP/2 cannot do that.
- `GetCertificate` reads the current certificate. A certificate that the
  daemon makes at run time takes effect on the next handshake.

### 1.4 When TLS is on

The daemon turns TLS on at startup when the configured provider is `local`.
This is the same rule that binds the public server to `0.0.0.0`
(`ResolvePublicBind`).

A switch to `local` at run time on a daemon without TLS gives an `http://` URL
and `restart_required`, as today. After the restart, TLS is on.

### 1.5 The URL and the pairing link

`LocalTunnel` asks the certificate store to cover the current IP. Then it
returns `https://<lan-ip>:<port>`. The tunnel status has a new field,
`tls_pin`.

The pairing link gets a new query parameter:

```
helios://pair?url=https://192.168.1.20:7655&token=<token>&pin=sha256%2F<base64>
```

The pin is query-escaped. `url` and `token` do not change. An old client
ignores `pin`.

The TUI label changes to "Local Network (HTTPS, key-pinned)". The exposure
line under the URL says that the connection is HTTPS with a pinned key.

## Phase 2: The desktop app

The main process does all the networking. It stores the pin in the host
record (`hosts.json`, field `pin`).

- **Hosts with a pin:** `fetch` goes through an `undici` `Agent`. Its `connect`
  function opens the TLS socket with `rejectUnauthorized: false`. It then
  computes the SPKI hash of the peer certificate. It gives the socket to
  undici only when the hash is equal to the pin. Otherwise it destroys the
  socket. No request byte goes out before the check.
- **WebSockets** (terminal, remote desktop tunnel) use an `https.Agent` with
  the same check in `createConnection`.
- **`helios-file:`** streams through the host's `fetch`, so it is pinned too.
- **Hosts without a pin** keep the global `fetch` and the normal CA and
  hostname checks.

The check ignores the CA and the hostname. The pin is the full trust decision.

## Phase 3: The phone app

The host record (`HostConnection`) gets a `tlsPin` field.

- **`HttpOverrides`:** each isolate installs a global override. Its
  `badCertificateCallback` accepts a certificate only when the host and port
  have a pin and the SPKI hash of `X509Certificate.der` is equal to it. This
  covers `package:http`, the SSE stream, `IOWebSocketChannel` and the
  background watcher isolate.
- **SPKI in Dart:** a small DER reader walks
  `Certificate → TBSCertificate` and takes the seventh field. The hash uses
  `package:crypto`.
- **video_player:** the native player cannot pin. For a pinned host, the app
  starts a relay on `127.0.0.1` with a random path. The relay forwards the
  request, with its `Range` header, through the pinned `HttpClient`.
- **Remote desktop WebView:** the `NavigationDelegate.onSslAuthError` handler
  calls `proceed()` only when the certificate DER has the host's pin.
  Otherwise it calls `cancel()`.

## Migration

This is a clean switch. Plain HTTP on the LAN stops when the daemon restarts
with this build.

- An old client gets `426` with the message "This Helios daemon now uses
  HTTPS on your local network. Update the app and scan a new pairing QR."
- A new client with an old `http://` host record gets the same answer. The
  user scans a new QR.
- We do not keep plain HTTP for a grace period. A grace period keeps the
  attack open, and an attacker can force a client down to it.

## Limitations

- **CA-valid certificates skip the phone's pin check.** Dart calls
  `badCertificateCallback` only for a certificate that fails the system
  check. A public CA does not issue certificates for private IP addresses,
  so this does not occur for a LAN URL.
- **The landing page.** A browser that opens the download URL shows a
  certificate warning. The page has no secret. The QR for the app is not
  affected.
- **Remote desktop WebSocket on the phone.** The WebView remembers the
  `proceed()` decision for the host. Android does not call
  `onSslAuthError` again for the WebSocket.
- **A new key means a new pairing.** If `key.pem` is lost, each client must
  scan a new QR.

## Tests

- Go: key and certificate generation, persistence, the pin stays the same
  after the certificate is made again, SANs, file modes, URL and pin format,
  an `X25519MLKEM768`-only client handshake, the first-byte listener, and an
  end-to-end test of a real daemon in `local` mode with an isolated `HOME`.
- Desktop: the pin check accepts the pinned key, rejects a different
  self-signed key, and an unpinned host still checks the CA. This covers
  `fetch`, a multipart upload and the `ws` agent. A Playwright test starts a
  real daemon in `local` mode and shows that the app reaches it through the
  pin and does not reach it through a different pin.
- Phone: pin parsing from the pairing link, the DER reader, the
  certificate callback against a real TLS server, and the media relay with a
  `Range` request.
