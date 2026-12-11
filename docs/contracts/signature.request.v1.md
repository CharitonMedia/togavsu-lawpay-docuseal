# signature.request.v1

Send any filed document for e-signature and get the signed copy back on the matter. Provided by lawpay-docuseal
through DocuSeal for any document, not only fee agreements. One provider per firm. Fee agreements keep their batch 1
behavior. A consumer reaches the provider through the core's contract broker (`contracts:call`, a contract link from
the admin) and forwards the viewer's context token.

Batch 3 (module 2.1.0) adds optional fields. A caller that sends only the original fields gets the original behavior:
the link goes by email, no text, no reminders, and the file goes as it is with its DocuSeal text tags.

## Operations the provider serves

Every call is `{ "request_id": "...", "input": { ... } }`; the answer is `{ "ok": true, "result": { ... } }` or
`{ "ok": false, "error": { "code": "...", "message": "..." } }`. Once create saves a request, a retry from the
same consumer with the same `request_id` returns that request and its current status. Other calls replay the
first answer for a given `request_id`. An `unavailable` answer may be retried.

- **create** `{ "matter_id": "...", "file_id": "<core file id of the PDF or DOCX to sign>", "title": "...",
  "signers": [ { "role": "client" | "firm" | "other", "contact_id": string|null, "user_id": string|null,
  "order": integer } ], "message": string|null, "notify_client_by_portal": bool }` returns
  `{ "signature_request_id": "...", "status": "sent" }`. A pending send returns the request ID with status `sending`.
  Check its status or repeat create with the same request ID. The call needs the forwarded context of the staff user
  who sends. Without that context, or on a matter they can't see, the answer is `not_allowed`. A `client`
  or `other` signer is a contact on the matter with an email; a `firm` signer is a firm user with a work email.
  Equal `order` numbers sign in parallel. Errors add `signer_missing_email`, `file_not_signable` (not a PDF or
  DOCX, or a DOCX while the provider may not convert it), `matter_closed`, `invalid_input`, and `unsupported` (any
  file while the firm's DocuSeal is the free edition; send a DocuSeal template instead). The provider files nothing
  until the signed copy exists, except the shared unsigned copy the client portal's signature view needs.

  Optional fields (batch 3):
  - `signers[].deliver_by`: list of `email`, `text`, `portal`. Default `["email"]`, plus `portal` for a `client` signer
    who is a client party on the matter with active client portal access when `notify_client_by_portal` is true;
    any other signer keeps `["email"]`. A text goes through the texting module's `sms.send.v1`;
    when it is refused or texting isn't installed, the email still goes and the reason is kept on the signer. A text
    carries the client portal's signing page, so it goes only to a client party on the matter with client portal
    access; for anyone else the text is dropped rather than the request refused, the email still goes (a signer
    asked for text alone gets the link by email instead), and the reason is kept on the signer. Such a text-alone
    signer who has no email is refused with `signer_missing_email`.
  - `signers[].phone_e164`: mobile number for the text when it isn't the contact's primary one (`+15555550100` form). It
    must be one of the contact's saved phone numbers, else `invalid_input`. Every text to that signer (link, resend,
    reminder) goes to it.
  - `docuseal_template_id`: send a mapped DocuSeal template instead of a file. Signers fill the template's roles by
    their `role` as the firm's template map says.
  - `fields`: placed fields for the file, each `{ "signer": "s1", "type": "signature" | "initials" | "date_signed" |
    "text" | "checkbox" | "name", "page": 1, "x", "y", "w", "h", "name"?, "required"? }`. `s1`, `s2` and so on are
    the signers by position; x, y, w and h are fractions of the page from its top left. Needs the Pro edition.
  - `expire_days`: days until the request expires; 0 for none. Default the provider's setting.
  - `reminders`: `{ "every_days": 3, "max": 3 }`. Left out, no reminders, as before.
- **status** `{ "signature_request_id": "..." }` returns `{ "status": "sending" | "sent" | "partially_signed" | "completed" |
  "voided" | "declined", "signers": [ { "role", "contact_id", "user_id", "signed_at": string|null } ],
  "signed_file_id": string|null }`. An expired request reads `voided`.
- **void** `{ "signature_request_id": "...", "reason": "..." }` returns `{ "status": "voided" }`. Errors add
  `already_completed`.
- **resend** `{ "signature_request_id": "..." }` returns `{ "status": "sent" }`. Sends every signer whose turn it is
  their link again, by the same ways.

A consumer reads, voids and resends only the requests it created.

## Events (provider to consumer)

Each event is a contract event in the core's named form: `{ "id", "consumer_id", "contract":
"signature.request.v1", "occurred_at", "action": "signature.request.v1.<name>", "payload": { "event":
"signature.<name>", ... } }`. Only the consumer that created a request receives its events.

- **signature.signer_signed:** `{ "signature_request_id", "matter_id", "file_id", "role", "contact_id",
  "user_id", "signed_at" }`.
- **signature.completed:** `{ "signature_request_id", "matter_id", "file_id", "signed_file_id",
  "completed_at" }`, after the executed PDF is stored as a core file on the matter.
- **signature.voided**, **signature.declined:** `{ "signature_request_id", "matter_id", "file_id", "reason" }`. An
  expiry is `signature.voided` with the reason `expired`.
