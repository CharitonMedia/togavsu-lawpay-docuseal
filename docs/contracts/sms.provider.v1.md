# sms.provider.v1

Send and receive text messages through a carrier. Provided by phone-zoom (Zoom Phone SMS) and texting-telnyx
(Telnyx); consumed by texting. Many providers per firm: texting lists numbers from every linked provider, takes
inbound messages from every linked provider, and sends each text through the provider Setup names for it.

## Setup

Each provider declares `provides: sms.provider.v1` with `many: true` and the numbers, send, media and
media_filed operations, and requests `contracts:provide` and `settings:read`. The media operation needs
`settings:read`: its `too_large` check reads `modules.contract_call_max_bytes` with `GET /api/v1/settings`, which
a module can read only with `settings:read` and an approved `contracts:provide` (docs/api/modules.md, Settings).
Texting declares `consumes: sms.provider.v1` and requests `contracts:call`. The admin approves both and links
texting to each provider. Calls follow the broker rules in [the README](README.md). Texting lists its linked
providers with `GET /api/v1/modules/contracts/sms.provider.v1/providers` and names one of them in
`X-Togavsu-Contract-Provider` on every call. Which one depends on the operation:

- **numbers** goes to every linked provider, one call each, naming each provider in turn, so texting holds every
  firm number a client can text. Texting keys each number by the provider that answered and its
  `provider_number_id` (PRD 8.12), and the admin maps each as shared or assigned to a user, whichever provider it
  belongs to (PRD 8.4).
- **send** goes to the provider that owns the firm number the text goes from, and `provider_number_id` is always
  one of that provider's numbers. A conversation is one firm number and one outside number (PRD 8.4), so a text
  sent in a conversation goes from that conversation's firm number, through the provider that owns it, while that
  provider is linked. This holds when the conversation began with an inbound text to a provider other than the one
  the provider setting picks: the client gets the reply from the number they texted. Any other text, one sent in
  no conversation yet (such as a staff text started from a matter or contact, a reminder, a notice or an
  sms.send.v1 send), goes through the provider the provider setting picks (PRD 8.3, MOD-TXT-11), from that
  provider's number assigned to the sender, or else one of its shared numbers. When the provider that owns a
  conversation's firm number is no longer linked, a reply goes the same way, through the provider the setting
  picks and from that provider's number. Because a conversation is one firm number, that reply opens or continues
  the conversation between the new firm number and the same outside number, linked to the same contact and
  matter, and the earlier conversation's thread notes that texts to this client now go from the new firm number.
- **media** and **media_filed** go to the provider that sent the `media_ref`: the verified `X-Togavsu-Sender` of
  the message.received that carried it.

## Operations the provider serves

- **numbers** `{}` returns `{ "numbers": [ { "provider_number_id": "...", "e164": "+1...", "label": "...",
  "provider_user_id": string|null } ] }`: the firm numbers the provider can text from. `provider_user_id` is the
  provider's user the number is assigned to, or null for a shared number.
- **send** `{ "provider_number_id": "...", "to_e164": "+1...", "body": "...", "media": [ "<CORE-44 file share
  link>" ] }` returns `{ "provider_message_id": "...", "status": "queued" | "sent" | "delivered" | "failed" |
  "undelivered", "carrier_record": <carrier record> | null }`. `carrier_record` holds the carrier's own answer
  to the send (see Carrier records below), or null when the provider has none. `media` may be empty. Each link is read once, by whoever the provider's
  carrier needs to read it: phone-zoom reads each link itself and uploads the bytes to Zoom; texting-telnyx
  passes the links to Telnyx as `media_urls` and Telnyx reads them (PRD 10.2). The provider never stores, logs
  or returns a link, and removes it from any carrier record (see Carrier records below). Errors add `too_large` (a media file is over the provider's size limit; the message names the limit). A
  carrier refusal after the provider accepts the message, such as a 10DLC registration refusal, comes back as a
  message.status event with status `failed`, not as an error, and the provider doesn't send it again.
- **media** `{ "media_ref": "..." }` returns `{ "content_type": "...", "bytes_base64": "..." }`. Errors add
  `too_large` and `expired`. `too_large` means the encoded answer would be over the core's
  modules.contract_call_max_bytes setting, which the provider reads with `settings:read` (see Setup): the
  provider compares the size of the whole answer body it would send (the base64 bytes plus the JSON envelope
  around them) with that setting, not the file's raw size, because base64 makes the bytes about 4/3 larger. `expired` means the provider no longer holds the file.
- **media_filed** `{ "media_ref": "..." }` returns `{}`. Texting calls it for a `media_ref` only after it has
  saved that file's bytes: filed as a core file on the conversation's matter, or held in its own staging until the
  conversation is linked (PRD 8.9). It is idempotent: an unknown, already confirmed or already deleted
  `media_ref` answers `"ok": true`. Texting retries it until it gets an `"ok": true` answer.

  A provider that keeps its own copy of inbound files keeps each file until media_filed for that `media_ref`, or
  until its own limit runs out if texting never confirms (30 days for texting-telnyx, PRD 10.2), and then deletes
  it. Until then every media call for that `media_ref`, including a replay of the same `request_id`, answers with
  the file. After deletion media answers `expired`, including a replay of an earlier `request_id` (see Exceptions). A media answer confirms nothing; only media_filed does. A
  provider that keeps no copy of its own answers media_filed with `{}` and changes nothing.

## Events (provider to consumer)

- **message.received:** `{ "provider": "<provider module id>", "provider_message_id": "...",
  "provider_number_id": "...", "from_e164": "+1...", "to_e164": "+1...", "body": "...", "media_refs": [ "..." ],
  "received_at": "<ISO 8601>", "carrier_record": <carrier record> | null }`. Every field is present on every
  event. `body` is a string and is `""` when the message has no words, such as a picture alone; it is never
  null. `media_refs` are opaque values for the media and media_filed operations and is `[]` when the message has
  no pictures.
  `received_at` is the time the carrier gives for the message, passed through as the carrier gave it (ISO
  8601); when the carrier gives none, it is the time the provider received the webhook, in RFC 3339 UTC. `carrier_record` is the carrier's webhook as the
  provider received it (see Carrier records below), or null when the provider has none.
- **message.status:** `{ "provider_message_id": "...", "status": "queued" | "sent" | "delivered" | "failed" |
  "undelivered", "status_at": "<ISO 8601>", "error_code": string|null, "error_text": string|null,
  "cost": string|null, "currency": string|null, "carrier_record": <carrier record> | null }`. Every field is
  present on every event. A message gets one event for each status change the carrier reports, so the events
  for one `provider_message_id` are its delivery history. `status_at` is the time the carrier gives for that
  status, passed through as the carrier gave it (ISO 8601), or the time the provider received the webhook, in
  RFC 3339 UTC, when the carrier gives none.
  `cost` is a decimal string as the provider reports it and `currency` is its ISO 4217 code; both are null
  when the provider doesn't report a cost. `carrier_record` is as in message.received.

## Carrier records

A carrier record keeps what the carrier sent, so the firm can show where a text came from and when as part of
the matter's record of a text (Patrick's direction of December 9, 2026: every text is filed in full on its
matter with its transmission data, for proof). Its shape is
`{ "source": "webhook" | "api_response", "received_at": "<ISO 8601>", "headers": { "<name>": "<value>" },
"payload_base64": "...", "payload_sha256": "...", "redacted": [ "<JSON path>" ],
"signature_verified": true | false }`.

- `source` is `webhook` for a carrier's webhook (message.received and message.status) and `api_response` for
  the carrier's answer to a send.
- `received_at` is when the provider received it, in RFC 3339 UTC.
- `headers` holds, with names in lower case, only the headers the carrier uses to sign or time the delivery
  (for example `telnyx-signature-ed25519` and `telnyx-timestamp`, or `x-zm-signature` and
  `x-zm-request-timestamp`), plus `content-type`, `date` and the carrier's own request id header when present.
  It never holds an `authorization` header, a cookie, an API key or any other credential.
- `payload_sha256` is the lower-case hex SHA-256 of the exact body bytes the provider received, before any
  parsing or removal.
- `signature_verified` is true when the provider checked the carrier's signature on those original bytes,
  before anything was removed, and it passed. An `api_response` record has no signature and is false.
- `payload_base64` is the body bytes in standard base64, after the removal below and otherwise exactly as
  received.
- `redacted` lists, as JSON paths in dot and index form (for example `data.payload.media[0].url`), every value
  the provider removed. It is `[]` when nothing was removed.

Before it makes a record, the provider removes from the body every media address: each CORE-44 file share
link it was given, and every address where the carrier holds a media file (for example Telnyx's `media[].url`,
in its send answer and in every message webhook, and Zoom's attachment `download_url`). Removal replaces the
characters of that JSON string value with `[removed]` in place and leaves every other byte of the body as
received. A body the provider can't read as JSON, or whose media addresses it can't find, gets no record:
the provider sends `carrier_record: null` and logs that it did, without the body. A record never holds a media
address, a share link or a signed URL, so the stored record has nothing that opens a file.

Because removal changes the bytes, the stored `payload_base64` won't verify against the carrier signature in
`headers` when anything was removed. What proves the original is that the provider checked the signature on
the original bytes (`signature_verified`), together with `payload_sha256` and the `redacted` list, which shows
the only places the stored bytes differ.

A record is at most 256 KiB of body bytes as received. A provider that receives a larger body sends
`carrier_record: null` and logs that it did, without the body. The record is evidence, not a credential: a
carrier signature proves who sent the bytes and lets no one send anything.

Every linked texting consumer receives these events. Texting takes the provider from the delivery's verified
`X-Togavsu-Sender`. The `provider` field in message.received is a copy for display; when it differs from the
verified sender, texting drops the event.

## Beyond PRD 8.3

PRD 8.3 lists the operations numbers, send and media and the fields of send, message.received and
message.status. This contract adds the operation media_filed, following PRD 10.2's rule that the provider deletes
an inbound file "once texting confirms it's filed": media_filed is that confirmation, so a lost or refused media
answer never costs the file. It also adds, following Patrick's direction of December 9, 2026 that every text is
kept in full with its transmission data: `carrier_record` in send's result and in both events, and `status_at` in
message.status. Both are always present; a provider with nothing to put there sends null for `carrier_record`.
Providers built before these fields existed leave them out, so a consumer treats a missing `carrier_record` as
null and a missing `status_at` as the time the event reached it.

## Exceptions to the shared rules

- **No secrets in bodies.** Each entry in send's `media` is a CORE-44 file share link, a signed URL. It is the
  only one this contract carries. Neither side stores, logs or shows it, and no response or event repeats it.
- **No secrets in bodies (bytes and signature headers).** `carrier_record` carries the carrier's own body bytes
  in `payload_base64` and the carrier's signature and time headers in `headers`, in send's result and in both
  events. These are the carrier's signature on its own delivery, kept as evidence; they are not the broker's
  signature headers and grant no access. Before the record is made, the provider replaces every CORE-44 share
  link and every carrier media address in the bytes with `[removed]` and lists each in `redacted`, so no signed
  URL, share link or media address crosses this contract in a record. No other bytes and no other headers cross
  this contract this way, and `headers` never holds an authorization header, cookie, API key or other
  credential.
- **Request envelope (media replay after deletion).** Once a provider has deleted a file, after media_filed or
  when its own limit ran out, a replay of an earlier media call's `request_id` answers `expired` instead of the
  saved result, even within the 7 days the shared rule names. This covers only the media operation, and only
  after deletion; until then a replay answers with the file.
