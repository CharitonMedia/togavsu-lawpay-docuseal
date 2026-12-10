# Batch 3 module service contracts

These are the named contracts that batch 3 modules provide or consume through the core's contract broker
(CORE-31 in docs/modules/CORE-CHANGES-2.md of the core repository), written once here as CORE-40 in
togavsu-features-batch3-prd.md requires. Each file is the whole contract: provider and consumer build to it
exactly, and neither adds fields the other must understand. A lane never edits this folder; propose a change in
the PR body under "Proposed change".

## Copies in module repos

The files here are the only source. Each module repo that provides or consumes one of these contracts keeps an
identical copy in its own docs/contracts/, and its CI fails when its copy differs from the core's file at the
core revision the module builds against. A module never edits its copy; a change lands here first and the copies
follow.

CU3-01 is met in the module repos, not here: the lanes that build texting, texting-telnyx, phone-zoom and
lawpay-docuseal add the copy and the CI check that fails when one copy is edited. This folder only holds the
source text.

## How the core brokers a call

These rules are what the core's broker does today (docs/contracts/README.md and docs/api/modules.md in the core
repository). A contract below can't loosen them, except where the Exceptions list below names it.

- **Scopes and links.** The consumer's manifest lists the contract under `consumes` and its admin-approved
  scopes include `contracts:call`. The provider's manifest lists it under `provides`, declares a path for each
  operation, and its approved scopes include `contracts:provide`. The admin links consumer to provider. A
  contract with one provider per firm refuses a second link unless every linked provider declares `many: true`.
  The consumer's current bearer token must hold `contracts:call` on every call; the provider's must hold
  `contracts:provide` on every event push. A contract may require more scopes; it names them.
- **Calls.** The consumer calls `POST /api/v1/modules/contracts/{contract}/{operation}` on the core
  (`callModuleContract` on MCP) with its bearer token and a JSON body. The core never forwards that bearer.
  On a many-provider contract the consumer lists linked provider ids with
  `GET /api/v1/modules/contracts/{contract}/providers` and picks one with `X-Togavsu-Contract-Provider` (a module
  id); without it the earliest link is used. The core posts the raw body unchanged to the provider's declared
  path, so the consumer never learns the provider's address. An unlinked call answers `contract_unlinked`.
  `modules.contract_call_max_bytes` (25 MiB by default) limits the request and the response. The core passes the
  provider's HTTP status and body back unchanged, and audits every forwarded call with consumer, provider,
  contract, operation and result.
- **Headers on a forwarded call.** The core signs each call with the provider's webhook secret and sends:
  - `X-Togavsu-Timestamp` and `X-Togavsu-Signature: t=<unix>,v1=<hex>`, the v1 HMAC-SHA256 of
    `<unix>.<raw body>`;
  - `X-Togavsu-Sender`, the consumer's module id, and `X-Togavsu-Sender-Signature: t=<unix>,v2=<hex>`, the
    HMAC-SHA256 of `v2.<unix>.<sender>.<raw body>`, which binds the caller's id to this body;
  - `X-Togavsu-Contract` (the contract name), `X-Togavsu-Contract-Operation` (the operation) and
    `X-Togavsu-Contract-Consumer` (the consumer's module id again);
  - `X-Togavsu-Context-Token`, only when the consumer sent a viewer context. It's a fresh context the core signs
    for this provider and contract, never the consumer's own token. The provider verifies or delegates it with
    its own bearer, and the viewer's roles and matter walls apply. Unlinking voids it.
- **What a provider checks.** On every call the provider verifies both signatures with
  `modulekit.VerifyWebhookSender` (five minutes either way at most), requires `X-Togavsu-Sender` to equal
  `X-Togavsu-Contract-Consumer`, refuses the sender `core` unless the contract says the core is its consumer, and
  requires the contract and operation headers to match the path it serves.
  A call that fails any check gets HTTP 401 and no effect. The provider keys stored state to the verified sender,
  never to an id inside the body, and deduplicates effects in durable storage.
- **Events.** A provider pushes an event with `POST /api/v1/modules/contracts/{contract}/events` and its own
  bearer. Every contract event here uses the broadcast envelope `{"contract": "<name>", "event": "<type>",
  "event_id": "<uuid>", "occurred_at": "<RFC 3339>", "data": {...}}`. The core checks that `contract` equals the
  route, that `event` is outside every core event namespace, that `event_id` is a UUID, that `occurred_at` is RFC
  3339 and that `data` is an object. Unknown outer fields fail, and duplicate top-level keys answer 400 before
  anything is forwarded. Every enabled consumer that declares the contract, holds approved `contracts:call` and is
  linked to that provider gets the envelope's original fields unchanged through the signed retry queue, with
  `X-Togavsu-Sender` set to the provider that pushed it and the same v1 and v2 signatures. The consumer verifies
  each delivery with `modulekit.VerifyWebhookSender` and dedupes on `event_id` permanently.

## Rules shared by every contract

- **Request envelope.** Every request body is exactly `{"request_id": "<uuid>", "input": {...}}`. Any other
  outer field is `invalid_input`. `request_id` is the consumer's idempotency key: the provider returns the same
  result for the same verified sender and `request_id` for at least 7 days and never repeats a side effect. The
  core's HTTP `Idempotency-Key` cache on contract calls is a convenience and doesn't replace `request_id`.
- **Response envelope.** Every response body is either `{"ok": true, "result": {...}}` or
  `{"ok": false, "error": {"code": "<code>", "message": "<plain words for staff>"}}` with HTTP 200 for both, so
  the core can pass it through unchanged. Signature failures and the core's own refusals, such as
  `contract_unlinked`, `scope_denied` or `too_large`, aren't in this envelope; they're transport errors.
- **Shared error codes.** `invalid_input`, `not_found`, `not_allowed` (the context token's viewer may not do this),
  `unavailable` (the provider can't reach its outside service; safe to retry), `unsupported` (the provider doesn't
  do this operation). A contract may add codes; it lists them.
- **Ids and times.** Core ids are the core's UUIDs as strings. Provider ids are opaque strings the consumer stores
  and never parses. Provider times are passed through as the provider gave them (ISO 8601 strings), and core-made
  times are RFC 3339 UTC.
- **No secrets in bodies.** No request body, response body or event `data` carries a password, bearer token,
  context token, API key, signed URL or provider credential. The only credentials on the wire are the
  consumer's and provider's own bearers to the core, the core-made `X-Togavsu-Context-Token`, and the signature
  headers above; none of them is stored, logged or repeated in a body. Bytes move only as core files or through
  a contract fetch operation. A signing link is no exception: sms.send.v1 sends it by `link_kind`, like an
  invoice or plan link, and no body carries a DocuSeal signing address.
- **Versioning.** A breaking change is a new name (`.v2`). Adding an optional field inside `input`, `result` or
  `data` is not breaking; a side ignores fields it doesn't know there.
- **Test fixture.** Each module tests every contract it uses against a test fixture module built in its own test
  code from this folder and signed with the real broker signatures (`modulekit.SignWebhookSenderHeaders`,
  `coretest.ReadDelivery`); the fixture never ships.

## Exceptions

A contract makes an exception to these rules, or to the broker rules above, only where this list names it, and
only for the field or rule named. The contract's own file repeats the exception and its limits.

- **sms.provider.v1, No secrets in bodies:** each entry in send's `media` is a CORE-44 file share link, a signed
  URL.
- **sms.provider.v1, No secrets in bodies:** `carrier_record` in send's result and in message.received and
  message.status carries the carrier's own body bytes (`payload_base64`) and its signature and time headers
  (`headers`), kept as evidence of the delivery. Before the record is made, the provider replaces every CORE-44
  share link and every carrier media address in the bytes with `[removed]` and lists each in `redacted`; the
  signature is checked on the original bytes. A record never holds a credential, a signed URL, a share link or
  a media address.
- **sms.provider.v1, Request envelope:** once a provider has deleted a file, after media_filed or when its own
  limit ran out, a replay of an earlier media call's `request_id` answers `expired` instead of the saved result.
  This covers only the media operation, and only after deletion.
- **sms.send.v1, Response envelope:** the `quiet_hours` error carries `message_id` and `send_at` beside `code`
  and `message`.
- **sms.send.v1, Shared error codes:** on a send with no context token, `not_allowed` refers to the calling
  module's service principal rather than a viewer.
- **payment.plans.v1, Scopes and links:** no module consumes the contract, so there's no consumer manifest and
  no consumer-provider link. The module recorded on each plan, autopay and scheduled charge takes the link's
  place, and the core's `payments.processor` setting names the module new ones go to.
- **payment.plans.v1, Calls:** the core calls the provider directly, as the consumer, instead of forwarding a
  module's call. It signs each call with the provider's webhook secret and its own signer, with
  `X-Togavsu-Sender: core` and `X-Togavsu-Contract-Consumer: core`, and sends no `X-Togavsu-Context-Token`.
- **payment.plans.v1, Events:** a pushed event goes to no module. The core accepts it only from the module
  recorded on the plan or scheduled charge it names, while that module keeps its setup, records it itself in the
  same request, and answers 204 once it's recorded (or for a repeat `event_id`).
- **payment.plans.v1, No secrets in bodies:** `authorization_url` in the results of create_plan and
  update_method, the address of the provider's own authorization page. No payment token, card number or bank
  account number crosses this contract: the payer enters payment details only on that page, and the provider
  reports the result in its events. Autopay's schedule_invoice names an earlier charge by `source_charge_id`, the
  processor's own charge id, which is no token or payment method.

## Contracts

| Contract | Provider | Consumers | Cardinality |
| --- | --- | --- | --- |
| [sms.provider.v1](sms.provider.v1.md) | phone-zoom, texting-telnyx | texting | many providers per firm |
| [sms.send.v1](sms.send.v1.md) | texting | any module (lawpay-docuseal in this batch) | one provider per firm |
| [payment.plans.v1](payment.plans.v1.md) | a processor module used in place of built-in LawPay (none in this batch) | the core's payment plans and invoice autopay | one provider per firm for new plans and autopay; each existing one stays with the module recorded on it |
