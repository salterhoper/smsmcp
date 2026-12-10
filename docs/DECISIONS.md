# Decisions

Append new entries. Don't rewrite old ones; supersede them with a new entry.

## ADR-001: One Go binary with embedded SQLite (2026-11-08)
One-command install matters more than horizontal scale. `modernc.org/sqlite` is pure Go, so `CGO_ENABLED=0` gives static binaries for every OS from one CI job. WAL mode plus one connection per process avoids `database is locked`. A second process (CLI, `stdio`) waits on `busy_timeout`.

## ADR-002: Phone dials out over WebSocket (2026-11-08)
Phones sit behind carrier NAT. The app opens the connection to the server, so the phone needs no public IP or port forwarding. No FCM dependency, and it works without Google Play Services.

## ADR-003: Idempotency at every hop (2026-11-08)
Transport between components is at-least-once, and every receiver dedupes on a stable key. The carrier handoff can't be made exactly-once, so the phone is **at most once** there: it persists `sending` before calling `SmsManager` and never auto-retries a job whose outcome is unknown. Texting someone twice is worse than reporting `unknown` and letting the agent decide.

| Hop | Key | Mechanism |
|---|---|---|
| agent → server | `(api_key_id, idempotency_key)` | UNIQUE; same key + different body = error |
| server → phone | `message_id` | lease/redispatch until `accepted`; phone PK dedup |
| phone → carrier | job state | persist-before-send; `sending` → `unknown`, no auto-retry |
| phone → server (inbound) | `(device, sha256(from, ts, body))` | UNIQUE in `inbound_seen` |
| status reports | `status_rank` | conditional UPDATE, forward only |
| server → webhooks | `event_id` | transactional outbox; `Webhook-Id` constant across retries |

## ADR-004: Auto idempotency key when the agent omits one (2026-11-08)
Agents often forget keys. Without one, `sha256(to, body, 10-minute bucket)` is used, so a tool-call retry within the window is a no-op. Trade-off: identical texts within 10 minutes need `allow_duplicate: true`. A send right at a bucket boundary can still be repeated, which is acceptable for a default.

## ADR-005: Idempotency key stored on `messages`, not a separate table (2026-11-08)
The early design had an `idempotency_keys` table. A UNIQUE index on `messages(api_key_id, idempotency_key)` gives the same guarantee with one less join. Revisit if keys need expiry independent of messages.

## ADR-006: Number verification by self-SMS (2026-11-08)
Android often can't read the SIM's own number. The user types it, and the phone texts a code to that number. Receiving the code on the same device from that number proves the number belongs to that SIM and tests send and receive in one step.

## ADR-007: SQLiteOpenHelper instead of Room on Android (2026-11-08)
Room needs KSP, which must match the Kotlin version exactly and adds build fragility. The phone schema is two small tables. Move to Room if it grows.

## ADR-008: Foreground service type `remoteMessaging` (2026-11-08)
It matches the use (relaying text messages between devices). It has no 6-hour cap like `dataSync` on Android 15, and it avoids `specialUse` justification text.

## ADR-009: Distribute the APK outside Google Play (2026-11-08)
Play only grants SMS permissions to default SMS handler apps. The APK ships from GitHub Releases.

## ADR-010: One permanent APK signing key, enforced in CI (2026-11-09)
Android rejects updates signed with a different certificate, which forces an uninstall and loses the pairing. One RSA-4096 key (valid to 2054) is kept in GitHub secrets and backed up offline by the maintainer. The release job checks the APK certificate against the `ANDROID_CERT_SHA256` repo variable and refuses to publish on a mismatch. versionCode comes from the tag so it always increases. Details: docs/RELEASING.md.

## ADR-011: Material 3 Views with an XML layout for the app UI (2026-11-16)
The setup screen moved from views built in code on the platform theme to an XML layout with Material Components (`com.google.android.material`) and a Material 3 DayNight theme. That gives cards, outlined text fields with icons and inline errors, an exposed dropdown for the SIM, and dark mode, for one dependency. Compose was not chosen: it needs the Compose compiler plugin and a larger dependency set for a single screen. Icons are Google's Material Icons (Round), copied as vector drawables from Android Studio's bundled set, so no icon font or extra library ships. The gateway status is now typed (`GatewayStatus(health, text)` in `Protocol.kt`) so the UI picks colour and icon without parsing strings.

## ADR-012: Built-in web dashboard with a single admin token (2026-12-10)
The server serves an admin UI at `/dashboard/` from files embedded in the binary: plain HTML, CSS and JavaScript with no build step and no new dependencies (the QR PNG comes from `rsc.io/qr`, already pulled in by `qrterminal`). Login uses one random admin token printed by `smsmcp dashboard`; only its SHA-256 is stored, as with API keys, so no password hashing library is needed. Logging in exchanges it for an HttpOnly, SameSite=Strict session cookie (7 days, stored hashed). State-changing requests must be JSON and, when an `Origin` header is present, same-host, which blocks cross-site forms and fetches. A strict CSP forbids inline script. Users and roles were not added: the server has a single operator. The dashboard is on by default and can be turned off with `-dashboard=false`.

## ADR-013: Disabling a phone resolves the messages it holds (2026-12-10)
Before, a disabled phone kept its WebSocket and its queued messages stayed queued forever. Now `DisableDevice` fails messages still `queued` (they never left the server, so a resend is safe) and marks `dispatched` ones `unknown` (they may have reached the phone; same rule as ADR-003, never claim "not sent" without knowing). Messages the phone already accepted are left as they are, so a late report still lands. Each change writes an outbox event. `Dispatchable` also only returns messages for active devices.

## ADR-014: `wait_for_reply` filters on server arrival time (2026-12-10)
An inbound message's `created_at` is the carrier timestamp, which can be minutes or hours old when the phone was offline. Filtering on it made `wait_for_reply` miss replies that reached the server after the call started. Inbound rows are never updated, so `updated_at` is the time the server stored them, and `wait_for_reply` now filters and orders on that (`ListFilter.StoredAfter`).

## ADR-015: Log MCP requests in SQLite, keep 30 days (2026-12-10)
Every MCP request except notifications and pings is written to `mcp_requests` (key, method, tool, arguments up to 2000 bytes, error, duration) by server middleware, for `serve` and `stdio` alike. Arguments include message bodies; that is acceptable because the same database already stores every message. The hourly prune deletes rows older than 30 days, along with `inbound_seen` rows older than 90 days (phones only re-send an inbound SMS until it is acked) and finished outbox events older than 30 days. `api_keys.last_used_at` is written at most once a minute per key.
