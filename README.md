# LawPay and DocuSeal for Togavsu

When a client presses **Pay** on an invoice in the Togavsu portal, LawPay charges their card or bank account and, by default, the money goes to the firm's LawPay trust account and becomes a Togavsu trust deposit. The invoice balance doesn't move until staff apply that trust money to it. Fee agreements go to the client through DocuSeal, and the signed PDF lands on the matter marked executed.

Staff take card or ACH payments into operating or trust from the matter screen. Refunds, full or partial, are for attorneys and admins. A reconciliation tab lists every LawPay transaction beside the Togavsu payment it became and pulls out anything that doesn't match.

Card and bank details go into LawPay's own fields in the browser, out of Togavsu's sight.

## Togavsu already has LawPay built in

Togavsu takes LawPay card payments on its own. To hand payments to this module, set **Payment Processor** to **LawPay and DocuSeal** under **Administrative > Payments**. The switch applies to new payments. Before it, Togavsu refuses every client payment this module starts; staff **Take payment** works either way.

The portal's **Pay**, **Make a deposit**, and **Sign** buttons also need the [Client Portal module](https://github.com/CharitonMedia/togavsu-client-portal).

Removing this module later starts in the same place. Set **Payment Processor** back to **LawPay (built in)**, then type `lawpay-docuseal` under **Remove** on the module's card. To erase the module's own records, pick **Delete data** at that step; Togavsu backs them up first. Otherwise they wait, locked, for a reinstall. The payments, refunds, and signed agreements it recorded are Togavsu's own records and files; neither choice deletes them.

### Keep client invoice payments on trust

The setting **Where a client's invoice payment lands** also offers `operating`, which sends the invoice along with the client's payment. Togavsu refuses any client payment that names an invoice, and the payment fails before LawPay charges anything. Leave the setting at `trust`.

## What you need first

Gather the keys and IDs in the required settings table from LawPay and DocuSeal (cloud or the firm's own server). You also need an active Togavsu trust account and working system mail, which carries signing invitations and void notices to clients.

### The DocuSeal template

Build the template in DocuSeal with two roles, `Client` and `Firm`. Togavsu fills these fields by name:

| Role | Fields |
| --- | --- |
| `Client` (read-only, filled from the client's contact) | `clientName`, `clientAddress`, `clientCityStateZip`, `clientPhone`, `clientEmail` |
| `Firm` | `representationDescription`, `caseNumber`, `newCase`, `feeType`, `feeAmount` |

The client signs first, in the portal, and DocuSeal sends the client no email. DocuSeal then emails the firm signer named in settings to countersign.

## Install and set up

1. As an admin, install **LawPay and DocuSeal** from the marketplace under **Administrative > Modules and marketplace**. **Install from a file** takes `lawpay-docuseal.signed.json` from the release page instead.
2. Approve the permissions and the outside addresses. The install stops if a required permission is declined.
3. Fill in the settings on the module's card (tables below).
4. Under **Administrative > Payments**, set **Togavsu Trust Account** to the same trust account you named in the module's settings. A client deposit is refused when the two differ.
5. Open **Money > LawPay**, then the **LawPay and DocuSeal setup** tab. Copy the two webhook addresses it shows into LawPay and DocuSeal, and press **Test connection** for each service.
6. Back under **Administrative > Payments**, set **Payment Processor** to **LawPay and DocuSeal**.

Until every required setting is filled, pay pages, **Take payment**, **Refund**, and **Send** say the service isn't set up and link back to settings.

### Required settings

| Setting | What goes in it |
| --- | --- |
| LawPay secret key | The firm's LawPay API secret key. Kept encrypted |
| LawPay public key for hosted fields | From LawPay |
| LawPay operating account id, LawPay trust account id | The two LawPay deposit accounts |
| Togavsu trust account id for LawPay trust deposits | The same active trust account as step 4 |
| LawPay webhook URL token | A long random value you make up for the LawPay webhook address. Kept encrypted |
| DocuSeal address | Your DocuSeal API address, cloud or self-hosted, even on the firm's network |
| DocuSeal API key | Kept encrypted |
| DocuSeal X-Webhook-Token value | The token you set on the DocuSeal webhook. Kept encrypted |
| DocuSeal fee agreement template id | The template above |
| Firm signer name, firm signer email | Who countersigns for the firm |

### Webhook addresses

The setup tab shows both with your address filled in:

- LawPay: `https://<your Togavsu address>/hooks/lawpay-docuseal/lawpay?token=<LawPay webhook URL token>`
- DocuSeal: `https://<your Togavsu address>/hooks/lawpay-docuseal/docuseal`, sending the header `X-Webhook-Token: <DocuSeal webhook token>`

A request with a missing or wrong token changes nothing. Before a LawPay webhook changes anything, the module reads the transaction back from LawPay to confirm it. Report a webhook that changes a payment without passing both checks by the private route Togavsu's [SECURITY.md](https://github.com/CharitonMedia/togavsu/blob/main/SECURITY.md) gives. Card numbers, API keys, and webhook tokens stay out of every public [issue](https://github.com/CharitonMedia/togavsu-lawpay-docuseal/issues).

### Adjustable settings

| Setting | Default |
| --- | --- |
| Smallest charge in cents | 100 ($1.00) |
| Largest charge in cents | 5,000,000 ($50,000.00) |
| Where a client's invoice payment lands | trust |
| Minutes a pay page stays valid | 30 |
| Card attempts allowed per client per window | 3 |
| Attempt window in minutes | 10 |
| Minutes between reconciliation sweeps | 60 |
| Automatic retries before an exception | 3 |
| Days to keep checking a pending ACH charge | 14 |
| Days before an unsigned fee agreement expires (0 never) | 0 |
| LawPay API address | `https://api.8am.com/v1` |
| LawPay hosted fields script address | `https://cdn.affinipay.com/hostedfields/1.5.3/fieldGen_1.5.3.js` |

The module reaches the LawPay API address and the DocuSeal address from settings, both on port 443. With DocuSeal's cloud (`api.docuseal.com` or `api.docuseal.eu`), it also downloads signed PDFs from `docuseal.com` or `docuseal.eu`; a firm running its own DocuSeal can decline those two addresses. The client's browser loads the LawPay hosted fields script directly.

## Using it

**Take payment** (matter screen, **Actions**): pick operating or trust and card or ACH, then enter the amount. An operating payment can name an invoice. A card payment is recorded at once; an ACH payment stays pending until LawPay settles it.

**Refund** (matter screen, **Actions**; attorneys and admins only): pick a LawPay payment and refund all or part of what's left on it. A trust refund that takes the client below zero still posts, with a trust flag; the result page shows the client's trust balance after it.

**Fee agreement** (matter screen panel): fill in the fee type, amount, case number, new-case box, and a services description of up to 4,000 characters, then **Save draft**. **Send** needs the client's email, phone, full mailing address, and active portal access. It emails the client a link to sign in the portal. If that email fails, use **Resend signing link**. **Void** stops a sent agreement and tells the client.

A conflict check that ends in no-go makes the module propose refunding the consultation fee, for an attorney or admin to act on.

**Reconciliation** (**Money > LawPay**) lists every LawPay transaction with its matter, amount, destination, state, and Togavsu payment. Exceptions are what needs a person:

- a card charged at LawPay that Togavsu couldn't record after its automatic retries
- a refund made in the LawPay dashboard (**Post refund**)
- an unknown transaction (pick the matter and contact, then **Record**)
- an account or amount mismatch
- a signed PDF that couldn't be filed, or a signing error

**Resolve** closes an exception with a note. Admins get a notice for each new exception, and so does the matter's responsible attorney when the exception is on a matter. A signing error notifies only the responsible attorney, and a proposed consult refund does the same. [docs/SPEC.md](docs/SPEC.md), the full specification, describes each exception kind.

## Limits

- Saved cards, recurring charges, surcharges, and payment plans aren't supported.
- Chargeback disputes stay in LawPay. A verified chargeback lands as an exception for an attorney to post.
- For a check refund or check printing, use Togavsu's own trust refund.
- DocuSeal is used for fee agreements only, and you build the template yourself.
- The intake module takes intake-form consult fees. Posting to QuickBooks is the [QuickBooks Sync module's](https://github.com/CharitonMedia/togavsu-quickbooks) job.

## Code and tests

The OpenAPI document at `/m/lawpay-docuseal/api/openapi.json` covers the JSON calls under `/m/lawpay-docuseal/api/` that the screens use.

```
go vet ./...
TOGAVSU_TEST_DATABASE_URL=postgres://postgres:pass@127.0.0.1:5432/togavsu_lawpay_docuseal?sslmode=disable go test -race ./...
docker build -t togavsu-lawpay-docuseal .
```

The tests charge and sign against stand-ins for LawPay and DocuSeal in `fake/`. Live DocuSeal cloud redirects to other storage hosts are untested. The `acceptance/` suites start a real core with coretest. What `TOGAVSU_TEST_DATABASE_URL` needs is in the [module kit's testing section](https://github.com/CharitonMedia/togavsu/blob/main/docs/modules/MODULE-KIT.md#testing-with-coretest).

`lawpay-docuseal package -key signing.key -out lawpay-docuseal.signed.json` packs the package compiled into the binary; add `-dir <directory>` to pack a different one. The [module kit](https://github.com/CharitonMedia/togavsu/blob/main/docs/modules/MODULE-KIT.md#cmdtogavsu-module) walks through making the key file.
