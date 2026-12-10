# sms.send.v1

Text a client from the firm's texting module. Provided by texting; consumed by any module, in this batch
lawpay-docuseal for signing links. One provider per firm. Every send follows texting's consent, opt-out and
quiet hours rules, the same as a staff text.

## Setup

The consumer declares `consumes: sms.send.v1` and requests `contracts:call`. Texting declares
`provides: sms.send.v1` with the send operation and requests `contracts:provide`. The admin approves both and
links them. Calls follow the broker rules in [the README](README.md): texting verifies the v1 and v2 signatures
and takes the caller's id only from `X-Togavsu-Sender`.

## Operations the provider serves

- **send** `{ "contact_id": "...", "matter_id": "...", "to_e164": "+1..." | null, "body": "...", "kind":
  "link_notice" | "reminder" | "message", "link_kind": "invoice" | "plan" | "payment_method" | "signature" | null,
  "link_id": string|null }` returns `{ "message_id": "...", "status": "queued" | "sent" }`.

  `to_e164` is optional. When it's left out or null, texting sends to the contact's mobile number, as before.
  When it's set, it must be one of the phone numbers saved on that contact in the core, compared in E.164 form,
  and texting sends to that number. Texting refuses any other number with `not_contact_number` and sends nothing.
  Consent, opt-out and quiet hours are checked for the number the text goes to.

  `link_kind` and `link_id` are optional and go together. With them, texting gets the client portal address from
  CORE-42 (GET /api/v1/portal/links) and puts it where `body` has `{link}`; a consumer never builds a portal
  address itself. `link_kind` with no `{link}` in `body` is `invalid_input`. For `signature`, `link_id` is the
  signature request id (`signature_request_id` in signature.request.v1), and the address is the portal page that
  opens signing (see Signing links below). `message_id` is texting's id for the
  message. The message is logged on the matter's conversation like any other. Errors add:
  - `no_consent`: require_consent is on and the number has no consent on record.
  - `opted_out`: the number has opted out and hasn't texted START since.
  - `no_number`: `to_e164` is left out and the contact has no mobile number, or texting has no firm number to
    send from.
  - `not_contact_number`: `to_e164` isn't one of the contact's saved phone numbers, or isn't in E.164 form.
  - `quiet_hours`: the send falls inside quiet hours. The error also carries `"message_id"` and `"send_at":
    "<RFC 3339>"`, the time the text will go. The text is already queued and goes then with no further call.
  - `texting_off`: texting is turned off or no provider is linked.

  `not_allowed` is returned when the send's caller (see "Who the send acts as") can't see the matter, including
  a matter walled from it. A contact that isn't on the matter is `invalid_input`.

## Who the send acts as

A context token is optional.

- **With a context token.** When a staff user's action starts the send, such as a staff resend of a signing
  link, the consumer sends that viewer's context, and texting reads the matter and contact with it. The viewer's
  roles and matter walls apply, and `not_allowed` means that viewer can't see the matter.
- **Without a context token.** An automated send, such as a signing reminder lawpay-docuseal sends on its own
  schedule (PRD 11.5), acts as the calling module's service principal, and the core's walls apply to that
  principal. Every module service principal sits outside every matter wall, so texting checks the matter and
  contact with a service read under its own bearer and no context token, which sees what the caller's principal
  would see. A matter or contact that read can't see answers `not_allowed`, and nothing is sent.

Consent, opt-out and quiet hours apply the same way to both.

## Signing links

A signing link goes by `link_kind` `signature`, like an invoice or plan link. A consumer never puts the DocuSeal
signing address, or any other signed URL or address that opens signing without a sign-in, in `body`. Every text
is filed on the matter as a record that is kept, so a link in `body` would stay usable by anyone who reads that
record.

The address CORE-42 gives for `signature` is a client portal page, not DocuSeal's. It needs the same portal
sign-in the invoice, plan and payment method addresses need, and a signed-out browser goes to the sign-in page.
Once the client is signed in, the page checks that the client is a signer on that request, as lawpay-docuseal's
`sign` client tab does now (its SPEC section 4.5), and only then opens the DocuSeal signing session. Because the
page needs a portal sign-in, a texted signing link works only for a signer who has portal access; this contract
doesn't change who has it.

A resend (PRD 11.6) sends a new text with the same `link_kind` `signature` and the same `link_id`, so the client
gets the same page address again.

## Owed by the core

CORE-42 today serves only `invoice`, `plan` and `payment_method` (internal/core/portal_links.go) and answers any
other kind as a `validation` error. The `signature` kind is owed by the core: GET /api/v1/portal/links with
`kind=signature` and a signature request id must return the portal page address described in Signing links,
after the caller's read of that request, with walls applied as for the other kinds. Until the core serves it,
texting answers a send with `link_kind` `signature` with `invalid_input` and sends nothing, and lawpay-docuseal
sends signing links by email and the portal's Sign tab only.

## Events

None.

## Named additions

These go beyond PRD 8.3, and each is named here so both sides build the same thing.

- **`to_e164` and `not_contact_number`.** The optional input `to_e164` and the error `not_contact_number` are
  additions to PRD 8.3. They carry the signer's `phone_e164` from signature.request.v1 (PRD 11.7), so a signing
  link can go to the number the signer was given rather than the contact's mobile.
- **`quiet_hours` error fields.** The `quiet_hours` error carries `message_id` and `send_at` beside `code` and
  `message`. This is an exception to the shared response envelope and covers only those two fields of this one
  error. PRD 8.3 asks for the time the text will go (`send_at`); `message_id` lets the consumer find the queued
  text in texting's log.
- **`signature` link kind.** PRD 8.3 names `link_kind` for CORE-42 without listing kinds; CORE-42 in PRD 4.2
  lists invoice, plan and payment_method. `signature` is added so a signing link (PRD 11.5 and 11.6, MOD-SIG-05)
  goes through the core's portal address like the others. The core work it needs is in Owed by the core.
- **`not_allowed` without a context token.** The shared code means the context token's viewer may not do this.
  Here it also covers the calling module's service principal on a send with no context token.
