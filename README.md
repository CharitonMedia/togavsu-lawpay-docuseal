# DocuSeal signing for Togavsu

Staff draft a fee agreement on the matter and send it through DocuSeal. The client signs in the Togavsu portal, the firm countersigns, and the executed PDF is filed on the matter and shared with the client.

The module touches no payments. Card and bank payments, refunds, and payment fixes run through the LawPay built into Togavsu (**Administrative > Payments**) and the LawPay dashboard.

The module runs in its own container, talks to the core only through the core API, and keeps its records in its own schema, tied to core records by `ON DELETE RESTRICT` foreign keys. [docs/SPEC.md](docs/SPEC.md) is the full design. It's free and licensed the same as Togavsu (see LICENSE).

## Version 2.1.0 signs any document

Staff can also send any document on a matter for signature, to one signer or several: contacts on the matter and firm users. On DocuSeal's free edition they send a DocuSeal template the admin has mapped; on Pro they can also send any PDF with fields placed, or a DOCX as its PDF. Links go by email, by text through the texting module, and to the client portal. A text carries the client portal's signing page, not the DocuSeal link, so a signer who gets a text must be a client on the matter with portal access, and signs in to the portal to sign; their email carries the portal link too. For a request sent before this version, the module's own sends to a signer ticked for text (reminders, and the next signer's link once the one before signs) carry no text: the signer's email carries the DocuSeal link. A staff resend checks the signer's portal access and texts again once they have it. A signer ticked for text alone gets the DocuSeal link by email instead when the text can't go for this reason, on reminders, the next signer's link, and staff resends. With no email on the contact, nothing goes and the sender is told in the app, once for that signer; each reminder still counts toward the most reminders, so they stop. The module sends reminders, and files the signed PDF and the audit trail on the matter. Other modules send documents through the `signature.request.v1` contract ([docs/contracts/signature.request.v1.md](docs/contracts/signature.request.v1.md)). Set **DocuSeal edition** to match your DocuSeal.

## Version 2.0.0 dropped payments

Version 2.0.0 removed the module's own LawPay charges, refunds, reconciliation, and payment pages; migration `0007_drop_payments.sql` drops their tables. The module id stays `lawpay-docuseal`, because installs and other modules already know it by that id.

The portal's **Sign** button also needs the [Client Portal module](https://github.com/CharitonMedia/togavsu-client-portal).

To remove this module, type `lawpay-docuseal` under **Remove** on its card. To erase the module's own records, pick **Delete data** at that step; Togavsu backs them up first. Otherwise they wait, locked, for a reinstall. The signed agreements it filed are Togavsu's own records and files; neither choice deletes them.

## What you need first

Gather the keys and IDs in the required settings table from DocuSeal, cloud or the firm's own server. You also need working system mail, which carries signing invitations and void notices to clients.

### The DocuSeal template

Build the template in DocuSeal with two roles, `Client` and `Firm`. Togavsu fills these fields by name:

| Role | Fields |
| --- | --- |
| `Client` (read-only, filled from the client's contact) | `clientName`, `clientAddress`, `clientCityStateZip`, `clientPhone`, `clientEmail` |
| `Firm` | `representationDescription`, `caseNumber`, `newCase`, `feeType`, `feeAmount` |

The client signs first, in the portal, and DocuSeal sends the client no email. DocuSeal then emails the firm signer named in settings to countersign.

## Install and set up

1. As an admin, install **DocuSeal signing** from the marketplace under **Administrative > Modules and marketplace**. **Install from a file** takes `lawpay-docuseal.signed.json` from the release page instead.
2. Approve the permissions and the outside addresses. The install stops if a required permission is declined.
3. Fill in the settings on the module's card (tables below).
4. Open **Documents > Fee agreements**, then the **DocuSeal setup** tab. Copy the webhook address it shows into DocuSeal and press **Test connection**, which reads the DocuSeal template.

Until every required setting is filled, **Send** says DocuSeal isn't set up and links back to settings.

Secrets never land in the module's tables, its logs, or a response. The module reads them from the core on each request.

### Required settings

| Setting | What goes in it |
| --- | --- |
| DocuSeal address | Your DocuSeal API address, cloud or self-hosted, even on the firm's network |
| DocuSeal API key | Kept encrypted |
| DocuSeal X-Webhook-Token value | The token you set on the DocuSeal webhook. Kept encrypted |
| DocuSeal fee agreement template id | The template above |
| Firm signer name, firm signer email | Who countersigns for the firm |

### Webhook address

The setup tab shows it with your address filled in:

- `https://<your Togavsu address>/hooks/lawpay-docuseal/docuseal`, sending the header `X-Webhook-Token: <DocuSeal webhook token>`

The core forwards POSTs only. The module checks the token in constant time and stores each delivery once; a request with a missing or wrong token changes nothing. Core events to `/events` are checked by HMAC-SHA256 with a five-minute skew limit, and each event id is handled once. Report a webhook that changes anything without the right token by the private route Togavsu's [SECURITY.md](https://github.com/CharitonMedia/togavsu/blob/main/SECURITY.md) gives. API keys and webhook tokens stay out of every public [issue](https://github.com/CharitonMedia/togavsu-lawpay-docuseal/issues).

### Adjustable settings

| Setting | Default |
| --- | --- |
| Days before an unsigned fee agreement expires (0 never) | 0 |
| Minutes between retries of a signed PDF that wasn't stored | 60 |
| Automatic retries before a signing exception | 3 |

The module reaches the DocuSeal address from settings on port 443. With DocuSeal's cloud (`api.docuseal.com` or `api.docuseal.eu`), it also downloads signed PDFs from `docuseal.com` or `docuseal.eu`; a firm running its own DocuSeal can decline those two addresses. Document downloads and their redirects need HTTPS and must stay on those allowed hosts. Calls go through the core's HTTP proxy.

## Using it

**Fee agreement** (matter screen panel): fill in the fee type, amount, case number, new-case box, and a services description of up to 4,000 characters, then **Save draft**. A closed matter's panel is read only.

**Send fee agreement** (the panel, or **Actions > Send fee agreement**) needs the client's email, phone, full mailing address, and active portal access. The unsigned agreement is filed on the matter and shared with the client, and the client gets an email with a link to sign in the portal. If that email fails, use **Resend signing link**. **Void** stops a sent agreement and tells the client.

**Documents > Fee agreements** lists every agreement by state. Attorneys, staff and admins also see the open signing exceptions there, and any of them can resolve one:

- a signed PDF that couldn't be filed after the automatic retries
- a DocuSeal submission left behind
- a signing error, such as a client who declined

**Resolve** closes an exception with a note. Admins get a notice for each new exception, and so does the matter's responsible attorney when the exception is on a matter. A signing error notifies only the responsible attorney.

Two dashboard widgets: **Fee agreements awaiting signature** counts sent and client-signed agreements on matters you can see, and **Signing exceptions** (attorneys, staff and admins) opens the Fee agreements tab at the line you click.

## Limits

- DocuSeal is used for fee agreements only, and you build the template yourself.
- Payments, refunds, and trust deposits belong to Togavsu's built-in LawPay, not this module.

## Code and tests

The OpenAPI document at `/m/lawpay-docuseal/api/openapi.json` covers the JSON calls under `/m/lawpay-docuseal/api/` that the screens use.

```
go vet ./...
TOGAVSU_TEST_DATABASE_URL=postgres://postgres:pass@127.0.0.1:5432/togavsu_lawpay_docuseal?sslmode=disable go test -race ./...
docker build -t togavsu-lawpay-docuseal .
```

The tests sign against an in-memory DocuSeal stand-in in `fake/`. Live DocuSeal cloud redirects to other storage hosts are untested. The root `*_pg_test.go` files run one test per signing criterion against a fake core; the `acceptance/` suites start a real core with coretest. What `TOGAVSU_TEST_DATABASE_URL` needs is in the [module kit's testing section](https://github.com/CharitonMedia/togavsu/blob/main/docs/modules/MODULE-KIT.md#testing-with-coretest).

`lawpay-docuseal package -key signing.key -out lawpay-docuseal.signed.json` packs the package compiled into the binary; add `-dir <directory>` to pack a different one. The [module kit](https://github.com/CharitonMedia/togavsu/blob/main/docs/modules/MODULE-KIT.md#cmdtogavsu-module) walks through making the key file. `package/pending.yaml` lists parts the pinned core doesn't accept yet; the current core accepts every part, so it's empty.
