# BFF → Tests / Homework request identity

Browser test requests perform one live Auth `/v1/auth/me` check at the BFF. With
`BFF_TESTS_CONTEXT_KEY` configured on both services, BFF signs the verified user
snapshot and Tests does not introspect that same browser operation again.
Direct bearer calls to Tests continue to introspect Auth.

The context uses `X-CPM-Gateway-Context` (base64url JSON) and
`X-CPM-Gateway-Signature` (HMAC-SHA256 over the encoded context). Version 1 has
issuer `cpm-bff`, audience `tests`, Unix issue/expiry times (maximum lifetime 30
seconds), exact HTTP method and request URI including query, SHA256 of the exact
body, and the verified Auth user. BFF never forwards browser context/signature
headers. Invalid, expired, duplicate or unconfigured assertion headers are
rejected; they never fall back to a different identity mechanism.

Tests remains the owner of object authorisation: account, organisation,
permissions, current division and immutable attempt/submission constraints.
Individual attempts/submissions are fenced to the BFF-selected cabinet even for
organisation admins. This replaces the previous BFF full-attempt preflight.
Auth validates the active selected organisation/division at request entry. Tests
reuses that signed check, so commits/finalisation do not ask Core to recheck it.
Direct bearer calls retain the live Core scope check; business reference metadata
needed for starting tests and lists is fetched in bounded batches.

Commit acknowledgement adds `server_answer_count` and RFC3339 `server_time`.
The browser uses these fields without reloading the complete attempt after each
commit batch. Existing `acknowledged_commit_ids` and `revision` remain unchanged.

For local Dev, `./dev/dev gateway-prepare` provisions a dedicated random key in
`dev/local/gateway-context.env`, mode0600, without printing it or rotating an
existing key. Both Compose services read the file. The native `./dev/bff server`
launcher validates and loads private credential files without shell sourcing.
Update BFF and Tests together when enabling this contract. A deployment without
the optional key keeps the previous bearer/preflight behaviour.

Trusted assertions are for authenticated private service transport. Production
must keep this credential private and isolate/encrypt service traffic. In-flight
requests retain the identity checked at entry; subsequent browser requests see
revocation and cabinet changes through the live Auth check.

## Homework

`BFF_HOMEWORK_CONTEXT_KEY` enables the same envelope with audience `homework`.
Set one dedicated random secret (at least 32 bytes) in the private environment of
both BFF and Homework. It must differ from `BFF_TESTS_CONTEXT_KEY`,
`AUTH_INTERNAL_KEY` and `HOMEWORK_SERVICE_KEY`. No key value belongs in Git.
Homework validates the current Auth UserDTO, preserves its permissions and
account/profile distinction, and rejects inconsistent organisation-admin flags.
Unknown envelope/user/permission fields and duplicate JSON keys are rejected.
An absent key leaves native bearer calls working; any partial, duplicate,
unconfigured or invalid assertion returns 401 without bearer fallback.

Every Homework browser method is signed after its live BFF `/me` check; incoming
browser assertion/identity headers are not forwarded. Core homework-references
continues to validate organisation/division and supply current members/groups.
Existing method permissions, object tenant checks, authorship, proctor group,
private draft/file visibility and workflow rules remain at Homework. No rights
are cached across requests. Auth context/logout retain their existing flow.

Homework requests already have a 1 MiB JSON limit in both BFF and Homework.
The verifier reads at most that limit plus one byte, restores the exact body,
and rejects overflow. Homework has no multipart/PDF byte upload route: allowed
PDFs up to 100 MiB use a direct presigned S3 POST; completion and file-url are
small signed API metadata requests. No limit or stream contract is changed.

For a future coordinated release, first ship the new Homework with its private
key while BFF still uses the native path, then enable the matching BFF version
and key. To disable the optimisation, stop BFF signing first; direct bearer
introspection remains available. A key mismatch fails closed. Existing Dev
`gateway-prepare` provisions only the Tests credential; Homework's independent
key must be supplied separately through private environment/configuration.
Production release, credential provisioning and restart have not been performed
by this local change.

## Exams gateway v2 — local implementation, 2026-11-13

`BFF_EXAMS_CONTEXT_KEY` is optional for a staged rollout and must be shared only
between BFF and Exams. Its value must contain at least 32 bytes and differ from
Tests/Homework/Attendance context keys, `AUTH_INTERNAL_KEY`, any Exams service
key, `AUTH_OPERATIONS_EXAMS_KEY` and `EXAMS_OPERATIONS_DELIVERY_KEY`. Do not put
real credentials in repository files. An empty key keeps the direct bearer path;
Exams rejects any gateway header when its receiver key is not configured.

Exams receives `version: 2`, `issuer: cpm-bff`, `audience: exams`. The existing
30-second HMAC envelope is extended with `idempotency_key`,
`exam_confirmation`, `content_type`, and `if_none_match`. Each field is either
an exact header value or JSON null when absent. Missing and empty headers are
different. Method, downstream RequestURI including query, and SHA-256 of the
actual request bytes remain bound. Existing v1 envelopes for other services
are unchanged.

BFF signs JSON commands, raw multipart uploads and the separate authenticated
Excel-template download path. It constructs downstream headers itself, never
trusting browser gateway/service-key/Authorization headers. Duplicate headers
which affect an Exams command are rejected before forwarding.

Exams checks exact envelope/user field names, duplicate keys at every depth,
one header value, independent audience/key, validity window, body hash and
bound headers. It accepts Auth's full UserDTO, but authorizes commissions using
`account_id`, never the profile `id`. The raw body is restored after hashing;
its limit is the existing Exams 18 MiB request limit, allowing bounded XLSX
multipart bodies larger than Homework's JSON-only limit.

A valid context reaches no Auth introspection. A malformed, incomplete, expired
or unconfigured context receives `401 invalid_gateway_context`, even if a
valid bearer token is also supplied. Without gateway headers, the legacy
bearer introspection remains. Combining gateway headers with any
`X-CPM-Operation-*` header is rejected before operation authorization.
Background Uploads grants retain their separate live authorization/proof flow;
no grant check or subject permission was removed.

Staged activation: deploy receiver support and configure its private key first;
then configure the matching key on BFF. For rollback disable BFF signing first.
This change does not alter frontend HTTPS transport, BFF context fencing,
refresh, CSRF checks, or owner-side organization/division/commission checks.

The new `GET /bff/exams/{exam}/attempts/{attempt}/workspace` and `/state`, and
`POST /bff/exams/{exam}/attempts/{attempt}/ov` are fixed allowlist entries.
State polling currently returns compact JSON with HTTP 200. Conditional 304
transport is not enabled merely because the envelope can bind If-None-Match.

Local configuration example (values intentionally empty):

```dotenv
# Same private value on BFF and Exams; empty means disabled during rollout.
BFF_EXAMS_CONTEXT_KEY=
# Exams only: empty/legacy for existing behavior, v2 for newly created exams.
EXAMS_NEW_STORAGE=legacy
```

`EXAMS_NEW_STORAGE` selects storage only for new exams; it does not migrate or
activate existing rows. Invalid mode values fail startup. Migration has its own
verified activation step.
