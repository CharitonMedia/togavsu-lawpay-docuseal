# DocuSeal signing for Togavsu

A Togavsu module by Chariton Media. Free, licensed the same as Togavsu (see LICENSE).

**DocuSeal fee agreements.** Staff draft a fee agreement on the matter and send it for
signature. The client signs in the portal, the firm countersigns, and the executed PDF is
filed on the matter and shared with the client.

The module touches no payments. Card and bank payments, refunds and payment fixes run
through the LawPay built into Togavsu (**Administrative > Payments**) and the LawPay
dashboard. Version 2.0.0 removed the module's own LawPay charges, refunds, reconciliation
and payment pages; migration `0007_drop_payments.sql` drops their tables. The module id
stays `lawpay-docuseal`, as installs and other modules know it by that id.

The module runs in its own container, talks to the core only through the core API, and
keeps its own records in its own schema, tied to core records by `ON DELETE RESTRICT`
foreign keys. The full design is in [docs/SPEC.md](docs/SPEC.md).

## Setup

An admin opens **Administrative > Modules and marketplace > DocuSeal signing** and enters:

| Setting | What it is |
| --- | --- |
| DocuSeal address, API key (secret), template id | The firm's DocuSeal and its fee agreement template. |
| DocuSeal webhook token (secret) | The `X-Webhook-Token` value set in DocuSeal. |
| Firm signer name and email | Who countersigns for the firm. |

DocuSeal can be the cloud service or the firm's own server, including one on the firm's
LAN. The module reaches only the configured DocuSeal host and DocuSeal's cloud file hosts,
`docuseal.com` and `docuseal.eu`. The cloud file hosts are used only with a DocuSeal
cloud API address (`api.docuseal.com` or `api.docuseal.eu`). Document downloads and their
redirects require HTTPS and must stay on those allowed hosts. Calls use the core's HTTP
proxy.

Tunables, all with defaults: minutes between retries of a signed PDF that wasn't stored
(60), retries before a signing exception (3), and days before an unsigned agreement
expires (0, never).

Secrets are never stored in the module's tables, written to its logs or returned in a
response. The module reads them from the core on each request. The **DocuSeal setup** tab
checks the connection with a read of the DocuSeal template.

### Webhooks

Register this with DocuSeal (the setup tab shows it with the firm's address):

- `https://<your Togavsu address>/hooks/lawpay-docuseal/docuseal`, with the header
  `X-Webhook-Token: <DocuSeal webhook token>`

The core forwards POSTs only. The module checks the token in constant time and stores
each delivery once. Core events to `/events` are checked by HMAC-SHA256 with a five-minute
skew limit, and each event id is handled once.

## Where things are

- Client portal: **Sign** (fee agreement).
- Matter screen: the **Fee agreement** panel (draft, Send for signature, Resend signing
  link, Void) and **Actions > Send fee agreement**.
- **Documents > Fee agreements**: the **Fee agreements** tab, with the open signing
  exceptions and their Resolve form for attorneys and admins, and the **DocuSeal setup** tab.
- Dashboard widgets: agreements awaiting signature, and signing exceptions.
- Help pages are in the manifest under `help:`.

Agents use the module's own API under `/m/lawpay-docuseal/api/`, described by
`/m/lawpay-docuseal/api/openapi.json` (source: `web/openapi.json`).

## Build and test

```
go vet ./...
TOGAVSU_TEST_DATABASE_URL=postgres://postgres:pass@127.0.0.1:5432/togavsu_lawpay_docuseal?sslmode=disable go test -race ./...
docker build -t togavsu-lawpay-docuseal .
```

`TOGAVSU_TEST_DATABASE_URL` is a Postgres superuser URL. Without it the Postgres tests
skip locally and fail in CI. Two suites use it:

- `*_pg_test.go` at the root, one test per MOD-PAY signing criterion, against an in-process fake
  core (`internal/fakecore`) in the URL's database.
- `acceptance/`, the same criteria against the real core through the module kit's
  `pkg/modulekit/coretest`, which creates and drops its own databases. Each test names
  the core items it needs; while the pinned core (go.mod) doesn't build one, the test
  skips with `needs CORE-NN`. `internal/coreitems` lists those items for the skips only;
  drop an entry when the pin moves to a core that builds it. The pinned core also has
  the package-build limitation described below.

DocuSeal is an in-memory fake (`fake/`). Adapter tests also use a local transport or
proxy. No test contacts the real provider, and every key is built at runtime.
Live DocuSeal cloud file redirects to other storage hosts are untested without an account.

The pinned core's module kit predates `network:` declarations. Its package-build tests
currently reject that field. The declaration stays in the manifest for the current core.

## Packaging and signing

```
lawpay-docuseal package -key signing.key -out lawpay-docuseal.signed.json [-dir package]
```

The key file holds a base64 Ed25519 seed; keep the release key out of the repository. The
command builds with the core's public module kit (`modulekit.BuildInstallable`): it holds
back each part `package/pending.yaml` lists that the pinned core refuses, prints one line
per held-back part with the core item it waits on, runs the core's install check on the
rest, and archives and signs it, so the format, digest and signature are the core's own.
It refuses, listing every refusal, a package the core would refuse once those parts are
out, and prints a line for any pending entry that held nothing back. It prints the key id
and public key to trust in the core. The core's own command builds the same signed file:

```
go run github.com/CharitonMedia/togavsu/cmd/togavsu-module package -installable -dir package -key signing.key -out lawpay-docuseal.signed.json
```

`package/pending.yaml` names each part of the package the pinned core does not accept
yet and the core item (docs/modules/CORE-CHANGES.md in the core) it waits on. The
current core accepts every part, so the list is empty. A part held back returns on its
own when its core item lands; migrations are held back whole and only after every
migration that installs, so a firm that installs early takes them later as an update.
The package tests build and sign with a generated key, verify the file and run the
core's check on what it ships, and fail when the core refuses a part `pending.yaml`
doesn't list or when an entry holds nothing back (delete it then).

The image digest in the manifest stays a placeholder until the image is published.

## Core requirements

The module needs the core's module API update (docs/modules/CORE-CHANGES.md in the core):
background file grants delivered as events, the inbound webhook route, notification
kinds, tabs, widgets and published views. Where it reads a field or calls an operation
the core doesn't have yet, docs/SPEC.md says so.
