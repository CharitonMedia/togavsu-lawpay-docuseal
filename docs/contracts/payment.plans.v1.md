# payment.plans.v1

Run payment plans and invoice autopay through a processor module that the firm uses in place of built-in LawPay
(togavsu-features-batch3-prd.md section 5.8). Provided by such a processor module; consumed by the core's payment
plans and autopay. None is built in this batch. New plans and new autopay go to the one module that
`payments.processor` names; each plan, autopay and scheduled charge then stays with the module recorded on it (see
Which module serves a plan or autopay). When `payments.processor` names a processor module, new plans and new
autopay are offered only if that module provides this contract. Without such a provider, nothing new is offered:
the Billing tab says "Payment plans need LawPay or a payment module that supports plans.", and the pay page shows
no autopay box, whatever `payments.autopay_enabled` says.

The processor holds the schedule and charges on its own dates, as LawPay does (section 5.3). The core records what
the processor reports. The authorization text, time, user, IP address and kind of a plan or an autopay stay in the
core and aren't sent. The core stores the provider's module id as the processor on each plan
(`payment_plans.processor`, PRD 5.9), on each invoice autopay and on each scheduled autopay charge. All amounts are
integer cents. Dates are `YYYY-MM-DD` in the firm's time zone.

## Setup

A module has its setup for this contract while it is installed and enabled, declares `payment_processor` with the
destinations it charges and `provides: payment.plans.v1` with the five operations create_plan,
update_method, cancel_plan, schedule_invoice and cancel_scheduled, and the admin has approved its
`contracts:provide` and `payments:write` scopes. Its current bearer token must hold both scopes on every event
push. The consumer is the core itself, so no module consumes this contract and there's no consumer-provider link:
the module recorded on each plan, autopay and scheduled charge takes the link's place, and the admin's choice in
`payments.processor` (Payment processor) decides only where new ones go. The sixth operation,
start_autopay_payment, is optional: a module that provides only the five operations meets this contract
(see `docs/decisions/2026-12-11-autopay-start-payment-optional.md`). The core offers new autopay only through a
module that also provides it. A module with the setup but without it
keeps everything the five operations give, plans and autopays already running included, but the pay page shows no
autopay box for it: the core's pay page has no card or bank account fields for a module, and an ordinary module
payment on it gives the client no way to pay either, so the page start_autopay_payment opens is the only place a
client can pay a module for an autopay's first payment. Without it, the client would be told the module has a
payment that was never made.

## Which module serves a plan or autopay

- **New plans and new autopay.** When staff save a new plan, the core records on it the module that
  `payments.processor` names, when that isn't `lawpay` and the module has its setup. When a client pays with the
  autopay box ticked, the core stores the processor initialization for the module `payments.processor` names
  for the pay page and queues that module's `processor_authorization` grant in `payment.processor_authorized`.
  The core then sends it start_autopay_payment and the browser to its page; the box shows only for a module that
  provides that operation. The module records the charge with `createPayment` under the grant, with its id for
  the charge as `reference_number`, and once that payment is completed the core records on the autopay the module
  that made the charge, with that charge as its source.
  Each scheduled charge records the module schedule_invoice went to.
- **Every call after that.** Each operation goes to the module recorded on the row it acts on, never to the one
  `payments.processor` names now: create_plan, update_method and cancel_plan to the plan's module;
  schedule_invoice to the autopay's module, the only one that can charge from its source charge; cancel_scheduled
  to the scheduled charge's module; start_autopay_payment, when the module provides it, to the module the
  processor initialization names.
- **Events.** The core accepts each event only from the module recorded on the plan or scheduled charge it names
  (see Events below).
- **When the setting changes.** An admin can change `payments.processor` at any time, to another module or to
  `lawpay`. That changes only where new plans and new autopay go. Every live plan, autopay and scheduled charge
  stays with its recorded module, and the core keeps calling it and accepting its events while that module keeps
  its setup. A plan or autopay recorded with built-in LawPay stays with LawPay and never uses this contract. When
  the client later pays with the autopay box ticked again, that charge becomes the new source and the autopay
  records the module that made it; a charge already scheduled stays with the module recorded on it.
- **When the recorded module loses its setup.** If the module recorded on a plan, autopay or scheduled charge is
  uninstalled or disabled, no longer provides this contract, or loses the admin's approval of `contracts:provide`
  or `payments:write`, the core can't reach it. It makes no call to that module and records no event from it; the
  module's pushes are refused and are recorded when it gets its setup back and retries them. The plan's page and
  the payment plans screen say the plan's payment module can't be reached and name it; the matter's autopay and
  each invoice with a scheduled charge say the same. An update or cancel that the client or staff ask for in that
  time is refused with that message and isn't recorded as done, and no new charge is scheduled for that autopay.
  An invoice sent or changed in that time keeps its work saved, and its `schedule_invoice` call is made once the
  module has its setup back.
  The core never treats a plan, autopay or scheduled charge as cancelled on its own: each keeps its status, because
  the processor may still charge on its own dates.

## How the core calls the provider

The core posts each operation's request envelope to the declared path for that operation of the module that
serves the plan, autopay, scheduled charge or processor initialization (see Which module serves a plan or autopay),
signed the way the broker
signs a forwarded call (see [the README](README.md)), with that provider's webhook secret:

- `X-Togavsu-Timestamp` and `X-Togavsu-Signature: t=<unix>,v1=<hex>`.
- `X-Togavsu-Sender: core` and `X-Togavsu-Sender-Signature: t=<unix>,v2=<hex>`, from the core's own signer
  (`SignCoreWebhookHeaders`), never a module-supplied identity.
- `X-Togavsu-Contract: payment.plans.v1`, `X-Togavsu-Contract-Operation` set to the operation name, and
  `X-Togavsu-Contract-Consumer: core`.
- No `X-Togavsu-Context-Token`. Before it calls, the core checks the staff user's role and matter walls, or the
  client's own portal session (for start_autopay_payment, the same checks as the processor initialization), or,
  for an autopay charge it schedules on its own, the client's stored autopay authorization (see
  schedule_invoice), so the provider gets no viewer.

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
  A new update_method for the same plan first ends any open method session for it. A `plan_id` the provider
  never received in create_plan answers the shared `not_found`, and no session opens. Errors add `plan_ended`
  (the schedule is cancelled or complete).
- **cancel_plan** `{ "plan_id": "...", "recurring_id": string|null }` returns `{ "plan_id": "...",
  "recurring_id": string|null, "status": "cancelled" }`, once the processor confirms no further installment will
  be charged. The provider acts on `plan_id`: it ends any open session for the plan (reported as `ended`) and
  cancels the schedule it set up for the plan, even when the core hasn't recorded `recurring_id` yet. A down
  payment already charged stays charged and is reported in plan.authorization_finished. A plan the provider
  received in create_plan whose sessions all ended with no schedule answers `cancelled`, since nothing will be
  charged. A `plan_id` the provider never received in create_plan answers the shared `not_found`, never
  `cancelled`; the core then keeps the plan's status and shows it to staff as needing attention. Errors add
  `plan_ended` (the schedule is already complete).
- **schedule_invoice** `{ "autopay_id": "<core invoice autopay id>", "invoice_id": "...", "matter_id": "...",
  "source_charge_id": "...", "amount_cents": integer, "scheduled_for": "<date>" }` returns `{ "scheduled_id":
  "...", "status": "scheduled" }`. It charges the payment method of an earlier charge once, on a later date, as
  LawPay's ScheduleFromCharge does. `source_charge_id` is the processor's own id for the client's earlier portal
  charge: the processor module made that charge through `createPayment` with its `processor_authorization` grant
  and gave this id as the payment's `reference_number`, and the core stored it as the autopay source, with that
  module as the autopay's processor, when the client paid with the autopay box ticked. `amount_cents` is over zero
  and is the invoice's balance due, at or under the autopay cap; the core checks the cap. `scheduled_for` is the
  invoice's due date, or tomorrow when the due date is today or past, so it's always tomorrow or later. The
  provider schedules exactly one charge of `amount_cents` on `scheduled_for` on the source charge's payment method.
  The money goes where the source charge went (a trust deposit on the matter). The result comes only in an
  occurrence event with `kind` `autopay` (see Events below). The core calls it through the autopay's recorded
  module, with no viewer, on invoices.sent or when an invoice's balance changes, only for an active autopay on that
  matter that the client authorized on the pay page and only when the balance is at or under the cap. To reschedule
  for a new balance, the core calls cancel_scheduled and then schedule_invoice with a new `request_id`. The
  provider holds at most one scheduled charge per `invoice_id`. Charging nothing at the time of the call,
  schedule_invoice has no unknown outcome: when the processor can't be reached or its answer is unclear, the
  provider answers `unavailable`, and a retry with the same `request_id` finds the schedule an earlier try made
  instead of making a second one. When the core stops sending a call that got no answer (its autopay was
replaced), it schedules nothing more for that invoice until staff check the provider, since the provider may hold
the charge the call asked for. The shared `not_found` means the provider made no charge with `source_charge_id`,
  or made it on another matter; nothing is scheduled. Errors add:
  - `source_unusable`: the source charge's payment method can't be charged again (for example, the processor
    removed it or the charge was refunded). Nothing is scheduled; the client must pay again with the autopay box
    ticked.
  - `already_scheduled`: the invoice already has a charge scheduled under another `request_id` that hasn't run
    or been cancelled. Nothing new is scheduled.
- **cancel_scheduled** `{ "scheduled_id": "..." }` returns `{ "scheduled_id": "...", "status": "cancelled" }`,
  once the processor confirms the scheduled charge won't run. The `scheduled_id` must be the one asked about; an
  answer naming another, or none, counts as no answer and the call is sent again. The core calls it when the invoice is paid, voided
  or its balance drops before the date (then schedules again for a new balance over zero), when the client turns
  autopay off from the portal in their own session, or when staff with `payments:write` stop the autopay. A
  scheduled charge that was already cancelled answers `cancelled`. On a stop, and when the invoice is paid,
  voided, credited or written down so it owes less than the charge, the core also calls it for a charge that
  failed, since the processor may retry a failed charge on its own: the provider must then cancel or end every
  retry the processor would make for that charge, and answer `cancelled` only once the processor confirms no
  retry will run. A retry that already collected answers `already_charged`. When the provider can't confirm the
  retries are ended, it answers `outcome_unknown` (or `unavailable`); the core refuses the stop and autopay stays
  on, and after an invoice change the core asks again on its minute tick until the provider confirms.
  An unknown `scheduled_id` answers the shared `not_found`, never `cancelled`; the core then keeps the scheduled
  charge as scheduled and shows it to staff as needing attention. Errors add:
  - `already_charged`: the charge already ran and was paid. Nothing is cancelled; the occurrence event reports
    the payment. When staff check a charge whose earlier report didn't count as its payment (its amount or date
    didn't match, or its transaction is recorded elsewhere) and the core holds no money for it, this answer marks
    the charge paid, so the core never schedules that invoice again, and an occurrence event for it that comes
    later is recorded once as a trust deposit set aside on the matter.
  - `outcome_unknown`: the charge was running when the cancel came, and the processor can't say whether it
    charged. The core keeps the scheduled charge as scheduled, shows it to staff as needing attention, schedules
    nothing more for that invoice until staff resolve it, and records the occurrence event for it when one
    arrives.

- **start_autopay_payment** `{ "initialization_id": "<core processor initialization id>", "payment_id": "...",
  "matter_id": "...", "contact_id": "...", "amount_cents": integer, "destination": "trust", "trust_account_id": "...",
  "return_url": "<core page address>" }` returns `{ "session_id": "...", "authorization_url": "<https address of the
  provider's page>" }`. Optional for plans; a provider without it gets no new autopay, because the pay page offers
  the autopay box only for a provider that has it. It opens the provider's page for the one payment an autopay
  starts from, the only place the client pays a module for it. The core calls it
  when a client, in their own portal session, pays a trust deposit on the pay page with the autopay box ticked:
  `POST /api/v1/payments/processor-initializations` has stored the processor initialization, with the box, the
  limit and the words the client agreed to, and queued its `processor_authorization` grant to this module in
  `payment.processor_authorized`. The fields are the initialization's, exactly as the grant names them;
  `return_url` is the core's https client portal page, which needs a sign-in, and the provider uses it only to
  send the browser back when the session ends, adding nothing to it. The core sends the client's browser to
  `authorization_url` at once. On that page the payer enters a card or bank account (ACH), and the provider charges
  `amount_cents` once on it and keeps the payment method so schedule_invoice can charge it again. The provider
  records the payment through the core's `createPayment` with the grant for `initialization_id` (and
  `updatePaymentStatus` with it after), using `payment_id`, the bound fields, and its id for the charge as
  `reference_number`; that charge becomes the autopay's `source_charge_id` once the payment is completed. The call
  can arrive before the grant's delivery does: the provider opens the session from the request, and charges only
  once it holds that grant, so every charge it makes can be recorded. The grant records nothing until the core has
  the provider's answer: a payment presented under it while the call still waits is refused (403), so the provider
  charges only on its page, after it answered. If the client's account is turned off, or the client is taken off
  the matter or walled out of it, after the page opened, the grant still holds for money already collected but
  records no new pending or failed payment (403, nothing written); a completed payment is recorded once as the
  trust deposit in the payer's name, because the provider already took the money, but it is applied to nothing,
  no autopay turns on from it and the core sets it aside for staff to check. A pending payment the grant recorded before then can
  still be moved with `updatePaymentStatus`, and one completed that way is set aside the same way. The provider
  needs to do nothing different: it reports the charge as usual. A new start_autopay_payment for the same
  `initialization_id` ends any open session for it. Charging nothing at the time of the call, it has no unknown
  outcome. When the provider refuses it, answers `unavailable`, or gives no answer the core can read, the core
  sends the browser nowhere, tells the client nothing was charged, and denies the initialization, so its grant
  can't record a payment; the client can pay again, which makes a new initialization and a new call. The core
  never calls again for a denied initialization, so a session the provider opened for it is never reached.

## Events (provider to consumer)

The provider pushes each event with `POST /api/v1/modules/contracts/payment.plans.v1/events` and its own bearer, in
the broadcast envelope from [the README](README.md), with the event name in `event` and the fields below in `data`.
The core accepts a push only from a module that has its setup (see Setup), and only for a plan or scheduled charge
recorded with that module: plan.authorization_finished and occurrence events of `kind` `plan` from the plan's
module, and occurrence events of `kind` `autopay` from the scheduled charge's module, whatever `payments.processor`
names now. It refuses any other push and records nothing. It records an accepted push itself in the same request
and forwards it to no module. It answers 204 once the event is recorded. A repeat `event_id` answers 204 and
records nothing, so the provider retries any push that didn't get 204 with the same `event_id`.

- **plan.authorization_finished:** `{ "session_id": "...", "plan_id": "...", "operation": "create_plan" |
  "update_method", "outcome": "active" | "setup_failed" | "declined" | "outcome_unknown" | "updated" | "ended",
  "recurring_id": string|null, "down_payment": { "transaction_id": "...", "amount_cents": integer, "paid_at":
  "..." } | null, "reason": string|null, "finished_at": "..." }`, sent once for each session a create_plan or
  update_method opened. `recurring_id` is set for `active` and `updated` and null otherwise. `down_payment` is set
  whenever a down payment was charged, including `setup_failed`, and null otherwise. `reason` is plain words for
  staff when the outcome isn't `active` or `updated`. Togavsu's core doesn't keep, log or show `reason`, since a
  processor's words can repeat what the payer typed, such as a card or bank account number (PLN-13). Outcomes:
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

The two occurrence events below report plan installments and scheduled invoice charges, and carry the same
fields. `kind` is `plan` for a plan installment, with `plan_id` and `recurring_id` set and `autopay_id`,
`invoice_id` and `scheduled_id` null, or `autopay` for a charge schedule_invoice made, with `autopay_id`,
`invoice_id` and `scheduled_id` set and `plan_id` and `recurring_id` null. For `autopay`, `due_on` is the
`scheduled_for` date and `amount_cents` the scheduled amount.

- **plan.occurrence_paid:** `{ "kind": "plan" | "autopay", "plan_id": string|null, "recurring_id": string|null,
  "autopay_id": string|null, "invoice_id": string|null, "scheduled_id": string|null, "provider_occurrence_id":
  "...", "due_on": "<date>", "amount_cents": integer, "attempts": integer, "transaction_id": "...", "paid_at":
  "..." }`.
- **plan.occurrence_failed:** the same fields, with `transaction_id` null when no transaction exists,
  `"failed_at": "..."` in place of `paid_at`, and `"reason": "<plain words for staff>"`. Togavsu's core doesn't keep
  `reason` either; a failed charge or installment shows its own fixed words. The consumer never asks
  the provider to retry; a retry the processor makes on its own arrives as a later event for the same
  `provider_occurrence_id`. A failed autopay charge stays failed and its invoice stays open. Once the provider
  answers a cancel_scheduled for a failed autopay charge as `cancelled` (see above), the processor makes no
  further retry of it.

The provider sends an occurrence event only once the processor reports the charge paid or failed, and never
reports a charge whose fate it doesn't know as failed. The consumer records money only once per
`transaction_id`. When every installment of a plan is paid, the consumer marks the plan completed; the provider
sends no separate event. A cancelled scheduled charge sends no event; the answer to cancel_scheduled is its
record. An `autopay` occurrence must name a `scheduled_id` the core recorded from a schedule_invoice answer, or
one a schedule_invoice call the core sent made; any other is refused and records nothing (`not_found`, or
`forbidden` for an autopay recorded with another module).

## Payment methods

No card number, bank account number, expiry, security code, payment token or reusable payment method crosses this
contract, in a request, a response or an event. The payer enters the card or bank account only on the provider's
own page at `authorization_url`, for a plan and for an autopay's first payment alike. The core loads no payment fields for this processor and never sees a token. The
processor keeps the payment method with its schedule, and update_method replaces it the same way. Autopay charges
the payment method the processor already holds for an earlier charge: `source_charge_id` names that charge and is
neither a token nor a payment method, and only the module that made that charge, called by the core, can
charge from it.

`authorization_url`, in the results of create_plan, update_method and start_autopay_payment, is the only address
this contract carries that may work without the core's sign-in. It's an exception to the shared "No secrets in
bodies" rule (see Exceptions to the shared rules below) and covers only that field. The core sends the payer's
browser there at once and doesn't store, log, audit or show it anywhere else, and no event carries it. For
start_autopay_payment, the only place it appears is the answer to the client's
`POST /api/v1/payments/processor-initializations`. An Idempotency-Key replay of that request stays with the same
initialization and payment: the core calls start_autopay_payment again for it with a new `request_id`, so the
provider ends the earlier session and opens a fresh page, and the address is still never kept. A replay of the
same `request_id` returns the same result, which stops working once the session ends.

## Beyond PRD 5.8

PRD 5.8 names five operations and the events plan.occurrence_paid and plan.occurrence_failed, and this contract
defines all of them. Because the payer authorizes on the provider's own page, it adds `return_url` to create_plan
and update_method, returns `session_id` and `authorization_url` from both in place of a charge result, adds
`plan_id` to update_method and cancel_plan, adds the error `already_active`, and adds the event
plan.authorization_finished, which carries the session's outcome, the recurring id and the down payment. For
autopay it adds `autopay_id` and `matter_id` to schedule_invoice, the error codes `source_unusable` and
`already_scheduled` to schedule_invoice and `already_charged` and `outcome_unknown` to cancel_scheduled, and
`kind` with the autopay fields to both occurrence events. Because the payer enters the card for an autopay's first
payment on the provider's page too, it adds the operation start_autopay_payment, which opens that page for the
pay page's processor initialization and returns `session_id` and `authorization_url`. It is optional, so a
provider built to the five operations keeps its plans and its running autopays, but the pay page offers it no new
autopay: the core's pay page has no payment fields for a module, so without this page the client would have no way
to make the first payment. PRD 5.9 stores the processor only on payment_plans;
the core also records it on each invoice autopay and each scheduled autopay charge, so every later call and event
for them stays with that module.

## Exceptions to the shared rules

- **Scopes and links.** No module consumes this contract, so there's no consumer manifest and no
  consumer-provider link. The module recorded on each plan, autopay and scheduled charge takes the link's place,
  and the core's `payments.processor` setting names the module new ones go to, under the conditions in Setup and
  Which module serves a plan or autopay.
- **Calls.** The core calls the provider directly, as the consumer, instead of forwarding a module's call. It
  signs each call with the provider's webhook secret and its own signer (`X-Togavsu-Sender: core` and
  `X-Togavsu-Contract-Consumer: core`) and sends no `X-Togavsu-Context-Token` (see How the core calls the
  provider). The provider accepts only the sender `core`.
- **Events.** A pushed event goes to no module. The core accepts it only from the module recorded on the plan or
  scheduled charge it names, while that module has its setup, records it itself in the same request, and answers
  204 once it's recorded (or for a repeat `event_id`).
- **No secrets in bodies.** `authorization_url` in the results of create_plan, update_method and
  start_autopay_payment is the address of the provider's own authorization page and may work without the core's
  sign-in. It covers only that field; the
  limits are in Payment methods above. No payment token, card number or bank account number crosses this
  contract. schedule_invoice's `source_charge_id` is the processor's own charge id, not a token or payment method.
