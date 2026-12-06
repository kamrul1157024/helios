# Post-Quantum TLS: Which Clients Offer X25519MLKEM768

## The claim

A remote daemon is reached through a tunnel, for example Cloudflare. The
traffic crosses the internet under TLS. An attacker can record that traffic
today and keep it. When a quantum computer can break X25519, the attacker can
decrypt the recording.

The hybrid key exchange X25519MLKEM768 stops this attack. It is not weaker than
X25519 alone. Chromium, Go 1.24+ and Cloudflare already use it.

Helios does no TLS on loopback. Each client makes the TLS handshake with the
tunnel. Thus each client must offer the hybrid group itself.

## Results

A test in each client connects to a server from `test/pq-tls`. That server
accepts only one key exchange group. A request that succeeds proves that the
client offers the group. The `-classical` server accepts only X25519. It stands
in for a server without ML-KEM.

| Client | TLS stack | X25519MLKEM768 | X25519 fallback | Test |
|---|---|---|---|---|
| CLI and TUI | Go `crypto/tls`, default settings | Yes | Yes | `test/pq-tls/main_test.go` |
| Desktop, Electron 33, default groups (before) | Node 20 on BoringSSL | No | Yes | `desktop/e2e/pq-tls.spec.ts` |
| Desktop, Electron 42, default groups | Node 24 on BoringSSL | No | Yes | `desktop/e2e/pq-tls.spec.ts` |
| Desktop, Electron 42, with `tls.ts` | Node 24 on BoringSSL | Yes | Yes | `desktop/e2e/pq-tls.spec.ts` |
| Desktop, pinned LAN host (spec 68), with `tls.ts` | Node `tls.connect` | Yes | Yes | `desktop/e2e/pq-tls.spec.ts` |
| Phone | Dart `dart:io` on BoringSSL | No (known gap) | Yes | `mobile/test/pq_tls_test.dart` |

### Desktop

The main process makes every request to a daemon. REST and SSE use the global
`fetch` (undici). Terminals and the remote desktop use the `ws` package. Both
use Node's `tls` module. The renderer makes no network requests.

BoringSSL knows the group in Electron 33 and in Electron 42. But Node does not
offer it by default in either version. Chromium turns the group on for its own
network stack only.

`desktop/src/main/tls.ts` sets `tls.DEFAULT_ECDH_CURVE` to
`X25519MLKEM768:X25519:P-256:P-384` when the app starts. Node reads this default
each time it builds a secure context. Thus `fetch` and `ws` both offer the
hybrid group first. The classical groups stay in the list, so a server without
ML-KEM still completes the handshake. An agent that sets its own `ecdhCurve`
does not get this default.

The e2e test launches the real app. It runs `fetch` and `ws` in the main
process against both servers. It trusts the test certificate through
`NODE_EXTRA_CA_CERTS`. That variable changes trust only.

A LAN host in local network mode (spec 68) uses its own sockets from
`desktop/src/main/pin.ts`. These sockets set no `ecdhCurve`, so they also get
the default. The e2e test also runs `pin.ts` against the PQ-only server with
the server's pin. Both `fetch` and `ws` negotiate X25519MLKEM768.

The default rows come from the same e2e test, run once with the call to
`preferPostQuantum()` removed. For Electron 33, the test ran against an
Electron 33 binary through `ELECTRON_OVERRIDE_DIST_PATH`. Without the setting,
`fetch` fails with `ERR_SSL_SSLV3_ALERT_HANDSHAKE_FAILURE` and `ws` fails with
`EPROTO`. The server reports `no key exchanges supported by both client and
server`. With the setting, Electron 33 also connects. Thus the upgrade did not
add the group. The setting in `tls.ts` did.

### Phone

The REST client uses `package:http` over `dart:io` `HttpClient`. The terminal
uses `dart:io` `WebSocket`. Dart offers only classical groups. `SecurityContext`
has no API to set the key exchange groups. Thus the phone cannot reach a server
that requires ML-KEM. It reaches every other server over X25519.

The Dart test pins this gap. It expects a `HandshakeException` from the PQ-only
server. When a Dart release offers X25519MLKEM768, the test fails. Then change
the test to expect the group name.

## Run the tests

```bash
go test ./test/pq-tls/
cd desktop && npm run build && xvfb-run -a npx playwright test e2e/pq-tls.spec.ts
cd mobile && flutter test test/pq_tls_test.dart
```

The desktop and phone tests build `test/pq-tls` with `go build`. They skip
when `go` is not on `PATH`.
