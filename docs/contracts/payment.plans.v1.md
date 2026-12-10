# payment.plans.v1

Run payment plans through a processor module that the firm uses in place of built-in LawPay
(togavsu-features-batch3-prd.md section 5.8). Provided by such a processor module; consumed by the core's payment
plans. None is built in this batch. One provider per firm. Without a provider, plans don't show and the Billing
tab says "Payment plans need LawPay or a payment module that supports plans."

Invoice autopay (section 5.7) isn't offered when `payments.processor` names a processor module, with or without a
provider of this contract: the pay page shows no autopay box, whatever `payments.autopay_enabled` says, and the
core schedules no autopay charge. Only built-in LawPay offers autopay in this batch. Autopay charges the payment
method of an earlier portal charge, and this contract carries no such charge or method, so it has no autopay
operations (see Reserved names below).

The processor holds the schedule and charges on its own dates, as LawPay does (section 5.3). The core records what
the processor reports. The plan's authorization text, time, user, IP address and kind stay in the core and aren't
sent. All amounts are integer cents. Dates are `YYYY-MM-DD` in the firm's time zone.

## Setup

The provider is the module named in the core's `payments.processor` setting (Payment processor) when that isn't
`lawpay`. It must be enabled and declare `payment_processor` with the destinations it charges and
`provides: payment.plans.v1` with the three operations below (create_plan, update_method and cancel_plan), and
the admin must approve its `contracts:provide` and `payments:write` scopes. Its current bearer token must hold both
scopes on every event push. Plans show only while all of that holds. The consumer is the core itself, so no
module consumes this contract and there's no consumer-provider link: the admin's choice in `payments.processor`
takes the link's place.

## How the core calls the provider

The core posts each operation's request envelope to the provider's declared path for that operation, signed the
way the broker signs a forwarded call (see [the README](README.md)), with the provider's webhook secret:

- `X-Togavsu-Timestamp` and `X-Togavsu-Signature: t=<unix>,v1=<hex>`.
- `X-Togavsu-Sender: core` and `X-Togavsu-Sender-Signature: t=<unix>,v2=<hex>`, from the core's own signer
  (`SignCoreWebhookHeaders`), never a module-supplied identity.
- `X-Togavsu-Contract: payment.plans.v1`, `X-Togavsu-Contract-Operation` set to the operation name, and
  `X-Togavsu-Contract-Consumer: core`.
- No `X-Togavsu-Context-Token`. Before it calls, the core checks the staff user's role and matter walls, or the
  client's own portal session, so the provider gets no viewer.

`modules.contract_call_max_bytes` limits the request and the answer, and each call is audited as a contract call
with consumer `core`, as the broker audits a forwarded one.

The provider verifies both signatures with `modulekit.VerifyWebhookSender`, requires `X-Togavsu-Sender` and
`X-Togavsu-Contract-Consumer` both to be exactly `core`, and requires the contract and operation headers to match
the path it serves. Any other sender, including a module, gets HTTP 401 and no effect. It answers with the shared
response envelope and HTTP 200, and replays the same result for the same `request_id`. When no answer reaches the
core, the core calls again only with the same `request_id`.

## Operations the provider serves

- **create_plan** `{ "plan_id": "<core payment plan id>", "matter_id": "...", "payer_contact_id": "...",
  "total_cents": integer, "down_payment_cents": integer, "installment_cents": integer,
  "installment_count": integer, "interval": "week" | "two_weeks" | "month", "first_on": "<date>",
  "destination": "trust" | "operating", "return_url": "<core page address>" }` returns `{ "session_id": "...",
  "authorization_url": "<https address of the provider's page>" }`. The core calls it after the client ticks "I
  authorize these charges" on /portal/plans/{id}, or staff do on the matter's plan page for a phone enrollment,
  and after it has recorded that authorization. It sends that browser to `authorization_url` at once. On that page
  the payer enters a card or bank account (ACH), and the provider then, with a down payment over zero, charges it
  and sets up the installments on the same payment method in one step; with none, it only sets up the
  installments. The schedule runs `installment_count` times for `installment_cents` each and never collects more
  than `total_cents` less `down_payment_cents`. `first_on` is tomorrow or later. `return_url` is the core's own
  https page for this plan (the portal plan page, or the matter's plan page for staff); it needs a sign-in, and
  the provider uses it only to send the browser back when the session ends, adding nothing to it. The result comes
  only in a plan.authorization_finished event, and the core trusts nothing the browser brings back. A new
  create_plan for the same `plan_id` first ends any open session for that plan, so only one session per plan can
  authorize. Errors add:
  - `already_active`: the plan already has a schedule or a charged down payment. No session opens.
- **update_method** `{ "plan_id": "...", "recurring_id": "...", "return_url": "<core page address>" }` returns
  `{ "session_id": "...", "authorization_url": "<https address of the provider's page>" }`. The core sends the
  payer's browser there as for create_plan; the payer enters the new card or bank account on the provider's page,
  and the result comes in plan.authorization_finished. Past due installments aren't charged again by this change.
  A new update_method for the same plan first ends any open method session for it. Errors add `plan_ended` (the
  schedule is cancelled or complete).
- **cancel_plan** `{ "plan_id": "...", "recurring_id": string|null }` returns `{ "plan_id": "...",
  "recurring_id": string|null, "status": "cancelled" }`, once the processor confirms no further installment will
  be charged. The provider acts on `plan_id`: it ends any open session for the plan (reported as `ended`) and
  cancels the schedule it set up for the plan, even when the core hasn't recorded `recurring_id` yet. A down
  payment already charged stays charged and is reported in plan.authorization_finished. A plan with no session and
  no schedule answers `cancelled`. Errors add `plan_ended` (the schedule is already complete).

## Events (provider to consumer)

The provider pushes each event with `POST /api/v1/modules/contracts/payment.plans.v1/events` and its own bearer, in
the broadcast envelope from [the README](README.md), with the event name in `event` and the fields below in
`data`. The core accepts a push only from the module `payments.processor` names while the setup above holds,
records it itself in the same request and forwards it to no module. It answers 204 once the event is recorded. A
repeat `event_id` answers 204 and records nothing, so the provider retries any push that didn't get 204 with the
same `event_id`.

- **plan.authorization_finished:** `{ "session_id": "...", "plan_id": "...", "operation": "create_plan" |
  "update_method", "outcome": "active" | "setup_failed" | "declined" | "outcome_unknown" | "updated" | "ended",
  "recurring_id": string|null, "down_payment": { "transaction_id": "...", "amount_cents": integer, "paid_at":
  "..." } | null, "reason": string|null, "finished_at": "..." }`, sent once for each session a create_plan or
  update_method opened. `recurring_id` is set for `active` and `updated` and null otherwise. `down_payment` is set
  whenever a down payment was charged, including `setup_failed`, and null otherwise. `reason` is plain words for
  staff when the outcome isn't `active` or `updated`. Outcomes:
  - `active` (create_plan): the schedule is set up.
  - `setup_failed` (create_plan): the down payment was charged but no schedule exists. The provider doesn't
    charge again.
  - `declined`: the processor declined the method or the down payment. Nothing was charged and nothing changed.
  - `outcome_unknown` (create_plan or update_method): the processor's answer was unclear. For create_plan, the
    consumer treats it as payment_outcome_unknown under the pay page's rules and opens no new session for that
    plan until staff resolve it. For update_method, the consumer treats the plan's current method as still the one
    on file (the plan keeps its status and `recurring_id`), shows the plan as needing attention, and opens no new
    method session for that plan until staff resolve it. In both cases it records every occurrence event for the
    plan as it arrives, whichever method the processor charged.
  - `updated` (update_method): the schedule now charges the new payment method.
  - `ended`: the session ended with no authorization, because the payer left, the provider's own session ended,
    or a later session or cancel_plan replaced it. Nothing was charged and nothing changed.

The two occurrence events below report plan installments only and carry the same fields.

- **plan.occurrence_paid:** `{ "plan_id": "...", "recurring_id": "...", "provider_occurrence_id": "...",
  "due_on": "<date>", "amount_cents": integer, "attempts": integer, "transaction_id": "...", "paid_at": "..." }`.
- **plan.occurrence_failed:** the same fields, with `transaction_id` null when no transaction exists,
  `"failed_at": "..."` in place of `paid_at`, and `"reason": "<plain words for staff>"`. The consumer never asks
  the provider to retry; a retry the processor makes on its own arrives as a later event for the same
  `provider_occurrence_id`.

The consumer records money only once per `transaction_id`. When every installment of a plan is paid, the
consumer marks the plan completed; the provider sends no separate event.

## Payment methods

No card number, bank account number, expiry, security code, payment token or reusable payment method crosses this
contract, in a request, a response or an event. The payer enters the card or bank account only on the provider's
own page at `authorization_url`. The core loads no payment fields for this processor and never sees a token. The
processor keeps the payment method with its schedule, and update_method replaces it the same way.

`authorization_url`, in the results of create_plan and update_method, is the only address this contract carries
that may work without the core's sign-in. It's an exception to the shared "No secrets in bodies" rule (see
Exceptions to the shared rules below) and covers only that field. The core sends the payer's browser there at
once and doesn't store, log, audit or show it anywhere else, and no event carries it. A replay of the same
`request_id` returns the same result, which stops working once the session ends.

## Reserved names

PRD 5.8 names schedule_invoice and cancel_scheduled for invoice autopay. Because autopay isn't offered with a
processor module in this batch, payment.plans.v1 doesn't define them: a provider declares no path for either, the
core never calls either, and no field or error of theirs (such as `source_charge_id`, `scheduled_id` or
`source_unusable`) is part of this contract. Both names are reserved for a later contract version that defines
autopay through a processor module, which is a new name (`.v2`) under the shared versioning rule.

## Beyond PRD 5.8

PRD 5.8 names five operations and the events plan.occurrence_paid and plan.occurrence_failed. This contract
defines three of the operations and reserves the other two (see Reserved names above). Because the payer
authorizes on the provider's own page, it adds `return_url` to create_plan and update_method, returns
`session_id` and `authorization_url` from both in place of a charge result, adds `plan_id` to update_method and
cancel_plan, adds the error `already_active`, and adds the event plan.authorization_finished, which carries the
session's outcome, the recurring id and the down payment.

## Exceptions to the shared rules

- **Scopes and links.** No module consumes this contract, so there's no consumer manifest and no
  consumer-provider link. The core's `payments.processor` setting takes the link's place: the provider is the
  module it names, under the conditions in Setup.
- **Calls.** The core calls the provider directly, as the consumer, instead of forwarding a module's call. It
  signs each call with the provider's webhook secret and its own signer (`X-Togavsu-Sender: core` and
  `X-Togavsu-Contract-Consumer: core`) and sends no `X-Togavsu-Context-Token` (see How the core calls the
  provider). The provider accepts only the sender `core`.
- **Events.** A pushed event goes to no module. The core accepts it only from the module `payments.processor`
  names while Setup holds, records it itself in the same request, and answers 204 once it's recorded (or for a
  repeat `event_id`).
- **No secrets in bodies.** `authorization_url` in the results of create_plan and update_method is the address of
  the provider's own authorization page and may work without the core's sign-in. It covers only that field; the
  limits are in Payment methods above. No payment token, card number or bank account number crosses this
  contract.
